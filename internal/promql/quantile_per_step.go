package promql

import (
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// A computed quantile phi — `quantile(time(), v)`, `quantile(scalar(x), v)`
// — is a per-step series in reference Prometheus: rangeEvalAgg evaluates the
// parameter at every step and quantiles each step's group at that step's
// level. ClickHouse's `quantile(<phi>)(Value)` aggregate takes its level as a
// parameter that must be one constant for the whole statement. A
// single-step lowering keeps that aggregate ([quantileConstantPhi]). Over
// several steps the aggregate collects each group's values instead, and the
// projection over the aggregate, whose rows carry their step's timestamp,
// evaluates phi and applies reference's quantile()
// (prometheus/promql/quantile.go).

// Lambda parameter names of the quantile projection. CH-safe bare
// identifiers (chplan.BareIdent's contract).
const (
	quantileSortParam   = "qs"
	quantileSortedParam = "qsorted"
	quantileRankParam   = "qrank"
	quantilePhiParam    = "qphi"
)

// quantilePhiComputed reports whether a's quantile phi is computed rather
// than a literal.
func quantilePhiComputed(a *parser.AggregateExpr) bool {
	_, literal := tryScalarLiteral(a.Param)
	return !literal
}

// quantileConstantPhi returns a computed phi bound once for the whole
// statement, and whether it can be ClickHouse's constant quantile
// parameter: the lowering has a single step and the phi reads no column.
// The phi is wrapped in a scalar subquery, which ClickHouse evaluates
// before analysis and substitutes as a constant, so a phi it could not
// fold in place (the lambda-built exact `%`) is constant too. Otherwise
// the caller takes the per-step quantile ([perStepQuantileAggFunc]).
func quantileConstantPhi(a *parser.AggregateExpr, s schema.Metrics, ctx lowerCtx) (chplan.Expr, bool, error) {
	if ctx.step > 0 {
		return nil, false, nil
	}
	// ClickHouse requires a parameterised aggregate's parameter to be a
	// CONSTANT expression, so the phi binds once per statement here.
	phi, err := lowerScalarArg(a.Param, s, ctx.withPinnedScalars())
	if err != nil {
		return nil, false, err
	}
	readsColumn := false
	chplan.InspectExpr(phi, func(e chplan.Expr) bool {
		if _, ok := e.(*chplan.ColumnRef); ok {
			readsColumn = true
		}
		return !readsColumn
	})
	if readsColumn {
		return nil, false, nil
	}
	return scalarSubqueryValue(&chplan.Project{
		Roles:       metricRoles(s),
		Input:       &chplan.OneRow{},
		Projections: []chplan.Projection{{Expr: phi, Alias: s.ValueColumn}},
	}), true, nil
}

// perStepQuantileAggFunc is the aggregate of a per-step quantile: the
// group's values, `groupArray(<value>)`, under alias.
func perStepQuantileAggFunc(value chplan.Expr, alias string) chplan.AggFunc {
	return chplan.AggFunc{Fn: chplan.FnGroupArray, Args: []chplan.Expr{value}, Alias: alias}
}

// perStepQuantileValueExpr applies reference Prometheus's quantile() at
// level phi to the values [perStepQuantileAggFunc] collected:
//
//	NaN phi → NaN; phi < 0 → -Inf; phi > 1 → +Inf; otherwise, over the
//	values sorted NaN-first, rank = phi * (n - 1), the value at floor(rank)
//	blended with the next by rank - floor(rank) — the lower value alone
//	when that weight is zero, so an infinite neighbour does not turn an
//	exact rank into NaN.
func perStepQuantileValueExpr(values, phi chplan.Expr) chplan.Expr {
	// Reference sorts with vectorByValueHeap.Less, which orders a NaN
	// before every number; ClickHouse's arraySort puts NaN last, so the
	// NaNs are moved ahead of the sorted numbers.
	sv := bare(quantileSortParam)
	nan := isNaNExpr(sv)
	sorted := call(chplan.FnArrayConcat,
		call(chplan.FnArrayFilter, lambda(nan, quantileSortParam), values),
		call(chplan.FnArraySort, call(chplan.FnArrayFilter,
			lambda(&chplan.Binary{Op: chplan.OpEq, Left: nan, Right: &chplan.LitInt{V: 0}}, quantileSortParam),
			values)))

	v, rank := bare(quantileSortedParam), bare(quantileRankParam)
	lastIndex := subExpr(toFloat64Expr(call(chplan.FnLength, v)), &chplan.LitInt{V: 1})
	lower := call(chplan.FnFloor, rank)
	upper := call(chplan.FnLeast, lastIndex, addExpr(lower, &chplan.LitInt{V: 1}))
	weight := subExpr(rank, lower)
	blend := addExpr(
		mulExpr(rungAt(v, lower), subExpr(&chplan.LitInt{V: 1}, weight)),
		mulExpr(rungAt(v, upper), weight),
	)
	interpolated := call(chplan.FnIf,
		&chplan.Binary{Op: chplan.OpEq, Left: weight, Right: &chplan.LitFloat{V: 0}},
		rungAt(v, lower),
		blend)
	// phi is bound once: a per-step scalar() is a lookup per reference.
	q := bare(quantilePhiParam)
	return bindOnce(quantilePhiParam, phi, outOfRangePhiGuardExpr(q,
		bindOnce(quantileSortedParam, sorted, bindOnce(quantileRankParam, mulExpr(q, lastIndex), interpolated))))
}
