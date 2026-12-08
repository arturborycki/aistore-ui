package load

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/config"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// files returns the data files of the table's current snapshot, read back
// from the manifests the load wrote.
func (e *env) files(name string) []iceberg.DataFile {
	e.t.Helper()
	raw, _ := json.Marshal(map[string]any{"metadata": e.metadata(name)})
	meta, _, err := parseMetadata(raw, false)
	if err != nil {
		e.t.Fatal(err)
	}
	snap := meta.CurrentSnapshot()
	if snap == nil {
		return nil
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(testUserHeader, "alice")
	oio := newObjectIO(e.client, e.h.sender(req, "dev"), "test", 0)
	oio.location = meta.Location()
	ctx := context.Background()
	mfs, err := snap.Manifests(ctx, oio)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []iceberg.DataFile
	for _, mf := range mfs {
		for en, err := range mf.Entries(ctx, oio, true) {
			if err != nil {
				e.t.Fatal(err)
			}
			out = append(out, en.DataFile())
		}
	}
	return out
}

// readFile reads a data file back from the object store.
func (e *env) readFile(df iceberg.DataFile) arrow.Table {
	e.t.Helper()
	_, key, _ := splitS3(df.FilePath())
	data, ok := e.objs.Object("shop", key)
	if !ok {
		e.t.Fatalf("data file %s missing", key)
	}
	pf, err := file.NewParquetReader(bytes.NewReader(data))
	if err != nil {
		e.t.Fatal(err)
	}
	fr, err := pqarrow.NewFileReader(pf, pqarrow.ArrowReadProperties{}, memory.DefaultAllocator)
	if err != nil {
		e.t.Fatal(err)
	}
	tbl, err := fr.ReadTable(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return tbl
}

// column returns a column of a read-back table as Go values (nil = null).
func columnValues(tbl arrow.Table, name string) []any {
	idx := tbl.Schema().FieldIndices(name)
	var out []any
	for _, c := range tbl.Column(idx[0]).Data().Chunks() {
		for i := range c.Len() {
			if c.IsNull(i) {
				out = append(out, nil)
				continue
			}
			switch a := c.(type) {
			case *array.Int64:
				out = append(out, a.Value(i))
			case *array.String:
				out = append(out, a.Value(i))
			case *array.Float64:
				out = append(out, a.Value(i))
			case *array.Timestamp:
				out = append(out, int64(a.Value(i)))
			default:
				panic(fmt.Sprintf("column type %T", c))
			}
		}
	}
	return out
}

// recordOf builds one batch of sc from rows (Go values, see appendValue).
func recordOf(sc *arrow.Schema, rows [][]any) arrow.RecordBatch {
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	for _, r := range rows {
		for i, v := range r {
			appendValue(b.Field(i), v)
		}
	}
	return b.NewRecordBatch()
}

// fromRows is a source Open yielding rows in batches of size per batch.
func fromRows(rows [][]any, per int) func(context.Context, source.Options, source.Input, *iceberg.Schema, []source.ColumnMapping, memory.Allocator, source.Limits, int) (array.RecordReader, error) {
	return batches(func(_ context.Context, sc *arrow.Schema, i int) (arrow.RecordBatch, error) {
		if i*per >= len(rows) {
			return nil, nil
		}
		return recordOf(sc, rows[i*per:min((i+1)*per, len(rows))]), nil
	})
}

func truncRunes(s string, w int) string {
	for i := range s {
		if w == 0 {
			return s[:i]
		}
		w--
	}
	return s
}

// TestBucketTruncatePartitions loads into bucket[4](id) and truncate[3](name)
// partitions: partition values follow the spec, keys with "=", "%" and
// escaped characters are signed correctly, and the partition limit holds.
func TestBucketTruncatePartitions(t *testing.T) {
	e := newEnv(t)
	sc := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.PrimitiveTypes.String},
	)
	e.createTable("bt", 3, sc, []map[string]any{
		{"source-id": 1, "field-id": 1000, "name": "id_bucket", "transform": "bucket[4]"},
		{"source-id": 2, "field-id": 1001, "name": "name_trunc", "transform": "truncate[3]"},
	})
	names := []string{"alpha", "a b+c/d", "x%y=z", "äöüß", "😀😁😂🤣", "ab", ""}
	var rows [][]any
	want := map[string]int64{}
	for i := range 200 {
		var name any = names[i%len(names)]
		if i%10 == 9 {
			name = nil
		}
		id := int64(i*7919 - 500)
		rows = append(rows, []any{id, name})
		tn := "null"
		if name != nil {
			tn = truncRunes(name.(string), 3)
		}
		want[fmt.Sprintf("%d|%s", bucketOf(hashLong(id), 4), tn)]++
	}
	e.h.Source.Open = fromRows(rows, 64)
	plan := planFor(0, source.CSV)
	plan.Mapping = []source.ColumnMapping{{Table: "id", File: "id"}, {Table: "name", File: "name"}}
	r := e.load("alice", "bt", plan, []byte("ignored"))
	if r.status != 200 || r.result.Rows != 200 {
		t.Fatalf("load: %s", r)
	}
	got := map[string]int64{}
	for _, df := range e.files("bt") {
		p := df.Partition()
		tn := "null"
		if p[1001] != nil {
			tn = p[1001].(string)
		}
		got[fmt.Sprintf("%v|%s", p[1000], tn)] += df.Count()
		// Every row of the file belongs to its partition.
		tbl := e.readFile(df)
		for i, id := range columnValues(tbl, "id") {
			if b := bucketOf(hashLong(id.(int64)), 4); b != p[1000] {
				t.Errorf("%s: id %v in bucket %v, file partition %v", df.FilePath(), id, b, p[1000])
			}
			n := columnValues(tbl, "name")[i]
			if (n == nil) != (p[1001] == nil) || (n != nil && truncRunes(n.(string), 3) != p[1001]) {
				t.Errorf("%s: name %q in partition %v", df.FilePath(), n, p[1001])
			}
		}
		tbl.Release()
		if !strings.Contains(df.FilePath(), "/data/id_bucket=") || !strings.Contains(df.FilePath(), "/name_trunc=") {
			t.Errorf("partition path: %s", df.FilePath())
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("partitions:\n got %v\nwant %v", got, want)
	}
	// Escaped values made it into keys ("/" and "%" are escaped, never path separators).
	var escaped bool
	for _, k := range e.dataKeys("bt") {
		escaped = escaped || strings.Contains(k, "name_trunc=x%25y") || strings.Contains(k, "name_trunc=a+b") || strings.Contains(k, "name_trunc=a%20b")
	}
	if !escaped {
		t.Errorf("no escaped partition key among %v", e.dataKeys("bt"))
	}

	// The partition limit applies to bucket partitions too.
	e.h.Config.MaxPartitions = 3
	plan.LoadID = uuid.NewString()
	r = e.load("alice", "bt", plan, []byte("ignored"))
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "3 partitions") {
		t.Fatalf("partition limit: %s", r)
	}
	if n := len(e.snapshots("bt")); n != 1 {
		t.Fatalf("snapshots after the refused load: %d", n)
	}
}

