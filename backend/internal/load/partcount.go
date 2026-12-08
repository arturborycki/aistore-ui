package load

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/iceberg-go"
)

// partitionCounter counts the distinct partitions of the rows given to
// iceberg-go's writer, as they are given, for shredded writes.
//
// Why: objectIO.notePartition enforces load.maxPartitions when iceberg-go
// creates a partition's first data file. Unshredded, that happens at the
// partition's first row. With shredding on, each partition writer first
// buffers shredInferenceRows rows to infer its layout and creates the file
// only when the buffer is full or the input ends, so a file with many small
// partitions would be held in memory whole and the limit noticed only at
// its end. Counting here stops the load at the first batch that goes past
// the limit, with at most maxPartitions x shredInferenceRows rows buffered.
//
// The partition of a row is computed as iceberg-go v0.8.0 computes it
// (table/partitioned_fanout_writer.go: leafColumnAt, getArrowValueAsIcebergValue
// and bindPartitionTransform), with the same exported transformers, and two
// rows count as one partition when iceberg-go gives them one writer: it keys
// writers by the partition path (table/partition_path.go), each value
// rendered by Transform.ToHumanString, so the key here is those strings (a
// null and the string "null" share a writer, so they share a key). The count
// matches the writers it opens (TestPartitionCounterExact).
// A spec or column type it does not handle makes newPartitionCounter fail;
// the write then shreds with a one-row inference buffer instead, which opens
// every file at its first row like an unshredded write.
type partitionCounter struct {
	fields []partitionKeyField
	seen   map[string]struct{}
	max    int
	key    []byte
}

type partitionKeyField struct {
	path []int // column indices from the record down to the source column
	// value is the partition value of a row whose source value is not null
	// (nor any struct above it).
	value func(leaf arrow.Array, row int) any
	// human renders a partition value as in the partition path.
	human func(v any) string
}

func newPartitionCounter(spec iceberg.PartitionSpec, sc *iceberg.Schema, rs *arrow.Schema, max int) (*partitionCounter, error) {
	c := &partitionCounter{seen: map[string]struct{}{}, max: max}
	resultTypes := map[int]iceberg.Type{}
	for _, f := range spec.PartitionType(sc).Fields() {
		resultTypes[f.ID] = f.Type
	}
	for _, pf := range spec.Fields() {
		if len(pf.SourceIDs) != 1 {
			return nil, fmt.Errorf("partition field %s has %d source columns", pf.Name, len(pf.SourceIDs))
		}
		names, src, ok := fieldPath(sc.Fields(), pf.SourceIDs[0])
		if !ok {
			return nil, fmt.Errorf("partition source %d not in the schema", pf.SourceIDs[0])
		}
		path, dt, ok := arrowPath(rs, names)
		if !ok {
			return nil, fmt.Errorf("partition source %v not in the record", names)
		}
		conv, ok := icebergValue(dt, src)
		if !ok {
			return nil, fmt.Errorf("partition source %v: %s not handled", names, dt)
		}
		tf, ok := partitionTransform(pf.Transform, src)
		if !ok {
			return nil, fmt.Errorf("partition transform %s not handled", pf.Transform)
		}
		rt, ok := resultTypes[pf.FieldID]
		if !ok {
			return nil, fmt.Errorf("partition field %s has no result type", pf.Name)
		}
		transform := pf.Transform
		c.fields = append(c.fields, partitionKeyField{
			path:  path,
			value: func(leaf arrow.Array, row int) any { return tf(conv(leaf, row)) },
			human: func(v any) string { return transform.ToHumanString(rt, v) },
		})
	}
	return c, nil
}

// fieldPath finds a field by id among nested structs: its names from the
// top level, and its type.
func fieldPath(fields []iceberg.NestedField, id int) ([]string, iceberg.Type, bool) {
	for _, f := range fields {
		if f.ID == id {
			return []string{f.Name}, f.Type, true
		}
		if st, ok := f.Type.(*iceberg.StructType); ok {
			if names, t, ok := fieldPath(st.FieldList, id); ok {
				return append([]string{f.Name}, names...), t, true
			}
		}
	}
	return nil, nil, false
}

func arrowPath(rs *arrow.Schema, names []string) ([]int, arrow.DataType, bool) {
	fields := rs.Fields()
	var path []int
	var dt arrow.DataType
	for i, name := range names {
		idx := -1
		for k, f := range fields {
			if f.Name == name {
				idx = k
				break
			}
		}
		if idx < 0 {
			return nil, nil, false
		}
		path = append(path, idx)
		dt = fields[idx].Type
		if i < len(names)-1 {
			st, ok := dt.(*arrow.StructType)
			if !ok {
				return nil, nil, false
			}
			fields = st.Fields()
		}
	}
	return path, dt, true
}

