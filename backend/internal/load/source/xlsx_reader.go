package source

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

type xlsxPlan struct {
	name     string // table column
	src      int    // 0-based sheet column, -1: none
	srcName  string
	conv     textConv
	float    int // 32 or 64: numbers go in as stored, not through text
	required bool
}

// xlsxReader streams a worksheet's rows as record batches of the target
// schema. Row errors carry the sheet's row number as both Line and Row.
type xlsxReader struct {
	refs         atomic.Int64
	ctx          context.Context
	schema       *arrow.Schema
	bld          *array.RecordBuilder
	sc           *sheetScanner
	plans        []xlsxPlan
	width        int // the header's width; 0 without a header (no limit)
	vals         []*xcell
	errorsAsNull bool
	batchRows    int
	rows         []int64 // sheet row numbers of the batch being built
	cur          arrow.RecordBatch
	err          error
	done         bool
	sink         errSink
	skipper
	mem memory.Allocator
}

// colIndex parses a generated column name col_K (no header) into K-1.
func colIndex(name string) (int, bool) {
	k, err := strconv.Atoi(strings.TrimPrefix(name, "col_"))
	if !strings.HasPrefix(name, "col_") || err != nil || k < 1 || k > maxExcelColumns {
		return 0, false
	}
	return k - 1, true
}

func openXLSX(ctx context.Context, opts Options, in Input, target *iceberg.Schema, mapping []ColumnMapping, mem memory.Allocator, lim Limits, batchRows int) (array.RecordReader, error) {
	if in.ReaderAt == nil || in.Size <= 0 {
		return nil, fmt.Errorf("Excel input needs random access (ReaderAt and Size)")
	}
	outSchema, err := targetArrowSchema(target, opts.TableProperties)
	if err != nil {
		return nil, err
	}
	book, err := openBook(in.ReaderAt, in.Size, lim, false)
	if err != nil {
		return nil, err
	}
	ref, err := book.sheetByName(opts.XLSX.Sheet)
	if err != nil {
		return nil, err
	}
	sc, err := book.openSheet(ref)
	if err != nil {
		return nil, err
	}
	r := &xlsxReader{ctx: ctx, schema: outSchema, sc: sc, batchRows: batchRows, errorsAsNull: opts.XLSX.ErrorsAsNull,
		skipper: newSkipper(opts), mem: mem}
	r.sink.skip = r.skipper.on

	var names []string
	if opts.XLSX.header() {
		for {
			ok, err := sc.next()
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fmt.Errorf("%w: sheet %q has no values", ErrFormat, ref.name)
			}
			if hasValue(sc.cells) {
				break
			}
		}
		r.width = lastValueColumn(sc.cells) + 1
		if r.width > lim.MaxColumns {
			return nil, fmt.Errorf("%w: the header has %d columns; at most %d are accepted", ErrLimit, r.width, lim.MaxColumns)
		}
		text := make([]string, r.width)
		for _, c := range sc.cells {
			if c.kind != cellEmpty {
				text[c.col] = c.text
			}
		}
		names, _ = columnNames(text, r.width)
	} else {
		n := 0
		for _, m := range mapping {
			if k, ok := colIndex(m.File); ok {
				n = max(n, k+1)
			}
		}
		if n > lim.MaxColumns {
			return nil, fmt.Errorf("%w: the mapping reads column %d; at most %d columns are accepted", ErrLimit, n, lim.MaxColumns)
		}
		names, _ = columnNames(nil, n)
	}
	// Cells are read as text (and numbers), like CSV fields: CheckMapping
	// sees every sheet column as string.
	fileFields := make([]iceberg.NestedField, len(names))
	idx := map[string]int{}
	for i, n := range names {
		fileFields[i] = iceberg.NestedField{ID: i + 1, Name: n, Type: iceberg.PrimitiveTypes.String}
		idx[n] = i
	}
	if err := blocking(checkMapping(target, iceberg.NewSchema(0, fileFields...), names, mapping)); err != nil {
		return nil, err
	}
	srcOf := map[string]string{}
	encOf := map[string]string{}
	for _, m := range mapping {
		srcOf[m.Table] = m.File
		encOf[m.Table] = m.Encoding
	}
	maxSrc := -1
	for _, f := range target.Fields() {
		p := xlsxPlan{name: f.Name, src: -1, required: f.Required}
		if i, ok := idx[srcOf[f.Name]]; ok && srcOf[f.Name] != "" {
			p.src, p.srcName = i, names[i]
			maxSrc = max(maxSrc, i)
			if p.conv, err = textConverterEnc(f.Type, isoConfig, encOf[f.Name]); err != nil {
				return nil, err
			}
			switch f.Type.(type) {
			case iceberg.Float64Type:
				p.float = 64
			case iceberg.Float32Type:
				p.float = 32
			}
		}
		r.plans = append(r.plans, p)
	}
	r.vals = make([]*xcell, maxSrc+1)
	r.bld = array.NewRecordBuilder(mem, outSchema)
	r.refs.Store(1)
	return r, nil
}

