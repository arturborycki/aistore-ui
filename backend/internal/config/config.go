// Package config loads and validates the server configuration.
//
// Configuration is read from a YAML file (path in AISTOR_UI_CONFIG, default
// /etc/aistor-ui/config.yaml). ${VAR} references are expanded from the
// environment before parsing, and every secret can alternatively be supplied
// through a *File field so that secrets never have to live in the YAML itself.
package config

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server   Server    `yaml:"server"`
	Session  Session   `yaml:"session"`
	Auth     Auth      `yaml:"auth"`
	Clusters []Cluster `yaml:"clusters"`
	Audit    Audit     `yaml:"audit"`
	Limits   Limits    `yaml:"limits"`
	Semantic Semantic  `yaml:"semantic"`
	Load     DataLoad  `yaml:"load"`
}

// DataLoad configures loading CSV and Parquet files into tables from the browser
// (docs/DATA_LOADING.md). Every write uses the signed-in user's credentials.
type DataLoad struct {
	Enabled bool `yaml:"enabled"`
	// MaxBytes is the largest upload, as sent (compressed size). Default 512 MiB.
	MaxBytes int64 `yaml:"maxBytes"`
	// Concurrency is how many loads may run at once in this process (default
	// 2). A load that finds no free slot is refused with 429, not queued.
	Concurrency int `yaml:"concurrency"`
	// PerUserPerHour limits how many loads one user may start per hour (default 30).
	PerUserPerHour int `yaml:"perUserPerHour"`
	// Timeout bounds a whole load request (default 30m).
	Timeout time.Duration `yaml:"timeout"`
	// MaxColumns bounds the columns of an uploaded file (default 1000).
	MaxColumns int `yaml:"maxColumns"`
	// MaxPartitions bounds the distinct partitions one load may write
	// (default 32); each open partition costs writer memory.
	MaxPartitions int `yaml:"maxPartitions"`
}

// Semantic configures Apache Ossie semantic models, stored as objects in a
// bucket on each cluster and read/written with the user's own credentials.
type Semantic struct {
	Enabled bool   `yaml:"enabled"`
	Bucket  string `yaml:"bucket"`
	// MaxModelBytes bounds a model document (default 1 MiB).
	MaxModelBytes int `yaml:"maxModelBytes"`
	// CatalogAliases maps a warehouse to the catalog name engines use for it,
	// for dataset `source` values (default: the warehouse name).
	CatalogAliases map[string]string `yaml:"catalogAliases"`
	// MaxScan bounds how many model objects a search, usage check or index reads.
	MaxScan int `yaml:"maxScan"`
	// SpecVersion is the Apache Ossie version of new models: 0.3.0.dev0
	// (default) or 0.2.0.dev0. Existing models keep the version they have.
	SpecVersion string `yaml:"specVersion"`
	// Serving exposes read-only /ossie/v1 and an MCP endpoint to tools and
	// agents authenticating with OIDC bearer tokens or AIStor access keys.
	Serving SemanticServing `yaml:"serving"`
}

type SemanticServing struct {
	Enabled bool `yaml:"enabled"`
	// AccessKeys accepts AIStor access keys (HTTP Basic, over HTTPS): each is
	// exchanged with STS AssumeRole like the access-key sign-in, so the
	// key's own policy decides what it may read.
	AccessKeys bool `yaml:"accessKeys"`
	// Audiences accepted in bearer tokens (default: the OIDC client ID).
	Audiences []string `yaml:"audiences"`
	// RequestsPerMinute per token subject or access key (default 120).
	RequestsPerMinute int `yaml:"requestsPerMinute"`
}

