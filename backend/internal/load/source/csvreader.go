package source

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// targetArrowSchema is the Arrow schema iceberg-go expects for appends
// (table.SchemaToArrowSchema(target, nil, true, false), with the table's
// properties for projjson CRS references).
func targetArrowSchema(target *iceberg.Schema, props map[string]string) (*arrow.Schema, error) {
	sc, err := table.SchemaToArrowSchemaWithOptions(target, table.ArrowSchemaOptions{IncludeFieldIDs: true, TableProperties: props})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMapping, err)
	}
	return sc, nil
}

type csvPlan struct {
	name     string // table column
	src      int    // file column index, -1: none
	srcName  string
	conv     textConv
	required bool
	isString bool
	typ      string // the table column's type, for messages
}

// csvReader streams CSV rows as record batches of the target schema.
type csvReader struct {
	refs      atomic.Int64
	ctx       context.Context
	schema    *arrow.Schema
	bld       *array.RecordBuilder
	sc        *csvScanner
	cfg       csvConfig
	plans     []csvPlan
	width     int
	batchRows int
	cur       arrow.RecordBatch
	err       error
	done      bool
	row       int64
	sink      errSink
	skipper
	mem memory.Allocator
}

func openCSV(ctx context.Context, opts Options, in Input, target *iceberg.Schema, mapping []ColumnMapping, mem memory.Allocator, lim Limits, batchRows int) (array.RecordReader, error) {
	if in.Reader == nil {
		return nil, fmt.Errorf("CSV input needs a Reader")
	}
	cfg, err := opts.CSV.config()
	if err != nil {
		return nil, err
	}
	outSchema, err := targetArrowSchema(target, opts.TableProperties)
	if err != nil {
		return nil, err
	}
	rd, _, err := decompress(in.Reader, lim.MaxInflated, false)
	if err != nil {
		return nil, err
	}
	r := &csvReader{ctx: ctx, schema: outSchema, cfg: cfg, batchRows: batchRows, skipper: newSkipper(opts), mem: mem}
	r.sink.skip = r.skipper.on
	r.sc = newCSVScanner(rd, &r.cfg, lim)

	// The first record fixes the width (and the names, with a header).
	ok, err := r.sc.next()
	if err != nil {
		if p, isP := isRowProblem(err); isP {
			return nil, &RowErrors{Errors: []RowError{p.RowError}}
		}
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: the file is empty", ErrFormat)
	}
	r.width = r.sc.numFields()
	var header []string
	if cfg.header {
		header = make([]string, r.width)
		for i := range header {
			header[i] = r.sc.field(i)
		}
	}
	names, _ := columnNames(header, r.width)
	// CSV values are text: CheckMapping sees every file column as string.
	fileFields := make([]iceberg.NestedField, len(names))
	for i, n := range names {
		fileFields[i] = iceberg.NestedField{ID: i + 1, Name: n, Type: iceberg.PrimitiveTypes.String}
	}
	if err := blocking(checkMapping(target, iceberg.NewSchema(0, fileFields...), names, mapping)); err != nil {
		return nil, err
	}
	idx := map[string]int{}
	for i, n := range names {
		idx[n] = i
	}
	srcOf := map[string]string{}
	encOf := map[string]string{}
	for _, m := range mapping {
		srcOf[m.Table] = m.File
		encOf[m.Table] = m.Encoding
	}
	for _, f := range target.Fields() {
		p := csvPlan{name: f.Name, src: -1, required: f.Required}
		if i, ok := idx[srcOf[f.Name]]; ok && srcOf[f.Name] != "" {
			p.src, p.srcName = i, names[i]
			if p.conv, err = textConverterEnc(f.Type, &r.cfg, encOf[f.Name]); err != nil {
				return nil, err
			}
			_, p.isString = f.Type.(iceberg.StringType)
			p.typ = f.Type.String()
		}
		r.plans = append(r.plans, p)
	}
	r.bld = array.NewRecordBuilder(mem, outSchema)
	r.refs.Store(1)
	if !cfg.header {
		r.convertRecord() // the first record is data
	}
	return r, nil
}

