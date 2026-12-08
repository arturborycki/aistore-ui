package source

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow/array"
	geoarrow "github.com/geoarrow/geoarrow-go"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/ewkb"
	"github.com/twpayne/go-geom/encoding/geojson"
	"github.com/twpayne/go-geom/encoding/wkb"
	"github.com/twpayne/go-geom/encoding/wkbcommon"
	"github.com/twpayne/go-geom/encoding/wkt"
)

// Geometry and geography values (Iceberg v3, docs/DATA_LOADING.md §4.4).
//
// Both types store a geometry as ISO WKB; the column's type parameters (CRS,
// and for geography the edge interpolation) apply to every value, so a value
// carries no CRS of its own. Values are read from:
//   - WKT text: "POINT (1 2)", with an optional EWKT "SRID=4326;" prefix,
//     which is dropped;
//   - WKB written as hexadecimal text: ISO WKB, or EWKB (PostGIS output),
//     which is rewritten as ISO WKB and loses its SRID;
//   - GeoJSON geometry objects ({"type": "Point", "coordinates": [1, 2]});
//   - WKB bytes (Parquet binary columns and GEOMETRY/GEOGRAPHY columns).
//
// A WKB value is checked before it is decoded: every count must fit in the
// bytes that follow it, so a hostile count cannot make the decoder allocate
// more than the value's own size (go-geom's decoder trusts counts).

// Geo encodings a ColumnMapping may name for text input.
const (
	GeoAuto    = ""        // GeoJSON when it starts with "{", hex WKB when it is all hex digits, else WKT
	GeoWKT     = "wkt"     // well-known text
	GeoWKBHex  = "wkb"     // WKB (or EWKB) bytes as hexadecimal text
	GeoGeoJSON = "geojson" // a GeoJSON geometry object
)

// ValidGeoEncoding reports whether e is a geo encoding a mapping may name.
func ValidGeoEncoding(e string) bool {
	switch e {
	case GeoAuto, GeoWKT, GeoWKBHex, GeoGeoJSON:
		return true
	}
	return false
}

// maxGeoDepth bounds how deeply geometry collections nest in one value.
const maxGeoDepth = 32

var emptyPointNaN = wkbcommon.WKBOptionEmptyPointHandling(wkbcommon.EmptyPointHandlingNaN)

// geoFromText converts one text value to ISO WKB. The error is the reason,
// written to follow the quoted value in a row error.
func geoFromText(s, enc string) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("is not a valid geometry")
		}
	}()
	t := strings.TrimSpace(s)
	switch enc {
	case GeoAuto:
		switch {
		case strings.HasPrefix(t, "{"):
			return geoFromGeoJSON([]byte(t))
		case looksHex(t):
			return geoFromHex(t)
		}
		return geoFromWKT(t)
	case GeoWKT:
		return geoFromWKT(t)
	case GeoWKBHex:
		return geoFromHex(t)
	case GeoGeoJSON:
		return geoFromGeoJSON([]byte(t))
	}
	return nil, fmt.Errorf("cannot be read: unknown geometry encoding %q", enc)
}

// looksHex reports whether s could be hex WKB: an even number (at least
// 18: byte order, type and one count) of hexadecimal digits.
func looksHex(s string) bool {
	if len(s) < 18 || len(s)%2 != 0 {
		return false
	}
	for i := range len(s) {
		if _, ok := unhex(s[i]); !ok {
			return false
		}
	}
	return true
}

func geoFromWKT(s string) ([]byte, error) {
	// EWKT: "SRID=4326;POINT (1 2)". The column's CRS applies.
	if len(s) > 5 && strings.EqualFold(s[:5], "SRID=") {
		if i := strings.IndexByte(s, ';'); i > 5 {
			if _, err := strconv.ParseUint(s[5:i], 10, 32); err == nil {
				s = strings.TrimSpace(s[i+1:])
			}
		}
	}
	g, err := wkt.Unmarshal(s)
	if err != nil {
		return nil, fmt.Errorf("is not valid WKT (%s)", trimGeomErr(err))
	}
	return marshalWKB(g)
}

func geoFromHex(s string) ([]byte, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, errors.New("is not hexadecimal WKB")
	}
	return normalizeWKB(b)
}

func geoFromGeoJSON(raw []byte) ([]byte, error) {
	var g geom.T
	if err := geojson.Unmarshal(raw, &g); err != nil {
		return nil, fmt.Errorf("is not a GeoJSON geometry (%s)", trimGeomErr(err))
	}
	if g == nil {
		return nil, errors.New("is not a GeoJSON geometry")
	}
	return marshalWKB(g)
}

func marshalWKB(g geom.T) ([]byte, error) {
	b, err := wkb.Marshal(g, wkb.NDR, emptyPointNaN)
	if err != nil {
		return nil, fmt.Errorf("cannot be written as WKB (%s)", trimGeomErr(err))
	}
	return b, nil
}

// trimGeomErr shortens a go-geom error for a row error message.
func trimGeomErr(err error) string {
	msg := err.Error()
	// go-geom's WKT errors add lines with the input and a caret; keep the first.
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = strings.TrimSpace(msg[:i])
	}
	for _, p := range []string{"wkb: ", "wkt: ", "geojson: "} {
		msg = strings.TrimPrefix(msg, p)
	}
	if len(msg) > 120 {
		msg = msg[:120] + "…"
	}
	return msg
}

