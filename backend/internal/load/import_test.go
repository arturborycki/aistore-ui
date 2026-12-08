package load

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// ---------------------------------------------------------------- fixtures

const landing = "landing"

func idMeta(id int) arrow.Metadata {
	return arrow.NewMetadata([]string{"PARQUET:field_id"}, []string{strconv.Itoa(id)})
}

// orderFields are testSchema's columns as a writer without Iceberg would
// write them (no field ids); withIDs adds the table's ids and renames the
// columns, so only the ids can match them.
func orderFields(withIDs bool) []arrow.Field {
	f := []arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64},
		{Name: "name", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "amount", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
		{Name: "ts", Type: &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}, Nullable: true},
		{Name: "region", Type: arrow.BinaryTypes.String, Nullable: true},
	}
	if withIDs {
		for i := range f {
			f[i].Name = "renamed_" + f[i].Name
			f[i].Metadata = idMeta(i + 1)
		}
	}
	return f
}

func tsMicros(month, day int) int64 {
	return time.Date(2026, time.Month(month), day, 10, 0, 0, 0, time.UTC).UnixMicro()
}

// orderRows: ids from..from+n-1, all in one month and one region (nil = null).
func orderRows(from, n, month int, region any) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		id := int64(from + i)
		rows[i] = []any{id, fmt.Sprintf("customer-%d", id), float64(id) + 0.5, tsMicros(month, 1+i%28), region}
	}
	return rows
}

func pqWrite(t *testing.T, fields []arrow.Field, rows [][]any) []byte {
	t.Helper()
	sc := arrow.NewSchema(fields, nil)
	rec := recordOf(sc, rows)
	defer rec.Release()
	var out bytes.Buffer
	w, err := pqarrow.NewFileWriter(sc, &out, parquet.NewWriterProperties(), pqarrow.DefaultWriterProps())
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

func (e *env) putLanding(key string, data []byte) {
	if !e.objs.HasBucket(landing) {
		e.objs.CreateBucket(landing, false)
	}
	e.objs.Put(landing, key, data)
}

// ---------------------------------------------------------------- requests

type importErr struct {
	Error struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Details json.RawMessage `json:"details"`
	} `json:"error"`
}

func (e *env) importDo(user, method, path string, body any, out any) (int, http.Header, importErr) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.srv.URL+"/c/dev/wh/shop/ns/sales/t/"+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(testUserHeader, user)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var ie importErr
	if resp.StatusCode == 200 {
		if err := json.Unmarshal(raw, out); err != nil {
			e.t.Fatalf("response %s: %v", raw, err)
		}
	} else {
		_ = json.Unmarshal(raw, &ie)
	}
	return resp.StatusCode, resp.Header, ie
}

func (e *env) importCheck(user, tbl string, keys ...string) ImportCheckResponse {
	e.t.Helper()
	var res ImportCheckResponse
	status, _, ie := e.importDo(user, http.MethodPost, tbl+"/import/check", ImportRequest{Bucket: landing, Keys: keys}, &res)
	if status != 200 {
		e.t.Fatalf("check: %d %+v", status, ie)
	}
	return res
}

type importResp struct {
	status int
	header http.Header
	result Result
	err    importErr
}

func (r importResp) String() string {
	if r.status == 200 {
		b, _ := json.Marshal(r.result)
		return "200 " + string(b)
	}
	return fmt.Sprintf("%d %s: %s %s", r.status, r.err.Error.Type, r.err.Error.Message, r.err.Error.Details)
}

func (e *env) importRun(user, tbl string, schemaID int, loadID string, keys ...string) importResp {
	e.t.Helper()
	var r importResp
	r.status, r.header, r.err = e.importDo(user, http.MethodPost, tbl+"/import", ImportRequest{Bucket: landing, Keys: keys, SchemaID: &schemaID, LoadID: loadID}, &r.result)
	return r
}

func problemsOf(c ImportFileCheck) string {
	var out []string
	for _, p := range c.Problems {
		out = append(out, p.Column+": "+p.Message)
	}
	return strings.Join(out, "; ")
}

func (e *env) importKeys(tbl string) []string {
	var out []string
	for _, k := range e.dataKeys(tbl) {
		if strings.Contains(k, "/data/import/") {
			out = append(out, k)
		}
	}
	return out
}

// ---------------------------------------------------------------- list

