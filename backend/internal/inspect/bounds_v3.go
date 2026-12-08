package inspect

// Iceberg v3 column bounds that are not a single ordered value:
//
//   - geometry and geography: lower_bounds and upper_bounds hold the two
//     corners of a bounding box, each "a single point, encoded as a x:y:z:m
//     concatenation of its 8-byte little-endian IEEE 754 coordinate values.
//     x and y are mandatory. This becomes x:y if z and m are both unset, x:y:z
//     if only m is unset, and x:y:NaN:m if only z is unset" (spec, Appendix D,
//     Binary single-value serialization; "Bounds for Geometry and Geography").
//     For geography only, xmin may be greater than xmax: the box then crosses
//     the antimeridian.
//   - variant: "A serialized Variant of encoded v1 metadata concatenated with
//     an encoded variant object. Object keys are normalized JSON paths to
//     identify fields; values are lower or upper bound values" (Appendix D;
//     "Bounds for Variant"), in the Parquet Variant encoding
//     (parquet-format VariantEncoding.md).

import (
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

func isGeo(typ string) bool {
	for _, p := range []string{"geometry", "geography"} {
		if typ == p || strings.HasPrefix(typ, p+"(") {
			return true
		}
	}
	return false
}

// GeoPoint is one corner of a geometry/geography bounding box. Z and M are
// nil when the dimension is not part of the box.
type GeoPoint struct {
	X, Y float64
	Z, M *float64
}

// DecodeGeoPoint decodes a geometry/geography bound: 16 (x:y), 24 (x:y:z) or
// 32 bytes (x:y:z:m, with z NaN when only m is set). x and y must be numbers.
func DecodeGeoPoint(b []byte) (GeoPoint, bool) {
	f := func(i int) float64 { return math.Float64frombits(binary.LittleEndian.Uint64(b[i*8:])) }
	opt := func(i int) *float64 {
		if v := f(i); !math.IsNaN(v) {
			return &v
		}
		return nil
	}
	var p GeoPoint
	switch len(b) {
	case 16:
	case 24:
		p.Z = opt(2)
	case 32:
		p.Z, p.M = opt(2), opt(3)
	default:
		return p, false
	}
	p.X, p.Y = f(0), f(1)
	if math.IsNaN(p.X) || math.IsNaN(p.Y) || math.IsInf(p.X, 0) || math.IsInf(p.Y, 0) {
		return p, false
	}
	return p, true
}

func fmtCoord(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// String renders the point as WKT, e.g. POINT (1 2) or POINT ZM (1 2 3 4).
func (p GeoPoint) String() string {
	dims, cs := "", []string{fmtCoord(p.X), fmtCoord(p.Y)}
	if p.Z != nil {
		dims += "Z"
		cs = append(cs, fmtCoord(*p.Z))
	}
	if p.M != nil {
		dims += "M"
		cs = append(cs, fmtCoord(*p.M))
	}
	if dims != "" {
		dims += " "
	}
	return "POINT " + dims + "(" + strings.Join(cs, " ") + ")"
}

// BBox is the bounding box of a geometry/geography column over the files
// read. CrossesAntimeridian: a geography file's box wraps around ±180°, and
// X is then widened to the whole [-180, 180] range.
type BBox struct {
	XMin                float64  `json:"xmin"`
	YMin                float64  `json:"ymin"`
	XMax                float64  `json:"xmax"`
	YMax                float64  `json:"ymax"`
	ZMin                *float64 `json:"zmin,omitempty"`
	ZMax                *float64 `json:"zmax,omitempty"`
	MMin                *float64 `json:"mmin,omitempty"`
	MMax                *float64 `json:"mmax,omitempty"`
	CrossesAntimeridian bool     `json:"crossesAntimeridian,omitempty"`
}

type geoAgg struct {
	box   BBox
	has   bool
	wraps bool
}

func minP(a *float64, v float64) *float64 {
	if a == nil || v < *a {
		return &v
	}
	return a
}

func maxP(a *float64, v float64) *float64 {
	if a == nil || v > *a {
		return &v
	}
	return a
}

// add merges one file's box (lo, hi). A geometry box with lo.X > hi.X (or
// any box with lo.Y > hi.Y) is malformed and ignored.
func (g *geoAgg) add(geography bool, lo, hi GeoPoint) {
	if lo.Y > hi.Y || (lo.X > hi.X && !geography) {
		return
	}
	if lo.X > hi.X {
		g.wraps = true
	}
	b := &g.box
	if !g.has {
		*b = BBox{XMin: lo.X, XMax: hi.X, YMin: lo.Y, YMax: hi.Y}
		g.has = true
	} else {
		b.XMin, b.XMax = math.Min(b.XMin, lo.X), math.Max(b.XMax, hi.X)
		b.YMin, b.YMax = math.Min(b.YMin, lo.Y), math.Max(b.YMax, hi.Y)
	}
	if lo.Z != nil && hi.Z != nil {
		b.ZMin, b.ZMax = minP(b.ZMin, *lo.Z), maxP(b.ZMax, *hi.Z)
	}
	if lo.M != nil && hi.M != nil {
		b.MMin, b.MMax = minP(b.MMin, *lo.M), maxP(b.MMax, *hi.M)
	}
}

// result is the merged box with its lower and upper corners as WKT points.
func (g *geoAgg) result() (box *BBox, lower, upper string) {
	if !g.has {
		return nil, "", ""
	}
	b := g.box
	if g.wraps {
		b.XMin, b.XMax, b.CrossesAntimeridian = -180, 180, true
	}
	return &b, GeoPoint{X: b.XMin, Y: b.YMin, Z: b.ZMin, M: b.MMin}.String(), GeoPoint{X: b.XMax, Y: b.YMax, Z: b.ZMax, M: b.MMax}.String()
}

// ---------------------------------------------------------------- variant

// VariantField is the bound of one field of a variant column.
type VariantField struct {
	Path  string // normalized JSON path, e.g. $['user']['age']
	Value Value
}

// VariantBound is the aggregated bound of one variant field path.
// MixedTypes: files disagree on the field's type, so no bound is shown.
type VariantBound struct {
	Path       string `json:"path"`
	Type       string `json:"type,omitempty"`
	Lower      string `json:"lower,omitempty"`
	Upper      string `json:"upper,omitempty"`
	MixedTypes bool   `json:"mixedTypes,omitempty"`
}

// maxVariantPaths bounds the paths decoded from one bound and kept per column.
const maxVariantPaths = 500

// leUint reads an n-byte (1..4) unsigned little-endian integer.
func leUint(b []byte) int {
	n := 0
	for i := len(b) - 1; i >= 0; i-- {
		n = n<<8 | int(b[i])
	}
	return n
}

// DecodeVariantBounds decodes a variant bounds value: Variant metadata (the
// dictionary of normalized JSON paths) followed by an object whose fields are
// primitive bound values. Fields that are null, nested or unsupported are
// skipped. ok is false for malformed input. Every length is checked against
// the input before anything is allocated.
func DecodeVariantBounds(b []byte) ([]VariantField, bool) {
	// Metadata: header, dictionary_size, dictionary_size+1 offsets, bytes.
	if len(b) < 1 || b[0]&0x0f != 1 {
		return nil, false
	}
	osz := int(b[0]>>6) + 1
	pos := 1
	if len(b) < pos+osz {
		return nil, false
	}
	dictSize := leUint(b[pos : pos+osz])
	pos += osz
	if dictSize > (len(b)-pos)/osz-1 {
		return nil, false
	}
	offStart := pos
	strStart := offStart + (dictSize+1)*osz
	off := func(i int) int { return leUint(b[offStart+i*osz : offStart+(i+1)*osz]) }
	strLen := off(dictSize)
	if off(0) != 0 || strLen > len(b)-strStart {
		return nil, false
	}
	key := func(i int) (string, bool) {
		a, z := off(i), off(i+1)
		if a > z || z > strLen {
			return "", false
		}
		return string(b[strStart+a : strStart+z]), true
	}
	v := b[strStart+strLen:]

	// Value: an object (basic type 2).
	if len(v) < 1 || v[0]&0x03 != 2 {
		return nil, false
	}
	vh := v[0] >> 2
	fosz, idsz := int(vh&0x03)+1, int(vh>>2&0x03)+1
	nsz := 1
	if vh>>4&1 == 1 {
		nsz = 4
	}
	p := 1
	if len(v) < p+nsz+fosz {
		return nil, false
	}
	n := leUint(v[p : p+nsz])
	p += nsz
	// n ids plus n+1 offsets must fit in what is left.
	if n > (len(v)-p-fosz)/(idsz+fosz) {
		return nil, false
	}
	idStart := p
	foStart := idStart + n*idsz
	valStart := foStart + (n+1)*fosz
	vals := v[valStart:]
	fo := func(i int) int { return leUint(v[foStart+i*fosz : foStart+(i+1)*fosz]) }
	if fo(n) > len(vals) {
		return nil, false
	}
	var out []VariantField
	for i := 0; i < n && len(out) < maxVariantPaths; i++ {
		id := leUint(v[idStart+i*idsz : idStart+(i+1)*idsz])
		if id >= dictSize {
			return nil, false
		}
		path, ok := key(id)
		if !ok {
			return nil, false
		}
		start := fo(i)
		if start >= fo(n) {
			return nil, false
		}
		val, ok, err := variantPrimitive(vals[start:fo(n)])
		if err {
			return nil, false
		}
		if ok {
			out = append(out, VariantField{Path: path, Value: val})
		}
	}
	return out, true
}

// variantPrimitive decodes a primitive or short-string Variant value. ok is
// false for null and for values that are not bounds (objects, arrays);
// malformed is true when the encoding is broken.
func variantPrimitive(b []byte) (v Value, ok, malformed bool) {
	if len(b) < 1 {
		return v, false, true
	}
	basic, h := b[0]&0x03, int(b[0]>>2)
	d := b[1:]
	need := func(n int) bool { return len(d) >= n }
	switch basic {
	case 1: // short string
		if !need(h) {
			return v, false, true
		}
		return Value{kind: kString, s: string(d[:h]), typ: "string"}, true, false
	case 0:
	default: // object or array: not a bound
		return v, false, false
	}
	intOf := func(n int) (int64, bool) {
		if !need(n) {
			return 0, false
		}
		switch n {
		case 1:
			return int64(int8(d[0])), true
		case 2:
			return int64(int16(binary.LittleEndian.Uint16(d))), true
		case 4:
			return int64(int32(binary.LittleEndian.Uint32(d))), true
		}
		return int64(binary.LittleEndian.Uint64(d)), true
	}
	asInt := func(n int, typ string) (Value, bool, bool) {
		i, good := intOf(n)
		if !good {
			return v, false, true
		}
		return Value{kind: kInt, i: i, typ: typ}, true, false
	}
	switch h {
	case 0: // null
		return v, false, false
	case 1, 2:
		return Value{kind: kBool, b: h == 1, typ: "boolean"}, true, false
	case 3:
		return asInt(1, "long")
	case 4:
		return asInt(2, "long")
	case 5:
		return asInt(4, "long")
	case 6:
		return asInt(8, "long")
	case 7:
		if !need(8) {
			return v, false, true
		}
		return Value{kind: kFloat, f: math.Float64frombits(binary.LittleEndian.Uint64(d)), typ: "double"}, true, false
	case 14:
		if !need(4) {
			return v, false, true
		}
		return Value{kind: kFloat, f: float64(math.Float32frombits(binary.LittleEndian.Uint32(d))), typ: "float"}, true, false
	case 8, 9, 10: // decimal4/8/16: 1-byte scale, then a little-endian unscaled value
		n := map[int]int{8: 4, 9: 8, 10: 16}[h]
		if !need(1+n) || d[0] > 38 {
			return v, false, true
		}
		be := make([]byte, n)
		for i := range n {
			be[i] = d[n-i] // d[1:1+n] reversed
		}
		scale := int(d[0])
		return Value{kind: kDecimal, d: twosComplement(be), scale: scale, typ: fmt.Sprintf("decimal(38, %d)", scale)}, true, false
	case 11:
		return asInt(4, "date")
	case 12:
		return asInt(8, "timestamptz")
	case 13:
		return asInt(8, "timestamp")
	case 17:
		return asInt(8, "time")
	case 18:
		return asInt(8, "timestamptz_ns")
	case 19:
		return asInt(8, "timestamp_ns")
	case 15, 16: // binary, string: 4-byte little-endian size, then the bytes
		if !need(4) {
			return v, false, true
		}
		size := binary.LittleEndian.Uint32(d)
		if uint64(size) > uint64(len(d)-4) {
			return v, false, true
		}
		if h == 16 {
			return Value{kind: kString, s: string(d[4 : 4+size]), typ: "string"}, true, false
		}
		return Value{kind: kBytes, s: string(d[4 : 4+size]), typ: "binary"}, true, false
	case 20: // uuid, 16 bytes big-endian
		if !need(16) {
			return v, false, true
		}
		return Value{kind: kBytes, s: string(d[:16]), typ: "uuid"}, true, false
	}
	return v, false, false // a type this reader does not know
}

// variantSummary renders a variant bound compactly: path=value pairs.
func variantSummary(fs []VariantField) string {
	if len(fs) == 0 {
		return "{}"
	}
	parts := make([]string, 0, min(len(fs), 4))
	for i, f := range fs {
		if i == 4 {
			parts = append(parts, fmt.Sprintf("… %d more", len(fs)-4))
			break
		}
		parts = append(parts, f.Path+"="+f.Value.String())
	}
	return strings.Join(parts, ", ")
}

type variantPathAgg struct {
	typ          string
	lower, upper *Value
	mixed        bool
}

// variantAgg merges variant bounds per path across files.
type variantAgg map[string]*variantPathAgg

func (a variantAgg) add(fs []VariantField, upper bool) {
	for _, f := range fs {
		p := a[f.Path]
		if p == nil {
			if len(a) >= maxVariantPaths {
				continue
			}
			p = &variantPathAgg{typ: f.Value.typ}
			a[f.Path] = p
		}
		if p.mixed {
			continue
		}
		if p.typ != f.Value.typ {
			p.mixed, p.lower, p.upper = true, nil, nil
			continue
		}
		val := f.Value
		if upper {
			if p.upper == nil || p.upper.Less(val) {
				p.upper = &val
			}
		} else if p.lower == nil || val.Less(*p.lower) {
			p.lower = &val
		}
	}
}

func (a variantAgg) result() []VariantBound {
	out := make([]VariantBound, 0, len(a))
	for path, p := range a {
		vb := VariantBound{Path: path, MixedTypes: p.mixed}
		if !p.mixed {
			vb.Type = p.typ
			if p.lower != nil {
				vb.Lower = p.lower.String()
			}
			if p.upper != nil {
				vb.Upper = p.upper.String()
			}
		}
		out = append(out, vb)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func variantBoundsSummary(bs []VariantBound, upper bool) string {
	var fs []string
	for _, b := range bs {
		v := b.Lower
		if upper {
			v = b.Upper
		}
		if v == "" {
			continue
		}
		if len(fs) == 4 {
			fs = append(fs, "…")
			break
		}
		fs = append(fs, b.Path+"="+v)
	}
	return strings.Join(fs, ", ")
}
