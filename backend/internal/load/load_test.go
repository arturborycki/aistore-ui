package load

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/go-chi/chi/v5"

	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

func TestAppendCSVv2(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	plan := planFor(0, source.CSV)
	r := e.load("alice", "orders", plan, []byte(csvRows(1, 1000, 3)))
	if r.status != 200 {
		t.Fatalf("load: %s", r)
	}
	if r.result.Rows != 1000 || r.result.DataFiles != 1 || r.result.SnapshotID == 0 || r.result.BytesWritten == 0 || r.result.LoadID != plan.LoadID {
		t.Fatalf("result: %s", r)
	}
	if r.result.BytesRead != int64(len(csvRows(1, 1000, 3))) {
		t.Errorf("bytesRead %d", r.result.BytesRead)
	}
	snaps := e.snapshots("orders")
	if len(snaps) != 1 {
		t.Fatalf("snapshots: %v", snaps)
	}
	sum := summary(snaps[0])
	if sum["aistor-ui.load-id"] != plan.LoadID || sum["operation"] != "append" || sum["added-records"] != "1000" {
		t.Fatalf("summary: %v", sum)
	}
	// Data files are named with the load id, under the table's data path;
	// the manifest and manifest list under metadata/.
	var data, meta int
	for _, k := range e.dataKeys("orders") {
		switch {
		case strings.HasPrefix(k, "sales/orders/data/") && strings.Contains(k, plan.LoadID) && strings.HasSuffix(k, ".parquet"):
			data++
		case strings.HasPrefix(k, "sales/orders/metadata/") && strings.HasSuffix(k, ".avro"):
			meta++
		default:
			t.Errorf("unexpected object %s", k)
		}
	}
	if data != 1 || meta != 2 {
		t.Errorf("objects: %d data, %d metadata: %v", data, meta, e.dataKeys("orders"))
	}
	// The commit is the standard append and passes the proxy's validation.
	bodies := e.commitBodies()
	if len(bodies) != 1 {
		t.Fatalf("commits: %d", len(bodies))
	}
	if err := catalog.ValidateTableCommit(&catalog.Params{Warehouse: "shop", Namespace: []string{"sales"}, Name: "orders"}, []byte(bodies[0])); err != nil {
		t.Fatalf("commit body fails validation: %v", err)
	}
	for _, want := range []string{`"assert-table-uuid"`, `"assert-ref-snapshot-id"`, `"assert-current-schema-id"`, `"assert-default-spec-id"`, `"add-snapshot"`, `"set-snapshot-ref"`} {
		if !strings.Contains(bodies[0], want) {
			t.Errorf("commit body lacks %s: %s", want, bodies[0])
		}
	}
	// In-memory writer settings never reach the table.
	if strings.Contains(bodies[0], "row-group-limit") || strings.Contains(bodies[0], "commit.retry") {
		t.Errorf("writer settings leaked into the commit: %s", bodies[0])
	}
	if props, _ := e.metadata("orders")["properties"].(map[string]any); props["write.parquet.row-group-limit"] != nil {
		t.Errorf("properties changed: %v", props)
	}
	// One audit record with the numbers and no file content.
	if len(e.audits) != 1 {
		t.Fatalf("audits: %+v", e.audits)
	}
	a := e.audits[0]
	if a.Operation != "LoadTableData" || a.Outcome != "success" || a.Params["rows"] != "1000" || a.Params["format"] != "csv" ||
		a.Params["snapshotId"] == "" || a.Params["bytesIn"] == "" || !strings.HasPrefix(a.ARN, "arn:aws:s3tables:::bucket/shop/table/") || strings.HasSuffix(a.ARN, "*") {
		t.Errorf("audit: %+v", a)
	}
	if b, _ := json.Marshal(a); strings.Contains(string(b), "customer-") {
		t.Errorf("file contents in the audit record: %s", b)
	}

	// A second load appends.
	r = e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(1001, 500, 3)))
	if r.status != 200 || r.result.Rows != 500 {
		t.Fatalf("second load: %s", r)
	}
	if n := len(e.snapshots("orders")); n != 2 {
		t.Fatalf("snapshots after second load: %d", n)
	}
	if e.openUploads() != 0 {
		t.Errorf("open uploads left")
	}
}