func TestImportList(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	data := pqWrite(t, orderFields(false), orderRows(1, 3, 3, "eu"))
	for _, k := range []string{"2026/a.parquet", "2026/B.PARQUET", "2026/notes.txt", "2026/sub/c.parquet", "2026/sub/d.parquet", "other/e.parquet"} {
		e.putLanding(k, data)
	}
	var res ImportListResponse
	status, _, ie := e.importDo("alice", http.MethodGet, "imp/import/list?bucket=landing&prefix="+url.QueryEscape("2026/"), nil, &res)
	if status != 200 {
		t.Fatalf("list: %d %+v", status, ie)
	}
	var keys []string
	for _, o := range res.Objects {
		keys = append(keys, o.Key)
		if o.Size != int64(len(data)) {
			t.Errorf("size of %s: %d", o.Key, o.Size)
		}
	}
	if !slices.Equal(keys, []string{"2026/B.PARQUET", "2026/a.parquet"}) || !slices.Equal(res.Folders, []string{"2026/sub/"}) || res.Other != 1 || res.NextToken != "" {
		t.Fatalf("list: %+v", res)
	}
	// The root of the bucket: folders only.
	status, _, _ = e.importDo("alice", http.MethodGet, "imp/import/list?bucket=landing", nil, &res)
	if status != 200 || !slices.Equal(res.Folders, []string{"2026/", "other/"}) || len(res.Objects) != 0 {
		t.Fatalf("root: %d %+v", status, res)
	}
	// The listing is the user's: carol may not read the landing bucket.
	e.fake.SetAllowed("carol", []string{"GET /*", "POST /*", "GET s3://shop/*"})
	status, h, ie := e.importDo("carol", http.MethodGet, "imp/import/list?bucket=landing", nil, &res)
	if status != 403 || h.Get("X-Aistor-Operation") != "ListObjectsV2" || !strings.Contains(ie.Error.Message, "s3:ListBucket") {
		t.Fatalf("denied list: %d %v %+v", status, h, ie)
	}
	for _, q := range []string{"bucket=Bad_Bucket", "bucket=landing&prefix=" + url.QueryEscape("a//b"), "bucket=landing&prefix=" + url.QueryEscape("../x/")} {
		if status, _, _ := e.importDo("alice", http.MethodGet, "imp/import/list?"+q, nil, &res); status != 400 {
			t.Errorf("%s: %d", q, status)
		}
	}
}

// Listing stops after maxListObjects Parquet objects and hands out a token.
func TestImportListPages(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	for i := range maxListObjects + 10 {
		e.putLanding(fmt.Sprintf("many/f%05d.parquet", i), []byte("x"))
	}
	var res ImportListResponse
	status, _, _ := e.importDo("alice", http.MethodGet, "imp/import/list?bucket=landing&prefix=many/", nil, &res)
	if status != 200 || len(res.Objects) != maxListObjects || res.NextToken == "" {
		t.Fatalf("first page: %d objects, token %q", len(res.Objects), res.NextToken)
	}
	var next ImportListResponse
	status, _, _ = e.importDo("alice", http.MethodGet, "imp/import/list?bucket=landing&prefix=many/&token="+url.QueryEscape(res.NextToken), nil, &next)
	if status != 200 || len(next.Objects) != 10 || next.NextToken != "" || next.Objects[0].Key != fmt.Sprintf("many/f%05d.parquet", maxListObjects) {
		t.Fatalf("second page: %d objects, token %q", len(next.Objects), next.NextToken)
	}
}

// ---------------------------------------------------------------- check and import

