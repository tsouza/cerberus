package promql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/promql/promparse"
)

// TestSpellLabelListsAsProjected pins which label names a query writes
// outside a matcher the rewrite respells, and how: each into the spelling
// the read-path projection gives the stored key, a list holding each name
// once, and nothing else of the query changed.
func TestSpellLabelListsAsProjected(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{`sum by (http.route) (m)`, `sum by (http_route) (m)`},
		{`sum by ("http.route", http_route, job) (m)`, `sum by (http_route, job) (m)`},
		{`count without (team.name) (m)`, `count without (team_name) (m)`},
		{`a / on (team.name) group_left (service.name) b`, `a / on (team_name) group_left (service_name) b`},
		{`a + ignoring (http.route) group_right b`, `a + ignoring (http_route) group_right () b`},
		{`label_replace(m, "a.b", "$1", "http.route", "(.*)")`, `label_replace(m, "a_b", "$1", "http_route", "(.*)")`},
		{`label_join(m, "d.st", ",", "x.y", "z")`, `label_join(m, "d_st", ",", "x_y", "z")`},
		{`sort_by_label_desc(m, "x.y", "z")`, `sort_by_label_desc(m, "x_y", "z")`},
		{`count_values("a.b", m)`, `count_values("a_b", m)`},
		{`count_values by (k8s.namespace.name) ("v", m)`, `count_values by (k8s_namespace_name) ("v", m)`},
		{`m{http.route="/users"}`, `m{http.route="/users"}`},
		{`sum by (job) (m) + on (job) n`, `sum by (job) (m) + on (job) n`},
		{`label_replace(m, "dst", "x", "src", "(.*)")`, `label_replace(m, "dst", "x", "src", "(.*)")`},
		{`topk(1, m)`, `topk(1, m)`},
		{`sum by (__name__) (m)`, `sum by (__name__) (m)`},
	}
	parser := promparse.New()
	for _, c := range cases {
		expr, err := parser.ParseExpr(c.in)
		if err != nil {
			t.Fatalf("parse %q: %v", c.in, err)
		}
		before := expr.String()
		if got := spellLabelListsAsProjected(expr).String(); got != c.want {
			t.Errorf("%s: got %s, want %s", c.in, got, c.want)
		}
		if expr.String() != before {
			t.Errorf("%s: the rewrite modified its input to %s", c.in, expr.String())
		}
	}
}

// TestSpellLabelListsAsProjected_KeepsInvalidNames pins that a label
// argument the lowering rejects reaches it as written, so the rejection
// names the argument the client sent.
func TestSpellLabelListsAsProjected_KeepsInvalidNames(t *testing.T) {
	t.Parallel()
	expr, err := promparse.New().ParseExpr("label_replace(m, \"a.\\xff\", \"$1\", \"src\", \"(.*)\")")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := spellLabelListsAsProjected(expr).String(), expr.String(); got != want {
		t.Fatalf("got %s, want %s unchanged", got, want)
	}
}