// TestUnsupportedPartitionTransform: transforms and source types the loader
// does not write are refused before reading.
func TestUnsupportedPartitionTransform(t *testing.T) {
	e := newEnv(t)
	e.createTable("bucket_double", 2, testSchema(), []map[string]any{{"source-id": 3, "field-id": 1000, "name": "amount_bucket", "transform": "bucket[4]"}})
	r := e.load("alice", "bucket_double", planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "bucket[4]") {
		t.Fatalf("bucket on double: %s", r)
	}
	e.createTable("trunc_ts", 2, testSchema(), []map[string]any{{"source-id": 4, "field-id": 1000, "name": "ts_trunc", "transform": "truncate[4]"}})
	r = e.load("alice", "trunc_ts", planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "truncate[4]") {
		t.Fatalf("truncate on timestamptz: %s", r)
	}
	if len(e.dataKeys("bucket_double"))+len(e.dataKeys("trunc_ts")) != 0 {
		t.Fatal("a refused load wrote something")
	}
	if !loadableTransform(iceberg.BucketTransform{NumBuckets: 2}, iceberg.PrimitiveTypes.TimestampTzNs) || loadableTransform(iceberg.TruncateTransform{Width: 2}, iceberg.PrimitiveTypes.UUID) {
		t.Error("loadableTransform")
	}
}

