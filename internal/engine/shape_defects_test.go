package engine

import (
	"context"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// stringToFloatFilter builds the LogQL numeric label filter's shape:
// Filter(toFloat64OrZero(LogAttributes['v']) > 2) over Scan(otel_logs).
func stringToFloatFilter() chplan.Node {
	return &chplan.Filter{
		Input:     &chplan.Scan{Table: "otel_logs"},
		Predicate: gtTwo(parseFloat(chplan.FnToFloat64OrZero, logAttr("v"))),
	}
}

// traceIDNegatedConjunctionFilter builds `{ trace:id = X && !(trace:id = X &&
// span.foo = "nope") }`'s shape: a TraceId equality AND a negated conjunction
// whose second conjunct reads a span attribute.
func traceIDNegatedConjunctionFilter() chplan.Node {
	return traceFilter(and(traceIDEq(), not(and(traceIDEq(), spanAttrEq("foo")))))
}

func logAttr(key string) chplan.Expr {
	return &chplan.MapAccess{Map: &chplan.ColumnRef{Name: "LogAttributes"}, Key: &chplan.LitString{V: key}}
}

func spanAttrEq(key string) chplan.Expr {
	return &chplan.Binary{
		Op:    chplan.OpEq,
		Left:  &chplan.MapAccess{Map: &chplan.ColumnRef{Name: "SpanAttributes"}, Key: &chplan.LitString{V: key}},
		Right: &chplan.LitString{V: "nope"},
	}
}

func traceIDEq() chplan.Expr {
	return &chplan.Binary{
		Op:    chplan.OpEq,
		Left:  &chplan.ColumnRef{Name: "TraceId"},
		Right: &chplan.LitString{V: "0123456789abcdef0123456789abcdef"},
	}
}

func parseFloat(fn chplan.Fn, arg chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: fn, Args: []chplan.Expr{arg}}
}

func gtTwo(e chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: chplan.OpGt, Left: e, Right: &chplan.LitFloat{V: 2}}
}

func and(l, r chplan.Expr) chplan.Expr { return &chplan.Binary{Op: chplan.OpAnd, Left: l, Right: r} }
func or(l, r chplan.Expr) chplan.Expr  { return &chplan.Binary{Op: chplan.OpOr, Left: l, Right: r} }
func not(e chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnNot, Args: []chplan.Expr{e}}
}

func traceFilter(pred chplan.Expr) chplan.Node {
	return &chplan.Filter{Input: &chplan.Scan{Table: "otel_traces"}, Predicate: pred}
}

// shapeDefectRules returns SettingsRules with the condition cache on, every
// shape defect but the 25.11 read loss gated, and the default schema wired.
func shapeDefectRules() SettingsRules {
	return SettingsRules{
		ConditionCache:                     true,
		TraceIDBitmapFilter:                true,
		ConversionConditionCacheDefect:     true,
		NegatedConjunctionProjectionDefect: true,
		Metrics:                            schema.DefaultOTelMetrics(),
		Traces:                             schema.DefaultOTelTraces(),
		Logs:                               schema.DefaultOTelLogs(),
	}
}

