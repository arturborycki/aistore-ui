package load

import (
	"context"
	"fmt"
	"reflect"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/iceberg-go"
	icebergio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// Sort order (docs/DATA_LOADING.md §6.1 step 7, Phase 2).
//
// When the table's default sort order is not "unsorted", the loader reads
// the file in windows of up to sortWindowBytes of Arrow data, sorts each
// window by the order's source columns (Arrow sort indices + take), and
// hands the sorted rows to iceberg-go's writer. A data file may claim the
// order (sort_order_id) only when all its rows are sorted, so the claim is
// made only when the whole file fitted in the first window (and the order
// can be reproduced exactly, see planSort); the partitioned writer then runs
// with one fanout worker, so every partition's rows arrive in order and
// each data file, including rolled ones, is a sorted run. A larger file is
// sorted window by window and its data files record no sort order.
//
// Memory: a window costs up to sortWindowBytes for the buffered batches,
// as much again for the sorted copy while take runs, plus 8 bytes of sort
// index per row: about 2 × 32 MiB per load at most, on top of §5's budget.
// Unsorted tables take none of it.

// sortWindowBytes bounds the Arrow data buffered for one sort (a variable
// for tests).
var sortWindowBytes int64 = 32 << 20

// sortSliceRows is the batch size the sorted rows are handed on in (a
// variable for tests).
var sortSliceRows int64 = 16384

// sortPlan is how a load applies a table's sort order.
type sortPlan struct {
	orderID int
	keys    []compute.SortKey
	// exact: sorting by keys orders rows exactly as the table's sort order
	// does, so a sorted file may claim orderID.
	exact    bool
	warnings []source.Warning
}

// sortableType reports whether Arrow can sort a column of t (top-level
// primitives), and whether that order is the Iceberg one (exact).
func sortableType(t iceberg.Type) (sortable, exact bool) {
	switch t.(type) {
	case iceberg.BooleanType, iceberg.Int32Type, iceberg.Int64Type, iceberg.Float32Type, iceberg.Float64Type,
		iceberg.DecimalType, iceberg.DateType, iceberg.TimeType, iceberg.TimestampType, iceberg.TimestampTzType,
		iceberg.TimestampNsType, iceberg.TimestampTzNsType, iceberg.StringType, iceberg.BinaryType, iceberg.FixedType:
		// Strings and binary compare as unsigned bytes (UTF-8 order), floats
		// by IEEE 754 totalOrder (-NaN < -Inf < … < -0 < 0 < … < Inf < NaN),
		// as the spec orders them.
		return true, true
	case iceberg.UUIDType:
		// Arrow compares the 16 bytes unsigned; engines have disagreed about
		// UUID order (Java's UUID.compareTo is signed), so never claim it.
		return true, false
	}
	return false, false
}

// monotonic reports whether transform t never reverses the order of its
// source values (sorting by the source sorts by the result, too).
func monotonic(t iceberg.Transform) bool {
	switch t.(type) {
	case iceberg.TruncateTransform, iceberg.YearTransform, iceberg.MonthTransform, iceberg.DayTransform, iceberg.HourTransform:
		return true
	}
	return false
}

// planSort resolves the table's default sort order against the batches'
// Arrow schema (columns in table schema order). It returns nil for an
// unsorted table. Sort fields that cannot be applied are skipped with a
// warning; then, or for a transform other than identity (a monotonic one is
// fine as the last field), the files never claim the order.
func planSort(meta table.Metadata, sc *arrow.Schema) *sortPlan {
	order := meta.SortOrder()
	if order.IsUnsorted() {
		return nil
	}
	p := &sortPlan{orderID: order.OrderID(), exact: true}
	schema := meta.CurrentSchema()
	fields := schema.Fields()
	notExact := func(msg string) {
		p.exact = false
		p.warnings = append(p.warnings, source.Warning{Message: msg})
	}
	n := order.Len()
	for i, f := range order.Fields() {
		desc := sortFieldName(schema, f)
		if len(f.SourceIDs) != 1 {
			notExact(fmt.Sprintf("sort field %s has more than one source column; it is not applied", desc))
			continue
		}
		idx := -1
		for j, tf := range fields {
			if tf.ID == f.SourceIDs[0] {
				idx = j
			}
		}
		if idx < 0 || idx >= sc.NumFields() || sc.Field(idx).Name != fields[idx].Name {
			notExact(fmt.Sprintf("sort field %s is not on a top-level column; it is not applied", desc))
			continue
		}
		sortable, exact := sortableType(fields[idx].Type)
		if !sortable {
			notExact(fmt.Sprintf("sort field %s is on a %s column, which cannot be sorted; it is not applied", desc, fields[idx].Type))
			continue
		}
		_, identity := f.Transform.(iceberg.IdentityTransform)
		switch {
		case !exact:
			p.exact = false
		case identity:
		case monotonic(f.Transform) && i == n-1:
			// The last field may use an order-preserving transform.
		default:
			notExact(fmt.Sprintf("sort field %s uses the %s transform; rows are sorted by %s, and data files are not marked as sorted", desc, f.Transform, fields[idx].Name))
		}
		key := compute.SortKey{ColumnIndex: idx, Order: compute.SortOrderAscending, NullPlacement: compute.SortNullsAtEnd, FloatTotalOrder: true}
		if f.Direction == table.SortDESC {
			key.Order = compute.SortOrderDescending
		}
		if f.NullOrder == table.NullsFirst {
			key.NullPlacement = compute.SortNullsAtStart
		}
		p.keys = append(p.keys, key)
	}
	if len(p.keys) == 0 {
		p.exact = false
	}
	if !p.exact && len(p.warnings) == 0 {
		p.warnings = append(p.warnings, source.Warning{Message: "the table's sort order cannot be reproduced exactly; rows are sorted, but data files are not marked as sorted"})
	}
	return p
}

// sortWindow holds batches read for one sort.
type sortWindow struct {
	batches []arrow.RecordBatch
	// full: reading stopped at the size bound, so the reader may have more.
	full bool
}

func (w *sortWindow) release() {
	for _, b := range w.batches {
		b.Release()
	}
	w.batches = nil
}

// fillWindow reads batches until the window holds sortWindowBytes or the
// reader ends. rowsRead counts the rows taken from the reader.
func fillWindow(rdr array.RecordReader, rowsRead *atomic.Int64) (*sortWindow, error) {
	w := &sortWindow{}
	var size int64
	for size < sortWindowBytes && rdr.Next() {
		rec := rdr.RecordBatch()
		rec.Retain()
		rowsRead.Add(rec.NumRows())
		size += recordBytes(rec)
		w.batches = append(w.batches, rec)
	}
	if err := rdr.Err(); err != nil {
		w.release()
		return nil, err
	}
	w.full = size >= sortWindowBytes
	return w, nil
}

// sortBatches sorts a window's rows (and releases the window).
func (p *sortPlan) sortBatches(ctx context.Context, sc *arrow.Schema, w *sortWindow) (arrow.Table, error) {
	defer w.release()
	tbl := array.NewTableFromRecords(sc, w.batches)
	defer tbl.Release()
	if len(p.keys) == 0 || tbl.NumRows() < 2 {
		tbl.Retain()
		return tbl, nil
	}
	return compute.SortTable(ctx, tbl, p.keys)
}

// sortedBatches yields the reader's rows sorted window by window, starting
// with first (already read). Every batch is retained for the consumer
// (table.WriteRecords releases what it receives).
func (p *sortPlan) sortedBatches(ctx context.Context, rdr array.RecordReader, first *sortWindow, rowsRead *atomic.Int64) func(yield func(arrow.RecordBatch, error) bool) {
	return func(yield func(arrow.RecordBatch, error) bool) {
		w := first
		defer func() {
			if w != nil {
				w.release()
			}
		}()
		for {
			if w == nil {
				var err error
				if w, err = fillWindow(rdr, rowsRead); err != nil {
					yield(nil, err)
					return
				}
			}
			if len(w.batches) == 0 {
				return
			}
			more := w.full
			sorted, err := p.sortBatches(ctx, rdr.Schema(), w)
			w = nil
			if err != nil {
				yield(nil, fmt.Errorf("sorting the rows by the table's sort order: %w", err))
				return
			}
			tr := array.NewTableReader(sorted, sortSliceRows)
			ok := true
			for ok && tr.Next() {
				rec := tr.RecordBatch()
				rec.Retain()
				ok = yield(rec, nil)
			}
			tr.Release()
			sorted.Release()
			if !ok || !more {
				return
			}
		}
	}
}

// unsortedTable returns tbl with "unsorted" as its default sort order, in
// memory only, for iceberg-go's writer: it would otherwise sort every batch
// again by its own reading of the order (and refuse sort fields on nested
// columns). The loader sorts (sortedBatches) and claims the order itself.
func unsortedTable(tbl *table.Table, fsys icebergio.IO, cat table.CatalogIO) (*table.Table, error) {
	b, err := table.MetadataBuilderFromBase(tbl.Metadata(), tbl.MetadataLocation())
	if err != nil {
		return nil, err
	}
	u := table.UnsortedSortOrder
	if err := b.AddSortOrder(&u); err != nil {
		return nil, err
	}
	if err := b.SetDefaultSortOrderID(-1); err != nil {
		return nil, err
	}
	meta, err := b.Build()
	if err != nil {
		return nil, err
	}
	if !meta.SortOrder().IsUnsorted() {
		return nil, fmt.Errorf("cannot write with the table's sort order turned off")
	}
	return table.New(tbl.Identifier(), meta, tbl.MetadataLocation(), func(context.Context) (icebergio.IO, error) { return fsys, nil }, cat), nil
}

// assignSortOrderID records that the data files are sorted by order id.
// iceberg-go v0.8.0 sets sort_order_id only for its own presorted writes
// and offers no setter on a built DataFile, so this sets its field by
// reflection like assignRowIDs, checked through the accessor
// (TestSortOrderClaimed guards it).
func assignSortOrderID(dfs []iceberg.DataFile, id int) error {
	for _, df := range dfs {
		v := reflect.ValueOf(df)
		if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
			return fmt.Errorf("cannot record the sort order of data file type %T", df)
		}
		sf, ok := v.Elem().Type().FieldByName("SortOrder")
		if !ok || sf.Type != reflect.TypeFor[*int]() || sf.Tag.Get("avro") != "sort_order_id" {
			return fmt.Errorf("cannot record the sort order of data file type %T", df)
		}
		f := v.Elem().FieldByIndex(sf.Index)
		if !f.CanSet() {
			return fmt.Errorf("cannot record the sort order of data file type %T", df)
		}
		sid := id
		f.Set(reflect.ValueOf(&sid))
		if got := df.SortOrderID(); got == nil || *got != id {
			return fmt.Errorf("cannot record the sort order of data file type %T", df)
		}
	}
	return nil
}

// sortFieldName describes a sort field for messages, e.g. "day(ts) desc".
func sortFieldName(schema *iceberg.Schema, f table.SortField) string {
	name := "?"
	if c, ok := schema.FindColumnName(f.FirstSourceID()); ok {
		name = c
	}
	s := name
	if _, identity := f.Transform.(iceberg.IdentityTransform); !identity {
		s = fmt.Sprintf("%s(%s)", f.Transform, name)
	}
	return s + " " + string(f.Direction)
}

// recordBytes is the size of a batch's Arrow buffers.
func recordBytes(rec arrow.RecordBatch) int64 {
	var n int64
	for _, c := range rec.Columns() {
		n += dataBytes(c.Data())
	}
	return n
}

func dataBytes(d arrow.ArrayData) int64 {
	var n int64
	for _, b := range d.Buffers() {
		if b != nil {
			n += int64(b.Len())
		}
	}
	for _, c := range d.Children() {
		n += dataBytes(c)
	}
	if d.DataType().ID() == arrow.DICTIONARY {
		n += dataBytes(d.Dictionary())
	}
	return n
}
