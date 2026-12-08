package load

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/schema"
	"github.com/apache/iceberg-go"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/inspect"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// shredSchema: id long (required), grp string (identity partition), doc
// variant (field id 3).
func shredSchema() *iceberg.Schema {
	return iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "grp", Type: iceberg.PrimitiveTypes.String},
		iceberg.NestedField{ID: 3, Name: "doc", Type: iceberg.VariantType{}},
	)
}

var shredSpec = []map[string]any{{"source-id": 2, "field-id": 1000, "name": "grp", "transform": "identity"}}

func shredMapping() []source.ColumnMapping {
	return []source.ColumnMapping{{Table: "id", File: "id"}, {Table: "grp", File: "grp"}, {Table: "doc", File: "doc"}}
}

// shredRows is NDJSON for five partitions (ids first.. in this order), each
// written to its own file with its own shredding layout:
//   - a (60 rows): objects with common fields (string, integer, decimal,
//     boolean, nested object, array), plus a type mismatch, a missing field,
//     an empty object, a field holding JSON null, a SQL NULL and a rare field;
//   - b (30): objects with other fields (one string longer than the 16
//     characters a bound keeps);
//   - d (20): nested objects and arrays;
//   - e (1100): see below;
//   - c (8): top-level values of several kinds (not shredded: the values do
//     not share one type).
func shredRows(first int) string {
	var b strings.Builder
	id := first
	add := func(grp, doc string) {
		fmt.Fprintf(&b, `{"id": %d, "grp": %q, "doc": %s}`+"\n", id, grp, doc)
		id++
	}
	for i := range 60 {
		switch i {
		case 10:
			add("a", `{"name": "n10", "n": "ten", "score": 1.5, "ok": true, "nested": {"x": 10}, "tags": [10]}`)
		case 11:
			add("a", `{"n": 11, "score": 11.25, "ok": false}`)
		case 12:
			add("a", `{}`)
		case 13:
			add("a", `{"name": null, "n": 13}`)
		case 14:
			add("a", `null`)
		case 15:
			add("a", `{"name": "n15", "n": 15, "extra": {"deep": [1, {"z": "q"}]}}`)
		case 16:
			add("a", `{"name": "n16", "n": 16, "nested": "not an object", "tags": "not an array"}`)
		default:
			add("a", fmt.Sprintf(`{"name": "n%02d", "n": %d, "score": %d.5, "ok": %t, "nested": {"x": %d, "y": "s%d"}, "tags": [%d, %d]}`, i, i*1000, i, i%2 == 0, i, i, i, i+1))
		}
	}
	for i := range 30 {
		add("b", fmt.Sprintf(`{"city": "c%d", "zip": %d, "long": "abcdefghijklmnopqrstuvwxyz-%02d"}`, i, 1000+i, i))
	}
	for i := range 20 {
		add("d", fmt.Sprintf(`{"user": {"name": "u%d", "age": %d}, "list": [%d, %d], "objs": [{"k": %d}, {"k": %d, "j": "x"}]}`, i, 20+i, i, 2*i, i, -i))
	}
	// e: past the 1000 sampled rows, values that do not fit the layout
	// inferred from them (a string and a 64-bit integer where 32-bit
	// integers were seen) go to the residual value.
	for i := range 1100 {
		switch i {
		case 1050:
			add("e", `{"v": "str", "w": "w1050"}`)
		case 1060:
			add("e", `{"v": 5000000000, "w": "w1060"}`)
		case 1070:
			add("e", `{"w": "w1070", "late": true}`)
		default:
			add("e", fmt.Sprintf(`{"v": %d, "w": "w%04d"}`, i, i))
		}
	}
	for _, doc := range []string{`42`, `"text"`, `[1, 2, {"k": 1}]`, `{"k": 1}`, `true`, `null`, `1.25`, `{}`} {
		add("c", doc)
	}
	return b.String()
}

// docsByID scans the table with iceberg-go and renders id -> doc as JSON.
func docsByID(t *testing.T, e *env, name string) map[int64]string {
	t.Helper()
	at := e.scan(name)
	ids, docs := at.Schema().FieldIndices("id"), at.Schema().FieldIndices("doc")
	out := map[int64]string{}
	tr := array.NewTableReader(at, 1<<20)
	defer tr.Release()
	for tr.Next() {
		rec := tr.RecordBatch()
		for i := range int(rec.NumRows()) {
			out[rec.Column(ids[0]).(*array.Int64).Value(i)] = variantValue(t, rec.Column(docs[0]), i)
		}
	}
	return out
}

