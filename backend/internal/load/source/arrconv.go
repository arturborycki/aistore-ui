package source

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/bitutil"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

// errSink collects row errors up to MaxRowErrors. In skip mode (skip.go)
// it keeps instead the first error of every bad row of the current batch.
type errSink struct {
	errs []RowError
	skip bool
	bad  map[int64]RowError // skip mode: by Row
}

func (s *errSink) add(e RowError) {
	if s.skip {
		if s.bad == nil {
			s.bad = map[int64]RowError{}
		}
		if _, seen := s.bad[e.Row]; !seen {
			s.bad[e.Row] = e
		}
		return
	}
	if len(s.errs) < MaxRowErrors {
		s.errs = append(s.errs, e)
	}
}

// full reports that the failing load has enough errors to report (never
// in skip mode, where every bad row must be found).
func (s *errSink) full() bool { return !s.skip && len(s.errs) >= MaxRowErrors }

// takeBad returns the current batch's bad rows in file order and forgets
// them (skip mode).
func (s *errSink) takeBad() []RowError {
	if len(s.bad) == 0 {
		return nil
	}
	out := make([]RowError, 0, len(s.bad))
	for _, e := range s.bad {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b RowError) int { return cmp.Compare(a.Row, b.Row) })
	clear(s.bad)
	return out
}

// arrConv converts Arrow arrays read from a Parquet file into the target
// column's Arrow type. Values it cannot convert become row errors.
type arrConv struct {
	mem  memory.Allocator
	sink *errSink
	base int64 // rows before this batch
	// row maps an index into the array being converted to the batch row
	// holding it (nil: the same; set for list elements and map entries).
	row func(int) int
	// enc is the geometry encoding of text values (ColumnMapping.Encoding).
	enc string
}

func (c *arrConv) fail(i int, col, msg string) {
	if c.row != nil {
		i = c.row(i)
	}
	c.sink.add(RowError{Row: c.base + int64(i) + 1, Column: col, Message: msg})
}

// child is the converter for the values of a list-like array whose
// offsets (as built by listParts) are off.
func (c *arrConv) child(off *memory.Buffer, n int) *arrConv {
	return &arrConv{mem: c.mem, sink: c.sink, base: c.base, enc: c.enc, row: func(k int) int {
		r := rowOf(off, n, k)
		if c.row != nil {
			r = c.row(r)
		}
		return r
	}}
}

// convert returns a new reference: the caller releases it.
func (c *arrConv) convert(src arrow.Array, to iceberg.Type, dt arrow.DataType, col string) (arrow.Array, error) {
	switch t := to.(type) {
	case *iceberg.StructType:
		return c.convertStruct(src, t, dt.(*arrow.StructType), col)
	case *iceberg.ListType:
		return c.convertList(src, t, dt.(*arrow.ListType), col)
	case *iceberg.MapType:
		return c.convertMap(src, t, dt.(*arrow.MapType), col)
	}
	if src.DataType().ID() == arrow.NULL {
		return array.MakeArrayOfNull(c.mem, dt, src.Len()), nil
	}
	if ext, ok := src.(array.ExtensionArray); ok && ext.ExtensionType().ExtensionName() == jsonExtension {
		src = ext.Storage() // JSON text
	}
	switch to.(type) {
	case iceberg.VariantType:
		return c.toVariant(src, dt, col)
	case iceberg.GeometryType, iceberg.GeographyType:
		return c.toGeo(src, dt, col)
	}
	if arrow.TypeEqual(src.DataType(), dt) {
		src.Retain()
		return src, nil
	}
	if out := c.fast(src, dt, col); out != nil {
		return out, nil
	}
	return c.viaText(src, to, dt, col)
}