// sortRows returns n rows for testSchema in random order, with some null
// regions and duplicate keys.
func sortRows(n int, seed uint64) [][]any {
	r := rand.New(rand.NewPCG(seed, 7))
	regions := []any{"eu", "us", "apac", nil}
	var rows [][]any
	for i := range n {
		ts := int64(1767225600_000000) + r.Int64N(120)*86400_000000 // 2026-01-01 + up to 120 days
		rows = append(rows, []any{int64(r.IntN(n / 2)), fmt.Sprintf("c-%d", i), float64(r.IntN(100)), ts, regions[r.IntN(len(regions))]})
	}
	return rows
}

// cmpSorted reports whether b may follow a in order region asc nulls
// first, then id desc.
func inOrder(regA, regB any, idA, idB int64) bool {
	switch {
	case regA == nil && regB != nil:
		return true
	case regA != nil && regB == nil:
		return false
	case regA != nil && regA.(string) != regB.(string):
		return regA.(string) < regB.(string)
	}
	return idA >= idB
}

func sortOrderBody() map[string]any {
	return map[string]any{"order-id": 1, "fields": []any{
		map[string]any{"source-id": 5, "transform": "identity", "direction": "asc", "null-order": "nulls-first"},
		map[string]any{"source-id": 1, "transform": "identity", "direction": "desc", "null-order": "nulls-last"},
	}}
}

// createSorted creates a table with a write order (and optional spec).
func (e *env) createSorted(name string, fv int, order map[string]any, spec []map[string]any) {
	e.t.Helper()
	body := map[string]any{"name": name, "schema": testSchema(), "properties": map[string]string{"format-version": fmt.Sprint(fv)}, "write-order": order}
	if spec != nil {
		body["partition-spec"] = map[string]any{"spec-id": 0, "fields": spec}
	}
	if status, out := e.catalogDo(http.MethodPost, body, "shop", "namespaces", "sales", "tables"); status != 200 {
		e.t.Fatalf("create table: %d %v", status, out)
	}
}

func checkSorted(t *testing.T, e *env, df iceberg.DataFile) {
	t.Helper()
	tbl := e.readFile(df)
	defer tbl.Release()
	reg, ids := columnValues(tbl, "region"), columnValues(tbl, "id")
	for i := 1; i < len(ids); i++ {
		if !inOrder(reg[i-1], reg[i], ids[i-1].(int64), ids[i].(int64)) {
			t.Fatalf("%s not sorted at row %d: (%v,%v) then (%v,%v)", df.FilePath(), i, reg[i-1], ids[i-1], reg[i], ids[i])
		}
	}
}

// TestSortOrder: a table's sort order is applied across batches, and data
// files claim it (sort_order_id) when the whole file was sorted at once.
func TestSortOrder(t *testing.T) {
	old := sortSliceRows
	sortSliceRows = 256 // many sorted batches, which must reach each partition in order
	defer func() { sortSliceRows = old }()
	for _, partitioned := range []bool{false, true} {
		t.Run(fmt.Sprint("partitioned=", partitioned), func(t *testing.T) {
			e := newEnv(t)
			var spec []map[string]any
			if partitioned {
				spec = []map[string]any{{"source-id": 4, "field-id": 1000, "name": "ts_month", "transform": "month"}}
			}
			e.createSorted("sorted", 3, sortOrderBody(), spec)
			rows := sortRows(5000, 1)
			e.h.Source.Open = fromRows(rows, 700)
			r := e.load("alice", "sorted", planFor(0, source.CSV), []byte("ignored"))
			if r.status != 200 || r.result.Rows != 5000 || len(r.result.Warnings) != 0 {
				t.Fatalf("load: %s", r)
			}
			dfs := e.files("sorted")
			if partitioned && len(dfs) < 3 || !partitioned && len(dfs) != 1 {
				t.Fatalf("%d data files", len(dfs))
			}
			for _, df := range dfs {
				if id := df.SortOrderID(); id == nil || *id != 1 {
					t.Errorf("%s: sort_order_id %v", df.FilePath(), id)
				}
				checkSorted(t, e, df)
			}
			if e.audits[0].Params["sortOrderId"] != "1" {
				t.Errorf("audit: %+v", e.audits[0].Params)
			}
		})
	}
}