type Server struct {
	Listen        string `yaml:"listen"`        // e.g. ":8080"
	MetricsListen string `yaml:"metricsListen"` // e.g. ":9090"; empty disables
	PublicURL     string `yaml:"publicUrl"`     // externally visible origin, e.g. https://catalog.example.com
	TrustProxy    bool   `yaml:"trustProxy"`    // honour X-Forwarded-For for client IPs
	// ProxyHops is how many trusted proxies append to X-Forwarded-For (default
	// 1). The client IP is the entry that many places from the right; entries
	// further left are whatever the client sent.
	ProxyHops   int    `yaml:"proxyHops"`
	TLSCertFile string `yaml:"tlsCertFile"` // optional: terminate TLS in-process
	TLSKeyFile  string `yaml:"tlsKeyFile"`
	// TLSSelfSigned creates a self-signed certificate at tlsCertFile/tlsKeyFile
	// when none is there (or a previously generated one no longer fits), for
	// appliances such as a NAS where no certificate is at hand.
	TLSSelfSigned bool     `yaml:"tlsSelfSigned"`
	ExtraOrigins  []string `yaml:"extraOrigins"` // additional origins allowed for state-changing requests

	publicURL *url.URL
}

type Session struct {
	Store          string        `yaml:"store"` // "memory" or a redis:// / rediss:// URL
	Keys           []Key         `yaml:"keys"`  // first key encrypts, all keys decrypt
	IdleTimeout    time.Duration `yaml:"idleTimeout"`
	AbsoluteTTL    time.Duration `yaml:"absoluteTimeout"`
	StepUpValidFor time.Duration `yaml:"stepUpValidFor"`
	CookieName     string        `yaml:"cookieName"` // derived from PublicURL when empty
}

type Key struct {
	ID    string `yaml:"id"`
	Value string `yaml:"value"` // base64 or hex encoded 32 bytes
	File  string `yaml:"file"`
	// Generate creates a random key in File when the file does not exist yet
	// (and keeps it there), so an appliance install needs no key from the user.
	Generate bool `yaml:"generate"`

	bytes []byte
}

func (k Key) Bytes() []byte { return k.bytes }

type Auth struct {
	OIDC    OIDC    `yaml:"oidc"`
	LDAP    LDAP    `yaml:"ldap"`
	Builtin Builtin `yaml:"builtin"`
	// AdminGroups lists IdP groups whose members may see everyone's activity.
	AdminGroups []string `yaml:"adminGroups"`
	// AdminUsers lists users with the same privilege, by sign-in method:
	// "ldap:alice", "builtin:ACCESSKEY" or "oidc:alice". A bare name works only
	// when a single sign-in method is enabled.
	AdminUsers []string `yaml:"adminUsers"`
}

type OIDC struct {
	Enabled bool `yaml:"enabled"`
	// CAFile adds a PEM bundle to trust when talking to the identity provider.
	CAFile           string   `yaml:"caFile"`
	DisplayName      string   `yaml:"displayName"`
	Issuer           string   `yaml:"issuer"`
	DiscoveryURL     string   `yaml:"discoveryUrl"` // optional split-horizon discovery base (issuer is still enforced on tokens)
	ClientID         string   `yaml:"clientId"`
	ClientSecret     string   `yaml:"clientSecret"`
	ClientSecretFile string   `yaml:"clientSecretFile"`
	Scopes           []string `yaml:"scopes"`
	GroupsClaim      string   `yaml:"groupsClaim"`
	UsernameClaim    string   `yaml:"usernameClaim"`
	// STSToken selects which token is presented to AssumeRoleWithWebIdentity: "id_token" (default) or "access_token".
	STSToken string `yaml:"stsToken"`
	// EndSessionRedirect enables RP-initiated logout when the provider supports it.
	EndSessionRedirect bool `yaml:"endSessionRedirect"`
	// EndSessionIDTokenHint adds id_token_hint to the logout URL, for providers
	// that require it. The browser then carries the ID token in a URL (history,
	// IdP logs) while it is still valid, so it is off by default.
	EndSessionIDTokenHint bool `yaml:"endSessionIdTokenHint"`
}

type LDAP struct {
	Enabled     bool   `yaml:"enabled"`
	DisplayName string `yaml:"displayName"`
}

