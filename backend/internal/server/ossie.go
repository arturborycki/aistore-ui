package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/apierr"
	"github.com/arturborycki/aistore-ui/backend/internal/audit"
	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/config"
	"github.com/arturborycki/aistore-ui/backend/internal/semantic"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

// Serving semantic models to tools and agents: /ossie/v1 (REST, read-only)
// and /ossie/mcp (Model Context Protocol). Callers authenticate with
//   - a JWT bearer token from the configured OIDC provider, exchanged with
//     AssumeRoleWithWebIdentity, or
//   - an AIStor access key (HTTP Basic, semantic.serving.accessKeys),
//     exchanged with AssumeRole exactly like the access-key sign-in.
// Either way every read uses the caller's own AIStor credentials, so AIStor
// authorizes it exactly as for the UI. No cookies and no sessions are
// involved, and no secret is stored: exchanged credentials are cached in
// memory under a keyed hash until they expire.

type bearerKey struct{}

// callerState is the authenticated caller of one /ossie request.
type callerState struct {
	// exchange obtains credentials for a cluster.
	exchange func(ctx context.Context, c *aistor.Client) (*session.Credentials, error)
	cacheKey string // identifies the caller's credentials in stsCache (no secret)
	subject  string
	username string
}

func callerFrom(r *http.Request) *callerState {
	v, _ := r.Context().Value(bearerKey{}).(*callerState)
	return v
}

// stsCache keeps exchanged credentials per caller and cluster until they expire.
type stsCache struct {
	mu  sync.Mutex
	m   map[string]*session.Credentials
	key []byte // HMAC key for access-key cache entries; never leaves the process
}

func newSTSCache() *stsCache {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return &stsCache{m: map[string]*session.Credentials{}, key: k}
}

func (c *stsCache) get(k string) *session.Credentials {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[k]
}

func (c *stsCache) put(k string, v *session.Credentials) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) > 2000 {
		now := time.Now()
		for key, x := range c.m {
			if !x.Valid(now, 0) {
				delete(c.m, key)
			}
		}
		if len(c.m) > 2000 {
			c.m = map[string]*session.Credentials{}
		}
	}
	c.m[k] = v
}

// anyValid reports whether some cluster has valid cached credentials under prefix.
func (c *stsCache) anyValid(prefix string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for k, v := range c.m {
		if strings.HasPrefix(k, prefix) && v.Valid(now, credentialSkew) {
			return true
		}
	}
	return false
}

// accessKeyID returns the cache identity of an access key and secret: an
// HMAC under a per-process key, so a memory dump does not reveal secrets
// and a wrong secret never matches a cached entry.
func (c *stsCache) accessKeyID(ak, sk string) string {
	m := hmac.New(sha256.New, c.key)
	m.Write([]byte(ak))
	m.Write([]byte{0})
	m.Write([]byte(sk))
	return "ak:" + hex.EncodeToString(m.Sum(nil))
}

func (s *Server) resourceMetadataURL() string {
	return strings.TrimSuffix(s.cfg.PublicURL().String(), "/") + "/.well-known/oauth-protected-resource"
}

// challenges are the WWW-Authenticate values for the enabled methods.
func (s *Server) challenges(bearerErr string) []string {
	var out []string
	if s.oidc != nil {
		c := fmt.Sprintf(`Bearer realm="aistor-catalog", resource_metadata="%s"`, s.resourceMetadataURL())
		if bearerErr != "" {
			c += `, error="` + bearerErr + `"`
		}
		out = append(out, c)
	}
	if s.cfg.Semantic.Serving.AccessKeys {
		out = append(out, `Basic realm="aistor-catalog", charset="UTF-8"`)
	}
	return out
}

func (s *Server) unauthorized(w http.ResponseWriter, bearerErr, code, msg string) {
	for _, c := range s.challenges(bearerErr) {
		w.Header().Add("WWW-Authenticate", c)
	}
	apierr.Write(w, http.StatusUnauthorized, code, msg)
}

func tooMany(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", "10")
	apierr.Write(w, http.StatusTooManyRequests, "RateLimited", msg)
}