func TestAppendV3RowLineage(t *testing.T) {
	e := newEnv(t)
	e.createTable("events", 3, testSchema(), nil)
	for i, n := range []int{1000, 250} {
		if r := e.load("alice", "events", planFor(0, source.CSV), []byte(csvRows(i*10000, n, 2))); r.status != 200 {
			t.Fatalf("load %d: %s", i, r)
		}
	}
	md := e.metadata("events")
	snaps := md["snapshots"].([]any)
	first := func(i int) any { return snaps[i].(map[string]any)["first-row-id"] }
	if fmt.Sprint(first(0)) != "0" || fmt.Sprint(first(1)) != "1000" || fmt.Sprint(md["next-row-id"]) != "1250" {
		t.Fatalf("row lineage: first-row-ids %v %v, next-row-id %v", first(0), first(1), md["next-row-id"])
	}
}

func TestPartitionedIdentityAndMonth(t *testing.T) {
	e := newEnv(t)
	e.createTable("sales_by_month", 2, testSchema(), []map[string]any{
		{"source-id": 5, "field-id": 1000, "name": "region", "transform": "identity"},
		{"source-id": 4, "field-id": 1001, "name": "ts_month", "transform": "month"},
	})
	r := e.load("alice", "sales_by_month", planFor(0, source.CSV), []byte(csvRows(0, 600, 4)))
	if r.status != 200 {
		t.Fatalf("load: %s", r)
	}
	// 3 regions x 4 months, each with "=" in its key (signed the S3 way).
	if r.result.DataFiles != 12 {
		t.Fatalf("data files: %s", r)
	}
	var withEq int
	for _, k := range e.dataKeys("sales_by_month") {
		if strings.Contains(k, "/data/region=") && strings.Contains(k, "/ts_month=2026-0") {
			withEq++
		}
	}
	if withEq != 12 {
		t.Fatalf("partitioned keys: %v", e.dataKeys("sales_by_month"))
	}

	// Past load.maxPartitions the load stops, commits nothing and removes what it wrote.
	// With one CPU, iceberg-go's partitioned writer used to drop the error and
	// finish with the other partitions' files, so part of the file was committed.
	e.h.Config.MaxPartitions = 5
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	r = e.load("alice", "sales_by_month", planFor(0, source.CSV), []byte(csvRows(0, 600, 4)))
	if r.status != 422 || r.errBody.Error.Type != "LoadRejected" || !strings.Contains(r.errBody.Error.Message, "5 partitions") {
		t.Fatalf("too many partitions: %s", r)
	}
	if n := len(e.snapshots("sales_by_month")); n != 1 {
		t.Fatalf("a failed load committed: %d snapshots", n)
	}
	if n := len(e.dataKeys("sales_by_month")); n != 12+2 {
		t.Errorf("objects left after the failed load: %d", n)
	}
	if e.openUploads() != 0 {
		t.Errorf("open uploads left")
	}
}

func TestUnsupportedPartitionTransform(t *testing.T) {
	e := newEnv(t)
	e.createTable("bucketed", 2, testSchema(), []map[string]any{{"source-id": 1, "field-id": 1000, "name": "id_bucket", "transform": "bucket[4]"}})
	r := e.load("alice", "bucketed", planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "bucket") {
		t.Fatalf("bucket partitions: %s", r)
	}
}

