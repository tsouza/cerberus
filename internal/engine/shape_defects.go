package engine

import (
	"context"
	"slices"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
)

// shapeDefectFacts are the plan facts the shape-defect gates read, all taken
// off granule-filter predicates (granuleFilterPredicate): the WHERE /
// PREWHERE text ClickHouse's condition cache keys on and its projection index
// analyses. ClickHouse writes a projection a filter reads into the filter
// when it merges the two, so the parse counts there too. Any other expression
// outside a filter (a projection it does not read, an aggregate's argument)
// is never a granule filter, so it carries neither.
type shapeDefectFacts struct {
	// filterStringToFloat: a granule filter, or a projection below it whose
	// value it reads, parses a String to a float (filterParsesStringToFloat,
	// readBelow).
	filterStringToFloat bool
	// negatedMixedConjunction: a granule filter negates a conjunction
	// reading a column other than the trace-id column
	// (negatesMixedConjunction).
	negatedMixedConjunction bool
	// innerJoinOverMergeRead: an INNER JOIN of the plan has a side that
	// reads through merge() (innerJoinOverMergeRead), the read whose granule
	// verdict a join runtime filter writes into the condition cache on the
	// builds chopt.ShapeDefectJoinRuntimeFilterConditionCache holds.
	innerJoinOverMergeRead bool
	// setSubqueryOverMergeRead: an IN of the plan has a subquery that reads
	// through merge() (setSubqueryOverMergeRead), the read whose index
	// verdict the condition cache keeps under the wrong predicate on the
	// builds chopt.ShapeDefectSetSubqueryConditionCache holds.
	setSubqueryOverMergeRead bool
	// pruningSet: a set of the plan can select the granules of the read it
	// filters (pruningSet).
	pruningSet bool
}

// granuleFilterPredicate returns the WHERE predicate n carries, if any: a
// Filter's, and a TraceLookupFilter's. A TraceLookupFilter's WHERE sits above
// the LEFT JOIN of its lookups, but ClickHouse can push each conjunct that
// reads only the joined input's columns down through the join into that
// input's MergeTree read, where the condition cache and the projection index
// see it the way they see a Filter's.
func granuleFilterPredicate(n chplan.Node) (chplan.Expr, bool) {
	switch v := n.(type) {
	case *chplan.Filter:
		return v.Predicate, true
	case *chplan.TraceLookupFilter:
		// A node that only exposes its lookups carries no WHERE.
		return v.Predicate, v.Predicate != nil
	}
	return nil, false
}

// inspectShapeDefectFacts walks every node of plan, embedded subquery plans
// included, for the shape-defect facts: its granule-filter predicates, its
// INNER JOINs and its set subqueries.
func inspectShapeDefectFacts(plan chplan.Node, traceIDColumn string) shapeDefectFacts {
	var d shapeDefectFacts
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
		if !d.innerJoinOverMergeRead && innerJoinOverMergeRead(n) {
			d.innerJoinOverMergeRead = true
		}
		if !d.setSubqueryOverMergeRead && setSubqueryOverMergeRead(n) {
			d.setSubqueryOverMergeRead = true
		}
		if !d.pruningSet && pruningSet(n) {
			d.pruningSet = true
		}
		pred, ok := granuleFilterPredicate(n)
		if !ok {
			return true
		}
		if !d.filterStringToFloat {
			d.filterStringToFloat = filterParsesStringToFloat(pred) || slices.ContainsFunc(readBelow(n, pred), filterParsesStringToFloat)
		}
		if traceIDColumn != "" && !d.negatedMixedConjunction && negatesMixedConjunction(pred, traceIDColumn) {
			d.negatedMixedConjunction = true
		}
		return true
	})
	return d
}

// readBelow returns the values the projections between filter and the first
// node below it that is neither a Project nor a Filter define for pred: those
// pred reads, directly or through another of them.
func readBelow(filter chplan.Node, pred chplan.Expr) []chplan.Expr {
	f, ok := filter.(*chplan.Filter)
	if !ok {
		return nil
	}
	read := map[string]bool{}
	reads := func(e chplan.Expr) {
		chplan.InspectExpr(e, func(sub chplan.Expr) bool {
			if ref, ok := sub.(*chplan.ColumnRef); ok {
				read[ref.Name] = true
			}
			return true
		})
	}
	reads(pred)
	var values []chplan.Expr
	for n := f.Input; ; {
		switch v := n.(type) {
		case *chplan.Filter:
			n = v.Input
		case *chplan.Project:
			for _, p := range v.Projections {
				if p.Alias != "" && read[p.Alias] {
					values = append(values, p.Expr)
					reads(p.Expr)
				}
			}
			n = v.Input
		default:
			return values
		}
	}
}