// TestFilterParsesStringToFloat pins which Filter predicates count as a
// String-to-float parse: the two parse functions anywhere in a Filter, and
// nothing else — not the numeric toFloat64 cast, and not a parse that sits in
// a projection no filter reads.
func TestFilterParsesStringToFloat(t *testing.T) {
	tests := []struct {
		name string
		plan chplan.Node
		want bool
	}{
		{"toFloat64OrZero in a filter", stringToFloatFilter(), true},
		{
			"toFloat64OrNull nested under a multiIf in a filter",
			&chplan.Filter{
				Input: &chplan.Scan{Table: "otel_logs"},
				Predicate: &chplan.FuncCall{Fn: chplan.FnMultiIf, Args: []chplan.Expr{
					&chplan.LitBool{V: true}, gtTwo(parseFloat(chplan.FnToFloat64OrNull, logAttr("v"))), &chplan.LitBool{V: false},
				}},
			},
			true,
		},
		{
			"parse in a filter of an embedded subquery",
			&chplan.Filter{
				Input: &chplan.Scan{Table: "otel_logs"},
				Predicate: &chplan.InSubquery{
					Left:     &chplan.ColumnRef{Name: "TraceId"},
					Subquery: stringToFloatFilter(),
				},
			},
			true,
		},
		{
			"parse in a trace-lookup filter's predicate",
			&chplan.TraceLookupFilter{
				Input:     &chplan.Scan{Table: "otel_logs"},
				Lookups:   []chplan.Node{&chplan.Scan{Table: "otel_traces"}},
				Predicate: gtTwo(parseFloat(chplan.FnToFloat64OrZero, logAttr("v"))),
			},
			true,
		},
		{
			"numeric toFloat64 cast in a filter",
			&chplan.Filter{
				Input:     &chplan.Scan{Table: "otel_metrics_sum"},
				Predicate: gtTwo(parseFloat(chplan.FnToFloat64, &chplan.ColumnRef{Name: "Value"})),
			},
			false,
		},
		{
			"parse in a projection a filter reads through another",
			&chplan.Filter{
				Input: &chplan.Project{
					Input: &chplan.Filter{
						Input: &chplan.Project{
							Input:       &chplan.Scan{Table: "otel_logs"},
							Projections: []chplan.Projection{{Expr: gtTwo(parseFloat(chplan.FnToFloat64OrZero, logAttr("v"))), Alias: "above"}},
						},
						Predicate: gtTwo(&chplan.ColumnRef{Name: "SeverityNumber"}),
					},
					Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: "above"}, Alias: "kept"}},
				},
				Predicate: &chplan.ColumnRef{Name: "kept"},
			},
			true,
		},
		{
			"parse in a projection under a filter that does not read it",
			&chplan.Filter{
				Input: &chplan.Project{
					Input:       &chplan.Scan{Table: "otel_logs"},
					Projections: []chplan.Projection{{Expr: parseFloat(chplan.FnToFloat64OrZero, logAttr("v")), Alias: "Value"}},
				},
				Predicate: gtTwo(&chplan.ColumnRef{Name: "SeverityNumber"}),
			},
			false,
		},
		{
			"parse in a projection over a filter without one",
			&chplan.Project{
				Input: filterScan("otel_logs"),
				Projections: []chplan.Projection{{
					Expr: parseFloat(chplan.FnToFloat64OrZero, logAttr("v")), Alias: "Value",
				}},
			},
			false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := inspectShapeDefectFacts(tc.plan, "TraceId").filterStringToFloat; got != tc.want {
				t.Errorf("filterStringToFloat = %v; want %v", got, tc.want)
			}
		})
	}
}

// TestNegatesMixedConjunction pins the ClickHouse#120286 trigger against the
// shapes the per-build survey ran: a negated AND reading a non-TraceId column
// is the trigger whether or not TraceId sits inside it; a negated OR, a
// negated TraceId-only AND, and an un-negated AND are not.
func TestNegatesMixedConjunction(t *testing.T) {
	tests := []struct {
		name string
		pred chplan.Expr
		want bool
	}{
		{"!(trace:id && span.foo)", and(traceIDEq(), not(and(traceIDEq(), spanAttrEq("foo")))), true},
		{"!(span.foo && span.bar)", and(traceIDEq(), not(and(spanAttrEq("foo"), spanAttrEq("bar")))), true},
		{"!(span.foo || (span.bar && span.baz))", and(traceIDEq(), not(or(spanAttrEq("foo"), and(spanAttrEq("bar"), spanAttrEq("baz"))))), true},
		{
			"!(duration > 1h && trace:id)",
			and(traceIDEq(), not(and(&chplan.Binary{Op: chplan.OpGt, Left: &chplan.ColumnRef{Name: "Duration"}, Right: &chplan.LitInt{V: 3_600_000_000_000}}, traceIDEq()))),
			true,
		},
		{"!(trace:id || span.foo)", and(traceIDEq(), not(or(traceIDEq(), spanAttrEq("foo")))), false},
		{"!(span.foo || span.bar)", and(traceIDEq(), not(or(spanAttrEq("foo"), spanAttrEq("bar")))), false},
		{"!(trace:id && trace:id)", and(traceIDEq(), not(and(traceIDEq(), traceIDEq()))), false},
		{"trace:id && span.foo, no negation", and(traceIDEq(), spanAttrEq("foo")), false},
		{"!(span.foo)", and(traceIDEq(), not(spanAttrEq("foo"))), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := inspectShapeDefectFacts(traceFilter(tc.pred), "TraceId").negatedMixedConjunction; got != tc.want {
				t.Errorf("negatedMixedConjunction = %v; want %v", got, tc.want)
			}
			lookup := &chplan.TraceLookupFilter{
				Input:     &chplan.Scan{Table: "otel_traces"},
				Lookups:   []chplan.Node{&chplan.Scan{Table: "otel_traces"}},
				Predicate: tc.pred,
			}
			if got := inspectShapeDefectFacts(lookup, "TraceId").negatedMixedConjunction; got != tc.want {
				t.Errorf("trace-lookup filter: negatedMixedConjunction = %v; want %v", got, tc.want)
			}
		})
	}
}

