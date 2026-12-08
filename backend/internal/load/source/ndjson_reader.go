package source

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

// jconv appends JSON values to a builder of one target type. Every call
// appends exactly one value (null when it cannot convert), so nested
// builders stay aligned whatever the input.
type jconv struct {
	typ      iceberg.Type
	path     string // file column path for row errors
	text     textConv
	isString bool
	isBool   bool
	// variant: any JSON value; geo: WKT or hex WKB strings and GeoJSON
	// objects, read with enc (ColumnMapping.Encoding at the top level).
	variant bool
	geo     bool
	enc     string
	// struct
	fields []jfield
	byName map[string]int
	byFold map[string]int
	// list
	elem    *jconv
	elemReq bool
	// map
	key, val *jconv
	valReq   bool
}

type jfield struct {
	name     string
	conv     *jconv
	required bool
}

func newJConv(t iceberg.Type, path string) (*jconv, error) {
	c := &jconv{typ: t, path: path}
	switch t := t.(type) {
	case *iceberg.StructType:
		c.byName, c.byFold = map[string]int{}, map[string]int{}
		for i, f := range t.FieldList {
			fc, err := newJConv(f.Type, path+"."+f.Name)
			if err != nil {
				return nil, err
			}
			c.fields = append(c.fields, jfield{name: f.Name, conv: fc, required: f.Required})
			c.byName[f.Name] = i
			if _, ok := c.byFold[strings.ToLower(f.Name)]; !ok {
				c.byFold[strings.ToLower(f.Name)] = i
			}
		}
	case *iceberg.ListType:
		ec, err := newJConv(t.Element, path+".element")
		if err != nil {
			return nil, err
		}
		c.elem, c.elemReq = ec, t.ElementRequired
	case *iceberg.MapType:
		kc, err := newJConv(t.KeyType, path+".key")
		if err != nil {
			return nil, err
		}
		vc, err := newJConv(t.ValueType, path+".value")
		if err != nil {
			return nil, err
		}
		c.key, c.val, c.valReq = kc, vc, t.ValueRequired
	case iceberg.VariantType:
		c.variant = true
	case iceberg.GeometryType, iceberg.GeographyType:
		c.geo = true
	default:
		conv, err := textConverter(t, nil)
		if err != nil {
			return nil, err
		}
		c.text = conv
		_, c.isString = t.(iceberg.StringType)
		_, c.isBool = t.(iceberg.BooleanType)
	}
	return c, nil
}

// rowFail records a row error for the line being converted.
type rowFail interface {
	fail(col, msg string)
}

func (c *jconv) mismatch(b array.Builder, v *jval, f rowFail, want string) {
	f.fail(c.path, fmt.Sprintf("is a JSON %s, not %s", v.kind, want))
	b.AppendNull()
}