// docLayout checks a data file's doc column against the spec layouts
// (parquet-format VariantShredding.md: a group annotated VARIANT carrying
// the Iceberg field id, with metadata and value, plus an optional
// typed_value; for an object, typed_value is a group of one group per
// shredded field, each with value and typed_value). It returns the logical
// type and the shredded fields as name:type, nil when not shredded.
func (e *env) docLayout(df iceberg.DataFile, fieldID int) (logical string, fields []string) {
	t := e.t
	t.Helper()
	_, key, _ := splitS3(df.FilePath())
	data, _ := e.objs.Object("shop", key)
	pf, err := file.NewParquetReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	root := pf.MetaData().Schema.Root()
	doc := root.Field(root.FieldIndexByName("doc")).(*schema.GroupNode)
	if int(doc.FieldID()) != fieldID {
		t.Errorf("doc field id %d, want %d", doc.FieldID(), fieldID)
	}
	var names []string
	for i := range doc.NumFields() {
		names = append(names, doc.Field(i).Name())
	}
	idx := doc.FieldIndexByName("typed_value")
	if idx < 0 {
		if !slices.Equal(names, []string{"metadata", "value"}) {
			t.Errorf("unshredded doc group: %v", names)
		}
		return doc.LogicalType().String(), nil
	}
	if !slices.Equal(names, []string{"metadata", "value", "typed_value"}) {
		t.Errorf("shredded doc group: %v", names)
	}
	if doc.Field(doc.FieldIndexByName("value")).RepetitionType() != parquet.Repetitions.Optional {
		t.Errorf("value is not optional")
	}
	tv, ok := doc.Field(idx).(*schema.GroupNode)
	if !ok {
		t.Fatalf("typed_value is not a group (an object layout)")
	}
	for i := range tv.NumFields() {
		f := tv.Field(i).(*schema.GroupNode)
		var parts []string
		for k := range f.NumFields() {
			parts = append(parts, f.Field(k).Name())
		}
		if !slices.Equal(parts, []string{"value", "typed_value"}) {
			t.Errorf("field %s: %v (want value, typed_value)", f.Name(), parts)
		}
		typ := ""
		switch n := f.Field(f.FieldIndexByName("typed_value")).(type) {
		case *schema.PrimitiveNode:
			typ = n.PhysicalType().String()
			if lt := n.LogicalType(); lt != nil && lt.String() != "None" {
				typ += "/" + lt.String()
			}
		case *schema.GroupNode:
			typ = "group"
			if lt := n.LogicalType(); lt != nil && lt.String() != "None" {
				typ += "/" + lt.String()
			}
		}
		fields = append(fields, f.Name()+":"+typ)
	}
	return doc.LogicalType().String(), fields
}

// boundsText renders a variant bound as decoded by inspect (the bounds
// parser the UI uses): path=value pairs.
func boundsText(t *testing.T, b []byte) string {
	t.Helper()
	if b == nil {
		return ""
	}
	fs, ok := inspect.DecodeVariantBounds(b)
	if !ok {
		t.Fatalf("malformed variant bound %x", b)
	}
	var parts []string
	for _, f := range fs {
		parts = append(parts, f.Path+"="+f.Value.String())
	}
	return strings.Join(parts, " ")
}