// TestSortOrderLargeFile: a file larger than one sort window is sorted in
// blocks; its data files claim no sort order.
func TestSortOrderLargeFile(t *testing.T) {
	old := sortWindowBytes
	sortWindowBytes = 16 << 10
	defer func() { sortWindowBytes = old }()
	e := newEnv(t)
	e.createSorted("big", 2, sortOrderBody(), nil)
	e.h.Source.Open = fromRows(sortRows(5000, 2), 300)
	r := e.load("alice", "big", planFor(0, source.CSV), []byte("ignored"))
	if r.status != 200 || r.result.Rows != 5000 || len(r.result.Warnings) != 1 || !strings.Contains(r.result.Warnings[0].Message, "not marked as sorted") {
		t.Fatalf("load: %s", r)
	}
	for _, df := range e.files("big") {
		if df.SortOrderID() != nil {
			t.Errorf("sort_order_id %v on a file sorted in blocks", *df.SortOrderID())
		}
	}
	if _, ok := e.audits[0].Params["sortOrderId"]; ok {
		t.Error("audit claims a sort order")
	}
}

// TestSortOrderTransforms: identity fields with a monotonic transform last
// are claimed; a bucket transform is applied as its source column and not
// claimed, with a warning.
func TestSortOrderTransforms(t *testing.T) {
	e := newEnv(t)
	e.createSorted("by_day", 2, map[string]any{"order-id": 1, "fields": []any{
		map[string]any{"source-id": 5, "transform": "identity", "direction": "asc", "null-order": "nulls-first"},
		map[string]any{"source-id": 4, "transform": "day", "direction": "asc", "null-order": "nulls-first"},
	}}, nil)
	e.h.Source.Open = fromRows(sortRows(1000, 3), 128)
	if r := e.load("alice", "by_day", planFor(0, source.CSV), []byte("x")); r.status != 200 || len(r.result.Warnings) != 0 {
		t.Fatalf("load: %s", r)
	}
	for _, df := range e.files("by_day") {
		if df.SortOrderID() == nil {
			t.Error("day() as the last sort field is not claimed")
		}
	}

	e.createSorted("by_bucket", 2, map[string]any{"order-id": 1, "fields": []any{
		map[string]any{"source-id": 1, "transform": "bucket[4]", "direction": "asc", "null-order": "nulls-first"},
	}}, nil)
	r := e.load("alice", "by_bucket", planFor(0, source.CSV), []byte("x"))
	if r.status != 200 || len(r.result.Warnings) != 1 || !strings.Contains(r.result.Warnings[0].Message, "bucket[4]") {
		t.Fatalf("load: %s", r)
	}
	for _, df := range e.files("by_bucket") {
		if df.SortOrderID() != nil {
			t.Error("bucket sort order claimed")
		}
		tbl := e.readFile(df)
		ids := columnValues(tbl, "id")
		tbl.Release()
		if !slices.IsSortedFunc(ids, func(a, b any) int { return int(a.(int64) - b.(int64)) }) {
			t.Error("rows not sorted by the source column")
		}
	}
}

// skipReader wraps a reader and reports skipped rows.
type skipReader struct {
	array.RecordReader
	n      int64
	sample []source.RowError
}

func (s *skipReader) SkippedRows() int64               { return s.n }
func (s *skipReader) SkippedSample() []source.RowError { return s.sample }