func (r *csvReader) Retain()                        { r.refs.Add(1) }
func (r *csvReader) Schema() *arrow.Schema          { return r.schema }
func (r *csvReader) Err() error                     { return r.err }
func (r *csvReader) RecordBatch() arrow.RecordBatch { return r.cur }

// Record is the deprecated name of RecordBatch.
func (r *csvReader) Record() arrow.RecordBatch { return r.cur }

func (r *csvReader) Release() {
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

// convertRecord appends the scanner's current record to the builders, or
// records row errors. It returns the text bytes appended.
func (r *csvReader) convertRecord() int {
	r.row++
	line := r.sc.recLine
	if n := r.sc.numFields(); n != r.width {
		r.sink.add(RowError{Line: line, Row: r.row, Message: fmt.Sprintf("the line has %d fields; expected %d", n, r.width)})
		// Keep the columns aligned: skip mode drops the row later.
		for i := range r.plans {
			r.bld.Field(i).AppendNull()
		}
		return 0
	}
	size := len(r.sc.data)
	for i, p := range r.plans {
		b := r.bld.Field(i)
		if p.src < 0 {
			if p.required {
				r.sink.add(RowError{Line: line, Row: r.row, Column: p.name, Message: "required column has no file column"})
			}
			b.AppendNull()
			continue
		}
		v := r.sc.field(p.src)
		if r.cfg.isNull(v, r.sc.quoted[p.src]) {
			if p.required {
				r.sink.add(RowError{Line: line, Row: r.row, Column: p.srcName,
					Message: "value is null but table column `" + p.name + "` is required"})
			}
			b.AppendNull()
			continue
		}
		if v == "" && !p.isString {
			// No null marker matched (or none are set): an empty field
			// in a non-string column is not a value.
			r.sink.add(RowError{Line: line, Row: r.row, Column: p.srcName, Message: "empty value is not a " + p.typ + " (and not a null marker)"})
			b.AppendNull()
			continue
		}
		if err := p.conv(b, v); err != nil {
			r.sink.add(RowError{Line: line, Row: r.row, Column: p.srcName, Message: err.Error()})
			b.AppendNull()
		}
	}
	return size
}

func (r *csvReader) Next() bool {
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

// fillBatch reads up to one batch of rows into r.cur. It returns false at
// the end, on an error (r.done is then set), or when skip mode dropped
// every row of the batch.
func (r *csvReader) fillBatch() bool {
	batchRows := r.batchRows
	bytes := 0
	// Rows already in the builder (the first record without a header).
	rows := 0
	if len(r.plans) > 0 {
		rows = r.bld.Field(0).Len()
	}
	first := r.row - int64(rows) + 1
	for rows < batchRows && bytes < maxBatchBytes {
		ok, err := r.sc.next()
		if err != nil {
			if p, isP := isRowProblem(err); isP {
				// Broken quoting: the reader cannot resynchronise, so this
				// fails the load in skip mode too.
				if r.skipper.on {
					return r.stop(&RowErrors{Errors: []RowError{p.RowError}})
				}
				r.sink.add(p.RowError)
				return r.stop(&RowErrors{Errors: r.sink.errs})
			}
			return r.stop(err)
		}
		if !ok {
			r.done = true
			break
		}
		bytes += r.convertRecord()
		rows++
		if r.sink.full() {
			break
		}
	}
	if len(r.sink.errs) > 0 {
		// The load fails: keep checking rows to the end of this batch for
		// more errors (done above), then stop.
		return r.stop(&RowErrors{Errors: r.sink.errs})
	}
	if rows == 0 {
		r.done = true
		return false
	}
	rec := r.bld.NewRecordBatch()
	if r.skipper.on {
		var err error
		if rec, err = filterBatch(r.mem, rec, first, &r.sink, &r.skipper); err != nil {
			return r.stop(err)
		}
		if rec == nil {
			return false
		}
	}
	r.cur = rec
	return true
}

func (r *csvReader) stop(err error) bool {
	r.err = err
	r.done = true
	if r.bld != nil {
		// Drop half-built rows now rather than at Release.
		rec := r.bld.NewRecordBatch()
		rec.Release()
	}
	return false
}
