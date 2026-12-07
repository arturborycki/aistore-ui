package semantic

import (
	"fmt"
	"strings"
)

// The OSSIE_SQL_2026 rules for AGG and METRIC (core-spec/spec.md, Metric
// Scoping rules 6 and 7; expression_language.md, Measure Evaluation: AGG and
// Metric Definition: METRIC). They apply to the portable dialect only, as in
// upstream's validation/validate.py.

// aggCall is one AGG(...) call in an expression.
type aggCall struct {
	argStart, argEnd int    // the argument, between the parentheses
	arg              string // its text, trimmed
	modifier         string // a postfix clause AGG does not take, if any
}

// aggCalls finds the AGG calls of a SQL expression. A call whose parenthesis
// is not closed is left out (balance reports it).
func aggCalls(expr string) []aggCall {
	var out []aggCall
	for _, r := range Refs(expr) {
		if !isCallTo(r, "AGG") {
			continue
		}
		open := strings.IndexByte(expr[r.End:], '(') + r.End
		end := closingParen(expr, open)
		if end < 0 {
			continue
		}
		c := aggCall{argStart: open + 1, argEnd: end, arg: strings.TrimSpace(expr[open+1 : end])}
		c.arg, c.modifier = aggModifier(c.arg, expr[end+1:])
		out = append(out, c)
	}
	return out
}

// isCallTo reports whether r is an unquoted call to the function name.
func isCallTo(r Ref, name string) bool {
	return r.Call && len(r.Parts) == 1 && !r.Quoted[0] && strings.EqualFold(r.Parts[0], name)
}

