package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/metadata"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/arrow-go/v18/parquet/schema"
	"github.com/apache/iceberg-go"
	geoarrow "github.com/geoarrow/geoarrow-go"
)

// Page size bounds for reading untrusted Parquet (§8).
const (
	maxCompressedPage   = 64 << 20
	maxUncompressedPage = 128 << 20
	parquetReadBuffer   = 1 << 20
)

// pqColumn is one top-level Parquet column as the loader sees it.
type pqColumn struct {
	name  string // unique (deduplicated) name
	index int    // position in the file's top-level fields
	typ   iceberg.Type
}

// pqSchema maps a Parquet file's columns to Iceberg types (§4.2). Columns
// of unsupported types are left out with a warning.
func pqSchema(meta *metadata.FileMetaData, formatVersion int) (_ []pqColumn, _ *iceberg.Schema, _ []Warning, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: unreadable Parquet schema: %v", ErrFormat, r)
		}
	}()
	props := pqarrow.ArrowReadProperties{}
	man, err := pqarrow.NewSchemaManifest(meta.Schema, meta.KeyValueMetadata(), &props)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: unreadable Parquet schema: %v", ErrFormat, err)
	}
	m := &pqMapper{descr: meta.Schema, fv: formatVersion}
	raw := make([]string, len(man.Fields))
	for i, f := range man.Fields {
		raw[i] = f.Field.Name
	}
	names, warns := columnNames(raw, len(raw))
	m.warns = warns
	var cols []pqColumn
	var fields []iceberg.NestedField
	for i := range man.Fields {
		t, why := m.typeOf(&man.Fields[i], names[i])
		if why != "" {
			m.warn(names[i], fmt.Sprintf("column `%s`: %s; it is not loaded", names[i], why))
			continue
		}
		cols = append(cols, pqColumn{name: names[i], index: i, typ: t})
		fields = append(fields, iceberg.NestedField{Name: names[i], Type: t})
	}
	next := len(fields) + 1
	for i := range fields {
		fields[i].ID = i + 1
		fields[i].Type = assignIDs(fields[i].Type, &next)
		cols[i].typ = fields[i].Type
	}
	return cols, iceberg.NewSchema(0, fields...), m.warns, nil
}

type pqMapper struct {
	descr *schema.Schema
	fv    int
	warns []Warning
}

func (m *pqMapper) warn(col, msg string) {
	m.warns = append(m.warns, Warning{Column: col, Message: msg})
}

// warnType is warn for a warning about the type inferred (Warning.Inference).
func (m *pqMapper) warnType(col, msg string) {
	m.warns = append(m.warns, Warning{Column: col, Message: msg, Inference: true})
}

