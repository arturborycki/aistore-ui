package load

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"

	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// ---------------------------------------------------------------- helpers

func tparams(name string) *catalog.Params {
	return &catalog.Params{Warehouse: "shop", Namespace: []string{"sales"}, Name: name}
}

// table opens sales.<name> through the loader's own catalog adapter and
// object I/O, as alice.
func (e *env) table(name string) *table.Table {
	e.t.Helper()
	tbl, _ := e.tableIO(name)
	return tbl
}

func (e *env) tableIO(name string) (*table.Table, *objectIO) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(testUserHeader, "alice")
	t := &target{cluster: "dev", client: e.client, params: tparams(name)}
	oio := newObjectIO(e.client, e.h.sender(req, "dev"), "test", 0)
	tbl, err := e.h.catalogFor(req, t, oio, false).LoadTable(context.Background(), nil)
	if err != nil {
		e.t.Fatalf("load %s: %v", name, err)
	}
	return tbl, oio
}

// entryStatuses counts the current snapshot's manifest entries by content
// and status.
func (e *env) entryStatuses(name string) map[string]int {
	e.t.Helper()
	tbl, fs := e.tableIO(name)
	ctx := context.Background()
	manifests, err := tbl.CurrentSnapshot().Manifests(ctx, fs)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]int{}
	for _, m := range manifests {
		for en, err := range m.Entries(ctx, fs, false) {
			if err != nil {
				e.t.Fatal(err)
			}
			out[fmt.Sprintf("%v %s", en.DataFile().ContentType(), map[iceberg.ManifestEntryStatus]string{iceberg.EntryStatusADDED: "ADDED", iceberg.EntryStatusEXISTING: "EXISTING", iceberg.EntryStatusDELETED: "DELETED"}[en.Status()])]++
		}
	}
	return out
}

// scan reads the whole table back with iceberg-go's scanner.
func (e *env) scan(name string) arrow.Table {
	e.t.Helper()
	at, err := e.table(name).Scan().ToArrowTable(context.Background())
	if err != nil {
		e.t.Fatalf("scan %s: %v", name, err)
	}
	e.t.Cleanup(at.Release)
	return at
}

// column renders a column of a scanned table as strings, in row order.
func column(t *testing.T, at arrow.Table, name string) []string {
	t.Helper()
	idx := at.Schema().FieldIndices(name)
	if len(idx) != 1 {
		t.Fatalf("no column %q in %s", name, at.Schema())
	}
	var out []string
	for _, c := range at.Column(idx[0]).Data().Chunks() {
		for i := 0; i < c.Len(); i++ {
			out = append(out, c.ValueStr(i))
		}
	}
	return out
}

func sortedInts(t *testing.T, vals []string) []string {
	t.Helper()
	out := slices.Clone(vals)
	slices.SortFunc(out, func(a, b string) int {
		var x, y int
		fmt.Sscan(a, &x)
		fmt.Sscan(b, &y)
		return x - y
	})
	return out
}

// checkCommits checks every commit the loads sent against the proxy's
// validation; staged-create commits against the staged-create rules.
func (e *env) checkCommits(name string) {
	e.t.Helper()
	for _, b := range e.commitBodies() {
		if !strings.Contains(b, `"name":"`+name+`"`) {
			continue
		}
		var err error
		if strings.Contains(b, `"assert-create"`) {
			md := e.metadata(name)
			props := map[string]string{}
			for k, v := range md["properties"].(map[string]any) {
				props[k] = fmt.Sprint(v)
			}
			err = catalog.ValidateStagedCreateCommit(tparams(name), []byte(b), catalog.StagedTable{UUID: md["table-uuid"].(string), Location: md["location"].(string), Properties: props})
		} else {
			err = catalog.ValidateTableCommit(tparams(name), []byte(b))
		}
		if err != nil {
			e.t.Errorf("commit body fails validation: %v\n%s", err, b)
		}
	}
}

type commitBody struct {
	Requirements []map[string]any `json:"requirements"`
	Updates      []map[string]any `json:"updates"`
}

func decodeCommit(t *testing.T, raw string) commitBody {
	t.Helper()
	var c commitBody
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&c); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c commitBody) actions() []string {
	var out []string
	for _, u := range c.Updates {
		out = append(out, fmt.Sprint(u["action"]))
	}
	return out
}

func (c commitBody) requirement(typ string) map[string]any {
	for _, r := range c.Requirements {
		if r["type"] == typ {
			return r
		}
	}
	return nil
}

func lastCommit(t *testing.T, e *env) commitBody {
	t.Helper()
	bodies := e.commitBodies()
	if len(bodies) == 0 {
		t.Fatal("no commit")
	}
	return decodeCommit(t, bodies[len(bodies)-1])
}

func replacePlan(name string) Plan {
	p := planFor(0, source.CSV)
	p.Mode, p.ConfirmTable = ModeReplace, name
	return p
}

// ---------------------------------------------------------------- replace

