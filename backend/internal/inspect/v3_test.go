package inspect

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
)

func f64(v float64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, math.Float64bits(v))
	return b
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// Geometry/geography bounds: "A single point, encoded as a x:y:z:m
// concatenation of its 8-byte little-endian IEEE 754 coordinate values … x:y
// if z and m are both unset, x:y:z if only m is unset, and x:y:NaN:m if only
// z is unset" (spec, Appendix D).
func TestDecodeGeoBounds(t *testing.T) {
	cases := []struct {
		typ  string
		b    []byte
		want string
	}{
		{"geometry", cat(f64(1.5), f64(-2)), "POINT (1.5 -2)"},
		{"geometry(srid:4326)", cat(f64(10), f64(20), f64(30)), "POINT Z (10 20 30)"},
		{"geography", cat(f64(-179.5), f64(45), f64(math.NaN()), f64(7)), "POINT M (-179.5 45 7)"},
		{"geography(srid:4326, spherical)", cat(f64(1), f64(2), f64(3), f64(4)), "POINT ZM (1 2 3 4)"},
	}
	for _, c := range cases {
		v, ok := DecodeBound(c.typ, c.b)
		if !ok || v.String() != c.want {
			t.Errorf("%s %x: got %q (ok=%v), want %q", c.typ, c.b, v.String(), ok, c.want)
		}
	}
	for name, b := range map[string][]byte{
		"empty":       nil,
		"8 bytes":     f64(1),
		"40 bytes":    cat(f64(1), f64(2), f64(3), f64(4), f64(5)),
		"odd length":  cat(f64(1), f64(2), []byte{0}),
		"NaN x":       cat(f64(math.NaN()), f64(2)),
		"infinite y":  cat(f64(1), f64(math.Inf(1))),
		"well-known?": []byte("POINT (1 2)"),
	} {
		if _, ok := DecodeBound("geometry", b); ok {
			t.Errorf("%s: malformed geometry bound accepted", name)
		}
	}
}

func TestGeoBoundingBoxMerge(t *testing.T) {
	pt := func(x, y float64) GeoPoint { return GeoPoint{X: x, Y: y} }
	z := func(v float64) *float64 { return &v }
	var g geoAgg
	g.add(false, GeoPoint{X: 0, Y: 0, Z: z(5)}, GeoPoint{X: 10, Y: 10, Z: z(6)})
	g.add(false, pt(-5, 2), pt(3, 20))
	g.add(false, pt(50, 0), pt(40, 1)) // xmin > xmax: malformed for geometry, ignored
	box, lo, hi := g.result()
	if box.XMin != -5 || box.XMax != 10 || box.YMin != 0 || box.YMax != 20 || *box.ZMin != 5 || *box.ZMax != 6 || box.CrossesAntimeridian {
		t.Fatalf("geometry box: %+v", box)
	}
	if lo != "POINT Z (-5 0 5)" || hi != "POINT Z (10 20 6)" {
		t.Fatalf("corners: %s %s", lo, hi)
	}
	// Geography: xmin > xmax means the box crosses the antimeridian.
	var w geoAgg
	w.add(true, pt(170, -10), pt(-170, 10))
	w.add(true, pt(0, 0), pt(1, 30))
	box, _, _ = w.result()
	if !box.CrossesAntimeridian || box.XMin != -180 || box.XMax != 180 || box.YMin != -10 || box.YMax != 30 {
		t.Fatalf("geography box: %+v", box)
	}
	var none geoAgg
	if b, _, _ := none.result(); b != nil {
		t.Fatal("empty aggregate produced a box")
	}
}

// variant builds a variant bounds value (Parquet Variant encoding): v1
// metadata with 1-byte offsets holding keys, then an object with 1-byte field
// ids and offsets whose values are the given encoded variant values.
func variant(keys []string, values [][]byte) []byte {
	md := []byte{0x01, byte(len(keys)), 0}
	var strs []byte
	for _, k := range keys {
		strs = append(strs, k...)
		md = append(md, byte(len(strs)))
	}
	md = append(md, strs...)
	obj := []byte{0x02, byte(len(keys))}
	for i := range keys {
		obj = append(obj, byte(i))
	}
	var vals []byte
	for _, v := range values {
		obj = append(obj, byte(len(vals)))
		vals = append(vals, v...)
	}
	obj = append(obj, byte(len(vals)))
	return cat(md, obj, vals)
}