// fast handles the common widenings without going through text.
func (c *arrConv) fast(src arrow.Array, dt arrow.DataType, col string) arrow.Array {
	n := src.Len()
	switch dt.ID() {
	case arrow.INT64, arrow.INT32:
		get, ok := intGetter(src)
		if !ok {
			return nil
		}
		b := array.NewBuilder(c.mem, dt)
		defer b.Release()
		b.Reserve(n)
		for i := range n {
			if src.IsNull(i) {
				b.AppendNull()
				continue
			}
			v, inRange := get(i)
			switch bb := b.(type) {
			case *array.Int64Builder:
				if !inRange {
					c.fail(i, col, fmt.Sprintf("%s is out of range for long", src.ValueStr(i)))
					bb.AppendNull()
					continue
				}
				bb.Append(v)
			case *array.Int32Builder:
				if !inRange || v < math.MinInt32 || v > math.MaxInt32 {
					c.fail(i, col, fmt.Sprintf("%s is out of range for int", src.ValueStr(i)))
					bb.AppendNull()
					continue
				}
				bb.Append(int32(v))
			}
		}
		return b.NewArray()
	case arrow.FLOAT64:
		f, ok := src.(*array.Float32)
		if !ok {
			return nil
		}
		b := array.NewFloat64Builder(c.mem)
		defer b.Release()
		b.Reserve(n)
		for i := range n {
			if f.IsNull(i) {
				b.AppendNull()
			} else {
				b.Append(float64(f.Value(i)))
			}
		}
		return b.NewArray()
	case arrow.TIMESTAMP:
		to := dt.(*arrow.TimestampType)
		var conv func(int) int64
		switch s := src.(type) {
		case *array.Timestamp:
			from := s.DataType().(*arrow.TimestampType).Unit
			conv = func(i int) int64 { return rescaleTime(int64(s.Value(i)), from, to.Unit) }
		case *array.Date32:
			conv = func(i int) int64 { return int64(s.Value(i)) * 86400 * unitsPerSecond(to.Unit) }
		default:
			return nil
		}
		b := array.NewTimestampBuilder(c.mem, to)
		defer b.Release()
		b.Reserve(n)
		for i := range n {
			if src.IsNull(i) {
				b.AppendNull()
			} else {
				b.Append(arrow.Timestamp(conv(i)))
			}
		}
		return b.NewArray()
	case arrow.DECIMAL128:
		s, ok := src.(*array.Decimal128)
		if !ok {
			return nil
		}
		from := s.DataType().(*arrow.Decimal128Type)
		to := dt.(*arrow.Decimal128Type)
		b := array.NewDecimal128Builder(c.mem, to)
		defer b.Release()
		b.Reserve(n)
		for i := range n {
			if s.IsNull(i) {
				b.AppendNull()
				continue
			}
			v, err := s.Value(i).Rescale(from.Scale, to.Scale)
			if err != nil || !v.FitsInPrecision(to.Precision) {
				c.fail(i, col, fmt.Sprintf("%s does not fit decimal(%d, %d) exactly", s.Value(i).ToString(from.Scale), to.Precision, to.Scale))
				b.AppendNull()
				continue
			}
			b.Append(v)
		}
		return b.NewArray()
	}
	return nil
}

func unitsPerSecond(u arrow.TimeUnit) int64 {
	switch u {
	case arrow.Second:
		return 1
	case arrow.Millisecond:
		return 1_000
	case arrow.Microsecond:
		return 1_000_000
	}
	return 1_000_000_000
}

// rescaleTime converts between units, flooring when precision is dropped.
func rescaleTime(v int64, from, to arrow.TimeUnit) int64 {
	f, t := unitsPerSecond(from), unitsPerSecond(to)
	switch {
	case f == t:
		return v
	case f > t:
		d := f / t
		q := v / d
		if v%d < 0 {
			q--
		}
		return q
	}
	return v * (t / f)
}

