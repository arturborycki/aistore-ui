package semantic

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// The extended-metadata example of core-spec/spec.md, with a metric.
const docPresentation = `version: "0.3.0.dev0"
name: sales
datasets:
  - name: orders
    source: sales.public.orders
    fields:
      - name: customer_id
        expression:
          sql: customer_id
        display_name: Customer ID
        extended_metadata:
          default_aggregation: none
      - name: order_date
        expression:
          sql: order_date
        dimension:
          is_time: true
        extended_metadata:
          default_time_granularity: month
          group_labels: [Dates]
          hidden: false
      - name: amount
        expression: {sql: amount}
metrics:
  - name: refund_rate
    expression:
      sql: SUM(orders.amount) / COUNT(orders.customer_id)
    display_name: Refund rate
    extended_metadata:
      desired_direction: lower_is_better
      group_labels: [Financial Metrics, Returns]
      hidden: true
`

func TestPresentationMetadata(t *testing.T) {
	m := mustParse(t, docPresentation)
	f := m.Datasets[0].Field("customer_id")
	if f.DisplayName != "Customer ID" || f.ExtendedMetadata == nil || f.ExtendedMetadata.DefaultAggregation != "none" {
		t.Fatalf("field metadata not read: %+v", f)
	}
	mt := m.Metrics[0]
	if mt.DisplayName != "Refund rate" || mt.ExtendedMetadata.DesiredDirection != "lower_is_better" || !*mt.ExtendedMetadata.Hidden {
		t.Fatalf("metric metadata not read: %+v", mt)
	}
	if ps := Validate(m); HasErrors(ps) {
		t.Fatalf("errors: %v", ps)
	}
	out, _ := MarshalYAML(m)
	y := string(out)
	// Canonical order: display_name after label, extended_metadata after ai_context.
	if !strings.Contains(y, "        display_name: Customer ID\n        extended_metadata:\n          default_aggregation: none\n") {
		t.Errorf("field order:\n%s", y)
	}
	if !strings.Contains(y, "    display_name: Refund rate\n    extended_metadata:\n      desired_direction: lower_is_better\n      hidden: true\n      group_labels:") {
		t.Errorf("metric order:\n%s", y)
	}
	if b, _ := MarshalYAML(mustParse(t, y)); string(b) != y {
		t.Error("not stable across a round trip")
	}

	// Searchable by display name.
	hits := SearchModels([]scanned{{Name: "sales", Model: m}}, "refund rate", 10)
	if len(hits) == 0 || hits[0].Name != "refund_rate" || hits[0].Match != "Refund rate" {
		t.Fatalf("display_name not searchable: %+v", hits)
	}

	// Served as 0.2.0.dev0: dropped, each with a note.
	down, notes, err := Convert(m, Version02)
	if err != nil {
		t.Fatal(err)
	}
	text := problemText(notes)
	for _, want := range []string{"datasets[0].fields[0].display_name", "datasets[0].fields[0].extended_metadata", "datasets[0].fields[1].extended_metadata", "metrics[0].display_name", "metrics[0].extended_metadata"} {
		if !strings.Contains(text, want) {
			t.Errorf("no note for %s:\n%s", want, text)
		}
	}
	d, _ := MarshalYAML(down)
	if strings.Contains(string(d), "display_name") || strings.Contains(string(d), "extended_metadata") {
		t.Fatalf("0.2 output keeps 0.3 properties:\n%s", d)
	}
	mustParse(t, string(d))
	if m.Metrics[0].DisplayName == "" {
		t.Fatal("Convert modified its input")
	}
}

func TestPresentationSchemaRules(t *testing.T) {
	cases := map[string]string{
		"direction on a field":   `{name: f, expression: {sql: f}, extended_metadata: {desired_direction: neutral}}`,
		"granularity on metric":  ``,
		"unknown aggregation":    `{name: f, expression: {sql: f}, extended_metadata: {default_aggregation: total}}`,
		"unknown key":            `{name: f, expression: {sql: f}, extended_metadata: {format: "0.00"}}`,
		"non-string group label": `{name: f, expression: {sql: f}, extended_metadata: {group_labels: [1]}}`,
	}
	for name, field := range cases {
		doc := "version: \"0.3.0.dev0\"\nname: x\ndatasets: [{name: a, source: a.b.c, fields: [" + field + "]}]\n"
		if field == "" {
			doc = "version: \"0.3.0.dev0\"\nname: x\ndatasets: [{name: a, source: a.b.c}]\nmetrics: [{name: m, expression: {sql: COUNT(*)}, extended_metadata: {default_time_granularity: day}}]\n"
		}
		if _, ps, err := Parse([]byte(doc), DefaultLimits); err == nil && len(ps) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
	// 0.2.0.dev0 has no place for them.
	if _, ps, _ := Parse([]byte("version: \"0.2.0.dev0\"\nname: x\ndatasets: [{name: a, source: a.b.c, fields: [{name: f, expression: {sql: f}, display_name: F}]}]\n"), DefaultLimits); len(ps) == 0 {
		t.Error("display_name accepted in a 0.2 document")
	}
	raw := `{"version":"0.2.0.dev0","name":"x","datasets":[{"name":"a","source":"w.n.a","fields":[{"name":"f","expression":{"sql":"f"},"extended_metadata":{"hidden":true}}]}]}`
	if _, ps, err := ParseModelJSON([]byte(raw), DefaultLimits); err != nil || !strings.Contains(problemText(ps), "extended_metadata needs spec 0.3.0.dev0") {
		t.Fatalf("extended_metadata on a 0.2 model from the UI: %v %v", err, ps)
	}
	// An empty extended_metadata is the same as none.
	m := mustParse(t, "version: \"0.3.0.dev0\"\nname: x\ndatasets: [{name: a, source: a.b.c, fields: [{name: f, expression: {sql: f}, extended_metadata: {group_labels: []}}]}]\n")
	if out, _ := MarshalYAML(m); strings.Contains(string(out), "extended_metadata") {
		t.Errorf("empty extended_metadata kept:\n%s", out)
	}
}

// The warnings header is ASCII JSON and stays within its size limit.
func TestWarningsHeader(t *testing.T) {
	var notes []Problem
	for i := 0; i < 200; i++ {
		notes = append(notes, warningAt("metrics[0].display_name", "Umsatz € %d has no place", i))
	}
	h := warningsHeader(notes)
	var got []conversionWarning
	if err := json.Unmarshal([]byte(h), &got); err != nil || len(got) == 0 || len(got) >= 200 || len(h) > maxWarningsHeader {
		t.Fatalf("header (%d bytes, %d entries): %v", len(h), len(got), err)
	}
	if got[0].Message != "Umsatz € 0 has no place" || strings.ContainsFunc(h, func(r rune) bool { return r > 127 }) {
		t.Fatalf("not ASCII-escaped JSON: %s", h[:80])
	}
}

// The vocabularies exported for clients match the bundled schema.
func TestPresentationVocabularies(t *testing.T) {
	raw, _ := SchemaFor(Version03)
	var schema struct {
		Defs map[string]struct {
			Enum []string `json:"enum"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	for def, want := range map[string][]string{"DefaultAggregation": DefaultAggregations, "DefaultTimeGranularity": DefaultTimeGranularities, "DesiredDirection": DesiredDirections, "DataType": DataTypes} {
		if got := schema.Defs[def].Enum; !slices.Equal(got, want) {
			t.Errorf("%s: schema %v, code %v", def, got, want)
		}
	}
}