// servingAuth authenticates /ossie requests.
func (s *Server) servingAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// DNS-rebinding protection (required for MCP over HTTP): browsers
		// send Origin; only our own origins may call.
		if o := r.Header.Get("Origin"); o != "" && !s.checkOrigin(r) {
			apierr.Write(w, http.StatusForbidden, "OriginRejected", "cross-origin requests are not allowed")
			return
		}
		// Checking a token or key can make the server call the IdP or STS,
		// so limit each client address before looking at credentials at all.
		if !s.servingIPLimiter.allow(r.Context(), "ossie-ip:"+clientIP(r)) {
			tooMany(w, "too many requests; slow down")
			return
		}
		var caller *callerState
		authz := r.Header.Get("Authorization")
		scheme, cred, _ := strings.Cut(authz, " ")
		cred = strings.TrimSpace(cred)
		switch {
		case strings.EqualFold(scheme, "Bearer") && cred != "" && s.oidc != nil:
			id, err := s.oidc.VerifyBearer(r.Context(), cred, s.cfg.Semantic.Serving.Audiences)
			if err != nil {
				s.unauthorized(w, "invalid_token", "InvalidToken", "the bearer token is not valid for this server")
				return
			}
			sum := sha256.Sum256([]byte(cred))
			caller = &callerState{
				exchange: func(ctx context.Context, c *aistor.Client) (*session.Credentials, error) {
					return c.AssumeRoleWithWebIdentity(ctx, cred)
				},
				cacheKey: "jwt:" + hex.EncodeToString(sum[:]), subject: "oidc:" + id.Subject, username: id.Username,
			}
		case strings.EqualFold(scheme, "Basic") && cred != "" && s.cfg.Semantic.Serving.AccessKeys:
			c, ok := s.accessKeyCaller(w, r, cred)
			if !ok {
				return
			}
			caller = c
		default:
			msg := "send an OIDC bearer token: Authorization: Bearer <token>"
			switch {
			case s.oidc != nil && s.cfg.Semantic.Serving.AccessKeys:
				msg = "send an OIDC bearer token (Authorization: Bearer <token>) or an AIStor access key (HTTP Basic)"
			case s.oidc == nil:
				msg = "send an AIStor access key and secret key with HTTP Basic authentication"
			}
			s.unauthorized(w, "", "NotAuthenticated", msg)
			return
		}
		if !s.bearerLimiter.allow(r.Context(), "bearer:"+caller.subject) {
			tooMany(w, "too many requests; slow down")
			return
		}
		setLogUser(r, caller.username)
		ctx := context.WithValue(r.Context(), bearerKey{}, caller)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// accessKeyCaller checks an access key sent with HTTP Basic. A key that has
// valid cached credentials is accepted without calling STS; otherwise it is
// exchanged on the first cluster that accepts it, within failure limits per
// address and per key.
func (s *Server) accessKeyCaller(w http.ResponseWriter, r *http.Request, cred string) (*callerState, bool) {
	raw, err := base64.StdEncoding.DecodeString(cred)
	ak, sk, ok := strings.Cut(string(raw), ":")
	if err != nil || !ok || !validCredentialText(ak, 128) || !validCredentialText(sk, 256) {
		s.unauthorized(w, "", "InvalidCredentials", "send the access key and secret key as HTTP Basic credentials")
		return nil, false
	}
	caller := &callerState{
		exchange: func(ctx context.Context, c *aistor.Client) (*session.Credentials, error) {
			return c.AssumeRole(ctx, ak, sk)
		},
		cacheKey: s.stsCache.accessKeyID(ak, sk), subject: "builtin:" + ak, username: ak,
	}
	if s.stsCache.anyValid(caller.cacheKey + "|") {
		return caller, true
	}
	// Not cached: this costs an STS call, and a wrong secret is a guess.
	if !s.allowLoginFor(w, r, "builtin:"+ak) {
		return nil, false
	}
	if !s.loginLimiter.allow(r.Context(), "ossie-key-ip:"+clientIP(r)) {
		tooMany(w, "too many attempts to authenticate; try again shortly")
		return nil, false
	}
	denied, unreachable := false, false
	for _, cl := range s.cfg.Clusters {
		creds, err := caller.exchange(r.Context(), s.clients[cl.ID])
		if err == nil {
			s.stsCache.put(caller.cacheKey+"|"+cl.ID, creds)
			return caller, true
		}
		if aistor.IsAuthFailure(err) {
			denied = true
		} else {
			unreachable = true
			s.log.Info("serving: sts exchange failed", "cluster", cl.ID, "err", err)
		}
	}
	actor := audit.Actor{Username: ak, Method: "builtin"} // not authenticated: global activity only
	if denied || !unreachable {
		s.noteFailure(r, "builtin:"+ak)
		s.recordAuth(r, actor, "ServingAccessKey", "denied", "invalid credentials")
		s.unauthorized(w, "", "InvalidCredentials", "the access key was not accepted")
		return nil, false
	}
	s.recordAuth(r, actor, "ServingAccessKey", "failure", "clusters unreachable")
	apierr.Write(w, http.StatusBadGateway, "ClusterUnavailable", "no AIStor cluster could be reached")
	return nil, false
}

