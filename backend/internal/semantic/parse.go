package semantic

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"gopkg.in/yaml.v3"
)

// Problem is a validation finding. Errors block saving; warnings do not.
type Problem struct {
	Severity string `json:"severity"` // error | warning
	Path     string `json:"path"`     // e.g. datasets[0].fields[2].expression
	Message  string `json:"message"`
}

func errorAt(path, format string, a ...any) Problem {
	return Problem{Severity: "error", Path: path, Message: fmt.Sprintf(format, a...)}
}

func warningAt(path, format string, a ...any) Problem {
	return Problem{Severity: "warning", Path: path, Message: fmt.Sprintf(format, a...)}
}

// HasErrors reports whether any problem is an error.
func HasErrors(ps []Problem) bool {
	for _, p := range ps {
		if p.Severity == "error" {
			return true
		}
	}
	return false
}

// Limits bound what a document may contain.
type Limits struct {
	MaxBytes    int
	MaxDepth    int
	MaxNodes    int
	MaxDatasets int
	MaxFields   int // per dataset
	MaxMetrics  int
}

var DefaultLimits = Limits{MaxBytes: 1 << 20, MaxDepth: 64, MaxNodes: 200_000, MaxDatasets: 500, MaxFields: 2000, MaxMetrics: 2000}

// ErrInvalid wraps documents that cannot be parsed at all.
var ErrInvalid = errors.New("invalid semantic model")

// Parse decodes a YAML or JSON document (YAML is a superset of JSON), checks
// it against the official schema of the version it declares, and returns the
// typed model (in the internal shape, with Version kept). Problems are schema
// violations; err is returned when the bytes are not a document at all.
func Parse(data []byte, lim Limits) (*Model, []Problem, error) {
	p, err := parseDoc(data, lim)
	if err != nil {
		return nil, nil, err
	}
	return p.model, p.problems, nil
}

// parsed is what parseDoc learned about a document.
type parsed struct {
	// model is set when the document passed the schema; problems may then
	// still report limits it exceeds.
	model *Model
	// version is the declared version, when it is a supported one.
	version string
	// generic is the decoded document (maps, slices, scalars), set with model.
	generic  any
	problems []Problem
}

// parseDoc is Parse, keeping the declared version and the decoded document.
func parseDoc(data []byte, lim Limits) (*parsed, error) {
	if len(data) > lim.MaxBytes {
		return nil, fmt.Errorf("%w: document is larger than %d bytes", ErrInvalid, lim.MaxBytes)
	}
	generic, err := decodeGeneric(data, lim)
	if err != nil {
		return nil, err
	}
	doc, ok := generic.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: the document must be a mapping (an Ossie model)", ErrInvalid)
	}
	version, _ := doc["version"].(string)
	if !Supported(version) {
		if _, legacy := doc["semantic_model"]; legacy {
			return &parsed{problems: []Problem{errorAt("semantic_model", "this is an Ossie 0.1 document (a semantic_model list); move the model's properties to the root and declare version %s", SpecVersion)}}, nil
		}
		return &parsed{problems: []Problem{errorAt("version", "version must be one of %s, not %q", strings.Join(SupportedVersions, ", "), fmt.Sprint(doc["version"]))}}, nil
	}
	if ps := jsonValues(generic); len(ps) > 0 && version == Version03 {
		return &parsed{version: version, problems: ps}, nil
	}
	if ps := schemaProblems(version, generic); len(ps) > 0 {
		return &parsed{version: version, problems: ps}, nil
	}
	raw, err := json.Marshal(generic)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	m, err := decodeDoc(version, raw)
	if err != nil {
		return nil, err
	}
	var ps []Problem
	if len(m.Datasets) > lim.MaxDatasets {
		ps = append(ps, errorAt("datasets", "at most %d datasets are allowed", lim.MaxDatasets))
	}
	for i, d := range m.Datasets {
		if len(d.Fields) > lim.MaxFields {
			ps = append(ps, errorAt(fmt.Sprintf("datasets[%d].fields", i), "at most %d fields per dataset are allowed", lim.MaxFields))
		}
		if len(d.Metrics) > lim.MaxMetrics {
			ps = append(ps, errorAt(fmt.Sprintf("datasets[%d].metrics", i), "at most %d metrics per dataset are allowed", lim.MaxMetrics))
		}
	}
	if len(m.Metrics) > lim.MaxMetrics {
		ps = append(ps, errorAt("metrics", "at most %d metrics are allowed", lim.MaxMetrics))
	}
	return &parsed{model: m, version: version, generic: generic, problems: ps}, nil
}