// A file with Iceberg field ids (other column names) and one without:
// matched by id and by name; the commit sets the name mapping; the copies
// are byte for byte the originals, which stay where they were.
func TestImportByIDAndName(t *testing.T) {
	for _, fv := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", fv), func(t *testing.T) {
			e := newEnv(t)
			e.createTable("imp", fv, testSchema(), nil)
			byID := pqWrite(t, orderFields(true), orderRows(1, 40, 3, "eu"))
			byName := pqWrite(t, orderFields(false), orderRows(41, 60, 4, "us"))
			e.putLanding("in/by-id.parquet", byID)
			e.putLanding("in/by name.parquet", byName)

			c := e.importCheck("alice", "imp", "in/by-id.parquet", "in/by name.parquet")
			if !c.OK || c.NameMapping != "set" || c.Partitioned || c.FormatVersion != fv {
				t.Fatalf("check: %+v", c)
			}
			if f := c.Files[0]; f.MatchedBy != "id" || f.Rows != 40 || f.Size != int64(len(byID)) || len(f.Problems) != 0 {
				t.Fatalf("by id: %+v", f)
			}
			if f := c.Files[1]; f.MatchedBy != "name" || f.Rows != 60 {
				t.Fatalf("by name: %+v", f)
			}
			if e.objs.CopyCount() != 0 {
				t.Fatal("the check copied")
			}

			loadID := uuid.NewString()
			r := e.importRun("alice", "imp", c.SchemaID, loadID, "in/by-id.parquet", "in/by name.parquet")
			if r.status != 200 || r.result.Rows != 100 || r.result.DataFiles != 2 || !r.result.NameMappingSet || r.result.LoadID != loadID ||
				r.result.BytesWritten != int64(len(byID)+len(byName)) || len(r.result.Imported) != 2 {
				t.Fatalf("import: %s", r)
			}
			snaps := e.snapshots("imp")
			sum := summary(snaps[len(snaps)-1])
			if sum[SummaryLoadID] != loadID || sum[SummaryImport] != "parquet" || sum["operation"] != "append" || sum["added-records"] != "100" || sum["added-data-files"] != "2" {
				t.Fatalf("summary: %v", sum)
			}
			// One commit: set-properties (the name mapping) with the snapshot.
			cb := lastCommit(t, e)
			if !slices.Contains(cb.actions(), "set-properties") || !slices.Contains(cb.actions(), "add-snapshot") {
				t.Fatalf("commit: %v", cb.actions())
			}
			e.checkCommits("imp")
			props := e.metadata("imp")["properties"].(map[string]any)
			var nm iceberg.NameMapping
			if err := json.Unmarshal([]byte(fmt.Sprint(props[catalog.NameMappingProperty])), &nm); err != nil || len(nm) != 5 {
				t.Fatalf("name mapping: %v %v", props[catalog.NameMappingProperty], err)
			}

			// Copies under data/import/<load id>/, equal to the originals.
			copies := e.importKeys("imp")
			want := []string{"sales/imp/data/import/" + loadID + "/by-id.parquet", "sales/imp/data/import/" + loadID + "/by_name.parquet"}
			if !slices.Equal(copies, want) {
				t.Fatalf("copies: %v", copies)
			}
			for i, src := range []string{"in/by-id.parquet", "in/by name.parquet"} {
				orig, ok := e.objs.Object(landing, src)
				cp, _ := e.objs.Object("shop", want[i])
				if !ok || !bytes.Equal(orig, cp) {
					t.Errorf("%s: copy differs or the original is gone", src)
				}
			}
			if e.objs.CopyCount() != 2 {
				t.Errorf("copies made: %d", e.objs.CopyCount())
			}

			// The data file entries carry the footers' metrics.
			files := e.files("imp")
			if len(files) != 2 {
				t.Fatalf("data files: %d", len(files))
			}
			for _, df := range files {
				if df.Count() != 40 && df.Count() != 60 || df.FileSizeBytes() <= 0 || len(df.LowerBoundValues()) < 4 || df.NullValueCounts()[1] != 0 {
					t.Errorf("entry %s: count %d size %d bounds %d nulls %v", df.FilePath(), df.Count(), df.FileSizeBytes(), len(df.LowerBoundValues()), df.NullValueCounts())
				}
				if fv == 3 && df.FirstRowID() == nil {
					t.Errorf("v3 entry without first_row_id: %s", df.FilePath())
				}
			}
			// A reader resolves both files: by id, and by name through the mapping.
			at := e.scan("imp")
			if at.NumRows() != 100 {
				t.Fatalf("scan: %d rows", at.NumRows())
			}
			ids := sortedInts(t, column(t, at, "id"))
			if ids[0] != "1" || ids[99] != "100" {
				t.Errorf("ids: %v ... %v", ids[0], ids[99])
			}
			if fv == 3 {
				md := e.metadata("imp")
				if fmt.Sprint(md["next-row-id"]) != "100" {
					t.Errorf("next-row-id: %v", md["next-row-id"])
				}
			}
			// The audit record.
			last := e.audits[len(e.audits)-1]
			if last.Operation != "ImportParquetFiles" || last.Outcome != "success" || last.Params["rows"] != "100" || last.Params["loadId"] != loadID {
				t.Errorf("audit: %+v", last)
			}

			// The same load id again: answered from the snapshot, nothing copied.
			r = e.importRun("alice", "imp", c.SchemaID, loadID, "in/by-id.parquet", "in/by name.parquet")
			if r.status != 200 || !r.result.Replayed || r.result.Rows != 100 || e.objs.CopyCount() != 2 || len(e.snapshots("imp")) != 1 {
				t.Fatalf("replay: %s", r)
			}
		})
	}
}

// A table that already has a name mapping keeps it; files with ids alone
// need none.
func TestImportNameMappingKept(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	e.putLanding("a.parquet", pqWrite(t, orderFields(true), orderRows(1, 5, 3, "eu")))
	e.putLanding("b.parquet", pqWrite(t, orderFields(false), orderRows(6, 5, 3, "eu")))
	c := e.importCheck("alice", "imp", "a.parquet")
	if !c.OK || c.NameMapping != "" {
		t.Fatalf("ids only: %+v", c)
	}
	r := e.importRun("alice", "imp", c.SchemaID, uuid.NewString(), "a.parquet")
	if r.status != 200 || r.result.NameMappingSet || slices.Contains(lastCommit(t, e).actions(), "set-properties") {
		t.Fatalf("ids only: %s %v", r, lastCommit(t, e).actions())
	}
	r = e.importRun("alice", "imp", c.SchemaID, uuid.NewString(), "b.parquet")
	if r.status != 200 || !r.result.NameMappingSet {
		t.Fatalf("by name: %s", r)
	}
	c = e.importCheck("alice", "imp", "b.parquet")
	if c.NameMapping != "present" {
		t.Fatalf("mapping present: %+v", c)
	}
	r = e.importRun("alice", "imp", c.SchemaID, uuid.NewString(), "b.parquet")
	if r.status != 200 || r.result.NameMappingSet || slices.Contains(lastCommit(t, e).actions(), "set-properties") {
		t.Fatalf("mapping present: %s %v", r, lastCommit(t, e).actions())
	}
	if at := e.scan("imp"); at.NumRows() != 15 {
		t.Fatalf("rows: %d", at.NumRows())
	}
}