// TestSkipBadRows: the plan's skip options reach the reader, and its report
// reaches the result, the snapshot summary and the audit record.
func TestSkipBadRows(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	var mu sync.Mutex
	var seen source.Options
	inner := fromRows(sortRows(100, 4), 40)
	sample := []source.RowError{{Line: 7, Row: 6, Column: "amount", Message: `"abc" is not a number`}, {Line: 9, Row: 8, Column: "ts", Message: "not a timestamp"}}
	e.h.Source.Open = func(ctx context.Context, opts source.Options, in source.Input, target *iceberg.Schema, m []source.ColumnMapping, mem memory.Allocator, lim source.Limits, br int) (array.RecordReader, error) {
		mu.Lock()
		seen = opts
		mu.Unlock()
		rdr, err := inner(ctx, opts, in, target, m, mem, lim, br)
		if err != nil {
			return nil, err
		}
		return &skipReader{RecordReader: rdr, n: 3, sample: sample}, nil
	}
	plan := planFor(0, source.CSV)
	plan.SkipBadRows, plan.MaxSkippedRows = true, 50
	r := e.load("alice", "orders", plan, []byte("x"))
	if r.status != 200 || r.result.Rows != 100 || r.result.SkippedRows != 3 || len(r.result.Skipped) != 2 || r.result.Skipped[0].Line != 7 {
		t.Fatalf("load: %s", r)
	}
	if !seen.SkipBadRows || seen.MaxSkippedRows != 50 {
		t.Errorf("options: %+v", seen)
	}
	if len(r.result.Warnings) != 1 || !strings.Contains(r.result.Warnings[0].Message, "3 row(s)") || !strings.Contains(r.result.Warnings[0].Message, `line 7 column "amount"`) {
		t.Errorf("warnings: %+v", r.result.Warnings)
	}
	if s := summary(e.snapshots("orders")[0]); s[SummarySkippedRows] != "3" || s["added-records"] != "100" {
		t.Errorf("summary: %v", s)
	}
	if a := e.audits[0]; a.Params["skippedRows"] != "3" || a.Params["skipBadRows"] != "true" {
		t.Errorf("audit: %+v", a.Params)
	}
	// Replayed: the skipped count comes from the snapshot.
	if r := e.load("alice", "orders", plan, []byte("x")); r.status != 200 || !r.result.Replayed || r.result.SkippedRows != 3 {
		t.Fatalf("replay: %s", r)
	}

	// Without the option nothing is reported, even by a reader that could.
	r = e.load("alice", "orders", planFor(0, source.CSV), []byte("x"))
	if r.status != 200 || r.result.SkippedRows != 0 || seen.SkipBadRows {
		t.Fatalf("no skip: %s", r)
	}
	if s := summary(e.snapshots("orders")[1]); s[SummarySkippedRows] != nil {
		t.Errorf("summary without skip: %v", s)
	}

	// Every row skipped: nothing to commit.
	e.h.Source.Open = func(ctx context.Context, opts source.Options, in source.Input, target *iceberg.Schema, m []source.ColumnMapping, mem memory.Allocator, lim source.Limits, br int) (array.RecordReader, error) {
		rdr, err := fromRows(nil, 1)(ctx, opts, in, target, m, mem, lim, br)
		return &skipReader{RecordReader: rdr, n: 2, sample: sample}, err
	}
	plan.LoadID = uuid.NewString()
	r = e.load("alice", "orders", plan, []byte("x"))
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "every row") {
		t.Fatalf("all skipped: %s", r)
	}
	if n := len(e.snapshots("orders")); n != 2 {
		t.Fatalf("snapshots: %d", n)
	}

	// A negative limit is a bad request.
	plan = planFor(0, source.CSV)
	plan.SkipBadRows, plan.MaxSkippedRows = true, -1
	if r := e.load("alice", "orders", plan, []byte("x")); r.status != 400 {
		t.Fatalf("negative maxSkippedRows: %s", r)
	}
}

// TestSkipBadRowsRealSource runs skip mode with the source package's
// reader, whatever it supports today: skipping (SkipReport), failing on a
// bad row as before (no SkipReport), or not reading the format at all.
func TestSkipBadRowsRealSource(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	e.h.Source = RealSource()
	if _, err := source.Infer(context.Background(), source.Options{Format: source.CSV, FormatVersion: 2}, []byte("a\n1\n"), 4, e.h.sourceLimits()); errors.Is(err, errors.ErrUnsupported) {
		t.Skip("source reader not implemented yet")
	}
	plan := planFor(0, source.CSV)
	plan.SkipBadRows = true
	data := csvRows(1, 50, 2) + "51,bad,not-a-number,2026-01-15T10:00:00Z,eu\n" + strings.TrimPrefix(csvRows(52, 10, 2), "id,name,amount,ts,region\n")
	r := e.load("alice", "orders", plan, []byte(data))
	switch {
	case r.status == 501:
		t.Logf("skip mode not supported by the reader: %s", r)
	case r.status == 422 && r.errBody.Error.Type == "LoadRejected":
		// No SkipReport: the reader failed on the bad row as in Phase 1.
		t.Logf("the reader does not skip yet: %s", r)
		var det RowErrorsBody
		if err := json.Unmarshal(r.errBody.Error.Details, &det); err != nil || len(det.Errors) == 0 {
			t.Fatalf("row errors: %s", r)
		}
		if len(e.snapshots("orders")) != 0 {
			t.Fatal("a rejected load committed")
		}
	case r.status == 200:
		t.Logf("skipped: %s", r)
		if r.result.SkippedRows != 1 || r.result.Rows != 60 || len(r.result.Skipped) != 1 {
			t.Fatalf("skipped: %s", r)
		}
	default:
		t.Fatalf("skip with the real reader: %s", r)
	}
}

