package load

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/csv"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/aistortest"
	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/config"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

// env is a load handler in front of the aistortest fake (catalog and object
// store), with test users alice, bob and carol (carol may not write objects).
type env struct {
	t      *testing.T
	fake   *aistortest.Fake
	cat    *aistortest.Catalog
	objs   *aistortest.ObjectStore
	client *aistor.Client
	h      *Handler
	srv    *httptest.Server

	mu     sync.Mutex
	creds  map[string]*session.Credentials
	audits []catalog.AuditEvent
	// commitHook, when set, answers catalog commits (POST on a table) instead
	// of the catalog; forward passes the request on.
	commitHook func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request))
}

const testUserHeader = "X-Test-User"

func newEnv(t *testing.T) *env {
	t.Helper()
	fake := aistortest.New(
		&aistortest.User{AccessKey: "alice", SecretKey: "alice-pw", Allowed: []string{"*"}},
		&aistortest.User{AccessKey: "bob", SecretKey: "bob-pw", Allowed: []string{"*"}},
		&aistortest.User{AccessKey: "carol", SecretKey: "carol-pw", Allowed: []string{"GET *", "POST *"}},
		&aistortest.User{AccessKey: "dave", SecretKey: "dave-pw", Allowed: []string{"GET *", "POST *", "PUT *"}},
	)
	t.Cleanup(fake.Close)
	e := &env{t: t, fake: fake, cat: aistortest.NewCatalog(), objs: aistortest.NewObjectStore(), creds: map[string]*session.Credentials{}}
	e.cat.Seed("shop", nil, map[string][3]int64{"sales": {0, 0, 0}})
	e.objs.CreateBucket("shop", false)
	fake.Objects = e.objs
	fake.Handler = func(w http.ResponseWriter, r *http.Request, _ string) {
		e.mu.Lock()
		hook := e.commitHook
		e.mu.Unlock()
		if hook != nil && r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/tables/") && !strings.HasSuffix(r.URL.Path, "/tables") {
			hook(w, r, func(w http.ResponseWriter, r *http.Request) { e.cat.Handle(w, r) })
			return
		}
		e.cat.Handle(w, r)
	}
	client, err := aistor.NewClient(config.Cluster{ID: "dev", Endpoint: fake.URL(), STSEndpoint: fake.URL() + "/", Region: "us-east-1", Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	e.client = client
	deps := &catalog.Deps{
		Clients: map[string]*aistor.Client{"dev": client},
		Credentials: func(r *http.Request, _ string, force bool) (*session.Credentials, error) {
			user := r.Header.Get(testUserHeader)
			e.mu.Lock()
			defer e.mu.Unlock()
			if c := e.creds[user]; c != nil && !force {
				return c, nil
			}
			c, err := client.AssumeRole(context.Background(), user, user+"-pw")
			if err != nil {
				return nil, err
			}
			e.creds[user] = c
			return c, nil
		},
		RequestID: func(*http.Request) string { return "test" },
		Audit: func(_ *http.Request, ev catalog.AuditEvent) {
			e.mu.Lock()
			e.audits = append(e.audits, ev)
			e.mu.Unlock()
		},
	}
	cfg := config.DataLoad{Enabled: true, MaxBytes: 64 << 20, Concurrency: 2, PerUserPerHour: 30, Timeout: time.Minute, MaxColumns: 1000, MaxPartitions: 32}
	e.h = New(deps, cfg, func(r *http.Request) string { return r.Header.Get(testUserHeader) })
	e.h.Source = fakeSource()
	r := chi.NewRouter()
	r.Route("/c/{cluster}", e.h.Mount)
	e.srv = httptest.NewServer(r)
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) setHook(f func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request))) {
	e.mu.Lock()
	e.commitHook = f
	e.mu.Unlock()
}

// catalogDo sends a catalog request as alice.
func (e *env) catalogDo(method string, body any, segs ...string) (int, map[string]any) {
	e.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(testUserHeader, "alice")
	resp, err := e.h.Deps.Upstream(req, "dev", func(c *session.Credentials) (*http.Response, error) {
		return e.client.Do(context.Background(), c, &aistor.Request{Method: method, Segments: segs, Body: raw})
	})
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	_ = dec.Decode(&out)
	return resp.StatusCode, out
}

// createTable creates sales.<name> from a schema and optional partition spec.
func (e *env) createTable(name string, fv int, schema *iceberg.Schema, spec []map[string]any) map[string]any {
	e.t.Helper()
	body := map[string]any{"name": name, "schema": schema, "properties": map[string]string{"format-version": fmt.Sprint(fv)}}
	if spec != nil {
		body["partition-spec"] = map[string]any{"spec-id": 0, "fields": spec}
	}
	status, out := e.catalogDo(http.MethodPost, body, "shop", "namespaces", "sales", "tables")
	if status != 200 {
		e.t.Fatalf("create table: %d %v", status, out)
	}
	return out["metadata"].(map[string]any)
}

