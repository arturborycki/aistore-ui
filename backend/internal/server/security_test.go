package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arturborycki/aistore-ui/backend/internal/aistortest"
	"github.com/arturborycki/aistore-ui/backend/internal/audit"
	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/config"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

func TestAdminUsersNameTheMethod(t *testing.T) {
	both := &config.Config{Auth: config.Auth{LDAP: config.LDAP{Enabled: true}, Builtin: config.Builtin{Enabled: true},
		AdminUsers: []string{"ldap:alice", "builtin:ADMINKEY", "carol"}}}
	cases := []struct {
		u    session.User
		want bool
	}{
		{session.User{Username: "alice", Method: "ldap"}, true},
		{session.User{Username: "Alice", Method: "ldap"}, true},
		{session.User{Username: "alice", Method: "builtin"}, false}, // an access key named alice
		{session.User{Username: "ADMINKEY", Method: "builtin"}, true},
		{session.User{Username: "ADMINKEY", Method: "ldap"}, false},
		{session.User{Username: "carol", Method: "ldap"}, false}, // bare names are ambiguous here
	}
	for _, c := range cases {
		if got := isAdmin(both, &c.u); got != c.want {
			t.Errorf("isAdmin(%s %s) = %v, want %v", c.u.Method, c.u.Username, got, c.want)
		}
	}
	if got := ambiguousAdmins(both); len(got) != 1 || got[0] != "carol" {
		t.Errorf("ambiguous = %v", got)
	}

	one := &config.Config{Auth: config.Auth{Builtin: config.Builtin{Enabled: true}, AdminUsers: []string{"minioadmin"}}}
	if !isAdmin(one, &session.User{Username: "minioadmin", Method: "builtin"}) {
		t.Error("a bare name must work with a single sign-in method")
	}
	oidc := &config.Config{Auth: config.Auth{OIDC: config.OIDC{Enabled: true}, LDAP: config.LDAP{Enabled: true},
		AdminUsers: []string{"oidc:sub-123"}, AdminGroups: []string{"ops"}}}
	if !isAdmin(oidc, &session.User{Subject: "sub-123", Username: "x", Method: "oidc"}) {
		t.Error("oidc entries match the subject")
	}
	if !isAdmin(oidc, &session.User{Username: "y", Method: "ldap", Groups: []string{"ops"}}) {
		t.Error("admin groups still apply")
	}
}

func TestLDAPAccountKey(t *testing.T) {
	if ldapAccount(" Alice ") != ldapAccount("alice") {
		t.Fatal("directory names differing in case or spaces are one account")
	}
}

func TestForwardedFor(t *testing.T) {
	cases := []struct {
		h    []string
		hops int
		want string
	}{
		{[]string{"203.0.113.9"}, 1, "203.0.113.9"},
		{[]string{"10.0.0.1, 203.0.113.9"}, 1, "203.0.113.9"}, // the leftmost entry is the client's to forge
		{[]string{"10.0.0.1, 203.0.113.9, 192.0.2.1"}, 2, "203.0.113.9"},
		{[]string{"10.0.0.1", "203.0.113.9"}, 1, "203.0.113.9"},
		{[]string{"203.0.113.9"}, 3, "203.0.113.9"},
		{[]string{"not-an-ip"}, 1, ""},
		{nil, 1, ""},
	}
	for _, c := range cases {
		if got := forwardedFor(c.h, c.hops); got != c.want {
			t.Errorf("forwardedFor(%q, %d) = %q, want %q", c.h, c.hops, got, c.want)
		}
	}
}