// parquetFile writes n rows with random 64-character names (incompressible
// enough that the file needs a multipart upload).
func parquetFile(t *testing.T, n int) []byte {
	t.Helper()
	sc, err := table.SchemaToArrowSchema(testSchema(), nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	buf := make([]byte, 32)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i := range n {
		_, _ = rand.Read(buf)
		b.Field(0).(*array.Int64Builder).Append(int64(i))
		b.Field(1).(*array.StringBuilder).Append(hex.EncodeToString(buf))
		b.Field(2).(*array.Float64Builder).Append(float64(i) / 4)
		b.Field(3).(*array.TimestampBuilder).Append(arrow.Timestamp(base.Add(time.Duration(i) * time.Minute).UnixMicro()))
		b.Field(4).(*array.StringBuilder).AppendNull()
	}
	rec := b.NewRecordBatch()
	defer rec.Release()
	var out bytes.Buffer
	w, err := pqarrow.NewFileWriter(sc, &out, parquet.NewWriterProperties(parquet.WithCompression(compress.Codecs.Uncompressed)), pqarrow.DefaultWriterProps())
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Write(rec); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestParquetViaStaging(t *testing.T) {
	e := newEnv(t)
	e.createTable("pq", 2, testSchema(), nil)
	data := parquetFile(t, 100_000)
	if len(data) <= partSize {
		t.Fatalf("fixture too small for a multipart upload: %d", len(data))
	}
	plan := planFor(0, source.Parquet)
	r := e.load("alice", "pq", plan, data)
	if r.status != 200 || r.result.Rows != 100_000 {
		t.Fatalf("load: %s", r)
	}
	// The staging object went up in parts, was read back with ranges, and is gone.
	var parts, ranged int
	for _, q := range e.fake.ObjectRequests {
		if strings.Contains(q.RawPath, "/_staging/") {
			if q.Query.Has("partNumber") {
				parts++
			}
			if q.Header.Get("Range") != "" {
				ranged++
			}
		}
	}
	if parts < 2 || ranged == 0 {
		t.Errorf("staging: %d parts, %d ranged reads", parts, ranged)
	}
	for _, k := range e.dataKeys("pq") {
		if strings.Contains(k, "_staging") {
			t.Errorf("staging object left: %s", k)
		}
	}
	if e.openUploads() != 0 {
		t.Errorf("open uploads left")
	}
}

func TestSchemaChanged(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	r := e.load("alice", "orders", planFor(7, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 409 || r.errBody.Error.Type != "SchemaChanged" {
		t.Fatalf("schema id mismatch: %s", r)
	}
	if len(e.snapshots("orders")) != 0 || len(e.dataKeys("orders")) != 0 {
		t.Fatal("a refused load wrote something")
	}
}

func TestDisabled(t *testing.T) {
	e := newEnv(t)
	e.h.Config.Enabled = false
	r := e.load("alice", "orders", planFor(0, source.CSV), []byte("id\n1\n"))
	if r.status != 404 || r.errBody.Error.Type != "LoadDisabled" {
		t.Fatalf("disabled: %s", r)
	}
	ct, body := multipartLoad(planFor(0, source.CSV), nil)
	if r := e.post("alice", "/c/dev/wh/shop/ns/sales/load/preview", ct, bytes.NewReader(body)); r.status != 404 || r.errBody.Error.Type != "LoadDisabled" {
		t.Fatalf("preview disabled: %s", r)
	}
	if c := e.h.Capabilities(); c.Enabled || c.Formats == nil {
		t.Errorf("capabilities: %+v", c)
	}
}

func TestBusy(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	e.h.lim = newLimiter(1, 30)
	release, le := e.h.lim.acquire("bob", time.Now())
	if le != nil {
		t.Fatal(le)
	}
	r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 429 || r.errBody.Error.Type != "LoadBusy" {
		t.Fatalf("busy: %s", r)
	}
	release()
	if r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 10, 1))); r.status != 200 {
		t.Fatalf("after release: %s", r)
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter(2, 3)
	now := time.Now()
	rel, err := l.acquire("u", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.acquire("u", now); err == nil || !strings.Contains(err.msg, "already have a load") {
		t.Fatalf("second concurrent load of one user: %v", err)
	}
	rel()
	for range 2 {
		r, err := l.acquire("u", now)
		if err != nil {
			t.Fatal(err)
		}
		r()
	}
	if _, err := l.acquire("u", now); err == nil || !strings.Contains(err.msg, "last hour") {
		t.Fatalf("hourly limit: %v", err)
	}
	if r, err := l.acquire("u", now.Add(61*time.Minute)); err != nil {
		t.Fatalf("an hour later: %v", err)
	} else {
		r()
	}
	r1, _ := l.acquire("a", now)
	r2, _ := l.acquire("b", now)
	if _, err := l.acquire("c", now); err == nil || !strings.Contains(err.msg, "busy") {
		t.Fatalf("slots: %v", err)
	}
	r1()
	r2()
}

func TestOversize(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	e.h.Config.MaxBytes = 64 << 10
	big := csvRows(0, 20000, 1)
	r := e.load("alice", "orders", planFor(0, source.CSV), []byte(big))
	if r.status != 413 || r.errBody.Error.Type != "TooLarge" {
		t.Fatalf("oversize: %s", r)
	}
	if len(e.snapshots("orders")) != 0 || e.openUploads() != 0 {
		t.Fatal("an oversize load left a snapshot or an upload")
	}
	// A declared size over the limit is refused before reading.
	plan := planFor(0, source.CSV)
	plan.FileSize = 1 << 30
	if r := e.load("alice", "orders", plan, []byte(csvRows(0, 10, 1))); r.status != 413 {
		t.Fatalf("declared size: %s", r)
	}
}

func TestRowErrorsAndMappingProblems(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	e.h.Source.Open = batches(func(_ context.Context, sc *arrow.Schema, i int) (arrow.RecordBatch, error) {
		if i == 0 {
			return csvBatch(sc, csvRows(0, 100, 1)), nil
		}
		return nil, fmt.Errorf("reading: %w", &source.RowErrors{Errors: []source.RowError{{Line: 102, Row: 101, Column: "amount", Message: `"abc" is not a number`}}})
	})
	r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 200, 1)))
	if r.status != 422 || r.errBody.Error.Type != "LoadRejected" {
		t.Fatalf("row errors: %s", r)
	}
	var det RowErrorsBody
	if err := json.Unmarshal(r.errBody.Error.Details, &det); err != nil || len(det.Errors) != 1 || det.Errors[0].Line != 102 || det.Errors[0].Column != "amount" {
		t.Fatalf("details: %s", r.errBody.Error.Details)
	}
	if len(e.snapshots("orders")) != 0 || len(e.dataKeys("orders")) != 0 {
		t.Fatalf("a rejected load left data: %v", e.dataKeys("orders"))
	}

	// A required column without a file column is refused before reading.
	plan := planFor(0, source.CSV)
	plan.Mapping = plan.Mapping[1:]
	r = e.load("alice", "orders", plan, []byte(csvRows(0, 10, 1)))
	var mp MappingProblemsBody
	if r.status != 422 || json.Unmarshal(r.errBody.Error.Details, &mp) != nil || len(mp.Problems) == 0 || mp.Problems[0].Column != "id" || !mp.Problems[0].Blocking {
		t.Fatalf("mapping: %s", r)
	}
	// So is a mapping CheckMapping finds blocking problems in.
	e.h.Source.CheckMapping = func(*iceberg.Schema, *iceberg.Schema, []source.ColumnMapping, int) []source.Warning {
		return []source.Warning{{Column: "ts", Message: "cannot convert boolean to timestamptz", Blocking: true}, {Column: "name", Message: "fine"}}
	}
	r = e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "boolean") {
		t.Fatalf("CheckMapping: %s", r)
	}
}