// typeOf maps one field; nested ids are 0 until assignIDs.
func (m *pqMapper) typeOf(sf *pqarrow.SchemaField, path string) (iceberg.Type, string) {
	dt := sf.Field.Type
	if d, ok := dt.(*arrow.DictionaryType); ok {
		dt = d.ValueType
	}
	switch dt.ID() {
	case arrow.BOOL:
		return iceberg.PrimitiveTypes.Bool, ""
	case arrow.INT8, arrow.INT16, arrow.INT32, arrow.UINT8, arrow.UINT16:
		return iceberg.PrimitiveTypes.Int32, ""
	case arrow.INT64, arrow.UINT32:
		return iceberg.PrimitiveTypes.Int64, ""
	case arrow.UINT64:
		m.warn(path, fmt.Sprintf("column `%s`: unsigned 64-bit integers load as long; values above 2^63-1 fail the load", path))
		return iceberg.PrimitiveTypes.Int64, ""
	case arrow.FLOAT16, arrow.FLOAT32:
		return iceberg.PrimitiveTypes.Float32, ""
	case arrow.FLOAT64:
		return iceberg.PrimitiveTypes.Float64, ""
	case arrow.DECIMAL32, arrow.DECIMAL64, arrow.DECIMAL128, arrow.DECIMAL256:
		d := dt.(arrow.DecimalType)
		if d.GetPrecision() > 38 || d.GetScale() < 0 || d.GetScale() > d.GetPrecision() {
			m.warn(path, fmt.Sprintf("column `%s`: decimal(%d, %d) does not fit an Iceberg decimal; typed as string", path, d.GetPrecision(), d.GetScale()))
			return iceberg.PrimitiveTypes.String, ""
		}
		return iceberg.MustDecimalTypeOf(int(d.GetPrecision()), int(d.GetScale())), ""
	case arrow.STRING, arrow.LARGE_STRING, arrow.STRING_VIEW:
		return iceberg.PrimitiveTypes.String, ""
	case arrow.BINARY, arrow.LARGE_BINARY, arrow.BINARY_VIEW:
		if c := m.leafColumn(sf); c != nil {
			if _, isJSON := c.LogicalType().(schema.JSONLogicalType); isJSON {
				return iceberg.PrimitiveTypes.String, "" // JSON text (UTF-8)
			}
		}
		return iceberg.PrimitiveTypes.Binary, ""
	case arrow.FIXED_SIZE_BINARY:
		if m.isUUID(sf) {
			return iceberg.PrimitiveTypes.UUID, ""
		}
		w := dt.(*arrow.FixedSizeBinaryType).ByteWidth
		if w <= 0 {
			return nil, "zero-width fixed binary is not supported"
		}
		return iceberg.MustFixedTypeOf(w), ""
	case arrow.EXTENSION:
		name := dt.(arrow.ExtensionType).ExtensionName()
		switch {
		case name == "arrow.uuid":
			return iceberg.PrimitiveTypes.UUID, ""
		case name == jsonExtension:
			return iceberg.PrimitiveTypes.String, ""
		case extensions.IsVariantExtensionName(name):
			if m.fv < 3 {
				return nil, "a VARIANT column needs a format version 3 table (variant)"
			}
			return iceberg.VariantType{}, ""
		case name == geoarrow.ExtensionNameWKB:
			return m.geoType(sf, path)
		}
		return nil, "the Arrow extension type " + name + " is not supported"
	case arrow.DATE32, arrow.DATE64:
		return iceberg.PrimitiveTypes.Date, ""
	case arrow.TIME32:
		return iceberg.PrimitiveTypes.Time, ""
	case arrow.TIME64:
		if dt.(*arrow.Time64Type).Unit == arrow.Nanosecond {
			m.warn(path, fmt.Sprintf("column `%s`: TIME(NANOS) is truncated to microseconds (Iceberg time)", path))
		}
		return iceberg.PrimitiveTypes.Time, ""
	case arrow.TIMESTAMP:
		ts := dt.(*arrow.TimestampType)
		if m.isInt96(sf) {
			m.warn(path, fmt.Sprintf("column `%s`: INT96 timestamps (old Spark/Impala files) load as timestamp, in microseconds", path))
			return iceberg.PrimitiveTypes.Timestamp, ""
		}
		tz := ts.TimeZone != ""
		if ts.Unit == arrow.Nanosecond {
			if m.fv >= 3 {
				if tz {
					return iceberg.PrimitiveTypes.TimestampTzNs, ""
				}
				return iceberg.PrimitiveTypes.TimestampNs, ""
			}
			m.warn(path, fmt.Sprintf("column `%s`: TIMESTAMP(NANOS) needs a v3 table (timestamp_ns); on a v%d table it loads as %s, truncated to microseconds", path, max(m.fv, 1), map[bool]string{true: "timestamptz", false: "timestamp"}[tz]))
		}
		if tz {
			return iceberg.PrimitiveTypes.TimestampTz, ""
		}
		return iceberg.PrimitiveTypes.Timestamp, ""
	case arrow.NULL:
		if m.fv >= 3 {
			m.warnType(path, fmt.Sprintf("column `%s`: the file stores only nulls; typed as unknown, which must be retyped before data can be loaded", path))
			return iceberg.PrimitiveTypes.Unknown, ""
		}
		m.warnType(path, fmt.Sprintf("column `%s`: the file stores only nulls; typed as string", path))
		return iceberg.PrimitiveTypes.String, ""
	case arrow.LIST, arrow.LARGE_LIST, arrow.FIXED_SIZE_LIST:
		if len(sf.Children) != 1 {
			return nil, "malformed list"
		}
		et, why := m.typeOf(&sf.Children[0], path+".element")
		if why != "" {
			return nil, why
		}
		return &iceberg.ListType{Element: et}, ""
	case arrow.MAP:
		// pqarrow: a map has one child, the key_value struct.
		kv := sf.Children
		if len(kv) == 1 && len(kv[0].Children) == 2 {
			kv = kv[0].Children
		}
		if len(kv) != 2 {
			return nil, "malformed map"
		}
		kt, why := m.typeOf(&kv[0], path+".key")
		if why != "" {
			return nil, why
		}
		if isNested(kt) {
			return nil, "map keys must be primitive"
		}
		vt, why := m.typeOf(&kv[1], path+".value")
		if why != "" {
			return nil, why
		}
		return &iceberg.MapType{KeyType: kt, ValueType: vt}, ""
	case arrow.STRUCT:
		raw := make([]string, len(sf.Children))
		for i := range sf.Children {
			raw[i] = sf.Children[i].Field.Name
		}
		names, _ := columnNames(raw, len(raw))
		fields := make([]iceberg.NestedField, len(sf.Children))
		for i := range sf.Children {
			t, why := m.typeOf(&sf.Children[i], path+"."+names[i])
			if why != "" {
				return nil, why
			}
			fields[i] = iceberg.NestedField{Name: names[i], Type: t}
		}
		if len(fields) == 0 {
			return nil, "empty struct"
		}
		return &iceberg.StructType{FieldList: fields}, ""
	}
	return nil, "the Parquet type " + dt.String() + " is not supported"
}

