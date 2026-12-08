package load

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// previewTable answers a local preview of sales.<name> as user.
func (e *env) previewTable(user, name, limit string) (int, map[string]any, http.Header) {
	status, out, hdr, _ := e.previewTableRaw(user, name, limit)
	return status, out, hdr
}

// previewTableRaw also returns the rows exactly as sent.
func (e *env) previewTableRaw(user, name, limit string) (int, map[string]any, http.Header, string) {
	e.t.Helper()
	r := chi.NewRouter()
	r.Get("/c/{cluster}/p", func(w http.ResponseWriter, req *http.Request) {
		q := url.Values{}
		if limit != "" {
			q.Set("limit", limit)
		}
		e.h.TablePreview(w, req, tparams(name), q, "because")
	})
	req := httptest.NewRequest(http.MethodGet, "/c/dev/p", nil)
	req.Header.Set(testUserHeader, user)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		e.t.Fatalf("preview body %q: %v", w.Body.String(), err)
	}
	var raw struct{ Rows json.RawMessage }
	_ = json.Unmarshal(w.Body.Bytes(), &raw)
	return w.Code, out, w.Header(), string(raw.Rows)
}

// TestTablePreviewReadsRows: the UI server's own preview reads v3 types
// AIStor's preview cannot (geometry and geography as WKT, variant as JSON)
// and every other type in the JSON forms AIStor's preview uses.
func TestTablePreviewReadsRows(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	geog, err := iceberg.GeographyTypeOf("srid:4326", "karney")
	if err != nil {
		t.Fatal(err)
	}
	dec, err := iceberg.DecimalTypeOf(10, 2)
	if err != nil {
		t.Fatal(err)
	}
	sch := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "doc", Type: iceberg.VariantType{}},
		iceberg.NestedField{ID: 3, Name: "shape", Type: iceberg.GeometryType{}},
		iceberg.NestedField{ID: 4, Name: "route", Type: geog},
		iceberg.NestedField{ID: 5, Name: "amount", Type: dec},
		iceberg.NestedField{ID: 6, Name: "day", Type: iceberg.PrimitiveTypes.Date},
		iceberg.NestedField{ID: 7, Name: "at", Type: iceberg.PrimitiveTypes.TimestampTz},
		iceberg.NestedField{ID: 8, Name: "local", Type: iceberg.PrimitiveTypes.Timestamp},
		iceberg.NestedField{ID: 9, Name: "clock", Type: iceberg.PrimitiveTypes.Time},
		iceberg.NestedField{ID: 10, Name: "uid", Type: iceberg.PrimitiveTypes.UUID},
		iceberg.NestedField{ID: 11, Name: "ratio", Type: iceberg.PrimitiveTypes.Float64},
		iceberg.NestedField{ID: 12, Name: "ok", Type: iceberg.PrimitiveTypes.Bool},
		iceberg.NestedField{ID: 13, Name: "tags", Type: &iceberg.ListType{ElementID: 20, Element: iceberg.PrimitiveTypes.String}},
		iceberg.NestedField{ID: 14, Name: "addr", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{
			{ID: 21, Name: "zip", Type: iceberg.PrimitiveTypes.String},
			{ID: 22, Name: "city", Type: iceberg.PrimitiveTypes.String},
		}}},
		iceberg.NestedField{ID: 15, Name: "props", Type: &iceberg.MapType{KeyID: 23, KeyType: iceberg.PrimitiveTypes.String, ValueID: 24, ValueType: iceberg.PrimitiveTypes.Int64}},
	)
	e.createTable("places", 3, sch, nil)

	// Empty table: the schema, no rows.
	status, out, hdr := e.previewTable("alice", "places", "")
	if status != 200 || out["row_count"] != 0.0 || out["source"] != PreviewSourceUI || out["reason"] != "Read by this UI's server, not by AIStor: because. Geometry and geography are shown as WKT, variant values as JSON." || hdr.Get("X-Preview-Source") != PreviewSourceUI {
		t.Fatalf("empty preview: %d %v", status, out)
	}
	if cols, _ := json.Marshal(out["schema"]); !strings.Contains(string(cols), `{"name":"route","type":"geography(srid:4326, karney)"}`) {
		t.Fatalf("schema: %s", cols)
	}

	nd := `{"id": 1, "doc": {"b": [1, "x"], "a": null}, "shape": "POINT (10 20)", "route": "LINESTRING (0 0, 1 1)", "amount": "12.50", "day": "2026-01-02", "at": "2026-01-02T03:04:05.123456Z", "local": "2026-01-02T03:04:05", "clock": "12:34:56.789", "uid": "3f1d2c4b-1a2b-4c3d-8e9f-0a1b2c3d4e5f", "ratio": 0.25, "ok": true, "tags": ["x", "y"], "addr": {"zip": "02134", "city": "Boston"}, "props": {"k": 7}}
{"id": 2, "doc": 42, "amount": "-0.01", "tags": [], "addr": {"zip": null, "city": "Oslo"}, "props": {}}
{"id": 3}
`
	mapping := []source.ColumnMapping{}
	for _, f := range sch.Fields() {
		mapping = append(mapping, source.ColumnMapping{Table: f.Name, File: f.Name})
	}
	plan := Plan{Format: source.NDJSON, SchemaID: 0, Mapping: mapping, LoadID: uuid.NewString()}
	if r := e.load("alice", "places", plan, []byte(nd)); r.status != 200 || r.result.Rows != 3 {
		t.Fatalf("load: %s", r)
	}

	status, out, _, rows := e.previewTableRaw("alice", "places", "10")
	if status != 200 || out["row_count"] != 3.0 {
		t.Fatalf("preview: %d %v", status, out)
	}
	want := `[` +
		`[1,{"a":null,"b":[1,"x"]},"POINT (10 20)","LINESTRING (0 0, 1 1)","12.50","2026-01-02","2026-01-02T03:04:05.123456Z","2026-01-02T03:04:05","12:34:56.789","3f1d2c4b-1a2b-4c3d-8e9f-0a1b2c3d4e5f",0.25,true,["x","y"],{"zip":"02134","city":"Boston"},[{"key":"k","value":7}]],` +
		`[2,42,null,null,"-0.01",null,null,null,null,null,null,null,[],{"zip":null,"city":"Oslo"},[]],` +
		`[3,null,null,null,null,null,null,null,null,null,null,null,null,null,null]]`
	if rows != want {
		t.Fatalf("rows:\n%s\nwant:\n%s", rows, want)
	}

	// The limit is applied.
	if status, out, _ = e.previewTable("alice", "places", "2"); status != 200 || out["row_count"] != 2.0 {
		t.Fatalf("limit 2: %d %v", status, out)
	}
	// A data file that cannot be read: both reasons, as message and details.
	for _, df := range e.files("places") {
		_, key, _ := splitS3(df.FilePath())
		e.objs.Put("shop", key, []byte("not parquet"))
	}
	status, out, _ = e.previewTable("alice", "places", "10")
	ed, _ := out["error"].(map[string]any)
	det, _ := ed["details"].(map[string]any)
	if status != 502 || ed["type"] != "PreviewFailed" || det["notUsed"] != "because" || det["readFailed"] == "" ||
		!strings.HasPrefix(ed["message"].(string), "AIStor's preview was not used (because). The UI server's own read failed: ") {
		t.Fatalf("unreadable file: %d %v", status, out)
	}
	// A missing table answers 404.
	if status, out, _ = e.previewTable("alice", "missing", ""); status != 404 {
		t.Fatalf("missing table: %d %v", status, out)
	}
}

