package load

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// TestShredPartitionLimit: with shredding on, iceberg-go creates a
// partition's file only after buffering its first rows, so the loader counts
// partitions itself: a high-cardinality identity partition stops the load
// early (most of the file unread), with nothing committed.
func TestShredPartitionLimit(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("many", 3, shredSchema(), shredSpec)
	var b strings.Builder
	for i := range 200_000 {
		fmt.Fprintf(&b, `{"id": %d, "grp": "g%d", "doc": {"k": %d, "s": "some text to make the line longer"}}`+"\n", i, i, i)
	}
	data := []byte(b.String())
	plan := Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString(), ShredVariants: true}
	r := e.load("alice", "many", plan, data)
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "more than 32 partitions") {
		t.Fatalf("load: %s", r)
	}
	a := e.audits[len(e.audits)-1]
	read, _ := strconv.Atoi(a.Params["bytesIn"])
	if a.Params["shredVariants"] != "true" || read == 0 || read > len(data)/4 {
		t.Errorf("audit %v: read %d of %d bytes", a.Params, read, len(data))
	}
	if n := len(e.snapshots("many")); n != 0 {
		t.Errorf("snapshots: %d", n)
	}
	if e.openUploads() != 0 {
		t.Errorf("open uploads left")
	}

	// Within the limit the same counting lets the load through.
	b.Reset()
	for i := range 3000 {
		fmt.Fprintf(&b, `{"id": %d, "grp": "g%d", "doc": {"k": %d}}`+"\n", i, i%32, i)
	}
	plan.LoadID = uuid.NewString()
	if r := e.load("alice", "many", plan, []byte(b.String())); r.status != 200 || r.result.DataFiles != 32 {
		t.Fatalf("32 partitions: %s", r)
	}
}

// TestShredGate: the flag applies only when the mapping feeds a top-level
// variant column (as the UI's loadsVariant); otherwise it is ignored and not
// audited.
func TestShredGate(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("gate", 3, shredSchema(), nil)
	nd := []byte(`{"id": 1, "grp": "a", "doc": {"k": 1}}` + "\n")
	for _, c := range []struct {
		mapping []source.ColumnMapping
		want    string
	}{
		{shredMapping(), "true"},
		{[]source.ColumnMapping{{Table: "id", File: "id"}, {Table: "grp", File: "grp"}, {Table: "doc", File: ""}}, ""},
		{[]source.ColumnMapping{{Table: "id", File: "id"}, {Table: "grp", File: "grp"}}, ""},
	} {
		plan := Plan{Format: source.NDJSON, Mapping: c.mapping, LoadID: uuid.NewString(), ShredVariants: true}
		if r := e.load("alice", "gate", plan, nd); r.status != 200 {
			t.Fatalf("load: %s", r)
		}
		if got := e.audits[len(e.audits)-1].Params["shredVariants"]; got != c.want {
			t.Errorf("mapping %v: shredVariants %q, want %q", c.mapping, got, c.want)
		}
	}
}

// TestPartitionCounterExact: the counter finds as many partitions as
// iceberg-go opens writers for, over bucket, truncate, day, month and
// identity on a double (NaN, 0 and -0 included).
func TestPartitionCounterExact(t *testing.T) {
	e := newEnv(t)
	sc := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.PrimitiveTypes.String},
		iceberg.NestedField{ID: 3, Name: "ts", Type: iceberg.PrimitiveTypes.TimestampTz},
		iceberg.NestedField{ID: 4, Name: "d", Type: iceberg.PrimitiveTypes.Date},
		iceberg.NestedField{ID: 5, Name: "x", Type: iceberg.PrimitiveTypes.Float64},
	)
	specs := map[string][]map[string]any{
		"mixed": {
			{"source-id": 1, "field-id": 1000, "name": "id_b", "transform": "bucket[3]"},
			{"source-id": 2, "field-id": 1001, "name": "name_t", "transform": "truncate[1]"},
			{"source-id": 3, "field-id": 1002, "name": "ts_day", "transform": "day"},
			{"source-id": 4, "field-id": 1003, "name": "d_month", "transform": "month"},
		},
		"double": {{"source-id": 5, "field-id": 1000, "name": "x", "transform": "identity"}},
	}
	as, err := table.SchemaToArrowSchema(sc, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	bld := array.NewRecordBuilder(memory.DefaultAllocator, as)
	defer bld.Release()
	xs := []float64{0, math.Copysign(0, -1), math.NaN(), math.NaN(), 1.5, 1.5, -2}
	for i := range 400 {
		bld.Field(0).(*array.Int64Builder).Append(int64(i * 7))
		if i%13 == 0 {
			bld.Field(1).AppendNull()
		} else {
			bld.Field(1).(*array.StringBuilder).Append(string(rune('a'+i%5)) + "zz")
		}
		bld.Field(2).(*array.TimestampBuilder).Append(arrow.Timestamp(int64(i) * 3600 * 1_000_000))
		bld.Field(3).(*array.Date32Builder).Append(arrow.Date32(i / 4))
		bld.Field(4).(*array.Float64Builder).Append(xs[i%len(xs)])
	}
	rec := bld.NewRecordBatch()
	defer rec.Release()

	for name, spec := range specs {
		e.createTable(name, 2, sc, spec)
		tbl, _ := e.tableIO(name)
		pc, err := newPartitionCounter(tbl.Spec(), tbl.Schema(), as, math.MaxInt)
		if err != nil {
			t.Fatal(err)
		}
		if err := pc.add(rec); err != nil {
			t.Fatal(err)
		}
		files := 0
		rec.Retain()
		batches := func(yield func(arrow.RecordBatch, error) bool) { yield(rec, nil) }
		for _, err := range table.WriteRecords(context.Background(), tbl, as, batches) {
			if err != nil {
				t.Fatal(err)
			}
			files++
		}
		t.Logf("%s: %d partitions", name, files)
		if len(pc.seen) != files || files < 5 || files >= 400 {
			t.Errorf("%s: counted %d partitions, iceberg-go wrote %d files", name, len(pc.seen), files)
		}
	}
}
