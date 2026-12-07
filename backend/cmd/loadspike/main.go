// Command loadspike is the Phase 0 spike for docs/DATA_LOADING.md: it appends
// a CSV file to an Iceberg table with iceberg-go's writer, sending every object
// and catalog request through aistor.Client with one user's STS credentials.
//
// It only writes tables named uitest_* in the scratch namespace.
//
//	LIVE_ACCESS_KEY=… LIVE_SECRET_KEY=… loadspike -config deploy/local/config.yaml -cluster lab \
//	    -table uitest_load_v3 -format-version 3 -create -rows 100000
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/csv"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	icebergio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/config"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

func main() {
	cfgPath := flag.String("config", "../deploy/local/config.yaml", "UI configuration file")
	clusterID := flag.String("cluster", "lab", "cluster id")
	wh := flag.String("wh", "edw1", "warehouse")
	ns := flag.String("ns", "scratch", "namespace (must be scratch)")
	name := flag.String("table", "", "table name (must start with uitest_)")
	fv := flag.Int("format-version", 2, "format version for -create")
	create := flag.Bool("create", false, "create the table first")
	partitioned := flag.Bool("partitioned", false, "with -create: partition by month(ts)")
	drop := flag.Bool("drop", false, "drop (purge) the table and exit")
	rows := flag.Int("rows", 10000, "synthetic rows to generate")
	csvPath := flag.String("csv", "", "CSV file instead of synthetic rows")
	batch := flag.Int("batch", 8192, "CSV rows per Arrow batch")
	targetMB := flag.Int("target-mb", 0, "write.target-file-size-bytes for -create, in MiB (0: default)")
	mkns := flag.Bool("mkns", false, "create the namespace first (local test server)")
	rowGroupMB := flag.Int("rowgroup-mb", 0, "override write.parquet.row-group-size-bytes for this load only (not committed)")
	credsOut := flag.String("creds-out", "", "local test server only: write the STS credentials as shell exports, for PyIceberg")
	flag.Parse()

	if !strings.HasPrefix(*name, "uitest_") || *ns != "scratch" {
		log.Fatal("refusing: only uitest_* tables in the scratch namespace")
	}
	ak, sk := os.Getenv("LIVE_ACCESS_KEY"), os.Getenv("LIVE_SECRET_KEY")
	if ak == "" || sk == "" {
		log.Fatal("set LIVE_ACCESS_KEY and LIVE_SECRET_KEY")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	cl, ok := cfg.Cluster(*clusterID)
	if !ok {
		log.Fatalf("no cluster %q", *clusterID)
	}
	client, err := aistor.NewClient(*cl)
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	creds, err := client.AssumeRole(ctx, ak, sk)
	if err != nil {
		log.Fatal("sts: ", err)
	}

	if *credsOut != "" {
		if !strings.HasPrefix(cl.Endpoint, "http://127.0.0.1:") {
			log.Fatal("-creds-out is only for the local test server")
		}
		check(os.WriteFile(*credsOut, fmt.Appendf(nil, "export AWS_ACCESS_KEY_ID=%s AWS_SECRET_ACCESS_KEY=%s AWS_SESSION_TOKEN=%s\n", creds.AccessKey, creds.SecretKey, creds.SessionToken), 0o600))
	}
	st := &stats{}
	k := &restCatalog{c: client, creds: creds, wh: *wh, io: &userIO{c: client, creds: creds, st: st}}
	k.writeProps = map[string]string{}
	if *rowGroupMB > 0 {
		k.writeProps["write.parquet.row-group-size-bytes"] = fmt.Sprint(*rowGroupMB << 20)
	}
	for _, kv := range strings.Fields(os.Getenv("LOADSPIKE_WRITE_PROPS")) {
		key, v, _ := strings.Cut(kv, "=")
		k.writeProps[key] = v
	}
	ident := table.Identifier{*ns, *name}

	if *drop {
		check(k.drop(ctx, ident))
		fmt.Println("dropped", *name)
		return
	}
	if *mkns {
		_, err := k.send(ctx, http.MethodPost, []string{*wh, "namespaces"}, map[string]any{"namespace": []string{*ns}}, nil)
		if err != nil && !strings.Contains(err.Error(), "HTTP 409") {
			log.Fatal(err)
		}
	}
	if *create {
		check(k.create(ctx, ident, *fv, *partitioned, *targetMB))
	}

	src := *csvPath
	if src == "" {
		src = synthCSV(*rows)
		defer os.Remove(src)
	}
	fi, err := os.Stat(src)
	check(err)

	peak := sampleHeap()
	runtime.GC()
	start := time.Now()

	tbl, err := k.LoadTable(ctx, ident)
	check(err)
	sc, err := table.SchemaToArrowSchema(tbl.Schema(), nil, true, false)
	check(err)
	f, err := os.Open(src)
	check(err)
	defer f.Close()
	var rdr array.RecordReader
	if strings.HasSuffix(src, ".parquet") {
		// Parquet input: read with pqarrow, columns matched to the table by name.
		pf, err := file.NewParquetReader(f)
		check(err)
		fr, err := pqarrow.NewFileReader(pf, pqarrow.ArrowReadProperties{BatchSize: int64(*batch)}, memory.DefaultAllocator)
		check(err)
		rr, err := fr.GetRecordReader(ctx, nil, nil)
		check(err)
		rdr = rr
	} else {
		rdr = csv.NewReader(bufio.NewReaderSize(f, 1<<20), sc, csv.WithHeader(true), csv.WithChunk(*batch),
			csv.WithNullReader(true, "", `\N`))
	}
	defer rdr.Release()

	loadID := fmt.Sprintf("%016x", rand.Uint64())
	txn := tbl.NewTransaction()
	if err := txn.Append(ctx, rdr, iceberg.Properties{"aistor-ui.load-id": loadID}); err != nil {
		log.Fatal("append: ", err)
	}
	committed, err := txn.Commit(ctx)
	if err != nil {
		log.Fatal("commit: ", err)
	}
	elapsed := time.Since(start)

	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	snap := committed.CurrentSnapshot()
	rep := map[string]any{
		"table":           strings.Join(ident, "."),
		"formatVersion":   committed.Metadata().FormatVersion(),
		"csvBytes":        fi.Size(),
		"seconds":         elapsed.Seconds(),
		"peakHeapMiB":     float64(peak.Load()) / (1 << 20),
		"maxRSSMiB":       float64(ru.Maxrss) / (1 << 20), // bytes on darwin
		"objectGets":      st.gets.Load(),
		"objectGetBytes":  st.getBytes.Load(),
		"objectPuts":      st.puts.Load(),
		"multipartParts":  st.parts.Load(),
		"objectPutBytes":  st.putBytes.Load(),
		"commitRequires":  k.lastReqs,
		"commitUpdates":   k.lastUpdates,
		"snapshotSummary": snap.Summary,
		"firstRowId":      snap.FirstRowID,
		"addedRows":       snap.AddedRows,
		"nextRowId":       committed.Metadata().NextRowID(),
		"metadataFile":    committed.MetadataLocation(),
	}
	out, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(out))
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// sampleHeap records the peak HeapInuse every 20 ms (and, with
// LOADSPIKE_HEAP_PROFILE, a heap profile at each new peak above 64 MiB).
func sampleHeap() *atomic.Uint64 {
	var peak atomic.Uint64
	go func() {
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak.Load() {
				peak.Store(m.HeapInuse)
				if p := os.Getenv("LOADSPIKE_HEAP_PROFILE"); p != "" && m.HeapInuse > 64<<20 {
					if f, err := os.Create(p); err == nil {
						_ = pprof.Lookup("heap").WriteTo(f, 0)
						f.Close()
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	return &peak
}

// synthCSV writes n rows matching the spike schema to a temporary file.
func synthCSV(n int) string {
	f, err := os.CreateTemp("", "loadspike-*.csv")
	check(err)
	w := bufio.NewWriterSize(f, 1<<20)
	fmt.Fprintln(w, "id,name,amount,ts,d,flag")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range n {
		ts := base.Add(time.Duration(i%(330*24)) * time.Hour)
		name := fmt.Sprintf("customer-%d", i%5000)
		if os.Getenv("LOADSPIKE_ENTROPY") != "" {
			name = fmt.Sprintf("%016x%016x", rand.Uint64(), rand.Uint64())
		}
		if i%97 == 0 {
			name = `"quoted, with comma"`
		}
		amount := ""
		if i%50 != 0 {
			amount = fmt.Sprintf("%d.%02d", i%100000, i%100)
		}
		fmt.Fprintf(w, "%d,%s,%s,%s,%s,%t\n", i+1, name, amount, ts.Format(time.RFC3339), ts.Format(time.DateOnly), i%3 == 0)
	}
	check(w.Flush())
	check(f.Close())
	return f.Name()
}

// ---------------------------------------------------------------- catalog

// restCatalog implements table.CatalogIO over aistor.Client.Do, like the BFF's
// catalog proxy (same credentials, same request shape).
type restCatalog struct {
	c                     *aistor.Client
	creds                 *session.Credentials
	wh                    string
	io                    *userIO
	lastReqs, lastUpdates []string
	// writeProps are added to the loaded metadata's properties in memory only:
	// they tune the writer and are never part of a commit.
	writeProps map[string]string
}

var _ table.CatalogIO = (*restCatalog)(nil)

func (k *restCatalog) seg(id table.Identifier, parts ...string) []string {
	s := []string{k.wh, "namespaces", strings.Join(id[:len(id)-1], "\x1f")}
	return append(s, parts...)
}

func (k *restCatalog) send(ctx context.Context, method string, segs []string, body any, query map[string]string) ([]byte, error) {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	r := &aistor.Request{Method: method, Segments: segs, Body: raw}
	if len(query) > 0 {
		r.Query = map[string][]string{}
		for q, v := range query {
			r.Query.Set(q, v)
		}
	}
	resp, err := k.c.Do(ctx, k.creds, r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		e := fmt.Errorf("%s %s: HTTP %d: %s", method, strings.Join(segs, "/"), resp.StatusCode, strings.TrimSpace(string(data)))
		if resp.StatusCode == http.StatusConflict {
			return nil, errors.Join(table.ErrCommitFailed, e)
		}
		return nil, e
	}
	return data, nil
}

type tableResponse struct {
	MetadataLoc string          `json:"metadata-location"`
	Metadata    json.RawMessage `json:"metadata"`
}

func (k *restCatalog) toTable(id table.Identifier, data []byte) (*table.Table, error) {
	var r tableResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	if len(k.writeProps) > 0 {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(r.Metadata, &m); err != nil {
			return nil, err
		}
		props := map[string]string{}
		if raw, ok := m["properties"]; ok {
			_ = json.Unmarshal(raw, &props)
		}
		for key, v := range k.writeProps {
			props[key] = v
		}
		m["properties"], _ = json.Marshal(props)
		r.Metadata, _ = json.Marshal(m)
	}
	meta, err := table.ParseMetadataBytes(r.Metadata)
	if err != nil {
		return nil, err
	}
	k.io.location = meta.Location()
	return table.New(id, meta, r.MetadataLoc, func(context.Context) (icebergio.IO, error) { return k.io, nil }, k), nil
}

func (k *restCatalog) LoadTable(ctx context.Context, id table.Identifier) (*table.Table, error) {
	data, err := k.send(ctx, http.MethodGet, k.seg(id, "tables", id[len(id)-1]), nil, nil)
	if err != nil {
		return nil, err
	}
	return k.toTable(id, data)
}

func (k *restCatalog) CommitTable(ctx context.Context, id table.Identifier, reqs []table.Requirement, updates []table.Update) (table.Metadata, string, error) {
	k.lastReqs, k.lastUpdates = nil, nil
	for _, r := range reqs {
		k.lastReqs = append(k.lastReqs, r.GetType())
	}
	for _, u := range updates {
		k.lastUpdates = append(k.lastUpdates, u.Action())
	}
	body := map[string]any{
		"identifier":   map[string]any{"namespace": id[:len(id)-1], "name": id[len(id)-1]},
		"requirements": reqs,
		"updates":      updates,
	}
	if os.Getenv("LOADSPIKE_DUMP_COMMIT") != "" {
		b, _ := json.MarshalIndent(body, "", "  ")
		_ = os.WriteFile(os.Getenv("LOADSPIKE_DUMP_COMMIT"), b, 0o600)
	}
	data, err := k.send(ctx, http.MethodPost, k.seg(id, "tables", id[len(id)-1]), body, nil)
	if err != nil {
		return nil, "", err
	}
	t, err := k.toTable(id, data)
	if err != nil {
		return nil, "", err
	}
	return t.Metadata(), t.MetadataLocation(), nil
}

func (k *restCatalog) create(ctx context.Context, id table.Identifier, fv int, partitioned bool, targetMB int) error {
	sc := iceberg.NewSchemaWithIdentifiers(0, nil,
		iceberg.NestedField{ID: 1, Name: "id", Type: iceberg.PrimitiveTypes.Int64, Required: true},
		iceberg.NestedField{ID: 2, Name: "name", Type: iceberg.PrimitiveTypes.String},
		iceberg.NestedField{ID: 3, Name: "amount", Type: iceberg.MustDecimalTypeOf(12, 2)},
		iceberg.NestedField{ID: 4, Name: "ts", Type: iceberg.PrimitiveTypes.TimestampTz},
		iceberg.NestedField{ID: 5, Name: "d", Type: iceberg.PrimitiveTypes.Date},
		iceberg.NestedField{ID: 6, Name: "flag", Type: iceberg.PrimitiveTypes.Bool},
	)
	props := iceberg.Properties{"format-version": fmt.Sprint(fv)}
	if targetMB > 0 {
		props["write.target-file-size-bytes"] = fmt.Sprint(targetMB << 20)
	}
	body := map[string]any{"name": id[len(id)-1], "schema": sc, "properties": props}
	if partitioned {
		spec := iceberg.NewPartitionSpec(iceberg.PartitionField{SourceIDs: []int{4}, FieldID: 1000, Name: "ts_month", Transform: iceberg.MonthTransform{}})
		body["partition-spec"] = &spec
	}
	_, err := k.send(ctx, http.MethodPost, k.seg(id, "tables"), body, nil)
	return err
}

func (k *restCatalog) drop(ctx context.Context, id table.Identifier) error {
	_, err := k.send(ctx, http.MethodDelete, k.seg(id, "tables", id[len(id)-1]), nil, map[string]string{"purgeRequested": "true"})
	return err
}
