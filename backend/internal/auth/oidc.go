// Package auth wraps the OpenID Connect relying-party flow (authorization
// code + PKCE) used to sign users in before exchanging their token with
// AIStor STS for per-user credentials.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/arturborycki/aistore-ui/backend/internal/config"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

// discoveryRetry is how long a failed discovery is reported before retrying.
const discoveryRetry = 10 * time.Second

// OIDC lazily discovers the provider so the server can start before the IdP is reachable.
type OIDC struct {
	cfg         config.OIDC
	redirectURL string
	httpClient  *http.Client

	mu         sync.Mutex
	failedAt   time.Time // last failed discovery, to fail fast while the IdP is down
	failErr    error
	provider   *oidc.Provider
	verifier   *oidc.IDTokenVerifier
	oauth      *oauth2.Config
	endSession string
}

// NewOIDC prepares the relying party. With cfg.CAFile, the identity provider's
// certificate is verified against that bundle (in addition to system roots).
func NewOIDC(cfg config.OIDC, redirectURL string) (*OIDC, error) {
	o := &OIDC{cfg: cfg, redirectURL: redirectURL}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("oidc: read CA: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("oidc: no certificates in %s", cfg.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	o.httpClient = &http.Client{Transport: tr, Timeout: 15 * time.Second}
	return o, nil
}

// withClient makes go-oidc and oauth2 use the configured HTTP client. The
// returned context is not cancelled with the request, because the provider
// keeps it for fetching signing keys later.
func (o *OIDC) withClient(ctx context.Context) context.Context {
	base := context.WithoutCancel(ctx)
	base = context.WithValue(base, oauth2.HTTPClient, o.httpClient)
	return oidc.ClientContext(base, o.httpClient)
}

func (o *OIDC) init(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider != nil {
		return nil
	}
	// While the IdP is down, report the last failure for a few seconds instead
	// of making every request wait for a discovery timeout in turn.
	if !o.failedAt.IsZero() && time.Since(o.failedAt) < discoveryRetry {
		return o.failErr
	}
	ctx = o.withClient(ctx)
	discovery := o.cfg.Issuer
	if o.cfg.DiscoveryURL != "" {
		// Split-horizon deployments: discover through an internal URL while
		// still requiring tokens to carry the public issuer.
		ctx = oidc.InsecureIssuerURLContext(ctx, o.cfg.Issuer)
		discovery = o.cfg.DiscoveryURL
	}
	// No deadline on ctx: the provider keeps it for fetching keys later; the
	// HTTP client has its own timeout.
	p, err := oidc.NewProvider(ctx, discovery)
	if err != nil {
		o.failedAt, o.failErr = time.Now(), fmt.Errorf("oidc discovery: %w", err)
		return o.failErr
	}
	var extra struct {
		EndSession string `json:"end_session_endpoint"`
	}
	_ = p.Claims(&extra)
	o.provider = p
	o.verifier = p.Verifier(&oidc.Config{ClientID: o.cfg.ClientID})
	o.oauth = &oauth2.Config{
		ClientID:     o.cfg.ClientID,
		ClientSecret: o.cfg.ClientSecret,
		Endpoint:     p.Endpoint(),
		RedirectURL:  o.redirectURL,
		Scopes:       o.cfg.Scopes,
	}
	o.endSession = extra.EndSession
	return nil
}

// State is kept (sealed) in a short-lived cookie between login and callback.
type State struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	ReturnTo string `json:"r"`
	StepUp   bool   `json:"u,omitempty"`
	// SessionID binds a step-up to the session that started it. The IdP
	// redirect back is a cross-site navigation, so the SameSite=Strict session
	// cookie is not sent with the callback; the sealed state cookie (Lax) is.
	SessionID string    `json:"sid,omitempty"`
	Expires   time.Time `json:"e"`
}

func random() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// AuthURL starts a login. With stepUp the IdP is asked to re-authenticate the
// user interactively (prompt=login, max_age=0).
func (o *OIDC) AuthURL(ctx context.Context, returnTo string, stepUp bool, loginHint string) (string, *State, error) {
	if err := o.init(ctx); err != nil {
		return "", nil, err
	}
	st := &State{State: random(), Nonce: random(), Verifier: oauth2.GenerateVerifier(), ReturnTo: returnTo, StepUp: stepUp, Expires: time.Now().Add(10 * time.Minute)}
	opts := []oauth2.AuthCodeOption{oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier)}
	if stepUp {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
		if loginHint != "" {
			opts = append(opts, oauth2.SetAuthURLParam("login_hint", loginHint))
		}
	}
	return o.oauth.AuthCodeURL(st.State, opts...), st, nil
}

// Identity is the verified result of a login.
type Identity struct {
	User     session.User
	Tokens   session.OIDCTokens
	AuthTime time.Time
}

