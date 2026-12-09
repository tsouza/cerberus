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
// return one each, and leave both operands unguarded.
//
// The right operand is counted in every trace it holds spans of. The left
// operand's spansets are counted only in traces where the right operand
// returns spans, since joinSpansets returns before counting when the right
// side is empty. Each count raises from the rows of both operands, so a trace
// fails when the search evaluates either side of it, as Tempo evaluates the
// whole trace.
func guardOneSpansetPerTrace(lhs, rhs spansetOperand, s schema.Traces) (chplan.Node, chplan.Node) {
	var raises []chplan.Expr
	if len(lhs.groupKeys) > 0 {
		inRight := &chplan.Filter{
			Input: unguardedRows(lhs.spans),
			Predicate: &chplan.InSubquery{
				Left: &chplan.ColumnRef{Name: s.TraceIDColumn},
				Subquery: &chplan.Project{
					Input:       unguardedRows(rhs.spans),
					Projections: []chplan.Projection{{Expr: &chplan.ColumnRef{Name: s.TraceIDColumn}}},
				},
			},
		}
		raises = append(raises, raiseOnMultipleSpansets(inRight, lhs.groupKeys, s))
	}
	if len(rhs.groupKeys) > 0 {
		raises = append(raises, raiseOnMultipleSpansets(unguardedRows(rhs.spans), rhs.groupKeys, s))
	}
	if len(raises) == 0 {
		return lhs.spans, rhs.spans
	}
	return guardRows(lhs.spans, raises, false), guardRows(rhs.spans, raises, true)
}

// guardRows returns rows filtered by every raise, cloned when clone so each
// operand owns its copy.
func guardRows(rows chplan.Node, raises []chplan.Expr, clone bool) chplan.Node {
	var predicate chplan.Expr
	for _, raise := range raises {
		if clone {
			raise = chplan.CloneExpr(raise)
		}
		if predicate == nil {
			predicate = raise
			continue
		}
		predicate = &chplan.Binary{Op: chplan.OpAnd, Left: predicate, Right: raise}
	}
	return &chplan.Filter{Input: rows, Predicate: predicate}
}

// unguardedRows returns a copy of rows without the guards a nested structural
// operator planted in them, for a count's cohort: the cohort reads its traces
// over the per-trace window, where a nested guard would raise for traces the
// search does not evaluate. The rows the search returns keep their guards.
func unguardedRows(rows chplan.Node) chplan.Node {
	return withoutSpansetGuards(chplan.CloneNode(rows))
}

func withoutSpansetGuards(n chplan.Node) chplan.Node {
	if f, ok := n.(*chplan.Filter); ok && isSpansetGuard(f.Predicate) {
		return withoutSpansetGuards(f.Input)
	}
	out, _ := chplan.RewriteChildren(n, func(c chplan.Node) (chplan.Node, bool) {
		return withoutSpansetGuards(c), true
	})
	return out
}

// isSpansetGuard reports whether predicate is a conjunction of
// raiseOnMultipleSpansets raises, which guardRows plants.
func isSpansetGuard(predicate chplan.Expr) bool {
	b, ok := predicate.(*chplan.Binary)
	if !ok {
		return false
	}
	if b.Op == chplan.OpAnd {
		return isSpansetGuard(b.Left) && isSpansetGuard(b.Right)
	}
	call, ok := b.Left.(*chplan.FuncCall)
	if b.Op != chplan.OpEq || !ok || call.Fn != chplan.FnThrowIf || len(call.Args) != 2 {
		return false
	}
	msg, ok := call.Args[1].(*chplan.InlineString)
	return ok && msg.V == SpansetOperationMultipleMessage
}

// raiseOnMultipleSpansets returns the predicate `throwIf(TraceId IN
// <traces>, SpansetOperationMultipleMessage) = 0` over the rows it filters,
// where <traces> are the traces whose counted spans hold more than one
// distinct combination of keys: more than one spanset. The rows that raise
// are the operands' own rows inside the statement window — a partner
// operand reads the widened window, and its raise fires only for its rows
// inside the statement window (chplan.WindowTraceEvaluation) — so only a
// trace the search evaluates can fail; the count reads the whole trace (its
// cohort subquery takes the per-trace window), as Tempo's joinSpansets counts
// the spansets of each trace it evaluates.
//
// Each key is counted as the pair (isNotNull(key), assumeNotNull(key)), never
// NULL: ClickHouse's uniqExact skips a row whose argument is NULL, and its
// injective-function rewrite strips a wrapping tuple(), so a NULL-keyed span
// would vanish from the count instead of forming the separate spanset Tempo
// keeps for it.
func raiseOnMultipleSpansets(counted chplan.Node, keys []chplan.Expr, s schema.Traces) chplan.Expr {
	counts := make([]chplan.Expr, 0, len(keys)*2)
	for _, key := range keys {
		counts = append(
			counts,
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
	return &chplan.Binary{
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
	}
}