// TestLoadShredVariants: the same NDJSON loaded unshredded and shredded
// reads back identically through iceberg-go's scanner; each partition's file
// has its own layout (or none); later loads mix shredded and unshredded
// files in one table; the variant bounds iceberg-go writes (read from the
// manifests) are those of the typed columns and leave out fields with values
// in the residual.
func TestLoadShredVariants(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	// "plain" asks for shredding in its properties: a load without
	// Plan.ShredVariants writes unshredded anyway.
	body := map[string]any{"name": "plain", "schema": shredSchema(), "partition-spec": map[string]any{"spec-id": 0, "fields": shredSpec},
		"properties": map[string]string{"format-version": "3", "write.parquet.shred-variants": "true"}}
	if status, out := e.catalogDo(http.MethodPost, body, "shop", "namespaces", "sales", "tables"); status != 200 {
		t.Fatalf("create: %d %v", status, out)
	}
	e.createTable("shred", 3, shredSchema(), shredSpec)
	data := []byte(shredRows(0))

	plan := Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString()}
	if r := e.load("alice", "plain", plan, data); r.status != 200 || r.result.Rows != 1218 || r.result.DataFiles != 5 || r.result.Variants != nil {
		t.Fatalf("plain load: %s", r)
	}
	plan = Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString(), ShredVariants: true}
	r := e.load("alice", "shred", plan, data)
	if r.status != 200 || r.result.Rows != 1218 || r.result.DataFiles != 5 {
		t.Fatalf("shredded load: %s", r)
	}
	// The result says what each file holds: four of the five files shred
	// doc (not c's), with eleven fields in all, each in one file; the first
	// ten by name are listed.
	if got, _ := json.Marshal(r.result.Variants); string(got) != `[{"column":"doc","files":5,"totalFiles":5,"shreddedFiles":4,"fields":["city","list","long","name","objs","ok","score","user","v","w"],"moreFields":1}]` {
		t.Errorf("variants: %s", got)
	}
	for name, want := range map[string]any{"plain": nil, "shred": "true"} {
		snaps := e.snapshots(name)
		summary := snaps[len(snaps)-1].(map[string]any)["summary"].(map[string]any)
		if summary[SummaryShredVariants] != want {
			t.Errorf("%s summary: %v", name, summary)
		}
	}
	if p, _ := e.metadata("shred")["properties"].(map[string]any); p["write.parquet.shred-variants"] != nil || p["write.parquet.variant-inference-buffer-size"] != nil {
		t.Errorf("shredding properties committed: %v", p)
	}

	for _, df := range e.files("plain") {
		if logical, fields := e.docLayout(df, 3); logical != "Variant" || fields != nil {
			t.Errorf("plain file: %s %v", logical, fields)
		}
	}
	// Each file has the layout of its own rows: in a, n (a string among
	// integers), nested and tags (a string among objects/arrays) mix types
	// and are not shredded, nor is the rare extra; c's values are not all
	// objects, so nothing is.
	wantLayout := map[string]string{
		"a": "name:BYTE_ARRAY/String ok:BOOLEAN score:INT32/Decimal(precision=4, scale=2)",
		"b": "city:BYTE_ARRAY/String long:BYTE_ARRAY/String zip:INT32/Int(bitWidth=32, isSigned=true)",
		"c": "",
		"d": "list:group/List objs:group/List user:group",
		"e": "v:INT32/Int(bitWidth=32, isSigned=true) w:BYTE_ARRAY/String",
	}
	// Bounds: per path, from the typed column (strings truncated to 16
	// characters, the upper one incremented); none for e's v (a string and a
	// 64-bit integer went to its residual), a's score (values of another
	// scale went to its residual) or anything inside arrays.
	wantBounds := map[string][2]string{
		"a": {"$['name']=n00 $['ok']=false", "$['name']=n59 $['ok']=true"},
		"b": {"$['city']=c0 $['long']=abcdefghijklmnop $['zip']=1000", "$['city']=c9 $['long']=abcdefghijklmnoq $['zip']=1029"},
		"c": {"", ""},
		"d": {"$['user']['age']=20 $['user']['name']=u0", "$['user']['age']=39 $['user']['name']=u9"},
		"e": {"$['w']=w0000", "$['w']=w1099"},
	}
	for _, df := range e.files("shred") {
		grp := fmt.Sprint(df.Partition()[1000])
		logical, fields := e.docLayout(df, 3)
		if logical != "Variant" || strings.Join(fields, " ") != wantLayout[grp] {
			t.Errorf("partition %s: %s %v, want %s", grp, logical, fields, wantLayout[grp])
		}
		lo, hi := boundsText(t, df.LowerBoundValues()[3]), boundsText(t, df.UpperBoundValues()[3])
		if lo != wantBounds[grp][0] || hi != wantBounds[grp][1] {
			t.Errorf("partition %s bounds %q .. %q, want %q .. %q", grp, lo, hi, wantBounds[grp][0], wantBounds[grp][1])
		}
	}

	same := func(what string) {
		t.Helper()
		plainDocs, shredDocs := docsByID(t, e, "plain"), docsByID(t, e, "shred")
		if len(plainDocs) == 0 || len(plainDocs) != len(shredDocs) {
			t.Fatalf("%s rows: %d %d", what, len(plainDocs), len(shredDocs))
		}
		for id, want := range plainDocs {
			if got, ok := shredDocs[id]; !ok || got != want {
				t.Errorf("%s id %d: shredded %s, unshredded %s", what, id, got, want)
			}
		}
	}
	same("first load")
	got := docsByID(t, e, "shred")
	for id, want := range map[int64]string{
		10:   `{"n":"ten","name":"n10","nested":{"x":10},"ok":true,"score":1.5,"tags":[10]}`,
		11:   `{"n":11,"ok":false,"score":11.25}`,
		12:   `{}`,
		13:   `{"n":13,"name":null}`,
		14:   "null",
		15:   `{"extra":{"deep":[1,{"z":"q"}]},"n":15,"name":"n15"}`,
		95:   `{"list":[5,10],"objs":[{"k":5},{"j":"x","k":-5}],"user":{"age":25,"name":"u5"}}`,
		1160: `{"v":"str","w":"w1050"}`,
		1170: `{"v":5000000000,"w":"w1060"}`,
		1180: `{"late":true,"w":"w1070"}`,
		1211: `"text"`,
		1212: `[1,2,{"k":1}]`,
		1217: `{}`,
	} {
		if got[id] != want {
			t.Errorf("id %d: %s, want %s", id, got[id], want)
		}
	}

	// Mixed files in one table: an unshredded load, then a shredded load
	// whose b file gets another layout (city now holds integers).
	more := []byte(shredRows(5000))
	for _, name := range []string{"plain", "shred"} {
		plan = Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString()}
		if r := e.load("alice", name, plan, more); r.status != 200 {
			t.Fatalf("second load %s: %s", name, r)
		}
	}
	var third strings.Builder
	for i := range 40 {
		fmt.Fprintf(&third, `{"id": %d, "grp": "b", "doc": {"city": %d, "flag": %t}}`+"\n", 9000+i, i, i%3 == 0)
	}
	for _, name := range []string{"plain", "shred"} {
		plan = Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString(), ShredVariants: name == "shred"}
		if r := e.load("alice", name, plan, []byte(third.String())); r.status != 200 || r.result.Rows != 40 {
			t.Fatalf("third load %s: %s", name, r)
		}
	}
	layouts := map[string]int{}
	for _, df := range e.files("shred") {
		_, fields := e.docLayout(df, 3)
		layouts[strings.Join(fields, " ")]++
	}
	if len(layouts) != 6 || layouts[""] != 6 || layouts["city:INT32/Int(bitWidth=32, isSigned=true) flag:BOOLEAN"] != 1 {
		t.Errorf("layouts across loads: %v", layouts)
	}
	same("mixed files")
	if !slices.Contains(enabledFeatures(), FeatureVariantShredding) {
		t.Errorf("features: %v", enabledFeatures())
	}
}

