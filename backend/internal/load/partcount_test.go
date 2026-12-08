package load

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// TestShredPartitionLimit: with shredding on, iceberg-go creates a
// partition's file only after buffering its first rows, so the loader counts
// partitions itself: a high-cardinality identity partition stops the load
// early (most of the file unread), with nothing committed.
func TestShredPartitionLimit(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("many", 3, shredSchema(), shredSpec)
	var b strings.Builder
	for i := range 200_000 {
		fmt.Fprintf(&b, `{"id": %d, "grp": "g%d", "doc": {"k": %d, "s": "some text to make the line longer"}}`+"\n", i, i, i)
	}
	data := []byte(b.String())
	plan := Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString(), ShredVariants: true}
	r := e.load("alice", "many", plan, data)
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "more than 32 partitions") {
		t.Fatalf("load: %s", r)
	}
	a := e.audits[len(e.audits)-1]
	read, _ := strconv.Atoi(a.Params["bytesIn"])
	if a.Params["shredVariants"] != "true" || read == 0 || read > len(data)/4 {
		t.Errorf("audit %v: read %d of %d bytes", a.Params, read, len(data))
	}
	if n := len(e.snapshots("many")); n != 0 {
		t.Errorf("snapshots: %d", n)
	}
	if e.openUploads() != 0 {
		t.Errorf("open uploads left")
	}

	// Within the limit the same counting lets the load through.
	b.Reset()
	for i := range 3000 {
		fmt.Fprintf(&b, `{"id": %d, "grp": "g%d", "doc": {"k": %d}}`+"\n", i, i%32, i)
	}
	plan.LoadID = uuid.NewString()
	if r := e.load("alice", "many", plan, []byte(b.String())); r.status != 200 || r.result.DataFiles != 32 {
		t.Fatalf("32 partitions: %s", r)
	}
}

// TestShredGate: the flag applies only when the mapping feeds a top-level
// variant column (as the UI's loadsVariant); otherwise it is ignored and not
// audited.
func TestShredGate(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("gate", 3, shredSchema(), nil)
	nd := []byte(`{"id": 1, "grp": "a", "doc": {"k": 1}}` + "\n")
	for _, c := range []struct {
		mapping []source.ColumnMapping
		want    string
	}{
		{shredMapping(), "true"},
		{[]source.ColumnMapping{{Table: "id", File: "id"}, {Table: "grp", File: "grp"}, {Table: "doc", File: ""}}, ""},
		{[]source.ColumnMapping{{Table: "id", File: "id"}, {Table: "grp", File: "grp"}}, ""},
	} {
		plan := Plan{Format: source.NDJSON, Mapping: c.mapping, LoadID: uuid.NewString(), ShredVariants: true}
		if r := e.load("alice", "gate", plan, nd); r.status != 200 {
			t.Fatalf("load: %s", r)
		}
		if got := e.audits[len(e.audits)-1].Params["shredVariants"]; got != c.want {
			t.Errorf("mapping %v: shredVariants %q, want %q", c.mapping, got, c.want)
		}
	}
}

// exactCase is a table schema, a partition spec and one record batch for
// TestPartitionCounterExact.
type exactCase struct {
	sc   *iceberg.Schema
	spec []map[string]any
	rec  func(t *testing.T, as *arrow.Schema) arrow.RecordBatch
	// want is the number of partition writers iceberg-go opens.
	want int
}

func stringsColumn(vals ...*string) arrow.Array {
	b := array.NewStringBuilder(memory.DefaultAllocator)
	defer b.Release()
	for _, v := range vals {
		if v == nil {
			b.AppendNull()
		} else {
			b.Append(*v)
		}
	}
	return b.NewArray()
}

func ptr(s string) *string { return &s }

