package load

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/schema"
	"github.com/apache/iceberg-go"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// TestShredReport: the load result says when shredding did nothing (values
// of mixed kinds: an object and an array) and when it typed whole values
// (all strings); a footer that cannot be read is counted, and the report
// covers the others.
func TestShredReport(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("report", 3, shredSchema(), nil)
	for _, c := range []struct{ data, want string }{
		{`{"id": 1, "grp": "a", "doc": {"population": 10, "tags": ["x"]}}
{"id": 2, "grp": "a", "doc": [1, 2]}
`, `[{"column":"doc","files":1,"totalFiles":1,"shreddedFiles":0}]`},
		{`{"id": 3, "grp": "a", "doc": "x"}
{"id": 4, "grp": "a", "doc": "y"}
`, `[{"column":"doc","files":1,"totalFiles":1,"shreddedFiles":1,"whole":["string"]}]`},
	} {
		plan := Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString(), ShredVariants: true}
		r := e.load("alice", "report", plan, []byte(c.data))
		if r.status != 200 {
			t.Fatalf("load: %s", r)
		}
		if got, _ := json.Marshal(r.result.Variants); string(got) != c.want {
			t.Errorf("variants: %s, want %s", got, c.want)
		}
		// A repeated load id is answered from the snapshot, which has no
		// report: the result says so.
		r = e.load("alice", "report", plan, []byte(c.data))
		if r.status != 200 || !r.result.Replayed || r.result.Variants != nil || !strings.Contains(fmt.Sprint(r.result.Warnings), "reported only by the load that wrote the files") {
			t.Errorf("replayed: %s", r)
		}
	}

	// The two files written, plus one that does not exist.
	files := e.files("report")
	_, oio := e.tableIO("report")
	gone, err := iceberg.NewDataFileBuilder(*iceberg.UnpartitionedSpec, iceberg.EntryContentData,
		files[0].FilePath()+".gone.parquet", iceberg.ParquetFile, nil, nil, nil, 1, 1000)
	if err != nil {
		t.Fatal(err)
	}
	j := &job{io: oio}
	got, _ := json.Marshal(j.shredReport(context.Background(), append(files, gone.Build()), []string{"doc"}))
	if string(got) != `[{"column":"doc","files":2,"totalFiles":3,"shreddedFiles":1,"unchecked":1,"whole":["string"]}]` {
		t.Errorf("with an unreadable footer: %s", got)
	}
}

func TestPrimitiveName(t *testing.T) {
	for _, c := range []struct {
		lt   schema.LogicalType
		typ  parquet.Type
		len  int
		want string
	}{
		{schema.StringLogicalType{}, parquet.Types.ByteArray, -1, "string"},
		{schema.NewIntLogicalType(8, true), parquet.Types.Int32, -1, "int32"},
		{schema.NewIntLogicalType(64, true), parquet.Types.Int64, -1, "int64"},
		{schema.NewDecimalLogicalType(9, 2), parquet.Types.Int32, -1, "decimal(9,2)"},
		{schema.DateLogicalType{}, parquet.Types.Int32, -1, "date"},
		{schema.NewTimestampLogicalType(true, schema.TimeUnitMicros), parquet.Types.Int64, -1, "timestamptz"},
		{schema.NewTimestampLogicalType(false, schema.TimeUnitNanos), parquet.Types.Int64, -1, "timestamp_ns"},
		{schema.UUIDLogicalType{}, parquet.Types.FixedLenByteArray, 16, "uuid"},
		{schema.NoLogicalType{}, parquet.Types.Boolean, -1, "boolean"},
		{schema.NoLogicalType{}, parquet.Types.Double, -1, "double"},
		{schema.NoLogicalType{}, parquet.Types.Float, -1, "float"},
		{schema.NoLogicalType{}, parquet.Types.ByteArray, -1, "binary"},
	} {
		n, err := schema.NewPrimitiveNodeLogical("v", parquet.Repetitions.Optional, c.lt, c.typ, c.len, -1)
		if err != nil {
			t.Fatal(err)
		}
		if got := primitiveName(n); got != c.want {
			t.Errorf("%s %s: %s, want %s", c.lt, c.typ, got, c.want)
		}
	}
}