// Files that cannot join the table as they are, each with its reason, and
// an import that names them copies nothing.
func TestImportRefusals(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	rows := orderRows(1, 5, 3, "eu")
	mod := func(f func([]arrow.Field) []arrow.Field) []arrow.Field { return f(orderFields(false)) }

	// amount as a string column.
	strAmount := mod(func(f []arrow.Field) []arrow.Field { f[2].Type = arrow.BinaryTypes.String; return f })
	strRows := orderRows(1, 5, 3, "eu")
	for _, r := range strRows {
		r[2] = fmt.Sprint(r[2])
	}
	e.putLanding("bad/string-amount.parquet", pqWrite(t, strAmount, strRows))
	// ts in milliseconds.
	ms := mod(func(f []arrow.Field) []arrow.Field {
		f[3].Type = &arrow.TimestampType{Unit: arrow.Millisecond, TimeZone: "UTC"}
		return f
	})
	msRows := orderRows(1, 5, 3, "eu")
	for _, r := range msRows {
		r[3] = r[3].(int64) / 1000
	}
	e.putLanding("bad/millis.parquet", pqWrite(t, ms, msRows))
	// ts without a time zone (timestamp, not timestamptz).
	local := mod(func(f []arrow.Field) []arrow.Field {
		f[3].Type = &arrow.TimestampType{Unit: arrow.Microsecond}
		return f
	})
	e.putLanding("bad/local-ts.parquet", pqWrite(t, local, rows))
	// id optional in the file, required in the table.
	optID := mod(func(f []arrow.Field) []arrow.Field { f[0].Nullable = true; return f })
	e.putLanding("bad/optional-id.parquet", pqWrite(t, optID, rows))
	// no id column at all.
	noID := mod(func(f []arrow.Field) []arrow.Field { return f[1:] })
	noIDRows := make([][]any, len(rows))
	for i, r := range rows {
		noIDRows[i] = r[1:]
	}
	e.putLanding("bad/no-id.parquet", pqWrite(t, noID, noIDRows))
	// ids on some fields only.
	mixed := mod(func(f []arrow.Field) []arrow.Field { f[0].Metadata = idMeta(1); return f })
	e.putLanding("bad/mixed-ids.parquet", pqWrite(t, mixed, rows))
	// ids swapped between two columns: matched by id, so the types disagree.
	swapped := orderFields(true)
	swapped[1].Metadata, swapped[2].Metadata = idMeta(3), idMeta(2)
	e.putLanding("bad/swapped-ids.parquet", pqWrite(t, swapped, rows))
	// a reserved id.
	reserved := append(orderFields(true), arrow.Field{Name: "_row_id", Type: arrow.PrimitiveTypes.Int64, Nullable: true, Metadata: idMeta(2147483540)})
	resRows := make([][]any, len(rows))
	for i, r := range rows {
		resRows[i] = append(slices.Clone(r), int64(i))
	}
	e.putLanding("bad/reserved-id.parquet", pqWrite(t, reserved, resRows))
	// not Parquet.
	e.putLanding("bad/text.parquet", []byte("id,name\n1,x\n2,y\n3,z\n"))
	// a column the table does not have, without and with a field id.
	extraRows := make([][]any, len(rows))
	for i, r := range rows {
		extraRows[i] = append(slices.Clone(r), "web")
	}
	extraByName := append(orderFields(false), arrow.Field{Name: "channel", Type: arrow.BinaryTypes.String, Nullable: true})
	e.putLanding("bad/extra-by-name.parquet", pqWrite(t, extraByName, extraRows))
	extraByID := append(orderFields(true), arrow.Field{Name: "channel", Type: arrow.BinaryTypes.String, Nullable: true, Metadata: idMeta(99)})
	e.putLanding("bad/extra-by-id.parquet", pqWrite(t, extraByID, extraRows))
	e.putLanding("ok/good.parquet", pqWrite(t, orderFields(true), rows))

	cases := []struct{ key, col, want string }{
		{"bad/string-amount.parquet", "amount", "BYTE_ARRAY STRING in the file, which a double column cannot read"},
		{"bad/millis.parquet", "ts", "TIMESTAMP(MILLIS, UTC)"},
		{"bad/local-ts.parquet", "ts", "TIMESTAMP(MICROS, local)"},
		{"bad/optional-id.parquet", "id", "optional in the file"},
		{"bad/no-id.parquet", "id", "required in the table but the file does not have it"},
		{"bad/mixed-ids.parquet", "", "field ids on 1 of its 5 fields"},
		{"bad/swapped-ids.parquet", "renamed_name", "BYTE_ARRAY STRING in the file, which a double column"},
		{"bad/extra-by-name.parquet", "channel", "is not a column of the table"},
		{"bad/extra-by-id.parquet", "channel", "has field id 99, which the table does not have"},
		{"bad/reserved-id.parquet", "_row_id", "reserves for metadata columns"},
		{"bad/text.parquet", "", "not a Parquet file"},
		{"bad/missing.parquet", "", "does not exist"},
	}
	keys := []string{}
	for _, c := range cases {
		keys = append(keys, c.key)
	}
	res := e.importCheck("alice", "imp", append(keys, "ok/good.parquet")...)
	if res.OK {
		t.Fatal("check passed")
	}
	for i, c := range cases {
		f := res.Files[i]
		found := false
		for _, p := range f.Problems {
			found = found || p.Blocking && p.Column == c.col && strings.Contains(p.Message, c.want)
		}
		if f.OK || !found {
			t.Errorf("%s: want %s: %q, got %s", c.key, c.col, c.want, problemsOf(f))
		}
	}
	if ok := res.Files[len(cases)]; !ok.OK || len(ok.Warnings) != 0 {
		t.Errorf("good file: %+v", ok)
	}

	// An import naming a bad file is refused before anything is copied.
	r := e.importRun("alice", "imp", res.SchemaID, uuid.NewString(), "ok/good.parquet", "bad/millis.parquet")
	var details ImportProblemsBody
	_ = json.Unmarshal(r.err.Error.Details, &details)
	if r.status != 422 || r.err.Error.Type != "LoadRejected" || len(details.Files) != 1 || details.Files[0].Key != "bad/millis.parquet" || !strings.Contains(r.err.Error.Message, "1 of 2 files") {
		t.Fatalf("import with a bad file: %s", r)
	}
	if e.objs.CopyCount() != 0 || len(e.snapshots("imp")) != 0 {
		t.Fatal("a refused import copied or committed")
	}
	r = e.importRun("alice", "imp", res.SchemaID, uuid.NewString(), "ok/good.parquet")
	if r.status != 200 || len(r.result.Warnings) != 0 {
		t.Fatalf("import: %s", r)
	}
	if at := e.scan("imp"); at.NumRows() != 5 {
		t.Fatalf("scan: %d rows", at.NumRows())
	}
}