func TestReplace(t *testing.T) {
	for _, fv := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", fv), func(t *testing.T) {
			e := newEnv(t)
			e.createTable("orders", fv, testSchema(), nil)
			for i, n := range []int{1000, 300} {
				if r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(i*10000, n, 3))); r.status != 200 {
					t.Fatalf("append %d: %s", i, r)
				}
			}
			prev := e.metadata("orders")["current-snapshot-id"]
			plan := replacePlan("orders")
			r := e.load("alice", "orders", plan, []byte(csvRows(50000, 50, 1)))
			if r.status != 200 {
				t.Fatalf("replace: %s", r)
			}
			if !r.result.Replaced || r.result.RemovedRows != 1300 || r.result.RemovedFiles != 2 || r.result.Rows != 50 || r.result.DataFiles != 1 {
				t.Fatalf("result: %s", r)
			}
			if len(r.result.Warnings) != 1 || !strings.Contains(r.result.Warnings[0].Message, "snapshot expiry") {
				t.Errorf("warnings: %+v", r.result.Warnings)
			}
			md := e.metadata("orders")
			snaps := md["snapshots"].([]any)
			if len(snaps) != 3 {
				t.Fatalf("snapshots: %d", len(snaps))
			}
			sum := summary(snaps[2])
			want := map[string]string{"operation": "overwrite", "deleted-data-files": "2", "deleted-records": "1300",
				"added-data-files": "1", "added-records": "50", "total-records": "50", "total-data-files": "1",
				"total-delete-files": "0", "aistor-ui.load-id": plan.LoadID}
			for k, v := range want {
				if fmt.Sprint(sum[k]) != v {
					t.Errorf("summary %s = %v, want %s (%v)", k, sum[k], v, sum)
				}
			}
			// The removed files are recorded as DELETED entries.
			if st := e.entryStatuses("orders"); st["Data DELETED"] != 2 || st["Data ADDED"] != 1 || len(st) != 2 {
				t.Errorf("manifest entries: %v", st)
			}
			// Old rows are gone; the new ones are there.
			at := e.scan("orders")
			ids := sortedInts(t, column(t, at, "id"))
			if len(ids) != 50 || ids[0] != "50000" || ids[49] != "50049" {
				t.Fatalf("rows after replace: %d %v", len(ids), ids)
			}
			// One commit, guarded by the previous head of main.
			c := lastCommit(t, e)
			if req := c.requirement("assert-ref-snapshot-id"); req == nil || req["ref"] != "main" || fmt.Sprint(req["snapshot-id"]) != fmt.Sprint(prev) {
				t.Errorf("requirements: %v (previous head %v)", c.Requirements, prev)
			}
			if !slices.Equal(c.actions(), []string{"add-snapshot", "set-snapshot-ref"}) {
				t.Errorf("updates: %v", c.actions())
			}
			e.checkCommits("orders")
			if fv == 3 {
				// Row lineage: the new file's rows get ids from next-row-id.
				if fmt.Sprint(snaps[2].(map[string]any)["first-row-id"]) != "1300" || fmt.Sprint(md["next-row-id"]) != "1350" {
					t.Errorf("row lineage: first-row-id %v, next-row-id %v", snaps[2].(map[string]any)["first-row-id"], md["next-row-id"])
				}
			}
			a := e.audits[len(e.audits)-1]
			if a.Operation != "LoadTableData" || a.Params["mode"] != "replace" || a.Params["removedRows"] != "1300" {
				t.Errorf("audit: %+v", a)
			}
			// A retry of the same load is answered from the snapshot.
			r2 := e.load("alice", "orders", plan, []byte(csvRows(50000, 50, 1)))
			if r2.status != 200 || !r2.result.Replayed || !r2.result.Replaced || r2.result.RemovedRows != 1300 || r2.result.RemovedFiles != 2 {
				t.Fatalf("replay: %s", r2)
			}
		})
	}
}

// TestReplaceEmptyTable: nothing to remove, so the commit is an append.
func TestReplaceEmptyTable(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 3, testSchema(), nil)
	r := e.load("alice", "orders", replacePlan("orders"), []byte(csvRows(0, 20, 1)))
	if r.status != 200 || !r.result.Replaced || r.result.RemovedRows != 0 || r.result.RemovedFiles != 0 || len(r.result.Warnings) != 0 {
		t.Fatalf("replace empty: %s", r)
	}
	if sum := summary(e.snapshots("orders")[0]); sum["operation"] != "append" || sum["total-records"] != "20" {
		t.Fatalf("summary: %v", sum)
	}
	e.checkCommits("orders")
}

func TestReplaceNeedsConfirmation(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	if r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 20, 1))); r.status != 200 {
		t.Fatalf("append: %s", r)
	}
	for _, p := range []Plan{replacePlan(""), replacePlan("Orders"), replacePlan("other"), {Mode: "overwrite"}} {
		plan := planFor(0, source.CSV)
		plan.Mode, plan.ConfirmTable = p.Mode, p.ConfirmTable
		r := e.load("alice", "orders", plan, []byte(csvRows(100, 5, 1)))
		if r.status != 400 || r.errBody.Error.Type != "BadRequest" {
			t.Errorf("mode %q confirm %q: %s", p.Mode, p.ConfirmTable, r)
		}
	}
	if n := len(e.snapshots("orders")); n != 1 {
		t.Fatalf("snapshots: %d", n)
	}
}

