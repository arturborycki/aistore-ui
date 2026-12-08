package source

import (
	"context"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
)

// A table whose nested field ids sit between its top-level ids (as a catalog
// assigns them: user=2 with children 3,4, tags=5) must not make the reader
// build a schema with duplicate ids (it panicked in iceberg.NewSchema).
func TestNDJSONNestedTargetIDs(t *testing.T) {
	target := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "event_id", Type: iceberg.PrimitiveTypes.Int64},
		iceberg.NestedField{ID: 2, Name: "user", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{
			{ID: 3, Name: "id", Type: iceberg.PrimitiveTypes.Int64},
			{ID: 4, Name: "country", Type: iceberg.PrimitiveTypes.String},
		}}},
		iceberg.NestedField{ID: 5, Name: "tags", Type: &iceberg.ListType{ElementID: 6, Element: iceberg.PrimitiveTypes.String}},
	)
	mapping := []ColumnMapping{{Table: "event_id", File: "event_id"}, {Table: "user", File: "user"}, {Table: "tags", File: "tags"}}
	in := Input{Reader: strings.NewReader(`{"event_id":1,"user":{"id":7,"country":"NO"},"tags":["a","b"]}` + "\n")}
	mem := memory.NewCheckedAllocator(memory.DefaultAllocator)
	defer mem.AssertSize(t, 0)
	rdr, err := Open(context.Background(), Options{Format: NDJSON, FormatVersion: 2}, in, target, mapping, mem, Limits{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Release()
	var rows int64
	for rdr.Next() {
		rows += rdr.RecordBatch().NumRows()
	}
	if err := rdr.Err(); err != nil || rows != 1 {
		t.Fatalf("rows %d, err %v", rows, err)
	}
}