// Types beyond testSchema's: promotions readers apply are accepted,
// everything else needs the exact Parquet type.
func TestImportTypes(t *testing.T) {
	e := newEnv(t)
	sc := iceberg.NewSchema(0,
		iceberg.NestedField{ID: 1, Name: "l", Type: iceberg.PrimitiveTypes.Int64},
		iceberg.NestedField{ID: 2, Name: "d", Type: iceberg.PrimitiveTypes.Float64},
		iceberg.NestedField{ID: 3, Name: "dec", Type: iceberg.MustDecimalTypeOf(18, 2)},
		iceberg.NestedField{ID: 4, Name: "day", Type: iceberg.PrimitiveTypes.Date},
		iceberg.NestedField{ID: 5, Name: "tags", Type: &iceberg.ListType{ElementID: 7, Element: iceberg.PrimitiveTypes.String}},
		iceberg.NestedField{ID: 6, Name: "s", Type: &iceberg.StructType{FieldList: []iceberg.NestedField{{ID: 8, Name: "x", Type: iceberg.PrimitiveTypes.Int32}}}},
	)
	e.createTable("types", 2, sc, nil)
	fields := []arrow.Field{
		{Name: "l", Type: arrow.PrimitiveTypes.Int32, Nullable: true},
		{Name: "d", Type: arrow.PrimitiveTypes.Float32, Nullable: true},
		{Name: "dec", Type: &arrow.Decimal128Type{Precision: 9, Scale: 2}, Nullable: true},
		{Name: "day", Type: arrow.FixedWidthTypes.Date32, Nullable: true},
		{Name: "tags", Type: arrow.ListOfField(arrow.Field{Name: "element", Type: arrow.BinaryTypes.String, Nullable: true}), Nullable: true},
		{Name: "s", Type: arrow.StructOf(arrow.Field{Name: "x", Type: arrow.PrimitiveTypes.Int32, Nullable: true}), Nullable: true},
	}
	e.putLanding("t/ok.parquet", pqWriteAny(t, fields))
	bad := slices.Clone(fields)
	bad[2] = arrow.Field{Name: "dec", Type: &arrow.Decimal128Type{Precision: 9, Scale: 3}, Nullable: true}
	bad[1] = arrow.Field{Name: "d", Type: arrow.PrimitiveTypes.Int64, Nullable: true}
	e.putLanding("t/bad.parquet", pqWriteAny(t, bad))
	res := e.importCheck("alice", "types", "t/ok.parquet", "t/bad.parquet")
	if !res.Files[0].OK {
		t.Fatalf("promotions refused: %s", problemsOf(res.Files[0]))
	}
	p := problemsOf(res.Files[1])
	if res.Files[1].OK || !strings.Contains(p, "dec: is FIXED_LEN_BYTE_ARRAY(4) DECIMAL(9, 3) in the file, which a decimal(18, 2) column") || !strings.Contains(p, "d: is INT64") {
		t.Fatalf("bad types: %s", p)
	}
	r := e.importRun("alice", "types", res.SchemaID, uuid.NewString(), "t/ok.parquet")
	if r.status != 200 || r.result.Rows != 2 {
		t.Fatalf("import: %s", r)
	}
	e.checkCommits("types")
}

