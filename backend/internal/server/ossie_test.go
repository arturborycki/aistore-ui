package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arturborycki/aistore-ui/backend/internal/aistortest"
	"github.com/arturborycki/aistore-ui/backend/internal/audit"
	"github.com/arturborycki/aistore-ui/backend/internal/config"
	"github.com/arturborycki/aistore-ui/backend/internal/semantic"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

func TestOssieServingAndMCP(t *testing.T) {
	idp := newIdP(t)
	fake := aistortest.New(
		&aistortest.User{AccessKey: "alice", Allowed: []string{"*"}},
		&aistortest.User{AccessKey: "bob", Allowed: []string{"GET /warehouses", "GET /shop/*"}}, // catalog only, no model objects
	)
	defer fake.Close()
	fake.WebIdentity = jwtSubject
	cat := aistortest.NewCatalog()
	cat.Seed("shop", nil, map[string][3]int64{"sales": {1, 10, 10}})
	fake.Handler = func(w http.ResponseWriter, r *http.Request, _ string) { cat.Handle(w, r) }
	fake.Objects = aistortest.NewObjectStore()
	fake.Objects.CreateBucket("models", true)
	m := &semantic.Model{Version: semantic.SpecVersion, Name: "retail", Description: "Retail KPIs", Datasets: []semantic.Dataset{{Name: "orders", Source: "shop.sales.orders", Fields: []semantic.Field{{Name: "amount", Expression: semantic.Simple("amount"), Datatype: "Decimal", AIContext: map[string]any{"synonyms": []any{"order value"}}}}}},
		Metrics: []semantic.Metric{{Name: "revenue", Expression: semantic.Simple("SUM(orders.amount)")}}}
	y, _ := semantic.MarshalYAML(m)
	fake.Objects.Put("models", "shop/sales/retail.ossie.yaml", y)

	app := httptest.NewUnstartedServer(nil)
	pub := "http://" + app.Listener.Addr().String()
	cfg, err := config.Parse([]byte(`
server: { publicUrl: "` + pub + `" }
session: { keys: [{ id: k1, value: "0000000000000000000000000000000000000000000000000000000000000001" }] }
auth: { oidc: { enabled: true, issuer: "` + idp.srv.URL + `", clientId: aistor-ui, clientSecret: s } }
clusters: [{ id: dev, endpoint: "` + fake.URL() + `" }]
semantic: { enabled: true, bucket: models, serving: { enabled: true, requestsPerMinute: 1000 } }
`))
	if err != nil {
		t.Fatal(err)
	}
	kr, _ := session.NewKeyring([]session.KeyMaterial{{ID: "k1", Key: cfg.Session.Keys[0].Bytes()}})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(Options{Config: cfg, Log: log, Sessions: session.NewManager(session.NewMemoryStore(), kr, cfg.Session.IdleTimeout, cfg.Session.AbsoluteTTL), Audit: audit.NewLogger(log, audit.NewMemoryStore(10), ""), Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	app.Config.Handler = srv.Handler()
	app.Start()
	defer app.Close()

	token := func(user, aud string) string {
		now := time.Now()
		return idp.sign(map[string]any{"iss": idp.srv.URL, "aud": aud, "sub": "sub-" + user, "preferred_username": user, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	}
	call := func(method, path, tok, body string, hdr map[string]string) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, app.URL+path, rdr)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	alice := token("alice", "aistor-ui")

	// Unauthenticated: 401 with a challenge pointing at the resource metadata.
	resp, _ := call("GET", "/ossie/v1/models", "", "", nil)
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("no token: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := call("GET", "/ossie/v1/models", token("alice", "someone-else"), "", nil); resp.StatusCode != 401 {
		t.Fatalf("wrong audience accepted: %d", resp.StatusCode)
	}
	if resp, _ := call("GET", "/ossie/v1/models", "not-a-jwt", "", nil); resp.StatusCode != 401 {
		t.Fatalf("garbage token accepted: %d", resp.StatusCode)
	}
	if resp, b := call("GET", "/.well-known/oauth-protected-resource", "", "", nil); resp.StatusCode != 200 || !strings.Contains(string(b), idp.srv.URL) {
		t.Fatalf("resource metadata: %d %s", resp.StatusCode, b)
	}
	if resp, b := call("GET", "/ossie/v1/schema", "", "", nil); resp.StatusCode != 200 || !strings.Contains(string(b), "Apache Ossie") {
		t.Fatalf("schema: %d", resp.StatusCode)
	}

	// Index and model, as YAML and JSON, with conditional requests.
	resp, b := call("GET", "/ossie/v1/models", alice, "", nil)
	var idx struct {
		Models []semantic.IndexEntry `json:"models"`
	}
	_ = json.Unmarshal(b, &idx)
	if resp.StatusCode != 200 || len(idx.Models) != 1 || idx.Models[0].Name != "retail" || idx.Models[0].URL != "/ossie/v1/models/dev/shop/sales/retail" {
		t.Fatalf("index: %d %s", resp.StatusCode, b)
	}
	resp, b = call("GET", idx.Models[0].URL, alice, "", nil)
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/yaml") || !strings.Contains(string(b), "name: revenue") {
		t.Fatalf("model yaml: %d %s", resp.StatusCode, b)
	}
	if r2, _ := call("GET", idx.Models[0].URL, alice, "", map[string]string{"If-None-Match": resp.Header.Get("ETag")}); r2.StatusCode != 304 {
		t.Fatalf("conditional GET: %d", r2.StatusCode)
	}
	if resp, b := call("GET", idx.Models[0].URL+"?format=json", alice, "", nil); resp.StatusCode != 200 || !strings.Contains(string(b), `"metrics"`) {
		t.Fatalf("model json: %d %s", resp.StatusCode, b)
	}
	if resp, b := call("GET", "/ossie/v1/search?q=order+value", alice, "", nil); resp.StatusCode != 200 || !strings.Contains(string(b), `"match":"order value"`) {
		t.Fatalf("search: %d %s", resp.StatusCode, b)
	}
	// Reads use the caller's own credentials: bob may not read model objects.
	bob := token("bob", "aistor-ui")
	if resp, b := call("GET", idx.Models[0].URL, bob, "", nil); resp.StatusCode != 403 || resp.Header.Get("X-Aistor-Action") != "s3:GetObject" {
		t.Fatalf("bob read: %d %s", resp.StatusCode, b)
	}
	// A 0.2.0.dev0 model is served as stored, or converted with ?spec=.
	legacy := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(string(y), "version: "+semantic.SpecVersion, "version: 0.2.0.dev0"), "name: retail", "name: legacy"), "nonportable_", "")
	fake.Objects.Put("models", "shop/sales/legacy.ossie.yaml", []byte(legacy))
	if resp, b := call("GET", "/ossie/v1/models/dev/shop/sales/legacy", alice, "", nil); resp.StatusCode != 200 || !strings.Contains(string(b), "version: 0.2.0.dev0") {
		t.Fatalf("0.2 model: %d %s", resp.StatusCode, b)
	}
	resp, b = call("GET", "/ossie/v1/models/dev/shop/sales/legacy?spec=0.3.0.dev0", alice, "", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), "version: 0.3.0.dev0") || !strings.Contains(string(b), "66438e7743da") {
		t.Fatalf("0.2 model as 0.3: %d %s", resp.StatusCode, b)
	}
	if r2, _ := call("GET", "/ossie/v1/models/dev/shop/sales/legacy?spec=0.3.0.dev0", alice, "", map[string]string{"If-None-Match": resp.Header.Get("ETag")}); r2.StatusCode != 304 {
		t.Fatalf("conditional GET of a conversion: %d", r2.StatusCode)
	}
	if resp.Header.Get(semantic.ConversionWarningsHeader) != "" {
		t.Fatalf("a lossless conversion has warnings: %v", resp.Header)
	}
	// A conversion that leaves something out says so: in headers, and in a
	// second MCP text block.
	shown := *m
	shown.Name = "shown"
	shown.Metrics = []semantic.Metric{{Name: "revenue", DisplayName: "Umsatz €", Expression: semantic.Simple("SUM(orders.amount)")}}
	sy, _ := semantic.MarshalYAML(&shown)
	fake.Objects.Put("models", "shop/sales/shown.ossie.yaml", sy)
	resp, b = call("GET", "/ossie/v1/models/dev/shop/sales/shown?spec=0.2.0.dev0", alice, "", nil)
	var warnings []map[string]string
	if err := json.Unmarshal([]byte(resp.Header.Get(semantic.ConversionWarningsHeader)), &warnings); err != nil || len(warnings) != 1 || warnings[0]["path"] != "metrics[0].display_name" ||
		resp.Header.Get(semantic.ConversionWarningCountHeader) != "1" || strings.Contains(string(b), "display_name") {
		t.Fatalf("conversion warnings: %v %v %s", err, resp.Header, b)
	}
	if h := resp.Header.Get(semantic.ConversionWarningsHeader); strings.ContainsFunc(h, func(r rune) bool { return r > 127 }) {
		t.Fatalf("warnings header is not ASCII: %q", h)
	}
	if resp, _ := call("GET", "/ossie/v1/models/dev/shop/sales/legacy?spec=9.9", alice, "", nil); resp.StatusCode != 400 {
		t.Fatalf("unknown spec: %d", resp.StatusCode)
	}
	if resp, b := call("GET", "/ossie/v1/schema?version=0.2.0.dev0", "", "", nil); resp.StatusCode != 200 || !strings.Contains(string(b), `"const": "0.2.0.dev0"`) {
		t.Fatalf("0.2 schema: %d", resp.StatusCode)
	}
	if _, b := call("GET", "/ossie/v1/models", alice, "", nil); !strings.Contains(string(b), `"specVersion":"0.2.0.dev0"`) {
		t.Fatalf("index lacks per-model versions: %s", b)
	}

	// Cross-origin browser requests are refused (DNS rebinding protection).
	if resp, _ := call("GET", "/ossie/v1/models", alice, "", map[string]string{"Origin": "https://evil.example"}); resp.StatusCode != 403 {
		t.Fatalf("foreign origin accepted: %d", resp.StatusCode)
	}

	// MCP over HTTP.
	rpc := func(tok, body string) map[string]any {
		t.Helper()
		resp, b := call("POST", "/ossie/mcp", tok, body, map[string]string{"Accept": "application/json, text/event-stream"})
		if resp.StatusCode != 200 {
			t.Fatalf("mcp %s: %d %s", body, resp.StatusCode, b)
		}
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return out
	}
	init := rpc(alice, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if init["result"].(map[string]any)["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize: %v", init)
	}
	if resp, _ := call("POST", "/ossie/mcp", alice, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil); resp.StatusCode != 202 {
		t.Fatalf("notification: %d", resp.StatusCode)
	}
	tools := rpc(alice, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 4 {
		t.Fatalf("tools: %v", tools)
	}
	got := rpc(alice, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_model","arguments":{"cluster":"dev","warehouse":"shop","namespace":["sales"],"model":"retail"}}}`)
	res := got["result"].(map[string]any)
	if res["isError"] != false || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "SUM(orders.amount)") {
		t.Fatalf("get_model: %v", got)
	}
	conv := rpc(alice, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_model","arguments":{"cluster":"dev","warehouse":"shop","namespace":["sales"],"model":"legacy","format":"json","spec":"0.3.0.dev0"}}}`)
	if !strings.Contains(toJSON(conv["result"].(map[string]any)["structuredContent"]), `"version":"0.3.0.dev0"`) {
		t.Fatalf("get_model with spec: %v", conv)
	}
	if n := len(conv["result"].(map[string]any)["content"].([]any)); n != 1 {
		t.Fatalf("a lossless conversion has %d content blocks", n)
	}
	lossy := rpc(alice, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"get_model","arguments":{"cluster":"dev","warehouse":"shop","namespace":["sales"],"model":"shown","spec":"0.2.0.dev0"}}}`)
	blocks := lossy["result"].(map[string]any)["content"].([]any)
	var warned struct {
		Warnings []struct{ Path, Message string } `json:"warnings"`
	}
	if len(blocks) != 2 || json.Unmarshal([]byte(blocks[1].(map[string]any)["text"].(string)), &warned) != nil || len(warned.Warnings) != 1 || warned.Warnings[0].Path != "metrics[0].display_name" {
		t.Fatalf("get_model warnings: %v", lossy)
	}
	s := rpc(alice, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search_semantics","arguments":{"query":"revenue"}}}`)
	if !strings.Contains(toJSON(s["result"].(map[string]any)["structuredContent"]), `"kind":"metric"`) {
		t.Fatalf("search tool: %v", s)
	}
	denied := rpc(bob, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_model","arguments":{"cluster":"dev","warehouse":"shop","namespace":["sales"],"model":"retail"}}}`)
	if denied["result"].(map[string]any)["isError"] != true {
		t.Fatalf("bob get_model: %v", denied)
	}
	if e := rpc(alice, `{"jsonrpc":"2.0","id":6,"method":"resources/list"}`)["error"]; e == nil {
		t.Fatalf("unknown method accepted")
	}
	if resp, _ := call("GET", "/ossie/mcp", alice, "", nil); resp.StatusCode != 405 {
		t.Fatalf("GET /ossie/mcp: %d", resp.StatusCode)
	}
	// Serving never touches sessions, and the UI API still requires a session.
	if resp, _ := call("GET", "/api/c/dev/semantic/wh/shop/ns/sales/models", alice, "", nil); resp.StatusCode != 401 {
		t.Fatalf("bearer token opened the session API: %d", resp.StatusCode)
	}
}

