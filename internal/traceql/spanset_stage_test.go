package traceql

import (
	"context"
	"slices"
	"strings"
	"testing"

	tempoql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestSpansetStageRejections pins which spanset filter and spanset operation
// stages after another stage lowerSpansetStage rejects (#4640), each beside
// a neighbour it accepts.
func TestSpansetStageRejections(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	cases := []struct {
		query, rejected string
	}{
		// A spanset operation over the several spansets of a by() split.
		{`by(name) | { } && { status = error }`, "after by()"},
		{`{ } | by(name) | count() > 0 | { } > { }`, "after by()"},
		{`by(name) | coalesce() | { } && { status = error }`, ""},
		{`by(name) | { name = "b" }`, ""},
		// Any stage after select().
		{`{ } | select(name) | { status = error }`, "after select()"},
		{`{ } | select(name) | { } && { }`, "after select()"},
		{`{ } | select(name) | count() > 0`, ""},
		// A query one of whose spanset filters reads a value the fetch layer
		// may not have loaded, in the later stage or in the first filter.
		{`{ } | count() > 0 | { span.foo = nil }`, "fetch layer"},
		{`{ } | count() > 0 | { span.foo != nil }`, "fetch layer"},
		{`{ } | count() > 0 | { 5 < span.n }`, "fetch layer"},
		{`{ 5 <= span.n } | count() > 0 | { }`, "fetch layer"},
		{`{ } | count() > 0 | { nestedSetParent != -1 }`, "fetch layer"},
		// The fetch restriction covers a negation, a literal beside a logical
		// operator and an equality with a literal on the left.
		{`{ } | { !(status = error) }`, ""},
		{`{ !(status = error) } | count() > 0 | { }`, ""},
		{`{ } | { true || status = error }`, ""},
		{`{ } | { span.flag && status = error }`, ""},
		{`{ } | count() > 0 | { "x" = span.foo }`, ""},
		{`{ } | count() > 0 | { "x" != span.foo }`, ""},
		{`{ } | count() > 0 | { span.n > 5 }`, ""},
		{`{ } | { status = error && kind = server }`, ""},
		{`{ } | { } && { status = error }`, ""},
	}
	for _, tc := range cases {
		expr, err := tempoql.Parse(tc.query)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.query, err)
		}
		_, err = Lower(context.Background(), expr, s)
		switch {
		case tc.rejected == "" && err != nil:
			t.Errorf("%s: %v, want it lowered", tc.query, err)
		case tc.rejected != "" && (err == nil || !strings.Contains(err.Error(), tc.rejected)):
			t.Errorf("%s: %v, want a rejection naming %q", tc.query, err, tc.rejected)
		}
	}
}

// TestReadsFetchLayerReadsStaticsInEitherForm pins that a static on the left
// of an ordering counts in the pointer form a hand-built expression may
// carry, as it does in the value form the parser produces, and that a
// pipeline of one stage is not read.
func TestReadsFetchLayerReadsStaticsInEitherForm(t *testing.T) {
	t.Parallel()
	five := tempoql.NewStaticInt(5)
	n := tempoql.NewScopedAttribute(tempoql.AttributeScopeSpan, false, "n")
	for _, lhs := range []tempoql.FieldExpression{five, &five} {
		filter := &tempoql.SpansetFilter{Expression: &tempoql.BinaryOperation{Op: tempoql.OpLess, LHS: lhs, RHS: n}}
		later := &tempoql.SpansetFilter{Expression: tempoql.NewStaticBool(true)}
		if !readsFetchLayer(tempoql.Pipeline{Elements: []tempoql.PipelineElement{filter, later}}) {
			t.Errorf("%T on the left of a comparison does not read the fetch layer", lhs)
		}
		if readsFetchLayer(tempoql.Pipeline{Elements: []tempoql.PipelineElement{filter}}) {
			t.Errorf("a pipeline of one stage, %T on the left, reads the fetch layer", lhs)
		}
	}
}

// TestSpansetStageCarriesColumnsOnce pins that a spanset stage after a
// structural relation carries the event column its filters read onto every
// copy of the relation's span envelope, which names no Events column itself,
// so the set operation's arms keep one column list and emit.
func TestSpansetStageCarriesColumnsOnce(t *testing.T) {
	t.Parallel()
	const eventName = "Events.Name"
	for _, query := range []string{
		`{ } > { } | { event:name = "retry" } && { }`,
		`{ } > { } | { } || { event:name = "retry" }`,
		`{ } > { } | { event:name = "retry" } | count_over_time()`,
	} {
		plan := lowerPlain(t, query, schema.DefaultOTelTraces())
		joins := 0
		chplan.Walk(plan, func(n chplan.Node) bool {
			if j, ok := n.(*chplan.StructuralJoin); ok {
				joins++
				if !slices.Contains(j.ExtraProjectionColumns, eventName) {
					t.Errorf("%s: a relation does not carry %s: %v", query, eventName, j.ExtraProjectionColumns)
				}
			}
			return true
		})
		if joins == 0 {
			t.Errorf("%s: no structural relation in the plan", query)
		}
		if _, _, err := chsql.Emit(context.Background(), plan); err != nil {
			t.Errorf("%s: emit: %v", query, err)
		}
	}
}