type Builtin struct {
	Enabled bool `yaml:"enabled"`
}

type Cluster struct {
	ID          string        `yaml:"id"`
	Name        string        `yaml:"name"`
	Endpoint    string        `yaml:"endpoint"`    // https://aistor.example.net:9000
	STSEndpoint string        `yaml:"stsEndpoint"` // defaults to Endpoint
	Region      string        `yaml:"region"`
	CAFile      string        `yaml:"caFile"`
	STSDuration time.Duration `yaml:"stsDuration"`
	// InsecureSkipVerify is only honoured when the binary is built with the "devtls" tag.
	InsecureSkipVerify bool          `yaml:"insecureSkipVerify"`
	Timeout            time.Duration `yaml:"timeout"`
	// DisableDoubleEncoding signs the canonical URI without the second round of
	// percent-encoding that AWS applies for non-S3 services. Leave false unless
	// multi-level namespaces fail with SignatureDoesNotMatch.
	DisableDoubleEncoding bool `yaml:"disableDoubleEncoding"`
}

type Audit struct {
	WebhookURL string `yaml:"webhookUrl"`
	// WebhookSecret signs every webhook delivery (HMAC-SHA256); use WebhookSecretFile to keep it out of the YAML.
	WebhookSecret     string `yaml:"webhookSecret"`
	WebhookSecretFile string `yaml:"webhookSecretFile"`
	// Retain is the number of audit events kept per user (and globally) for the in-app activity view.
	Retain int `yaml:"retain"`
}

type Limits struct {
	RequestsPerMinute int   `yaml:"requestsPerMinute"` // per session
	LoginPerMinute    int   `yaml:"loginPerMinute"`    // per client IP
	MaxBodyBytes      int64 `yaml:"maxBodyBytes"`
	PreviewMaxRows    int   `yaml:"previewMaxRows"`
}

var (
	clusterIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	bucketRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

// Load reads the configuration from path, or from an environment variable
// when path is "env:NAME" (for platforms that cannot mount a file into a
// read-only container, such as TrueNAS apps).
func Load(path string) (*Config, error) {
	if name, ok := strings.CutPrefix(path, "env:"); ok {
		raw := os.Getenv(name)
		if strings.TrimSpace(raw) == "" {
			return nil, fmt.Errorf("read config: environment variable %s is empty", name)
		}
		// The variable holding the YAML is not itself a setting.
		environ := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
		return parse([]byte(raw), environ)
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && hasConfigEnv(os.Environ()) {
		// No file: the configuration comes from AISTOR_UI_* variables alone.
		raw, err = nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(raw)
}

// Parse expands environment references, decodes YAML, applies AISTOR_UI_*
// variables, then defaults, and validates.
func Parse(raw []byte) (*Config, error) {
	return parse(raw, os.Environ())
}

func parse(raw []byte, environ []string) (*Config, error) {
	// Variables the file references as ${VAR} are inputs to the file, not settings.
	referenced := map[string]bool{}
	expanded := expandEnv(string(raw), func(name string) string {
		referenced[name] = true
		return os.Getenv(name)
	})
	environ = slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return referenced[k]
	})
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(expanded))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := applyEnv(&c, environ); err != nil {
		return nil, err
	}
	c.applyDefaults()
	// Report every problem at once, so a first install shows all missing settings.
	if err := errors.Join(c.validate(), c.resolveSecrets()); err != nil {
		return nil, err
	}
	return &c, nil
}