// TestSkipWithoutReport: a reader without SkipReport skipped nothing, and
// the result says so.
func TestSkipWithoutReport(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	plan := planFor(0, source.CSV)
	plan.SkipBadRows = true
	r := e.load("alice", "orders", plan, []byte(csvRows(0, 20, 1)))
	if r.status != 200 || r.result.SkippedRows != 0 || len(r.result.Warnings) != 1 || !strings.Contains(r.result.Warnings[0].Message, "not available") {
		t.Fatalf("load: %s", r)
	}
}

// TestNDJSON: NDJSON is accepted on the preview and data routes and read
// from the request stream like CSV (no staging object).
func TestNDJSON(t *testing.T) {
	e := newEnv(t)
	e.createTable("events", 2, testSchema(), nil)
	var mu sync.Mutex
	var got source.Options
	var streamed bool
	var body []byte
	inner := fromRows(sortRows(30, 5), 30)
	e.h.Source.Open = func(ctx context.Context, opts source.Options, in source.Input, target *iceberg.Schema, m []source.ColumnMapping, mem memory.Allocator, lim source.Limits, br int) (array.RecordReader, error) {
		mu.Lock()
		got, streamed = opts, in.Reader != nil && in.ReaderAt == nil
		mu.Unlock()
		b := new(bytes.Buffer)
		_, _ = b.ReadFrom(in.Reader)
		mu.Lock()
		body = b.Bytes()
		mu.Unlock()
		return inner(ctx, opts, in, target, m, mem, lim, br)
	}
	ndjson := []byte("{\"id\": 1, \"name\": \"a\"}\n{\"id\": 2, \"name\": \"b\"}\n")
	r := e.load("alice", "events", planFor(0, source.NDJSON), ndjson)
	if r.status != 200 || r.result.Rows != 30 {
		t.Fatalf("load: %s", r)
	}
	if got.Format != source.NDJSON || !streamed || !bytes.Equal(body, ndjson) {
		t.Fatalf("reader got format %q, streamed %v, %q", got.Format, streamed, body)
	}
	for _, k := range e.fake.ObjectRequests {
		if strings.Contains(k.RawPath, "_staging") {
			t.Fatalf("NDJSON was staged: %s", k.RawPath)
		}
	}
	// Gzip bytes go to the reader untouched (it detects them).
	gz := []byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0}
	if r := e.load("alice", "events", planFor(0, source.NDJSON), gz); r.status != 200 || !bytes.Equal(body, gz) {
		t.Fatalf("gzip: %s", r)
	}

	// Preview.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	oj, _ := json.Marshal(PreviewOptions{Format: source.NDJSON, Table: "events"})
	ow, _ := mw.CreateFormField("options")
	_, _ = ow.Write(oj)
	sw, _ := mw.CreateFormFile("sample", "sample")
	_, _ = sw.Write([]byte("id,name,amount,ts,region\n"))
	_ = mw.Close()
	var inferred source.Format
	infer := e.h.Source.Infer
	e.h.Source.Infer = func(ctx context.Context, opts source.Options, sample []byte, size int64, lim source.Limits) (*source.Preview, error) {
		inferred = opts.Format
		return infer(ctx, opts, sample, size, lim)
	}
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/c/dev/wh/shop/ns/sales/load/preview", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(testUserHeader, "alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || inferred != source.NDJSON {
		t.Fatalf("preview: %d (format %q)", resp.StatusCode, inferred)
	}
}