// pqWriteAny writes two rows of nulls and simple values for any fields.
func pqWriteAny(t *testing.T, fields []arrow.Field) []byte {
	t.Helper()
	sc := arrow.NewSchema(fields, nil)
	var buf bytes.Buffer
	w, err := pqarrow.NewFileWriter(sc, &buf, parquet.NewWriterProperties(), pqarrow.DefaultWriterProps())
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := array.RecordFromJSON(memory.DefaultAllocator, sc, strings.NewReader(`[{"l": 1}, {}]`))
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Release()
	if err := w.Write(rec); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// ---------------------------------------------------------------- partitions

func TestImportPartitioned(t *testing.T) {
	e := newEnv(t)
	e.createTable("parts", 2, testSchema(), []map[string]any{
		{"source-id": 5, "field-id": 1000, "name": "region", "transform": "identity"},
		{"source-id": 4, "field-id": 1001, "name": "ts_month", "transform": "month"},
	})
	f := orderFields(false)
	e.putLanding("p/eu-march.parquet", pqWrite(t, f, orderRows(1, 10, 3, "eu")))
	e.putLanding("p/null-region.parquet", pqWrite(t, f, orderRows(11, 10, 4, nil)))
	twoMonths := append(orderRows(21, 5, 3, "us"), orderRows(26, 5, 4, "us")...)
	e.putLanding("p/two-months.parquet", pqWrite(t, f, twoMonths))
	someNull := append(orderRows(31, 5, 3, "us"), orderRows(36, 5, 3, nil)...)
	e.putLanding("p/some-null.parquet", pqWrite(t, f, someNull))

	res := e.importCheck("alice", "parts", "p/eu-march.parquet", "p/null-region.parquet", "p/two-months.parquet", "p/some-null.parquet")
	if !res.Partitioned {
		t.Fatal("not partitioned")
	}
	str := func(m map[string]*string) string {
		var out []string
		for _, k := range []string{"region", "ts_month"} {
			v := "null"
			if m[k] != nil {
				v = *m[k]
			}
			out = append(out, k+"="+v)
		}
		return strings.Join(out, ",")
	}
	if f := res.Files[0]; !f.OK || str(f.Partition) != "region=eu,ts_month=2026-03" {
		t.Errorf("one partition: %+v %s", f, problemsOf(f))
	}
	if f := res.Files[1]; !f.OK || str(f.Partition) != "region=null,ts_month=2026-04" {
		t.Errorf("null partition: %s %s", str(f.Partition), problemsOf(f))
	}
	if f := res.Files[2]; f.OK || !strings.Contains(problemsOf(f), "more than one value for partition field: ts_month") {
		t.Errorf("two months: %s", problemsOf(f))
	}
	if f := res.Files[3]; f.OK || !strings.Contains(problemsOf(f), `column "region" holds both nulls and values`) {
		t.Errorf("some nulls: %s", problemsOf(f))
	}
	r := e.importRun("alice", "parts", res.SchemaID, uuid.NewString(), "p/eu-march.parquet", "p/null-region.parquet")
	if r.status != 200 || r.result.Rows != 20 {
		t.Fatalf("import: %s", r)
	}
	parts := map[string]bool{}
	for _, df := range e.files("parts") {
		parts[fmt.Sprint(df.Partition()[1000], "/", df.Partition()[1001])] = true
	}
	if !parts["eu/674"] || !parts["<nil>/675"] {
		t.Fatalf("partitions: %v", parts)
	}
	// A filtered scan prunes by the imported partitions.
	tbl := e.table("parts")
	at, err := tbl.Scan(table.WithRowFilter(iceberg.EqualTo(iceberg.Reference("region"), "eu"))).ToArrowTable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer at.Release()
	if at.NumRows() != 10 {
		t.Errorf("filtered scan: %d rows", at.NumRows())
	}
}

func TestImportBucketPartition(t *testing.T) {
	e := newEnv(t)
	e.createTable("bk", 2, testSchema(), []map[string]any{
		{"source-id": 5, "field-id": 1000, "name": "region_bucket", "transform": "bucket[4]"},
	})
	f := orderFields(false)
	e.putLanding("b/one.parquet", pqWrite(t, f, orderRows(1, 10, 3, "eu")))
	e.putLanding("b/two.parquet", pqWrite(t, f, append(orderRows(11, 5, 3, "eu"), orderRows(16, 5, 3, "us")...)))
	res := e.importCheck("alice", "bk", "b/one.parquet", "b/two.parquet")
	if !res.Files[0].OK || res.Files[0].Partition["region_bucket"] == nil {
		t.Fatalf("one value: %+v %s", res.Files[0], problemsOf(res.Files[0]))
	}
	// bucket(4) of "eu" per the spec's Murmur3 hash.
	want := (int(iceberg.BucketTransform{NumBuckets: 4}.Apply(iceberg.Optional[iceberg.Literal]{Valid: true, Val: iceberg.NewLiteral("eu")}).Val.Any().(int32)))
	if *res.Files[0].Partition["region_bucket"] != strconv.Itoa(want) {
		t.Errorf("bucket: %s, want %d", *res.Files[0].Partition["region_bucket"], want)
	}
	if res.Files[1].OK || !strings.Contains(problemsOf(res.Files[1]), "several \"region_bucket\" buckets") {
		t.Fatalf("two values: %s", problemsOf(res.Files[1]))
	}
	r := e.importRun("alice", "bk", res.SchemaID, uuid.NewString(), "b/one.parquet")
	if r.status != 200 {
		t.Fatalf("import: %s", r)
	}
	if dfs := e.files("bk"); len(dfs) != 1 || dfs[0].Partition()[1000] != int32(want) {
		t.Fatalf("entry partition: %v", dfs[0].Partition())
	}
}

// ---------------------------------------------------------------- failures

func TestImportConflictRetryV3(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 3, testSchema(), nil)
	e.putLanding("a.parquet", pqWrite(t, orderFields(false), orderRows(1, 30, 3, "eu")))
	var calls atomic.Int64
	e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
		if calls.Add(1) == 1 {
			if rb := e.load("bob", "imp", planFor(0, source.CSV), []byte(csvRows(5000, 70, 1))); rb.status != 200 {
				t.Errorf("concurrent load: %s", rb)
			}
		}
		forward(w, r)
	})
	r := e.importRun("alice", "imp", 0, uuid.NewString(), "a.parquet")
	if r.status != 200 {
		t.Fatalf("import: %s", r)
	}
	md := e.metadata("imp")
	snaps := md["snapshots"].([]any)
	if len(snaps) != 2 || calls.Load() != 3 {
		t.Fatalf("snapshots %d, commits %d", len(snaps), calls.Load())
	}
	if fmt.Sprint(snaps[1].(map[string]any)["first-row-id"]) != "70" || fmt.Sprint(md["next-row-id"]) != "100" {
		t.Fatalf("row lineage after a retry: %v / %v", snaps[1].(map[string]any)["first-row-id"], md["next-row-id"])
	}
	// The retried commit still sets the name mapping and passes validation.
	if !slices.Contains(lastCommit(t, e).actions(), "set-properties") {
		t.Errorf("retried commit: %v", lastCommit(t, e).actions())
	}
	e.checkCommits("imp")
	if e.objs.CopyCount() != 1 {
		t.Errorf("a retry copied again: %d", e.objs.CopyCount())
	}
}