// TestReplaceConcurrentAppend: bob appends between alice's read and her
// replace commit. The commit fails on assert-ref-snapshot-id, the removal
// is planned again from the new head, so bob's rows are replaced too (and
// recorded as deleted), never silently kept or lost.
func TestReplaceConcurrentAppend(t *testing.T) {
	for _, fv := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", fv), func(t *testing.T) {
			e := newEnv(t)
			e.createTable("orders", fv, testSchema(), nil)
			if r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 100, 1))); r.status != 200 {
				t.Fatalf("append: %s", r)
			}
			var calls atomic.Int64
			e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
				if calls.Add(1) == 1 {
					if rb := e.load("bob", "orders", planFor(0, source.CSV), []byte(csvRows(5000, 70, 1))); rb.status != 200 {
						t.Errorf("concurrent load: %s", rb)
					}
				}
				forward(w, r)
			})
			r := e.load("alice", "orders", replacePlan("orders"), []byte(csvRows(9000, 30, 1)))
			if r.status != 200 {
				t.Fatalf("replace: %s", r)
			}
			if calls.Load() != 3 || r.result.RemovedRows != 170 || r.result.RemovedFiles != 2 {
				t.Fatalf("commits %d, result %s", calls.Load(), r)
			}
			md := e.metadata("orders")
			snaps := md["snapshots"].([]any)
			sum := summary(snaps[len(snaps)-1])
			if sum["deleted-records"] != "170" || sum["total-records"] != "30" || sum["deleted-data-files"] != "2" {
				t.Fatalf("summary: %v", sum)
			}
			if ids := column(t, e.scan("orders"), "id"); len(ids) != 30 {
				t.Fatalf("rows: %d", len(ids))
			}
			if fv == 3 && (fmt.Sprint(snaps[len(snaps)-1].(map[string]any)["first-row-id"]) != "170" || fmt.Sprint(md["next-row-id"]) != "200") {
				t.Fatalf("row lineage after retry: %v %v", snaps[len(snaps)-1].(map[string]any)["first-row-id"], md["next-row-id"])
			}
			e.checkCommits("orders")
		})
	}
}

// TestReplaceRemovesDeleteFiles: a merge-on-read delete left a delete file;
// the replace removes it with the data files.
func TestReplaceRemovesDeleteFiles(t *testing.T) {
	for _, fv := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", fv), func(t *testing.T) {
			e := newEnv(t)
			body := map[string]any{"name": "orders", "schema": testSchema(), "properties": map[string]string{
				"format-version": fmt.Sprint(fv), "write.delete.mode": "merge-on-read"}}
			if status, out := e.catalogDo(http.MethodPost, body, "shop", "namespaces", "sales", "tables"); status != 200 {
				t.Fatalf("create: %d %v", status, out)
			}
			if r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 100, 1))); r.status != 200 {
				t.Fatalf("append: %s", r)
			}
			txn := e.table("orders").NewTransaction()
			if err := txn.Delete(context.Background(), iceberg.EqualTo(iceberg.Reference("id"), int64(7)), nil); err != nil {
				t.Fatal(err)
			}
			if _, err := txn.Commit(context.Background()); err != nil {
				t.Fatal(err)
			}
			snaps := e.snapshots("orders")
			if sum := summary(snaps[len(snaps)-1]); sum["total-delete-files"] != "1" {
				t.Fatalf("delete snapshot: %v", sum)
			}
			if ids := column(t, e.scan("orders"), "id"); len(ids) != 99 {
				t.Fatalf("rows after delete: %d", len(ids))
			}
			r := e.load("alice", "orders", replacePlan("orders"), []byte(csvRows(500, 10, 1)))
			if r.status != 200 || r.result.RemovedFiles != 2 || r.result.RemovedRows != 100 {
				t.Fatalf("replace: %s", r)
			}
			snaps = e.snapshots("orders")
			sum := summary(snaps[len(snaps)-1])
			if sum["removed-delete-files"] != "1" || sum["total-delete-files"] != "0" || sum["total-records"] != "10" || sum["deleted-data-files"] != "1" {
				t.Fatalf("summary: %v", sum)
			}
			if st := e.entryStatuses("orders"); st["Data DELETED"] != 1 || st["Data ADDED"] != 1 || st["Positional_Deletes DELETED"] != 1 || len(st) != 3 {
				t.Errorf("manifest entries: %v", st)
			}
			if ids := sortedInts(t, column(t, e.scan("orders"), "id")); len(ids) != 10 || ids[0] != "500" {
				t.Fatalf("rows after replace: %v", ids)
			}
			e.checkCommits("orders")
		})
	}
}

// ---------------------------------------------------------------- add columns