// TestApplyShapeDefects_ConditionCache pins the per-shape condition-cache
// gate: with ClickHouse#119168 on the fleet a String-to-float filter runs
// with the cache off, whether or not the condition_cache feature resolved
// (the server's own default is on from 25.9), and every other filtered read
// keeps use_query_condition_cache=1. Without the defect the conversion plan
// keeps the cache too.
func TestApplyShapeDefects_ConditionCache(t *testing.T) {
	featureOff := shapeDefectRules()
	featureOff.ConditionCache = false
	noDefect := shapeDefectRules()
	noDefect.ConversionConditionCacheDefect = false
	tests := []struct {
		name  string
		rules SettingsRules
		plan  chplan.Node
		want  any
	}{
		{"defect, conversion filter", shapeDefectRules(), stringToFloatFilter(), 0},
		{"defect, feature off, conversion filter", featureOff, stringToFloatFilter(), 0},
		{"defect, other filter", shapeDefectRules(), filterScan("otel_logs"), 1},
		{"defect, feature off, other filter", featureOff, filterScan("otel_logs"), nil},
		{"no defect, conversion filter", noDefect, stringToFloatFilter(), 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.rules.apply(context.Background(), tc.plan)
			if got := settingValue(ctx, settingUseQueryConditionCache); got != tc.want {
				t.Errorf("%s = %v; want %v", settingUseQueryConditionCache, got, tc.want)
			}
		})
	}
}

// TestApplyShapeDefects_JoinRuntimeFilter pins the join runtime-filter gate:
// on a fleet carrying the defect an INNER JOIN with either side reading
// through merge() runs with the cache off, whether or not the condition_cache
// feature resolved (the server's own default is on); an INNER JOIN of plain
// tables, a LEFT JOIN, and a merge() read with no join keep the cache, and
// without the defect the merge() join keeps it too.
func TestApplyShapeDefects_JoinRuntimeFilter(t *testing.T) {
	rules := shapeDefectRules()
	rules.JoinRuntimeFilterConditionCacheDefect = true
	featureOff := rules
	featureOff.ConditionCache = false
	noDefect := rules
	noDefect.JoinRuntimeFilterConditionCacheDefect = false
	tests := []struct {
		name  string
		rules SettingsRules
		plan  chplan.Node
		want  any
	}{
		{"defect, merge() left side", rules, &chplan.VectorJoin{Left: mergeFilterScan(), Right: filterScan("otel_metrics_gauge")}, 0},
		{"defect, merge() right side", rules, &chplan.VectorJoin{Left: filterScan("otel_metrics_sum"), Right: mergeFilterScan()}, 0},
		{"defect, feature off, merge() join", featureOff, &chplan.VectorJoin{Left: mergeFilterScan(), Right: mergeFilterScan()}, 0},
		{"defect, inner info join over merge()", rules, &chplan.InfoJoin{Input: mergeFilterScan(), Info: filterScan("otel_metrics_gauge"), DropUnmatched: true}, 0},
		{"defect, left info join over merge()", rules, &chplan.InfoJoin{Input: mergeFilterScan(), Info: filterScan("otel_metrics_gauge")}, 1},
		{"defect, plain-table join", rules, &chplan.VectorJoin{Left: filterScan("otel_metrics_sum"), Right: filterScan("otel_metrics_gauge")}, 1},
		{"defect, merge() read without a join", rules, mergeFilterScan(), 1},
		{"no defect, merge() join", noDefect, &chplan.VectorJoin{Left: mergeFilterScan(), Right: mergeFilterScan()}, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.rules.apply(context.Background(), tc.plan)
			if got := settingValue(ctx, settingUseQueryConditionCache); got != tc.want {
				t.Errorf("%s = %v; want %v", settingUseQueryConditionCache, got, tc.want)
			}
		})
	}
}