// innerJoinOverMergeRead reports whether n renders an INNER JOIN with a side
// that reads through merge() (a chplan.Scan with UnionTables): a vector-vector
// binary operation, or an info() join that drops unmatched series. Either
// side counts, since ClickHouse may swap the two to build the smaller one.
// The other joins cerberus emits over metrics — a counter window's prefix
// join, a set operator — are LEFT or CROSS joins, which run no join runtime
// filter, and the trace joins read plain tables.
func innerJoinOverMergeRead(n chplan.Node) bool {
	switch v := n.(type) {
	case *chplan.VectorJoin, *chplan.HistogramFloatVectorJoin, *chplan.HistogramVectorJoin, *chplan.MixedVectorJoin:
	case *chplan.InfoJoin:
		if !v.DropUnmatched {
			return false
		}
	default:
		return false
	}
	return slices.ContainsFunc(n.Children(), readsThroughMerge)
}

// setSubqueryOverMergeRead reports whether n renders an IN or NOT IN whose
// subquery reads through merge(): the right operand of an `and` or `unless`
// vector set operator, which is rendered as the set of its match keys, or a
// chplan.InSubquery in any expression of n. An `or` (chplan.VectorSetOp) and
// an `and` flattened into a chplan.NaryVectorSetOp mark their sides in one
// pass and build no set. The IN of a range-mode absent_over_time filters a
// synthetic step grid, which has neither an index nor a PREWHERE to build its
// set early, and the sets the trace emitters build read plain tables.
func setSubqueryOverMergeRead(n chplan.Node) bool {
	if s, ok := n.(*chplan.VectorSetOp); ok && s.Op != chplan.VectorSetOr && readsThroughMerge(s.Right) {
		return true
	}
	return anyInSubquery(n, func(in *chplan.InSubquery) bool { return readsThroughMerge(in.Subquery) })
}

// pruningSet reports whether n renders an IN, whose set a read can prune by:
// any chplan.InSubquery, and the set of an `and`. The NOT IN of an `unless`
// excludes the match keys of the other operand, which no index of the metrics
// tables holds.
func pruningSet(n chplan.Node) bool {
	if s, ok := n.(*chplan.VectorSetOp); ok && s.Op == chplan.VectorSetAnd {
		return true
	}
	return anyInSubquery(n, func(*chplan.InSubquery) bool { return true })
}

// anyInSubquery reports whether any chplan.InSubquery in n's own expressions
// satisfies want.
func anyInSubquery(n chplan.Node, want func(*chplan.InSubquery) bool) bool {
	found := false
	chplan.InspectNodeExprs(n, func(e chplan.Expr) {
		chplan.InspectExpr(e, func(sub chplan.Expr) bool {
			if in, ok := sub.(*chplan.InSubquery); ok && !found && want(in) {
				found = true
			}
			return !found
		})
	})
	return found
}

// readsThroughMerge reports whether any read of plan, embedded subquery plans
// included, goes through merge(): a chplan.Scan with UnionTables.
func readsThroughMerge(plan chplan.Node) bool {
	found := false
	chplan.WalkDeep(plan, func(n chplan.Node) bool {
		if scan, ok := n.(*chplan.Scan); ok && len(scan.UnionTables) > 0 {
			found = true
		}
		return !found
	})
	return found
}

// anyShapeDefect reports whether any shape defect is in force, so a fleet
// without one never pays for the walk.
func (r SettingsRules) anyShapeDefect() bool {
	return r.ConversionConditionCacheDefect || r.JoinRuntimeFilterConditionCacheDefect ||
		r.SetSubqueryConditionCacheDefect || r.NegatedConjunctionProjectionDefect || r.TraceIDProjectionReadDefect
}

// shapeDefectFactsOf returns the shape-defect facts of f's plan, or none when
// no defect is in force.
func (r SettingsRules) shapeDefectFactsOf(f planShapeFacts) shapeDefectFacts {
	if !r.anyShapeDefect() {
		return shapeDefectFacts{}
	}
	return inspectShapeDefectFacts(f.plan, r.Traces.TraceIDColumn)
}

// conditionCacheUnsafe reports whether the condition cache would share or
// write a wrong granule verdict for the plan d was read from: the fleet
// carries ClickHouse#119168 and a granule filter of the plan parses a String
// to a float, the fleet carries the join runtime-filter defect and an INNER
// JOIN of the plan reads through merge(), or the fleet carries the set-subquery
// defect and the subquery of an IN of the plan does.
func (r SettingsRules) conditionCacheUnsafe(d shapeDefectFacts) bool {
	conversion := r.ConversionConditionCacheDefect && d.filterStringToFloat
	joinRuntimeFilter := r.JoinRuntimeFilterConditionCacheDefect && d.innerJoinOverMergeRead
	setSubquery := r.SetSubqueryConditionCacheDefect && d.setSubqueryOverMergeRead
	return conversion || joinRuntimeFilter || setSubquery
}

