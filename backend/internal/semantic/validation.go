package semantic

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// Validating a document a caller sends, without storing it:
// POST /ossie/v1/validate and the MCP tool validate_model. The checks are
// the editor's (Parse, then Validate), without the catalog checks, which
// would need the caller's credentials and the tables. The result follows
// ValidationResult of the Ossie REST API draft (apache/ossie#573).

// Diagnostic codes. The draft defines no_portable_expression; the others are
// this server's.
const (
	CodeUnparsable           = "unparsable"             // not a YAML or JSON document
	CodeSchemaViolation      = "schema_violation"       // the version's JSON Schema
	CodeLimitExceeded        = "limit_exceeded"         // too many datasets, fields or metrics
	CodeModelRule            = "model_rule"             // names, references, keys, expressions
	CodeNoPortableExpression = "no_portable_expression" // no sql and no OSSIE_SQL_2026 entry
)

// Diagnostic is one finding about a document.
type Diagnostic struct {
	// Path is where, as in the editor and in conversion warnings
	// (datasets[0].fields[2].name); empty for the whole document.
	Path string `json:"path"`
	// Pointer is Path as a JSON Pointer (/datasets/0/fields/2/name), the
	// form the REST API draft uses.
	Pointer  string `json:"pointer"`
	Code     string `json:"code"`
	Severity string `json:"severity"` // error | warning
	Message  string `json:"message"`
}

// ConversionResult is the document converted with ?spec= (or the MCP spec
// argument), when it is valid.
type ConversionResult struct {
	SpecVersion string `json:"specVersion"`
	Format      string `json:"format"` // json | yaml
	// Document is the converted document: a JSON object, or YAML text.
	Document any `json:"document,omitempty"`
	// Warnings say what the conversion changed beyond names.
	Warnings []conversionWarning `json:"warnings"`
	// Error says why there is no document.
	Error string `json:"error,omitempty"`
}

// ValidationResult is the outcome of validating one document.
type ValidationResult struct {
	// Valid is false when Errors is not empty; warnings do not affect it.
	Valid bool `json:"valid"`
	// SpecVersion is the version the document declares, when it is one this
	// server supports.
	SpecVersion string            `json:"specVersion,omitempty"`
	Errors      []Diagnostic      `json:"errors"`
	Warnings    []Diagnostic      `json:"warnings"`
	Conversion  *ConversionResult `json:"conversion,omitempty"`
	Portability *Portability      `json:"portability,omitempty"`
}

// validation is what to validate and what to return besides diagnostics.
type validation struct {
	raw []byte
	// strictJSON refuses YAML that is not JSON.
	strictJSON bool
	// spec converts a valid document to this version.
	spec string
	// format of the converted document: json or yaml.
	format string
	report bool
}