func (c *jconv) append(b array.Builder, v *jval, f rowFail) {
	if v == nil || v.kind == jNull {
		b.AppendNull()
		return
	}
	switch {
	case c.byName != nil: // struct
		if v.kind != jObject {
			c.mismatch(b, v, f, "an object")
			return
		}
		sb := b.(*array.StructBuilder)
		sb.Append(true)
		slots := make([]*jval, len(c.fields))
		for i, k := range v.keys {
			j, ok := c.byName[k]
			if !ok {
				j, ok = c.byFold[strings.ToLower(k)]
			}
			if ok {
				slots[j] = &v.vals[i] // the last duplicate wins
			}
		}
		for j := range c.fields {
			fd := &c.fields[j]
			fd.conv.append(sb.FieldBuilder(j), slots[j], f)
			if fd.required && (slots[j] == nil || slots[j].kind == jNull) {
				f.fail(fd.conv.path, "required field is null")
			}
		}
	case c.elem != nil:
		if v.kind != jArray {
			c.mismatch(b, v, f, "an array")
			return
		}
		lb := b.(*array.ListBuilder)
		lb.Append(true)
		vb := lb.ValueBuilder()
		for i := range v.vals {
			e := &v.vals[i]
			c.elem.append(vb, e, f)
			if c.elemReq && e.kind == jNull {
				f.fail(c.elem.path, "required list element is null")
			}
		}
	case c.key != nil:
		if v.kind != jObject {
			c.mismatch(b, v, f, "an object")
			return
		}
		mb := b.(*array.MapBuilder)
		mb.Append(true)
		kb, ib := mb.KeyBuilder(), mb.ItemBuilder()
		for i, k := range v.keys {
			key := jval{kind: jString, s: k}
			c.key.append(kb, &key, f)
			e := &v.vals[i]
			c.val.append(ib, e, f)
			if c.valReq && e.kind == jNull {
				f.fail(c.val.path, "required map value is null")
			}
		}
	case c.variant:
		val, err := variantFromJSON(v.jsonText())
		if err != nil { // a JSON null was handled above
			f.fail(c.path, badValue(v.text(), err.Error()).Error())
			b.AppendNull()
			return
		}
		if err := appendVariant(b, val); err != nil {
			f.fail(c.path, err.Error())
			b.AppendNull()
		}
	case c.geo:
		var w []byte
		var err error
		switch {
		case v.kind == jString:
			w, err = geoFromText(v.s, c.enc)
		case v.kind == jObject && (c.enc == GeoAuto || c.enc == GeoGeoJSON):
			w, err = geoFromGeoJSON(v.raw)
		default:
			c.mismatch(b, v, f, "a geometry (WKT or hex WKB text, or a GeoJSON object)")
			return
		}
		if err == nil {
			err = appendWKB(b, w)
		}
		if err != nil {
			f.fail(c.path, badValue(v.text(), err.Error()).Error())
			b.AppendNull()
		}
	case c.isString:
		b.(*array.StringBuilder).Append(v.text())
	case v.kind == jObject || v.kind == jArray:
		c.mismatch(b, v, f, "a "+c.typ.String())
	case c.isBool && v.kind == jBool:
		b.(*array.BooleanBuilder).Append(v.b)
	default:
		s := v.s
		if v.kind == jBool {
			s = v.text()
		}
		if err := c.text(b, s); err != nil {
			f.fail(c.path, err.Error())
			b.AppendNull()
		}
	}
}

type ndPlan struct {
	name     string // table column
	key      string // top-level key, "" for none
	conv     *jconv
	required bool
}

// ndjsonReader streams NDJSON objects as record batches of the target
// schema.
type ndjsonReader struct {
	refs      atomic.Int64
	ctx       context.Context
	schema    *arrow.Schema
	bld       *array.RecordBuilder
	mem       memory.Allocator
	lr        *lineReader
	maxDepth  int
	plans     []ndPlan
	byKey     map[string][]int
	slots     []*jval
	batchRows int
	cur       arrow.RecordBatch
	err       error
	done      bool
	row       int64
	sink      errSink
	skipper
}

func openNDJSON(ctx context.Context, opts Options, in Input, target *iceberg.Schema, mapping []ColumnMapping, mem memory.Allocator, lim Limits, batchRows int) (array.RecordReader, error) {
	if in.Reader == nil {
		return nil, fmt.Errorf("NDJSON input needs a Reader")
	}
	outSchema, err := targetArrowSchema(target, opts.TableProperties)
	if err != nil {
		return nil, err
	}
	// The keys are only known line by line: check the mapping itself, and
	// leave value types to the per-value conversion (row errors).
	srcOf := map[string]string{}
	encOf := map[string]string{}
	var fileFields []iceberg.NestedField
	seen := map[string]bool{}
	for _, m := range mapping {
		srcOf[m.Table] = m.File
		encOf[m.Table] = m.Encoding
		if m.File == "" || seen[m.File] {
			continue
		}
		seen[m.File] = true
		if f, ok := target.FindFieldByName(m.Table); ok {
			fileFields = append(fileFields, iceberg.NestedField{ID: f.ID, Name: m.File, Type: f.Type}) // the table's ids: nested types keep theirs, so none collide
		}
	}
	if err := blocking(checkMapping(target, iceberg.NewSchema(0, fileFields...), nil, mapping)); err != nil {
		return nil, err
	}
	rd, _, err := decompress(in.Reader, lim.MaxInflated, false)
	if err != nil {
		return nil, err
	}
	r := &ndjsonReader{ctx: ctx, schema: outSchema, mem: mem, lr: newLineReader(rd, lim.MaxFieldBytes),
		maxDepth: lim.MaxNestedDepth, byKey: map[string][]int{}, batchRows: batchRows, skipper: newSkipper(opts)}
	r.sink.skip = r.skipper.on
	for i, f := range target.Fields() {
		p := ndPlan{name: f.Name, key: srcOf[f.Name], required: f.Required}
		if p.key != "" {
			if p.conv, err = newJConv(f.Type, p.key); err != nil {
				return nil, err
			}
			if p.conv.geo {
				if !ValidGeoEncoding(encOf[f.Name]) {
					return nil, fmt.Errorf("%w: unknown geometry encoding %q", ErrMapping, encOf[f.Name])
				}
				p.conv.enc = encOf[f.Name]
			}
			r.byKey[p.key] = append(r.byKey[p.key], i)
		}
		r.plans = append(r.plans, p)
	}
	r.slots = make([]*jval, len(r.plans))
	r.bld = array.NewRecordBuilder(mem, outSchema)
	r.refs.Store(1)
	return r, nil
}

