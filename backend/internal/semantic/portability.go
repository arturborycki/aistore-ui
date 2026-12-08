package semantic

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// The portability report says, for every field and metric expression,
// whether tools that know only the portable language (OSSIE_SQL_2026, the
// top-level sql) can use it. It follows upstream's validation/validate.py
// --report (portability_report): the same expressions, forms and extension
// counts. The grade and the portable/both/dialect_only categories are this
// server's additions; upstream prints counts only.

// Forms of an expression, the most portable one it has (upstream's names).
const (
	FormPortable = portableDialect // a top-level sql or an OSSIE_SQL_2026 entry
	FormANSI     = "ANSI_SQL"      // an ANSI_SQL entry without either
	FormOther    = "other"         // other dialects alone
)

// Categories of an expression.
const (
	CategoryPortable    = "portable"     // only the portable form
	CategoryBoth        = "both"         // the portable form and dialect entries
	CategoryDialectOnly = "dialect_only" // no portable form
)

// ExpressionPortability is one field or metric expression in the report.
type ExpressionPortability struct {
	Kind string `json:"kind"` // field | metric
	// Name is dataset.field, dataset.metric (dataset-scoped) or metric.
	Name     string `json:"name"`
	Path     string `json:"path"` // e.g. datasets[0].fields[2].expression
	Form     string `json:"form"`
	Category string `json:"category"`
	// Dialects names each dialect once: OSSIE_SQL_2026 first for a top-level
	// sql, then the entries in document order (an OSSIE_SQL_2026 entry that a
	// top-level sql supersedes is left out, as upstream does).
	Dialects []string `json:"dialects"`
}

// FormCounts counts expressions by their most portable form.
type FormCounts struct {
	Total    int `json:"total"`
	Portable int `json:"OSSIE_SQL_2026"`
	ANSI     int `json:"ANSI_SQL"`
	Other    int `json:"other"`
}

// PortabilitySummary counts the report's expressions.
type PortabilitySummary struct {
	Total       int        `json:"total"`
	Portable    int        `json:"portable"`
	Both        int        `json:"both"`
	DialectOnly int        `json:"dialectOnly"`
	Fields      FormCounts `json:"fields"`
	Metrics     FormCounts `json:"metrics"`
	// Dialects counts the expressions that have an entry in each dialect
	// other than OSSIE_SQL_2026.
	Dialects map[string]int `json:"dialects"`
}

// ExtensionReport counts nonportable_extensions entries (custom_extensions
// in 0.2.0.dev0).
type ExtensionReport struct {
	Total int `json:"total"`
	// Share is the entries' part of the document's text: the length of keys
	// and scalar values, as upstream measures it.
	Share   float64        `json:"share"`
	On      map[string]int `json:"on"`      // model, dataset, field, metric, relationship
	Vendors map[string]int `json:"vendors"` // by vendor_name
}

// Portability is the report on one model.
type Portability struct {
	// Grade is A (every expression has a portable form), B (at least 90%),
	// C (75%), D (50%) or F (less).
	Grade string `json:"grade"`
	// PortableShare is the part of the expressions that have a portable form
	// (portable or both); 1 when there are none.
	PortableShare float64                 `json:"portableShare"`
	Summary       PortabilitySummary      `json:"summary"`
	Expressions   []ExpressionPortability `json:"expressions"`
	Extensions    ExtensionReport         `json:"extensions"`
}

// expressionsOf lists the field and metric expressions of m, in upstream's
// order: each dataset's fields, then its metrics, then the model's metrics.
func expressionsOf(m *Model) []ExpressionPortability {
	var out []ExpressionPortability
	add := func(kind, name, path string, e Expression) {
		var dialects []string
		seen := map[string]bool{}
		note := func(d string) {
			if !seen[d] {
				seen[d] = true
				dialects = append(dialects, d)
			}
		}
		if e.Portable != "" {
			note(portableDialect)
		}
		for _, d := range e.Dialects {
			if d.Expression == "" || (d.Dialect == portableDialect && e.Portable != "") {
				continue
			}
			note(d.Dialect)
		}
		if len(dialects) == 0 {
			return
		}
		x := ExpressionPortability{Kind: kind, Name: name, Path: path + ".expression", Dialects: dialects}
		switch {
		case seen[portableDialect]:
			x.Form = FormPortable
		case seen[FormANSI]:
			x.Form = FormANSI
		default:
			x.Form = FormOther
		}
		switch {
		case x.Form != FormPortable:
			x.Category = CategoryDialectOnly
		case len(dialects) > 1:
			x.Category = CategoryBoth
		default:
			x.Category = CategoryPortable
		}
		out = append(out, x)
	}
	for i := range m.Datasets {
		d := &m.Datasets[i]
		for j, f := range d.Fields {
			add("field", d.Name+"."+f.Name, fmt.Sprintf("datasets[%d].fields[%d]", i, j), f.Expression)
		}
		for j, x := range d.Metrics {
			add("metric", d.Name+"."+x.Name, fmt.Sprintf("datasets[%d].metrics[%d]", i, j), x.Expression)
		}
	}
	for i, x := range m.Metrics {
		add("metric", x.Name, fmt.Sprintf("metrics[%d]", i), x.Expression)
	}
	return out
}

