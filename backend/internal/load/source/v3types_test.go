package source

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/variant"
	"github.com/apache/iceberg-go"
	geoarrow "github.com/geoarrow/geoarrow-go"
	"github.com/twpayne/go-geom/encoding/wkb"
	"github.com/twpayne/go-geom/encoding/wkt"
)

// wktOfWKB renders WKB as WKT (for comparisons).
func wktOfWKB(t testing.TB, b []byte) string {
	t.Helper()
	g, err := wkb.Unmarshal(b, emptyPointNaN)
	if err != nil {
		t.Fatalf("WKB %x: %v", b, err)
	}
	s, err := wkt.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// readV3 drains a reader like readAll, but renders geometry values as WKT
// and variant values as JSON.
func readV3(t *testing.T, rdr array.RecordReader) ([]string, error) {
	t.Helper()
	defer rdr.Release()
	var rows []string
	for rdr.Next() {
		rec := rdr.RecordBatch()
		for i := range int(rec.NumRows()) {
			var cells []string
			for _, c := range rec.Columns() {
				cells = append(cells, renderV3(t, c, i))
			}
			rows = append(rows, strings.Join(cells, "|"))
		}
	}
	return rows, rdr.Err()
}

func renderV3(t *testing.T, c arrow.Array, i int) string {
	switch a := c.(type) {
	case *extensions.VariantArray:
		if a.Storage().IsNull(i) {
			return "null"
		}
		v, err := a.Value(i)
		if err != nil {
			t.Fatal(err)
		}
		j, err := v.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		return string(j)
	case array.ExtensionArray:
		if a.ExtensionType().ExtensionName() == geoarrow.ExtensionNameWKB {
			if a.IsNull(i) {
				return "null"
			}
			return wktOfWKB(t, a.Storage().(*array.Binary).Value(i))
		}
	}
	if c.IsNull(i) {
		return "null"
	}
	return c.ValueStr(i)
}

func mustGeometry(t testing.TB, crs string) iceberg.GeometryType {
	g, err := iceberg.GeometryTypeOf(crs)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func mustGeography(t testing.TB, crs, alg string) iceberg.GeographyType {
	g, err := iceberg.GeographyTypeOf(crs, alg)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func pointWKB(order binary.AppendByteOrder, typ uint32, coords ...float64) []byte {
	b := []byte{1}
	if order.String() == binary.BigEndian.String() {
		b[0] = 0
	}
	b = order.AppendUint32(b, typ)
	for _, c := range coords {
		b = order.AppendUint64(b, math.Float64bits(c))
	}
	return b
}

func TestGeoFromText(t *testing.T) {
	le, be := binary.LittleEndian, binary.BigEndian
	isoZ := hex.EncodeToString(pointWKB(le, 1001, 1, 2, 3))
	bigEndian := hex.EncodeToString(pointWKB(be, 1, 5, 6))
	// PostGIS: SRID=4326;POINT(1 2) as EWKB.
	ewkbSRID := "0101000020E6100000000000000000F03F0000000000000040"
	multi := func(n uint32) string { // a MultiPoint claiming n points
		return hex.EncodeToString(le.AppendUint32(le.AppendUint32([]byte{1}, 4), n))
	}
	line := func(n uint32) string { // a LineString claiming n points, holding one
		b := le.AppendUint32(le.AppendUint32([]byte{1}, 2), n)
		return hex.EncodeToString(le.AppendUint64(le.AppendUint64(b, 0), 0))
	}
	for _, tc := range []struct{ in, enc, want, err string }{
		{in: "POINT (1 2)", want: "POINT (1 2)"},
		{in: "  point(1 2)  ", enc: GeoWKT, want: "POINT (1 2)"},
		{in: "SRID=4326;POINT(1 2)", want: "POINT (1 2)"},
		{in: "POLYGON ((0 0, 4 0, 4 4, 0 0))", want: "POLYGON ((0 0, 4 0, 4 4, 0 0))"},
		{in: "MULTILINESTRING ((0 0, 1 1), (2 2, 3 3))", want: "MULTILINESTRING ((0 0, 1 1), (2 2, 3 3))"},
		{in: "GEOMETRYCOLLECTION (POINT (1 2), LINESTRING (0 0, 1 1))", want: "GEOMETRYCOLLECTION (POINT (1 2), LINESTRING (0 0, 1 1))"},
		{in: "POINT Z (1 2 3)", want: "POINT Z (1 2 3)"},
		{in: "POINT EMPTY", want: "POINT EMPTY"},
		{in: isoZ, want: "POINT Z (1 2 3)"},
		{in: strings.ToUpper(bigEndian), enc: GeoWKBHex, want: "POINT (5 6)"},
		{in: ewkbSRID, want: "POINT (1 2)"},
		{in: `{"type": "Point", "coordinates": [1, 2]}`, want: "POINT (1 2)"},
		{in: `{"type":"LineString","coordinates":[[0,0],[1,1]]}`, enc: GeoGeoJSON, want: "LINESTRING (0 0, 1 1)"},
		{in: "POINT (1)", err: "is not valid WKT"},
		{in: "CIRCLE (1 2)", err: "is not valid WKT"},
		{in: "POINT (1 2)", enc: GeoWKBHex, err: "is not hexadecimal WKB"},
		{in: isoZ, enc: GeoWKT, err: "is not valid WKT"},
		{in: "POINT (1 2)", enc: GeoGeoJSON, err: "is not a GeoJSON geometry"},
		{in: `{"type": "Feature"}`, err: "is not a GeoJSON geometry"},
		{in: `{"type": "Point", "coordinates": "x"}`, err: "is not a GeoJSON geometry"},
		{in: multi(math.MaxUint32), err: "too short"},
		{in: line(math.MaxUint32), err: "too short"},
		{in: line(1) + "00", err: "1 bytes follow the geometry"},
		{in: hex.EncodeToString(pointWKB(le, 17, 1, 2)), err: "WKB geometry type 17"},
		{in: "02" + isoZ[2:], err: "byte order 2"},
		{in: "0104000000010000000102000000000000000000", err: "a MultiPoint holds a LineString"},
	} {
		got, err := geoFromText(tc.in, tc.enc)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q (%q): error %v, want %q", tc.in, tc.enc, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q (%q): %v", tc.in, tc.enc, err)
			continue
		}
		if s := wktOfWKB(t, got); s != tc.want {
			t.Errorf("%q: %s, want %s", tc.in, s, tc.want)
		}
		if got[0] == 1 && binary.LittleEndian.Uint32(got[1:])&0xE0000000 != 0 {
			t.Errorf("%q: EWKB flags left in %x", tc.in, got)
		}
	}
	// Deeply nested collections are refused before decoding.
	deep := []byte{}
	for range maxGeoDepth + 2 {
		deep = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(append(deep, 1), 7), 1)
	}
	if _, err := normalizeWKB(deep); err == nil || !strings.Contains(err.Error(), "nest") {
		t.Errorf("deep collection: %v", err)
	}
}

