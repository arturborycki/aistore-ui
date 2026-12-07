package semantic

import (
	"os"
	"strings"
	"testing"
)

const doc02 = `version: "0.2.0.dev0"
name: shop
datasets:
  - name: orders
    source: wh.sales.orders
    primary_key: [order_id]
    fields:
      - name: order_id
        expression:
          dialects: [{dialect: ANSI_SQL, expression: order_id}]
        custom_extensions:
          - {vendor_name: AISTOR_CATALOG, data: '{"fieldId": 1}'}
      - name: amount
        expression: {sql: amount}
    custom_extensions:
      - {vendor_name: OTHER_TOOL, data: "opaque text"}
metrics:
  - name: revenue
    expression:
      dialects: [{dialect: ANSI_SQL, expression: SUM(orders.amount)}, {dialect: DAX, expression: "SUM(orders[amount])"}]
`

func TestVersion02RoundTrip(t *testing.T) {
	m := mustParse(t, doc02)
	if m.Version != Version02 {
		t.Fatalf("version %q", m.Version)
	}
	if x, ok := m.Datasets[0].Field("order_id").Ext(); !ok || x.FieldID != 1 {
		t.Fatalf("0.2 extension data not read: %+v", m.Datasets[0].Fields[0].Extensions)
	}
	if _, e, _ := m.Metrics[0].Expression.SQL(); e != "SUM(orders.amount)" {
		t.Fatalf("metric SQL %q", e)
	}
	// Saved back as 0.2: the 0.2 names, string data, and nothing lost.
	out, err := MarshalYAML(m)
	if err != nil {
		t.Fatal(err)
	}
	y := string(out)
	for _, want := range []string{`version: 0.2.0.dev0`, "custom_extensions:", "dialects:", "data: opaque text", "21e849da3bc2"} {
		if !strings.Contains(y, want) {
			t.Errorf("0.2 output lacks %q:\n%s", want, y)
		}
	}
	if strings.Contains(y, "nonportable") {
		t.Errorf("0.2 output uses 0.3 names:\n%s", y)
	}
	if again := mustParse(t, y); again.Version != Version02 {
		t.Fatal("round trip changed the version")
	}
}

func TestUpgradeTo03(t *testing.T) {
	m := mustParse(t, doc02)
	up, notes, err := Convert(m, Version03)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0].Message, "OTHER_TOOL") {
		t.Fatalf("notes: %+v", notes)
	}
	out, _ := MarshalYAML(up)
	y := string(out)
	for _, want := range []string{"version: 0.3.0.dev0", "nonportable_extensions:", "nonportable_dialects:", "fieldId: 1", "value: opaque text", "66438e7743da"} {
		if !strings.Contains(y, want) {
			t.Errorf("0.3 output lacks %q:\n%s", want, y)
		}
	}
	if strings.Contains(y, "custom_extensions") || strings.Contains(y, "\n      dialects:") {
		t.Errorf("0.3 output uses 0.2 names:\n%s", y)
	}
	again := mustParse(t, y) // valid against the 0.3 schema
	if x, ok := again.Datasets[0].Field("order_id").Ext(); !ok || x.FieldID != 1 {
		t.Fatal("extension lost in the upgrade")
	}
	if ps := Validate(again); HasErrors(ps) {
		t.Fatalf("upgraded model has errors: %v", ps)
	}
	// The original model is unchanged.
	if m.Version != Version02 {
		t.Fatal("Convert modified its input")
	}
}