// TestPartitionCounterExact: the counter finds as many partitions as
// iceberg-go opens writers for: bucket, truncate, day and month together;
// identity on a double (NaN, 0 and -0); a null and the string "null", which
// iceberg-go writes with one writer (its writers are keyed by the partition
// path, where a null prints as "null"), for identity and after truncate; and
// a nested source under a null struct whose child still holds a value at that
// slot (the value is null, as in iceberg-go's leafColumnAt).
func TestPartitionCounterExact(t *testing.T) {
	e := newEnv(t)
	idName := func(extra ...iceberg.NestedField) *iceberg.Schema {
		return iceberg.NewSchema(0, append([]iceberg.NestedField{
			{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		}, extra...)...)
	}
	idNameRecord := func(names ...*string) func(*testing.T, *arrow.Schema) arrow.RecordBatch {
		return func(_ *testing.T, as *arrow.Schema) arrow.RecordBatch {
			ib := array.NewInt64Builder(memory.DefaultAllocator)
			defer ib.Release()
			for i := range names {
				ib.Append(int64(i))
			}
			ids, strs := ib.NewArray(), stringsColumn(names...)
			defer ids.Release()
			defer strs.Release()
			return array.NewRecordBatch(as, []arrow.Array{ids, strs}, int64(len(names)))
		}
	}
	cases := map[string]exactCase{
		"mixed": {
			sc: iceberg.NewSchema(0,
				iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
				iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.PrimitiveTypes.String},
				iceberg.NestedField{ID: 3, Name: "ts", Type: iceberg.PrimitiveTypes.TimestampTz},
				iceberg.NestedField{ID: 4, Name: "d", Type: iceberg.PrimitiveTypes.Date},
			),
			spec: []map[string]any{
				{"source-id": 1, "field-id": 1000, "name": "id_b", "transform": "bucket[3]"},
				{"source-id": 2, "field-id": 1001, "name": "name_t", "transform": "truncate[1]"},
				{"source-id": 3, "field-id": 1002, "name": "ts_day", "transform": "day"},
				{"source-id": 4, "field-id": 1003, "name": "d_month", "transform": "month"},
			},
			rec: func(_ *testing.T, as *arrow.Schema) arrow.RecordBatch {
				b := array.NewRecordBuilder(memory.DefaultAllocator, as)
				defer b.Release()
				for i := range 400 {
					b.Field(0).(*array.Int64Builder).Append(int64(i * 7))
					if i%13 == 0 {
						b.Field(1).AppendNull()
					} else {
						b.Field(1).(*array.StringBuilder).Append(string(rune('a'+i%5)) + "zz")
					}
					b.Field(2).(*array.TimestampBuilder).Append(arrow.Timestamp(int64(i) * 3600 * 1_000_000))
					b.Field(3).(*array.Date32Builder).Append(arrow.Date32(i / 4))
				}
				return b.NewRecordBatch()
			},
			want: 247,
		},
		"double": {
			sc:   idName(iceberg.NestedField{ID: 2, Name: "x", Type: iceberg.PrimitiveTypes.Float64}),
			spec: []map[string]any{{"source-id": 2, "field-id": 1000, "name": "x", "transform": "identity"}},
			rec: func(_ *testing.T, as *arrow.Schema) arrow.RecordBatch {
				b := array.NewRecordBuilder(memory.DefaultAllocator, as)
				defer b.Release()
				for i, x := range []float64{0, math.Copysign(0, -1), math.NaN(), math.NaN(), 1.5, 1.5, -2} {
					b.Field(0).(*array.Int64Builder).Append(int64(i))
					b.Field(1).(*array.Float64Builder).Append(x)
				}
				b.Field(0).(*array.Int64Builder).Append(99)
				b.Field(1).AppendNull()
				return b.NewRecordBatch()
			},
			want: 6,
		},
		"null-identity": {
			sc:   idName(iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.PrimitiveTypes.String}),
			spec: []map[string]any{{"source-id": 2, "field-id": 1000, "name": "name", "transform": "identity"}},
			rec:  idNameRecord(ptr("null"), nil, ptr("a"), nil, ptr("null")),
			want: 2,
		},
		"null-truncate": {
			sc:   idName(iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.PrimitiveTypes.String}),
			spec: []map[string]any{{"source-id": 2, "field-id": 1000, "name": "name_t", "transform": "truncate[4]"}},
			rec:  idNameRecord(ptr("nullable"), nil, ptr("abcdef"), ptr("null")),
			want: 2,
		},
		"null-parent": {
			sc: idName(iceberg.NestedField{ID: 2, Name: "addr", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{
				{ID: 3, Name: "city", Type: iceberg.PrimitiveTypes.String},
			}}}),
			spec: []map[string]any{{"source-id": 3, "field-id": 1000, "name": "city", "transform": "identity"}},
			rec: func(t *testing.T, as *arrow.Schema) arrow.RecordBatch {
				// Rows: addr {city: x}; addr null (its city slot still "y");
				// addr {city: null}. Partitions: x and null.
				ib := array.NewInt64Builder(memory.DefaultAllocator)
				defer ib.Release()
				ib.AppendValues([]int64{1, 2, 3}, nil)
				ids := ib.NewArray()
				defer ids.Release()
				city := stringsColumn(ptr("x"), ptr("y"), nil)
				defer city.Release()
				valid := memory.NewResizableBuffer(memory.DefaultAllocator)
				valid.Resize(1)
				valid.Bytes()[0] = 0b101
				defer valid.Release()
				st := as.Field(1).Type.(*arrow.StructType)
				addr, err := array.NewStructArrayWithFieldsAndNulls([]arrow.Array{city}, st.Fields(), valid, 1, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer addr.Release()
				return array.NewRecordBatch(as, []arrow.Array{ids, addr}, 3)
			},
			want: 2,
		},
	}
	for name, c := range cases {
		e.createTable(name, 2, c.sc, c.spec)
		tbl, _ := e.tableIO(name)
		as, err := table.SchemaToArrowSchema(tbl.Schema(), nil, false, false)
		if err != nil {
			t.Fatal(err)
		}
		rec := c.rec(t, as)
		pc, err := newPartitionCounter(tbl.Spec(), tbl.Schema(), as, math.MaxInt)
		if err != nil {
			t.Fatal(err)
		}
		if err := pc.add(rec); err != nil {
			t.Fatal(err)
		}
		files := 0
		batches := func(yield func(arrow.RecordBatch, error) bool) { yield(rec, nil) }
		for _, err := range table.WriteRecords(context.Background(), tbl, as, batches) {
			if err != nil {
				t.Fatal(err)
			}
			files++
		}
		if len(pc.seen) != files || files != c.want {
			t.Errorf("%s: counted %d partitions, iceberg-go wrote %d files, want %d", name, len(pc.seen), files, c.want)
		}
	}
}