func intGetter(src arrow.Array) (func(int) (int64, bool), bool) {
	switch a := src.(type) {
	case *array.Int8:
		return func(i int) (int64, bool) { return int64(a.Value(i)), true }, true
	case *array.Int16:
		return func(i int) (int64, bool) { return int64(a.Value(i)), true }, true
	case *array.Int32:
		return func(i int) (int64, bool) { return int64(a.Value(i)), true }, true
	case *array.Int64:
		return func(i int) (int64, bool) { return a.Value(i), true }, true
	case *array.Uint8:
		return func(i int) (int64, bool) { return int64(a.Value(i)), true }, true
	case *array.Uint16:
		return func(i int) (int64, bool) { return int64(a.Value(i)), true }, true
	case *array.Uint32:
		return func(i int) (int64, bool) { return int64(a.Value(i)), true }, true
	case *array.Uint64:
		return func(i int) (int64, bool) { v := a.Value(i); return int64(v), v <= math.MaxInt64 }, true
	}
	return nil, false
}

// viaText formats each value as text and parses it as the target type,
// so every conversion follows the same (exact) rules as CSV.
func (c *arrConv) viaText(src arrow.Array, to iceberg.Type, dt arrow.DataType, col string) (arrow.Array, error) {
	conv, err := textConverter(to, nil)
	if err != nil {
		return nil, err
	}
	format := textFormatter(src)
	_, toString := to.(iceberg.StringType)
	b := array.NewBuilder(c.mem, dt)
	defer b.Release()
	b.Reserve(src.Len())
	for i := range src.Len() {
		if src.IsNull(i) {
			b.AppendNull()
			continue
		}
		s := format(i)
		if toString && !utf8.ValidString(s) {
			c.fail(i, col, "value is not valid UTF-8 text")
			b.AppendNull()
			continue
		}
		if err := conv(b, s); err != nil {
			c.fail(i, col, err.Error())
			b.AppendNull()
		}
	}
	return b.NewArray(), nil
}

func textFormatter(src arrow.Array) func(int) string {
	switch a := src.(type) {
	case *array.Boolean:
		return func(i int) string { return strconv.FormatBool(a.Value(i)) }
	case *array.Float32:
		return func(i int) string { return strconv.FormatFloat(float64(a.Value(i)), 'f', -1, 32) }
	case *array.Float64:
		return func(i int) string { return strconv.FormatFloat(a.Value(i), 'f', -1, 64) }
	case *array.Decimal128:
		sc := a.DataType().(*arrow.Decimal128Type).Scale
		return func(i int) string { return a.Value(i).ToString(sc) }
	case *array.Decimal256:
		sc := a.DataType().(*arrow.Decimal256Type).Scale
		return func(i int) string { return a.Value(i).ToString(sc) }
	case *array.String:
		return a.Value
	case *array.LargeString:
		return a.Value
	case *array.StringView:
		return a.Value
	case *array.Binary:
		return func(i int) string { return string(a.Value(i)) }
	case *array.LargeBinary:
		return func(i int) string { return string(a.Value(i)) }
	case *array.BinaryView:
		return func(i int) string { return string(a.Value(i)) }
	case *array.FixedSizeBinary:
		return func(i int) string { return string(a.Value(i)) }
	case *array.Date32:
		return func(i int) string { return formatDate(int64(a.Value(i))) }
	case *array.Date64:
		return func(i int) string { return formatDate(floorDiv(int64(a.Value(i)), 86_400_000)) }
	case *array.Time32:
		u := a.DataType().(*arrow.Time32Type).Unit
		return func(i int) string { return formatClock(int64(a.Value(i)), u) }
	case *array.Time64:
		u := a.DataType().(*arrow.Time64Type).Unit
		return func(i int) string { return formatClock(int64(a.Value(i)), u) }
	case *array.Timestamp:
		tt := a.DataType().(*arrow.TimestampType)
		return func(i int) string { return formatTimestamp(int64(a.Value(i)), tt.Unit, tt.TimeZone != "") }
	}
	if g, ok := intGetter(src); ok {
		if _, isU64 := src.(*array.Uint64); isU64 {
			u := src.(*array.Uint64)
			return func(i int) string { return strconv.FormatUint(u.Value(i), 10) }
		}
		return func(i int) string { v, _ := g(i); return strconv.FormatInt(v, 10) }
	}
	return src.ValueStr
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b < 0 {
		q--
	}
	return q
}