func fileSchemaJSON(t *testing.T, extra ...iceberg.NestedField) json.RawMessage {
	t.Helper()
	fields := testSchema().Fields()
	for i, f := range extra {
		f.ID = 100 + i
		fields = append(fields, f)
	}
	raw, err := json.Marshal(iceberg.NewSchema(0, fields...))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAddColumns(t *testing.T) {
	for _, fv := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", fv), func(t *testing.T) {
			e := newEnv(t)
			e.createTable("orders", fv, testSchema(), nil)
			if r := e.load("alice", "orders", planFor(0, source.CSV), []byte(csvRows(0, 10, 1))); r.status != 200 {
				t.Fatalf("append: %s", r)
			}
			plan := planFor(0, source.CSV)
			plan.FileSchema = fileSchemaJSON(t, iceberg.NestedField{Name: "channel", Type: iceberg.PrimitiveTypes.String})
			plan.AddColumns = []AddColumn{{File: "channel", Name: "channel", Type: json.RawMessage(`"string"`), Doc: "sales channel"}}
			data := strings.ReplaceAll(csvRows(100, 20, 1), "\n", ",web\n")
			data = strings.Replace(data, "region,web", "region,channel", 1)
			r := e.load("alice", "orders", plan, []byte(data))
			if r.status != 200 || !slices.Equal(r.result.AddedColumns, []string{"channel"}) || r.result.Rows != 20 {
				t.Fatalf("load: %s", r)
			}
			md := e.metadata("orders")
			if fmt.Sprint(md["current-schema-id"]) != "1" || fmt.Sprint(md["last-column-id"]) != "6" {
				t.Fatalf("schema id %v, last column id %v", md["current-schema-id"], md["last-column-id"])
			}
			schemas := md["schemas"].([]any)
			fields := schemas[1].(map[string]any)["fields"].([]any)
			last := fields[len(fields)-1].(map[string]any)
			if last["name"] != "channel" || fmt.Sprint(last["id"]) != "6" || last["required"] != false || last["type"] != "string" || last["doc"] != "sales channel" {
				t.Fatalf("new column: %v", last)
			}
			snaps := md["snapshots"].([]any)
			if fmt.Sprint(snaps[1].(map[string]any)["schema-id"]) != "1" {
				t.Errorf("snapshot schema id: %v", snaps[1].(map[string]any)["schema-id"])
			}
			// One commit: schema change and snapshot, with the guards.
			c := lastCommit(t, e)
			if !slices.Equal(c.actions(), []string{"add-schema", "set-current-schema", "add-snapshot", "set-snapshot-ref"}) {
				t.Errorf("updates: %v", c.actions())
			}
			if req := c.requirement("assert-current-schema-id"); req == nil || fmt.Sprint(req["current-schema-id"]) != "0" {
				t.Errorf("assert-current-schema-id: %v", c.Requirements)
			}
			if req := c.requirement("assert-last-assigned-field-id"); req == nil || fmt.Sprint(req["last-assigned-field-id"]) != "5" {
				t.Errorf("assert-last-assigned-field-id: %v", c.Requirements)
			}
			if req := c.requirement("assert-ref-snapshot-id"); req == nil {
				t.Errorf("assert-ref-snapshot-id: %v", c.Requirements)
			}
			e.checkCommits("orders")
			// Old rows read the new column as null, new rows have it.
			at := e.scan("orders")
			ids, ch := column(t, at, "id"), column(t, at, "channel")
			var web, nulls int
			for i := range ids {
				switch ch[i] {
				case "web":
					web++
				case "(null)":
					nulls++
				}
			}
			if len(ids) != 30 || web != 20 || nulls != 10 {
				t.Fatalf("read back: %d rows, %d web, %d null: %v", len(ids), web, nulls, ch)
			}
			if a := e.audits[len(e.audits)-1]; a.Params["addedColumns"] != "channel" {
				t.Errorf("audit: %+v", a)
			}
		})
	}
}

