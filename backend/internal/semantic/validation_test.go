package semantic

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/config"
)

func validationAPI(maxBytes int) *API {
	return NewAPI(config.Semantic{MaxModelBytes: maxBytes}, &catalog.Deps{}, nil)
}

const validYAML = `version: 0.3.0.dev0
name: retail
datasets:
  - name: orders
    source: shop.sales.orders
    primary_key: [order_id]
    fields:
      - name: order_id
        expression: { sql: order_id }
      - name: amount
        expression: { sql: amount }
      - name: city
        expression:
          nonportable_dialects:
            - { dialect: DUCKDB, expression: shipping.city }
metrics:
  - name: revenue
    display_name: Revenue
    expression:
      sql: SUM(orders.amount)
      nonportable_dialects:
        - { dialect: SNOWFLAKE, expression: SUM(orders.amount) }
`

func postValidate(t *testing.T, a *API, query, ctype, body string) (*httptest.ResponseRecorder, *ValidationResult) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/ossie/v1/validate"+query, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	w := httptest.NewRecorder()
	a.ServeValidate(w, req)
	if w.Code != http.StatusOK {
		return w, nil
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	var res ValidationResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode %s: %v", w.Body, err)
	}
	return w, &res
}

func TestValidateEndpoint(t *testing.T) {
	a := validationAPI(64 << 10)

	// A valid YAML document: no errors; the struct leaf has no portable form.
	_, res := postValidate(t, a, "", "application/yaml", validYAML)
	if !res.Valid || res.SpecVersion != Version03 || len(res.Errors) != 0 || res.Portability != nil || res.Conversion != nil {
		t.Fatalf("valid yaml: %+v", res)
	}
	if len(res.Warnings) != 1 || res.Warnings[0].Code != CodeNoPortableExpression || res.Warnings[0].Path != "datasets[0].fields[2].expression" ||
		res.Warnings[0].Pointer != "/datasets/0/fields/2/expression" || !strings.Contains(res.Warnings[0].Message, "DUCKDB") {
		t.Fatalf("warnings: %+v", res.Warnings)
	}

	// The same model as JSON, in the REST API draft's media type.
	m := mustParse(t, validYAML)
	j, _ := MarshalJSON(m)
	if _, res := postValidate(t, a, "", `application/vnd.ossie+json; version="0.3"`, string(j)); !res.Valid || res.SpecVersion != Version03 {
		t.Fatalf("valid json: %+v", res)
	}
	// JSON media types take JSON only.
	_, res = postValidate(t, a, "", "application/json", validYAML)
	if res.Valid || len(res.Errors) != 1 || res.Errors[0].Code != CodeUnparsable || !strings.Contains(res.Errors[0].Message, "not valid JSON") {
		t.Fatalf("yaml as json: %+v", res)
	}

	// Invalid documents: errors with paths and pointers.
	for name, c := range map[string]struct {
		ctype, doc, code, path, pointer, msg string
		version                              string
	}{
		"unparsable":  {"application/yaml", "name: [unclosed", CodeUnparsable, "", "", "", ""},
		"anchors":     {"application/yaml", "version: 0.3.0.dev0\nname: &a x\ndatasets: []\n", CodeUnparsable, "", "", "anchors", ""},
		"old version": {"application/yaml", "version: 0.1\nname: x\ndatasets: []\n", CodeSchemaViolation, "version", "/version", "version must be one of", ""},
		"schema": {"application/yaml", strings.Replace(validYAML, "source: shop.sales.orders", "source: 42", 1),
			CodeSchemaViolation, "datasets[0].source", "/datasets/0/source", "", Version03},
		"reference": {"application/json", `{"version":"0.3.0.dev0","name":"m","datasets":[{"name":"a","source":"c.n.a","fields":[{"name":"x","expression":{"sql":"x"}}]}],"relationships":[{"name":"r","from":"a","to":"b","from_columns":["x"],"to_columns":["y"]}]}`,
			CodeModelRule, "relationships[0].to", "/relationships/0/to", `no dataset named "b"`, Version03},
		"metric": {"application/yaml", strings.Replace(validYAML, "sql: SUM(orders.amount)", "sql: SUM(orders.nope", 1),
			CodeModelRule, "metrics[0].expression.sql", "/metrics/0/expression/sql", "unbalanced parentheses", Version03},
	} {
		_, res := postValidate(t, a, "", c.ctype, c.doc)
		if res == nil || res.Valid || len(res.Errors) == 0 || res.SpecVersion != c.version {
			t.Errorf("%s: %+v", name, res)
			continue
		}
		var found bool
		for _, e := range res.Errors {
			found = found || (e.Code == c.code && e.Path == c.path && e.Pointer == c.pointer && e.Severity == "error" && strings.Contains(e.Message, c.msg))
		}
		if !found {
			t.Errorf("%s: no %s error at %q: %+v", name, c.code, c.path, res.Errors)
		}
	}

	// Conversion: YAML by default for a YAML body, with warnings.
	_, res = postValidate(t, a, "?spec=0.2.0.dev0", "application/yaml", validYAML)
	c := res.Conversion
	if c == nil || c.SpecVersion != Version02 || c.Format != "yaml" || c.Error != "" || !strings.Contains(c.Document.(string), "version: 0.2.0.dev0") ||
		len(c.Warnings) != 1 || c.Warnings[0].Path != "metrics[0].display_name" {
		t.Fatalf("conversion: %+v", c)
	}
	// JSON on request; the converted document is a JSON object.
	_, res = postValidate(t, a, "?spec=0.2.0.dev0&format=json", "application/yaml", validYAML)
	if d, ok := res.Conversion.Document.(map[string]any); !ok || d["version"] != Version02 {
		t.Fatalf("json conversion: %+v", res.Conversion)
	}
	// Same version: the canonical document.
	_, res = postValidate(t, a, "?spec=0.3.0.dev0", "application/json", string(j))
	if d, ok := res.Conversion.Document.(map[string]any); !ok || d["version"] != Version03 || len(res.Conversion.Warnings) != 0 {
		t.Fatalf("same-version conversion: %+v", res.Conversion)
	}
	// What cannot be converted, and invalid documents, say why.
	oneToMany := `{"version":"0.3.0.dev0","name":"m","datasets":[{"name":"a","source":"c.n.a","primary_key":["x"],"fields":[{"name":"x","expression":{"sql":"x"}}]},{"name":"b","source":"c.n.b","fields":[{"name":"y","expression":{"sql":"y"}}]}],"relationships":[{"name":"r","from":"a","to":"b","from_columns":["x"],"to_columns":["y"],"cardinality":"OneToMany"}]}`
	_, res = postValidate(t, a, "?spec=0.2.0.dev0", "application/json", oneToMany)
	if !res.Valid || res.Conversion.Document != nil || !strings.Contains(res.Conversion.Error, "OneToMany") {
		t.Fatalf("unconvertible: %+v", res.Conversion)
	}
	_, res = postValidate(t, a, "?spec=0.2.0.dev0", "application/yaml", strings.Replace(validYAML, "sql: SUM(orders.amount)", "sql: SUM(nope.amount)", 1))
	if res.Valid || res.Conversion.Document != nil || res.Conversion.Error == "" {
		t.Fatalf("invalid conversion: %+v", res.Conversion)
	}

	// The portability report on request.
	_, res = postValidate(t, a, "?report=true", "application/yaml", validYAML)
	p := res.Portability
	if p == nil || p.Summary.Total != 4 || p.Summary.Portable != 2 || p.Summary.Both != 1 || p.Summary.DialectOnly != 1 || p.Grade != "C" ||
		!reflect.DeepEqual(p.Summary.Dialects, map[string]int{"DUCKDB": 1, "SNOWFLAKE": 1}) {
		t.Fatalf("report: %+v", p)
	}
	if x := p.Expressions[3]; x.Name != "revenue" || x.Category != CategoryBoth || !reflect.DeepEqual(x.Dialects, []string{"OSSIE_SQL_2026", "SNOWFLAKE"}) {
		t.Fatalf("metric entry: %+v", x)
	}

	// Request errors are RFC 9457 problems.
	problem := func(name string, w *httptest.ResponseRecorder, status int) {
		t.Helper()
		var p struct {
			Title  string `json:"title"`
			Status int    `json:"status"`
			Detail string `json:"detail"`
		}
		if w.Code != status || w.Header().Get("Content-Type") != "application/problem+json" || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.Status != status || p.Title == "" || p.Detail == "" {
			t.Errorf("%s: %d %v %s", name, w.Code, w.Header(), w.Body)
		}
	}
	w, _ := postValidate(t, a, "", "text/plain", validYAML)
	problem("text/plain", w, http.StatusUnsupportedMediaType)
	w, _ = postValidate(t, a, "", "", validYAML)
	problem("no content type", w, http.StatusUnsupportedMediaType)
	w, _ = postValidate(t, a, "?spec=9.9", "application/yaml", validYAML)
	problem("unknown spec", w, http.StatusBadRequest)
	w, _ = postValidate(t, a, "?format=xml", "application/yaml", validYAML)
	problem("unknown format", w, http.StatusBadRequest)
	w, _ = postValidate(t, a, "?report=maybe", "application/yaml", validYAML)
	problem("bad report", w, http.StatusBadRequest)
	small := validationAPI(1024)
	w, _ = postValidate(t, small, "", "application/yaml", validYAML+strings.Repeat("# padding\n", 100))
	problem("too large", w, http.StatusRequestEntityTooLarge)
	// At the limit exactly, the document is read.
	doc := validYAML + strings.Repeat("#", 1024-len(validYAML)-1) + "\n"
	if _, res := postValidate(t, small, "", "application/yaml", doc); res == nil || !res.Valid {
		t.Fatalf("document at the limit: %+v", res)
	}
}

