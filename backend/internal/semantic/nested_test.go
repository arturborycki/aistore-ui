package semantic

import (
	"reflect"
	"testing"
)

// Struct leaves have no portable expression (OSSIE_SQL_2026 has no nested
// access); renames keep them DuckDB-only and top-level columns portable.
func TestNestedColumnExpressions(t *testing.T) {
	duck := func(e string) Expression {
		return Expression{Dialects: []DialectExpression{{Dialect: "DUCKDB", Expression: e}}}
	}
	if got := ColumnExpression("amount"); !reflect.DeepEqual(got, Simple("amount")) {
		t.Errorf("top-level: %+v", got)
	}
	if got := ColumnExpression("shipping.city"); !reflect.DeepEqual(got, duck("shipping.city")) {
		t.Errorf("leaf: %+v", got)
	}
	if got := ColumnExpression("ship to.city"); !reflect.DeepEqual(got, duck(`"ship to".city`)) {
		t.Errorf("quoted leaf: %+v", got)
	}
	for name, c := range map[string]struct {
		in   Expression
		path string
		want Expression
	}{
		"leaf renamed":                 {duck("shipping.city"), "shipping.town", duck("shipping.town")},
		"old portable leaf moves":      {Simple("shipping.city"), "shipping.town", duck("shipping.town")},
		"other dialects are kept":      {Expression{Portable: "shipping.city", Dialects: []DialectExpression{{Dialect: "DAX", Expression: "x"}}}, "shipping.town", Expression{Dialects: []DialectExpression{{Dialect: "DAX", Expression: "x"}, {Dialect: "DUCKDB", Expression: "shipping.town"}}}},
		"top-level stays portable":     {Simple("amount"), "total", Simple("total")},
		"top-level duckdb is followed": {Expression{Portable: "amount", Dialects: []DialectExpression{{Dialect: "DUCKDB", Expression: "amount"}}}, "total", Expression{Portable: "total", Dialects: []DialectExpression{{Dialect: "DUCKDB", Expression: "total"}}}},
	} {
		if got := rewriteSQL(c.in, c.path); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}
	// A generated model with a struct leaf validates cleanly.
	d := Dataset{Name: "orders", Source: "wh.ns.orders", Fields: []Field{FieldFromColumn(Column{ID: 1, Path: "id", Type: "long"}), FieldFromColumn(Column{ID: 2, Path: "shipping.city", Type: "string"})}}
	m := &Model{Version: SpecVersion, Name: "m", Datasets: []Dataset{d}}
	for _, p := range Validate(m) {
		if p.Severity == "error" {
			t.Errorf("validation: %+v", p)
		}
	}
}