// TestAddColumnsNested adds a struct and a list column: the new columns get
// ids from last-column-id + 1, nested ids included, whatever ids the
// request carried.
func TestAddColumnsNested(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 3, testSchema(), nil)
	addrType := `{"type":"struct","fields":[{"id":1,"name":"city","type":"string","required":false},{"id":2,"name":"zip","type":"int","required":false}]}`
	tagsType := `{"type":"list","element-id":3,"element":"long","element-required":false}`
	plan := planFor(0, source.CSV)
	var addr, tags iceberg.NestedField
	// The file schema has its own ids; the request's types carry the
	// schema editor's, which the table does not keep.
	fileAddr := strings.NewReplacer(`"id":1,`, `"id":201,`, `"id":2,`, `"id":202,`).Replace(addrType)
	fileTags := strings.Replace(tagsType, `"element-id":3`, `"element-id":203`, 1)
	if err := json.Unmarshal([]byte(`{"id":1,"name":"address","required":false,"type":`+fileAddr+`}`), &addr); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"id":1,"name":"tags","required":false,"type":`+fileTags+`}`), &tags); err != nil {
		t.Fatal(err)
	}
	plan.FileSchema = fileSchemaJSON(t, addr, tags)
	plan.AddColumns = []AddColumn{
		{File: "address", Name: "address", Type: json.RawMessage(addrType)},
		{File: "tags", Name: "tags", Type: json.RawMessage(tagsType)},
	}
	var target *iceberg.Schema
	e.h.Source.Open = batches(func(_ context.Context, sc *arrow.Schema, i int) (arrow.RecordBatch, error) {
		if i > 0 {
			return nil, nil
		}
		rec, _, err := array.RecordFromJSON(memory.DefaultAllocator, sc, strings.NewReader(
			`[{"id":1,"name":"a","address":{"city":"Oslo","zip":150},"tags":[1,2]},{"id":2,"name":"b","address":null,"tags":[]}]`))
		return rec, err
	})
	open := e.h.Source.Open
	e.h.Source.Open = func(ctx context.Context, o source.Options, in source.Input, tgt *iceberg.Schema, m []source.ColumnMapping, mem memory.Allocator, l source.Limits, n int) (array.RecordReader, error) {
		target = tgt
		if !slices.Contains(m, source.ColumnMapping{Table: "address", File: "address"}) || !slices.Contains(m, source.ColumnMapping{Table: "tags", File: "tags"}) {
			return nil, fmt.Errorf("mapping lacks the new columns: %v", m)
		}
		return open(ctx, o, in, tgt, m, mem, l, n)
	}
	r := e.load("alice", "orders", plan, []byte("x"))
	if r.status != 200 || !slices.Equal(r.result.AddedColumns, []string{"address", "tags"}) {
		t.Fatalf("load: %s", r)
	}
	// Written with the evolved schema.
	want := map[string]int{"address": 6, "address.city": 7, "address.zip": 8, "tags": 9, "tags.element": 10}
	for name, id := range want {
		f, ok := target.FindFieldByName(name)
		if !ok || f.ID != id {
			t.Errorf("write schema: %s = %v (%v)", name, f.ID, ok)
		}
	}
	md := e.metadata("orders")
	if fmt.Sprint(md["last-column-id"]) != "10" {
		t.Fatalf("last-column-id %v", md["last-column-id"])
	}
	cur := e.table("orders").Metadata().CurrentSchema()
	for name, id := range want {
		if f, ok := cur.FindFieldByName(name); !ok || f.ID != id || (strings.Count(name, ".") == 0 && f.Required) {
			t.Errorf("table schema: %s = %+v", name, f)
		}
	}
	at := e.scan("orders")
	if got := column(t, at, "address"); len(got) != 2 || !strings.Contains(got[0]+got[1], "Oslo") {
		t.Errorf("address read back: %v", got)
	}
	if got := column(t, at, "tags"); len(got) != 2 || !strings.Contains(got[0]+got[1], "[1,2]") {
		t.Errorf("tags read back: %v", got)
	}
	e.checkCommits("orders")
}

func TestAddColumnsValidation(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	fs := fileSchemaJSON(t, iceberg.NestedField{Name: "channel", Type: iceberg.PrimitiveTypes.String}, iceberg.NestedField{Name: "NAME2", Type: iceberg.PrimitiveTypes.String})
	cases := []struct {
		what   string
		cols   []AddColumn
		fs     json.RawMessage
		status int
		msg    string
	}{
		{"existing column, other case", []AddColumn{{File: "channel", Name: "NAME", Type: json.RawMessage(`"string"`)}}, fs, 400, "already has a column \"name\""},
		{"dot in the name", []AddColumn{{File: "channel", Name: "a.b", Type: json.RawMessage(`"string"`)}}, fs, 400, "not a valid column name"},
		{"starts with a digit", []AddColumn{{File: "channel", Name: "1c", Type: json.RawMessage(`"string"`)}}, fs, 400, "not a valid column name"},
		{"space in the name", []AddColumn{{File: "channel", Name: "a b", Type: json.RawMessage(`"string"`)}}, fs, 400, "not a valid column name"},
		{"empty name", []AddColumn{{File: "channel", Name: "", Type: json.RawMessage(`"string"`)}}, fs, 400, "needs a name"},
		{"added twice", []AddColumn{{File: "channel", Name: "c", Type: json.RawMessage(`"string"`)}, {File: "NAME2", Name: "C", Type: json.RawMessage(`"string"`)}}, fs, 400, "added twice"},
		{"file column already mapped", []AddColumn{{File: "amount", Name: "amount2", Type: json.RawMessage(`"double"`)}}, fs, 400, "already feeds"},
		{"no file column", []AddColumn{{File: "missing", Name: "c", Type: json.RawMessage(`"string"`)}}, fs, 422, "no column \"missing\""},
		{"no file column given", []AddColumn{{Name: "c", Type: json.RawMessage(`"string"`)}}, fs, 400, "needs a file column"},
		{"default value", []AddColumn{{File: "channel", Name: "c", Type: json.RawMessage(`{"type":"struct","fields":[{"id":1,"name":"x","type":"int","required":false,"write-default":5}]}`)}}, fs, 400, "default"},
		{"bad type", []AddColumn{{File: "channel", Name: "c", Type: json.RawMessage(`"varchar"`)}}, fs, 400, "invalid type"},
		{"no type", []AddColumn{{File: "channel", Name: "c"}}, fs, 400, "type is required"},
		{"v3 type on v2", []AddColumn{{File: "channel", Name: "c", Type: json.RawMessage(`"timestamp_ns"`)}}, fs, 422, "format version 3"},
		{"unknown type", []AddColumn{{File: "channel", Name: "c", Type: json.RawMessage(`"unknown"`)}}, fs, 422, "cannot be loaded"},
		{"no file schema", []AddColumn{{File: "channel", Name: "c", Type: json.RawMessage(`"string"`)}}, nil, 400, "fileSchema"},
	}
	for _, c := range cases {
		plan := planFor(0, source.CSV)
		plan.AddColumns, plan.FileSchema = c.cols, c.fs
		r := e.load("alice", "orders", plan, []byte(csvRows(0, 5, 1)))
		if r.status != c.status || !strings.Contains(r.errBody.Error.Message, c.msg) {
			t.Errorf("%s: %s", c.what, r)
		}
		if c.msg != "invalid type" && c.msg != "type is required" && c.msg != "fileSchema" && len(r.errBody.Error.Details) == 0 {
			t.Errorf("%s: no details", c.what)
		}
	}
	if n := len(e.snapshots("orders")); n != 0 {
		t.Fatalf("snapshots: %d", n)
	}
	if fmt.Sprint(e.metadata("orders")["current-schema-id"]) != "0" {
		t.Fatal("schema changed")
	}
	if keys := e.dataKeys("orders"); len(keys) != 0 {
		t.Fatalf("objects: %v", keys)
	}
}

// TestAddColumnsSchemaChanged: the table's columns change while the file is
// loading. The data files carry the field ids planned before, so the load
// must fail rather than commit them under other ids.
func TestAddColumnsSchemaChanged(t *testing.T) {
	addSchema := func(e *env, setCurrent bool) {
		md := e.metadata("orders")
		sc := testSchema().Fields()
		sc = append(sc, iceberg.NestedField{ID: 6, Name: "other", Type: iceberg.PrimitiveTypes.String})
		updates := []any{map[string]any{"action": "add-schema", "schema": iceberg.NewSchema(1, sc...)}}
		if setCurrent {
			updates = append(updates, map[string]any{"action": "set-current-schema", "schema-id": -1})
		}
		body := map[string]any{"requirements": []any{map[string]any{"type": "assert-table-uuid", "uuid": md["table-uuid"]}}, "updates": updates}
		if status, out := e.catalogDo(http.MethodPost, body, "shop", "namespaces", "sales", "tables", "orders"); status != 200 {
			e.t.Fatalf("schema change: %d %v", status, out)
		}
	}
	for _, setCurrent := range []bool{true, false} {
		t.Run(fmt.Sprintf("current=%v", setCurrent), func(t *testing.T) {
			e := newEnv(t)
			e.createTable("orders", 2, testSchema(), nil)
			var calls atomic.Int64
			e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
				if calls.Add(1) == 1 {
					addSchema(e, setCurrent)
				}
				forward(w, r)
			})
			plan := planFor(0, source.CSV)
			plan.FileSchema = fileSchemaJSON(t, iceberg.NestedField{Name: "channel", Type: iceberg.PrimitiveTypes.String})
			plan.AddColumns = []AddColumn{{File: "channel", Name: "channel", Type: json.RawMessage(`"string"`)}}
			data := strings.ReplaceAll(csvRows(0, 5, 1), "\n", ",web\n")
			data = strings.Replace(data, "region,web", "region,channel", 1)
			r := e.load("alice", "orders", plan, []byte(data))
			if r.status != 409 || r.errBody.Error.Type != "SchemaChanged" {
				t.Fatalf("load: %s", r)
			}
			if n := len(e.snapshots("orders")); n != 0 {
				t.Fatalf("snapshots: %d", n)
			}
			if keys := e.dataKeys("orders"); len(keys) != 0 {
				t.Fatalf("objects left: %v", keys)
			}
		})
	}
}

// ---------------------------------------------------------------- create and load

func createBody(name string, fv int, spec []map[string]any) map[string]any {
	b := map[string]any{"name": name, "schema": testSchema(), "properties": map[string]string{"format-version": fmt.Sprint(fv)}}
	if spec != nil {
		b["partition-spec"] = map[string]any{"spec-id": 0, "fields": spec}
	}
	return b
}

func (e *env) createLoad(user string, create any, plan Plan, data []byte) loadResp {
	e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	cj, _ := json.Marshal(create)
	cw, _ := mw.CreateFormField("create")
	_, _ = cw.Write(cj)
	pj, _ := json.Marshal(plan)
	pw, _ := mw.CreateFormField("plan")
	_, _ = pw.Write(pj)
	fw, _ := mw.CreateFormFile("file", "upload.bin")
	_, _ = fw.Write(data)
	_ = mw.Close()
	return e.post(user, "/c/dev/wh/shop/ns/sales/load/create", mw.FormDataContentType(), &buf)
}

// tableExists asks the catalog whether sales.<name> exists and is listed.
func (e *env) tableExists(name string) (loadable, listed bool) {
	status, _ := e.catalogDo(http.MethodGet, nil, "shop", "namespaces", "sales", "tables", name)
	_, out := e.catalogDo(http.MethodGet, nil, "shop", "namespaces", "sales", "tables")
	b, _ := json.Marshal(out["identifiers"])
	return status == 200, strings.Contains(string(b), `"`+name+`"`)
}

func TestCreateAndLoad(t *testing.T) {
	for _, fv := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", fv), func(t *testing.T) {
			e := newEnv(t)
			var before [2]bool
			e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
				before[0], before[1] = e.tableExists("fresh")
				forward(w, r)
			})
			plan := planFor(0, source.CSV)
			spec := []map[string]any{{"source-id": 4, "field-id": 1000, "name": "ts_month", "transform": "month"}}
			r := e.createLoad("alice", createBody("fresh", fv, spec), plan, []byte(csvRows(0, 300, 3)))
			if r.status != 200 || !r.result.Created || r.result.Rows != 300 || r.result.DataFiles != 3 {
				t.Fatalf("create and load: %s", r)
			}
			if before[0] || before[1] {
				t.Fatalf("the staged table was visible before the commit: loadable %v, listed %v", before[0], before[1])
			}
			if loadable, listed := e.tableExists("fresh"); !loadable || !listed {
				t.Fatalf("after the commit: loadable %v, listed %v", loadable, listed)
			}
			md := e.metadata("fresh")
			snaps := md["snapshots"].([]any)
			if len(snaps) != 1 || fmt.Sprint(md["format-version"]) != fmt.Sprint(fv) || summary(snaps[0])["total-records"] != "300" {
				t.Fatalf("metadata: %v", md)
			}
			if len(md["partition-specs"].([]any)) != 1 || md["partition-specs"].([]any)[0].(map[string]any)["fields"].([]any)[0].(map[string]any)["transform"] != "month" {
				t.Errorf("spec: %v", md["partition-specs"])
			}
			if fv == 3 && (fmt.Sprint(snaps[0].(map[string]any)["first-row-id"]) != "0" || fmt.Sprint(md["next-row-id"]) != "300") {
				t.Errorf("row lineage: %v %v", snaps[0].(map[string]any)["first-row-id"], md["next-row-id"])
			}
			if ids := column(t, e.scan("fresh"), "id"); len(ids) != 300 {
				t.Fatalf("rows: %d", len(ids))
			}
			// One commit: assert-create, the creating updates, the snapshot.
			bodies := e.commitBodies()
			if len(bodies) != 1 {
				t.Fatalf("commits: %d", len(bodies))
			}
			c := decodeCommit(t, bodies[0])
			if len(c.Requirements) != 1 || c.Requirements[0]["type"] != "assert-create" {
				t.Errorf("requirements: %v", c.Requirements)
			}
			want := []string{"assign-uuid", "upgrade-format-version", "add-schema", "set-current-schema", "add-spec", "set-default-spec",
				"add-sort-order", "set-default-sort-order", "set-location", "add-snapshot", "set-snapshot-ref"}
			if !slices.Equal(c.actions(), want) {
				t.Errorf("updates: %v", c.actions())
			}
			if c.Updates[0]["uuid"] != md["table-uuid"] || c.Updates[8]["location"] != md["location"] {
				t.Errorf("uuid/location: %v %v", c.Updates[0], c.Updates[8])
			}
			e.checkCommits("fresh")
			// The browser's commit route would refuse this body.
			if catalog.ValidateTableCommit(tparams("fresh"), []byte(bodies[0])) == nil {
				t.Error("the staged-create commit passes the browser's validation")
			}
			a := e.audits[len(e.audits)-1]
			if a.Operation != "CreateTableFromFile" || a.Action != "s3tables:CreateTable" || a.Outcome != "success" || a.Params["created"] != "true" || strings.HasSuffix(a.ARN, "*") || !strings.HasSuffix(a.Resource, "/fresh") {
				t.Errorf("audit: %+v", a)
			}
			// A retry after a lost response is answered from the table.
			r2 := e.createLoad("alice", createBody("fresh", fv, spec), plan, []byte(csvRows(0, 300, 3)))
			if r2.status != 200 || !r2.result.Replayed || !r2.result.Created || r2.result.Rows != 300 {
				t.Fatalf("replay: %s", r2)
			}
		})
	}
}

func TestCreateAndLoadFailureLeavesNothing(t *testing.T) {
	e := newEnv(t)
	// A bad row: nothing is written that stays, and no table appears.
	e.h.Source.Open = batches(func(_ context.Context, sc *arrow.Schema, i int) (arrow.RecordBatch, error) {
		if i == 0 {
			return csvBatch(sc, csvRows(0, 100, 1)), nil
		}
		return nil, &source.RowErrors{Errors: []source.RowError{{Line: 102, Column: "amount", Message: "not a number"}}}
	})
	r := e.createLoad("alice", createBody("fresh", 3, nil), planFor(0, source.CSV), []byte("x"))
	if r.status != 422 {
		t.Fatalf("bad row: %s", r)
	}
	if loadable, listed := e.tableExists("fresh"); loadable || listed {
		t.Fatalf("table exists after a failed load")
	}
	if keys := e.dataKeys("fresh"); len(keys) != 0 {
		t.Fatalf("objects left: %v", keys)
	}
	if len(e.commitBodies()) != 0 {
		t.Fatal("committed")
	}

	// A commit AIStor rejects: no table either, written files removed.
	e.h.Source = fakeSource()
	e.setHook(func(w http.ResponseWriter, r *http.Request, _ func(http.ResponseWriter, *http.Request)) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":{"message":"The request contains invalid arguments","type":"BadRequestException","code":400}}`)
	})
	r = e.createLoad("alice", createBody("fresh", 3, nil), planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 502 {
		t.Fatalf("rejected commit: %s", r)
	}
	if loadable, _ := e.tableExists("fresh"); loadable {
		t.Fatal("table exists after a rejected commit")
	}
	if keys := e.dataKeys("fresh"); len(keys) != 0 {
		t.Fatalf("objects left: %v", keys)
	}

	// 500 without committing: the commit is sent again and lands.
	var calls atomic.Int64
	e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `{"error":{"message":"Unable to commit to table","type":"CommitFailedException","code":500}}`)
			return
		}
		forward(w, r)
	})
	r = e.createLoad("alice", createBody("fresh", 3, nil), planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 200 || calls.Load() != 2 || !r.result.Created {
		t.Fatalf("after a 500: %s (%d commits)", r, calls.Load())
	}
	// The two commits of the last load are the same, and valid (earlier
	// loads staged the table with other uuids).
	bodies := e.commitBodies()
	md := e.metadata("fresh")
	staged := catalog.StagedTable{UUID: md["table-uuid"].(string), Location: md["location"].(string)}
	for _, b := range bodies[len(bodies)-2:] {
		if err := catalog.ValidateStagedCreateCommit(tparams("fresh"), []byte(b), staged); err != nil {
			t.Errorf("commit: %v", err)
		}
	}
}