func (r *xlsxReader) Retain()                        { r.refs.Add(1) }
func (r *xlsxReader) Schema() *arrow.Schema          { return r.schema }
func (r *xlsxReader) Err() error                     { return r.err }
func (r *xlsxReader) RecordBatch() arrow.RecordBatch { return r.cur }

// Record is the deprecated name of RecordBatch.
func (r *xlsxReader) Record() arrow.RecordBatch { return r.cur }

func (r *xlsxReader) Release() {
	if r.refs.Add(-1) == 0 {
		if r.cur != nil {
			r.cur.Release()
			r.cur = nil
		}
		if r.bld != nil {
			r.bld.Release()
			r.bld = nil
		}
	}
}

// convertRow appends the scanner's row to the builders, or records row
// errors. It returns the text bytes appended.
func (r *xlsxReader) convertRow() int {
	line := r.sc.row
	r.rows = append(r.rows, line)
	clear(r.vals)
	size := 0
	for i := range r.sc.cells {
		c := &r.sc.cells[i]
		if r.width > 0 && c.col >= r.width {
			if c.kind != cellEmpty {
				r.sink.add(RowError{Line: line, Row: line, Message: fmt.Sprintf("cell %s%d holds a value to the right of the header's last column", columnLetters(c.col), line)})
			}
			continue
		}
		if c.col < len(r.vals) {
			r.vals[c.col] = c
			size += len(c.text)
		}
	}
	for i, p := range r.plans {
		b := r.bld.Field(i)
		var c *xcell
		if p.src >= 0 {
			c = r.vals[p.src]
		}
		if c != nil && c.kind == cellError && !r.errorsAsNull {
			r.sink.add(RowError{Line: line, Row: line, Column: p.srcName, Message: "cell " + columnLetters(p.src) + strconv.FormatInt(line, 10) + " holds the Excel error " + quoteValue(c.text)})
			b.AppendNull()
			continue
		}
		if c == nil || c.kind == cellEmpty || c.kind == cellError {
			if p.required {
				msg := "value is null but table column `" + p.name + "` is required"
				if p.src < 0 {
					msg = "required column has no file column"
				}
				r.sink.add(RowError{Line: line, Row: line, Column: cmpOr(p.srcName, p.name), Message: msg})
			}
			b.AppendNull()
			continue
		}
		switch {
		case c.kind == cellInvalid:
			r.sink.add(RowError{Line: line, Row: line, Column: p.srcName, Message: "cell " + columnLetters(p.src) + strconv.FormatInt(line, 10) + ": " + c.text})
			b.AppendNull()
			continue
		case c.kind == cellNumber && p.float == 64:
			b.(*array.Float64Builder).Append(c.num)
			continue
		case c.kind == cellNumber && p.float == 32:
			if math.Abs(c.num) > math.MaxFloat32 {
				r.sink.add(RowError{Line: line, Row: line, Column: p.srcName, Message: badValue(c.text, "is out of range for float").Error()})
				b.AppendNull()
				continue
			}
			b.(*array.Float32Builder).Append(float32(c.num))
			continue
		}
		if err := p.conv(b, c.text); err != nil {
			r.sink.add(RowError{Line: line, Row: line, Column: p.srcName, Message: err.Error()})
			b.AppendNull()
		}
	}
	return size
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (r *xlsxReader) Next() bool {
	if r.cur != nil {
		r.cur.Release()
		r.cur = nil
	}
	if r.done || r.bld == nil {
		return false
	}
	for !r.done {
		if err := r.ctx.Err(); err != nil {
			return r.stop(err)
		}
		if r.fillBatch() {
			return true
		}
	}
	return false
}

func (r *xlsxReader) fillBatch() bool {
	rows, bytes := 0, 0
	r.rows = r.rows[:0]
	for rows < r.batchRows && bytes < maxBatchBytes {
		ok, err := r.sc.next()
		if err != nil {
			return r.stop(err)
		}
		if !ok {
			r.done = true
			break
		}
		if !hasValue(r.sc.cells) {
			continue
		}
		bytes += r.convertRow()
		rows++
		if r.sink.full() {
			break
		}
	}
	if len(r.sink.errs) > 0 {
		return r.stop(&RowErrors{Errors: r.sink.errs})
	}
	if rows == 0 {
		r.done = true
		return false
	}
	rec := r.bld.NewRecordBatch()
	if r.skipper.on {
		bad := r.sink.takeBad()
		if len(bad) > 0 {
			if fail := r.skipper.absorb(bad); fail != nil {
				rec.Release()
				return r.stop(fail)
			}
			drop := make([]int, len(bad))
			for i, e := range bad {
				drop[i] = sort.Search(len(r.rows), func(k int) bool { return r.rows[k] >= e.Row })
			}
			kept, err := keepRows(r.mem, rec.Schema(), rec.Columns(), int(rec.NumRows()), drop)
			rec.Release()
			if err != nil {
				return r.stop(err)
			}
			if kept == nil {
				return false
			}
			rec = kept
		}
	}
	r.cur = rec
	return true
}

func (r *xlsxReader) stop(err error) bool {
	r.err = err
	r.done = true
	if r.bld != nil {
		rec := r.bld.NewRecordBatch()
		rec.Release()
	}
	return false
}