func (e *env) metadata(name string) map[string]any {
	e.t.Helper()
	status, out := e.catalogDo(http.MethodGet, nil, "shop", "namespaces", "sales", "tables", name)
	if status != 200 {
		e.t.Fatalf("load table: %d %v", status, out)
	}
	return out["metadata"].(map[string]any)
}

func (e *env) snapshots(name string) []any {
	s, _ := e.metadata(name)["snapshots"].([]any)
	return s
}

// commitBodies returns the catalog commit bodies sent so far.
func (e *env) commitBodies() []string {
	var out []string
	for _, r := range e.fake.Requests {
		if r.Method == http.MethodPost && strings.Contains(r.RawPath, "/tables/") {
			out = append(out, r.Body)
		}
	}
	return out
}

// testSchema: id long (required), name string, amount double, ts timestamptz, region string.
func testSchema() *iceberg.Schema {
	return iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.PrimitiveTypes.String},
		iceberg.NestedField{ID: 3, Name: "amount", Type: iceberg.PrimitiveTypes.Float64},
		iceberg.NestedField{ID: 4, Name: "ts", Type: iceberg.PrimitiveTypes.TimestampTz},
		iceberg.NestedField{ID: 5, Name: "region", Type: iceberg.PrimitiveTypes.String},
	)
}

func testMapping() []source.ColumnMapping {
	return []source.ColumnMapping{{Table: "id", File: "id"}, {Table: "name", File: "name"}, {Table: "amount", File: "amount"}, {Table: "ts", File: "ts"}, {Table: "region", File: "region"}}
}

// csvRows renders n rows; months cycle through 2026-01..2026-months, regions through 3 values.
func csvRows(from, n, months int) string {
	var b strings.Builder
	b.WriteString("id,name,amount,ts,region\n")
	regions := []string{"eu", "us", "apac"}
	for i := from; i < from+n; i++ {
		fmt.Fprintf(&b, "%d,customer-%d,%d.5,2026-%02d-15T10:00:00Z,%s\n", i, i, i, 1+i%max(months, 1), regions[i%3])
	}
	return b.String()
}

// ---------------------------------------------------------------- fake source

// fakeSource reads CSV with arrow's CSV reader and Parquet with pqarrow,
// columns in table order: enough to drive the write path in tests while the
// real reader is built separately.
func fakeSource() Source {
	return Source{
		Infer: func(_ context.Context, opts source.Options, sample []byte, _ int64, _ source.Limits) (*source.Preview, error) {
			first, _, _ := strings.Cut(string(sample), "\n")
			cols := strings.Split(strings.TrimSpace(first), ",")
			fields := make([]iceberg.NestedField, len(cols))
			for i, c := range cols {
				fields[i] = iceberg.NestedField{ID: i + 1, Name: c, Type: iceberg.PrimitiveTypes.String}
			}
			v := "x"
			return &source.Preview{Schema: iceberg.NewSchema(0, fields...), Columns: cols, Rows: [][]*string{{&v}}, RowCount: -1}, nil
		},
		Open: func(ctx context.Context, opts source.Options, in source.Input, target *iceberg.Schema, _ []source.ColumnMapping, mem memory.Allocator, _ source.Limits, _ int) (array.RecordReader, error) {
			sc, err := table.SchemaToArrowSchema(target, nil, true, false)
			if err != nil {
				return nil, err
			}
			if opts.Format == source.Parquet {
				pf, err := file.NewParquetReader(io.NewSectionReader(in.ReaderAt, 0, in.Size))
				if err != nil {
					return nil, err
				}
				fr, err := pqarrow.NewFileReader(pf, pqarrow.ArrowReadProperties{BatchSize: 8192}, mem)
				if err != nil {
					return nil, err
				}
				rr, err := fr.GetRecordReader(ctx, nil, nil)
				if err != nil {
					return nil, err
				}
				return array.ReaderFromIter(sc, func(yield func(arrow.RecordBatch, error) bool) {
					defer rr.Release()
					for rr.Next() {
						rec := rr.RecordBatch()
						if !yield(array.NewRecordBatch(sc, rec.Columns(), rec.NumRows()), nil) {
							return
						}
					}
					if err := rr.Err(); err != nil && !errors.Is(err, io.EOF) {
						yield(nil, err)
					}
				}), nil
			}
			return csv.NewReader(in.Reader, sc, csv.WithHeader(true), csv.WithChunk(4096), csv.WithNullReader(true, "")), nil
		},
		CheckMapping:   func(*iceberg.Schema, *iceberg.Schema, []source.ColumnMapping, int) []source.Warning { return nil },
		DefaultMapping: func(target *iceberg.Schema, cols []string) []source.ColumnMapping { return testMapping() },
	}
}

