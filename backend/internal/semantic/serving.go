package semantic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/go-chi/chi/v5"

	"github.com/arturborycki/aistore-ui/backend/internal/apierr"
	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
)

// Serving exposes models read-only to tools and agents: a REST API under
// /ossie/v1 and an MCP server at /ossie/mcp. Authentication (bearer tokens)
// is applied by the caller; every read uses the caller's own credentials.

// ModelURL is the REST path of a model.
func ModelURL(cluster, wh string, ns []string, model string) string {
	return fmt.Sprintf("/ossie/v1/models/%s/%s/%s/%s", url.PathEscape(cluster), url.PathEscape(wh), url.PathEscape(strings.Join(ns, "\x1f")), url.PathEscape(model))
}

// MountServing registers the REST routes (relative to /ossie).
func (a *API) MountServing(r chi.Router) {
	r.Get("/v1/models", a.handleIndex)
	r.Get("/v1/models/{cluster}/{wh}/{ns}/{model}", a.handleServeModel)
	r.Get("/v1/search", a.handleServeSearch)
}

// ServeSchema returns the embedded Ossie JSON Schema (public): the newest
// version, or ?version=<spec version>.
func ServeSchema(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query().Get("version")
	if v == "" {
		v = SpecVersion
	}
	b, ok := SchemaFor(v)
	if !ok {
		apierr.Write(w, http.StatusNotFound, "UnsupportedVersion", "supported versions: "+strings.Join(SupportedVersions, ", "))
		return
	}
	w.Header().Set("Content-Type", "application/schema+json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(b)
}

// IndexEntry is one model in the index.
type IndexEntry struct {
	ID          string   `json:"id"`
	Cluster     string   `json:"cluster"`
	Warehouse   string   `json:"warehouse"`
	Namespace   []string `json:"namespace"`
	Name        string   `json:"name"`
	SpecVersion string   `json:"specVersion"`
	Description string   `json:"description,omitempty"`
	Datasets    []string `json:"datasets"`
	Metrics     []string `json:"metrics,omitempty"`
	URL         string   `json:"url"`
}

func (a *API) clusters() []string {
	out := make([]string, 0, len(a.Deps.Clients))
	for c := range a.Deps.Clients {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// scanAll scans every cluster (or only one). A cluster that fails is reported
// in errs by ID; if every scanned cluster fails, err is the first failure, so
// expired or rejected credentials are not mistaken for "no models".
func (a *API) scanAll(req *http.Request, only string, each func(cluster string, models []scanned)) (truncated bool, errs map[string]string, err error) {
	scanned := 0
	for _, c := range a.clusters() {
		if only != "" && c != only {
			continue
		}
		scanned++
		models, tr, e := a.ScanCluster(withCluster(req, c), c, a.Deps.Clients[c])
		if e != nil {
			if err == nil {
				err = e
			}
			if errs == nil {
				errs = map[string]string{}
			}
			_, _, errs[c] = errorText(e)
			continue
		}
		truncated = truncated || tr
		each(c, models)
	}
	if only != "" && scanned == 0 {
		return false, nil, &StoreError{Status: http.StatusNotFound, Type: "NoSuchCluster", Message: "unknown cluster"}
	}
	if len(errs) < scanned {
		err = nil
	}
	return truncated, errs, err
}

// errorText returns the status, code and message reported for err.
func errorText(err error) (int, string, string) {
	var se *StoreError
	if errors.As(err, &se) {
		return se.Status, se.Type, se.Message
	}
	return catalog.ClassifyTransportErr(err)
}

// index lists every model the caller may read, optionally on one cluster.
func (a *API) index(req *http.Request, only string) ([]IndexEntry, bool, map[string]string, error) {
	out := []IndexEntry{}
	truncated, errs, err := a.scanAll(req, only, func(c string, models []scanned) {
		for _, s := range models {
			e := IndexEntry{ID: fmt.Sprintf("%s/%s/%s/%s", c, s.WH, strings.Join(s.NS, "."), s.Name), Cluster: c, Warehouse: s.WH, Namespace: s.NS, Name: s.Name, SpecVersion: s.Model.Version, Description: s.Model.Description, URL: ModelURL(c, s.WH, s.NS, s.Name)}
			for _, d := range s.Model.Datasets {
				e.Datasets = append(e.Datasets, d.Name)
			}
			for _, m := range s.Model.Metrics {
				e.Metrics = append(e.Metrics, m.Name)
			}
			for _, d := range s.Model.Datasets {
				for _, m := range d.Metrics {
					e.Metrics = append(e.Metrics, d.Name+"."+m.Name)
				}
			}
			out = append(out, e)
		}
	})
	return out, truncated, errs, err
}

// withCluster sets the chi "cluster" URL parameter for handlers reused outside their route.
func withCluster(req *http.Request, cluster string) *http.Request {
	rc := chi.NewRouteContext()
	if cur := chi.RouteContext(req.Context()); cur != nil {
		for i, k := range cur.URLParams.Keys {
			if k != "cluster" {
				rc.URLParams.Add(k, cur.URLParams.Values[i])
			}
		}
	}
	rc.URLParams.Add("cluster", cluster)
	return req.WithContext(contextWithRoute(req, rc))
}

func (a *API) handleIndex(w http.ResponseWriter, req *http.Request) {
	entries, truncated, errs, err := a.index(req, req.URL.Query().Get("cluster"))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	out := map[string]any{"specVersion": SpecVersion, "specVersions": SupportedVersions, "models": entries, "truncated": truncated}
	if len(errs) > 0 {
		out["clusterErrors"] = errs
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) handleServeModel(w http.ResponseWriter, req *http.Request) {
	t, err := a.target(req)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	q := req.URL.Query()
	spec := q.Get("spec")
	if spec != "" && !Supported(spec) {
		apierr.Write(w, http.StatusBadRequest, "UnsupportedVersion", "spec must be one of "+strings.Join(SupportedVersions, ", "))
		return
	}
	obj, err := a.Store.Get(req, t.cluster, t.client, t.key(), q.Get("version"), a.Cfg.MaxModelBytes)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	format := q.Get("format")
	wantJSON := format == "json" || (format == "" && strings.Contains(req.Header.Get("Accept"), "application/json"))
	body, ctype, notes, err := a.render(obj.Body, wantJSON, spec)
	if err != nil {
		a.writeErr(w, err)
		return
	}
	if len(notes) > 0 {
		w.Header().Set(ConversionWarningsHeader, warningsHeader(notes))
		w.Header().Set(ConversionWarningCountHeader, strconv.Itoa(len(notes)))
	}
	// The ETag names the representation: the stored object and the conversion.
	etag := `"` + obj.ETag + `"`
	if wantJSON || spec != "" {
		etag = `"` + obj.ETag + "-" + map[bool]string{true: "json", false: "yaml"}[wantJSON] + spec + `"`
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Vary", "Accept")
	if inm := req.Header.Get("If-None-Match"); inm != "" && (inm == etag || (etag == `"`+obj.ETag+`"` && inm == obj.ETag)) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", ctype)
	_, _ = w.Write(body)
}

// Headers of a converted model (?spec=) when the conversion changed more
// than names: a JSON array of {path, message} (ASCII only, at most
// maxWarningsHeader bytes, so it may hold only the first warnings), and the
// total number of warnings.
const (
	ConversionWarningsHeader     = "Ossie-Conversion-Warnings"
	ConversionWarningCountHeader = "Ossie-Conversion-Warning-Count"
	maxWarningsHeader            = 4096
)

// conversionWarning is a conversion note as served: where and what.
type conversionWarning struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func conversionWarnings(ps []Problem) []conversionWarning {
	out := make([]conversionWarning, len(ps))
	for i, p := range ps {
		out[i] = conversionWarning{Path: p.Path, Message: p.Message}
	}
	return out
}

// warningsHeader encodes notes as an ASCII JSON array that fits in
// maxWarningsHeader bytes, dropping the warnings that do not fit.
func warningsHeader(notes []Problem) string {
	var sb strings.Builder
	sb.WriteByte('[')
	for _, w := range conversionWarnings(notes) {
		b, _ := json.Marshal(w)
		item := asciiJSON(b)
		if sb.Len()+len(item)+2 > maxWarningsHeader { // a comma and the closing ]
			break
		}
		if sb.Len() > 1 {
			sb.WriteByte(',')
		}
		sb.WriteString(item)
	}
	sb.WriteByte(']')
	return sb.String()
}

// asciiJSON escapes every non-ASCII character of JSON text as \uXXXX.
func asciiJSON(b []byte) string {
	var sb strings.Builder
	for _, r := range string(b) {
		if r < 0x80 {
			sb.WriteRune(r)
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&sb, `\u%04x`, u)
		}
	}
	return sb.String()
}

// render returns a stored document as YAML (as stored, unless converted) or
// JSON, converted to spec when it is set and differs from the document's.
// notes says what the conversion changed beyond the renaming it needs.
func (a *API) render(stored []byte, asJSON bool, spec string) (body []byte, ctype string, notes []Problem, err error) {
	if !asJSON && spec == "" {
		return stored, "application/yaml; charset=utf-8", nil, nil
	}
	m, ps, err := Parse(stored, a.limits())
	if err != nil || len(ps) > 0 {
		return nil, "", nil, &StoreError{Status: http.StatusUnprocessableEntity, Type: "InvalidModel", Message: "the stored document is not a valid Ossie model"}
	}
	if spec != "" && spec != m.Version {
		if m, notes, err = Convert(m, spec); err != nil {
			return nil, "", nil, &StoreError{Status: http.StatusUnprocessableEntity, Type: "ConversionFailed", Message: err.Error()}
		}
	}
	if asJSON {
		body, err = MarshalJSON(m)
		return body, "application/json", notes, err
	}
	body, err = MarshalYAML(m)
	return body, "application/yaml; charset=utf-8", notes, err
}

func (a *API) search(req *http.Request, q, only string) ([]SearchHit, bool, map[string]string, error) {
	hits := []SearchHit{}
	truncated, errs, err := a.scanAll(req, only, func(c string, models []scanned) {
		for _, h := range SearchModels(models, q, 50) {
			h.Cluster = c
			hits = append(hits, h)
		}
	})
	if len(hits) > 50 {
		hits = hits[:50]
	}
	return hits, truncated, errs, err
}

func (a *API) handleServeSearch(w http.ResponseWriter, req *http.Request) {
	q := strings.TrimSpace(req.URL.Query().Get("q"))
	if len([]rune(q)) < 2 || len(q) > 100 {
		a.writeErr(w, badRequest("q must be 2-100 characters"))
		return
	}
	hits, truncated, errs, err := a.search(req, q, req.URL.Query().Get("cluster"))
	if err != nil {
		a.writeErr(w, err)
		return
	}
	out := map[string]any{"results": hits, "truncated": truncated}
	if len(errs) > 0 {
		out["clusterErrors"] = errs
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------- MCP

// MCPProtocolVersions are the MCP revisions this server speaks (newest first).
var MCPProtocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func rpcReply(w http.ResponseWriter, id json.RawMessage, result any, e *rpcError) {
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	if e != nil {
		resp["error"] = e
	} else {
		resp["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

var mcpTools = []map[string]any{
	{
		"name":        "list_models",
		"title":       "List semantic models",
		"description": "Lists the Apache Ossie semantic models you may read in the AIStor catalog, with their datasets and metrics. Start here to find the model that answers a question.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"cluster": map[string]any{"type": "string", "description": "Only this cluster (optional)."},
		}},
		"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": false},
	},
	{
		"name":        "get_model",
		"title":       "Get a semantic model",
		"description": "Returns one Apache Ossie semantic model: datasets (tables), fields with business descriptions and synonyms, keys, relationships (joins) and metric definitions (SQL), plus instructions for AI agents. When spec converts the model and the conversion changes more than names, a second text block holds {\"warnings\": [{\"path\", \"message\"}]}.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"cluster", "warehouse", "namespace", "model"}, "properties": map[string]any{
			"cluster":   map[string]any{"type": "string"},
			"warehouse": map[string]any{"type": "string"},
			"namespace": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Namespace levels, e.g. [\"sales\"]."},
			"model":     map[string]any{"type": "string"},
			"format":    map[string]any{"type": "string", "enum": []string{"yaml", "json"}, "default": "yaml"},
			"spec":      map[string]any{"type": "string", "enum": SupportedVersions, "description": "Convert the model to this Ossie spec version (default: as stored)."},
		}},
		"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": false},
	},
	{
		"name":        "search_semantics",
		"title":       "Search semantic models",
		"description": "Finds models, datasets, fields, metrics and relationships whose names, synonyms or descriptions match a business term (e.g. \"revenue\", \"customer\").",
		"inputSchema": map[string]any{"type": "object", "required": []string{"query"}, "properties": map[string]any{
			"query":   map[string]any{"type": "string", "minLength": 2, "maxLength": 100},
			"cluster": map[string]any{"type": "string"},
		}},
		"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": false},
	},
	{
		"name":        "validate_model",
		"title":       "Validate a semantic model",
		"description": "Validates an Apache Ossie semantic model document without storing it, with the checks of the AIStor catalog editor: the JSON Schema of the version it declares, then names, references, keys and metric expressions. Returns {valid, specVersion, errors, warnings}, each finding with path, pointer, code, severity and message. With spec, a valid document is also returned converted to that version (as a second text block); with report, a portability report says which expressions are portable (OSSIE_SQL_2026 sql) and which only exist in vendor dialects.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"document"}, "properties": map[string]any{
			"document": map[string]any{"type": "string", "description": "The Ossie document, as YAML or JSON text."},
			"format":   map[string]any{"type": "string", "enum": []string{"yaml", "json"}, "default": "yaml", "description": "The document's format (yaml also reads JSON; json is checked as strict JSON), and the format of the converted document."},
			"spec":     map[string]any{"type": "string", "enum": SupportedVersions, "description": "Also return the document converted to this Ossie spec version, if it is valid."},
			"report":   map[string]any{"type": "boolean", "default": false, "description": "Add a portability report: per expression its most portable form and dialects, counts, and a grade."},
		}},
		"annotations": map[string]any{"readOnlyHint": true, "idempotentHint": true, "openWorldHint": false},
	},
}