// servingCredentials exchanges the caller's token or key for AIStor credentials.
func (s *Server) servingCredentials(r *http.Request, cluster string, force bool) (*session.Credentials, error) {
	b := callerFrom(r)
	if b == nil {
		return nil, catalog.ErrReauthenticate
	}
	client, ok := s.clients[cluster]
	if !ok {
		return nil, catalog.ErrClusterUnavailable
	}
	key := b.cacheKey + "|" + cluster
	if c := s.stsCache.get(key); c != nil && !force && c.Valid(time.Now(), credentialSkew) {
		return c, nil
	}
	creds, err := b.exchange(r.Context(), client)
	if err != nil {
		if aistor.IsAuthFailure(err) {
			// Accepted by another cluster but not this one: AIStor denies it here.
			return nil, &semantic.StoreError{Status: http.StatusForbidden, Type: "AccessDenied", Message: "this cluster does not accept your credentials"}
		}
		return nil, err
	}
	s.stsCache.put(key, creds)
	return creds, nil
}

func (s *Server) mountOssie(r chi.Router) {
	api := semantic.NewAPI(s.cfg.Semantic, &catalog.Deps{
		Clients:         s.clients,
		Credentials:     s.servingCredentials,
		StepUpSatisfied: func(*http.Request) bool { return false },
		RequestID:       requestID,
		MaxBodyBytes:    s.cfg.Limits.MaxBodyBytes,
		Log:             s.log,
	}, func(r *http.Request) string {
		if b := callerFrom(r); b != nil {
			return b.username
		}
		return ""
	})
	if s.oidc != nil {
		r.Get("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":                 strings.TrimSuffix(s.cfg.PublicURL().String(), "/") + "/ossie",
				"authorization_servers":    []string{s.cfg.Auth.OIDC.Issuer},
				"bearer_methods_supported": []string{"header"},
				"resource_name":            "AIStor Catalog semantic models (Apache Ossie)",
			})
		})
	}
	r.Route("/ossie", func(r chi.Router) {
		r.Get("/v1/schema", semantic.ServeSchema)
		r.With(s.publicValidation).Post("/v1/validate", api.ServeValidate)
		r.Group(func(r chi.Router) {
			r.Use(s.servingAuth)
			api.MountServing(r)
			r.HandleFunc("/mcp", api.HandleMCP(s.version))
		})
	})
}

// validatePerMinute is how many documents one address may validate a
// minute without credentials: a quarter of the per-caller serving limit, at
// least 10.
func validatePerMinute(c *config.Config) int {
	return max(c.Semantic.Serving.RequestsPerMinute/4, 10)
}

// publicValidation guards /ossie/v1/validate, which needs no credentials (it
// reads nothing and calls no cluster, so there is nothing to authorize): the
// same origin check as the other /ossie endpoints, the per-address serving
// limit, a stricter per-address validation limit, and a bound on concurrent
// validations, since each one costs CPU. Errors are RFC 9457 problems, as the
// Ossie REST API draft specifies.
func (s *Server) publicValidation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" && !s.checkOrigin(r) {
			semantic.WriteProblem(w, http.StatusForbidden, "OriginRejected", "cross-origin requests are not allowed")
			return
		}
		ip := clientIP(r)
		if !s.servingIPLimiter.allow(r.Context(), "ossie-ip:"+ip) || !s.validateLimiter.allow(r.Context(), "validate-ip:"+ip) {
			w.Header().Set("Retry-After", "10")
			semantic.WriteProblem(w, http.StatusTooManyRequests, "RateLimited", "too many validations; slow down")
			return
		}
		select {
		case s.validateSlots <- struct{}{}:
			defer func() { <-s.validateSlots }()
		default:
			w.Header().Set("Retry-After", "1")
			semantic.WriteProblem(w, http.StatusServiceUnavailable, "ServerBusy", "too many validations are running; try again shortly")
			return
		}
		next.ServeHTTP(w, r)
	})
}