func TestVariantFromJSON(t *testing.T) {
	for _, tc := range []struct{ in, want, err string }{
		{in: `{"b": [1, 2.5, "x"], "a": {"c": null}}`, want: `{"a":{"c":null},"b":[1,2.5,"x"]}`},
		{in: `{"a": 1, "a": 2}`, want: `{"a":2}`},
		{in: `"text"`, want: `"text"`},
		{in: `12`, want: `12`},
		{in: ` true `, want: `true`},
		{in: `12345678901234567890123`, want: `12345678901234567890123`},
		{in: `text`, err: "is not valid JSON"},
		{in: `{"a": 1} x`, err: "is not valid JSON"},
		{in: `{"a":`, err: "is not valid JSON"},
		{in: strings.Repeat("[", maxVariantDepth+1) + strings.Repeat("]", maxVariantDepth+1), err: "levels deep"},
		{in: "\"\xff\"", err: "UTF-8"},
	} {
		v, err := variantFromJSON(tc.in)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q: error %v, want %q", tc.in, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		j, _ := v.MarshalJSON()
		if string(j) != tc.want {
			t.Errorf("%q: %s, want %s", tc.in, j, tc.want)
		}
	}
	if _, err := variantFromJSON(" null "); !errors.Is(err, errJSONNull) {
		t.Errorf("null: %v", err)
	}
}

// v3Schema: id, v variant, g geometry, gg geography(srid:4326, karney).
func v3Schema(t testing.TB) *iceberg.Schema {
	return schemaOf(
		req("id", iceberg.PrimitiveTypes.Int64),
		opt("v", iceberg.VariantType{}),
		opt("g", iceberg.GeometryType{}),
		opt("gg", mustGeography(t, "srid:4326", "karney")),
	)
}