func TestEmptyFile(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	r := e.load("alice", "orders", planFor(0, source.CSV), []byte("id,name,amount,ts,region\n"))
	if r.status != 422 || !strings.Contains(r.errBody.Error.Message, "no data rows") {
		t.Fatalf("empty: %s", r)
	}
}

// TestCancelMidStream cancels the request while data files are being
// uploaded: nothing is committed and every multipart upload is aborted.
func TestCancelMidStream(t *testing.T) {
	old := partSize
	partSize = 64 << 10 // start multipart uploads early; aborts do not check part sizes
	defer func() { partSize = old }()
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var produced atomic.Int64
	e.h.Source.Open = batches(func(ctx context.Context, sc *arrow.Schema, i int) (arrow.RecordBatch, error) {
		if i < 40 {
			produced.Add(1)
			return csvBatch(sc, csvRows(i*4096, 4096, 1)), nil
		}
		// The rest of the file "arrives" only after the client gave up.
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ct, body := multipartLoad(planFor(0, source.CSV), []byte("ignored"))
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/c/dev/wh/shop/ns/sales/t/orders/data", bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	req.Header.Set(testUserHeader, "alice")
	rec := httptest.NewRecorder()
	rt := chi.NewRouter()
	rt.Route("/c/{cluster}", e.h.Mount)
	rt.ServeHTTP(rec, req)
	if rec.Code != 499 {
		t.Fatalf("cancelled load: %d %s", rec.Code, rec.Body)
	}
	created := 0
	for _, r := range e.fake.ObjectRequests {
		if r.Method == http.MethodPost && r.Query.Has("uploads") {
			created++
		}
	}
	if created == 0 {
		t.Fatal("the test did not reach a multipart upload")
	}
	if n := e.openUploads(); n != 0 {
		t.Fatalf("%d multipart uploads left open", n)
	}
	if len(e.snapshots("orders")) != 0 {
		t.Fatal("a cancelled load committed")
	}
	if keys := e.dataKeys("orders"); len(keys) != 0 {
		t.Fatalf("objects left: %v", keys)
	}
	if len(e.audits) != 1 || e.audits[0].Outcome != "failure" {
		t.Fatalf("audit: %+v", e.audits)
	}
}

// TestCommit500ButCommitted: AIStor answers 500 although the commit landed;
// the load finds its snapshot by load id and reports success.
func TestCommit500ButCommitted(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 3, testSchema(), nil)
	var calls atomic.Int64
	e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
		if calls.Add(1) == 1 {
			forward(httptest.NewRecorder(), r) // applied, response lost
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `{"error":{"message":"Unable to commit to table","type":"CommitFailedException","code":500}}`)
			return
		}
		forward(w, r)
	})
	plan := planFor(0, source.CSV)
	r := e.load("alice", "orders", plan, []byte(csvRows(0, 100, 1)))
	if r.status != 200 || r.result.Rows != 100 {
		t.Fatalf("load: %s", r)
	}
	snaps := e.snapshots("orders")
	if len(snaps) != 1 || summary(snaps[0])["aistor-ui.load-id"] != plan.LoadID || fmt.Sprint(snaps[0].(map[string]any)["snapshot-id"]) != fmt.Sprint(r.result.SnapshotID) {
		t.Fatalf("snapshots: %v, result %s", snaps, r)
	}
	if calls.Load() != 1 {
		t.Errorf("committed %d times", calls.Load())
	}
	// The same load id again: answered from the snapshot, nothing loaded twice.
	r = e.load("alice", "orders", plan, []byte(csvRows(0, 100, 1)))
	if r.status != 200 || !r.result.Replayed || r.result.Rows != 100 || len(e.snapshots("orders")) != 1 {
		t.Fatalf("replay: %s", r)
	}
}

