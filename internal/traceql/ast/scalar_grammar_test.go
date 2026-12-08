package ast

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// TestParseScalarPipelineComparison pins a query that is a comparison whose
// left side is a scalar pipeline expression: each parses as one scalar filter
// over ScalarPipeline operands, never as a spanset operation, with the
// precedence and associativity of the scalar operators, and the reference's
// validation then rejects it with the message for the first rule it breaks.
func TestParseScalarPipelineComparison(t *testing.T) {
	t.Parallel()
	const lhsUnsupported = "invalid TraceQL query: scalar filter lhs of type (%v) not yet supported"
	cases := []struct{ query, tree, err string }{
		{`({ } | count()) > 1`, "({ true }|count()) > 1", lhsUnsupported},
		{`({ } | avg(duration)) > 1s`, "({ true }|avg(duration)) > 1s", lhsUnsupported},
		{`({ } | count()) > ({ } | count())`, "({ true }|count()) > ({ true }|count())", lhsUnsupported},
		{`(({ } | count())) > 1`, "({ true }|count()) > 1", lhsUnsupported},
		{`({ } | by(.a) | count() > 1 | sum(duration)) >= 2s`, "({ true }|by(.a)|(count()) > 1|sum(duration)) >= 2s", lhsUnsupported},
		{`(({ }) && { } | count()) < 1.5`, "(({ true }) && ({ true })|count()) < 1.5", lhsUnsupported},
		{`({ } | count()) + ({ } | count()) * ({ } | count()) > 1`, "(({ true }|count()) + (({ true }|count()) * ({ true }|count()))) > 1", lhsUnsupported},
		{`({ } | count()) - ({ } | count()) - ({ } | count()) > 1`, "((({ true }|count()) - ({ true }|count())) - ({ true }|count())) > 1", lhsUnsupported},
		{`({ } | count()) ^ ({ } | count()) ^ ({ } | count()) > 1`, "(({ true }|count()) ^ (({ true }|count()) ^ ({ true }|count()))) > 1", lhsUnsupported},
		{`({ } | count()) > 1 with (sample=true)`, "({ true }|count()) > 1 with(sample=true)", lhsUnsupported},
		{`({ } | count()) > "a"`, "({ true }|count()) > `a`", "invalid TraceQL query: binary operations must operate on the same type: ({ true }|count()) > `a`"},
		{`({ } | count()) + ({ } | count()) > ok`, "(({ true }|count()) + ({ true }|count())) > ok", "invalid TraceQL query: binary operations must operate on the same type: (({ true }|count()) + ({ true }|count())) > ok"},
		{`({ name > 3 } | count()) > 1`, "({ name > 3 }|count()) > 1", "invalid TraceQL query: binary operations must operate on the same type: name > 3"},
		{`({ } | max(name)) > 1`, "({ true }|max(name)) > 1", "invalid TraceQL query: aggregate field expressions must resolve to a number type: max(name)"},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			root := mustParseTree(t, tc.query)
			if len(root.Pipeline.Elements) != 1 {
				t.Fatalf("parseTree(%q) pipeline = %v, want one scalar filter", tc.query, root.Pipeline.Elements)
			}
			sf, ok := root.Pipeline.Elements[0].(ScalarFilter)
			if !ok {
				t.Fatalf("parseTree(%q) stage = %T, want ScalarFilter", tc.query, root.Pipeline.Elements[0])
			}
			if got := root.String(); got != tc.tree {
				t.Errorf("parseTree(%q).String() = %q, want %q", tc.query, got, tc.tree)
			}
			if !holdsScalarPipeline(sf.LHS) {
				t.Errorf("parseTree(%q) LHS = %T, want a scalar pipeline expression", tc.query, sf.LHS)
			}
			if _, err := Parse(tc.query); err == nil || err.Error() != tc.err {
				t.Errorf("Parse(%q) error = %v, want %q", tc.query, err, tc.err)
			}
		})
	}
}

// holdsScalarPipeline reports whether e is a ScalarPipeline or arithmetic
// over ScalarPipelines.
func holdsScalarPipeline(e ScalarExpression) bool {
	switch v := e.(type) {
	case ScalarPipeline:
		return true
	case ScalarOperation:
		return holdsScalarPipeline(v.LHS) && holdsScalarPipeline(v.RHS)
	}
	return false
}

