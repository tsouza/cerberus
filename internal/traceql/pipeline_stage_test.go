package traceql

import (
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestStageAfterGroupOrCoalesceReadsSpans pins that a stage or a metrics
// function after by() or coalesce() reads the spans those stages return, as
// reference Tempo's next stage and metrics evaluator do: by() keeps every
// span and only splits each trace's spanset, and coalesce() merges a trace's
// spansets back into one. Each query must lower exactly as the same query
// with those stages taken out, where nothing after them groups per by()
// spanset.
func TestStageAfterGroupOrCoalesceReadsSpans(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	pairs := [][2]string{
		{`{ } | coalesce() | rate()`, `{ } | rate()`},
		{`{ } | count() > 1 | coalesce() | rate()`, `{ } | count() > 1 | rate()`},
		{`{ } | by(name) | select(name) | rate()`, `{ } | select(name) | rate()`},
		{`{ } | by(name) | coalesce() | count() > 1`, `{ } | count() > 1`},
		{`{ } | by(name) | coalesce() | count() > 1 | rate()`, `{ } | count() > 1 | rate()`},
		{`{ } | count() > 1 | coalesce()`, `{ } | count() > 1 | coalesce() | coalesce()`},
		// A spanset-operation operand reads the spans of the spansets its
		// pipeline returns, as Tempo's && and || combine spans.
		{`({ } | by(name)) && ({ name = "c" })`, `({ }) && ({ name = "c" })`},
		{`({ } | coalesce()) || ({ name = "c" })`, `({ }) || ({ name = "c" })`},
	}
	for _, p := range pairs {
		// The spans each search returns carry the fields its own stages
		// read; the spans themselves are the same.
		got := Undecorated(lowerPlain(t, p[0], s))
		want := Undecorated(lowerPlain(t, p[1], s))
		if !got.Equal(want) {
			t.Errorf("%q did not lower equivalently to %q", p[0], p[1])
		}
	}
}

// TestSelectPassesItsSpansetsThrough pins that select() returns the spansets
// it reads unchanged, as reference Tempo's SelectOperation.evaluate does: a
// stage or a metrics function after it reads every column of the spans, so
// each query lowers exactly as the same query without the select().
func TestSelectPassesItsSpansetsThrough(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	pairs := [][2]string{
		{`{ } | select(name) | count() > 1`, `{ } | count() > 1`},
		{`{ } | select(name) | avg_over_time(duration)`, `{ } | avg_over_time(duration)`},
		{`{ } | select(span.rpc.method) | rate() by (span.rpc.method)`, `{ } | rate() by (span.rpc.method)`},
		{`{ } | by(name) | select(name) | count() > 1`, `{ } | by(name) | count() > 1`},
		{`{ } | select(name) | by(name)`, `{ } | by(name)`},
	}
	for _, p := range pairs {
		got := lowerPlain(t, p[0], s)
		want := lowerPlain(t, p[1], s)
		if !got.Equal(want) {
			t.Errorf("%q did not lower equivalently to %q", p[0], p[1])
		}
	}
}

// TestSearchDecoratesTheReturnedSpans pins where a search's span and spanset
// attributes are read: once, over the span rows the query returns (the rows
// of the same query without the select()). Each field reference Tempo's fetch
// layer reads is a span attribute aliased with its position, the kind of its
// value and its name, so one name in two scopes is two fields; the span name
// has an alias of its own, and an attribute no dedicated column holds rides
// in its scope's map (SpanAttributeMapAliasPrefix). Each by() stage still
// splitting the rows into spansets adds a spanset attribute aliased with the
// stage's position, the kind of its value and reference Tempo's name for it
// (`by(name)`).
func TestSearchDecoratesTheReturnedSpans(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	identity := []string{"", "", ""}
	attr := func(ordinal int, kind GroupValueKind, name string) string {
		return SpanAttributeAliasPrefix + AttributeLabel(ordinal, kind, name)
	}
	spanset := func(ordinal int, kind GroupValueKind, name string) string {
		return SpansetAttributeAliasPrefix + AttributeLabel(ordinal, kind, name)
	}
	cases := []struct {
		query, rows string
		aliases     []string
	}{
		{`{ kind = server }`, `{ kind = server }`, append(identity, attr(0, GroupValueEnum, "kind"))},
		{
			`{ name = "a" || span.rpc.method = "b" }`, `{ name = "a" || span.rpc.method = "b" }`,
			append(identity, SpanNameAlias, SpanAttributeMapAliasPrefix+"span", attr(1, GroupValueString, "rpc.method")),
		},
		{`{ } | select(span.rpc.method)`, `{ }`, append(identity, SpanAttributeMapAliasPrefix+"span", attr(0, GroupValueString, "rpc.method"))},
		{`{ } | select(name) | select(name, kind)`, `{ }`, append(identity, SpanNameAlias, attr(1, GroupValueEnum, "kind"))},
		{
			`{ } | select(span.rpc.method) | select(resource.rpc.method)`, `{ }`,
			append(identity, SpanAttributeMapAliasPrefix+"span", attr(0, GroupValueString, "rpc.method"), SpanAttributeMapAliasPrefix+"resource", attr(1, GroupValueString, "rpc.method")),
		},
		{
			`({ kind = server } | select(span.rpc.method)) || ({ kind = client })`,
			`({ kind = server }) || ({ kind = client })`,
			append(identity, attr(0, GroupValueEnum, "kind"), SpanAttributeMapAliasPrefix+"span", attr(1, GroupValueString, "rpc.method")),
		},
		{
			`({ kind = server } | select(span.rpc.method)) || ({ kind = client } | select(name))`,
			`({ kind = server }) || ({ kind = client })`,
			append(identity, attr(0, GroupValueEnum, "kind"), SpanNameAlias, SpanAttributeMapAliasPrefix+"span", attr(1, GroupValueString, "rpc.method")),
		},
	}
	for _, tc := range cases {
		project := lowerProject(t, tc.query, s)
		if got := projectionAliases(project); !slices.Equal(got, tc.aliases) {
			t.Errorf("%q projects %q, want %q", tc.query, got, tc.aliases)
		}
		if !project.Input.Equal(Undecorated(lowerPlain(t, tc.rows, s))) {
			t.Errorf("%q decorates rows other than those of %q", tc.query, tc.rows)
		}
	}

	// by() keys ride along, each the key its by() stage groups on. The int
	// literal of `span.x > 1` types the span map's entries per entry, so the
	// map carries each field's alias head and builds the kind
	// (entryKinds).
	const grouped = `{ } | by(name) | by(span.x > 1) | by(kind) | select(span.rpc.method)`
	project := lowerProject(t, grouped, s)
	want := append(identity, SpanNameAlias, attr(2, GroupValueEnum, "kind"),
		SpanAttributeMapAliasPrefix+"span", SpanAttributeAliasPrefix+attributeLabelHead(1), SpanAttributeAliasPrefix+attributeLabelHead(3),
		spanset(0, GroupValueString, "by(name)"), spanset(1, GroupValueBool, "by(span.x > 1)"), spanset(2, GroupValueEnum, "by(kind)"))
	if got := projectionAliases(project); !slices.Equal(got, want) {
		t.Fatalf("%q projects %q, want %q", grouped, got, want)
	}
	for i, stage := range []struct {
		by   string
		kind GroupValueKind
	}{{`by(name)`, GroupValueString}, {`by(span.x > 1)`, GroupValueBool}, {`by(kind)`, GroupValueEnum}} {
		agg, ok := lowerPlain(t, `{ } | `+stage.by, s).(*chplan.Aggregate)
		if !ok || len(agg.GroupBy) != 2 {
			t.Fatalf("%q does not lower to a per-group aggregate", stage.by)
		}
		if got := project.Projections[len(identity)+3+i].Expr; !got.Equal(valueText(agg.GroupBy[1], stage.kind)) {
			t.Errorf("%q: the %s projection is not the text of the key %s groups on", grouped, stage.by, stage.by)
		}
	}

	// A by() named twice is two keys, as Tempo adds its attribute twice.
	const repeated = `{ } | by(name) | by(name) | select(name)`
	want = append(identity, SpanNameAlias, spanset(0, GroupValueString, "by(name)"), spanset(1, GroupValueString, "by(name)"))
	if got := projectionAliases(lowerProject(t, repeated, s)); !slices.Equal(got, want) {
		t.Errorf("%q projects %q, want %q", repeated, got, want)
	}
}

func lowerProject(t *testing.T, query string, s schema.Traces) *chplan.Project {
	t.Helper()
	project, ok := lowerPlain(t, query, s).(*chplan.Project)
	if !ok {
		t.Fatalf("%q does not lower to a projection", query)
	}
	return project
}

func projectionAliases(p *chplan.Project) []string {
	out := make([]string, 0, len(p.Projections))
	for _, pr := range p.Projections {
		out = append(out, pr.Alias)
		if !strings.HasPrefix(pr.Alias, SpanAttributeMapAliasPrefix) {
			continue
		}
		// A scope's map carries its fields' aliases as literals.
		chplan.InspectExpr(pr.Expr, func(e chplan.Expr) bool {
			if lit, ok := e.(*chplan.LitString); ok && strings.HasPrefix(lit.V, SpanAttributeAliasPrefix) {
				out = append(out, lit.V)
			}
			return true
		})
	}
	return out
}

// TestAggregateAfterGroupEvaluatesPerGroup pins that a spanset aggregate
// after by() groups by the by() key as well as the trace, as reference
// Tempo's Aggregate evaluates once per input spanset, and that a stage after
// it reads the spans of each (trace, key) group it passes through a semi-join
// on that pair, the key in a one-element tuple so a NULL key matches its own
// group. Chained by() stages key on the tuple of their keys.
func TestAggregateAfterGroupEvaluatesPerGroup(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	// The key each by() stage lowers to on its own, read off its search
	// aggregate.
	byKey := func(stage string) chplan.Expr {
		agg, ok := lowerPlain(t, `{ } | `+stage, s).(*chplan.Aggregate)
		if !ok || len(agg.GroupBy) != 2 {
			t.Fatalf("%q does not lower to a per-group aggregate", stage)
		}
		return agg.GroupBy[1]
	}
	name, kind := byKey(`by(name)`), byKey(`by(kind)`)
	cases := []struct {
		query string
		key   chplan.Expr
	}{
		{`{ } | by(name) | count() > 1 | rate()`, name},
		{`{ } | by(name) | by(kind) | count() > 1 | rate()`, &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{name, kind}}},
		// A second aggregate after the first still evaluates per group: the
		// cohort read here is the second aggregate's.
		{`{ } | by(name) | count() > 1 | count() > 2 | rate()`, name},
		// A nullable aggregate carries a `Value IS NOT NULL` Filter under the
		// scalar filter's; both are unwrapped to reach the aggregate.
		{`{ } | by(name) | avg(span.x) > 1 | rate()`, name},
	}
	for _, tc := range cases {
		metrics, ok := lowerPlain(t, tc.query, s).(*chplan.MetricsAggregate)
		if !ok {
			t.Fatalf("%q: plan root is not a MetricsAggregate", tc.query)
		}
		f, ok := metrics.Inner.(*chplan.Filter)
		if !ok {
			t.Fatalf("%q: metrics input = %T, want the semi-join Filter", tc.query, metrics.Inner)
		}
		in, ok := f.Predicate.(*chplan.InSubquery)
		if !ok {
			t.Fatalf("%q: metrics input predicate = %T, want an InSubquery", tc.query, f.Predicate)
		}
		wantMember := &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
			&chplan.ColumnRef{Name: s.TraceIDColumn},
			&chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{tc.key}},
		}}
		if !in.Left.Equal(wantMember) {
			t.Errorf("%q: semi-join member does not key on (TraceId, tuple(%v))", tc.query, tc.key)
		}
		agg := spansetAggregate(in.Subquery.(*chplan.Project).Input, s)
		if agg == nil {
			t.Fatalf("%q: cohort holds no spanset aggregate", tc.query)
		}
		if len(agg.GroupBy) != len(spansetGroupByAliases) || !agg.GroupBy[1].Equal(tc.key) || agg.GroupByAliases[1] != groupKeyAlias {
			t.Errorf("%q: cohort aggregate groups by %v %v, want [TraceId, %v] [TraceId, %s]",
				tc.query, agg.GroupBy, agg.GroupByAliases, tc.key, groupKeyAlias)
		}
	}
}

// TestNullableAggregateFilterReadsSpans pins that a nullable aggregate under a
// scalar filter (`Filter(Value > N, Filter(Value IS NOT NULL, Aggregate))`)
// un-collapses to the spans of the traces it passes, so a metrics function
// after it observes spans.
func TestNullableAggregateFilterReadsSpans(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelTraces()
	metrics, ok := lowerPlain(t, `{ } | avg(span.x) > 1 | rate()`, s).(*chplan.MetricsAggregate)
	if !ok {
		t.Fatal("plan root is not a MetricsAggregate")
	}
	f, ok := metrics.Inner.(*chplan.Filter)
	if !ok {
		t.Fatalf("metrics input = %T, want the semi-join Filter", metrics.Inner)
	}
	in, ok := f.Predicate.(*chplan.InSubquery)
	if !ok || !in.Left.Equal(&chplan.ColumnRef{Name: s.TraceIDColumn}) {
		t.Fatalf("metrics input predicate = %v, want TraceId IN (cohort)", f.Predicate)
	}
}