// HandleMCP serves the Model Context Protocol (Streamable HTTP transport,
// JSON responses, stateless). Tools are read-only.
func (a *API) HandleMCP(serverVersion string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			apierr.Write(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "this MCP endpoint only accepts POST (no server-sent event stream)")
			return
		}
		// Room for a model document (validate_model), escaped in JSON.
		limit := max(1<<20, 2*a.limits().MaxBytes+4096)
		raw, err := io.ReadAll(io.LimitReader(req.Body, int64(limit)+1))
		if err != nil {
			rpcReply(w, nil, nil, &rpcError{Code: -32700, Message: "parse error"})
			return
		}
		if len(raw) > limit {
			rpcReply(w, nil, nil, &rpcError{Code: -32600, Message: fmt.Sprintf("the request is larger than %d bytes", limit)})
			return
		}
		if t := strings.TrimSpace(string(raw)); strings.HasPrefix(t, "[") {
			rpcReply(w, nil, nil, &rpcError{Code: -32600, Message: "batches are not supported"})
			return
		}
		var r rpcRequest
		if err := json.Unmarshal(raw, &r); err != nil || r.JSONRPC != "2.0" || r.Method == "" {
			rpcReply(w, nil, nil, &rpcError{Code: -32600, Message: "invalid JSON-RPC request"})
			return
		}
		if len(r.ID) == 0 { // a notification (e.g. notifications/initialized)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch r.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(r.Params, &p)
			version := MCPProtocolVersions[0]
			for _, v := range MCPProtocolVersions {
				if v == p.ProtocolVersion {
					version = v
				}
			}
			rpcReply(w, r.ID, map[string]any{
				"protocolVersion": version,
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
				"serverInfo":      map[string]any{"name": "aistor-catalog-ossie", "title": "AIStor Catalog semantic models", "version": serverVersion},
				"instructions":    "Semantic models describe AIStor (Apache Iceberg) tables in business terms. Use search_semantics or list_models to find a model, then get_model for datasets, joins and metric SQL. validate_model checks a model document you write before you hand it on. Access follows your own AIStor permissions.",
			}, nil)
		case "ping":
			rpcReply(w, r.ID, map[string]any{}, nil)
		case "tools/list":
			rpcReply(w, r.ID, map[string]any{"tools": mcpTools}, nil)
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(r.Params, &p); err != nil {
				rpcReply(w, r.ID, nil, &rpcError{Code: -32602, Message: "invalid params"})
				return
			}
			texts, structured, toolErr, rpcErr := a.callTool(req, p.Name, p.Arguments)
			if rpcErr != nil {
				rpcReply(w, r.ID, nil, rpcErr)
				return
			}
			content := make([]map[string]any, len(texts))
			for i, t := range texts {
				content[i] = map[string]any{"type": "text", "text": t}
			}
			res := map[string]any{"content": content, "isError": toolErr}
			if structured != nil {
				res["structuredContent"] = structured
			}
			rpcReply(w, r.ID, res, nil)
		default:
			rpcReply(w, r.ID, nil, &rpcError{Code: -32601, Message: "method not found: " + r.Method})
		}
	}
}