// TestCommit500NotCommitted: a generic 500 that did not land (AIStor's answer
// to an invalid commit) is retried; a lasting one fails and cleans up.
func TestCommit500NotCommitted(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	var calls atomic.Int64
	fail := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(500)
		_, _ = io.WriteString(w, `{"error":{"message":"Unable to commit to table","type":"CommitFailedException","code":500}}`)
	}
	e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
		if calls.Add(1) == 1 {
			fail(w)
			return
		}
		forward(w, r)
	})
	if r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 100, 1))); r.status != 200 {
		t.Fatalf("load: %s", r)
	}
	if calls.Load() != 2 || len(e.snapshots("orders")) != 1 {
		t.Fatalf("calls %d, snapshots %d", calls.Load(), len(e.snapshots("orders")))
	}

	calls.Store(0)
	before := len(e.dataKeys("orders"))
	e.setHook(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter, *http.Request)) {
		calls.Add(1)
		fail(w)
	})
	r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 100, 1)))
	if r.status != 502 || calls.Load() != maxCommitAttempts {
		t.Fatalf("lasting 500: %s after %d commits", r, calls.Load())
	}
	if n := len(e.dataKeys("orders")); n != before {
		t.Fatalf("objects after a failed commit: %d, before %d", n, before)
	}
}