// decodeDoc decodes a schema-valid document of version into the internal model.
func decodeDoc(version string, raw []byte) (*Model, error) {
	strict := func(v any) error {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		dec.UseNumber() // numbers in ai_context and extension data stay exact
		if err := dec.Decode(v); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		return nil
	}
	if version == Version02 {
		var d model02
		if err := strict(&d); err != nil {
			return nil, err
		}
		return fromModel02(&d), nil
	}
	var m Model
	if err := strict(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

// unrepresentable reports content that m's version has no place for.
func unrepresentable(m *Model) []Problem {
	var ps []Problem
	if m.Version == Version02 {
		for i, r := range m.Relationships {
			if r.Cardinality != "" {
				ps = append(ps, errorAt(fmt.Sprintf("relationships[%d].cardinality", i), "cardinality needs spec %s; upgrade the model or remove it", Version03))
			}
		}
		eachPresentation(m, func(path, prop string) {
			ps = append(ps, errorAt(path+"."+prop, "%s needs spec %s; upgrade the model or remove it", prop, Version03))
		})
	}
	return ps
}

// ParseModelJSON reads a model in the internal JSON shape (as the UI sends
// it), and validates it as the document of its version it would be stored as.
func ParseModelJSON(raw []byte, lim Limits) (*Model, []Problem, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	var m Model
	if err := dec.Decode(&m); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if !Supported(m.Version) {
		return nil, []Problem{errorAt("version", "version must be one of %s, not %q", strings.Join(SupportedVersions, ", "), m.Version)}, nil
	}
	// What the document of this version cannot hold would be dropped on the
	// way; report it instead.
	if ps := unrepresentable(&m); len(ps) > 0 {
		return nil, ps, nil
	}
	doc, err := MarshalJSON(&m)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return Parse(doc, lim)
}

// decodeGeneric parses YAML into plain maps/slices/scalars, refusing anchors,
// aliases, multiple documents and non-string keys, within the size limits.
func decodeGeneric(data []byte, lim Limits) (any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: the document is empty", ErrInvalid)
		}
		return nil, fmt.Errorf("%w: %s", ErrInvalid, strings.TrimPrefix(err.Error(), "yaml: "))
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("%w: only one YAML document is allowed", ErrInvalid)
	}
	nodes := 0
	var conv func(n *yaml.Node, depth int) (any, error)
	conv = func(n *yaml.Node, depth int) (any, error) {
		nodes++
		if nodes > lim.MaxNodes {
			return nil, fmt.Errorf("%w: the document is too large", ErrInvalid)
		}
		if depth > lim.MaxDepth {
			return nil, fmt.Errorf("%w: the document is nested too deeply", ErrInvalid)
		}
		if n.Anchor != "" || n.Kind == yaml.AliasNode {
			return nil, fmt.Errorf("%w: YAML anchors and aliases are not allowed (line %d)", ErrInvalid, n.Line)
		}
		switch n.Kind {
		case yaml.DocumentNode:
			if len(n.Content) == 0 {
				return nil, fmt.Errorf("%w: the document is empty", ErrInvalid)
			}
			return conv(n.Content[0], depth)
		case yaml.MappingNode:
			out := make(map[string]any, len(n.Content)/2)
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := n.Content[i]
				if k.Kind != yaml.ScalarNode || (k.Tag != "!!str" && k.Tag != "") {
					if k.Kind == yaml.ScalarNode && k.Tag == "!!merge" {
						return nil, fmt.Errorf("%w: YAML merge keys are not allowed (line %d)", ErrInvalid, k.Line)
					}
					if k.Kind != yaml.ScalarNode {
						return nil, fmt.Errorf("%w: mapping keys must be strings (line %d)", ErrInvalid, k.Line)
					}
				}
				if _, dup := out[k.Value]; dup {
					return nil, fmt.Errorf("%w: duplicate key %q (line %d)", ErrInvalid, k.Value, k.Line)
				}
				v, err := conv(n.Content[i+1], depth+1)
				if err != nil {
					return nil, err
				}
				out[k.Value] = v
			}
			return out, nil
		case yaml.SequenceNode:
			out := make([]any, 0, len(n.Content))
			for _, c := range n.Content {
				v, err := conv(c, depth+1)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			return out, nil
		case yaml.ScalarNode:
			switch n.ShortTag() {
			case "!!null":
				return nil, nil
			case "!!bool":
				var b bool
				if err := n.Decode(&b); err != nil {
					return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
				}
				return b, nil
			case "!!int", "!!float":
				num, err := jsonNumber(n.Value)
				if err != nil {
					return nil, fmt.Errorf("%w: line %d: %v", ErrInvalid, n.Line, err)
				}
				return num, nil
			case "!!timestamp", "!!binary":
				// Not JSON values; kept as text, except in extension data
				// (see jsonValues).
				return yamlScalar{tag: n.ShortTag(), value: n.Value, line: n.Line}, nil
			default:
				return n.Value, nil
			}
		}
		return nil, fmt.Errorf("%w: unsupported YAML node (line %d)", ErrInvalid, n.Line)
	}
	return conv(&doc, 0)
}