// TestShredVariantsSorted: the sorted write and a bucket partition fanout
// shred too, and a v2 table (no variant columns) ignores the switch.
func TestShredVariantsSorted(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	body := map[string]any{"name": "sorted", "schema": v3Types(t), "properties": map[string]string{"format-version": "3"},
		"write-order":    map[string]any{"order-id": 1, "fields": []any{map[string]any{"source-id": 1, "transform": "identity", "direction": "desc", "null-order": "nulls-last"}}},
		"partition-spec": map[string]any{"spec-id": 0, "fields": []any{map[string]any{"source-id": 1, "field-id": 1000, "name": "id_bucket", "transform": "bucket[2]"}}}}
	if status, out := e.catalogDo(http.MethodPost, body, "shop", "namespaces", "sales", "tables"); status != 200 {
		t.Fatalf("create: %d %v", status, out)
	}
	var b strings.Builder
	b.WriteString("id,doc,shape,route\n")
	for i := range 50 {
		fmt.Fprintf(&b, "%d,\"{\"\"i\"\": %d, \"\"s\"\": \"\"v%d\"\"}\",,\n", i, i, i)
	}
	plan := Plan{Format: source.CSV, Mapping: v3Mapping(""), LoadID: uuid.NewString(), ShredVariants: true}
	if r := e.load("alice", "sorted", plan, []byte(b.String())); r.status != 200 || r.result.Rows != 50 || r.result.DataFiles != 2 {
		t.Fatalf("load: %s", r)
	}
	rows, logical, files := e.readBack("sorted")
	if len(rows) != 50 || rows[49] != `49|{"i":49,"s":"v49"}|null|null` || logical["doc"] != "Variant" {
		t.Fatalf("rows: %v %v", rows, logical)
	}
	for _, df := range files {
		if df.SortOrderID() == nil || *df.SortOrderID() != 1 {
			t.Errorf("sort order id: %v", df.SortOrderID())
		}
		if _, fields := e.docLayout(df, 2); strings.Join(fields, " ") != "i:INT32/Int(bitWidth=32, isSigned=true) s:BYTE_ARRAY/String" {
			t.Errorf("layout: %v", fields)
		}
	}

	e.createTable("v2", 2, iceberg.NewSchema(0, iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64}), nil)
	plan = Plan{Format: source.CSV, Mapping: []source.ColumnMapping{{Table: "id", File: "id"}}, LoadID: uuid.NewString(), ShredVariants: true}
	if r := e.load("alice", "v2", plan, []byte("id\n1\n2\n")); r.status != 200 || r.result.Rows != 2 {
		t.Fatalf("v2 load: %s", r)
	}
}