func TestOpenCSVVariantGeo(t *testing.T) {
	target := v3Schema(t)
	text := "id,v,g,gg\n" +
		`1,"{""a"": 1, ""b"": [true, null]}",POINT (1 2),"LINESTRING (0 0, 1 1)"` + "\n" +
		`2,"""plain""",0101000000000000000000F03F0000000000000040,"{""type"": ""Point"", ""coordinates"": [3, 4]}"` + "\n" +
		"3,,,\n" +
		"4,null,POINT EMPTY,POINT (5 6)\n"
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	rdr, err := Open(context.Background(), Options{Format: CSV, FormatVersion: 3}, Input{Reader: strings.NewReader(text)}, target,
		DefaultMapping(target, []string{"id", "v", "g", "gg"}), mem, Limits{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := readV3(t, rdr)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1|{"a":1,"b":[true,null]}|POINT (1 2)|LINESTRING (0 0, 1 1)`,
		`2|"plain"|POINT (1 2)|POINT (3 4)`,
		"3|null|null|null",
		"4|null|POINT EMPTY|POINT (5 6)",
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows:\n%s\nwant:\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
}

func TestOpenCSVVariantGeoRowErrors(t *testing.T) {
	target := v3Schema(t)
	text := "id,v,g,gg\n1,{\"a\":1},POINT (1 2),POINT (1 2)\n2,not json,POINT (1 2),\n3,1,POINT (1,\n4,2,,0102000000FFFFFFFF\n"
	mapping := []ColumnMapping{{Table: "id", File: "id"}, {Table: "v", File: "v"}, {Table: "g", File: "g", Encoding: GeoWKT}, {Table: "gg", File: "gg"}}
	open := func(opts Options) (array.RecordReader, error) {
		return Open(context.Background(), opts, Input{Reader: strings.NewReader(text)}, target, mapping, memory.DefaultAllocator, Limits{}, 100)
	}
	rdr, err := open(Options{Format: CSV, FormatVersion: 3})
	if err != nil {
		t.Fatal(err)
	}
	_, err = readV3(t, rdr)
	var re *RowErrors
	if !errors.As(err, &re) || len(re.Errors) != 3 {
		t.Fatalf("errors: %v", err)
	}
	for i, w := range []struct {
		line int64
		col  string
		msg  string
	}{{3, "v", "is not valid JSON"}, {4, "g", "is not valid WKT"}, {5, "gg", "too short"}} {
		e := re.Errors[i]
		if e.Line != w.line || e.Column != w.col || !strings.Contains(e.Message, w.msg) {
			t.Errorf("error %d: %+v, want line %d column %s %q", i, e, w.line, w.col, w.msg)
		}
	}

	// Skip mode leaves them out.
	rdr, err = open(Options{Format: CSV, FormatVersion: 3, SkipBadRows: true})
	if err != nil {
		t.Fatal(err)
	}
	rdr.Retain()
	defer rdr.Release()
	rows, err := readV3(t, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0] != `1|{"a":1}|POINT (1 2)|POINT (1 2)` || rdr.(SkipReport).SkippedRows() != 3 {
		t.Fatalf("skip: %v (%d skipped)", rows, rdr.(SkipReport).SkippedRows())
	}

	// An unknown encoding is refused before reading.
	mapping[2].Encoding = "kml"
	if _, err := open(Options{Format: CSV, FormatVersion: 3}); !errors.Is(err, ErrMapping) {
		t.Fatalf("bad encoding: %v", err)
	}
}

func TestOpenNDJSONVariantGeo(t *testing.T) {
	target := v3Schema(t)
	text := `{"id": 1, "v": {"k": [1, {"x": "y"}]}, "g": {"type": "Point", "coordinates": [1, 2]}, "gg": "POINT (3 4)"}
{"id": 2, "v": "str", "g": "0101000000000000000000F03F0000000000000040", "gg": null}
{"id": 3, "v": 12.5, "g": null}
{"id": 4, "v": null, "g": "POLYGON ((0 0, 1 0, 1 1, 0 0))", "gg": {"type": "LineString", "coordinates": [[0, 0], [1, 1]]}}
`
	mapping := DefaultMapping(target, []string{"id", "v", "g", "gg"})
	r2, err := Open(context.Background(), Options{Format: NDJSON, FormatVersion: 3}, Input{Reader: strings.NewReader(text)}, target, mapping, memory.DefaultAllocator, Limits{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := readV3(t, r2)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`1|{"k":[1,{"x":"y"}]}|POINT (1 2)|POINT (3 4)`,
		`2|"str"|POINT (1 2)|null`,
		`3|12.5|null|null`,
		`4|null|POLYGON ((0 0, 1 0, 1 1, 0 0))|LINESTRING (0 0, 1 1)`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Bad values are row errors with line and column; an explicit encoding
	// refuses the others.
	bad := `{"id": 1, "g": 12}
{"id": 2, "g": {"type": "Nope"}}
{"id": 3, "gg": {"type": "Point", "coordinates": [1, 2]}}
`
	mapping = []ColumnMapping{{Table: "id", File: "id"}, {Table: "g", File: "g"}, {Table: "gg", File: "gg", Encoding: GeoWKT}}
	_, _, err = openJSON(t, bad, target, mapping, Options{FormatVersion: 3}, Limits{}, 10)
	var re *RowErrors
	if !errors.As(err, &re) || len(re.Errors) != 3 {
		t.Fatalf("errors: %v", err)
	}
	for i, w := range []string{"is a JSON number, not a geometry", "is not a GeoJSON geometry", "is a JSON object, not a geometry"} {
		if e := re.Errors[i]; e.Line != int64(i+1) || !strings.Contains(e.Message, w) {
			t.Errorf("error %d: %+v, want %q", i, e, w)
		}
	}
}

// v3Parquet writes a file with a VARIANT column, a GEOMETRY(srid:3857)
// column, a GEOGRAPHY column, a binary WKB column and a JSON text column.
func v3Parquet(t testing.TB) []byte {
	geomT := geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage(), geoarrow.WKBWithMetadata(geoarrow.Metadata{CRS: []byte(`"3857"`), CRSType: geoarrow.CRSTypeSRID}))
	geogT := geoarrow.NewWKBType(geoarrow.WKBWithBinaryStorage(), geoarrow.WKBWithMetadata(geoarrow.Metadata{Edges: geoarrow.EdgeSpherical}))
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "v", Type: extensions.NewDefaultVariantType(), Nullable: true},
		{Name: "g", Type: geomT, Nullable: true},
		{Name: "gg", Type: geogT, Nullable: true},
		{Name: "raw", Type: arrow.BinaryTypes.Binary, Nullable: true},
		{Name: "doc", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "n", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	p := pointWKB(binary.LittleEndian, 1, 1, 2)
	for i := range 3 {
		if i == 1 {
			for k := range 6 {
				b.Field(k).AppendNull()
			}
			continue
		}
		v, _ := variant.ParseJSON(`{"i": `+string(rune('0'+i))+`}`, false)
		b.Field(0).(*extensions.VariantBuilder).Append(v)
		b.Field(1).(*geoarrow.WKBBuilder).Append(p)
		b.Field(2).(*geoarrow.WKBBuilder).Append(p)
		b.Field(3).(*array.BinaryBuilder).Append(p)
		b.Field(4).(*array.StringBuilder).Append(`[1, "two"]`)
		b.Field(5).(*array.Int64Builder).Append(int64(i))
	}
	rec := b.NewRecordBatch()
	defer rec.Release()
	return writeParquet(t, rec, false)
}

func TestParquetVariantGeo(t *testing.T) {
	data := v3Parquet(t)
	p, err := Infer(context.Background(), Options{Format: Parquet, FormatVersion: 3}, footerOf(data), int64(len(data)), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, f := range p.Schema.Fields() {
		types = append(types, f.Name+":"+f.Type.String())
	}
	if got := strings.Join(types, " "); got != "v:variant g:geometry(srid:3857) gg:geography raw:binary doc:string n:long" {
		t.Fatalf("v3 types: %s", got)
	}
	// On a v2 table: variant is left out, geometry is binary.
	p2, err := Infer(context.Background(), Options{Format: Parquet, FormatVersion: 2}, footerOf(data), int64(len(data)), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	types = nil
	for _, f := range p2.Schema.Fields() {
		types = append(types, f.Name+":"+f.Type.String())
	}
	if got := strings.Join(types, " "); got != "g:binary gg:binary raw:binary doc:string n:long" || len(p2.Warnings) != 3 {
		t.Fatalf("v2 types: %s %+v", got, p2.Warnings)
	}

	// Same types, binary WKB and JSON text into a v3 table.
	target := schemaOf(
		opt("v", iceberg.VariantType{}),
		opt("g", mustGeometry(t, "srid:3857")),
		opt("gg", mustGeography(t, "OGC:CRS84", "spherical")),
		opt("raw", iceberg.GeometryType{}),
		opt("doc", iceberg.VariantType{}),
	)
	mapping := DefaultMapping(target, p.Columns)
	if ws := CheckMappingFormat(Parquet, target, p.Schema, mapping, 3); blocking(ws) != nil {
		t.Fatalf("mapping: %+v", ws)
	}
	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	rdr, err := Open(context.Background(), Options{Format: Parquet, FormatVersion: 3}, Input{ReaderAt: bytes.NewReader(data), Size: int64(len(data))}, target, mapping, mem, Limits{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := readV3(t, rdr)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"i":0}|POINT (1 2)|POINT (1 2)|POINT (1 2)|[1,"two"]
null|null|null|null|null
{"i":2}|POINT (1 2)|POINT (1 2)|POINT (1 2)|[1,"two"]`
	if strings.Join(rows, "\n") != want {
		t.Fatalf("rows:\n%s", strings.Join(rows, "\n"))
	}

	// Refused: a long column into variant, a CRS that differs, geometry
	// into geography, and geometry into a string column.
	for _, tc := range []struct {
		file string
		to   iceberg.Type
		msg  string
	}{
		{"n", iceberg.VariantType{}, "only variant columns and JSON text"},
		{"g", iceberg.GeometryType{}, "not reprojected"},
		{"g", mustGeography(t, "srid:3857", "spherical"), "keeps geometry and geography apart"},
		{"g", iceberg.PrimitiveTypes.String, "cannot be loaded into a string column"},
		{"n", iceberg.GeometryType{}, "only WKB bytes"},
	} {
		tg := schemaOf(opt("c", tc.to))
		ws := CheckMappingFormat(Parquet, tg, p.Schema, []ColumnMapping{{Table: "c", File: tc.file}}, 3)
		if err := blocking(ws); err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s -> %s: %v, want %q", tc.file, tc.to, err, tc.msg)
		}
	}
}

func TestCheckMappingV3Text(t *testing.T) {
	target := v3Schema(t)
	inferred := schemaOf(opt("id", iceberg.PrimitiveTypes.Int64), opt("v", iceberg.PrimitiveTypes.Int64), opt("g", iceberg.PrimitiveTypes.String), opt("gg", iceberg.PrimitiveTypes.Date))
	mapping := DefaultMapping(target, []string{"id", "v", "g", "gg"})
	for _, f := range []Format{CSV, XLSX} {
		ws := CheckMappingFormat(f, target, inferred, mapping, 3)
		if err := blocking(ws); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		// How text is read into variant and geometry columns is a hint.
		hints := map[string]bool{}
		for _, w := range ws {
			hints[w.Column] = w.Hint
		}
		if !hints["v"] || !hints["g"] {
			t.Errorf("%s: hints %v in %+v", f, hints, ws)
		}
	}
	// NDJSON objects into geometry: read as GeoJSON, a hint.
	objs := schemaOf(opt("id", iceberg.PrimitiveTypes.Int64), opt("g", iceberg.NewStructType(opt("type", iceberg.PrimitiveTypes.String))))
	ws := CheckMappingFormat(NDJSON, target, objs, []ColumnMapping{{Table: "id", File: "id"}, {Table: "g", File: "g"}}, 3)
	var geoNote *Warning
	for i := range ws {
		if ws[i].Column == "g" {
			geoNote = &ws[i]
		}
	}
	if geoNote == nil || !geoNote.Hint || geoNote.Blocking || !strings.Contains(geoNote.Message, "GeoJSON geometries") {
		t.Errorf("ndjson objects into geometry: %+v", ws)
	}
	// NDJSON: numbers load as variants, not as geometries.
	err := blocking(CheckMappingFormat(NDJSON, target, inferred, mapping, 3))
	if err == nil || !strings.Contains(err.Error(), "`gg`") || strings.Contains(err.Error(), "`v`") {
		t.Errorf("ndjson: %v", err)
	}
	// Encodings: geometry columns only, known names only.
	for _, tc := range []struct {
		m   ColumnMapping
		msg string
	}{
		{ColumnMapping{Table: "v", File: "v", Encoding: GeoWKT}, "geometry and geography columns only"},
		{ColumnMapping{Table: "g", File: "g", Encoding: "kml"}, "unknown geometry encoding"},
	} {
		m := []ColumnMapping{{Table: "id", File: "id"}, tc.m}
		if err := blocking(CheckMappingFormat(CSV, target, inferred, m, 3)); err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%+v: %v", tc.m, err)
		}
	}
}