var jsonNumberRE = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][-+]?[0-9]+)?$`)

// jsonNumber returns a YAML number as a JSON number: as written when it is
// one already, otherwise in its shortest form (0x1F, 0o17, 1_000, +1, .5).
// Infinity and NaN have no JSON form and are refused.
func jsonNumber(s string) (json.Number, error) {
	if jsonNumberRE.MatchString(s) {
		if f, err := strconv.ParseFloat(s, 64); err != nil && math.IsInf(f, 0) {
			return "", fmt.Errorf("%s is too large for a JSON number", s)
		}
		return json.Number(s), nil
	}
	plain := strings.ReplaceAll(s, "_", "")
	if i, err := strconv.ParseInt(plain, 0, 64); err == nil {
		return json.Number(strconv.FormatInt(i, 10)), nil
	}
	switch strings.ToLower(strings.TrimLeft(plain, "+-")) {
	case ".inf", ".nan":
		return "", fmt.Errorf("%s is not a JSON number (JSON has no infinity or NaN); quote it to store text", s)
	}
	f, err := strconv.ParseFloat(plain, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return "", fmt.Errorf("%s is not a number JSON can hold; quote it to store text", s)
	}
	return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), nil
}

// yamlScalar is a YAML timestamp or binary value, which JSON has no type for.
type yamlScalar struct {
	tag, value string
	line       int
}

// jsonValues replaces every yamlScalar in doc with its text, and reports
// those inside nonportable_extensions data: data must be JSON, and a YAML
// timestamp there would silently become a string (as upstream's validator
// rules, a schema error).
func jsonValues(doc any) []Problem {
	var ps []Problem
	var walk func(v any, path string, inData bool) any
	walk = func(v any, path string, inData bool) any {
		switch t := v.(type) {
		case yamlScalar:
			if inData {
				what := map[string]string{"!!timestamp": "a YAML timestamp", "!!binary": "YAML binary data"}[t.tag]
				ps = append(ps, errorAt(path, "%s (line %d) is not a JSON value; quote it to store text", what, t.line))
			}
			return t.value
		case map[string]any:
			for k, x := range t {
				t[k] = walk(x, joinPath(path, k), inData || (k == "data" && extensionRE.MatchString(path)))
			}
		case []any:
			for i, x := range t {
				t[i] = walk(x, fmt.Sprintf("%s[%d]", path, i), inData)
			}
		}
		return v
	}
	walk(doc, "", false)
	sort.Slice(ps, func(i, j int) bool { return ps[i].Path < ps[j].Path })
	return ps
}

var extensionRE = regexp.MustCompile(`(^|\.)nonportable_extensions\[[0-9]+\]$`)

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

var printer = message.NewPrinter(language.English)

// schemaProblems validates doc against the schema of version. A version
// with several schemas (0.2.0.dev0 changed over time) accepts a document any
// of them accepts; otherwise the current schema's problems are reported.
func schemaProblems(version string, doc any) []Problem {
	var first []Problem
	for i, raw := range specs[version].schemas {
		sch, err := compile(raw)
		if err != nil {
			return []Problem{errorAt("", "the Ossie schema could not be loaded: %v", err)}
		}
		ps := validationProblems(sch.Validate(doc))
		if len(ps) == 0 {
			return nil
		}
		if i == 0 {
			first = ps
		}
	}
	return first
}

func validationProblems(err error) []Problem {
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return []Problem{errorAt("", "%v", err)}
	}
	var out []Problem
	seen := map[string]bool{}
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			p := errorAt(jsonPath(e.InstanceLocation), "%s", e.ErrorKind.LocalizedString(printer))
			if !seen[p.Path+p.Message] {
				seen[p.Path+p.Message] = true
				out = append(out, p)
			}
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	return out
}

// jsonPath renders an instance location as datasets[0].fields[2].name.
func jsonPath(loc []string) string {
	var b strings.Builder
	for _, s := range loc {
		if _, err := strconv.Atoi(s); err == nil {
			b.WriteString("[" + s + "]")
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(s)
	}
	return b.String()
}