// icebergValue converts a non-null Arrow value to the Go value iceberg-go's
// transformers take, for the column types the loader writes.
func icebergValue(dt arrow.DataType, src iceberg.Type) (func(arrow.Array, int) any, bool) {
	switch t := dt.(type) {
	case *arrow.Int32Type:
		return func(a arrow.Array, i int) any { return a.(*array.Int32).Value(i) }, true
	case *arrow.Int64Type:
		return func(a arrow.Array, i int) any { return a.(*array.Int64).Value(i) }, true
	case *arrow.Float32Type:
		return func(a arrow.Array, i int) any { return a.(*array.Float32).Value(i) }, true
	case *arrow.Float64Type:
		return func(a arrow.Array, i int) any { return a.(*array.Float64).Value(i) }, true
	case *arrow.BooleanType:
		return func(a arrow.Array, i int) any { return a.(*array.Boolean).Value(i) }, true
	case *arrow.StringType:
		return func(a arrow.Array, i int) any { return a.(*array.String).Value(i) }, true
	case *arrow.LargeStringType:
		return func(a arrow.Array, i int) any { return a.(*array.LargeString).Value(i) }, true
	case *arrow.BinaryType:
		return func(a arrow.Array, i int) any { return a.(*array.Binary).Value(i) }, true
	case *arrow.LargeBinaryType:
		return func(a arrow.Array, i int) any { return a.(*array.LargeBinary).Value(i) }, true
	case *arrow.Date32Type:
		return func(a arrow.Array, i int) any { return iceberg.Date(a.(*array.Date32).Value(i)) }, true
	case *arrow.Time64Type:
		if t.Unit != arrow.Microsecond {
			return nil, false
		}
		return func(a arrow.Array, i int) any { return iceberg.Time(a.(*array.Time64).Value(i)) }, true
	case *arrow.Decimal128Type:
		scale := int(t.Scale)
		return func(a arrow.Array, i int) any {
			return iceberg.Decimal{Val: a.(*array.Decimal128).Value(i), Scale: scale}
		}, true
	case *arrow.TimestampType:
		// The loader's columns have the unit of the table type, as
		// iceberg-go then needs no conversion.
		switch src.(type) {
		case iceberg.TimestampType, iceberg.TimestampTzType:
			if t.Unit != arrow.Microsecond {
				return nil, false
			}
			return func(a arrow.Array, i int) any { return iceberg.Timestamp(a.(*array.Timestamp).Value(i)) }, true
		case iceberg.TimestampNsType, iceberg.TimestampTzNsType:
			if t.Unit != arrow.Nanosecond {
				return nil, false
			}
			return func(a arrow.Array, i int) any { return iceberg.TimestampNano(a.(*array.Timestamp).Value(i)) }, true
		}
	case *extensions.UUIDType:
		return func(a arrow.Array, i int) any { return a.(*extensions.UUIDArray).Value(i) }, true
	}
	return nil, false
}

// partitionTransform binds a transform as iceberg-go's
// bindPartitionTransform does (identity, void, bucket, truncate and the time
// transforms; day results are dates).
func partitionTransform(tr iceberg.Transform, src iceberg.Type) (func(any) any, bool) {
	opt := func(f func(any) iceberg.Optional[int32], date bool) func(any) any {
		return func(v any) any {
			o := f(v)
			switch {
			case !o.Valid:
				return nil
			case date:
				return iceberg.Date(o.Val)
			}
			return o.Val
		}
	}
	switch t := tr.(type) {
	case iceberg.IdentityTransform:
		return func(v any) any { return v }, true
	case iceberg.VoidTransform:
		return func(any) any { return nil }, true
	case iceberg.BucketTransform:
		if t.CanTransform(src) {
			return opt(t.Transformer(src), false), true
		}
		return nil, false
	case iceberg.TruncateTransform:
		f, err := t.Transformer(src)
		return f, err == nil
	case iceberg.TimeTransform:
		f, err := t.Transformer(src)
		if err != nil {
			return nil, false
		}
		_, day := tr.(iceberg.DayTransform)
		return opt(f, day), true
	}
	return nil, false
}

// add counts the partitions of rec's rows; it fails once there are more
// than max.
func (c *partitionCounter) add(rec arrow.RecordBatch) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("computing the partition of a row: %v", r)
		}
	}()
	// The arrays from the record column down to the source column: a null
	// struct on the way makes the value null, whatever its child holds at
	// that slot (iceberg-go's leafColumnAt).
	chains := make([][]arrow.Array, len(c.fields))
	for k, f := range c.fields {
		a := rec.Column(f.path[0])
		chain := []arrow.Array{a}
		for _, i := range f.path[1:] {
			a = a.(*array.Struct).Field(i)
			chain = append(chain, a)
		}
		chains[k] = chain
	}
	for row := range int(rec.NumRows()) {
		c.key = c.key[:0]
		for k, f := range c.fields {
			var v any
			if !anyNull(chains[k], row) {
				v = f.value(chains[k][len(chains[k])-1], row)
			}
			h := f.human(v)
			c.key = binary.AppendUvarint(c.key, uint64(len(h)))
			c.key = append(c.key, h...)
		}
		if _, ok := c.seen[string(c.key)]; ok {
			continue
		}
		c.seen[string(c.key)] = struct{}{}
		if len(c.seen) > c.max {
			return fmt.Errorf("%w: the file has rows for more than %d partitions", errTooManyPartitions, c.max)
		}
	}
	return nil
}

// anyNull reports whether any array of a column chain is null at row.
func anyNull(chain []arrow.Array, row int) bool {
	for _, a := range chain {
		if a.IsNull(row) {
			return true
		}
	}
	return false
}

// countPartitions yields batches, counting their partitions first; past
// the limit it yields the error and stops. Any other error of the counter
// (a value it cannot compute a partition for) is passed on as it is and
// also stops the load: counting cannot go on without it, and going on
// uncounted would give up the memory bound. iceberg-go computes the same
// partitions, so it would fail on such a value too.
func countPartitions(c *partitionCounter, batches func(func(arrow.RecordBatch, error) bool), over func()) func(func(arrow.RecordBatch, error) bool) {
	return func(yield func(arrow.RecordBatch, error) bool) {
		for rec, err := range batches {
			if err == nil {
				if err = c.add(rec); err != nil {
					rec.Release()
					if errors.Is(err, errTooManyPartitions) {
						over()
					}
					yield(nil, err)
					return
				}
			}
			if !yield(rec, err) {
				return
			}
		}
	}
}
