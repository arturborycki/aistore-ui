package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/arturborycki/aistore-ui/backend/internal/aistortest"
)

func TestInspectTableFilesAndColumnStats(t *testing.T) {
	e := newEnv(t, false)
	cat := aistortest.NewCatalog()
	cat.Seed("shop", nil, map[string][3]int64{"sales": {2, 100000, 1 << 20}})
	e.fake.Handler = func(w http.ResponseWriter, r *http.Request, _ string) { cat.Handle(w, r) }
	objs := aistortest.NewObjectStore()
	if err := cat.WriteManifests(objs); err != nil {
		t.Fatal(err)
	}
	e.fake.Objects = objs
	// bob may read the catalog but not the warehouse bucket's files.
	e.fake.SetAllowed("bob", []string{"GET /warehouses", "GET /shop/*"})
	alice, bob := e.browser(), e.browser()
	alice.login("alice", "alice-pw")
	bob.login("bob", "bob-pw")

	_, list := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/tables", "")
	name := list["identifiers"].([]any)[0].(map[string]any)["name"].(string)
	path := "/api/c/dev/wh/shop/ns/sales/t/" + name + "/inspect"
	resp, out := alice.do("GET", path+"?files=3", "")
	if resp.StatusCode != 200 {
		t.Fatalf("inspect: %d %v", resp.StatusCode, out)
	}
	sum := out["summary"].(map[string]any)
	if sum["dataFiles"].(float64) == 0 || sum["records"].(float64) == 0 || sum["manifests"].(float64) == 0 {
		t.Fatalf("empty summary: %v", sum)
	}
	if len(out["files"].([]any)) != 3 || out["filesTruncated"] != true {
		t.Fatalf("files limit: %d %v", len(out["files"].([]any)), out["filesTruncated"])
	}
	cols := out["columns"].([]any)
	first := cols[0].(map[string]any)
	if first["valueCount"] == nil || first["lower"] == nil || first["upper"] == nil {
		t.Fatalf("column stats missing: %v", first)
	}
	if parts := out["partitions"].([]any); len(parts) == 0 || !strings.Contains(toJSON(parts[0]), "ts_day") {
		t.Fatalf("partitions: %v", parts)
	}
	// An older snapshot has fewer records.
	_, md := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/t/"+name, "")
	snaps := md["metadata"].(map[string]any)["snapshots"].([]any)
	oldID := toJSON(snaps[0].(map[string]any)["snapshot-id"])
	_, old := alice.do("GET", path+"?snapshot="+oldID, "")
	if old["summary"].(map[string]any)["records"].(float64) >= sum["records"].(float64) {
		t.Fatalf("time travel: old %v, current %v", old["summary"], sum)
	}
	// Reading files uses the caller's credentials: bob gets a clear 403, also from cache.
	resp, out = bob.do("GET", path+"?files=3", "")
	if resp.StatusCode != 403 || resp.Header.Get("X-Aistor-Action") != "s3:GetObject" {
		t.Fatalf("bob: %d %v", resp.StatusCode, out)
	}
	if resp, _ := bob.do("GET", path+"?snapshot=abc", ""); resp.StatusCode != 400 {
		t.Fatalf("bad snapshot id accepted: %d", resp.StatusCode)
	}
}

func TestStatisticsFooterAndRemoveStatistics(t *testing.T) {
	e := newEnv(t, false)
	cat := aistortest.NewCatalog()
	cat.Seed("shop", nil, map[string][3]int64{"sales": {2, 100000, 1 << 20}})
	e.fake.Handler = func(w http.ResponseWriter, r *http.Request, _ string) { cat.Handle(w, r) }
	objs := aistortest.NewObjectStore()
	if err := cat.WriteManifests(objs); err != nil {
		t.Fatal(err)
	}
	e.fake.Objects = objs
	e.fake.SetAllowed("bob", []string{"GET /warehouses", "GET /shop/*"})
	alice, bob := e.browser(), e.browser()
	alice.login("alice", "alice-pw")
	bob.login("bob", "bob-pw")

	// The seeded v3 table carries statistics files.
	_, list := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/tables", "")
	var name string
	var stats []any
	for _, id := range list["identifiers"].([]any) {
		n := id.(map[string]any)["name"].(string)
		_, md := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/t/"+n, "")
		if s, _ := md["metadata"].(map[string]any)["statistics"].([]any); len(s) > 0 {
			name, stats = n, s
		}
	}
	if name == "" {
		t.Fatal("no seeded table with statistics")
	}
	sf := stats[0].(map[string]any)
	path := sf["statistics-path"].(string)
	base := "/api/c/dev/wh/shop/ns/sales/t/" + name
	footerURL := base + "/statistics-footer?path=" + url.QueryEscape(path)
	resp, out := alice.do("GET", footerURL, "")
	if resp.StatusCode != 200 {
		t.Fatalf("footer: %d %v", resp.StatusCode, out)
	}
	blobs := out["blobs"].([]any)
	if len(blobs) != len(sf["blob-metadata"].([]any)) || blobs[0].(map[string]any)["type"] != "apache-datasketches-theta-v1" || out["problems"] != nil {
		t.Fatalf("footer: %v", out)
	}
	if out["properties"].(map[string]any)["created-by"] == nil {
		t.Fatalf("footer properties: %v", out)
	}
	// Only files registered in the table metadata are read.
	for _, p := range []string{"s3://shop/sales/" + name + "/metadata/other.stats", "s3://elsewhere/x.stats"} {
		if resp, _ := alice.do("GET", base+"/statistics-footer?path="+url.QueryEscape(p), ""); resp.StatusCode != 404 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
	}
	if resp, _ := alice.do("GET", base+"/statistics-footer", ""); resp.StatusCode != 400 {
		t.Fatalf("no path: %d", resp.StatusCode)
	}
	// Reading uses the caller's own credentials.
	if resp, _ := bob.do("GET", footerURL, ""); resp.StatusCode != 403 {
		t.Fatalf("bob: %d", resp.StatusCode)
	}

	// remove-statistics passes the proxy's validation and drops the entries.
	// The fake names statistics files <snapshot-id>-<suffix>.stats.
	id := strings.SplitN(path[strings.LastIndex(path, "/")+1:], "-", 2)[0]
	commit := `{"requirements":[],"updates":[{"action":"remove-statistics","snapshot-id":` + id + `},{"action":"remove-partition-statistics","snapshot-id":` + id + `}]}`
	if resp, out := alice.do("POST", base, commit); resp.StatusCode != 200 {
		t.Fatalf("remove-statistics: %d %v", resp.StatusCode, out)
	}
	_, md := alice.do("GET", base, "")
	for _, s := range md["metadata"].(map[string]any)["statistics"].([]any) {
		if s.(map[string]any)["statistics-path"] == path {
			t.Fatal("statistics file still registered")
		}
	}
	if p := md["metadata"].(map[string]any)["partition-statistics"].([]any); len(p) != 0 {
		t.Fatalf("partition statistics: %v", p)
	}
	if resp, _ := alice.do("GET", footerURL, ""); resp.StatusCode != 404 {
		t.Fatalf("removed file still read: %d", resp.StatusCode)
	}
}