// batches returns an Open that yields what next produces until it returns nil.
func batches(next func(ctx context.Context, sc *arrow.Schema, i int) (arrow.RecordBatch, error)) func(context.Context, source.Options, source.Input, *iceberg.Schema, []source.ColumnMapping, memory.Allocator, source.Limits, int) (array.RecordReader, error) {
	return func(ctx context.Context, _ source.Options, _ source.Input, target *iceberg.Schema, _ []source.ColumnMapping, _ memory.Allocator, _ source.Limits, _ int) (array.RecordReader, error) {
		sc, err := table.SchemaToArrowSchema(target, nil, true, false)
		if err != nil {
			return nil, err
		}
		var it iter.Seq2[arrow.RecordBatch, error] = func(yield func(arrow.RecordBatch, error) bool) {
			for i := 0; ; i++ {
				rec, err := next(ctx, sc, i)
				if err != nil {
					yield(nil, err)
					return
				}
				if rec == nil || !yield(rec, nil) {
					return
				}
			}
		}
		return array.ReaderFromIter(sc, it), nil
	}
}

// csvBatch converts CSV text (with header) to one record of schema sc.
func csvBatch(sc *arrow.Schema, text string) arrow.RecordBatch {
	r := csv.NewReader(strings.NewReader(text), sc, csv.WithHeader(true), csv.WithChunk(-1))
	defer r.Release()
	if !r.Next() {
		panic(r.Err())
	}
	rec := r.RecordBatch()
	rec.Retain()
	return rec
}

// ---------------------------------------------------------------- requests

type loadResp struct {
	status  int
	header  http.Header
	result  Result
	errBody struct {
		Error struct {
			Message string          `json:"message"`
			Type    string          `json:"type"`
			Code    int             `json:"code"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
}

func planFor(schemaID int, format source.Format) Plan {
	return Plan{Format: format, SchemaID: schemaID, Mapping: testMapping(), LoadID: uuid.NewString()}
}

// multipartBody builds plan + file.
func multipartLoad(plan Plan, data []byte) (string, []byte) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	pj, _ := json.Marshal(plan)
	pw, _ := mw.CreateFormField("plan")
	_, _ = pw.Write(pj)
	fw, _ := mw.CreateFormFile("file", "upload.bin")
	_, _ = fw.Write(data)
	_ = mw.Close()
	return mw.FormDataContentType(), buf.Bytes()
}

func (e *env) post(user, path, ctype string, body io.Reader) loadResp {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+path, body)
	req.Header.Set("Content-Type", ctype)
	req.Header.Set(testUserHeader, user)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := loadResp{status: resp.StatusCode, header: resp.Header}
	if resp.StatusCode == 200 {
		if err := json.Unmarshal(raw, &out.result); err != nil {
			e.t.Fatalf("result %s: %v", raw, err)
		}
	} else {
		_ = json.Unmarshal(raw, &out.errBody)
	}
	return out
}

func (e *env) load(user, tbl string, plan Plan, data []byte) loadResp {
	e.t.Helper()
	ct, body := multipartLoad(plan, data)
	return e.post(user, "/c/dev/wh/shop/ns/sales/t/"+tbl+"/data", ct, bytes.NewReader(body))
}

func (r loadResp) String() string {
	if r.status == 200 {
		b, _ := json.Marshal(r.result)
		return fmt.Sprintf("200 %s", b)
	}
	return fmt.Sprintf("%d %s: %s %s", r.status, r.errBody.Error.Type, r.errBody.Error.Message, r.errBody.Error.Details)
}

// openUploads counts multipart uploads created but neither completed nor aborted.
func (e *env) openUploads() int {
	open := map[string]bool{}
	for _, r := range e.fake.ObjectRequests {
		switch {
		case r.Method == http.MethodPost && r.Query.Has("uploads"):
			open[r.RawPath] = true // one at a time per key in these tests
		case r.Query.Has("uploadId") && (r.Method == http.MethodDelete || r.Method == http.MethodPost):
			delete(open, r.RawPath)
		}
	}
	return len(open)
}

func (e *env) dataKeys(tbl string) []string {
	var out []string
	for _, k := range e.objs.Keys("shop") {
		if strings.HasPrefix(k, "sales/"+tbl+"/") {
			out = append(out, k)
		}
	}
	return out
}

func summary(s any) map[string]any { return s.(map[string]any)["summary"].(map[string]any) }