// geoType maps a Parquet GEOMETRY or GEOGRAPHY column to the Iceberg type
// with the same CRS and edges. On a v1/v2 table, or with a CRS that refers
// to PROJJSON metadata the loader cannot copy, the column is typed binary
// (its WKB bytes), with a warning.
func (m *pqMapper) geoType(sf *pqarrow.SchemaField, path string) (iceberg.Type, string) {
	c := m.leafColumn(sf)
	if c == nil {
		return nil, "malformed geospatial column"
	}
	asBinary := func(why string) (iceberg.Type, string) {
		m.warn(path, fmt.Sprintf("column `%s`: %s; typed as binary (WKB)", path, why))
		return iceberg.PrimitiveTypes.Binary, ""
	}
	var t iceberg.Type
	var err error
	var crs string
	switch lt := c.LogicalType().(type) {
	case schema.GeometryLogicalType:
		crs = lt.CRS()
		t, err = iceberg.GeometryTypeOf(crs)
	case schema.GeographyLogicalType:
		crs = lt.CRS()
		t, err = iceberg.GeographyTypeOf(crs, string(lt.EdgeInterpolationAlgorithm()))
	default:
		return nil, "malformed geospatial column"
	}
	switch {
	case err != nil:
		return asBinary(fmt.Sprintf("its CRS or edges are not supported (%v)", err))
	case strings.HasPrefix(strings.ToLower(crs), "projjson:"):
		return asBinary("its CRS refers to PROJJSON metadata (" + crs + "), which loading does not copy")
	case m.fv < 3:
		return asBinary(fmt.Sprintf("%s needs a format version 3 table", t))
	}
	return t, ""
}

func (m *pqMapper) leafColumn(sf *pqarrow.SchemaField) *schema.Column {
	if sf.ColIndex < 0 || sf.ColIndex >= m.descr.NumColumns() {
		return nil
	}
	return m.descr.Column(sf.ColIndex)
}