func formatDate(days int64) string {
	return time.Unix(days*86400, 0).UTC().Format(time.DateOnly)
}

func formatClock(v int64, u arrow.TimeUnit) string {
	per := unitsPerSecond(u)
	sec, frac := floorDiv(v, per), v-floorDiv(v, per)*per
	s := fmt.Sprintf("%02d:%02d:%02d", sec/3600, sec/60%60, sec%60)
	if frac != 0 {
		digits := len(strconv.FormatInt(per, 10)) - 1
		s += "." + fmt.Sprintf("%0*d", digits, frac)
	}
	return s
}

func formatTimestamp(v int64, u arrow.TimeUnit, utc bool) string {
	per := unitsPerSecond(u)
	sec := floorDiv(v, per)
	nanos := (v - sec*per) * (1_000_000_000 / per)
	s := time.Unix(sec, nanos).UTC().Format("2006-01-02T15:04:05.999999999")
	if utc {
		s += "Z"
	}
	return s
}

// validity copies src's null bitmap into a new buffer (nil without nulls).
func validity(mem memory.Allocator, src arrow.Array) *memory.Buffer {
	if src.NullN() == 0 {
		return nil
	}
	buf := memory.NewResizableBuffer(mem)
	buf.Resize(int(bitutil.BytesForBits(int64(src.Len()))))
	bits := buf.Bytes()
	clear(bits)
	for i := range src.Len() {
		if src.IsValid(i) {
			bitutil.SetBit(bits, i)
		}
	}
	return buf
}

func releaseBuf(b *memory.Buffer) {
	if b != nil {
		b.Release()
	}
}

// matchChild finds a struct child by name: exact, then case-insensitive.
func matchChild(st *arrow.StructType, name string) int {
	if i, ok := st.FieldIdx(name); ok {
		return i
	}
	for i, f := range st.Fields() {
		if strings.EqualFold(f.Name, name) {
			return i
		}
	}
	return -1
}

func (c *arrConv) convertStruct(src arrow.Array, to *iceberg.StructType, dt *arrow.StructType, col string) (arrow.Array, error) {
	s, ok := src.(*array.Struct)
	if !ok {
		return nil, fmt.Errorf("%w: column `%s` is not a struct in the file", ErrMapping, col)
	}
	srcType := s.DataType().(*arrow.StructType)
	n := s.Len()
	children := make([]arrow.ArrayData, len(to.FieldList))
	defer func() {
		for _, d := range children {
			if d != nil {
				d.Release()
			}
		}
	}()
	for k, tf := range to.FieldList {
		af := dt.Field(k)
		path := col + "." + tf.Name
		var out arrow.Array
		if j := matchChild(srcType, tf.Name); j >= 0 {
			var err error
			if out, err = c.convert(s.Field(j), tf.Type, af.Type, path); err != nil {
				return nil, err
			}
		} else {
			out = array.MakeArrayOfNull(c.mem, af.Type, n)
		}
		if tf.Required && out.NullN() > 0 {
			for i := range n {
				if s.IsValid(i) && out.IsNull(i) {
					c.fail(i, path, "required field is null")
					if c.sink.full() {
						break
					}
				}
			}
		}
		children[k] = out.Data()
		children[k].Retain()
		out.Release()
	}
	buf := validity(c.mem, s)
	defer releaseBuf(buf)
	data := array.NewData(dt, n, []*memory.Buffer{buf}, children, s.NullN(), 0)
	defer data.Release()
	return array.MakeFromData(data), nil
}

// listParts returns the rebased int32 offsets of a list-like array and its
// values sliced to the rows in src.
func (c *arrConv) listParts(src array.ListLike) (*memory.Buffer, arrow.Array, error) {
	n := src.Len()
	off := memory.NewResizableBuffer(c.mem)
	off.Resize((n + 1) * 4)
	offs := arrow.Int32Traits.CastFromBytes(off.Bytes())
	var first, last int64
	if n > 0 {
		first, _ = src.ValueOffsets(0)
		_, last = src.ValueOffsets(n - 1)
	}
	if last-first > math.MaxInt32 {
		off.Release()
		return nil, nil, fmt.Errorf("%w: a batch holds more than 2^31 list elements", ErrLimit)
	}
	for i := range n {
		start, _ := src.ValueOffsets(i)
		offs[i] = int32(start - first)
	}
	offs[n] = int32(last - first)
	vals := array.NewSlice(src.ListValues(), first, last)
	return off, vals, nil
}

