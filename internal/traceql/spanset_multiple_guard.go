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
// side is empty.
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

// oneSpansetPerTrace returns spans, failing the query with
// SpansetOperationMultipleMessage when one of them belongs to a trace whose
// counted spans hold more than one distinct combination of keys: more than
// one spanset.
//
// The rows that raise are spans themselves, so a trace raises only when the
// operand returns spans of it inside the request window — a trace the search
// evaluates — while the per-trace count reads the whole trace (the cohort
// subquery takes the per-trace window), as Tempo's joinSpansets counts the
// spansets of each trace it evaluates.
//
// Each key is counted as the pair (isNotNull(key), assumeNotNull(key)), never
// NULL: ClickHouse's uniqExact skips a row whose argument is NULL, and its
// injective-function rewrite strips a wrapping tuple(), so a NULL-keyed span
// would vanish from the count instead of forming the separate spanset Tempo
// keeps for it.
func oneSpansetPerTrace(spans, counted chplan.Node, keys []chplan.Expr, s schema.Traces) chplan.Node {
	counts := make([]chplan.Expr, 0, len(keys)*2)
	for _, key := range keys {
		counts = append(counts,
			&chplan.FuncCall{Fn: chplan.FnIsNotNull, Args: []chplan.Expr{chplan.CloneExpr(key)}},
			&chplan.FuncCall{Fn: chplan.FnAssumeNotNull, Args: []chplan.Expr{chplan.CloneExpr(key)}},
		)
	}
	multiple := &chplan.Filter{
		Input: &chplan.Aggregate{
			Input:          counted,
			GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: s.TraceIDColumn}},
			GroupByAliases: []string{aggTraceIDAlias},
			AggFuncs: []chplan.AggFunc{{
				Fn:    chplan.FnUniqExact,
				Args:  []chplan.Expr{&chplan.FuncCall{Fn: chplan.FnTuple, Args: counts}},
				Alias: spansetCountAlias,
			}},
		},
		Predicate: &chplan.Binary{Op: chplan.OpGt, Left: &chplan.ColumnRef{Name: spansetCountAlias}, Right: &chplan.LitInt{V: 1}},
	}
	return &chplan.Filter{
		Input: spans,
		Predicate: &chplan.Binary{
			Op: chplan.OpEq,
			Left: &chplan.FuncCall{
				Fn: chplan.FnThrowIf,
				Args: []chplan.Expr{
					&chplan.InSubquery{
						Left:     &chplan.ColumnRef{Name: s.TraceIDColumn},
						Subquery: &chplan.Project{Input: multiple, Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: aggTraceIDAlias}}}},
					},
					&chplan.InlineString{V: SpansetOperationMultipleMessage},
				},
			},
			Right: &chplan.LitInt{V: 0},
		},
	}
}
