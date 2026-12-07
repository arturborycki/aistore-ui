package semantic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

func yamlHeader(version string) string {
	return "# yaml-language-server: $schema=" + SchemaURL(version) + "\n" +
		"# Apache Ossie semantic model (spec " + version + "), managed with the AIStor Catalog UI.\n"
}

// MarshalYAML renders the canonical YAML document of m in the shape of its
// version: fixed key order, two-space indentation, sorted keys inside
// ai_context and extension data. The same model always yields the same
// bytes, so diffs and ETags are meaningful.
func MarshalYAML(m *Model) ([]byte, error) {
	doc, version, err := document(m)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(yamlHeader(version))
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// MarshalJSON renders the canonical JSON document of m in the shape of its version.
func MarshalJSON(m *Model) ([]byte, error) {
	doc, _, err := document(m)
	if err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// document returns the value to encode for m: the internal model for
// 0.3.0.dev0 (with extension data as objects), the 0.2.0.dev0 shape otherwise.
func document(m *Model) (any, string, error) {
	n := normalize(m)
	switch n.Version {
	case Version03:
		eachExtensionPath(n, func(_ string, exts []Extension) {
			for i := range exts {
				exts[i].Data, _ = dataObject(exts[i].Data)
			}
		})
		eachValue(n, numbersAsWritten)
		return n, n.Version, nil
	case Version02:
		eachValue(n, numbersAsWritten)
		return toModel02(n), n.Version, nil
	}
	return nil, "", fmt.Errorf("%w: version must be one of %s, not %q", ErrInvalid, strings.Join(SupportedVersions, ", "), n.Version)
}

// number is a JSON number as written in the source document. Numbers are
// decoded as json.Number so they stay exact; yaml.v3 would write a
// json.Number as a string, so documents carry this type instead.
type number string

func (n number) MarshalJSON() ([]byte, error) { return []byte(n), nil }

func (n number) MarshalYAML() (any, error) {
	return &yaml.Node{Kind: yaml.ScalarNode, Value: string(n)}, nil
}

// numbersAsWritten replaces every json.Number inside v with a number.
func numbersAsWritten(v any) any {
	switch t := v.(type) {
	case json.Number:
		return number(t)
	case map[string]any:
		for k, x := range t {
			t[k] = numbersAsWritten(x)
		}
	case []any:
		for i, x := range t {
			t[i] = numbersAsWritten(x)
		}
	}
	return v
}

// eachValue replaces every free-form value of m (ai_context, extension
// data) with f of it.
func eachValue(m *Model, f func(any) any) {
	m.AIContext = f(m.AIContext)
	metrics := func(ms []Metric) {
		for i := range ms {
			ms[i].AIContext = f(ms[i].AIContext)
		}
	}
	for i := range m.Datasets {
		d := &m.Datasets[i]
		d.AIContext = f(d.AIContext)
		for j := range d.Fields {
			d.Fields[j].AIContext = f(d.Fields[j].AIContext)
		}
		metrics(d.Metrics)
	}
	for i := range m.Relationships {
		m.Relationships[i].AIContext = f(m.Relationships[i].AIContext)
	}
	metrics(m.Metrics)
	eachExtensionPath(m, func(_ string, exts []Extension) {
		for i := range exts {
			exts[i].Data = f(exts[i].Data)
		}
	})
}

// normalize returns a deep copy with empty optional collections dropped, so
// that "absent" and "empty" serialize identically. A model without a
// version gets the newest one.
func normalize(m *Model) *Model {
	c := clone(m)
	if c.Version == "" {
		c.Version = SpecVersion
	}
	c.AIContext = normAI(c.AIContext)
	for i := range c.Datasets {
		d := &c.Datasets[i]
		d.AIContext = normAI(d.AIContext)
		if len(d.PrimaryKey) == 0 {
			d.PrimaryKey = nil
		}
		if len(d.UniqueKeys) == 0 {
			d.UniqueKeys = nil
		}
		for j := range d.Fields {
			f := &d.Fields[j]
			f.AIContext = normAI(f.AIContext)
			f.Expression = normExpr(f.Expression)
			if f.Dimension != nil && f.Dimension.IsTime == nil {
				f.Dimension = nil
			}
			if x := f.ExtendedMetadata; x != nil {
				if len(x.GroupLabels) == 0 {
					x.GroupLabels = nil
				}
				if x.DefaultAggregation == "" && x.DefaultTimeGranularity == "" && x.Hidden == nil && x.GroupLabels == nil {
					f.ExtendedMetadata = nil
				}
			}
		}
		normMetrics(d.Metrics)
		if len(d.Metrics) == 0 {
			d.Metrics = nil
		}
	}
	for i := range c.Relationships {
		c.Relationships[i].AIContext = normAI(c.Relationships[i].AIContext)
	}
	normMetrics(c.Metrics)
	return c
}

func normMetrics(ms []Metric) {
	for i := range ms {
		ms[i].AIContext = normAI(ms[i].AIContext)
		ms[i].Expression = normExpr(ms[i].Expression)
		if x := ms[i].ExtendedMetadata; x != nil {
			if len(x.GroupLabels) == 0 {
				x.GroupLabels = nil
			}
			if x.DesiredDirection == "" && x.Hidden == nil && x.GroupLabels == nil {
				ms[i].ExtendedMetadata = nil
			}
		}
	}
}

func normExpr(e Expression) Expression {
	if len(e.Dialects) == 0 {
		e.Dialects = nil
	}
	return e
}

// clone deep-copies a model.
func clone(m *Model) *Model {
	b, _ := json.Marshal(m)
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber() // numbers in ai_context and extension data stay exact
	var c Model
	_ = dec.Decode(&c)
	return &c
}

// normAI drops empty ai_context values (empty string, empty object, empty lists).
func normAI(v any) any {
	switch t := v.(type) {
	case string:
		if t == "" {
			return nil
		}
		return t
	case map[string]any:
		out := map[string]any{}
		for k, x := range t {
			switch y := x.(type) {
			case nil:
				continue
			case string:
				if y == "" {
					continue
				}
			case []any:
				if len(y) == 0 {
					continue
				}
			}
			out[k] = x
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return v
}