func TestLoginLimitPerAccount(t *testing.T) {
	fake := aistortest.New(&aistortest.User{AccessKey: "alice", SecretKey: "alice-secret-key", LDAPPass: "alice-pw", Allowed: []string{"*"}})
	defer fake.Close()
	app := httptest.NewUnstartedServer(nil)
	cfg, err := config.Parse([]byte(`
server: { publicUrl: "http://` + app.Listener.Addr().String() + `", trustProxy: true }
session: { keys: [{ id: k1, value: "0000000000000000000000000000000000000000000000000000000000000001" }] }
auth: { ldap: { enabled: true } }
clusters: [{ id: dev, endpoint: "` + fake.URL() + `" }]
limits: { loginPerMinute: 2 }
`))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	kr, _ := session.NewKeyring([]session.KeyMaterial{{ID: "k1", Key: cfg.Session.Keys[0].Bytes()}})
	srv, _ := New(Options{Config: cfg, Log: log, Sessions: session.NewManager(session.NewMemoryStore(), kr, time.Hour, 2*time.Hour), Audit: audit.NewLogger(log, audit.NewMemoryStore(100), "")})
	app.Config.Handler = srv.Handler()
	app.Start()
	defer app.Close()
	limited := 0
	for i := range 30 {
		req, _ := http.NewRequest("POST", app.URL+"/auth/ldap/login", strings.NewReader(`{"username":"alice","password":"wrong"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", app.URL)
		// A forged leftmost entry and a different "proxy" each time.
		req.Header.Set("X-Forwarded-For", "10.0.0."+strconv.Itoa(i)+", 203.0.113."+strconv.Itoa(i))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			limited++
		}
	}
	// The account allows three addresses' worth of failures (burst 15 here).
	if limited < 10 {
		t.Fatalf("only %d of 30 guesses at one account were limited", limited)
	}
}

func TestFailedLoginStaysOutOfUserActivity(t *testing.T) {
	e := newEnv(t, false)
	att := e.browser()
	for range 3 {
		att.do("POST", "/auth/ldap/login", `{"username":"alice","password":"nope"}`)
	}
	b := e.browser()
	b.login("alice", "alice-pw")
	_, out := b.do("GET", "/api/activity", "")
	recs, _ := out["records"].([]any)
	for _, r := range recs {
		if m, _ := r.(map[string]any); m["outcome"] == "denied" {
			t.Fatalf("an unauthenticated caller wrote into alice's activity: %v", m)
		}
	}
	// Administrators still see the failures.
	_, out = b.do("GET", "/api/activity?scope=all&outcome=denied", "")
	if n, _ := out["total"].(float64); n != 3 {
		t.Fatalf("admin view: %v", out)
	}
}

func oidcServer(t *testing.T) (*Server, *session.Manager) {
	t.Helper()
	idp := newIdP(t)
	fake := aistortest.New(&aistortest.User{AccessKey: "alice", Allowed: []string{"*"}})
	t.Cleanup(fake.Close)
	fake.WebIdentity = jwtSubject
	cfg, err := config.Parse([]byte(`
server: { publicUrl: "http://127.0.0.1:1" }
session: { keys: [{ id: k1, value: "0000000000000000000000000000000000000000000000000000000000000002" }] }
auth:
  oidc: { enabled: true, issuer: "` + idp.srv.URL + `", clientId: aistor-ui, clientSecret: s3cr3t }
clusters: [{ id: dev, endpoint: "` + fake.URL() + `" }]
`))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	kr, _ := session.NewKeyring([]session.KeyMaterial{{ID: "k1", Key: cfg.Session.Keys[0].Bytes()}})
	mgr := session.NewManager(session.NewMemoryStore(), kr, time.Hour, 2*time.Hour)
	srv, err := New(Options{Config: cfg, Log: log, Sessions: mgr, Audit: audit.NewLogger(log, audit.NewMemoryStore(10), "")})
	if err != nil {
		t.Fatal(err)
	}
	return srv, mgr
}

func expiredOIDCSession(t *testing.T, mgr *session.Manager) (string, *reqState) {
	t.Helper()
	ctx := context.Background()
	id, err := mgr.Create(ctx, &session.Session{User: session.User{Subject: "sub-alice", Username: "alice", Method: "oidc"},
		OIDC: &session.OIDCTokens{RefreshToken: "rt-1", Expiry: time.Now().Add(-time.Minute)}, Creds: map[string]*session.Credentials{}})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := mgr.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return id, &reqState{id: id, s: loaded}
}

func TestRevokedSessionIsNotRevivedByRefresh(t *testing.T) {
	srv, mgr := oidcServer(t)
	ctx := context.Background()
	id, st := expiredOIDCSession(t, mgr)
	// The session is revoked while one of its requests is in flight.
	if err := mgr.Revoke(ctx, "sub-alice", st.s.Handle); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/x", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxSession, st))
	if _, err := srv.credentials(req, "dev", false); err != catalog.ErrReauthenticate {
		t.Fatalf("credentials after revoke: %v", err)
	}
	if _, err := mgr.Load(ctx, id); err == nil {
		t.Fatal("the revoked session came back")
	}
}

func TestConcurrentRefreshInOneRequest(t *testing.T) {
	srv, mgr := oidcServer(t)
	_, st := expiredOIDCSession(t, mgr)
	req := httptest.NewRequest("GET", "/api/x", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxSession, st))
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := srv.credentials(req, "dev", i%2 == 0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := len(srv.refreshing); n != 0 {
		t.Errorf("%d refresh locks left behind", n)
	}
}

// The SigV4 signer caches derived keys by access key ID and day, not by
// secret. A shared signer let a wrong secret through after a correct sign-in
// with the same access key, and broke the right secret after a wrong one.
func TestAccessKeySignInChecksTheSecretEveryTime(t *testing.T) {
	e := newEnv(t, false)
	login := func(sk string) int {
		resp, _ := e.browser().do("POST", "/auth/builtin/login", `{"accessKey":"alice","secretKey":"`+sk+`"}`)
		return resp.StatusCode
	}
	if got := login("wrong-secret"); got != 401 {
		t.Fatalf("wrong secret first: %d", got)
	}
	if got := login("alice-secret-key"); got != 200 {
		t.Fatalf("right secret after a wrong one: %d", got)
	}
	if got := login("wrong-secret"); got != 401 {
		t.Fatalf("wrong secret after the right one was accepted: %d", got)
	}
}

func TestAccessLogNamesTheUser(t *testing.T) {
	var buf strings.Builder
	var mu sync.Mutex
	fake := aistortest.New(&aistortest.User{AccessKey: "alice", LDAPPass: "alice-pw", Allowed: []string{"*"}})
	defer fake.Close()
	app := httptest.NewUnstartedServer(nil)
	cfg, _ := config.Parse([]byte(`
server: { publicUrl: "http://` + app.Listener.Addr().String() + `" }
session: { keys: [{ id: k1, value: "0000000000000000000000000000000000000000000000000000000000000001" }] }
auth: { ldap: { enabled: true } }
clusters: [{ id: dev, endpoint: "` + fake.URL() + `" }]
`))
	log := slog.New(slog.NewJSONHandler(lockedWriter{&mu, &buf}, nil))
	kr, _ := session.NewKeyring([]session.KeyMaterial{{ID: "k1", Key: cfg.Session.Keys[0].Bytes()}})
	srv, _ := New(Options{Config: cfg, Log: log, Sessions: session.NewManager(session.NewMemoryStore(), kr, time.Hour, 2*time.Hour), Audit: audit.NewLogger(log, audit.NewMemoryStore(10), "")})
	app.Config.Handler = srv.Handler()
	app.Start()
	defer app.Close()
	b := (&env{t: t, app: app}).browser()
	b.login("alice", "alice-pw")
	b.do("GET", "/auth/me", "")
	mu.Lock()
	logged := buf.String()
	mu.Unlock()
	if !strings.Contains(logged, `"route":"/auth/me","status":200`) || !strings.Contains(logged, `"user":"alice"`) {
		t.Fatalf("access log does not name the user:\n%s", logged)
	}
	// Unknown methods share one metric label.
	req, _ := http.NewRequest("BREW", app.URL+"/x", nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
	rec := httptest.NewRecorder()
	srv.Metrics().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if strings.Contains(rec.Body.String(), `method="BREW"`) || !strings.Contains(rec.Body.String(), `method="OTHER"`) {
		t.Fatal("invented methods become metric labels")
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Wrong passwords from one address must not lock the account's owner out.
func TestOneAddressCannotLockAnAccountOut(t *testing.T) {
	fake := aistortest.New(&aistortest.User{AccessKey: "alice", LDAPPass: "alice-pw", Allowed: []string{"*"}})
	defer fake.Close()
	app := httptest.NewUnstartedServer(nil)
	cfg, err := config.Parse([]byte(`
server: { publicUrl: "http://` + app.Listener.Addr().String() + `", trustProxy: true }
session: { keys: [{ id: k1, value: "0000000000000000000000000000000000000000000000000000000000000001" }] }
auth: { ldap: { enabled: true } }
clusters: [{ id: dev, endpoint: "` + fake.URL() + `" }]
limits: { loginPerMinute: 2 }
`))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	kr, _ := session.NewKeyring([]session.KeyMaterial{{ID: "k1", Key: cfg.Session.Keys[0].Bytes()}})
	srv, _ := New(Options{Config: cfg, Log: log, Sessions: session.NewManager(session.NewMemoryStore(), kr, time.Hour, 2*time.Hour), Audit: audit.NewLogger(log, audit.NewMemoryStore(10), "")})
	app.Config.Handler = srv.Handler()
	app.Start()
	defer app.Close()
	login := func(ip, user, pw string) int {
		req, _ := http.NewRequest("POST", app.URL+"/auth/ldap/login", strings.NewReader(`{"username":"`+user+`","password":"`+pw+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", app.URL)
		req.Header.Set("X-Forwarded-For", ip)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for range 30 {
		login("203.0.113.66", "alice", "guess")
	}
	if got := login("198.51.100.7", "alice", "alice-pw"); got != 200 {
		t.Fatalf("the owner was locked out by one address: %d", got)
	}
}