func FuzzGeoText(f *testing.F) {
	f.Add("POINT (1 2)", uint8(0))
	f.Add("0101000020E6100000000000000000F03F0000000000000040", uint8(2))
	f.Add(`{"type":"GeometryCollection","geometries":[{"type":"Point","coordinates":[1,2]}]}`, uint8(3))
	f.Add("0107000000020000000101000000000000000000F03F00000000000000400104000000FFFFFFFF", uint8(0))
	f.Add("SRID=1;MULTIPOLYGON (((0 0, 1 0, 1 1, 0 0)))", uint8(1))
	f.Fuzz(func(t *testing.T, s string, mode uint8) {
		enc := []string{GeoAuto, GeoWKT, GeoWKBHex, GeoGeoJSON}[mode%4]
		w, err := geoFromText(s, enc)
		if err != nil {
			return
		}
		// Whatever is accepted is ISO WKB that decodes, as iceberg-go's
		// metrics will decode it.
		if _, err := normalizeWKB(w); err != nil {
			t.Fatalf("%q: output %x does not check: %v", s, w, err)
		}
		if _, err := wkb.Unmarshal(w, emptyPointNaN); err != nil {
			t.Fatalf("%q: output %x does not decode: %v", s, w, err)
		}
	})
}

func FuzzWKB(f *testing.F) {
	f.Add(pointWKB(binary.LittleEndian, 1, 1, 2))
	f.Add(pointWKB(binary.BigEndian, 3001, 1, 2, 3, 4))
	f.Add([]byte{1, 4, 0, 0, 0, 255, 255, 255, 255})
	f.Add([]byte{1, 3, 0, 0, 0, 1, 0, 0, 0, 255, 255, 255, 127})
	f.Fuzz(func(t *testing.T, b []byte) {
		out, err := normalizeWKB(b)
		if err != nil {
			return
		}
		if len(out) > 2*len(b)+64 {
			t.Fatalf("output of %d bytes from %d", len(out), len(b))
		}
	})
}