func mcpCall(t *testing.T, a *API, body string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/ossie/mcp", strings.NewReader(body))
	w := httptest.NewRecorder()
	a.HandleMCP("test")(w, req)
	var out map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("mcp %s: %d %s", body, w.Code, w.Body)
	}
	return out
}

func toolCall(t *testing.T, a *API, args map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "validate_model", "arguments": args}})
	out := mcpCall(t, a, string(b))
	res, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("tools/call: %v", out)
	}
	return res
}

func TestValidateModelTool(t *testing.T) {
	a := validationAPI(64 << 10)
	tools := mcpCall(t, a, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any)
	var tool map[string]any
	for _, x := range tools {
		if x.(map[string]any)["name"] == "validate_model" {
			tool = x.(map[string]any)
		}
	}
	if tool == nil {
		t.Fatalf("validate_model not listed: %v", tools)
	}
	schema := tool["inputSchema"].(map[string]any)
	props := schema["properties"].(map[string]any)
	if !reflect.DeepEqual(schema["required"], []any{"document"}) || props["document"] == nil || props["format"] == nil || props["spec"] == nil || props["report"] == nil {
		t.Fatalf("input schema: %v", schema)
	}

	text := func(res map[string]any, i int) string {
		return res["content"].([]any)[i].(map[string]any)["text"].(string)
	}
	// A valid document: diagnostics as text and as structured content.
	res := toolCall(t, a, map[string]any{"document": validYAML})
	sc := res["structuredContent"].(map[string]any)
	if res["isError"] != false || sc["valid"] != true || sc["specVersion"] != Version03 || len(sc["warnings"].([]any)) != 1 || len(res["content"].([]any)) != 1 {
		t.Fatalf("valid: %v", res)
	}
	var fromText ValidationResult
	if err := json.Unmarshal([]byte(text(res, 0)), &fromText); err != nil || !fromText.Valid || len(fromText.Warnings) != 1 {
		t.Fatalf("text block: %v %s", err, text(res, 0))
	}
	// An invalid one is a result, not a tool error.
	res = toolCall(t, a, map[string]any{"document": strings.Replace(validYAML, "sql: SUM(orders.amount)", "sql: SUM(nope.amount)", 1)})
	sc = res["structuredContent"].(map[string]any)
	errs := sc["errors"].([]any)
	if res["isError"] != false || sc["valid"] != false || len(errs) != 1 || errs[0].(map[string]any)["path"] != "metrics[0].expression.sql" || errs[0].(map[string]any)["code"] != CodeModelRule {
		t.Fatalf("invalid: %v", res)
	}
	// format json is strict.
	if sc := toolCall(t, a, map[string]any{"document": validYAML, "format": "json"})["structuredContent"].(map[string]any); sc["valid"] != false {
		t.Fatalf("yaml with format json: %v", sc)
	}
	// spec: the converted document follows as its own text block, in format.
	res = toolCall(t, a, map[string]any{"document": validYAML, "spec": Version02, "report": true})
	sc = res["structuredContent"].(map[string]any)
	conv := sc["conversion"].(map[string]any)
	if len(res["content"].([]any)) != 2 || !strings.Contains(text(res, 1), "\nversion: 0.2.0.dev0") || !strings.Contains(conv["document"].(string), "0.2.0.dev0") ||
		strings.Contains(text(res, 0), `"document"`) || sc["portability"].(map[string]any)["grade"] != "C" {
		t.Fatalf("spec: %v", res)
	}
	m := mustParse(t, validYAML)
	j, _ := MarshalJSON(m)
	res = toolCall(t, a, map[string]any{"document": string(j), "format": "json", "spec": Version03})
	if d := res["structuredContent"].(map[string]any)["conversion"].(map[string]any)["document"].(map[string]any); d["name"] != "retail" || !json.Valid([]byte(text(res, 1))) {
		t.Fatalf("json spec: %v", res)
	}
	// Bad arguments are tool errors.
	for _, args := range []map[string]any{{"document": ""}, {"document": validYAML, "format": "xml"}, {"document": validYAML, "spec": "9.9"}} {
		if res := toolCall(t, a, args); res["isError"] != true {
			t.Errorf("%v: %v", args, res)
		}
	}
	// A request too large for the endpoint is refused as such.
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"validate_model","arguments":{"document":"` + strings.Repeat("x", 1<<20+200<<10) + `"}}}`
	if e, _ := mcpCall(t, a, big)["error"].(map[string]any); e == nil || !strings.Contains(e["message"].(string), "larger than") {
		t.Fatalf("too large: %v", e)
	}
}

// TestPortabilityOfUpstreamExamples matches upstream's validate.py --report
// on the pinned examples (its output at 66438e7, in the comments).
func TestPortabilityOfUpstreamExamples(t *testing.T) {
	type want struct {
		fields, metrics         FormCounts
		dialectOnly, extensions int
		grade                   string
		on, vendors             map[string]int
		sharePercent            float64 // as upstream prints it, one decimal
	}
	portable := func(n int) FormCounts { return FormCounts{Total: n, Portable: n} }
	none := map[string]int{}
	cases := map[string]want{
		// Fields: 51, by most portable form: OSSIE_SQL_2026 51, ANSI_SQL 0, other 0; Metrics: 0
		"flights.semantic_model.yaml": {fields: portable(51), grade: "A", on: none, vendors: none},
		"minimal.json":                {fields: portable(1), metrics: portable(1), grade: "A", on: none, vendors: none},
		"minimal.yaml":                {fields: portable(1), metrics: portable(1), grade: "A", on: none, vendors: none},
		"people.semantic_model.yaml":  {fields: portable(9), grade: "A", on: none, vendors: none},
		// Fields: 8 ... ANSI_SQL 8; Metrics: 4 ... ANSI_SQL 4
		"renamed_fields.yaml":                      {fields: FormCounts{Total: 8, ANSI: 8}, metrics: FormCounts{Total: 4, ANSI: 4}, dialectOnly: 12, grade: "F", on: none, vendors: none},
		"sap_business_partner.semantic_model.yaml": {fields: portable(11), grade: "A", on: none, vendors: none},
		// nonportable_extensions: 2 entries, 3.4% of the document; on: model 2; vendors: DBT 1, SALESFORCE 1
		"tpcds_semantic_model.yaml": {fields: portable(32), metrics: portable(9), grade: "A", extensions: 2, sharePercent: 3.4,
			on: map[string]int{"model": 2}, vendors: map[string]int{"DBT": 1, "SALESFORCE": 1}},
	}
	files, _ := filepath.Glob("testdata/upstream/*")
	if len(files) != len(cases) {
		t.Fatalf("examples changed: %v", files)
	}
	a := validationAPI(DefaultLimits.MaxBytes)
	for _, file := range files {
		name := filepath.Base(file)
		w, ok := cases[name]
		if !ok {
			t.Errorf("no expectation for %s", name)
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		res := a.validateDocument(validation{raw: raw, report: true})
		p := res.Portability
		if !res.Valid || p == nil {
			t.Errorf("%s: %+v", name, res)
			continue
		}
		s := p.Summary
		if s.Fields != w.fields || s.Metrics != w.metrics || s.DialectOnly != w.dialectOnly || p.Grade != w.grade {
			t.Errorf("%s: fields %+v metrics %+v dialect-only %d grade %s", name, s.Fields, s.Metrics, s.DialectOnly, p.Grade)
		}
		e := p.Extensions
		if e.Total != w.extensions || !reflect.DeepEqual(e.On, w.on) || !reflect.DeepEqual(e.Vendors, w.vendors) || math.Round(e.Share*1000)/10 != w.sharePercent {
			t.Errorf("%s: extensions %+v", name, e)
		}
		// Every dialect-only expression is also a no_portable_expression warning.
		n := 0
		for _, d := range res.Warnings {
			if d.Code == CodeNoPortableExpression {
				n++
			}
		}
		if n != w.dialectOnly {
			t.Errorf("%s: %d no_portable_expression warnings", name, n)
		}
	}
	// A struct leaf of a generated model is DuckDB-only.
	d := Dataset{Name: "orders", Source: "wh.ns.orders", Fields: []Field{FieldFromColumn(Column{ID: 1, Path: "id", Type: "long"}), FieldFromColumn(Column{ID: 2, Path: "shipping.city", Type: "string"})}}
	r := portabilityReport(&Model{Version: SpecVersion, Name: "m", Datasets: []Dataset{d}}, nil)
	if x := r.Expressions[1]; x.Category != CategoryDialectOnly || x.Form != FormOther || !reflect.DeepEqual(x.Dialects, []string{"DUCKDB"}) || r.Grade != "D" || r.PortableShare != 0.5 {
		t.Fatalf("struct leaf: %+v %s", x, r.Grade)
	}
	// A 0.2.0.dev0 document counts custom_extensions.
	raw, _ := os.ReadFile("testdata/tpcds_semantic_model-0.2.0.dev0.yaml")
	if res := a.validateDocument(validation{raw: raw, report: true}); res.Portability == nil || res.SpecVersion != Version02 {
		t.Fatalf("0.2 report: %+v", res)
	}
}

func TestJSONPointer(t *testing.T) {
	for in, want := range map[string]string{
		"":                              "",
		"version":                       "/version",
		"datasets[0].fields[12].name":   "/datasets/0/fields/12/name",
		"datasets[0].unique_keys[1][0]": "/datasets/0/unique_keys/1/0",
		"ai_context.a/b~c":              "/ai_context/a~1b~0c",
	} {
		if got := JSONPointer(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