// TestConflictRetry: another load commits between our read and our commit;
// iceberg-go rewrites the manifest list and commits on top of it.
func TestConflictRetry(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 3, testSchema(), nil)
	var calls atomic.Int64
	e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
		if calls.Add(1) == 1 {
			// bob's load lands first (its own commit is call 2).
			if rb := e.load("bob", "orders", planFor(0, source.CSV), []byte(csvRows(5000, 70, 1))); rb.status != 200 {
				t.Errorf("concurrent load: %s", rb)
			}
		}
		forward(w, r)
	})
	r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 30, 1)))
	if r.status != 200 {
		t.Fatalf("load: %s", r)
	}
	md := e.metadata("orders")
	snaps := md["snapshots"].([]any)
	if len(snaps) != 2 || calls.Load() != 3 {
		t.Fatalf("snapshots %d, commits %d", len(snaps), calls.Load())
	}
	// alice's snapshot sits on bob's, with contiguous row ids.
	if fmt.Sprint(snaps[1].(map[string]any)["first-row-id"]) != "70" || fmt.Sprint(md["next-row-id"]) != "100" {
		t.Fatalf("row lineage after a retry: %v / %v", snaps[1].(map[string]any)["first-row-id"], md["next-row-id"])
	}
	if summary(snaps[1])["total-records"] != "100" {
		t.Errorf("summary after retry: %v", summary(snaps[1]))
	}
}

func TestAccessDeniedNamesTheStep(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	r := e.load("carol", "orders", planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 403 || r.header.Get("X-Aistor-Operation") != "PutObject" || !strings.Contains(r.errBody.Error.Message, "s3tables:PutTableData") {
		t.Fatalf("denied: %s %v", r, r.header)
	}
	if len(e.audits) != 1 || e.audits[0].Outcome != "denied" {
		t.Errorf("audit: %+v", e.audits)
	}
}

func TestBadRequests(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	// file before plan
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "x.csv")
	_, _ = fw.Write([]byte("id\n1\n"))
	_ = mw.Close()
	if r := e.post("alice", "/c/dev/wh/shop/ns/sales/t/orders/data", mw.FormDataContentType(), &buf); r.status != 400 {
		t.Fatalf("file first: %s", r)
	}
	plan := planFor(0, source.CSV)
	plan.LoadID = "../../x"
	if r := e.load("alice", "orders", plan, []byte("id\n1\n")); r.status != 400 {
		t.Fatalf("bad load id: %s", r)
	}
	if r := e.post("alice", "/c/dev/wh/shop/ns/sales/t/orders/data", "application/json", strings.NewReader("{}")); r.status != 415 {
		t.Fatalf("json body: %s", r)
	}
	if r := e.load("alice", "missing", planFor(0, source.CSV), []byte("id\n1\n")); r.status != 404 {
		t.Fatalf("missing table: %s", r)
	}
}

