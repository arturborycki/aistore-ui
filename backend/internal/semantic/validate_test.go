package semantic

import (
	"strings"
	"testing"
)

// validateDoc parses doc and returns its problems as text.
func validateDoc(t *testing.T, doc string) string {
	t.Helper()
	return problemText(Validate(mustParse(t, doc)))
}

const aggBase = `version: "0.3.0.dev0"
name: x
datasets:
  - name: orders
    source: w.s.orders
    fields:
      - {name: amount, expression: {sql: amount}}
      - {name: customer_id, expression: {sql: customer_id}}
    metrics:
      - {name: total, expression: {sql: SUM(amount)}}
  - name: customers
    source: w.s.customers
    fields: [{name: id, expression: {sql: id}}]
`

func TestAggRules(t *testing.T) {
	cases := []struct {
		expr, want, severity string
	}{
		{"AGG(orders.total) / COUNT(DISTINCT orders.customer_id)", "", ""},
		{"orders.total * 2", "orders.total names a dataset-scoped metric; write AGG(orders.total)", "warning"},
		{"AGG(orders.amount)", "AGG(orders.amount) names a field, and fields are never measures", "error"},
		{"AGG(total)", "AGG(total) is not qualified", "error"},
		{"AGG(other)", `AGG(other) names the model-scoped metric "other"`, "error"},
		{"AGG(nowhere.total)", `AGG(nowhere.total) references unknown dataset "nowhere"`, "error"},
		{"AGG(customers.id2)", `"id2" is not a dataset-scoped metric of dataset "customers"`, "error"},
		{"AGG(orders.total + 1)", "AGG(orders.total + 1): AGG takes a single dataset.metric reference", "error"},
		{"AGG(orders.total) FILTER (WHERE orders.amount > 0)", "AGG(orders.total) has a FILTER (WHERE ...) clause", "error"},
		{"agg(orders.total) over ()", "AGG(orders.total) has an OVER clause", "error"},
		{"AGG(orders.total IGNORE NULLS)", "has an IGNORE NULLS clause", "error"},
		{"AGG(orders.total) WITHIN GROUP (ORDER BY orders.amount)", "has a WITHIN GROUP (ORDER BY ...) clause", "error"},
		{"METRIC(SUM(orders.amount))", "METRIC is reserved for metric definition", "error"},
		{"SUM(orders.amount) FILTER (WHERE orders.amount > 0)", "", ""},
	}
	for _, c := range cases {
		doc := aggBase + "metrics:\n  - {name: m, expression: {sql: \"" + c.expr + "\"}}\n  - {name: other, expression: {sql: COUNT(*)}}\n"
		got := validateDoc(t, doc)
		if c.want == "" {
			if got != "" {
				t.Errorf("%s: unexpected problems:\n%s", c.expr, got)
			}
			continue
		}
		if !strings.Contains(got, c.severity+" metrics[0].expression.sql: ") || !strings.Contains(got, c.want) {
			t.Errorf("%s: want %s %q in:\n%s", c.expr, c.severity, c.want, got)
		}
	}
	// Other dialects are opaque to the AGG and METRIC rules.
	doc := aggBase + "metrics:\n  - {name: m, expression: {nonportable_dialects: [{dialect: ANSI_SQL, expression: \"METRIC(AGG(orders.amount))\"}]}}\n"
	if got := validateDoc(t, doc); strings.Contains(got, "AGG") || strings.Contains(got, "METRIC") {
		t.Errorf("ANSI_SQL checked as OSSIE_SQL_2026:\n%s", got)
	}
	// An OSSIE_SQL_2026 dialect entry stands in for a missing portable sql.
	doc = aggBase + "metrics:\n  - {name: m, expression: {nonportable_dialects: [{dialect: OSSIE_SQL_2026, expression: \"AGG(orders.amount)\"}]}}\n"
	if got := validateDoc(t, doc); !strings.Contains(got, "error metrics[0].expression.nonportable_dialects[0].expression: AGG(orders.amount) names a field") {
		t.Errorf("OSSIE_SQL_2026 entry not checked:\n%s", got)
	}
}

func TestAggInDatasetsAndFields(t *testing.T) {
	doc := `version: "0.3.0.dev0"
name: x
datasets:
  - name: orders
    source: w.s.orders
    fields:
      - {name: amount, expression: {sql: amount}}
      - {name: bad, expression: {sql: AGG(source.revenue)}}
      - {name: wrapped, expression: {sql: METRIC(amount)}}
    metrics:
      - {name: ok, expression: {sql: AGG(source.revenue) / COUNT(*)}}
      - {name: of_field, expression: {sql: AGG(amount)}}
      - {name: filtered, expression: {sql: AGG(source.revenue) FILTER (WHERE amount > 0)}}
  - name: shadowed
    source: w.s.s
    fields: [{name: source, expression: {sql: src}}]
    metrics:
      - {name: m, expression: {sql: AGG(source.revenue)}}
      - {name: n, expression: {sql: SUM(source.x)}}
`
	got := validateDoc(t, doc)
	for _, want := range []string{
		"error datasets[0].fields[1].expression.sql: a field expression cannot call AGG",
		"error datasets[0].fields[2].expression.sql: METRIC is reserved",
		"error datasets[0].metrics[1].expression.sql: AGG(amount): AGG in a dataset-scoped metric takes a single source.measure reference",
		"error datasets[0].metrics[2].expression.sql: AGG(source.revenue) has a FILTER (WHERE ...) clause",
		"error datasets[1].metrics[0].expression.sql: AGG(source.revenue): shadowed declares a field named source",
		"error datasets[1].metrics[1].expression.sql: shadowed declares a field named source",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "metrics[0].expression") && strings.Contains(got, "datasets[0].metrics[0]") {
		t.Errorf("AGG(source.measure) flagged:\n%s", got)
	}
}

