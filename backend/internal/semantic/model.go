// Package semantic implements Apache Ossie semantic models for the catalog:
// a typed model covering the supported spec versions, strict parsing,
// validation (each version's official JSON Schema plus structural and
// catalog checks), canonical
// serialization, generation from Iceberg schemas, drift detection against the
// live catalog, storage as objects in AIStor, and the HTTP APIs that serve them.
package semantic

import (
	"encoding/json"
	"sort"
	"strings"
)

// VendorName marks the extensions this UI writes to track Iceberg identity
// (table UUIDs, field IDs). Other tools ignore them.
const VendorName = "AISTOR_CATALOG"

// Dialects lists well-known expression dialects (any non-empty name is
// accepted since 0.2.0.dev0); DataTypes are the portable data types.
var (
	Dialects  = []string{"ANSI_SQL", "SNOWFLAKE", "MDX", "TABLEAU", "DATABRICKS", "MAQL", "BIGQUERY", "SIGMA", "THOUGHTSPOT", "DAX", "OSSIE_SQL_2026", "DUCKDB"}
	DataTypes = []string{"String", "Integer", "Decimal", "Float", "Boolean", "Date", "Time", "DateTime", "DateTimeTz", "Opaque"}
	// Cardinalities of a relationship (0.3.0.dev0); absent means ManyToOne.
	Cardinalities = []string{"ManyToOne", "OneToOne", "OneToMany"}
	// Vocabularies of extended_metadata (0.3.0.dev0); the schema enforces them.
	DefaultAggregations      = []string{"sum", "avg", "min", "max", "count", "count_distinct", "median", "stddev", "variance", "none"}
	DefaultTimeGranularities = []string{"day", "week", "month", "quarter", "year", "auto"}
	DesiredDirections        = []string{"higher_is_better", "lower_is_better", "neutral"}
)

// sqlDialects are the dialects whose expressions are SQL-like, so column
// references can be extracted and checked.
var sqlDialects = map[string]bool{"ANSI_SQL": true, "SNOWFLAKE": true, "DATABRICKS": true, "BIGQUERY": true, "OSSIE_SQL_2026": true, "DUCKDB": true}

// Model is one Ossie document, in the shape of the latest supported version
// (0.3.0.dev0 names: nonportable_extensions, nonportable_dialects). Version
// says which spec the stored document follows; Parse and the Marshal
// functions convert from and to the older shapes. Field order is the
// canonical output order.
type Model struct {
	Version       string         `json:"version" yaml:"version"`
	Name          string         `json:"name" yaml:"name"`
	Description   string         `json:"description,omitempty" yaml:"description,omitempty"`
	AIContext     any            `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	Datasets      []Dataset      `json:"datasets" yaml:"datasets"`
	Relationships []Relationship `json:"relationships,omitempty" yaml:"relationships,omitempty"`
	Metrics       []Metric       `json:"metrics,omitempty" yaml:"metrics,omitempty"`
	Extensions    []Extension    `json:"nonportable_extensions,omitempty" yaml:"nonportable_extensions,omitempty"`
}

type Dataset struct {
	Name        string     `json:"name" yaml:"name"`
	Source      string     `json:"source" yaml:"source"`
	PrimaryKey  []string   `json:"primary_key,omitempty" yaml:"primary_key,omitempty,flow"`
	UniqueKeys  [][]string `json:"unique_keys,omitempty" yaml:"unique_keys,omitempty"`
	Description string     `json:"description,omitempty" yaml:"description,omitempty"`
	AIContext   any        `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	Fields      []Field    `json:"fields,omitempty" yaml:"fields,omitempty"`
	// Metrics are dataset-scoped (since 0.2.0.dev0): they reference the
	// dataset's own fields by plain name, or its source columns as source.x.
	Metrics    []Metric    `json:"metrics,omitempty" yaml:"metrics,omitempty"`
	Extensions []Extension `json:"nonportable_extensions,omitempty" yaml:"nonportable_extensions,omitempty"`
}