func prim(typeID byte, data ...byte) []byte { return append([]byte{typeID << 2}, data...) }

func shortStr(s string) []byte { return append([]byte{byte(len(s))<<2 | 1}, s...) }

func TestDecodeVariantBounds(t *testing.T) {
	longStr := append(prim(16), append(le32(5), "hello"...)...)
	ts := append(prim(12), le64(1_700_000_000_000_000)...)
	b := variant(
		[]string{"$", "$['a']", "$['b']", "$['c']", "$['d']", "$['e']", "$['f']", "$['g']", "$['h']"},
		[][]byte{
			prim(0),                      // null: no bound
			prim(3, 0xfb),                // int8 -5
			shortStr("hi"),               // short string
			prim(8, 2, 0x39, 0x30, 0, 0), // decimal4 scale 2: 12345 → 123.45
			longStr,                      // string
			prim(11, le32(8035)...),      // date
			ts,                           // timestamp (UTC, micros)
			prim(7, f64(2.5)...),         // double
			{0x03, 0},                    // an empty array: not a bound
		},
	)
	fs, ok := DecodeVariantBounds(b)
	if !ok {
		t.Fatal("not decoded")
	}
	got := map[string]string{}
	for _, f := range fs {
		got[f.Path] = f.Value.typ + " " + f.Value.String()
	}
	want := map[string]string{
		"$['a']": "long -5", "$['b']": "string hi", "$['c']": "decimal(38, 2) 123.45", "$['d']": "string hello",
		"$['e']": "date 1992-01-01", "$['f']": "timestamptz 2023-11-14 22:13:20.000000Z", "$['g']": "double 2.5",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q want %q", k, got[k], v)
		}
	}
	v, ok := DecodeBound("variant", b)
	if !ok || !strings.HasPrefix(v.String(), "$['a']=-5, $['b']=hi") {
		t.Fatalf("variant summary: %q", v.String())
	}
}