type claims struct {
	Subject  string `json:"sub"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	AuthTime int64  `json:"auth_time"`
	Nonce    string `json:"nonce"`
}

// Exchange completes the authorization code flow and verifies the ID token.
func (o *OIDC) Exchange(ctx context.Context, code string, st *State) (*Identity, error) {
	if err := o.init(ctx); err != nil {
		return nil, err
	}
	tok, err := o.oauth.Exchange(o.withClient(ctx), code, oauth2.VerifierOption(st.Verifier))
	if err != nil {
		return nil, fmt.Errorf("token exchange: %w", err)
	}
	return o.identityFromToken(ctx, tok, st.Nonce)
}

func (o *OIDC) identityFromToken(ctx context.Context, tok *oauth2.Token, nonce string) (*Identity, error) {
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		return nil, errors.New("provider returned no id_token")
	}
	idt, err := o.verifier.Verify(ctx, rawID)
	if err != nil {
		return nil, fmt.Errorf("verify id_token: %w", err)
	}
	var c claims
	if err := idt.Claims(&c); err != nil {
		return nil, err
	}
	if nonce != "" && c.Nonce != nonce {
		return nil, errors.New("id_token nonce mismatch")
	}
	var all map[string]any
	_ = idt.Claims(&all)
	user := session.User{
		Subject:     c.Subject,
		Username:    stringClaim(all, o.cfg.UsernameClaim),
		DisplayName: c.Name,
		Email:       c.Email,
		Groups:      listClaim(all, o.cfg.GroupsClaim),
		Method:      "oidc",
	}
	if user.Username == "" {
		user.Username = firstNonEmpty(c.Email, c.Subject)
	}
	id := &Identity{User: user, Tokens: session.OIDCTokens{IDToken: rawID, AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, Expiry: idt.Expiry}}
	if c.AuthTime > 0 {
		id.AuthTime = time.Unix(c.AuthTime, 0)
	}
	return id, nil
}

// Refresh uses the refresh token to obtain a fresh ID token.
func (o *OIDC) Refresh(ctx context.Context, t *session.OIDCTokens) (*Identity, error) {
	if err := o.init(ctx); err != nil {
		return nil, err
	}
	if t.RefreshToken == "" {
		return nil, errors.New("no refresh token")
	}
	src := o.oauth.TokenSource(o.withClient(ctx), &oauth2.Token{RefreshToken: t.RefreshToken, Expiry: time.Unix(1, 0)})
	tok, err := src.Token()
	if err != nil {
		return nil, fmt.Errorf("refresh: %w", err)
	}
	id, err := o.identityFromToken(ctx, tok, "")
	if err != nil {
		return nil, err
	}
	if id.Tokens.RefreshToken == "" {
		id.Tokens.RefreshToken = t.RefreshToken // provider did not rotate it
	}
	return id, nil
}

// EndSessionURL returns the RP-initiated logout URL, if the provider supports
// it. The ID token is added only with endSessionIdTokenHint; otherwise the
// user is identified by logout_hint (their username).
func (o *OIDC) EndSessionURL(ctx context.Context, idTokenHint, logoutHint, postLogout string) string {
	if !o.cfg.EndSessionRedirect || o.init(ctx) != nil || o.endSession == "" {
		return ""
	}
	u := o.endSession + "?client_id=" + queryEscape(o.cfg.ClientID) + "&post_logout_redirect_uri=" + queryEscape(postLogout)
	if o.cfg.EndSessionIDTokenHint && idTokenHint != "" {
		u += "&id_token_hint=" + queryEscape(idTokenHint)
	} else if logoutHint != "" {
		u += "&logout_hint=" + queryEscape(logoutHint)
	}
	return u
}

// STSToken selects the token presented to AssumeRoleWithWebIdentity.
func (o *OIDC) STSToken(t *session.OIDCTokens) string {
	if o.cfg.STSToken == "access_token" {
		return t.AccessToken
	}
	return t.IDToken
}

// Bearer is an identity proven by a bearer token (an OIDC ID or access token
// in JWT form) presented to the API by a tool or agent.
type Bearer struct {
	Subject  string
	Username string
	Expiry   time.Time
}

// VerifyBearer checks a JWT bearer token: signature (provider keys), issuer,
// expiry, and that its audience includes one of audiences (default: the
// client ID). Opaque (non-JWT) access tokens are not accepted.
func (o *OIDC) VerifyBearer(ctx context.Context, token string, audiences []string) (*Bearer, error) {
	if err := o.init(ctx); err != nil {
		return nil, err
	}
	if len(audiences) == 0 {
		audiences = []string{o.cfg.ClientID}
	}
	v := o.provider.Verifier(&oidc.Config{SkipClientIDCheck: true})
	idt, err := v.Verify(o.withClient(ctx), token)
	if err != nil {
		return nil, err
	}
	ok := false
	for _, a := range idt.Audience {
		for _, want := range audiences {
			ok = ok || a == want
		}
	}
	if !ok {
		return nil, fmt.Errorf("token audience %v is not accepted", idt.Audience)
	}
	claims := map[string]any{}
	_ = idt.Claims(&claims)
	b := &Bearer{Subject: idt.Subject, Expiry: idt.Expiry}
	for _, k := range []string{o.cfg.UsernameClaim, "preferred_username", "email", "client_id", "azp"} {
		if s, _ := claims[k].(string); k != "" && s != "" {
			b.Username = s
			break
		}
	}
	if b.Username == "" {
		b.Username = idt.Subject
	}
	return b, nil
}
