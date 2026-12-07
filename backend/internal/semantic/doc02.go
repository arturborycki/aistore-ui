package semantic

import (
	"encoding/json"
	"io"
	"strings"
)

// The 0.2.0.dev0 document shape. It differs from the internal (0.3.0.dev0)
// shape in names (custom_extensions, expression.dialects), in extension data
// (a string, not an object), and has no relationship cardinality.

type model02 struct {
	Version          string           `json:"version" yaml:"version"`
	Name             string           `json:"name" yaml:"name"`
	Description      string           `json:"description,omitempty" yaml:"description,omitempty"`
	AIContext        any              `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	Datasets         []dataset02      `json:"datasets" yaml:"datasets"`
	Relationships    []relationship02 `json:"relationships,omitempty" yaml:"relationships,omitempty"`
	Metrics          []metric02       `json:"metrics,omitempty" yaml:"metrics,omitempty"`
	CustomExtensions []extension02    `json:"custom_extensions,omitempty" yaml:"custom_extensions,omitempty"`
}

type dataset02 struct {
	Name             string        `json:"name" yaml:"name"`
	Source           string        `json:"source" yaml:"source"`
	PrimaryKey       []string      `json:"primary_key,omitempty" yaml:"primary_key,omitempty,flow"`
	UniqueKeys       [][]string    `json:"unique_keys,omitempty" yaml:"unique_keys,omitempty"`
	Description      string        `json:"description,omitempty" yaml:"description,omitempty"`
	AIContext        any           `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	Fields           []field02     `json:"fields,omitempty" yaml:"fields,omitempty"`
	Metrics          []metric02    `json:"metrics,omitempty" yaml:"metrics,omitempty"`
	CustomExtensions []extension02 `json:"custom_extensions,omitempty" yaml:"custom_extensions,omitempty"`
}

type field02 struct {
	Name             string        `json:"name" yaml:"name"`
	Expression       expression02  `json:"expression" yaml:"expression"`
	Dimension        *Dimension    `json:"dimension,omitempty" yaml:"dimension,omitempty"`
	Label            string        `json:"label,omitempty" yaml:"label,omitempty"`
	Description      string        `json:"description,omitempty" yaml:"description,omitempty"`
	Datatype         string        `json:"datatype,omitempty" yaml:"datatype,omitempty"`
	AIContext        any           `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	CustomExtensions []extension02 `json:"custom_extensions,omitempty" yaml:"custom_extensions,omitempty"`
}

type relationship02 struct {
	Name             string        `json:"name" yaml:"name"`
	From             string        `json:"from" yaml:"from"`
	To               string        `json:"to" yaml:"to"`
	FromColumns      []string      `json:"from_columns" yaml:"from_columns,flow"`
	ToColumns        []string      `json:"to_columns" yaml:"to_columns,flow"`
	AIContext        any           `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	CustomExtensions []extension02 `json:"custom_extensions,omitempty" yaml:"custom_extensions,omitempty"`
}