// TestParseParenthesisedLeadingScalarFilter pins that a parenthesised scalar
// expression may open a query or a parenthesised pipeline, and parses as the
// same scalar filter without the parentheses.
func TestParseParenthesisedLeadingScalarFilter(t *testing.T) {
	t.Parallel()
	cases := []struct{ query, same string }{
		{`(count()) > 1`, `count() > 1`},
		{`((count())) > 1`, `count() > 1`},
		{`((count()) > 1)`, `count() > 1`},
		{`(((count()) > 1))`, `count() > 1`},
		{`(count()) > 1s`, `count() > 1s`},
		{`(max(duration)) > (1s)`, `max(duration) > 1s`},
		{`(count()) > 1 | rate()`, `count() > 1 | rate()`},
		{`(count()) > 1 | by(.a) | count() > 1`, `count() > 1 | by(.a) | count() > 1`},
		{`({ } | count() > 1) && ((count()) > 1)`, `({ } | count() > 1) && (count() > 1)`},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			if got, want := mustParse(t, tc.query), mustParse(t, tc.same); !reflect.DeepEqual(got, want) {
				t.Errorf("Parse(%q) = %s, want the tree of %q, %s", tc.query, got, tc.same, want)
			}
		})
	}
}

// TestScalarOperationStringRoundTrips pins that a scalar operation prints
// each operand that is not a literal in parentheses, so the printed text of
// a scalar filter with parenthesised scalar operations on either side parses
// back to the same tree, and a validation message quoting one states the
// query as written.
func TestScalarOperationStringRoundTrips(t *testing.T) {
	t.Parallel()
	cases := []struct{ query, printed string }{
		{`{ } | count() > (1 + 2) * 3`, "{ true } | (count()) > ((1 + 2) * 3)"},
		{`{ } | (count() + 1) * 2 > 1 - (2 - 3)`, "{ true } | (((count()) + 1) * 2) > (1 - (2 - 3))"},
		{`{ } | (1 - 2) - 3 = 1 - (2 - 3)`, "{ true } | ((1 - 2) - 3) = (1 - (2 - 3))"},
		{`{ } | 2 ^ (3 ^ 4) < (2 ^ 3) ^ 4`, "{ true } | (2 ^ (3 ^ 4)) < ((2 ^ 3) ^ 4)"},
		{`{ } | count() > 2 * (1s + 2)`, "{ true } | (count()) > (2 * (1s + 2))"},
		{`{ } | -1 < count() + -1.5 * -2s`, "{ true } | -1 < ((count()) + (-1.5 * -2s))"},
		{`({ } | count()) - (({ } | count()) - ({ } | count())) > 1`, "(({ true }|count()) - (({ true }|count()) - ({ true }|count()))) > 1"},
		{`({ } | count()) > (({ } | count()) + ({ } | count())) * ({ } | count())`, "({ true }|count()) > ((({ true }|count()) + ({ true }|count())) * ({ true }|count()))"},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			tree := mustParseTree(t, tc.query)
			printed := tree.String()
			if printed != tc.printed {
				t.Errorf("parseTree(%q).String() = %q, want %q", tc.query, printed, tc.printed)
			}
			if again := mustParseTree(t, printed); !reflect.DeepEqual(again, tree) {
				t.Errorf("parseTree(%q) = %s, which parses back as %s", tc.query, printed, again)
			}
		})
	}
}