func (m *pqMapper) isInt96(sf *pqarrow.SchemaField) bool {
	c := m.leafColumn(sf)
	return c != nil && c.PhysicalType() == parquet.Types.Int96
}

func (m *pqMapper) isUUID(sf *pqarrow.SchemaField) bool {
	c := m.leafColumn(sf)
	if c == nil {
		return false
	}
	_, ok := c.LogicalType().(schema.UUIDLogicalType)
	return ok
}

// assignIDs gives nested fields fresh ids, continuing from *next: a
// struct's fields first, then their children (Iceberg's usual order).
func assignIDs(t iceberg.Type, next *int) iceberg.Type {
	alloc := func() int { id := *next; *next++; return id }
	switch t := t.(type) {
	case *iceberg.StructType:
		fields := make([]iceberg.NestedField, len(t.FieldList))
		for i, f := range t.FieldList {
			f.ID = alloc()
			fields[i] = f
		}
		for i := range fields {
			fields[i].Type = assignIDs(fields[i].Type, next)
		}
		return &iceberg.StructType{FieldList: fields}
	case *iceberg.ListType:
		id := alloc()
		return &iceberg.ListType{ElementID: id, Element: assignIDs(t.Element, next), ElementRequired: t.ElementRequired}
	case *iceberg.MapType:
		kid, vid := alloc(), alloc()
		return &iceberg.MapType{KeyID: kid, KeyType: assignIDs(t.KeyType, next), ValueID: vid,
			ValueType: assignIDs(t.ValueType, next), ValueRequired: t.ValueRequired}
	}
	return t
}

func inferParquet(_ context.Context, opts Options, sample []byte, fileSize int64, lim Limits) (*Preview, error) {
	raw, err := footerMetadata(sample, fileSize)
	if err != nil {
		return nil, err
	}
	meta, err := decodeFooter(raw, lim)
	if err != nil {
		return nil, err
	}
	cols, sc, warns, err := pqSchema(meta, opts.FormatVersion)
	if err != nil {
		return nil, err
	}
	p := &Preview{Schema: sc, RowCount: meta.NumRows, Warnings: warns}
	for _, c := range cols {
		p.Columns = append(p.Columns, c.name)
	}
	return p, nil
}

// readFooter reads and checks a Parquet file's head and footer.
func readFooter(in Input, lim Limits) (*metadata.FileMetaData, error) {
	if in.ReaderAt == nil || in.Size <= 0 {
		return nil, errors.New("parquet input needs ReaderAt and Size")
	}
	if in.Size < 12 {
		return nil, fmt.Errorf("%w: too short for a Parquet file", ErrFormat)
	}
	head := make([]byte, 4)
	if _, err := in.ReaderAt.ReadAt(head, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if !bytes.Equal(head, parquetMagic) {
		return nil, fmt.Errorf("%w: not a Parquet file (no PAR1 at the start)", ErrFormat)
	}
	tail := make([]byte, min(in.Size, 64<<10))
	if err := readFull(in.ReaderAt, tail, in.Size-int64(len(tail))); err != nil {
		return nil, err
	}
	raw, err := footerMetadata(tail, in.Size)
	if err != nil && len(tail) >= 8 && errors.Is(err, ErrFormat) && bytes.Equal(tail[len(tail)-4:], parquetMagic) {
		// The footer is longer than the first read: footerMetadata bounded
		// its declared length, so read exactly that much.
		need := int64(uint32(tail[len(tail)-8]) | uint32(tail[len(tail)-7])<<8 | uint32(tail[len(tail)-6])<<16 | uint32(tail[len(tail)-5])<<24)
		if need+12 <= in.Size && need <= MaxParquetFooter {
			tail = make([]byte, need+8)
			if err := readFull(in.ReaderAt, tail, in.Size-int64(len(tail))); err != nil {
				return nil, err
			}
			raw, err = footerMetadata(tail, in.Size)
		}
	}
	if err != nil {
		return nil, err
	}
	return decodeFooter(raw, lim)
}

func readFull(r io.ReaderAt, p []byte, off int64) error {
	n, err := r.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = fmt.Errorf("%w: short read at offset %d", ErrFormat, off)
	}
	return err
}