// TestApplyShapeDefects_SetSubquery pins the set-subquery gate: on a fleet
// carrying the defect a plan with an IN whose subquery reads through merge(),
// however deep, runs with the cache off, whether or not the condition_cache
// feature resolved. An IN whose subquery reads plain tables keeps the cache
// even under a merge() read, `or` builds no set, and without the defect the
// merge() subquery keeps the cache too. The index of a set stays on wherever the
// plan holds a set a read can prune by.
func TestApplyShapeDefects_SetSubquery(t *testing.T) {
	rules := shapeDefectRules()
	rules.SetSubqueryConditionCacheDefect = true
	featureOff := rules
	featureOff.ConditionCache = false
	noDefect := rules
	noDefect.SetSubqueryConditionCacheDefect = false
	in := func(input, subquery chplan.Node) chplan.Node {
		return &chplan.Filter{Input: input, Predicate: &chplan.InSubquery{Left: &chplan.ColumnRef{Name: "MetricName"}, Subquery: subquery}}
	}
	setOp := func(op chplan.VectorSetOpKind, left, right chplan.Node) chplan.Node {
		return &chplan.VectorSetOp{Op: op, Left: left, Right: right}
	}
	plain := filterScan("otel_metrics_sum")
	tests := []struct {
		name  string
		rules SettingsRules
		plan  chplan.Node
		want  any
		// wantIndex is the stamped use_index_for_in_with_subqueries: 0 where
		// the defect reaches and no set of the plan can prune a read.
		wantIndex any
	}{
		{"defect, unless over merge()", rules, setOp(chplan.VectorSetUnless, plain, mergeFilterScan()), 0, 0},
		{"defect, and over merge()", rules, setOp(chplan.VectorSetAnd, plain, mergeFilterScan()), 0, nil},
		{"defect, feature off, unless over merge()", featureOff, setOp(chplan.VectorSetUnless, plain, mergeFilterScan()), 0, 0},
		{"defect, unless below another node", rules, &chplan.Limit{Input: setOp(chplan.VectorSetUnless, plain, mergeFilterScan()), Count: 1}, 0, 0},
		{"defect, IN subquery over merge()", rules, in(plain, mergeFilterScan()), 0, nil},
		{"defect, IN subquery over merge() nested in a plain one", rules, in(plain, in(plain, mergeFilterScan())), 0, nil},
		{"defect, unless over merge() beside an IN subquery", rules, setOp(chplan.VectorSetUnless, in(plain, plain), mergeFilterScan()), 0, nil},
		{"defect, unless with merge() on the left alone", rules, setOp(chplan.VectorSetUnless, mergeFilterScan(), plain), 1, nil},
		{"defect, or over merge()", rules, setOp(chplan.VectorSetOr, mergeFilterScan(), mergeFilterScan()), 1, nil},
		{"defect, IN subquery over a plain table", rules, in(mergeFilterScan(), plain), 1, nil},
		{"defect, merge() read without a set", rules, mergeFilterScan(), 1, nil},
		{"no defect, unless over merge()", noDefect, setOp(chplan.VectorSetUnless, plain, mergeFilterScan()), 1, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.rules.apply(context.Background(), tc.plan)
			if got := settingValue(ctx, settingUseQueryConditionCache); got != tc.want {
				t.Errorf("%s = %v; want %v", settingUseQueryConditionCache, got, tc.want)
			}
			if got := settingValue(ctx, settingUseIndexForInWithSubqueries); got != tc.wantIndex {
				t.Errorf("%s = %v; want %v", settingUseIndexForInWithSubqueries, got, tc.wantIndex)
			}
		})
	}
}

// TestApplyShapeDefects_ProjectionFiltering pins the per-shape projection
// gate: ClickHouse#120286 switches the projection index off on a TraceId-keyed
// plan that negates a mixed conjunction and nowhere else; the 25.11 read loss
// switches it off on every TraceId-keyed plan and nowhere else; with neither
// defect nothing is stamped.
func TestApplyShapeDefects_ProjectionFiltering(t *testing.T) {
	negatedOnly := shapeDefectRules()
	readLoss := shapeDefectRules()
	readLoss.NegatedConjunctionProjectionDefect = false
	readLoss.TraceIDProjectionReadDefect = true
	noDefect := shapeDefectRules()
	noDefect.NegatedConjunctionProjectionDefect = false
	noTraceID := negatedOnly
	noTraceID.Traces.TraceIDColumn = ""
	negatedWithoutTraceKey := &chplan.Filter{
		Input:     &chplan.Scan{Table: "otel_traces"},
		Predicate: not(and(spanAttrEq("foo"), spanAttrEq("bar"))),
	}
	tests := []struct {
		name  string
		rules SettingsRules
		plan  chplan.Node
		want  any
	}{
		{"#120286, negated mixed conjunction", negatedOnly, traceIDNegatedConjunctionFilter(), 0},
		{"#120286, plain trace-id lookup", negatedOnly, traceIDEqualityFilter(), nil},
		{"#120286, negation without a trace-id key", negatedOnly, negatedWithoutTraceKey, nil},
		{"#120286, no trace-id column in the schema", noTraceID, traceIDNegatedConjunctionFilter(), nil},
		{"25.11 read loss, plain trace-id lookup", readLoss, traceIDEqualityFilter(), 0},
		{"25.11 read loss, negated mixed conjunction", readLoss, traceIDNegatedConjunctionFilter(), 0},
		{"25.11 read loss, not trace-id keyed", readLoss, negatedWithoutTraceKey, nil},
		{"no defect, negated mixed conjunction", noDefect, traceIDNegatedConjunctionFilter(), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.rules.apply(context.Background(), tc.plan)
			if got := settingValue(ctx, settingOptimizeUseProjectionFiltering); got != tc.want {
				t.Errorf("%s = %v; want %v", settingOptimizeUseProjectionFiltering, got, tc.want)
			}
		})
	}
}