type Field struct {
	Name       string     `json:"name" yaml:"name"`
	Expression Expression `json:"expression" yaml:"expression"`
	Dimension  *Dimension `json:"dimension,omitempty" yaml:"dimension,omitempty"`
	Label      string     `json:"label,omitempty" yaml:"label,omitempty"`
	// DisplayName (0.3.0.dev0) is the name shown to users; references use Name.
	DisplayName string `json:"display_name,omitempty" yaml:"display_name,omitempty"`
	Description string `json:"description,omitempty" yaml:"description,omitempty"`
	Datatype    string `json:"datatype,omitempty" yaml:"datatype,omitempty"`
	AIContext   any    `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	// ExtendedMetadata (0.3.0.dev0) holds hints that never change query results.
	ExtendedMetadata *FieldMetadata `json:"extended_metadata,omitempty" yaml:"extended_metadata,omitempty"`
	Extensions       []Extension    `json:"nonportable_extensions,omitempty" yaml:"nonportable_extensions,omitempty"`
}

// FieldMetadata is a field's extended_metadata (0.3.0.dev0). Keys are in
// the upstream schema's order.
type FieldMetadata struct {
	DefaultAggregation     string   `json:"default_aggregation,omitempty" yaml:"default_aggregation,omitempty"`
	DefaultTimeGranularity string   `json:"default_time_granularity,omitempty" yaml:"default_time_granularity,omitempty"`
	Hidden                 *bool    `json:"hidden,omitempty" yaml:"hidden,omitempty"`
	GroupLabels            []string `json:"group_labels,omitempty" yaml:"group_labels,omitempty"`
}

// MetricMetadata is a metric's extended_metadata (0.3.0.dev0).
type MetricMetadata struct {
	DesiredDirection string   `json:"desired_direction,omitempty" yaml:"desired_direction,omitempty"`
	Hidden           *bool    `json:"hidden,omitempty" yaml:"hidden,omitempty"`
	GroupLabels      []string `json:"group_labels,omitempty" yaml:"group_labels,omitempty"`
}

type Dimension struct {
	IsTime *bool `json:"is_time,omitempty" yaml:"is_time,omitempty"`
}

type Relationship struct {
	Name        string   `json:"name" yaml:"name"`
	From        string   `json:"from" yaml:"from"`
	To          string   `json:"to" yaml:"to"`
	FromColumns []string `json:"from_columns" yaml:"from_columns,flow"`
	ToColumns   []string `json:"to_columns" yaml:"to_columns,flow"`
	// Cardinality (0.3.0.dev0): ManyToOne (the default), OneToOne or OneToMany.
	Cardinality string      `json:"cardinality,omitempty" yaml:"cardinality,omitempty"`
	AIContext   any         `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	Extensions  []Extension `json:"nonportable_extensions,omitempty" yaml:"nonportable_extensions,omitempty"`
}

type Metric struct {
	Name       string     `json:"name" yaml:"name"`
	Expression Expression `json:"expression" yaml:"expression"`
	// DisplayName (0.3.0.dev0) is the name shown to users; references use Name.
	DisplayName      string          `json:"display_name,omitempty" yaml:"display_name,omitempty"`
	Description      string          `json:"description,omitempty" yaml:"description,omitempty"`
	Datatype         string          `json:"datatype,omitempty" yaml:"datatype,omitempty"`
	AIContext        any             `json:"ai_context,omitempty" yaml:"ai_context,omitempty"`
	ExtendedMetadata *MetricMetadata `json:"extended_metadata,omitempty" yaml:"extended_metadata,omitempty"`
	Extensions       []Extension     `json:"nonportable_extensions,omitempty" yaml:"nonportable_extensions,omitempty"`
}

// Expression is a portable expression (sql, written in OSSIE_SQL_2026), and
// optionally the same expression in other dialects. 0.2.0.dev0 documents
// call the dialect list "dialects".
type Expression struct {
	Portable string              `json:"sql,omitempty" yaml:"sql,omitempty"`
	Dialects []DialectExpression `json:"nonportable_dialects,omitempty" yaml:"nonportable_dialects,omitempty"`
}

type DialectExpression struct {
	Dialect    string `json:"dialect" yaml:"dialect"`
	Expression string `json:"expression" yaml:"expression"`
}

// Extension is vendor-specific data. Data is an object (0.3.0.dev0) or, as
// read from a 0.2.0.dev0 document, a string; each is converted when the
// model is written in the other version.
type Extension struct {
	VendorName string `json:"vendor_name" yaml:"vendor_name"`
	Data       any    `json:"data" yaml:"data"`
}

// portableDialect is the dialect of Expression.SQL.
const portableDialect = "OSSIE_SQL_2026"