var envRefRe = regexp.MustCompile(`\$\$|\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv replaces ${NAME} with get(NAME) and $$ with $. Any other $ is kept
// as written, so a secret such as "pa$word" survives.
func expandEnv(s string, get func(string) string) string {
	return envRefRe.ReplaceAllStringFunc(s, func(m string) string {
		if m == "$$" {
			return "$"
		}
		return get(m[2 : len(m)-1])
	})
}

func (c *Config) applyDefaults() {
	if c.Server.Listen == "" {
		c.Server.Listen = ":8080"
	}
	if c.Server.ProxyHops == 0 {
		c.Server.ProxyHops = 1
	}
	if c.Session.Store == "" {
		c.Session.Store = "memory"
	}
	if c.Session.IdleTimeout == 0 {
		c.Session.IdleTimeout = 30 * time.Minute
	}
	if c.Session.AbsoluteTTL == 0 {
		c.Session.AbsoluteTTL = 12 * time.Hour
	}
	if c.Session.StepUpValidFor == 0 {
		c.Session.StepUpValidFor = 5 * time.Minute
	}
	if c.Auth.OIDC.DisplayName == "" {
		c.Auth.OIDC.DisplayName = "Single sign-on"
	}
	if len(c.Auth.OIDC.Scopes) == 0 {
		c.Auth.OIDC.Scopes = []string{"openid", "profile", "email"}
	}
	if c.Auth.OIDC.GroupsClaim == "" {
		c.Auth.OIDC.GroupsClaim = "groups"
	}
	if c.Auth.OIDC.UsernameClaim == "" {
		c.Auth.OIDC.UsernameClaim = "preferred_username"
	}
	if c.Auth.OIDC.STSToken == "" {
		c.Auth.OIDC.STSToken = "id_token"
	}
	if c.Auth.LDAP.DisplayName == "" {
		c.Auth.LDAP.DisplayName = "Directory (LDAP)"
	}
	for i := range c.Clusters {
		cl := &c.Clusters[i]
		if cl.STSEndpoint == "" {
			cl.STSEndpoint = cl.Endpoint
		}
		if cl.Region == "" {
			cl.Region = "us-east-1"
		}
		if cl.STSDuration == 0 {
			cl.STSDuration = time.Hour
		}
		if cl.Timeout == 0 {
			cl.Timeout = 30 * time.Second
		}
		if cl.Name == "" {
			cl.Name = cl.ID
		}
	}
	if c.Semantic.MaxModelBytes == 0 {
		c.Semantic.MaxModelBytes = 1 << 20
	}
	if c.Semantic.MaxScan == 0 {
		c.Semantic.MaxScan = 200
	}
	if c.Semantic.Serving.RequestsPerMinute == 0 {
		c.Semantic.Serving.RequestsPerMinute = 120
	}
	if c.Audit.Retain == 0 {
		c.Audit.Retain = 500
	}
	if c.Load.MaxBytes == 0 {
		c.Load.MaxBytes = 512 << 20
	}
	if c.Load.Concurrency == 0 {
		c.Load.Concurrency = 2
	}
	if c.Load.PerUserPerHour == 0 {
		c.Load.PerUserPerHour = 30
	}
	if c.Load.Timeout == 0 {
		c.Load.Timeout = 30 * time.Minute
	}
	if c.Load.MaxColumns == 0 {
		c.Load.MaxColumns = 1000
	}
	if c.Load.MaxPartitions == 0 {
		c.Load.MaxPartitions = 32
	}
	if c.Limits.RequestsPerMinute == 0 {
		c.Limits.RequestsPerMinute = 600
	}
	if c.Limits.LoginPerMinute == 0 {
		c.Limits.LoginPerMinute = 10
	}
	if c.Limits.MaxBodyBytes == 0 {
		c.Limits.MaxBodyBytes = 2 << 20
	}
	if c.Limits.PreviewMaxRows == 0 || c.Limits.PreviewMaxRows > 1000 {
		c.Limits.PreviewMaxRows = 1000
	}
}

func readSecretFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secret file %s: %w", path, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func (c *Config) resolveSecrets() error {
	if c.Audit.WebhookSecretFile != "" {
		s, err := readSecretFile(c.Audit.WebhookSecretFile)
		if err != nil {
			return err
		}
		c.Audit.WebhookSecret = s
	}
	if c.Auth.OIDC.ClientSecretFile != "" {
		s, err := readSecretFile(c.Auth.OIDC.ClientSecretFile)
		if err != nil {
			return err
		}
		c.Auth.OIDC.ClientSecret = s
	}
	for i := range c.Session.Keys {
		k := &c.Session.Keys[i]
		val := k.Value
		if k.Generate {
			if k.File == "" {
				return fmt.Errorf("session key %q: generate needs a file to keep the key in", k.ID)
			}
			if err := generateKeyFile(k.File); err != nil {
				return fmt.Errorf("session key %q: %w", k.ID, err)
			}
		}
		if k.File != "" {
			s, err := readSecretFile(k.File)
			if err != nil {
				return err
			}
			val = s
		}
		b, err := decodeKey(val)
		if err != nil {
			return fmt.Errorf("session key %q: %w", k.ID, err)
		}
		k.bytes = b
	}
	return nil
}

func decodeKey(v string) ([]byte, error) {
	v = strings.TrimSpace(v)
	if b, err := hex.DecodeString(v); err == nil && len(b) == 32 {
		return b, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(v); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	if len(v) >= 32 {
		// Accept a long passphrase by hashing it; warn-worthy but usable.
		h := sha256.Sum256([]byte(v))
		return h[:], nil
	}
	return nil, errors.New("must be 32 bytes (hex or base64) or a passphrase of at least 32 characters")
}

func (c *Config) validate() error {
	var errs []error
	if c.Semantic.Enabled {
		if !bucketRe.MatchString(c.Semantic.Bucket) {
			errs = append(errs, errors.New("semantic.bucket must be a valid bucket name (3-63 lowercase letters, digits, dots and hyphens)"))
		}
		if c.Semantic.MaxModelBytes < 1024 || c.Semantic.MaxModelBytes > 16<<20 {
			errs = append(errs, errors.New("semantic.maxModelBytes must be between 1 KiB and 16 MiB"))
		}
		// Keep in step with semantic.SupportedVersions.
		if v := c.Semantic.SpecVersion; v != "" && v != "0.3.0.dev0" && v != "0.2.0.dev0" {
			errs = append(errs, fmt.Errorf("semantic.specVersion must be 0.3.0.dev0 or 0.2.0.dev0, not %q", v))
		}
	}
	if c.Semantic.Serving.Enabled {
		if !c.Semantic.Enabled {
			errs = append(errs, errors.New("semantic.serving requires semantic.enabled"))
		}
		if !c.Auth.OIDC.Enabled && !c.Semantic.Serving.AccessKeys {
			errs = append(errs, errors.New("semantic.serving needs a way to authenticate callers: enable auth.oidc (bearer tokens) or semantic.serving.accessKeys"))
		}
	}
	if c.Server.PublicURL == "" {
		errs = append(errs, errors.New("server.publicUrl is required"))
	} else {
		u, err := url.Parse(c.Server.PublicURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			errs = append(errs, errors.New("server.publicUrl must be an absolute http(s) URL"))
		} else {
			u.Path = strings.TrimSuffix(u.Path, "/")
			c.Server.publicURL = u
			if u.Scheme == "http" && !isLoopback(u.Hostname()) {
				errs = append(errs, errors.New("server.publicUrl must use https unless it is a loopback address"))
			}
		}
	}
	if c.Semantic.Serving.Enabled && c.Semantic.Serving.AccessKeys && c.Server.publicURL != nil &&
		c.Server.publicURL.Scheme != "https" && !isLoopback(c.Server.publicURL.Hostname()) {
		errs = append(errs, errors.New("semantic.serving.accessKeys sends secret keys with every request, so server.publicUrl must use https"))
	}
	// Forms may hand over "https://nas:30443/"; the Origin header never has a
	// path or a default port.
	for i, o := range c.Server.ExtraOrigins {
		u, err := url.Parse(o)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			errs = append(errs, fmt.Errorf("server.extraOrigins: %q is not an http(s) URL", o))
			continue
		}
		c.Server.ExtraOrigins[i] = originOf(u)
	}
	errs = append(errs, c.validateRanges()...)
	if (c.Server.TLSCertFile == "") != (c.Server.TLSKeyFile == "") {
		errs = append(errs, errors.New("server.tlsCertFile and server.tlsKeyFile must be set together"))
	}
	if c.Server.TLSSelfSigned && c.Server.TLSCertFile == "" {
		errs = append(errs, errors.New("server.tlsSelfSigned needs tlsCertFile and tlsKeyFile (where to keep the certificate)"))
	}
	if len(c.Session.Keys) == 0 {
		errs = append(errs, errors.New("session.keys: at least one encryption key is required"))
	}
	seen := map[string]bool{}
	for _, k := range c.Session.Keys {
		if k.ID == "" || seen[k.ID] {
			errs = append(errs, errors.New("session.keys: every key needs a unique id"))
		}
		seen[k.ID] = true
	}
	if !c.Auth.OIDC.Enabled && !c.Auth.LDAP.Enabled && !c.Auth.Builtin.Enabled {
		errs = append(errs, errors.New("auth: enable at least one of oidc, ldap, builtin"))
	}
	if c.Auth.OIDC.Enabled {
		if c.Auth.OIDC.Issuer == "" || c.Auth.OIDC.ClientID == "" {
			errs = append(errs, errors.New("auth.oidc: issuer and clientId are required"))
		}
		if c.Auth.OIDC.STSToken != "id_token" && c.Auth.OIDC.STSToken != "access_token" {
			errs = append(errs, errors.New("auth.oidc.stsToken must be id_token or access_token"))
		}
	}
	if len(c.Clusters) == 0 {
		errs = append(errs, errors.New("clusters: at least one cluster is required"))
	}
	ids := map[string]bool{}
	for _, cl := range c.Clusters {
		if !clusterIDRe.MatchString(cl.ID) || ids[cl.ID] {
			errs = append(errs, fmt.Errorf("clusters: id %q must be unique and match %s", cl.ID, clusterIDRe))
		}
		ids[cl.ID] = true
		eps := []string{cl.Endpoint}
		if cl.STSEndpoint != cl.Endpoint {
			eps = append(eps, cl.STSEndpoint)
		}
		for _, e := range eps {
			u, err := url.Parse(e)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") {
				errs = append(errs, fmt.Errorf("clusters[%s]: endpoint %q must be scheme://host[:port]", cl.ID, e))
			}
		}
	}
	return errors.Join(errs...)
}

// minSTSDuration is the shortest credential lifetime AIStor STS grants.
const minSTSDuration = 15 * time.Minute

// validateRanges rejects negative and out-of-range numbers.
func (c *Config) validateRanges() []error {
	var errs []error
	nonNeg := map[string]int64{
		"server.proxyHops":                   int64(c.Server.ProxyHops),
		"session.idleTimeout":                int64(c.Session.IdleTimeout),
		"session.absoluteTimeout":            int64(c.Session.AbsoluteTTL),
		"session.stepUpValidFor":             int64(c.Session.StepUpValidFor),
		"audit.retain":                       int64(c.Audit.Retain),
		"limits.requestsPerMinute":           int64(c.Limits.RequestsPerMinute),
		"limits.loginPerMinute":              int64(c.Limits.LoginPerMinute),
		"limits.maxBodyBytes":                c.Limits.MaxBodyBytes,
		"limits.previewMaxRows":              int64(c.Limits.PreviewMaxRows),
		"semantic.maxScan":                   int64(c.Semantic.MaxScan),
		"semantic.serving.requestsPerMinute": int64(c.Semantic.Serving.RequestsPerMinute),
		"load.maxBytes":                      c.Load.MaxBytes,
		"load.concurrency":                   int64(c.Load.Concurrency),
		"load.perUserPerHour":                int64(c.Load.PerUserPerHour),
		"load.timeout":                       int64(c.Load.Timeout),
		"load.maxColumns":                    int64(c.Load.MaxColumns),
		"load.maxPartitions":                 int64(c.Load.MaxPartitions),
	}
	for k, v := range nonNeg {
		if v < 0 {
			errs = append(errs, fmt.Errorf("%s must not be negative", k))
		}
	}
	if l := c.Load; l.Enabled {
		if l.MaxBytes < 1<<20 || l.MaxBytes > 64<<30 {
			errs = append(errs, errors.New("load.maxBytes must be between 1 MiB and 64 GiB"))
		}
		if l.Concurrency < 1 || l.Concurrency > 64 {
			errs = append(errs, errors.New("load.concurrency must be between 1 and 64"))
		}
		if l.Timeout < time.Minute || l.Timeout > 24*time.Hour {
			errs = append(errs, errors.New("load.timeout must be between 1m and 24h"))
		}
		if l.MaxColumns < 1 || l.MaxColumns > 10000 {
			errs = append(errs, errors.New("load.maxColumns must be between 1 and 10000"))
		}
		if l.MaxPartitions < 1 || l.MaxPartitions > 1000 {
			errs = append(errs, errors.New("load.maxPartitions must be between 1 and 1000"))
		}
	}
	if c.Session.IdleTimeout > c.Session.AbsoluteTTL && c.Session.AbsoluteTTL > 0 {
		errs = append(errs, errors.New("session.idleTimeout must not exceed session.absoluteTimeout"))
	}
	for _, cl := range c.Clusters {
		if cl.STSDuration < minSTSDuration {
			errs = append(errs, fmt.Errorf("clusters[%s].stsDuration must be at least %s (the shortest AIStor STS grants)", cl.ID, minSTSDuration))
		}
		if cl.Timeout < 0 {
			errs = append(errs, fmt.Errorf("clusters[%s].timeout must not be negative", cl.ID))
		}
	}
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return errs
}

// PublicURL returns the parsed public URL.
func (c *Config) PublicURL() *url.URL { u := *c.Server.publicURL; return &u }

// SecureCookies reports whether cookies must carry the Secure attribute.
func (c *Config) SecureCookies() bool {
	return c.Server.publicURL.Scheme == "https" || isLoopback(c.Server.publicURL.Hostname())
}

// CookieName returns the session cookie name. The __Host- prefix is used when
// cookies are secure, pinning the cookie to this exact host and path "/".
func (c *Config) CookieName() string {
	if c.Session.CookieName != "" {
		return c.Session.CookieName
	}
	if c.SecureCookies() {
		return "__Host-aistor_sid"
	}
	return "aistor_sid"
}

// AllowedOrigins returns the origins accepted for state-changing requests.
func (c *Config) AllowedOrigins() []string {
	out := []string{originOf(c.Server.publicURL)}
	out = append(out, c.Server.ExtraOrigins...)
	return out
}

// originOf returns u as browsers send it in the Origin header: scheme and host
// only, without a default port.
func originOf(u *url.URL) string {
	host := u.Host
	if p := u.Port(); (u.Scheme == "https" && p == "443") || (u.Scheme == "http" && p == "80") {
		host = strings.TrimSuffix(host, ":"+p)
	}
	return u.Scheme + "://" + host
}

func (c *Config) Cluster(id string) (*Cluster, bool) {
	for i := range c.Clusters {
		if c.Clusters[i].ID == id {
			return &c.Clusters[i], true
		}
	}
	return nil, false
}

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost")
}

// generateKeyFile writes 32 random bytes (base64) to path unless it exists.
func generateKeyFile(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create key directory (is it writable?): %w", err)
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil // created concurrently
		}
		return fmt.Errorf("create key file (is the directory writable?): %w", err)
	}
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(b) + "\n"); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// hasConfigEnv reports whether any AISTOR_UI_* configuration variable is set.
func hasConfigEnv(environ []string) bool {
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, EnvPrefix) && !slices.Contains(envNotConfig, k) {
			return true
		}
	}
	return false
}
