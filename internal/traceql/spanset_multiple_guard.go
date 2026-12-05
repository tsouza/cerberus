// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// SpansetOperationMultipleMessage is the error reference Tempo's structural
// spanset operators return when an operand holds more than one spanset for
// a trace (errSpansetOperationMultiple, grafana/tempo
// pkg/traceql/ast_execute.go). The guard guardOneSpansetPerTrace plants
// raises it through ClickHouse's throwIf, and the /api/search handlers
// answer it as Tempo does.
const SpansetOperationMultipleMessage = "spanset operators are not supported for multiple spansets per trace. consider using coalesce()"

// spansetCountAlias names the per-trace spanset count the guard's cohort
// computes.
const spansetCountAlias = "SpansetCount"

// guardOneSpansetPerTrace returns the rows a structural operator (`>`, `>>`,
// `~`, their negations and union forms) joins, guarded as reference Tempo's
// SpansetOperation.joinSpansets guards them: for each trace whose right
// operand returns spans, the query fails with
// SpansetOperationMultipleMessage when either operand returns more than one
// spanset for that trace. An operand returns several spansets per trace when
// by() stages still split its spans (spansetOperand.groupKeys); a
// `by(...) | coalesce()` operand, a spanset filter and a spanset operation
// return one each, and are returned unguarded.
//
// The right operand is guarded in every trace it holds spans of. The left
// operand's spansets are counted only in traces where the right operand
// returns spans, since joinSpansets returns before counting when the right
// side is empty; restricting the left rows to those traces changes no
// answer, because a structural join only relates spans of one trace and
// matches nothing in a trace without right-side spans.
func guardOneSpansetPerTrace(lhs, rhs spansetOperand, s schema.Traces) (chplan.Node, chplan.Node) {
	left, right := lhs.spans, rhs.spans
	if len(lhs.groupKeys) > 0 {
		traceID := &chplan.ColumnRef{Name: s.TraceIDColumn}
		inRight := &chplan.Filter{
			Input: chplan.CloneNode(lhs.spans),
			Predicate: &chplan.InSubquery{
				Left: traceID,
				Subquery: &chplan.Project{
					Input:       chplan.CloneNode(rhs.spans),
					Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: s.TraceIDColumn}}},
				},
			},
		}
		left = oneSpansetPerTrace(left, inRight, lhs.groupKeys, s)
	}
	if len(rhs.groupKeys) > 0 {
		right = oneSpansetPerTrace(right, chplan.CloneNode(rhs.spans), rhs.groupKeys, s)
	}
	return left, right
}

// oneSpansetPerTrace returns spans restricted to the traces of counted, after
// a cohort that fails the query with SpansetOperationMultipleMessage when
// any trace of counted holds spans of more than one spanset: more than one
// distinct combination of keys. Each key sits in a one-element tuple
// (nullSafeKey), so the NULL-keyed spans count as one spanset, as Tempo keeps
// its nil group, rather than vanishing from uniqExact.
func oneSpansetPerTrace(spans, counted chplan.Node, keys []chplan.Expr, s schema.Traces) chplan.Node {
	cloned := make([]chplan.Expr, len(keys))
	for i, key := range keys {
		cloned[i] = chplan.CloneExpr(key)
	}
	cohort := &chplan.Filter{
		Input: &chplan.Aggregate{
			Input:          counted,
			GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: s.TraceIDColumn}},
			GroupByAliases: []string{aggTraceIDAlias},
			AggFuncs: []chplan.AggFunc{{
				Fn:    chplan.FnUniqExact,
				Args:  []chplan.Expr{nullSafeKey(spansetGroupKey(cloned))},
				Alias: spansetCountAlias,
			}},
		},
		Predicate: &chplan.Binary{
			Op: chplan.OpEq,
			Left: &chplan.FuncCall{
				Fn: chplan.FnThrowIf,
				Args: []chplan.Expr{
					&chplan.Binary{Op: chplan.OpGt, Left: &chplan.ColumnRef{Name: spansetCountAlias}, Right: &chplan.LitInt{V: 1}},
					&chplan.InlineString{V: SpansetOperationMultipleMessage},
				},
			},
			Right: &chplan.LitInt{V: 0},
		},
	}
	return &chplan.Filter{
		Input: spans,
		Predicate: &chplan.InSubquery{
			Left:     &chplan.ColumnRef{Name: s.TraceIDColumn},
			Subquery: &chplan.Project{Input: cohort, Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: aggTraceIDAlias}}}},
		},
	}
}