// noPortableWarnings are the no_portable_expression warnings of the Ossie
// REST API draft: one per expression without a portable form.
func noPortableWarnings(exprs []ExpressionPortability) []Problem {
	var ps []Problem
	for _, x := range exprs {
		if x.Category != CategoryDialectOnly {
			continue
		}
		what := "Field"
		if x.Kind == "metric" {
			what = "Metric"
		}
		ps = append(ps, warningAt(x.Path, "%s %s has no portable expression (sql or an %s entry); only tools that read %s can use it", what, x.Name, portableDialect, strings.Join(x.Dialects, " or ")))
	}
	return ps
}

// portabilityReport reports on m; generic is the decoded document, for the
// extensions' share of its text.
func portabilityReport(m *Model, generic any) *Portability {
	r := &Portability{
		Expressions: expressionsOf(m),
		Summary:     PortabilitySummary{Dialects: map[string]int{}},
		Extensions:  extensionReport(m.Version, generic),
	}
	if r.Expressions == nil {
		r.Expressions = []ExpressionPortability{}
	}
	s := &r.Summary
	for _, x := range r.Expressions {
		s.Total++
		switch x.Category {
		case CategoryPortable:
			s.Portable++
		case CategoryBoth:
			s.Both++
		default:
			s.DialectOnly++
		}
		c := &s.Fields
		if x.Kind == "metric" {
			c = &s.Metrics
		}
		c.Total++
		switch x.Form {
		case FormPortable:
			c.Portable++
		case FormANSI:
			c.ANSI++
		default:
			c.Other++
		}
		for _, d := range x.Dialects {
			if d != portableDialect {
				s.Dialects[d]++
			}
		}
	}
	r.PortableShare = 1
	if s.Total > 0 {
		r.PortableShare = float64(s.Portable+s.Both) / float64(s.Total)
	}
	r.Grade = gradeFor(r.PortableShare)
	return r
}

func gradeFor(share float64) string {
	switch {
	case share >= 1:
		return "A"
	case share >= 0.9:
		return "B"
	case share >= 0.75:
		return "C"
	case share >= 0.5:
		return "D"
	}
	return "F"
}

// extensionReport counts the extension entries of a decoded document of
// version, where they sit and from which vendors, and their share of the
// document's text.
func extensionReport(version string, generic any) ExtensionReport {
	r := ExtensionReport{On: map[string]int{}, Vendors: map[string]int{}}
	key := "nonportable_extensions"
	if version == Version02 {
		key = "custom_extensions"
	}
	root, _ := generic.(map[string]any)
	held := 0
	visit := func(kind string, owner any) {
		o, _ := owner.(map[string]any)
		entries, _ := o[key].([]any)
		for _, e := range entries {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			r.Total++
			r.On[kind]++
			r.Vendors[pythonStr(entry["vendor_name"])]++
			held += textSize(entry)
		}
	}
	list := func(v any) []any { l, _ := v.([]any); return l }
	visit("model", root)
	for _, d := range list(root["datasets"]) {
		visit("dataset", d)
		ds, _ := d.(map[string]any)
		for _, f := range list(ds["fields"]) {
			visit("field", f)
		}
		for _, x := range list(ds["metrics"]) {
			visit("metric", x)
		}
	}
	for _, x := range list(root["metrics"]) {
		visit("metric", x)
	}
	for _, x := range list(root["relationships"]) {
		visit("relationship", x)
	}
	if held > 0 {
		r.Share = float64(held) / float64(textSize(generic))
	}
	return r
}

// textSize adds up the length, in characters, of every key and scalar value
// under v, scalars as Python would print them (upstream's _text_size).
func textSize(v any) int {
	switch t := v.(type) {
	case map[string]any:
		n := 0
		for k, x := range t {
			n += utf8.RuneCountInString(k) + textSize(x)
		}
		return n
	case []any:
		n := 0
		for _, x := range t {
			n += textSize(x)
		}
		return n
	}
	return utf8.RuneCountInString(pythonStr(v))
}

// pythonStr renders a decoded scalar as Python's str() would.
func pythonStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case string:
		return t
	}
	return fmt.Sprint(v)
}