func (r *ndjsonReader) Retain()                        { r.refs.Add(1) }
func (r *ndjsonReader) Schema() *arrow.Schema          { return r.schema }
func (r *ndjsonReader) Err() error                     { return r.err }
func (r *ndjsonReader) RecordBatch() arrow.RecordBatch { return r.cur }

// Record is the deprecated name of RecordBatch.
func (r *ndjsonReader) Record() arrow.RecordBatch { return r.cur }

func (r *ndjsonReader) Release() {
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

// lineFail attributes row errors to the current line.
type lineFail struct {
	r    *ndjsonReader
	line int64
}

func (l lineFail) fail(col, msg string) {
	l.r.sink.add(RowError{Line: l.line, Row: l.r.row, Column: col, Message: msg})
}

// convertLine appends one non-blank line as a row. A line that is not a
// JSON object is a row error (its row is all nulls); only values nested
// too deeply fail the load (ErrLimit).
func (r *ndjsonReader) convertLine(line []byte) error {
	r.row++
	lf := lineFail{r: r, line: r.lr.line}
	v, problem, err := parseLine(line, r.maxDepth)
	if err != nil {
		if errors.Is(err, errTooDeep) {
			return fmt.Errorf("%w: line %d nests values more than %d levels deep", ErrLimit, lf.line, r.maxDepth)
		}
		return fmt.Errorf("%w: line %d: %v", ErrFormat, lf.line, err)
	}
	if problem != "" {
		lf.fail("", problem)
		for i := range r.plans {
			r.bld.Field(i).AppendNull()
		}
		return nil
	}
	clear(r.slots)
	for i, k := range v.keys {
		for _, j := range r.byKey[k] {
			r.slots[j] = &v.vals[i] // the last duplicate wins
		}
	}
	for i := range r.plans {
		p := &r.plans[i]
		b := r.bld.Field(i)
		if p.conv == nil {
			if p.required {
				lf.fail(p.name, "required column has no file column")
			}
			b.AppendNull()
			continue
		}
		val := r.slots[i]
		p.conv.append(b, val, lf)
		if p.required && (val == nil || val.kind == jNull) {
			lf.fail(p.key, "value is null but table column `"+p.name+"` is required")
		}
	}
	return nil
}

func (r *ndjsonReader) Next() bool {
	if r.cur != nil {
		r.cur.Release()
		r.cur = nil
	}
	if r.bld == nil {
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
func (r *ndjsonReader) fillBatch() bool {
	rows, bytes := 0, 0
	first := r.row + 1
	for rows < r.batchRows && bytes < maxBatchBytes {
		line, ok, err := r.lr.next()
		if err != nil {
			return r.stop(err)
		}
		if !ok {
			r.done = true
			break
		}
		if err := checkText(line, r.lr.line); err != nil {
			return r.stop(err)
		}
		if isBlank(line) {
			continue
		}
		if err := r.convertLine(line); err != nil {
			return r.stop(err)
		}
		bytes += len(line)
		rows++
		if rows&1023 == 0 {
			if err := r.ctx.Err(); err != nil {
				return r.stop(err)
			}
		}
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

func (r *ndjsonReader) stop(err error) bool {
	r.err = err
	r.done = true
	if r.bld != nil {
		rec := r.bld.NewRecordBatch()
		rec.Release()
	}
	return false
}