// A rejected commit removes the copies (when the user may delete); the
// originals stay. Without delete permission the copies are reported.
func TestImportCleanup(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	e.putLanding("a.parquet", pqWrite(t, orderFields(false), orderRows(1, 5, 3, "eu")))
	e.putLanding("b.parquet", pqWrite(t, orderFields(false), orderRows(6, 5, 3, "eu")))
	e.setHook(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter, *http.Request)) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":{"message":"The request contains invalid arguments","type":"BadRequestException","code":400}}`)
	})
	r := e.importRun("alice", "imp", 0, uuid.NewString(), "a.parquet", "b.parquet")
	if r.status != 502 || !strings.Contains(r.err.Error.Message, "invalid arguments") || strings.Contains(r.err.Error.Message, "could not be removed") {
		t.Fatalf("rejected commit: %s", r)
	}
	if keys := e.importKeys("imp"); len(keys) != 0 || e.objs.CopyCount() != 2 {
		t.Fatalf("copies left: %v", keys)
	}
	if len(e.objs.Keys(landing)) != 2 {
		t.Fatal("an original was removed")
	}
	r = e.importRun("dave", "imp", 0, uuid.NewString(), "a.parquet", "b.parquet")
	if r.status != 502 || !strings.Contains(r.err.Error.Message, "4 file(s) already written (copies and metadata) could not be removed") {
		t.Fatalf("rejected commit, no delete permission: %s", r)
	}
	if keys := e.importKeys("imp"); len(keys) != 2 {
		t.Fatalf("copies: %v", keys)
	}
	if last := e.audits[len(e.audits)-1]; last.Operation != "ImportParquetFiles" || last.Outcome != "failure" {
		t.Errorf("audit: %+v", last)
	}
}

// A commit answered with a 500 that did land is found by its load id.
func TestImportCommit500ButCommitted(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	e.putLanding("a.parquet", pqWrite(t, orderFields(false), orderRows(1, 5, 3, "eu")))
	e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
		forward(httptest.NewRecorder(), r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(500)
		_, _ = io.WriteString(w, `{"error":{"message":"Unable to commit to table","type":"CommitFailedException","code":500}}`)
	})
	r := e.importRun("alice", "imp", 0, uuid.NewString(), "a.parquet")
	if r.status != 200 || r.result.Rows != 5 || len(e.snapshots("imp")) != 1 || len(e.importKeys("imp")) != 1 {
		t.Fatalf("500 but committed: %s", r)
	}
}