// pqReader streams a Parquet file as record batches of the target schema.
type pqReader struct {
	refs   atomic.Int64
	ctx    context.Context
	schema *arrow.Schema
	target *iceberg.Schema
	rr     pqarrow.RecordReader
	pf     *file.Reader
	plans  []pqPlan
	mem    memory.Allocator
	cur    arrow.RecordBatch
	err    error
	rows   int64
	sink   errSink
	skipper
}

type pqPlan struct {
	field    iceberg.NestedField
	src      int // column in rr's records, -1: none
	srcName  string
	required bool
	enc      string // geometry encoding of text values (ColumnMapping.Encoding)
}

func openParquet(ctx context.Context, opts Options, in Input, target *iceberg.Schema, mapping []ColumnMapping, mem memory.Allocator, lim Limits, batchRows int) (array.RecordReader, error) {
	meta, err := readFooter(in, lim)
	if err != nil {
		return nil, err
	}
	cols, fileSchema, _, err := pqSchema(meta, opts.FormatVersion)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.name
	}
	if err := blocking(checkMapping(target, fileSchema, names, mapping)); err != nil {
		return nil, err
	}
	outSchema, err := targetArrowSchema(target, opts.TableProperties)
	if err != nil {
		return nil, err
	}

	props := parquet.NewReaderProperties(mem)
	props.BufferedStreamEnabled = true
	props.BufferSize = parquetReadBuffer
	props.MaxCompressedPageSize = maxCompressedPage
	props.MaxUncompressedPageSize = maxUncompressedPage
	pf, err := file.NewParquetReader(io.NewSectionReader(in.ReaderAt, 0, in.Size), file.WithReadProps(props), file.WithMetadata(meta))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFormat, err)
	}
	fr, err := pqarrow.NewFileReader(pf, pqarrow.ArrowReadProperties{BatchSize: int64(batchRows)}, mem)
	if err != nil {
		pf.Close()
		return nil, fmt.Errorf("%w: %v", ErrFormat, err)
	}

	byName := map[string]pqColumn{}
	for _, c := range cols {
		byName[c.name] = c
	}
	srcOf := map[string]string{}
	encOf := map[string]string{}
	for _, m := range mapping {
		srcOf[m.Table] = m.File
		encOf[m.Table] = m.Encoding
	}
	// Read only the mapped top-level columns; rr's records hold them in
	// file order.
	needed := map[int]bool{}
	for _, f := range target.Fields() {
		if c, ok := byName[srcOf[f.Name]]; ok {
			needed[c.index] = true
		}
	}
	var leaves []int
	pos := map[int]int{}
	for i := range fr.Manifest.Fields {
		if needed[i] {
			pos[i] = len(pos)
			leaves = collectLeaves(&fr.Manifest.Fields[i], leaves)
		}
	}
	rr, err := fr.GetRecordReader(ctx, leaves, nil)
	if err != nil {
		pf.Close()
		return nil, fmt.Errorf("%w: %v", ErrFormat, err)
	}
	r := &pqReader{ctx: ctx, schema: outSchema, target: target, rr: rr, pf: pf, mem: mem, skipper: newSkipper(opts)}
	r.sink.skip = r.skipper.on
	r.refs.Store(1)
	for _, f := range target.Fields() {
		p := pqPlan{field: f, src: -1, required: f.Required, enc: encOf[f.Name]}
		if !ValidGeoEncoding(p.enc) {
			r.close()
			return nil, fmt.Errorf("%w: unknown geometry encoding %q", ErrMapping, p.enc)
		}
		if c, ok := byName[srcOf[f.Name]]; ok {
			p.src, p.srcName = pos[c.index], c.name
		}
		r.plans = append(r.plans, p)
	}
	return r, nil
}