func TestKeyRules(t *testing.T) {
	base := `version: "0.3.0.dev0"
name: x
datasets:
  - name: orders
    source: w.s.orders
    primary_key: [order_id]
    fields:
      - {name: order_id, expression: {sql: order_id}}
      - {name: customer_id, expression: {sql: customer_id}}
  - name: customers
    source: w.s.customers
    primary_key: [ID]
    unique_keys: [[email, region]]
    fields:
      - {name: id, expression: {sql: id}}
      - {name: email, expression: {sql: email}}
      - {name: region, expression: {sql: region}}
  - name: events
    source: w.s.events
    fields: [{name: customer_id, expression: {sql: customer_id}}]
`
	rel := func(from, to, fromCols, toCols, card string) string {
		r := "relationships:\n  - {name: r, from: " + from + ", to: " + to + ", from_columns: [" + fromCols + "], to_columns: [" + toCols + "]"
		if card != "" {
			r += ", cardinality: " + card
		}
		return base + r + "}\n"
	}
	cases := []struct{ doc, want, unwanted string }{
		// ManyToOne: the to side covers a key (case-insensitively, and a superset counts).
		{rel("orders", "customers", "customer_id", "id", ""), "", "does not cover"},
		{rel("orders", "customers", "customer_id, customer_id", "email, region", ""), "", "does not cover"},
		{rel("orders", "customers", "customer_id", "email", ""), "warning relationships[0].to_columns: email does not cover", ""},
		// OneToMany: the from side must cover a key, not the to side.
		{rel("customers", "events", "id", "customer_id", "OneToMany"), "", "does not cover"},
		{rel("customers", "events", "email", "customer_id", "OneToMany"), "warning relationships[0].from_columns: email does not cover", ""},
		// OneToOne: both sides.
		{rel("orders", "customers", "customer_id", "id", "OneToOne"), "warning relationships[0].from_columns: customer_id does not cover", "to_columns: id does not cover"},
		// A dataset without keys is not checked.
		{rel("orders", "events", "customer_id", "customer_id", ""), "", "does not cover"},
	}
	for i, c := range cases {
		got := validateDoc(t, c.doc)
		if c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("case %d: missing %q in:\n%s", i, c.want, got)
		}
		if c.unwanted != "" && strings.Contains(got, c.unwanted) {
			t.Errorf("case %d: unexpected %q in:\n%s", i, c.unwanted, got)
		}
	}

	// A key naming something that is not a field is an error in 0.3, a
	// warning in legacy 0.2 documents.
	got := validateDoc(t, strings.Replace(base, "primary_key: [order_id]", "primary_key: [order_no]", 1))
	if !strings.Contains(got, `error datasets[0].primary_key: "order_no" is not a field of orders`) {
		t.Errorf("key naming a non-field:\n%s", got)
	}
	legacy := strings.NewReplacer(`"0.3.0.dev0"`, `"0.2.0.dev0"`, "primary_key: [order_id]", "primary_key: [order_no]").Replace(base)
	if got := validateDoc(t, legacy); !strings.Contains(got, `warning datasets[0].primary_key: "order_no" is not a field`) {
		t.Errorf("legacy key naming a non-field:\n%s", got)
	}
}

func TestNonJSONValues(t *testing.T) {
	refused := map[string]string{
		"infinity in data":   `{vendor_name: V, data: {limit: .inf}}`,
		"-infinity in data":  `{vendor_name: V, data: {limit: -.Inf}}`,
		"NaN in data":        `{vendor_name: V, data: {limit: .NaN}}`,
		"overflow in data":   `{vendor_name: V, data: {limit: !!float 1e999}}`,
		"timestamp in data":  `{vendor_name: V, data: {since: 2026-12-07}}`,
		"nested timestamp":   `{vendor_name: V, data: {log: [{at: 2026-12-07T10:00:00Z}]}}`,
		"binary in data":     `{vendor_name: V, data: {blob: !!binary aGVsbG8=}}`,
		"infinity elsewhere": `{vendor_name: V, data: {}}]\n    ai_context: {weight: .inf}\n    x: [`,
	}
	for name, ext := range refused {
		doc := "version: \"0.3.0.dev0\"\nname: x\ndatasets:\n  - name: a\n    source: w.s.a\n    nonportable_extensions: [" + ext + "]\n"
		doc = strings.Replace(doc, "\n    x: []", "", 1)
		m, ps, err := Parse([]byte(doc), DefaultLimits)
		if err == nil && len(ps) == 0 {
			t.Errorf("%s: accepted: %+v", name, m.Datasets[0].Extensions)
			continue
		}
		if err == nil && !strings.Contains(problemText(ps), "is not a JSON value") {
			t.Errorf("%s: unclear problem: %v", name, ps)
		}
	}
	// Elsewhere a timestamp is text, and numbers keep their JSON form.
	m := mustParse(t, "version: \"0.3.0.dev0\"\nname: x\ndescription: 2026-12-07\ndatasets:\n  - name: a\n    source: w.s.a\n    nonportable_extensions: [{vendor_name: V, data: {hex: 0x1F, octal: 0o17, big: 12345678901234567890, under: 1_000, plus: +5, half: .5}}]\n")
	if m.Description != "2026-12-07" {
		t.Errorf("description %q", m.Description)
	}
	out, _ := MarshalJSON(m)
	for _, want := range []string{`"hex": 31`, `"octal": 15`, `"big": 12345678901234567890`, `"under": 1000`, `"plus": 5`, `"half": 0.5`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("JSON lacks %s:\n%s", want, out)
		}
	}
}