func TestOssieServingWithAccessKeys(t *testing.T) {
	fake := aistortest.New(
		&aistortest.User{AccessKey: "agent", SecretKey: "agent-secret-key", Allowed: []string{"*"}},
		&aistortest.User{AccessKey: "other", SecretKey: "other-secret-key", Allowed: []string{"GET /warehouses"}},
	)
	defer fake.Close()
	cat := aistortest.NewCatalog()
	cat.Seed("shop", nil, map[string][3]int64{"sales": {1, 10, 10}})
	fake.Handler = func(w http.ResponseWriter, r *http.Request, _ string) { cat.Handle(w, r) }
	fake.Objects = aistortest.NewObjectStore()
	fake.Objects.CreateBucket("models", true)
	m := &semantic.Model{Version: semantic.SpecVersion, Name: "retail", Datasets: []semantic.Dataset{{Name: "orders", Source: "shop.sales.orders", Fields: []semantic.Field{{Name: "amount", Expression: semantic.Simple("amount")}}}}}
	y, _ := semantic.MarshalYAML(m)
	fake.Objects.Put("models", "shop/sales/retail.ossie.yaml", y)

	app := httptest.NewUnstartedServer(nil)
	cfg, err := config.Parse([]byte(`
server: { publicUrl: "http://` + app.Listener.Addr().String() + `" }
session: { keys: [{ id: k1, value: "0000000000000000000000000000000000000000000000000000000000000001" }] }
auth: { builtin: { enabled: true } }
clusters: [{ id: dev, endpoint: "` + fake.URL() + `" }]
limits: { loginPerMinute: 3 }
semantic: { enabled: true, bucket: models, serving: { enabled: true, accessKeys: true, requestsPerMinute: 1000 } }
`))
	if err != nil {
		t.Fatal(err)
	}
	kr, _ := session.NewKeyring([]session.KeyMaterial{{ID: "k1", Key: cfg.Session.Keys[0].Bytes()}})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	astore := audit.NewMemoryStore(10)
	srv, err := New(Options{Config: cfg, Log: log, Sessions: session.NewManager(session.NewMemoryStore(), kr, cfg.Session.IdleTimeout, cfg.Session.AbsoluteTTL), Audit: audit.NewLogger(log, astore, "")})
	if err != nil {
		t.Fatal(err)
	}
	app.Config.Handler = srv.Handler()
	app.Start()
	defer app.Close()

	get := func(path string, set func(*http.Request)) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", app.URL+path, nil)
		if set != nil {
			set(req)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	basic := func(ak, sk string) func(*http.Request) { return func(r *http.Request) { r.SetBasicAuth(ak, sk) } }

	resp, _ := get("/ossie/v1/models", nil)
	if resp.StatusCode != 401 || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic ") {
		t.Fatalf("no credentials: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := get("/ossie/v1/models", func(r *http.Request) { r.Header.Set("Authorization", "Bearer x.y.z") }); resp.StatusCode != 401 {
		t.Fatalf("bearer without OIDC: %d", resp.StatusCode)
	}
	if resp, _ := get("/.well-known/oauth-protected-resource", nil); resp.StatusCode == 200 {
		t.Fatal("OAuth metadata without OIDC")
	}
	if resp, _ := get("/ossie/v1/models", basic("agent", "wrong-secret")); resp.StatusCode != 401 {
		t.Fatalf("wrong secret: %d", resp.StatusCode)
	}
	resp, body := get("/ossie/v1/models", basic("agent", "agent-secret-key"))
	if resp.StatusCode != 200 || !strings.Contains(body, `"name":"retail"`) {
		t.Fatalf("index: %d %s", resp.StatusCode, body)
	}
	calls := fake.STSCalls["AssumeRole"]
	if resp, body := get("/ossie/v1/models/dev/shop/sales/retail?format=json", basic("agent", "agent-secret-key")); resp.StatusCode != 200 || !strings.Contains(body, `"sql": "amount"`) {
		t.Fatalf("model: %d %s", resp.StatusCode, body)
	}
	if fake.STSCalls["AssumeRole"] != calls {
		t.Fatal("cached credentials were exchanged again")
	}
	// Cached credentials are found by key and secret together.
	if resp, _ := get("/ossie/v1/models", basic("agent", "not-the-secret")); resp.StatusCode != 401 {
		t.Fatalf("a wrong secret for a cached key: %d", resp.StatusCode)
	}
	// AIStor's policy for the key decides: "other" may not read model objects.
	if resp, _ := get("/ossie/v1/models/dev/shop/sales/retail", basic("other", "other-secret-key")); resp.StatusCode != 403 {
		t.Fatalf("other: %d", resp.StatusCode)
	}
	// Guessing a key's secret is limited, and the right secret does not open
	// a key whose cached credentials belong to another secret.
	limited := false
	for i := range 6 {
		if resp, _ := get("/ossie/v1/models", basic("other", "guess-"+strings.Repeat("x", i))); resp.StatusCode == 429 {
			limited = true
		}
	}
	if !limited {
		t.Fatal("secret guessing is not limited")
	}
	recs, _ := astore.List(context.Background(), "", 100)
	if !strings.Contains(toJSON(recs), "ServingAccessKey") {
		t.Fatal("failed access-key attempts are not audited")
	}
}

func TestServingAccessKeysNeedHTTPS(t *testing.T) {
	base := `
session: { keys: [{ id: k1, value: "0000000000000000000000000000000000000000000000000000000000000001" }] }
auth: { builtin: { enabled: true } }
clusters: [{ id: dev, endpoint: "http://aistor:9000" }]
`
	if _, err := config.Parse([]byte(base + `server: { publicUrl: "http://nas.example:8080" }
semantic: { enabled: true, bucket: models, serving: { enabled: true, accessKeys: true } }`)); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("access keys over plain HTTP: %v", err)
	}
	if _, err := config.Parse([]byte(base + `server: { publicUrl: "https://nas.example" }
semantic: { enabled: true, bucket: models, serving: { enabled: true } }`)); err == nil {
		t.Fatal("serving with no way to authenticate must be an error")
	}
}