func collectLeaves(sf *pqarrow.SchemaField, out []int) []int {
	if sf.IsLeaf() {
		return append(out, sf.ColIndex)
	}
	for i := range sf.Children {
		out = collectLeaves(&sf.Children[i], out)
	}
	return out
}

func (r *pqReader) Retain()               { r.refs.Add(1) }
func (r *pqReader) Schema() *arrow.Schema { return r.schema }
func (r *pqReader) Err() error            { return r.err }

func (r *pqReader) RecordBatch() arrow.RecordBatch { return r.cur }

// Record is the deprecated name of RecordBatch.
func (r *pqReader) Record() arrow.RecordBatch { return r.cur }

func (r *pqReader) Release() {
	if r.refs.Add(-1) == 0 {
		r.close()
	}
}

func (r *pqReader) close() {
	if r.cur != nil {
		r.cur.Release()
		r.cur = nil
	}
	if r.rr != nil {
		r.rr.Release()
		r.rr = nil
	}
	if r.pf != nil {
		r.pf.Close()
		r.pf = nil
	}
}

func (r *pqReader) Next() bool {
	if r.cur != nil {
		r.cur.Release()
		r.cur = nil
	}
	for r.err == nil && r.rr != nil {
		if r.nextBatch() {
			return true
		}
	}
	return false
}

// nextBatch reads one batch. It returns false with r.err set or the reader
// closed at the end, or false alone when skip mode dropped every row of
// the batch.
func (r *pqReader) nextBatch() bool {
	if err := r.ctx.Err(); err != nil {
		r.err = err
		r.close()
		return false
	}
	if !r.rr.Next() {
		if err := r.rr.Err(); err != nil && !errors.Is(err, io.EOF) {
			r.err = fmt.Errorf("%w: reading the Parquet file: %v", ErrFormat, err)
		}
		r.close()
		return false
	}
	rec := r.rr.RecordBatch()
	n := int(rec.NumRows())
	conv := &arrConv{mem: r.mem, sink: &r.sink, base: r.rows}
	cols := make([]arrow.Array, len(r.plans))
	release := func() {
		for _, c := range cols {
			if c != nil {
				c.Release()
			}
		}
	}
	for i, p := range r.plans {
		dt := r.schema.Field(i).Type
		if p.src < 0 {
			cols[i] = array.MakeArrayOfNull(r.mem, dt, n)
			if p.required && n > 0 {
				conv.fail(0, p.field.Name, "required column has no file column")
			}
			continue
		}
		conv.enc = p.enc
		out, err := conv.convert(rec.Column(p.src), p.field.Type, dt, p.srcName)
		if err != nil {
			release()
			r.err = err
			r.close()
			return false
		}
		cols[i] = out
		if p.required && out.NullN() > 0 {
			for k := range n {
				if out.IsNull(k) {
					conv.fail(k, p.srcName, "value is null but table column `"+p.field.Name+"` is required")
					if r.sink.full() {
						break
					}
				}
			}
		}
	}
	first := r.rows + 1
	r.rows += int64(n)
	if len(r.sink.errs) > 0 {
		release()
		r.err = &RowErrors{Errors: r.sink.errs}
		r.close()
		return false
	}
	out := array.NewRecordBatch(r.schema, cols, int64(n))
	release()
	if r.skipper.on {
		var err error
		if out, err = filterBatch(r.mem, out, first, &r.sink, &r.skipper); err != nil {
			r.err = err
			r.close()
			return false
		}
		if out == nil {
			return false
		}
	}
	r.cur = out
	return true
}

// blocking turns blocking mapping problems into an error.
func blocking(ws []Warning) error {
	var msgs []string
	for _, w := range ws {
		if w.Blocking {
			msgs = append(msgs, w.Message)
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrMapping, strings.Join(msgs, "; "))
}
