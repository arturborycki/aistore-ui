package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/arturborycki/aistore-ui/backend/internal/aistortest"
)

// AIStor's preview stops the server on geometry columns: the BFF never
// forwards a preview of a table with geometry or geography columns, at any
// depth, and reads it itself. A preview AIStor's reader fails on (a 500
// "read batch: not implemented") is read by the BFF too.
func TestPreviewGeoColumnsReadLocally(t *testing.T) {
	e := newEnv(t, false)
	cat := aistortest.NewCatalog()
	cat.Seed("shop", nil, map[string][3]int64{"sales": {0, 0, 0}})
	upstream := map[string]int{}
	e.fake.Handler = func(w http.ResponseWriter, r *http.Request, _ string) {
		upstream[r.URL.Path]++
		if strings.HasSuffix(r.URL.Path, "/tables/broken/preview") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"code":500,"type":"InternalError","message":"We encountered an internal error, please try again.: cause(read batch: not implemented: only parquet format is implemented, got parquet)"}}`))
			return
		}
		cat.Handle(w, r)
	}
	alice := e.browser()
	alice.login("alice", "alice-pw")
	create := func(name, fields string) {
		t.Helper()
		body := `{"name":"` + name + `","properties":{"format-version":"3"},"schema":{"type":"struct","fields":[{"id":1,"name":"id","type":"long","required":false},` + fields + `]}}`
		if resp, out := alice.do("POST", "/api/c/dev/wh/shop/ns/sales/tables", body); resp.StatusCode != 200 {
			t.Fatalf("create %s: %d %v", name, resp.StatusCode, out)
		}
	}
	create("plain", `{"id":2,"name":"s","type":"string","required":false}`)
	create("vari", `{"id":2,"name":"v","type":"variant","required":false}`)
	create("geo", `{"id":2,"name":"g","type":"geometry(srid:4326)","required":false}`)
	create("broken", `{"id":2,"name":"n","type":"string","required":false}`)
	create("nested", `{"id":2,"name":"s","type":{"type":"list","element-id":3,"element-required":false,"element":{"type":"struct","fields":[{"id":4,"name":"area","type":"geography(srid:4326, karney)","required":false}]}},"required":false}`)

	if resp, out := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/t/plain/preview?limit=5", ""); resp.StatusCode != 200 {
		t.Fatalf("plain preview: %d %v", resp.StatusCode, out)
	}
	if n := upstream["/_iceberg/v1/shop/namespaces/sales/tables/plain/preview"]; n != 1 {
		t.Fatalf("plain preview reached AIStor %d times, want 1 (paths: %v)", n, upstream)
	}
	for name, want := range map[string]string{"geo": `geometry columns (column "g")`, "nested": `geography columns (column "s.element.area")`, "vari": `variant values exactly (column "v")`, "broken": `could not read this table (read batch: not implemented: only parquet format is implemented, got parquet)`} {
		resp, out := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/t/"+name+"/preview?limit=5", "")
		if resp.StatusCode != 200 || out["source"] != "ui-server" || resp.Header.Get("X-Preview-Source") != "ui-server" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s preview: %d %v %v", name, resp.StatusCode, out, resp.Header)
		}
		if reason, _ := out["reason"].(string); !strings.Contains(reason, want) {
			t.Fatalf("%s reason %q lacks %s", name, reason, want)
		}
		wantUpstream := 0
		if name == "broken" {
			wantUpstream = 1
		}
		if n := upstream["/_iceberg/v1/shop/namespaces/sales/tables/"+name+"/preview"]; n != wantUpstream {
			t.Fatalf("%s preview reached AIStor %d times, want %d", name, n, wantUpstream)
		}
	}
	// A missing table answers as before (from the metadata read).
	if resp, out := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/t/missing/preview?limit=5", ""); resp.StatusCode != 404 {
		t.Fatalf("missing table: %d %v", resp.StatusCode, out)
	}
}
