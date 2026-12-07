package source

import (
	"reflect"
	"strings"
	"testing"

	"github.com/apache/iceberg-go"
)

func TestDefaultMapping(t *testing.T) {
	target := schemaOf(opt("id", iceberg.PrimitiveTypes.Int64), opt("Name", iceberg.PrimitiveTypes.String),
		opt("name_x", iceberg.PrimitiveTypes.String), opt("gone", iceberg.PrimitiveTypes.String))
	got := DefaultMapping(target, []string{"NAME", "ID", "Name", "extra"})
	want := []ColumnMapping{{Table: "id", File: "ID"}, {Table: "Name", File: "Name"}, {Table: "name_x"}, {Table: "gone"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if DefaultMapping(nil, nil) != nil {
		t.Fatal("nil target")
	}
}

func TestCheckMapping(t *testing.T) {
	target := schemaOf(req("id", iceberg.PrimitiveTypes.Int64), opt("amount", iceberg.MustDecimalTypeOf(9, 2)),
		opt("note", iceberg.PrimitiveTypes.String), opt("flag", iceberg.PrimitiveTypes.Bool))
	file := schemaOf(opt("id", iceberg.PrimitiveTypes.Int32), opt("amount", iceberg.PrimitiveTypes.Float64),
		opt("flag", iceberg.PrimitiveTypes.Date), opt("junk", iceberg.PrimitiveTypes.String))

	ok := CheckMapping(target, file, []ColumnMapping{{Table: "id", File: "id"}, {Table: "amount", File: "amount"}}, 2)
	if blocking(ok) != nil {
		t.Fatalf("problems %v", ok)
	}
	byCol := map[string][]Warning{}
	for _, w := range ok {
		byCol[w.Column] = append(byCol[w.Column], w)
	}
	if len(byCol["amount"]) != 1 || !strings.Contains(byCol["amount"][0].Message, "exactly fail the load") {
		t.Fatalf("lossy note: %v", ok)
	}
	if len(byCol["note"]) != 1 || !strings.Contains(byCol["note"][0].Message, "loaded as null") {
		t.Fatalf("null note: %v", ok)
	}
	if !hasWarning(byCol[""], "file column `junk` is not loaded") || !hasWarning(byCol[""], "file column `flag` is not loaded") {
		t.Fatalf("ignored notes: %v", ok)
	}

	for name, tc := range map[string]struct {
		mapping []ColumnMapping
		column  string
		sub     string
	}{
		"required unmapped":   {[]ColumnMapping{{Table: "amount", File: "amount"}}, "id", "required table column `id` has no file column"},
		"required empty file": {[]ColumnMapping{{Table: "id"}, {Table: "amount", File: "amount"}}, "id", "required"},
		"unknown table col":   {[]ColumnMapping{{Table: "id", File: "id"}, {Table: "ID2", File: "amount"}}, "ID2", "no column `ID2`"},
		"case must be exact":  {[]ColumnMapping{{Table: "ID", File: "id"}}, "ID", "no column `ID`"},
		"unknown file col":    {[]ColumnMapping{{Table: "id", File: "nope"}}, "id", "the file has no column `nope`"},
		"twice":               {[]ColumnMapping{{Table: "id", File: "id"}, {Table: "id", File: "amount"}}, "id", "more than once"},
		"impossible":          {[]ColumnMapping{{Table: "id", File: "id"}, {Table: "flag", File: "flag"}}, "flag", "date values cannot be loaded into a boolean column"},
		"nothing mapped":      {[]ColumnMapping{{Table: "id"}}, "", "no file column is mapped"},
	} {
		t.Run(name, func(t *testing.T) {
			ws := CheckMapping(target, file, tc.mapping, 2)
			found := false
			for _, w := range ws {
				if w.Blocking && w.Column == tc.column && strings.Contains(w.Message, tc.sub) {
					found = true
				}
			}
			if !found {
				t.Fatalf("problems %+v, want blocking on %q: %q", ws, tc.column, tc.sub)
			}
		})
	}
}

func TestConvertibleNested(t *testing.T) {
	from := &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 1, Name: "a", Type: iceberg.PrimitiveTypes.Int32}}}
	to := &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 5, Name: "A", Type: iceberg.PrimitiveTypes.Int64}, {ID: 6, Name: "b", Type: iceberg.PrimitiveTypes.String}}}
	if c := convertible(from, to); !c.ok || c.note != "" {
		t.Fatalf("struct widen: %+v", c)
	}
	to.FieldList[1].Required = true
	if c := convertible(from, to); c.ok {
		t.Fatalf("missing required child: %+v", c)
	}
	l := iceberg.NewListType(1, iceberg.PrimitiveTypes.Float64, false)
	if c := convertible(l, iceberg.NewListType(2, iceberg.PrimitiveTypes.Float32, false)); !c.ok || c.note == "" {
		t.Fatalf("list narrow: %+v", c)
	}
	if c := convertible(l, iceberg.NewMapType(1, iceberg.PrimitiveTypes.String, 2, iceberg.PrimitiveTypes.String, false)); c.ok {
		t.Fatalf("list to map: %+v", c)
	}
}