func TestSTSCacheIsKeyed(t *testing.T) {
	a, b := newSTSCache(), newSTSCache()
	if len(a.key) != 32 || a.accessKeyID("k", "s") == b.accessKeyID("k", "s") {
		t.Fatal("access-key cache identities must use a random per-process key")
	}
	srv, _ := oidcServer(t)
	if len(srv.stsCache.key) != 32 {
		t.Fatal("the server's STS cache has no HMAC key")
	}
}

// Validation needs no credentials and no cluster; it is limited per address
// and answers request errors as RFC 9457 problems.
func TestOssiePublicValidate(t *testing.T) {
	app := httptest.NewUnstartedServer(nil)
	cfg, err := config.Parse([]byte(`
server: { publicUrl: "http://` + app.Listener.Addr().String() + `" }
session: { keys: [{ id: k1, value: "0000000000000000000000000000000000000000000000000000000000000001" }] }
auth: { builtin: { enabled: true } }
clusters: [{ id: dev, endpoint: "http://127.0.0.1:1" }]
semantic: { enabled: true, bucket: models, maxModelBytes: 4096, serving: { enabled: true, accessKeys: true, requestsPerMinute: 40 } }
`))
	if err != nil {
		t.Fatal(err)
	}
	kr, _ := session.NewKeyring([]session.KeyMaterial{{ID: "k1", Key: cfg.Session.Keys[0].Bytes()}})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(Options{Config: cfg, Log: log, Sessions: session.NewManager(session.NewMemoryStore(), kr, cfg.Session.IdleTimeout, cfg.Session.AbsoluteTTL), Audit: audit.NewLogger(log, audit.NewMemoryStore(10), "")})
	if err != nil {
		t.Fatal(err)
	}
	app.Config.Handler = srv.Handler()
	app.Start()
	defer app.Close()

	doc := `{"version":"0.3.0.dev0","name":"m","datasets":[{"name":"a","source":"c.n.a","fields":[{"name":"x","expression":{"sql":"x"}}]}],"relationships":[{"name":"r","from":"a","to":"b","from_columns":["x"],"to_columns":["y"]}]}`
	post := func(body string, hdr map[string]string) (*http.Response, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest("POST", app.URL+"/ossie/v1/validate", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/vnd.ossie+json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}
	// No credentials needed, and no cluster is called (the endpoint is unreachable).
	resp, out := post(doc, nil)
	if resp.StatusCode != 200 || out["valid"] != false || !strings.Contains(toJSON(out["errors"]), `"pointer":"/relationships/0/to"`) {
		t.Fatalf("validate: %d %v", resp.StatusCode, out)
	}
	// Credentials are not looked at: a wrong key does not matter.
	if resp, _ := post(doc, map[string]string{"Authorization": "Basic d3Jvbmc6d3Jvbmc="}); resp.StatusCode != 200 {
		t.Fatalf("with credentials: %d", resp.StatusCode)
	}
	if resp, out := post(doc, map[string]string{"Origin": "https://evil.example"}); resp.StatusCode != 403 || resp.Header.Get("Content-Type") != "application/problem+json" {
		t.Fatalf("foreign origin: %d %v", resp.StatusCode, out)
	}
	if resp, out := post(strings.Repeat(" ", 5000)+doc, nil); resp.StatusCode != 413 || out["status"] != float64(413) {
		t.Fatalf("too large: %d %v", resp.StatusCode, out)
	}
	// All slots busy: 503 until one is free.
	for range cap(srv.validateSlots) {
		srv.validateSlots <- struct{}{}
	}
	if resp, out := post(doc, nil); resp.StatusCode != 503 || resp.Header.Get("Retry-After") == "" || out["code"] != "ServerBusy" {
		t.Fatalf("busy: %d %v", resp.StatusCode, out)
	}
	for range cap(srv.validateSlots) {
		<-srv.validateSlots
	}
	// 10 a minute per address (a quarter of 40, at least 10), burst 5: the
	// requests above used 4 (the refused origin did not count).
	if resp, _ := post(doc, nil); resp.StatusCode != 200 {
		t.Fatalf("fifth validation: %d", resp.StatusCode)
	}
	resp, out = post(doc, nil)
	if resp.StatusCode != 429 || resp.Header.Get("Content-Type") != "application/problem+json" || out["title"] != "Too Many Requests" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("rate limit: %d %v", resp.StatusCode, out)
	}
	// The rest of /ossie still needs credentials.
	r2, err := http.Get(app.URL + "/ossie/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != 401 {
		t.Fatalf("models without credentials: %d", r2.StatusCode)
	}
}