func TestPreview(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 3, testSchema(), nil)
	send := func(opts PreviewOptions, sample []byte) loadResp {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		oj, _ := json.Marshal(opts)
		ow, _ := mw.CreateFormField("options")
		_, _ = ow.Write(oj)
		sw, _ := mw.CreateFormFile("sample", "sample")
		_, _ = sw.Write(sample)
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/c/dev/wh/shop/ns/sales/load/preview", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set(testUserHeader, "alice")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		out := loadResp{status: resp.StatusCode}
		if resp.StatusCode != 200 {
			_ = json.Unmarshal(raw, &out.errBody)
			return out
		}
		var pr PreviewResponse
		if err := json.Unmarshal(raw, &pr); err != nil {
			t.Fatal(err)
		}
		if pr.SchemaID == nil || *pr.SchemaID != 0 || pr.FormatVersion != 3 || len(pr.Mapping) != 5 || len(pr.TableSchema) == 0 {
			t.Fatalf("preview: %s", raw)
		}
		if len(pr.Columns) != 5 || !strings.Contains(string(pr.Schema), `"name":"amount"`) {
			t.Fatalf("inferred: %s", raw)
		}
		return out
	}
	if r := send(PreviewOptions{Format: source.CSV, Table: "orders"}, []byte(csvRows(0, 10, 1))); r.status != 200 {
		t.Fatalf("preview: %s", r)
	}
	if r := send(PreviewOptions{Format: source.CSV, Table: "orders"}, bytes.Repeat([]byte("x"), maxCSVSample+1)); r.status != 413 {
		t.Fatalf("large sample: %s", r)
	}
	if r := send(PreviewOptions{Format: "xlsx"}, []byte("x")); r.status != 400 {
		t.Fatalf("format: %s", r)
	}
	e.h.Source.Infer = func(context.Context, source.Options, []byte, int64, source.Limits) (*source.Preview, error) {
		return nil, fmt.Errorf("%w: not UTF-8 at line 3", source.ErrFormat)
	}
	if r := send(PreviewOptions{Format: source.CSV}, []byte("a\n")); r.status != 422 || !strings.Contains(r.errBody.Error.Message, "line 3") {
		t.Fatalf("bad sample: %s", r)
	}
}

// TestRealSource runs a load with the source package's reader; it is skipped
// while that reader is not implemented.
func TestRealSource(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	e.h.Source = RealSource()
	if _, err := source.Infer(context.Background(), source.Options{Format: source.CSV, FormatVersion: 2}, []byte("a\n1\n"), 4, e.h.sourceLimits()); errors.Is(err, errors.ErrUnsupported) {
		t.Skip("source reader not implemented yet")
	}
	r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(1, 300, 2)))
	if r.status == 200 && r.result.Rows != 300 {
		t.Fatalf("real source: %s", r)
	}
	if r.status != 200 {
		if r.status == 501 {
			t.Skip("source.Open not implemented yet")
		}
		t.Fatalf("real source: %s", r)
	}
}

// TestRejectedCommitCleanup: a commit AIStor rejects leaves files that the
// load removes; a user who may not delete is told they stay behind.
func TestRejectedCommitCleanup(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	e.setHook(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter, *http.Request)) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":{"message":"The request contains invalid arguments","type":"BadRequestException","code":400}}`)
	})
	r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 50, 1)))
	if r.status != 502 || !strings.Contains(r.errBody.Error.Message, "invalid arguments") || strings.Contains(r.errBody.Error.Message, "could not be removed") {
		t.Fatalf("rejected commit: %s", r)
	}
	if keys := e.dataKeys("orders"); len(keys) != 0 {
		t.Fatalf("objects left: %v", keys)
	}
	r = e.load("dave", "orders", planFor(0, source.CSV), []byte(csvRows(0, 50, 1)))
	if r.status != 502 || !strings.Contains(r.errBody.Error.Message, "3 file(s) already written could not be removed") {
		t.Fatalf("rejected commit, no delete permission: %s", r)
	}
	if keys := e.dataKeys("orders"); len(keys) != 3 {
		t.Fatalf("objects: %v", keys)
	}
}