func TestCreateAndLoadConflicts(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	// The table exists already.
	r := e.createLoad("alice", createBody("orders", 2, nil), planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 409 || r.errBody.Error.Type != "AlreadyExists" {
		t.Fatalf("existing table: %s", r)
	}
	// Someone creates it while the file is loading.
	e.setHook(func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter, *http.Request)) {
		e.createTable("racy", 2, testSchema(), nil)
		forward(w, r)
	})
	r = e.createLoad("alice", createBody("racy", 2, nil), planFor(0, source.CSV), []byte(csvRows(0, 10, 1)))
	if r.status != 409 || r.errBody.Error.Type != "AlreadyExists" {
		t.Fatalf("racing create: %s", r)
	}
	if n := len(e.snapshots("racy")); n != 0 {
		t.Fatalf("the other table got snapshots: %d", n)
	}
	for _, k := range e.dataKeys("racy") {
		t.Errorf("object left: %s", k)
	}
}

func TestCreateAndLoadBadRequests(t *testing.T) {
	e := newEnv(t)
	withLocation := createBody("fresh", 2, nil)
	withLocation["location"] = "s3://elsewhere/x"
	replace := planFor(0, source.CSV)
	replace.Mode, replace.ConfirmTable = ModeReplace, "fresh"
	add := planFor(0, source.CSV)
	add.AddColumns = []AddColumn{{File: "x", Name: "x", Type: json.RawMessage(`"string"`)}}
	cases := []struct {
		what   string
		create any
		plan   Plan
		msg    string
	}{
		{"custom location", withLocation, planFor(0, source.CSV), "location"},
		{"bad name", createBody("Bad-Name", 2, nil), planFor(0, source.CSV), "table name"},
		{"replace", createBody("fresh", 2, nil), replace, "replace"},
		{"add columns", createBody("fresh", 2, nil), add, "addColumns"},
	}
	for _, c := range cases {
		r := e.createLoad("alice", c.create, c.plan, []byte(csvRows(0, 5, 1)))
		if r.status != 400 || !strings.Contains(r.errBody.Error.Message, c.msg) {
			t.Errorf("%s: %s", c.what, r)
		}
	}
	// Parts in the wrong order.
	if r := e.load("alice", "x", planFor(0, source.CSV), nil); r.status != 404 {
		t.Logf("data route on a missing table: %s", r)
	}
	ct, body := multipartLoad(planFor(0, source.CSV), []byte("x"))
	if r := e.post("alice", "/c/dev/wh/shop/ns/sales/load/create", ct, bytes.NewReader(body)); r.status != 400 || !strings.Contains(r.errBody.Error.Message, "create") {
		t.Errorf("no create part: %s", r)
	}
	if loadable, _ := e.tableExists("fresh"); loadable {
		t.Fatal("table created")
	}
}