// projectionFilteringUnsafe reports whether the projection index would drop
// rows f's plan keeps: the plan is TraceId-keyed (the only reads cerberus
// sends through proj_trace_id) and either the fleet carries the 25.11 line's
// projection-index read loss, which every such read triggers, or it carries
// ClickHouse#120286 and a Filter negates a conjunction reading another
// column.
func (r SettingsRules) projectionFilteringUnsafe(f planShapeFacts, d shapeDefectFacts) bool {
	if !r.eligibleForTraceIDBitmapFilter(f) {
		return false
	}
	return r.TraceIDProjectionReadDefect || (r.NegatedConjunctionProjectionDefect && d.negatedMixedConjunction)
}

// applyShapeDefects switches the defective mechanism off on a query of a
// shape a fleet shape defect returns wrong rows for — see the
// ConversionConditionCacheDefect field group. cacheUnsafe is
// conditionCacheUnsafe(d), computed once by the caller, which also
// withholds the condition-cache rule's 1 on the same plan.
//
// The gate setting is stamped whatever the oldest node: a node too old to accept
// it predates the defect, rejects the query with UNKNOWN_SETTING (which
// chclient reports as a GateSettingUnsupportedError naming the upgrade), and
// never answers it wrong.
func (r SettingsRules) applyShapeDefects(ctx context.Context, f planShapeFacts, d shapeDefectFacts, cacheUnsafe bool) context.Context {
	if cacheUnsafe {
		ctx = chclient.WithQuerySetting(ctx, settingUseQueryConditionCache, 0)
	}
	if r.SetSubqueryConditionCacheDefect && d.setSubqueryOverMergeRead && !d.pruningSet {
		ctx = chclient.WithQuerySetting(ctx, settingUseIndexForInWithSubqueries, 0)
	}
	if r.projectionFilteringUnsafe(f, d) {
		ctx = chclient.WithQuerySetting(ctx, settingOptimizeUseProjectionFiltering, 0)
	}
	return ctx
}

// filterParsesStringToFloat reports whether pred calls toFloat64OrZero or
// toFloat64OrNull, the String-to-float parses cerberus emits: the LogQL
// numeric and bytes label filters (internal/logql/numbytes.go), the TraceQL
// numeric attribute coercion (internal/traceql/lower.go), and the PromQL
// classic-bucket `le` read (internal/promql/histogram_quantile_le.go). Their
// result depends on the session's precise_float_parsing, which is the
// conversion setting ClickHouse#119168 left out of the condition-cache key.
//
// Plain toFloat64 is not counted: every lowering that emits it passes a
// numeric operand (a sample value, a count, a tuple element of a numeric
// tuple, a duration), and a number-to-float cast reads no conversion setting.
func filterParsesStringToFloat(pred chplan.Expr) bool {
	found := false
	chplan.InspectExpr(pred, func(e chplan.Expr) bool {
		if fc, ok := e.(*chplan.FuncCall); ok && (fc.Fn == chplan.FnToFloat64OrZero || fc.Fn == chplan.FnToFloat64OrNull) {
			found = true
		}
		return !found
	})
	return found
}

// negatesMixedConjunction reports whether pred carries a not(...) over a
// subtree holding an AND that reads any column other than the bare trace-id
// column: the shape ClickHouse#120286's projection-index analysis weakens to
// a wrong prefilter. Its weakening replaces a conjunct the projection cannot
// compute by true; under the negation that turns `NOT (a AND b)` into a
// stricter `NOT a`, so a conjunction the projection CAN compute in full (one
// reading TraceId alone) and a negated disjunction are left untouched — the
// survey in docs/clickhouse-optimizations.background.md has both come back
// correct.
func negatesMixedConjunction(pred chplan.Expr, traceIDColumn string) bool {
	found := false
	chplan.InspectExpr(pred, func(e chplan.Expr) bool {
		if found {
			return false
		}
		not, ok := e.(*chplan.FuncCall)
		if !ok || not.Fn != chplan.FnNot {
			return true
		}
		for _, arg := range not.Args {
			chplan.InspectExpr(arg, func(sub chplan.Expr) bool {
				if b, ok := sub.(*chplan.Binary); ok && b.Op == chplan.OpAnd && !readsOnlyTraceID(b, traceIDColumn) {
					found = true
				}
				return !found
			})
		}
		return !found
	})
	return found
}

// readsOnlyTraceID reports whether every column e reads is the bare trace-id
// column. Any other column reference, and every expression that reads storage
// on its own (a map or JSON access, a nested-array test, a subquery, the
// LogQL line content, the structure-tab trace scope), counts as reading
// another column; literals and lambda parameters read none.
func readsOnlyTraceID(e chplan.Expr, traceIDColumn string) bool {
	only := true
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		switch v := sub.(type) {
		case *chplan.ColumnRef:
			if v.Name != traceIDColumn {
				only = false
			}
		case *chplan.FieldAccess, *chplan.MapAccess, *chplan.NestedArrayExists, *chplan.ScalarSubquery,
			*chplan.InSubquery, *chplan.LineContent, *chplan.BoundedTraceScope:
			only = false
		}
		return only
	})
	return only
}