func TestUpstreamExampleUpgrades(t *testing.T) {
	raw, err := os.ReadFile("testdata/tpcds_semantic_model-0.2.0.dev0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	up, _, err := Convert(mustParse(t, string(raw)), Version03)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := MarshalJSON(up)
	if m := mustParse(t, string(b)); len(m.Datasets) != len(up.Datasets) {
		t.Fatal("datasets lost")
	}
}

func TestDowngradeNeedsManyToOne(t *testing.T) {
	m := &Model{Version: Version03, Name: "x", Datasets: []Dataset{{Name: "a", Source: "w.n.a"}, {Name: "b", Source: "w.n.b"}},
		Relationships: []Relationship{{Name: "ab", From: "a", To: "b", FromColumns: []string{"x"}, ToColumns: []string{"y"}, Cardinality: "ManyToOne"}}}
	down, _, err := Convert(m, Version02)
	if err != nil || down.Relationships[0].Cardinality != "" {
		t.Fatalf("ManyToOne is the 0.2 meaning: %v %+v", err, down)
	}
	m.Relationships[0].Cardinality = "OneToMany"
	if _, _, err := Convert(m, Version02); err == nil {
		t.Fatal("OneToMany cannot be expressed in 0.2")
	}
	m.Version = Version02
	if !strings.Contains(problemText(Validate(m)), "cardinality needs spec 0.3.0.dev0") {
		t.Fatal("a 0.2 model with cardinality must be an error")
	}
}

func TestEarly02DocumentsStillRead(t *testing.T) {
	// Accepted by the 0.2.0.dev0 schema of September 2026, not by its final form.
	mustParse(t, "version: \"0.2.0.dev0\"\nname: x\ndatasets: [{name: a, source: a.b.c, primary_key: []}]\n")
}

func TestDatasetMetrics(t *testing.T) {
	m := mustParse(t, `version: "0.3.0.dev0"
name: x
datasets:
  - name: orders
    source: w.s.orders
    fields:
      - {name: amount, expression: {sql: amount}}
      - {name: customer_id, expression: {sql: customer_id}}
    metrics:
      - {name: total, expression: {sql: SUM(amount)}}
      - {name: from_source, expression: {sql: SUM(source.net)}}
      - {name: amount, expression: {sql: COUNT(*)}}
      - {name: cross, expression: {sql: SUM(customers.x)}}
  - name: customers
    source: w.s.customers
    fields: [{name: x, expression: {sql: x}}]
metrics:
  - {name: avg_order, expression: {sql: AGG(orders.total) / COUNT(DISTINCT orders.customer_id)}}
`)
	msgs := problemText(Validate(m))
	for _, want := range []string{`metric name "amount" is already used by fields[0]`, "references only its own fields and source.column, not customers.x"} {
		if !strings.Contains(msgs, want) {
			t.Errorf("missing %q in:\n%s", want, msgs)
		}
	}
	for _, unwanted := range []string{"source.net", "orders has no field or metric", "total"} {
		if strings.Contains(msgs, unwanted) {
			t.Errorf("unexpected %q in:\n%s", unwanted, msgs)
		}
	}
	hits := SearchModels([]scanned{{Name: "x", Model: m}}, "total", 10)
	if len(hits) == 0 || hits[0].Kind != "metric" || hits[0].Dataset != "orders" {
		t.Fatalf("dataset metrics not searchable: %+v", hits)
	}
}

func problemText(ps []Problem) string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString(p.Severity + " " + p.Path + ": " + p.Message + "\n")
	}
	return b.String()
}

// The UI sends models in the internal shape; a 0.2 model must not lose
// what 0.2 cannot hold on its way to the document.
func TestCardinalityOn02FromTheUI(t *testing.T) {
	raw := `{"version":"0.2.0.dev0","name":"x","datasets":[{"name":"a","source":"w.n.a"},{"name":"b","source":"w.n.b"}],
"relationships":[{"name":"ab","from":"a","to":"b","from_columns":["x"],"to_columns":["y"],"cardinality":"OneToMany"}]}`
	_, ps, err := ParseModelJSON([]byte(raw), DefaultLimits)
	if err != nil || !strings.Contains(problemText(ps), "cardinality needs spec 0.3.0.dev0") {
		t.Fatalf("cardinality on a 0.2 model: %v %v", err, ps)
	}
}
