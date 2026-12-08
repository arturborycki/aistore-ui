package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/arturborycki/aistore-ui/backend/internal/aistortest"
)

// AIStor's preview stops the server on geometry columns; the BFF refuses to
// forward a preview of a table with geometry or geography columns, at any depth.
func TestPreviewRefusedForGeoColumns(t *testing.T) {
	e := newEnv(t, false)
	cat := aistortest.NewCatalog()
	cat.Seed("shop", nil, map[string][3]int64{"sales": {0, 0, 0}})
	upstream := map[string]int{}
	e.fake.Handler = func(w http.ResponseWriter, r *http.Request, _ string) {
		upstream[r.URL.Path]++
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
	create("plain", `{"id":2,"name":"v","type":"variant","required":false}`)
	create("geo", `{"id":2,"name":"g","type":"geometry(srid:4326)","required":false}`)
	create("nested", `{"id":2,"name":"s","type":{"type":"list","element-id":3,"element-required":false,"element":{"type":"struct","fields":[{"id":4,"name":"area","type":"geography(srid:4326, karney)","required":false}]}},"required":false}`)

	if resp, out := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/t/plain/preview?limit=5", ""); resp.StatusCode != 200 {
		t.Fatalf("plain preview: %d %v", resp.StatusCode, out)
	}
	if n := upstream["/_iceberg/v1/shop/namespaces/sales/tables/plain/preview"]; n != 1 {
		t.Fatalf("plain preview reached AIStor %d times, want 1 (paths: %v)", n, upstream)
	}
	for name, want := range map[string]string{"geo": `column "g"`, "nested": `column "s.element.area"`} {
		resp, out := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/t/"+name+"/preview?limit=5", "")
		if resp.StatusCode != 422 || errType(out) != "PreviewUnsupported" {
			t.Fatalf("%s preview: %d %v", name, resp.StatusCode, out)
		}
		if msg, _ := out["error"].(map[string]any)["message"].(string); !strings.Contains(msg, want) {
			t.Fatalf("%s message %q lacks %s", name, msg, want)
		}
		if n := upstream["/_iceberg/v1/shop/namespaces/sales/tables/"+name+"/preview"]; n != 0 {
			t.Fatalf("%s preview reached AIStor %d times", name, n)
		}
	}
	// A missing table answers as before (from the metadata read).
	if resp, out := alice.do("GET", "/api/c/dev/wh/shop/ns/sales/t/missing/preview?limit=5", ""); resp.StatusCode != 404 {
		t.Fatalf("missing table: %d %v", resp.StatusCode, out)
	}
}
