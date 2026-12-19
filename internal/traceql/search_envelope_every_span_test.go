package traceql

import (
	"slices"
	"testing"

	"github.com/tsouza/cerberus/internal/traceql/ast"
)

// TestConditionsOnEverySpan pins which conditions a search's every answered
// span is known to satisfy: the `=` and `!=` comparisons of the span name,
// kind or status with a literal that are conjuncts of a query made of one
// spanset filter, and no others. A condition the rows need not satisfy would
// drop the guard that keeps a loaded field off the spans that do not load it.
func TestConditionsOnEverySpan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{`{ status = error && kind = server }`, []string{"status = error", "kind = server"}},
		{`{ server = kind }`, []string{"kind = server"}},
		{`{ name = "a" && span.x = 1 }`, []string{"name = `a`"}},
		{`{ kind != producer && !(kind = server || kind = client) }`, []string{"kind != producer"}},
		{`{ (kind = server || kind = client) && status != ok }`, []string{"status != ok"}},
		{`{ status = error || kind = server }`, nil},
		{`{ !(status = error) }`, nil},
		{`{ duration > 1s && kind = server }`, []string{"kind = server"}},
		{`{ statusMessage = "x" }`, nil},
		{`{ status = error } && { kind = server }`, nil},
		{`{ status = error } > { kind = server }`, nil},
		{`{ status = error } | { kind = server }`, nil},
		{`{ status = error } | select(span.x)`, nil},
		{`{ status = error } | rate()`, nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			root, err := ast.Parse(tc.query)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			var got []string
			for _, c := range conditionsOnEverySpan(root) {
				got = append(got, c.Attribute.String()+" "+c.Op.String()+" "+c.Operand.String())
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("conditionsOnEverySpan(%s) = %q, want %q", tc.query, got, tc.want)
			}
		})
	}
}
