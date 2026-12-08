package load

import (
	"net/http"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/extensions"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/variant"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// TestArrowGoShredsEmptyArraysWrongly is a canary for guardShredEmptyArrays:
// arrow-go's shredding builder still writes an empty array as two list
// entries. When this test fails, arrow-go is fixed: remove the guard (and
// this test) and say so in the CHANGELOG.
func TestArrowGoShredsEmptyArraysWrongly(t *testing.T) {
	elem := arrow.StructOf(
		arrow.Field{Name: "value", Type: arrow.BinaryTypes.Binary, Nullable: true},
		arrow.Field{Name: "typed_value", Type: arrow.BinaryTypes.String, Nullable: true})
	vt := extensions.NewShreddedVariantType(arrow.ListOf(elem))
	b := extensions.NewVariantBuilder(memory.DefaultAllocator, vt)
	defer b.Release()
	for _, js := range []string{`[]`, `["a"]`, `["a"]`} {
		v, err := variant.ParseJSON(js, false)
		if err != nil {
			t.Fatal(err)
		}
		b.Append(v)
	}
	arr := b.NewArray().(*extensions.VariantArray)
	defer arr.Release()
	var got []string
	for i := range arr.Len() {
		v, err := arr.Value(i)
		if err != nil {
			t.Fatal(err)
		}
		js, err := source.VariantJSON(v)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(js))
	}
	if strings.Join(got, " ") == `[] ["a"] ["a"]` {
		t.Fatal("arrow-go now shreds empty arrays correctly: remove guardShredEmptyArrays")
	}
}

// TestLoadShredRefusesEmptyArrays: a shredded load whose variant values hold
// an empty array is refused and commits nothing; without shredding the same
// rows load, and the preview shows the empty arrays as [].
func TestLoadShredRefusesEmptyArrays(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("docs", 3, shredSchema(), shredSpec)
	data := []byte(`{"id": 1, "grp": "a", "doc": {"kind": "x", "user": {"roles": ["r"]}}}
{"id": 2, "grp": "a", "doc": {"kind": "y", "user": {"roles": []}}}
`)
	plan := Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString(), ShredVariants: true}
	r := e.load("alice", "docs", plan, data)
	if r.status != http.StatusUnprocessableEntity || r.errBody.Error.Type != "LoadRejected" ||
		!strings.Contains(r.errBody.Error.Message, `column "doc" cannot be shredded: in one of its values user.roles is an empty array`) ||
		!strings.Contains(r.errBody.Error.Message, `load the file again without "Shred variant columns"`) {
		t.Fatalf("shredded load: %s", r)
	}
	if n := len(e.snapshots("docs")); n != 0 {
		t.Fatalf("%d snapshots after a refused load", n)
	}
	if n := e.openUploads(); n != 0 {
		t.Errorf("%d multipart uploads left open", n)
	}

	plan = Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString()}
	if r := e.load("alice", "docs", plan, data); r.status != 200 || r.result.Rows != 2 {
		t.Fatalf("plain load: %s", r)
	}
	status, _, _, rows := e.previewTableRaw("alice", "docs", "")
	if status != 200 || !strings.Contains(rows, `{"kind":"y","user":{"roles":[]}}`) {
		t.Fatalf("preview: %d %s", status, rows)
	}
}

func TestEmptyArrayPath(t *testing.T) {
	for in, want := range map[string]string{
		`[]`:                        "",
		`{"a": 1, "b": []}`:         "b",
		`{"a": {"b": [1, [], 2]}}`:  "a.b[]",
		`[{"x": []}]`:               "[].x",
		`{"a": [1], "b": {"c": 2}}`: "-",
		`"text"`:                    "-",
	} {
		v, err := variant.ParseJSON(in, false)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := emptyArrayPath(v, "")
		if !ok {
			got = "-"
		}
		if got != want {
			t.Errorf("emptyArrayPath(%s) = %q, want %q", in, got, want)
		}
	}
}