// rowOf finds the row holding element k (offsets as built by listParts).
func rowOf(off *memory.Buffer, n, k int) int {
	offs := arrow.Int32Traits.CastFromBytes(off.Bytes())
	i := sort.Search(n, func(i int) bool { return int(offs[i+1]) > k })
	return min(i, n-1)
}

func (c *arrConv) convertList(src arrow.Array, to *iceberg.ListType, dt *arrow.ListType, col string) (arrow.Array, error) {
	l, ok := src.(array.ListLike)
	if !ok || src.DataType().ID() == arrow.MAP {
		return nil, fmt.Errorf("%w: column `%s` is not a list in the file", ErrMapping, col)
	}
	n := l.Len()
	off, vals, err := c.listParts(l)
	if err != nil {
		return nil, err
	}
	defer off.Release()
	defer vals.Release()
	path := col + ".element"
	elem, err := c.child(off, n).convert(vals, to.Element, dt.Elem(), path)
	if err != nil {
		return nil, err
	}
	defer elem.Release()
	if to.ElementRequired && elem.NullN() > 0 {
		for k := range elem.Len() {
			if elem.IsNull(k) {
				c.fail(rowOf(off, n, k), path, "required list element is null")
				if c.sink.full() {
					break
				}
			}
		}
	}
	buf := validity(c.mem, l)
	defer releaseBuf(buf)
	data := array.NewData(dt, n, []*memory.Buffer{buf, off}, []arrow.ArrayData{elem.Data()}, l.NullN(), 0)
	defer data.Release()
	return array.MakeFromData(data), nil
}

func (c *arrConv) convertMap(src arrow.Array, to *iceberg.MapType, dt *arrow.MapType, col string) (arrow.Array, error) {
	m, ok := src.(*array.Map)
	if !ok {
		return nil, fmt.Errorf("%w: column `%s` is not a map in the file", ErrMapping, col)
	}
	n := m.Len()
	off, entries, err := c.listParts(m)
	if err != nil {
		return nil, err
	}
	defer off.Release()
	defer entries.Release()
	es := entries.(*array.Struct)
	keyPath, valPath := col+".key", col+".value"
	ec := c.child(off, n)
	keys, err := ec.convert(es.Field(0), to.KeyType, dt.KeyType(), keyPath)
	if err != nil {
		return nil, err
	}
	defer keys.Release()
	vals, err := ec.convert(es.Field(1), to.ValueType, dt.ItemType(), valPath)
	if err != nil {
		return nil, err
	}
	defer vals.Release()
	for k := range keys.Len() {
		if keys.IsNull(k) {
			c.fail(rowOf(off, n, k), keyPath, "map key is null")
			if !c.sink.skip { // one is enough to fail
				break
			}
		}
	}
	if to.ValueRequired && vals.NullN() > 0 {
		for k := range vals.Len() {
			if vals.IsNull(k) {
				c.fail(rowOf(off, n, k), valPath, "required map value is null")
				if !c.sink.skip { // one is enough to fail
					break
				}
			}
		}
	}
	entryData := array.NewData(dt.Elem(), keys.Len(), []*memory.Buffer{nil}, []arrow.ArrayData{keys.Data(), vals.Data()}, 0, 0)
	defer entryData.Release()
	buf := validity(c.mem, m)
	defer releaseBuf(buf)
	data := array.NewData(dt, n, []*memory.Buffer{buf, off}, []arrow.ArrayData{entryData}, m.NullN(), 0)
	defer data.Release()
	return array.MakeFromData(data), nil
}