// ---------------------------------------------------------------- preview and capabilities

func TestPreviewExtraColumns(t *testing.T) {
	e := newEnv(t)
	e.createTable("orders", 2, testSchema(), nil)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	oj, _ := json.Marshal(PreviewOptions{Format: source.CSV, Table: "orders"})
	ow, _ := mw.CreateFormField("options")
	_, _ = ow.Write(oj)
	sw, _ := mw.CreateFormFile("sample", "sample")
	_, _ = sw.Write([]byte("id,NAME,amount,ts,region,channel,cust\n1,a,2,2026-01-01T00:00:00Z,eu,web,x\n"))
	_ = mw.Close()
	e.h.Source.DefaultMapping = func(*iceberg.Schema, []string) []source.ColumnMapping {
		return []source.ColumnMapping{{Table: "id", File: "id"}, {Table: "name", File: "NAME"}, {Table: "region", File: "cust"}}
	}
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/c/dev/wh/shop/ns/sales/load/preview", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(testUserHeader, "alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var pr PreviewResponse
	if resp.StatusCode != 200 || json.Unmarshal(raw, &pr) != nil {
		t.Fatalf("preview: %d %s", resp.StatusCode, raw)
	}
	// NAME matches name (case-insensitive); cust feeds region: only channel is extra.
	if len(pr.ExtraColumns) != 1 || pr.ExtraColumns[0].File != "channel" || string(pr.ExtraColumns[0].Type) != `"string"` {
		t.Fatalf("extra columns: %s", raw)
	}
}

func TestCapabilitiesFeatures(t *testing.T) {
	c := CapabilitiesFor(newEnv(t).h.Config)
	for _, f := range []string{"replace", "addColumns", "createAndLoad"} {
		if !slices.Contains(c.Features, f) {
			t.Errorf("features %v lack %s", c.Features, f)
		}
	}
}