// Struct fields keep the schema's order in the JSON object.
func TestTablePreviewStructOrder(t *testing.T) {
	b, err := json.Marshal(orderedObject{keys: []string{"zip", "city"}, vals: []any{"1", nil}})
	if err != nil || string(b) != `{"zip":"1","city":null}` {
		t.Fatalf("%s %v", b, err)
	}
}

func TestTablePreviewCells(t *testing.T) {
	long := strings.Repeat("é", previewMaxCell)
	if c := cut(long); len(c) > previewMaxCell+len("…") || !strings.HasSuffix(c, "…") || !strings.HasPrefix(long, strings.TrimSuffix(c, "…")) {
		t.Fatalf("cut: %d bytes", len(c))
	}
	if got := geoText([]byte{1, 2, 3}); got != "WKB 010203" {
		t.Fatalf("bad WKB: %q", got)
	}
	if trimFraction("12:00:00.000000000") != "12:00:00" || trimFraction("12:00:00.500000000") != "12:00:00.5" {
		t.Fatal("trimFraction")
	}
	if floatValue(0.5) != 0.5 || floatValue(-1/zero()) != "-Infinity" {
		t.Fatal("floatValue")
	}
}

func zero() float64 { return 0 }

// A table without a name mapping is read with the one derived from its
// current schema; an existing mapping is kept.
func TestPreviewNameMapping(t *testing.T) {
	md := func(props string) []byte {
		return []byte(`{"metadata-location":"s3://shop/t/metadata/v1.json","metadata":{"format-version":2,"table-uuid":"9c12d441-03fe-4693-9a96-a0705ddf69c1","location":"s3://shop/t","last-sequence-number":0,"last-updated-ms":1,"last-column-id":2,` +
			`"schemas":[{"type":"struct","schema-id":0,"fields":[{"id":1,"name":"id","type":"long","required":false},{"id":2,"name":"name","type":"string","required":false}]}],"current-schema-id":0,` +
			`"partition-specs":[{"spec-id":0,"fields":[]}],"default-spec-id":0,"last-partition-id":999,"sort-orders":[{"order-id":0,"fields":[]}],"default-sort-order-id":0` + props + `}}`)
	}
	out, err := withNameMapping(md(`,"properties":{"owner":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := parseMetadata(out, false)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Properties()["owner"] != "x" || meta.Properties()[catalog.NameMappingProperty] != `[{"names":["id"],"field-id":1},{"names":["name"],"field-id":2}]` {
		t.Fatalf("properties: %v", meta.Properties())
	}
	keep := md(`,"properties":{"schema.name-mapping.default":"[{\"field-id\":1,\"names\":[\"ident\"]}]"}`)
	if out, err = withNameMapping(keep); err != nil || string(out) != string(keep) {
		t.Fatalf("existing mapping changed: %s %v", out, err)
	}
}

// Cells stay bounded: long lists and maps are cut with a count, float32
// values keep their shortest text, failures keep preview wording.
func TestTablePreviewBounds(t *testing.T) {
	mem := memory.NewGoAllocator()
	lb := array.NewListBuilder(mem, arrow.BinaryTypes.String)
	defer lb.Release()
	lb.Append(true)
	vb := lb.ValueBuilder().(*array.StringBuilder)
	for i := range previewMaxItems + 5 {
		vb.Append(strconv.Itoa(i))
	}
	arr := lb.NewArray()
	defer arr.Release()
	v, err := previewValue(arr, 0, &iceberg.ListType{ElementID: 2, Element: iceberg.PrimitiveTypes.String})
	if err != nil {
		t.Fatal(err)
	}
	items := v.([]any)
	if len(items) != previewMaxItems+1 || items[previewMaxItems] != "… 5 more" {
		t.Fatalf("list cut: %d items, last %v", len(items), items[len(items)-1])
	}

	fb := array.NewFloat32Builder(mem)
	defer fb.Release()
	fb.AppendValues([]float32{0.1, float32(math.Inf(1))}, nil)
	fa := fb.NewArray()
	defer fa.Release()
	if v, _ := primitiveValue(fa, 0); v != json.Number("0.1") {
		t.Fatalf("float32: %#v", v)
	}
	if v, _ := primitiveValue(fa, 1); v != "Infinity" {
		t.Fatalf("float32 inf: %#v", v)
	}

	for err, want := range map[error]string{
		fmt.Errorf("x: %w", errors.ErrUnsupported): "PreviewUnsupported",
		fmt.Errorf("x: %w", errOutsideTable):       "PreviewUnsupported",
		errors.New("parquet: bad page"):            "PreviewFailed",
		context.DeadlineExceeded:                   "PreviewTimeout",
	} {
		if le := previewErr(err); le.typ != want || strings.Contains(le.msg, "loaded") || strings.Contains(le.msg, "upload") {
			t.Errorf("previewErr(%v) = %s %q, want %s", err, le.typ, le.msg, want)
		}
	}
}