func TestOpenXLSXVariantGeo(t *testing.T) {
	f, write := newExcel(t)
	must(t, f.SetSheetRow("Sheet1", "A1", &[]any{"id", "v", "g", "gg"}))
	must(t, f.SetSheetRow("Sheet1", "A2", &[]any{1, `{"a": [1, 2]}`, "POINT (1 2)", "0101000000000000000000F03F0000000000000040"}))
	must(t, f.SetSheetRow("Sheet1", "A3", &[]any{2, 2.5, `{"type": "Point", "coordinates": [3, 4]}`, nil}))
	must(t, f.SetSheetRow("Sheet1", "A4", &[]any{3, true, nil, "LINESTRING (0 0, 1 1)"}))
	must(t, f.SetSheetRow("Sheet1", "A5", &[]any{4, "word", "POINT (", nil}))
	data := write()
	target := v3Schema(t)
	rdr, err := openXLSXReader(t, data, target, Options{FormatVersion: 3, SkipBadRows: true}, []string{"id", "v", "g", "gg"})
	if err != nil {
		t.Fatal(err)
	}
	rdr.Retain()
	defer rdr.Release()
	rows, err := readV3(t, rdr)
	if err != nil {
		t.Fatal(err)
	}
	want := `1|{"a":[1,2]}|POINT (1 2)|POINT (1 2)
2|2.5|POINT (3 4)|null
3|true|null|LINESTRING (0 0, 1 1)`
	if strings.Join(rows, "\n") != want {
		t.Fatalf("rows:\n%s", strings.Join(rows, "\n"))
	}
	sk := rdr.(SkipReport)
	if sk.SkippedRows() != 1 || sk.SkippedSample()[0].Line != 5 || sk.SkippedSample()[0].Column != "v" {
		t.Fatalf("skipped: %d %+v", sk.SkippedRows(), sk.SkippedSample())
	}
}

func TestGeoTextErrorIsOneLine(t *testing.T) {
	_, err := geoFromText("POINT (1", GeoWKT)
	if err == nil || strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), "is not valid WKT") {
		t.Fatalf("error %q: want one line starting with the reason", err)
	}
}