// closingParen returns the index of the parenthesis that closes the one at
// open, skipping string literals and quoted identifiers, or -1.
func closingParen(expr string, open int) int {
	depth := 0
	for i := open; i < len(expr); i++ {
		switch expr[i] {
		case '\'', '"', '`':
			i = skipQuoted(expr, i, expr[i]) - 1
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// aggModifier names a postfix clause on an AGG call: a null treatment
// written inside the argument (returned without it) or after it, or a
// FILTER, OVER or WITHIN GROUP clause after it.
func aggModifier(arg, after string) (string, string) {
	if refs := Refs(arg); len(refs) >= 3 {
		a, b := refs[len(refs)-2], refs[len(refs)-1]
		if len(a.Parts) == 1 && len(b.Parts) == 1 && b.End == len(arg) && strings.EqualFold(b.Parts[0], "NULLS") {
			switch strings.ToUpper(a.Parts[0]) {
			case "IGNORE":
				return strings.TrimSpace(arg[:a.Start]), "an IGNORE NULLS clause"
			case "RESPECT":
				return strings.TrimSpace(arg[:a.Start]), "a RESPECT NULLS clause"
			}
		}
	}
	return arg, postfixClause(after)
}

// postfixClause names the clause that starts the text after an AGG call.
func postfixClause(after string) string {
	rest := strings.TrimLeft(after, " \t\r\n")
	refs := Refs(rest)
	if len(refs) == 0 || refs[0].Start != 0 || len(refs[0].Parts) != 1 {
		return ""
	}
	next := ""
	if len(refs) > 1 && strings.TrimSpace(rest[refs[0].End:refs[1].Start]) == "" {
		next = strings.ToUpper(refs[1].Parts[0])
	}
	switch strings.ToUpper(refs[0].Parts[0]) {
	case "FILTER":
		return "a FILTER (WHERE ...) clause"
	case "OVER":
		return "an OVER clause"
	case "WITHIN":
		if next == "GROUP" {
			return "a WITHIN GROUP (ORDER BY ...) clause"
		}
	case "IGNORE":
		if next == "NULLS" {
			return "an IGNORE NULLS clause"
		}
	case "RESPECT":
		if next == "NULLS" {
			return "a RESPECT NULLS clause"
		}
	}
	return ""
}

// singleRef returns the argument's reference when it is exactly one
// identifier chain.
func singleRef(arg string) (Ref, bool) {
	refs := Refs(arg)
	if len(refs) != 1 || refs[0].Call || refs[0].Start != 0 || refs[0].End != len(arg) {
		return Ref{}, false
	}
	return refs[0], true
}

// inAgg reports whether the reference r lies inside the argument of a call.
func inAgg(calls []aggCall, r Ref) bool {
	for _, c := range calls {
		if r.Start >= c.argStart && r.End <= c.argEnd {
			return true
		}
	}
	return false
}

// metricCallProblems reports calls to the reserved METRIC function.
func metricCallProblems(path, expr string) []Problem {
	for _, r := range Refs(expr) {
		if isCallTo(r, "METRIC") {
			return []Problem{errorAt(path, "METRIC is reserved for metric definition and cannot be called: in a metric, remove the wrapper (SUM(amount), not METRIC(SUM(amount))); in a field, define the aggregation as a metric")}
		}
	}
	return nil
}

// modelAggProblems checks the AGG calls of a model-scoped metric: each takes
// one dataset.metric reference to a dataset-scoped metric, and no modifier.
func modelAggProblems(m *Model, path string, calls []aggCall) []Problem {
	const expected = "AGG takes a single dataset.metric reference to a dataset-scoped metric"
	var ps []Problem
	for _, c := range calls {
		msg := ""
		r, ok := singleRef(c.arg)
		switch {
		case !ok || len(r.Parts) > 2:
			msg = fmt.Sprintf("AGG(%s): %s", c.arg, expected)
		case len(r.Parts) == 1:
			msg = fmt.Sprintf("AGG(%s) is not qualified; %s", c.arg, expected)
			for _, x := range m.Metrics {
				if strings.EqualFold(x.Name, r.Parts[0]) {
					msg = fmt.Sprintf("AGG(%s) names the model-scoped metric %q; %s", c.arg, x.Name, expected)
				}
			}
		default:
			ds := m.Dataset(r.Parts[0])
			switch {
			case ds == nil:
				msg = fmt.Sprintf("AGG(%s) references unknown dataset %q", c.arg, r.Parts[0])
			case ds.Metric(r.Parts[1]) != nil:
			case ds.Field(r.Parts[1]) != nil:
				msg = fmt.Sprintf("AGG(%s) names a field, and fields are never measures; %s", c.arg, expected)
			default:
				msg = fmt.Sprintf("AGG(%s): %q is not a dataset-scoped metric of dataset %q", c.arg, r.Parts[1], ds.Name)
			}
		}
		if msg == "" && c.modifier != "" {
			msg = fmt.Sprintf("AGG(%s) has %s; AGG does not take one", c.arg, c.modifier)
		}
		if msg != "" {
			ps = append(ps, errorAt(path, "%s", msg))
		}
	}
	return ps
}

// datasetAggProblems checks the AGG calls of a dataset-scoped metric: each
// takes one source.measure reference, and no modifier.
func datasetAggProblems(d *Dataset, path string, calls []aggCall) []Problem {
	var ps []Problem
	for _, c := range calls {
		r, ok := singleRef(c.arg)
		switch {
		case !ok || len(r.Parts) != 2 || !strings.EqualFold(r.Parts[0], "source"):
			ps = append(ps, errorAt(path, "AGG(%s): AGG in a dataset-scoped metric takes a single source.measure reference", c.arg))
		case hasFieldFold(d, "source"):
			ps = append(ps, errorAt(path, "AGG(%s): %s declares a field named source, which takes precedence over the source qualifier, so its metrics cannot refer to source measures", c.arg, d.Name))
		case c.modifier != "":
			ps = append(ps, errorAt(path, "AGG(%s) has %s; AGG does not take one", c.arg, c.modifier))
		}
	}
	return ps
}

// hasFieldFold reports whether d declares a field name, ignoring case.
func hasFieldFold(d *Dataset, name string) bool {
	for _, f := range d.Fields {
		if strings.EqualFold(f.Name, name) {
			return true
		}
	}
	return false
}