type metric02 struct {
	Name             string        `json:"name" yaml:"name"`
	Expression       expression02  `json:"expression" yaml:"expression"`
	Description      string        `json:"description,omitempty" yaml:"description,omitempty"`
	Datatype         string        `json:"datatype,omitempty" yaml:"datatype,omitempty"`
	AIContext        any           `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	CustomExtensions []extension02 `json:"custom_extensions,omitempty" yaml:"custom_extensions,omitempty"`
}

type expression02 struct {
	Portable string              `json:"sql,omitempty" yaml:"sql,omitempty"`
	Dialects []DialectExpression `json:"dialects,omitempty" yaml:"dialects,omitempty"`
}

type extension02 struct {
	VendorName string `json:"vendor_name" yaml:"vendor_name"`
	Data       string `json:"data" yaml:"data"`
}

// ---------------------------------------------------------------- 0.2 → internal

func fromExt02(in []extension02) []Extension {
	if in == nil {
		return nil
	}
	out := make([]Extension, len(in))
	for i, e := range in {
		out[i] = Extension{VendorName: e.VendorName, Data: e.Data}
	}
	return out
}

func fromExpr02(e expression02) Expression {
	return Expression{Portable: e.Portable, Dialects: e.Dialects}
}

func fromMetrics02(in []metric02) []Metric {
	if in == nil {
		return nil
	}
	out := make([]Metric, len(in))
	for i, m := range in {
		out[i] = Metric{Name: m.Name, Expression: fromExpr02(m.Expression), Description: m.Description, Datatype: m.Datatype, AIContext: m.AIContext, Extensions: fromExt02(m.CustomExtensions)}
	}
	return out
}

func fromModel02(d *model02) *Model {
	m := &Model{Version: d.Version, Name: d.Name, Description: d.Description, AIContext: d.AIContext, Metrics: fromMetrics02(d.Metrics), Extensions: fromExt02(d.CustomExtensions)}
	m.Datasets = make([]Dataset, len(d.Datasets))
	for i, ds := range d.Datasets {
		out := Dataset{Name: ds.Name, Source: ds.Source, PrimaryKey: ds.PrimaryKey, UniqueKeys: ds.UniqueKeys, Description: ds.Description, AIContext: ds.AIContext,
			Metrics: fromMetrics02(ds.Metrics), Extensions: fromExt02(ds.CustomExtensions)}
		for _, f := range ds.Fields {
			out.Fields = append(out.Fields, Field{Name: f.Name, Expression: fromExpr02(f.Expression), Dimension: f.Dimension, Label: f.Label, Description: f.Description,
				Datatype: f.Datatype, AIContext: f.AIContext, Extensions: fromExt02(f.CustomExtensions)})
		}
		m.Datasets[i] = out
	}
	for _, r := range d.Relationships {
		m.Relationships = append(m.Relationships, Relationship{Name: r.Name, From: r.From, To: r.To, FromColumns: r.FromColumns, ToColumns: r.ToColumns,
			AIContext: r.AIContext, Extensions: fromExt02(r.CustomExtensions)})
	}
	return m
}

// ---------------------------------------------------------------- internal → 0.2

// dataString is extension data as 0.2.0.dev0 writes it: a string, normally
// JSON. It is the inverse of dataObject: {"value": s} where s is a string
// that is not a JSON object (the shape dataObject wraps such a string in)
// becomes s again, so data round-trips between the versions.
func dataString(data any) string {
	switch t := data.(type) {
	case string:
		return t
	case map[string]any:
		if v, ok := t["value"].(string); ok && len(t) == 1 {
			if _, isObject := jsonObject(v); !isObject {
				return v
			}
		}
	}
	return string(dataJSON(data))
}

func toExt02(in []Extension) []extension02 {
	if in == nil {
		return nil
	}
	out := make([]extension02, len(in))
	for i, e := range in {
		out[i] = extension02{VendorName: e.VendorName, Data: dataString(e.Data)}
	}
	return out
}

func toExpr02(e Expression) expression02 {
	return expression02{Portable: e.Portable, Dialects: e.Dialects}
}

func toMetrics02(in []Metric) []metric02 {
	if in == nil {
		return nil
	}
	out := make([]metric02, len(in))
	for i, m := range in {
		out[i] = metric02{Name: m.Name, Expression: toExpr02(m.Expression), Description: m.Description, Datatype: m.Datatype, AIContext: m.AIContext, CustomExtensions: toExt02(m.Extensions)}
	}
	return out
}

// toModel02 converts to the 0.2.0.dev0 shape. Relationship cardinality has no
// place there; Validate reports it as an error for 0.2.0.dev0 models.
func toModel02(m *Model) *model02 {
	d := &model02{Version: m.Version, Name: m.Name, Description: m.Description, AIContext: m.AIContext, Metrics: toMetrics02(m.Metrics), CustomExtensions: toExt02(m.Extensions)}
	d.Datasets = make([]dataset02, len(m.Datasets))
	for i, ds := range m.Datasets {
		out := dataset02{Name: ds.Name, Source: ds.Source, PrimaryKey: ds.PrimaryKey, UniqueKeys: ds.UniqueKeys, Description: ds.Description, AIContext: ds.AIContext,
			Metrics: toMetrics02(ds.Metrics), CustomExtensions: toExt02(ds.Extensions)}
		for _, f := range ds.Fields {
			out.Fields = append(out.Fields, field02{Name: f.Name, Expression: toExpr02(f.Expression), Dimension: f.Dimension, Label: f.Label, Description: f.Description,
				Datatype: f.Datatype, AIContext: f.AIContext, CustomExtensions: toExt02(f.Extensions)})
		}
		d.Datasets[i] = out
	}
	for _, r := range m.Relationships {
		d.Relationships = append(d.Relationships, relationship02{Name: r.Name, From: r.From, To: r.To, FromColumns: r.FromColumns, ToColumns: r.ToColumns,
			AIContext: r.AIContext, CustomExtensions: toExt02(r.Extensions)})
	}
	return d
}

// ---------------------------------------------------------------- 0.3 data objects

// dataObject is extension data as 0.3.0.dev0 requires it: an object. A
// 0.2.0.dev0 string that holds a JSON object becomes that object; any other
// string is kept under "value", so nothing is lost (dataString reverses it).
func dataObject(data any) (map[string]any, bool) {
	switch t := data.(type) {
	case map[string]any:
		return t, true
	case string:
		if obj, ok := jsonObject(t); ok {
			return obj, true
		}
		return map[string]any{"value": t}, false
	case nil:
		return map[string]any{}, true
	default:
		return map[string]any{"value": t}, false
	}
}

// jsonObject decodes s when it is exactly one JSON object. Numbers are kept
// as written (json.Number), so large integers survive a round trip.
func jsonObject(s string) (map[string]any, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var obj map[string]any
	if dec.Decode(&obj) != nil || obj == nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false // trailing content
	}
	return obj, true
}