// Hostile or broken variant bounds are rejected without panicking or
// allocating what the input declares.
func TestDecodeVariantBoundsHostile(t *testing.T) {
	good := variant([]string{"$['a']"}, [][]byte{prim(3, 1)})
	cases := map[string][]byte{
		"empty":                 nil,
		"bad version":           append([]byte{0x02}, good[1:]...),
		"huge dictionary":       {0xc1, 0xff, 0xff, 0xff, 0x7f, 0},
		"offsets past the end":  {0x01, 1, 0, 200, 'a'},
		"first offset not zero": {0x01, 1, 1, 1, 'a', 0x02, 0, 0},
		"truncated object":      good[:len(good)-3],
		"not an object":         cat([]byte{0x01, 0, 0}, prim(3, 1)),
		"huge element count":    cat([]byte{0x01, 0, 0}, []byte{0x02 | 1<<6, 0xff, 0xff, 0xff, 0x7f}),
		"field id out of range": cat([]byte{0x01, 1, 0, 1, 'a'}, []byte{0x02, 1, 5, 0, 2}, prim(3, 1)),
		"offset past values":    cat([]byte{0x01, 1, 0, 1, 'a'}, []byte{0x02, 1, 0, 0, 9}, prim(3, 1)),
		"short int64":           variant([]string{"a"}, [][]byte{prim(6, 1, 2)}),
		"string size too big":   variant([]string{"a"}, [][]byte{append(prim(16), le32(1<<30)...)}),
		"decimal scale > 38":    variant([]string{"a"}, [][]byte{prim(8, 39, 1, 0, 0, 0)}),
	}
	for name, b := range cases {
		if _, ok := DecodeVariantBounds(b); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	// Truncating a valid value anywhere never panics.
	for i := range good {
		DecodeVariantBounds(good[:i])
	}
}

func FuzzDecodeVariantBounds(f *testing.F) {
	f.Add(variant([]string{"$['a']", "$['b']"}, [][]byte{prim(5, le32(7)...), shortStr("x")}))
	f.Fuzz(func(t *testing.T, b []byte) { DecodeVariantBounds(b) })
}

func TestVariantBoundsMerge(t *testing.T) {
	a := variantAgg{}
	dec := func(keys []string, vals [][]byte) []VariantField {
		fs, ok := DecodeVariantBounds(variant(keys, vals))
		if !ok {
			t.Fatal("not decoded")
		}
		return fs
	}
	a.add(dec([]string{"$['n']", "$['s']"}, [][]byte{prim(3, 5), shortStr("m")}), false)
	a.add(dec([]string{"$['n']", "$['s']"}, [][]byte{prim(3, 9), shortStr("q")}), true)
	a.add(dec([]string{"$['n']", "$['s']"}, [][]byte{prim(4, 0xfe, 0xff), prim(5, le32(1)...)}), false) // n: int16 -2 (same class); s: now an int
	a.add(dec([]string{"$['n']"}, [][]byte{prim(6, le64(100)...)}), true)
	got := a.result()
	if len(got) != 2 || got[0].Path != "$['n']" || got[0].Lower != "-2" || got[0].Upper != "100" || got[0].Type != "long" {
		t.Fatalf("n: %+v", got)
	}
	if !got[1].MixedTypes || got[1].Lower != "" {
		t.Fatalf("s: %+v", got[1])
	}
}

// End to end: geometry, variant and multi-argument partition fields, and
// encryption key_metadata of manifests and data files.
func TestInspectV3BoundsSourceIDsAndKeyMetadata(t *testing.T) {
	const loc = "s3://wh/ns/t"
	kv := func(name string, id int, val string) string {
		return `{"name":"` + name + `","type":["null",{"type":"array","logicalType":"map","items":{"type":"record","name":"k` + name + `","fields":[{"name":"key","type":"int"},{"name":"value","type":"` + val + `"}]}}],"default":null,"field-id":` + strconv.Itoa(id) + `}`
	}
	entrySchema := `{"type":"record","name":"manifest_entry","fields":[
 {"name":"status","type":"int","field-id":0},
 {"name":"snapshot_id","type":["null","long"],"default":null,"field-id":1},
 {"name":"sequence_number","type":["null","long"],"default":null,"field-id":3},
 {"name":"file_sequence_number","type":["null","long"],"default":null,"field-id":4},
 {"name":"data_file","field-id":2,"type":{"type":"record","name":"r2","fields":[
  {"name":"content","type":"int","field-id":134},
  {"name":"file_path","type":"string","field-id":100},
  {"name":"file_format","type":"string","field-id":101},
  {"name":"partition","field-id":102,"type":{"type":"record","name":"r102","fields":[{"name":"id_region_bucket","type":["null","int"],"default":null,"field-id":1000}]}},
  {"name":"record_count","type":"long","field-id":103},
  {"name":"file_size_in_bytes","type":"long","field-id":104},
  ` + kv("value_counts", 109, "long") + `,
  ` + kv("lower_bounds", 125, "bytes") + `,
  ` + kv("upper_bounds", 128, "bytes") + `,
  {"name":"key_metadata","type":["null","bytes"],"default":null,"field-id":131}]}}]}`
	listSchema := `{"type":"record","name":"manifest_file","fields":[
 {"name":"manifest_path","type":"string","field-id":500},
 {"name":"manifest_length","type":"long","field-id":501},
 {"name":"partition_spec_id","type":"int","field-id":502},
 {"name":"content","type":"int","field-id":517},
 {"name":"key_metadata","type":["null","bytes"],"default":null,"field-id":519}]}`
	pair := func(id int, v any) map[string]any { return map[string]any{"key": id, "value": v} }
	dataFile := func(path string, geoLo, geoHi, varLo, varHi []byte, key []byte) map[string]any {
		var km any
		if key != nil {
			km = map[string]any{"bytes": key}
		}
		return map[string]any{"status": 1, "snapshot_id": long(7), "sequence_number": nil, "file_sequence_number": nil, "data_file": map[string]any{
			"content": 0, "file_path": path, "file_format": "PARQUET", "partition": map[string]any{"id_region_bucket": map[string]any{"int": 3}},
			"record_count": int64(10), "file_size_in_bytes": int64(1000),
			"value_counts": map[string]any{"array": []any{pair(2, int64(10)), pair(3, int64(10))}},
			"lower_bounds": map[string]any{"array": []any{pair(2, geoLo), pair(3, varLo)}},
			"upper_bounds": map[string]any{"array": []any{pair(2, geoHi), pair(3, varHi)}},
			"key_metadata": km,
		}}
	}
	manifest := avroFile(t, entrySchema,
		dataFile(loc+"/data/a.parquet", cat(f64(0), f64(0)), cat(f64(10), f64(5)),
			variant([]string{"$['age']"}, [][]byte{prim(3, 20)}), variant([]string{"$['age']"}, [][]byte{prim(3, 30)}), []byte("opaque-key-metadata")),
		dataFile(loc+"/data/b.parquet", cat(f64(-3), f64(1)), cat(f64(4), f64(8)),
			variant([]string{"$['age']"}, [][]byte{prim(3, 18)}), variant([]string{"$['age']"}, [][]byte{prim(3, 25)}), nil),
	)
	objects := map[string][]byte{
		"ns/t/metadata/m.avro": manifest,
		"ns/t/metadata/list.avro": avroFile(t, listSchema, map[string]any{"manifest_path": loc + "/metadata/m.avro", "manifest_length": int64(len(manifest)),
			"partition_spec_id": 0, "content": 0, "key_metadata": map[string]any{"bytes": []byte{1, 2, 3, 4, 5, 6, 7, 8}}}),
	}
	md := `{"metadata":{"format-version":3,"location":"` + loc + `","current-snapshot-id":7,"current-schema-id":0,
		"schemas":[{"schema-id":0,"fields":[{"id":1,"name":"id","type":"long"},{"id":2,"name":"shape","type":"geometry(srid:4326)"},{"id":3,"name":"attrs","type":"variant"},{"id":4,"name":"region","type":"string"}]}],
		"partition-specs":[{"spec-id":0,"fields":[{"name":"id_region_bucket","transform":"bucket[8]","source-ids":[1,4],"field-id":1000}]}],
		"snapshots":[{"snapshot-id":7,"manifest-list":"` + loc + `/metadata/list.avro","key-id":"k1"}]}}`
	fetch := func(_ context.Context, _, key string) ([]byte, error) { return objects[key], nil }
	res, err := Inspect(context.Background(), []byte(md), "", fetch, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if res.Manifests[0].KeyMetadataSize != 8 || res.Summary.KeyMetadataFiles != 1 {
		t.Fatalf("key metadata: manifest %d, files %d", res.Manifests[0].KeyMetadataSize, res.Summary.KeyMetadataFiles)
	}
	sizes := map[string]int{}
	for _, f := range res.Files {
		sizes[f.Path] = f.KeyMetadataSize
		if len(f.Partition) != 1 || f.Partition[0].Name != "id_region_bucket" || f.Partition[0].Value != "3" {
			t.Fatalf("partition of a multi-argument transform: %+v", f.Partition)
		}
	}
	if sizes[loc+"/data/a.parquet"] != len("opaque-key-metadata") || sizes[loc+"/data/b.parquet"] != 0 {
		t.Fatalf("file key metadata sizes: %v", sizes)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "opaque-key-metadata") || strings.Contains(string(raw), "b3BhcXVl") {
		t.Fatal("key metadata bytes leaked into the result")
	}
	cols := map[string]Column{}
	for _, c := range res.Columns {
		cols[c.Path] = c
	}
	shape := cols["shape"]
	if shape.BBox == nil || shape.BBox.XMin != -3 || shape.BBox.XMax != 10 || shape.BBox.YMin != 0 || shape.BBox.YMax != 8 || shape.Lower != "POINT (-3 0)" || shape.Upper != "POINT (10 8)" {
		t.Fatalf("geometry column: %+v %+v", shape, shape.BBox)
	}
	attrs := cols["attrs"]
	if len(attrs.VariantBounds) != 1 || attrs.VariantBounds[0].Lower != "18" || attrs.VariantBounds[0].Upper != "30" || attrs.Lower != "$['age']=18" {
		t.Fatalf("variant column: %+v", attrs)
	}
}

func TestSpecFieldSources(t *testing.T) {
	var fs []specFieldJSON
	if err := json.Unmarshal([]byte(`[{"name":"a","transform":"day","source-id":3},{"name":"b","transform":"bucket[4]","source-ids":[1,2]},{"name":"c","transform":"identity","source-id":0,"source-ids":[9]}]`), &fs); err != nil {
		t.Fatal(err)
	}
	if got := fs[0].Sources(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("source-id: %v", got)
	}
	if got := fs[1].Sources(); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("source-ids: %v", got)
	}
	if got := fs[2].Sources(); len(got) != 1 || got[0] != 0 {
		t.Fatalf("source-id takes precedence: %v", got)
	}
}