func TestImportAccessDenied(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	e.putLanding("a.parquet", pqWrite(t, orderFields(false), orderRows(1, 5, 3, "eu")))
	// carol may read but not PUT: the copy is refused and named.
	r := e.importRun("carol", "imp", 0, uuid.NewString(), "a.parquet")
	if r.status != 403 || r.header.Get("X-Aistor-Operation") != "CopyObject" || !strings.Contains(r.err.Error.Message, "copying a Parquet file into the table") {
		t.Fatalf("copy denied: %s %v", r, r.header)
	}
	if last := e.audits[len(e.audits)-1]; last.Outcome != "denied" {
		t.Errorf("audit: %+v", last)
	}
	// Without read access to the source, the check says so per file, and
	// the import fails with the operation that was refused.
	e.fake.SetAllowed("carol", []string{"GET /*", "POST /*", "GET s3://shop/*", "PUT s3://shop/*"})
	res := e.importCheck("carol", "imp", "a.parquet")
	if res.OK || !strings.Contains(problemsOf(res.Files[0]), "AIStor refused reading the object (needs s3:GetObject)") {
		t.Fatalf("check without read access: %s", problemsOf(res.Files[0]))
	}
	r = e.importRun("carol", "imp", 0, uuid.NewString(), "a.parquet")
	if r.status != 403 || r.header.Get("X-Aistor-Operation") != "GetSourceObject" {
		t.Fatalf("import without read access: %s", r)
	}
	if e.objs.CopyCount() != 0 {
		t.Fatal("copied")
	}
}

func TestImportSchemaChanged(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	e.putLanding("a.parquet", pqWrite(t, orderFields(false), orderRows(1, 5, 3, "eu")))
	r := e.importRun("alice", "imp", 7, uuid.NewString(), "a.parquet")
	if r.status != 409 || r.err.Error.Type != "SchemaChanged" {
		t.Fatalf("schema changed: %s", r)
	}
}

// Files from inside the table's own location are refused (they may be
// the table's data files already).
func TestImportFromTableLocation(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	e.objs.Put("shop", "sales/imp/data/x.parquet", pqWrite(t, orderFields(false), orderRows(1, 5, 3, "eu")))
	var res ImportCheckResponse
	status, _, _ := e.importDo("alice", http.MethodPost, "imp/import/check", ImportRequest{Bucket: "shop", Keys: []string{"sales/imp/data/x.parquet"}}, &res)
	if status != 200 || res.OK || !strings.Contains(problemsOf(res.Files[0]), "inside this table's location") {
		t.Fatalf("own location: %d %+v", status, res)
	}
}

// The source changing between the check and the copy is noticed (the copy
// is conditional on the ETag that was checked).
func TestImportCopyIfMatch(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	e.putLanding("a.parquet", []byte("old"))
	_, oio := e.tableIO("imp")
	err := oio.copyObject(context.Background(), landing, "a.parquet", `"0123"`, oio.location+"/data/import/x/a.parquet", 3)
	le, ok := err.(*loadError)
	if !ok || le.status != http.StatusConflict || le.typ != "SourceChanged" {
		t.Fatalf("stale etag: %v", err)
	}
	if e.objs.CopyCount() != 0 {
		t.Fatal("copied")
	}
	if err := oio.copyObject(context.Background(), landing, "a.parquet", "", "s3://other/x.parquet", 3); err == nil {
		t.Fatal("a copy outside the table location was sent")
	}
}

func TestImportBadRequests(t *testing.T) {
	e := newEnv(t)
	e.createTable("imp", 2, testSchema(), nil)
	id := 0
	many := make([]string, maxImportFiles+1)
	for i := range many {
		many[i] = fmt.Sprintf("f%d.parquet", i)
	}
	for name, req := range map[string]ImportRequest{
		"no keys":     {Bucket: landing},
		"bad bucket":  {Bucket: "x", Keys: []string{"a.parquet"}},
		"not parquet": {Bucket: landing, Keys: []string{"a.csv"}},
		"twice":       {Bucket: landing, Keys: []string{"a.parquet", "a.parquet"}},
		"dot segment": {Bucket: landing, Keys: []string{"a/../b.parquet"}},
		"too many":    {Bucket: landing, Keys: many},
		"no load id":  {Bucket: landing, Keys: []string{"a.parquet"}, SchemaID: &id},
		"no schema":   {Bucket: landing, Keys: []string{"a.parquet"}, LoadID: uuid.NewString()},
	} {
		var res Result
		if status, _, _ := e.importDo("alice", http.MethodPost, "imp/import", req, &res); status != 400 {
			t.Errorf("%s: %d", name, status)
		}
	}
	e.h.Config.Enabled = false
	var res Result
	if status, _, ie := e.importDo("alice", http.MethodPost, "imp/import", ImportRequest{}, &res); status != 404 || ie.Error.Type != "LoadDisabled" {
		t.Errorf("disabled: %d %+v", status, ie)
	}
}

func TestCopyNames(t *testing.T) {
	got := copyNames("s3://b/t/data", "L", []string{"x/a b.parquet", "y/a b.PARQUET", "z/ü.parquet", "..parquet"})
	want := []string{"s3://b/t/data/import/L/a_b.parquet", "s3://b/t/data/import/L/a_b-2.parquet", "s3://b/t/data/import/L/_.parquet", "s3://b/t/data/import/L/file.parquet"}
	if !slices.Equal(got, want) {
		t.Fatalf("names: %v", got)
	}
}