// SQL returns the portable expression, or else the first SQL-like dialect.
func (e Expression) SQL() (dialect, expr string, ok bool) {
	if e.Portable != "" {
		return portableDialect, e.Portable, true
	}
	for _, want := range []string{"ANSI_SQL", portableDialect, "DATABRICKS", "SNOWFLAKE", "BIGQUERY", nestedDialect} {
		for _, d := range e.Dialects {
			if d.Dialect == want {
				return d.Dialect, d.Expression, true
			}
		}
	}
	return "", "", false
}

// All returns every expression with its dialect, the portable one first.
func (e Expression) All() []DialectExpression {
	var out []DialectExpression
	if e.Portable != "" {
		out = append(out, DialectExpression{Dialect: portableDialect, Expression: e.Portable})
	}
	return append(out, e.Dialects...)
}

// Simple builds a portable SQL expression.
func Simple(expr string) Expression { return Expression{Portable: expr} }

// ---------------------------------------------------------------- catalog extensions

// DatasetExt ties a dataset to an Iceberg table.
type DatasetExt struct {
	TableUUID string   `json:"tableUuid"`
	Warehouse string   `json:"warehouse"`
	Namespace []string `json:"namespace"`
	Table     string   `json:"table"`
	SchemaID  *int     `json:"schemaId,omitempty"`
}

// FieldExt ties a field to an Iceberg column.
type FieldExt struct {
	FieldID     int    `json:"fieldId"`
	IcebergType string `json:"icebergType,omitempty"`
}

// dataJSON returns extension data as JSON: a string is taken to hold JSON
// (as 0.2.0.dev0 documents write it), anything else is encoded.
func dataJSON(data any) []byte {
	if s, ok := data.(string); ok {
		return []byte(s)
	}
	b, _ := json.Marshal(data)
	return b
}

func findExt(exts []Extension, out any) bool {
	for _, e := range exts {
		if e.VendorName == VendorName && json.Unmarshal(dataJSON(e.Data), out) == nil {
			return true
		}
	}
	return false
}

func setExt(exts []Extension, v any) []Extension {
	b, _ := json.Marshal(v)
	var data map[string]any
	_ = json.Unmarshal(b, &data)
	var out []Extension
	done := false
	for _, e := range exts {
		if e.VendorName == VendorName {
			if !done {
				out = append(out, Extension{VendorName: VendorName, Data: data})
				done = true
			}
			continue
		}
		out = append(out, e)
	}
	if !done {
		out = append(out, Extension{VendorName: VendorName, Data: data})
	}
	return out
}

func (d *Dataset) Ext() (DatasetExt, bool) {
	var x DatasetExt
	ok := findExt(d.Extensions, &x) && x.TableUUID != ""
	return x, ok
}

func (d *Dataset) SetExt(x DatasetExt) { d.Extensions = setExt(d.Extensions, x) }

func (f *Field) Ext() (FieldExt, bool) {
	var x FieldExt
	ok := findExt(f.Extensions, &x) && x.FieldID > 0
	return x, ok
}

func (f *Field) SetExt(x FieldExt) { f.Extensions = setExt(f.Extensions, x) }

// ---------------------------------------------------------------- lookups

func (m *Model) Dataset(name string) *Dataset {
	for i := range m.Datasets {
		if m.Datasets[i].Name == name {
			return &m.Datasets[i]
		}
	}
	return nil
}

func (d *Dataset) Field(name string) *Field {
	for i := range d.Fields {
		if d.Fields[i].Name == name {
			return &d.Fields[i]
		}
	}
	return nil
}

// Metric returns the dataset-scoped metric name.
func (d *Dataset) Metric(name string) *Metric {
	for i := range d.Metrics {
		if d.Metrics[i].Name == name {
			return &d.Metrics[i]
		}
	}
	return nil
}

// AIContextText flattens an ai_context value (string or object) into search text.
func AIContextText(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case map[string]any:
		var out []string
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			switch x := t[k].(type) {
			case string:
				out = append(out, x)
			case []any:
				for _, s := range x {
					if str, ok := s.(string); ok {
						out = append(out, str)
					}
				}
			}
		}
		return out
	}
	return nil
}

// Synonyms returns ai_context.synonyms, if any.
func Synonyms(v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	list, _ := m["synonyms"].([]any)
	out := make([]string, 0, len(list))
	for _, s := range list {
		if str, ok := s.(string); ok {
			out = append(out, str)
		}
	}
	return out
}

func lower(s string) string { return strings.ToLower(s) }
