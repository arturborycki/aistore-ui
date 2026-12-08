package server

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"slices"
	"testing"

	"github.com/arturborycki/aistore-ui/backend/internal/aistortest"
)

// postLoad sends a data load (plan + file) the way the browser does.
func (b *browser) postLoad(path string, plan map[string]any, data []byte, csrf bool) (*http.Response, map[string]any) {
	b.e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	pj, _ := json.Marshal(plan)
	pw, _ := mw.CreateFormField("plan")
	_, _ = pw.Write(pj)
	fw, _ := mw.CreateFormFile("file", "data.csv")
	_, _ = fw.Write(data)
	_ = mw.Close()
	req, _ := http.NewRequest("POST", b.e.app.URL+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", b.e.app.URL)
	if csrf {
		req.Header.Set("X-CSRF-Token", b.csrf)
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func TestLoadRoutesWired(t *testing.T) {
	plan := map[string]any{"format": "csv", "schemaId": 5, "loadId": "6f1c2a8e-3b7d-4c11-9a2e-0d5f6b7c8d9e", "mapping": []any{}}
	path := "/api/c/dev/wh/shop/ns/sales/t/orders/data"

	// Off by default: the routes answer LoadDisabled and /auth/me says so.
	e := newEnv(t, false)
	alice := e.browser()
	alice.login("alice", "alice-pw")
	_, me := alice.do("GET", "/auth/me", "")
	if l := me["features"].(map[string]any)["load"].(map[string]any); l["enabled"] != false {
		t.Fatalf("features.load: %v", l)
	}
	if resp, out := alice.postLoad(path, plan, []byte("id\n1\n"), true); resp.StatusCode != 404 || errType(out) != "LoadDisabled" {
		t.Fatalf("disabled: %d %v", resp.StatusCode, out)
	}

	e = newEnvCfg(t, false, "load: { enabled: true, maxBytes: 2097152 }\n")
	cat := aistortest.NewCatalog()
	cat.Seed("shop", nil, map[string][3]int64{"sales": {0, 0, 0}})
	e.fake.Handler = func(w http.ResponseWriter, r *http.Request, _ string) { cat.Handle(w, r) }
	alice = e.browser()
	alice.login("alice", "alice-pw")
	_, me = alice.do("GET", "/auth/me", "")
	l := me["features"].(map[string]any)["load"].(map[string]any)
	if l["enabled"] != true || l["maxBytes"].(float64) != 2097152 || len(l["features"].([]any)) == 0 {
		t.Fatalf("features.load: %v", l)
	}
	for _, f := range []string{"csv", "parquet", "ndjson", "xlsx"} {
		if !slices.Contains(l["formats"].([]any), any(f)) {
			t.Fatalf("features.load.formats lacks %s: %v", f, l)
		}
	}
	if resp, out := alice.do("POST", "/api/c/dev/wh/shop/ns/sales/tables", `{"name":"orders","schema":{"type":"struct","fields":[{"id":1,"name":"id","type":"long","required":false}]}}`); resp.StatusCode != 200 {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	// Same CSRF protection as every other write.
	if resp, out := alice.postLoad(path, plan, []byte("id\n1\n"), false); resp.StatusCode != 403 || errType(out) != "CSRFRejected" {
		t.Fatalf("without CSRF token: %d %v", resp.StatusCode, out)
	}
	// The handler loads the table with alice's credentials and checks the plan.
	if resp, out := alice.postLoad(path, plan, []byte("id\n1\n"), true); resp.StatusCode != 409 || errType(out) != "SchemaChanged" {
		t.Fatalf("stale schema id: %d %v", resp.StatusCode, out)
	}
	// A file over load.maxBytes is refused.
	plan["schemaId"] = 0
	plan["fileSize"] = 3 << 20
	if resp, out := alice.postLoad(path, plan, []byte("id\n1\n"), true); resp.StatusCode != 413 || errType(out) != "TooLarge" {
		t.Fatalf("oversize: %d %v", resp.StatusCode, out)
	}
}