// callTool runs a tool; tool failures (e.g. access denied) are reported as
// results with isError so the agent can read them.
func (a *API) callTool(req *http.Request, name string, args json.RawMessage) (texts []string, structured any, isError bool, rpcErr *rpcError) {
	fail := func(err error) ([]string, any, bool, *rpcError) {
		_, _, msg := errorText(err)
		return []string{msg}, nil, true, nil
	}
	switch name {
	case "list_models":
		var p struct {
			Cluster string `json:"cluster"`
		}
		_ = json.Unmarshal(args, &p)
		entries, truncated, errs, err := a.index(req, p.Cluster)
		if err != nil {
			return fail(err)
		}
		out := map[string]any{"models": entries, "truncated": truncated}
		if len(errs) > 0 {
			out["clusterErrors"] = errs
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		return []string{string(b)}, out, false, nil
	case "get_model":
		var p struct {
			Cluster   string   `json:"cluster"`
			Warehouse string   `json:"warehouse"`
			Namespace []string `json:"namespace"`
			Model     string   `json:"model"`
			Format    string   `json:"format"`
			Spec      string   `json:"spec"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return nil, nil, false, &rpcError{Code: -32602, Message: "invalid arguments"}
		}
		client, ok := a.Deps.Clients[p.Cluster]
		if !ok {
			return []string{"unknown cluster " + p.Cluster}, nil, true, nil
		}
		ns, err := catalog.ValidNamespaceLevels(p.Namespace)
		if err != nil || catalog.ValidWarehouse(p.Warehouse) != nil || ValidModelName(p.Model) != nil {
			return []string{"invalid warehouse, namespace or model name"}, nil, true, nil
		}
		r := withCluster(req, p.Cluster)
		obj, err := a.Store.Get(r, p.Cluster, client, Key(p.Warehouse, ns, p.Model), "", a.Cfg.MaxModelBytes)
		if err != nil {
			return fail(err)
		}
		if p.Spec != "" && !Supported(p.Spec) {
			return []string{"spec must be one of " + strings.Join(SupportedVersions, ", ")}, nil, true, nil
		}
		body, _, notes, err := a.render(obj.Body, p.Format == "json", p.Spec)
		if err != nil {
			return fail(err)
		}
		var extra []string
		if len(notes) > 0 {
			b, _ := json.MarshalIndent(map[string]any{"warnings": conversionWarnings(notes)}, "", "  ")
			extra = append(extra, string(b))
		}
		if p.Format == "json" {
			var structured map[string]any
			_ = json.Unmarshal(body, &structured)
			return append([]string{string(body)}, extra...), structured, false, nil
		}
		return append([]string{string(body)}, extra...), nil, false, nil
	case "search_semantics":
		var p struct {
			Query   string `json:"query"`
			Cluster string `json:"cluster"`
		}
		_ = json.Unmarshal(args, &p)
		q := strings.TrimSpace(p.Query)
		if len([]rune(q)) < 2 || len(q) > 100 {
			return []string{"query must be 2-100 characters"}, nil, true, nil
		}
		hits, truncated, errs, err := a.search(req, q, p.Cluster)
		if err != nil {
			return fail(err)
		}
		out := map[string]any{"results": hits, "truncated": truncated}
		if len(errs) > 0 {
			out["clusterErrors"] = errs
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		return []string{string(b)}, out, false, nil
	case "validate_model":
		var p struct {
			Document string `json:"document"`
			Format   string `json:"format"`
			Spec     string `json:"spec"`
			Report   bool   `json:"report"`
		}
		if err := json.Unmarshal(args, &p); err != nil {
			return nil, nil, false, &rpcError{Code: -32602, Message: "invalid arguments"}
		}
		switch {
		case strings.TrimSpace(p.Document) == "":
			return []string{"document is required: the Ossie model as YAML or JSON text"}, nil, true, nil
		case p.Format != "" && p.Format != "yaml" && p.Format != "json":
			return []string{"format must be yaml or json"}, nil, true, nil
		case p.Spec != "" && !Supported(p.Spec):
			return []string{"spec must be one of " + strings.Join(SupportedVersions, ", ")}, nil, true, nil
		}
		if p.Format == "" {
			p.Format = "yaml"
		}
		res := a.validateDocument(validation{raw: []byte(p.Document), strictJSON: p.Format == "json", spec: p.Spec, format: p.Format, report: p.Report})
		// The first block is the result; a converted document follows as
		// its own block, as get_model returns one.
		shown := *res
		var extra []string
		if c := res.Conversion; c != nil && c.Document != nil {
			cc := *c
			cc.Document = nil
			shown.Conversion = &cc
			switch d := c.Document.(type) {
			case string:
				extra = append(extra, d)
			case json.RawMessage:
				extra = append(extra, string(d))
			}
		}
		b, _ := json.MarshalIndent(shown, "", "  ")
		var structured map[string]any
		full, _ := json.Marshal(res)
		_ = json.Unmarshal(full, &structured)
		return append([]string{string(b)}, extra...), structured, false, nil
	}
	return nil, nil, false, &rpcError{Code: -32602, Message: "unknown tool: " + name}
}

func contextWithRoute(req *http.Request, rc *chi.Context) context.Context {
	return context.WithValue(req.Context(), chi.RouteCtxKey, rc)
}
