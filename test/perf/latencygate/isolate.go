package latencygate

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/promql/promparse"
	traceqlast "github.com/tsouza/cerberus/internal/traceql/ast"
)

// FixtureLabel is the label every row a fixture's seed writes into the gate
// dataset carries, valued with the fixture's own label (Shape.Label), and
// every selector of that fixture's query matches: each fixture's query reads its own seed and no
// other fixture's, as it does in its round trip.
//
// Metrics rows carry it in Attributes, log and span rows in
// ResourceAttributes, the columns the three heads read a selector's label,
// a stream label and a resource attribute from.
const FixtureLabel = "gate_fixture"

// isolatePromQL adds FixtureLabel="label" to every vector selector of query.
func isolatePromQL(query, label string) (string, error) {
	expr, err := promparse.New().ParseExpr(query)
	if err != nil {
		return "", fmt.Errorf("parse %q: %w", query, err)
	}
	matcher := labels.MustNewMatcher(labels.MatchEqual, FixtureLabel, label)
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		if vs, ok := node.(*parser.VectorSelector); ok {
			vs.LabelMatchers = append(vs.LabelMatchers, matcher)
		}
		return nil
	})
	isolated := expr.String()
	if _, err := promparse.New().ParseExpr(isolated); err != nil {
		return "", fmt.Errorf("the isolated query %q does not parse: %w", isolated, err)
	}
	return isolated, nil
}

// isolateLogQL adds FixtureLabel="label" to every stream selector of query.
func isolateLogQL(query, label string) (string, error) {
	isolated, err := rewriteBraces(query, func(inner string) string {
		pair := FixtureLabel + "=" + strconv.Quote(label)
		if strings.TrimSpace(inner) == "" {
			return pair
		}
		return pair + ", " + inner
	})
	if err != nil {
		return "", fmt.Errorf("%q: %w", query, err)
	}
	if _, err := logql.ParseExprPermissive(isolated); err != nil {
		return "", fmt.Errorf("the isolated query %q does not parse: %w", isolated, err)
	}
	return isolated, nil
}

// isolateTraceQL ands resource.FixtureLabel = "label" into every spanset filter
// of query, and puts a filter of its own in front of a query with none (a
// pipeline that starts at an aggregate reads every span).
func isolateTraceQL(query, label string) (string, error) {
	condition := "resource." + FixtureLabel + " = " + strconv.Quote(label)
	isolated, err := rewriteBraces(query, func(inner string) string {
		if strings.TrimSpace(inner) == "" {
			return " " + condition + " "
		}
		return " (" + inner + ") && " + condition + " "
	})
	if err != nil {
		return "", fmt.Errorf("%q: %w", query, err)
	}
	if isolated == query {
		isolated = "{ " + condition + " } | " + query
	}
	// The in-house parser can reject a valid query whose attribute token
	// lies across a multiple of 1,024 bytes of its text (#4913), and v1.25.0
	// shares the defect. Leading spaces shift every token without changing
	// the query, so the first padding that parses is the request.
	var parseErr error
	for pad := range traceqlParsePaddings {
		padded := strings.Repeat(" ", pad) + isolated
		if _, parseErr = traceqlast.Parse(padded); parseErr == nil {
			return padded, nil
		}
	}
	return "", fmt.Errorf("the isolated query %q does not parse: %w", isolated, parseErr)
}

// traceqlParsePaddings is how many leading-space paddings, from none, an
// isolated TraceQL query is tried at: an attribute token is far shorter, so
// one of them moves it off the 1,024-byte boundary it straddled.
const traceqlParsePaddings = 16

// errUnbalanced is a query whose braces outside string literals do not pair.
var errUnbalanced = errors.New("unbalanced braces")

// rewriteBraces replaces the text inside every outermost {...} of query that
// lies outside a string literal with rewrite(text). In LogQL and TraceQL a
// brace outside a string only ever opens a stream selector or a spanset
// filter; the literals are "..." (with backslash escapes) and `...`.
func rewriteBraces(query string, rewrite func(inner string) string) (string, error) {
	var out strings.Builder
	depth, open := 0, 0
	for i := 0; i < len(query); i++ {
		c := query[i]
		if c == '"' || c == '`' {
			end := closingQuote(query, i)
			if end < 0 {
				return "", fmt.Errorf("unterminated string literal at %d", i)
			}
			if depth == 0 {
				out.WriteString(query[i : end+1])
			}
			i = end
			continue
		}
		switch c {
		case '{':
			if depth == 0 {
				open = i
			}
			depth++
			continue
		case '}':
			if depth == 0 {
				return "", errUnbalanced
			}
			depth--
			if depth == 0 {
				out.WriteByte('{')
				out.WriteString(rewrite(query[open+1 : i]))
				out.WriteByte('}')
			}
			continue
		}
		if depth == 0 {
			out.WriteByte(c)
		}
	}
	if depth != 0 {
		return "", errUnbalanced
	}
	return out.String(), nil
}

// closingQuote is the index of the quote that closes the literal opening at
// query[start], -1 when none does. A "..." literal honours backslash
// escapes; a `...` one has none.
func closingQuote(query string, start int) int {
	quote := query[start]
	for i := start + 1; i < len(query); i++ {
		switch {
		case query[i] == '\\' && quote == '"':
			i++
		case query[i] == quote:
			return i
		}
	}
	return -1
}
