package traceql

import (
	"slices"
	"strings"
	"testing"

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
		// A literal of another type falls through to the pooled iterator,
		// which never finds a string column's key, and reads a number
		// column's attribute as text.
		{`{ span.http.method = 5 || span.foo = "x" }`, "span.foo", []string{"span.http.method = 5,span.foo = `x`", ""}},
		{`{ span.http.method = 5 || span.foo = "x" }`, "span.http.method", []string{"", ""}},
		{`{ span.http.status_code = "200" || span.foo = "x" }`, "span.http.status_code", []string{"span.http.status_code = `200`,span.foo = `x`", ""}},
		// backend.DefaultDedicatedColumns adds dedicated columns of its own.
		{`{ span.http.route = "/r" || span.foo = "x" }`, "span.foo", []string{"span.foo = `x`", ""}},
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