// appendWKB appends WKB bytes to the builder of a geometry or geography
// column (a GeoArrow WKB extension builder).
func appendWKB(b array.Builder, w []byte) error {
	switch bb := b.(type) {
	case *geoarrow.WKBBuilder:
		bb.Append(geoarrow.WKBBytes(w))
		return nil
	case *array.ExtensionBuilder:
		if sb, ok := bb.StorageBuilder().(*array.BinaryBuilder); ok {
			sb.Append(w)
			return nil
		}
	}
	return fmt.Errorf("%w: unexpected builder %T for a geometry column", ErrMapping, b)
}

// normalizeWKB checks WKB bytes and returns them as ISO WKB: unchanged when
// they are ISO WKB already, rewritten (little-endian, without the SRID) when
// they are EWKB. The result may alias b.
func normalizeWKB(b []byte) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, errors.New("is not valid WKB")
		}
	}()
	w := wkbWalker{b: b}
	if err := w.geometry(0, 0); err != nil {
		return nil, err
	}
	if w.i != len(b) {
		return nil, fmt.Errorf("is not valid WKB (%d bytes follow the geometry)", len(b)-w.i)
	}
	if w.ewkb {
		g, err := ewkb.Unmarshal(b)
		if err != nil {
			return nil, fmt.Errorf("is not valid EWKB (%s)", trimGeomErr(err))
		}
		return marshalWKB(g)
	}
	// Decode as iceberg-go's metrics will, so a value it would refuse fails
	// here, as a row error.
	if _, err := wkb.Unmarshal(b, emptyPointNaN); err != nil {
		return nil, fmt.Errorf("is not valid WKB (%s)", trimGeomErr(err))
	}
	return b, nil
}

// wkbWalker checks the shape of a WKB or EWKB value: byte orders, types,
// and that every count fits in the remaining bytes.
type wkbWalker struct {
	b    []byte
	i    int
	ewkb bool
}

var errWKBShort = errors.New("is not valid WKB (too short)")

func (w *wkbWalker) u32(bo binary.ByteOrder) (uint32, error) {
	if len(w.b)-w.i < 4 {
		return 0, errWKBShort
	}
	v := bo.Uint32(w.b[w.i:])
	w.i += 4
	return v, nil
}

// coords skips n coordinates of dims values each.
func (w *wkbWalker) coords(n uint64, dims int) error {
	need := n * uint64(dims) * 8
	if need > uint64(len(w.b)-w.i) {
		return errWKBShort
	}
	w.i += int(need)
	return nil
}

var wkbTypeNames = [...]string{"", "Point", "LineString", "Polygon", "MultiPoint", "MultiLineString", "MultiPolygon", "GeometryCollection"}

// geometry checks one geometry. want is the type a multi-geometry's members
// must have (0: any).
func (w *wkbWalker) geometry(depth int, want uint32) error {
	if depth > maxGeoDepth {
		return fmt.Errorf("is not supported: geometry collections nest more than %d levels deep", maxGeoDepth)
	}
	if w.i >= len(w.b) {
		return errWKBShort
	}
	var bo binary.ByteOrder
	switch w.b[w.i] {
	case 0:
		bo = binary.BigEndian
	case 1:
		bo = binary.LittleEndian
	default:
		return fmt.Errorf("is not valid WKB (byte order %d)", w.b[w.i])
	}
	w.i++
	t, err := w.u32(bo)
	if err != nil {
		return err
	}
	dims := 2
	var base uint32
	if t&0xE0000000 != 0 {
		// EWKB: Z, M and SRID flags in the high bits.
		w.ewkb = true
		if t&0x80000000 != 0 {
			dims++
		}
		if t&0x40000000 != 0 {
			dims++
		}
		if t&0x20000000 != 0 {
			if _, err := w.u32(bo); err != nil {
				return err
			}
		}
		base = t & 0x0FFFFFFF
	} else {
		switch t / 1000 {
		case 0:
		case 1, 2:
			dims = 3
		case 3:
			dims = 4
		default:
			return fmt.Errorf("is not supported: WKB geometry type %d", t)
		}
		base = t % 1000
	}
	if base < 1 || base > 7 {
		return fmt.Errorf("is not supported: WKB geometry type %d (only points, lines, polygons, their multi forms and collections)", t)
	}
	if want != 0 && base != want {
		return fmt.Errorf("is not valid WKB (a %s holds a %s)", wkbTypeNames[want+3], wkbTypeNames[base])
	}
	switch base {
	case 1:
		return w.coords(1, dims)
	case 2:
		n, err := w.u32(bo)
		if err != nil {
			return err
		}
		return w.coords(uint64(n), dims)
	case 3:
		rings, err := w.u32(bo)
		if err != nil {
			return err
		}
		for range rings { // each ring takes at least 4 bytes, so this ends with the bytes
			n, err := w.u32(bo)
			if err != nil {
				return err
			}
			if err := w.coords(uint64(n), dims); err != nil {
				return err
			}
		}
		return nil
	}
	n, err := w.u32(bo)
	if err != nil {
		return err
	}
	var member uint32
	if base <= 6 {
		member = base - 3
	}
	for range n { // each member takes at least 5 bytes
		if err := w.geometry(depth+1, member); err != nil {
			return err
		}
	}
	return nil
}