// validateDocument checks a document as the editor does and reports.
func (a *API) validateDocument(v validation) *ValidationResult {
	res := &ValidationResult{Errors: []Diagnostic{}, Warnings: []Diagnostic{}}
	add := func(code string, ps ...Problem) {
		for _, p := range ps {
			d := Diagnostic{Path: p.Path, Pointer: JSONPointer(p.Path), Code: code, Severity: p.Severity, Message: p.Message}
			if p.Severity == "error" {
				res.Errors = append(res.Errors, d)
			} else {
				res.Warnings = append(res.Warnings, d)
			}
		}
	}
	defer func() { res.Valid = len(res.Errors) == 0 }()
	if v.strictJSON {
		var x any
		if err := json.Unmarshal(v.raw, &x); err != nil {
			msg := "the document is not valid JSON: " + err.Error()
			var se *json.SyntaxError
			if errors.As(err, &se) {
				msg += fmt.Sprintf(" (at byte %d)", se.Offset)
			}
			add(CodeUnparsable, errorAt("", "%s", msg))
			return res
		}
	}
	p, err := parseDoc(v.raw, a.limits())
	if err != nil {
		add(CodeUnparsable, errorAt("", "%s", strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")))
		return res
	}
	res.SpecVersion = p.version
	if p.model == nil {
		add(CodeSchemaViolation, p.problems...)
		return res
	}
	if len(p.problems) > 0 {
		add(CodeLimitExceeded, p.problems...)
		return res
	}
	add(CodeModelRule, Validate(p.model)...)
	report := portabilityReport(p.model, p.generic)
	add(CodeNoPortableExpression, noPortableWarnings(report.Expressions)...)
	if v.report {
		res.Portability = report
	}
	if v.spec != "" {
		res.Conversion = a.convertForValidation(p.model, len(res.Errors) == 0, v.spec, v.format)
	}
	return res
}

func (a *API) convertForValidation(m *Model, valid bool, spec, format string) *ConversionResult {
	c := &ConversionResult{SpecVersion: spec, Format: format, Warnings: []conversionWarning{}}
	if !valid {
		c.Error = "the document has errors, so it was not converted"
		return c
	}
	out, notes, err := Convert(m, spec)
	if err != nil {
		c.Error = err.Error()
		return c
	}
	c.Warnings = append(c.Warnings, conversionWarnings(notes)...)
	if format == "json" {
		b, err := MarshalJSON(out)
		if err != nil {
			c.Error = err.Error()
			return c
		}
		c.Document = json.RawMessage(b)
		return c
	}
	b, err := MarshalYAML(out)
	if err != nil {
		c.Error = err.Error()
		return c
	}
	c.Document = string(b)
	return c
}

// JSONPointer turns a path such as datasets[0].fields[2].name into the JSON
// Pointer /datasets/0/fields/2/name ("" for the whole document).
func JSONPointer(path string) string {
	if path == "" {
		return ""
	}
	var b strings.Builder
	esc := strings.NewReplacer("~", "~0", "/", "~1")
	for _, part := range strings.Split(path, ".") {
		name, rest, _ := strings.Cut(part, "[")
		if name != "" {
			b.WriteString("/" + esc.Replace(name))
		}
		for rest != "" {
			idx, after, _ := strings.Cut(rest, "]")
			b.WriteString("/" + idx)
			rest = strings.TrimPrefix(after, "[")
		}
	}
	return b.String()
}

// ---------------------------------------------------------------- REST

// Media types of a document sent for validation.
var validateMediaTypes = map[string]bool{
	"application/vnd.ossie+json": true, // the REST API draft's
	"application/json":           true,
	"application/yaml":           false,
	"application/x-yaml":         false,
	"text/yaml":                  false,
}

// WriteProblem writes an RFC 9457 problem (application/problem+json), as
// the Ossie REST API draft specifies for errors; code is this server's error
// type, as in its other error bodies.
func WriteProblem(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "about:blank", "title": http.StatusText(status), "status": status, "detail": detail, "code": code})
}

// ServeValidate serves POST /ossie/v1/validate: the body is an Ossie
// document (application/vnd.ossie+json, application/json or
// application/yaml); ?spec= converts a valid document, ?format=json|yaml
// chooses the converted document's form (default: the form sent), and
// ?report=true adds the portability report. It reads no data, so it needs
// no credentials; the server limits it per client address.
func (a *API) ServeValidate(w http.ResponseWriter, req *http.Request) {
	mt, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	strict, known := validateMediaTypes[mt]
	if err != nil || !known {
		WriteProblem(w, http.StatusUnsupportedMediaType, "UnsupportedMediaType", "send the document as application/vnd.ossie+json, application/json or application/yaml")
		return
	}
	q := req.URL.Query()
	v := validation{strictJSON: strict, spec: q.Get("spec"), format: q.Get("format")}
	if v.spec != "" && !Supported(v.spec) {
		WriteProblem(w, http.StatusBadRequest, "UnsupportedVersion", "spec must be one of "+strings.Join(SupportedVersions, ", "))
		return
	}
	switch v.format {
	case "":
		v.format = map[bool]string{true: "json", false: "yaml"}[strict]
	case "json", "yaml":
	default:
		WriteProblem(w, http.StatusBadRequest, "ValidationError", "format must be json or yaml")
		return
	}
	if r := q.Get("report"); r != "" {
		if v.report, err = strconv.ParseBool(r); err != nil {
			WriteProblem(w, http.StatusBadRequest, "ValidationError", "report must be true or false")
			return
		}
	}
	v.raw, err = io.ReadAll(http.MaxBytesReader(w, req.Body, int64(a.limits().MaxBytes)))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			WriteProblem(w, http.StatusRequestEntityTooLarge, "RequestTooLarge", fmt.Sprintf("the document is larger than %d bytes", a.limits().MaxBytes))
			return
		}
		WriteProblem(w, http.StatusBadRequest, "ValidationError", "the request body could not be read")
		return
	}
	writeJSON(w, http.StatusOK, a.validateDocument(v))
}