// TestCountPartitionsErrors: only the limit is reported as too many
// partitions; any other counter error is passed on as it is.
func TestCountPartitionsErrors(t *testing.T) {
	sc := iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true})
	as, err := table.SchemaToArrowSchema(sc, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	spec := iceberg.NewPartitionSpec(iceberg.PartitionField{SourceIDs: []int{1}, FieldID: 1000, Name: "id", Transform: iceberg.IdentityTransform{}})
	batch := func() arrow.RecordBatch {
		ib := array.NewInt64Builder(memory.DefaultAllocator)
		defer ib.Release()
		ib.AppendValues([]int64{1, 2, 3}, nil)
		ids := ib.NewArray()
		defer ids.Release()
		return array.NewRecordBatch(as, []arrow.Array{ids}, 3)
	}
	run := func(pc *partitionCounter) (error, bool) {
		over := false
		var got error
		for _, err := range countPartitions(pc, func(yield func(arrow.RecordBatch, error) bool) { yield(batch(), nil) }, func() { over = true }) {
			got = err
		}
		return got, over
	}

	pc, err := newPartitionCounter(spec, sc, as, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err, over := run(pc); !errors.Is(err, errTooManyPartitions) || !over {
		t.Errorf("limit: %v, over %v", err, over)
	}

	pc, _ = newPartitionCounter(spec, sc, as, 10)
	pc.fields[0].value = func(arrow.Array, int) any { panic("transform failed") }
	err, over := run(pc)
	if err == nil || errors.Is(err, errTooManyPartitions) || over || !strings.Contains(err.Error(), "transform failed") {
		t.Errorf("other error: %v, over %v", err, over)
	}
}