func TestCapabilities(t *testing.T) {
	c := CapabilitiesFor(config.DataLoad{Enabled: true, MaxBytes: 1 << 20})
	if !c.Enabled || !slices.Equal(c.Formats, []string{"csv", "parquet", "ndjson", "xlsx"}) {
		t.Fatalf("formats: %+v", c)
	}
	for _, f := range []string{"skipBadRows", "bucketTruncate", "sortOrder", "importParquet"} {
		if !slices.Contains(c.Features, f) {
			t.Errorf("feature %s missing: %v", f, c.Features)
		}
	}
	raw, _ := json.Marshal(CapabilitiesFor(config.DataLoad{}))
	if string(raw) != `{"enabled":false,"maxBytes":0,"formats":[]}` {
		t.Errorf("disabled: %s", raw)
	}
}

// TestPlanSort: how sort fields map to Arrow sort keys, and when the order
// can be claimed.
func TestPlanSort(t *testing.T) {
	sc := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64},
		iceberg.NestedField{ID: 2, Name: "score", Type: iceberg.PrimitiveTypes.Float64},
		iceberg.NestedField{ID: 3, Name: "u", Type: iceberg.PrimitiveTypes.UUID},
		iceberg.NestedField{ID: 4, Name: "ts", Type: iceberg.PrimitiveTypes.Timestamp},
		iceberg.NestedField{ID: 5, Name: "s", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 6, Name: "x", Type: iceberg.PrimitiveTypes.Int32}}}},
	)
	asc, err := table.SchemaToArrowSchema(sc, nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	plan := func(fields ...table.SortField) *sortPlan {
		t.Helper()
		order, err := table.NewSortOrder(1, fields)
		if err != nil {
			t.Fatal(err)
		}
		spec := iceberg.NewPartitionSpec()
		meta, err := table.NewMetadata(sc, &spec, order, "s3://b/t", iceberg.Properties{table.PropertyFormatVersion: "2"})
		if err != nil {
			t.Fatal(err)
		}
		return planSort(meta, asc)
	}
	f := func(id int, tr iceberg.Transform, dir table.SortDirection, nulls table.NullOrder) table.SortField {
		return table.SortField{SourceIDs: []int{id}, Transform: tr, Direction: dir, NullOrder: nulls}
	}
	id := iceberg.IdentityTransform{}

	p := plan(f(2, id, table.SortDESC, table.NullsFirst), f(1, id, table.SortASC, table.NullsLast))
	if !p.exact || len(p.keys) != 2 || len(p.warnings) != 0 || p.orderID != 1 {
		t.Fatalf("identity: %+v", p)
	}
	if k := p.keys[0]; k.ColumnIndex != 1 || k.Order != compute.SortOrderDescending || k.NullPlacement != compute.SortNullsAtStart || !k.FloatTotalOrder {
		t.Errorf("key 0: %+v", k)
	}
	if k := p.keys[1]; k.ColumnIndex != 0 || k.Order != compute.SortOrderAscending || k.NullPlacement != compute.SortNullsAtEnd {
		t.Errorf("key 1: %+v", k)
	}
	if p := plan(f(1, id, table.SortASC, table.NullsFirst), f(4, iceberg.DayTransform{}, table.SortASC, table.NullsFirst)); !p.exact {
		t.Errorf("monotonic last: %+v", p)
	}
	if p := plan(f(4, iceberg.DayTransform{}, table.SortASC, table.NullsFirst), f(1, id, table.SortASC, table.NullsFirst)); p.exact || len(p.keys) != 2 || len(p.warnings) != 1 {
		t.Errorf("monotonic first: %+v", p)
	}
	if p := plan(f(3, id, table.SortASC, table.NullsFirst)); p.exact || len(p.keys) != 1 || len(p.warnings) != 1 {
		t.Errorf("uuid: %+v", p)
	}
	if p := plan(f(6, id, table.SortASC, table.NullsFirst), f(1, id, table.SortASC, table.NullsFirst)); p.exact || len(p.keys) != 1 || !strings.Contains(p.warnings[0].Message, "top-level") {
		t.Errorf("nested: %+v", p)
	}
	if p := plan(f(1, iceberg.BucketTransform{NumBuckets: 8}, table.SortASC, table.NullsFirst)); p.exact || !strings.Contains(p.warnings[0].Message, "bucket[8]") {
		t.Errorf("bucket: %+v", p)
	}
}
