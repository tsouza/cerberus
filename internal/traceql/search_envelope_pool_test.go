package traceql

import (
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/traceql/ast"
)

// poolText renders a field's pools, one element per fetch pass, each the
// comma-separated `<attribute> <op> <literal>` of its conditions, a
// condition with no predicate as its attribute alone.
func poolText(pools [fetchPasses][]ast.FetchCondition) []string {
	out := make([]string, 0, fetchPasses)
	for _, pool := range pools {
		conds := make([]string, 0, len(pool))
		for _, c := range pool {
			text := c.Attribute.String()
			if c.Op != ast.OpNone {
				text += " " + c.Op.String() + " " + c.Operand.EncodeToString(true)
			}
			conds = append(conds, text)
		}
		out = append(out, strings.Join(conds, ","))
	}
	return out
}

// TestPoolsOf pins which conditions load each field's value, as
// createAttributeIterator pools them (tempodb/encoding/vparquet4): every
// pooled condition of the field's scope and pass, keeping a dedicated
// column's conditions out unless their literal's type does not match the
// column's.
func TestPoolsOf(t *testing.T) {
	for _, tc := range []struct {
		query string
		field string
		want  []string
	}{
		{`{ span.peer = "a" || span.rpc.method = "b" } | select(span.x)`, "span.peer", []string{"span.peer = `a`,span.rpc.method = `b`", ""}},
		{`{ span.peer = "a" || span.rpc.method = "b" } | select(span.x)`, "span.x", []string{"", "span.x"}},
		// A dedicated column's own conditions stay out of the pool and
		// take nothing from it.
		{`{ span.http.status_code = 200 || span.foo = "x" }`, "span.foo", []string{"span.foo = `x`", ""}},
		{`{ span.http.status_code = 200 || span.foo = "x" }`, "span.http.status_code", []string{"", ""}},
		// A literal of another type falls through to the pooled iterator.
		{`{ span.http.status_code = "200" || span.foo = "x" }`, "span.http.status_code", []string{"span.http.status_code = `200`,span.foo = `x`", ""}},
		// An unscoped condition reads both scopes; http.method has a
		// dedicated column at the span scope only.
		{`{ .http.method = "GET" || resource.foo = "x" }`, "resource.http.method", []string{".http.method = `GET`,resource.foo = `x`", ""}},
		{`{ .http.method = "GET" || resource.foo = "x" }`, "span.http.method", []string{"", ""}},
		// An `= nil` condition is a nil iterator of its own.
		{`{ span.peer = nil && span.foo = "x" }`, "span.foo", []string{"span.foo = `x`", ""}},
		{`{ span.peer = nil && span.foo = "x" }`, "span.peer", []string{"", ""}},
		// Event and link elements pool their own scope only.
		{`{ event.a = "x" || link.b = "y" || span.c = "z" }`, "event.a", []string{"event.a = `x`", ""}},
	} {
		t.Run(tc.query+"/"+tc.field, func(t *testing.T) {
			root, err := ast.Parse(tc.query)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			attrs := spanAttributesOf(root)
			i := slices.IndexFunc(attrs, func(a spanAttribute) bool { return a.attr.String() == tc.field })
			if i < 0 {
				t.Fatalf("no field %s among %v", tc.field, attrs)
			}
			if got := poolText(attrs[i].pools); !slices.Equal(got, tc.want) {
				t.Errorf("pools %q, want %q", got, tc.want)
			}
		})
	}
}

// TestNilLoadedKeys pins the keys nilLoaded reads: the field's own key,
// whose absence loads "nil", and, for an attribute no dedicated column
// holds, the dedicated keys that do not count as an attribute the span
// carries.
func TestNilLoadedKeys(t *testing.T) {
	s := schema.DefaultOTelTraces()
	spanDedicated := []string{"http.method", "http.status_code", "http.url"}
	resourceDedicated := []string{
		"cluster", "container", "k8s.cluster.name", "k8s.container.name", "k8s.namespace.name",
		"k8s.pod.name", "namespace", "pod", "service.name",
	}
	for _, tc := range []struct {
		attr string
		want []string
	}{
		{"span.peer", append([]string{"peer"}, spanDedicated...)},
		{"span.http.url", []string{"http.url"}},
		{"resource.zone", append([]string{"zone"}, resourceDedicated...)},
		{"resource.cluster", []string{"cluster"}},
	} {
		t.Run(tc.attr, func(t *testing.T) {
			root, err := ast.Parse(`{ ` + tc.attr + ` = nil }`)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			a := spanAttributesOf(root)[0].attr
			scope, _ := pooledScope(a)
			var got []string
			chplan.InspectExpr(nilLoaded(a, scope, s), func(e chplan.Expr) bool {
				if lit, ok := e.(*chplan.LitString); ok {
					got = append(got, lit.V)
				}
				return true
			})
			if !slices.Equal(got, tc.want) {
				t.Errorf("keys %q, want %q", got, tc.want)
			}
		})
	}
}