// TestParseScalarOperandRejections pins the syntax errors of scalar
// expressions and scalar pipeline comparisons at the reference parser's
// column with its message. A scalar operand is a number, a negated number,
// an aggregate or a parenthesised scalar expression; any other literal is
// unexpected where it stands, and a `-` negates only a number. Each literal
// token is spelled through its tokenKind.
func TestParseScalarOperandRejections(t *testing.T) {
	t.Parallel()
	negatedNumber := fmt.Sprintf("expecting %s or %s or %s", tokInteger, tokFloat, tokDuration)
	cases := []struct{ query, want string }{
		{`{ } | -count() < 1`, "col 8: syntax error: unexpected count, " + negatedNumber},
		{`{ } | 1 > -count()`, "col 12: syntax error: unexpected count, " + negatedNumber},
		{`{ } | count() > (-count())`, "col 19: syntax error: unexpected count, " + negatedNumber},
		{`- count() > 1`, "col 3: syntax error: unexpected count, " + negatedNumber},
		{`{ } | "a"`, fmt.Sprintf("col 7: syntax error: unexpected %s", tokString)},
		{`{ } | server`, "col 7: syntax error: unexpected server"},
		{`{ } | true > count()`, "col 7: syntax error: unexpected true"},
		{`"a" > count()`, fmt.Sprintf("col 1: syntax error: unexpected %s", tokString)},
		{`{ } | count() = "a"`, fmt.Sprintf("col 17: syntax error: unexpected %s", tokString)},
		{`{ } | max(name) > "a"`, fmt.Sprintf("col 19: syntax error: unexpected %s", tokString)},
		{`{ } | 1 + "a" > 2`, fmt.Sprintf("col 11: syntax error: unexpected %s", tokString)},
		{`{ } | (count()) = ok`, "col 19: syntax error: unexpected ok"},
		{`{ } | count() > (1 + 2) * "a"`, fmt.Sprintf("col 27: syntax error: unexpected %s", tokString)},
		{`{ } | count() = (1 + 2) * true`, "col 27: syntax error: unexpected true"},
		{`{ } | count() > maxInt`, fmt.Sprintf("col 17: syntax error: unexpected %s", tokIdentifier)},
		{`{ } | count() > nil`, "col 17: syntax error: unexpected nil"},
		{`{ } | count() > .a`, "col 17: syntax error: unexpected ."},
		{`{ } | count() >`, "col 16: syntax error: unexpected $end"},
		{`(count())`, "col 10: syntax error: unexpected $end"},
		{`(count()) | rate()`, "col 11: syntax error: unexpected |"},
		{`({ } | count())`, "col 16: syntax error: unexpected $end"},
		{`({ } | count()) | rate()`, "col 17: syntax error: unexpected |"},
		{`({ } | count()) with (sample=true)`, "col 17: syntax error: unexpected with"},
		{`({ } | count()) > -1`, "col 19: syntax error: unexpected -"},
		{`({ } | count()) > count()`, "col 19: syntax error: unexpected count"},
		{`({ } | count()) > foo`, "col 19: unknown identifier: foo"},
		{`({ } | count()) ^ 2 > 1`, fmt.Sprintf("col 19: syntax error: unexpected %s, expecting (", tokInteger)},
		{`({ } | count()) + ({ }) > 1`, "col 23: syntax error: unexpected ), expecting |"},
		{`({ } | count()) > ((count() > 1) | count())`, "col 32: syntax error: unexpected ), expecting |"},
		{`({ } | count()) + (count()) > 1`, "col 27: syntax error: unexpected )"},
		{`(({ } | count()) > 1)`, "col 18: syntax error: unexpected >"},
		{`({ } | count() + 1) > 1`, "col 19: syntax error: unexpected )"},
		{`({ } | count() | count()) > 1`, "col 16: syntax error: unexpected |"},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			want := "parse error at line 1, " + tc.want
			if _, err := Parse(tc.query); err == nil || err.Error() != want {
				t.Errorf("Parse(%q) error = %v, want %q", tc.query, err, want)
			}
		})
	}
}

// TestParseDeeplyNestedParentheses pins that a run of nested parentheses,
// each of which may open several constructs, parses to the grammar's verdict.
// The parser asks of each parenthesis which construct it opens (speculate);
// without memoized keeping each answer to one parse per position, the
// questions nest, and this run of 5000 would not finish.
func TestParseDeeplyNestedParentheses(t *testing.T) {
	t.Parallel()
	const depth = 5000
	open, closing := strings.Repeat("(", depth), strings.Repeat(")", depth)
	cases := []struct {
		query  string
		parses bool
	}{
		{open + "{ }" + closing, true},
		{open + "count()" + closing + " > 1", true},
		{open + "count() > 1" + closing, true},
		{open + "{ } | count()" + closing + " > 1", true},
		{open + "{ } | count()" + closing[1:] + " > 1", false},
		{open + "1", false},
	}
	for _, tc := range cases {
		if _, err := parseTree(tc.query); (err == nil) != tc.parses {
			t.Errorf("parseTree(%d parentheses around %q) error = %v, want parsed = %v",
				depth, strings.Trim(tc.query, "()"), err, tc.parses)
		}
	}
}
