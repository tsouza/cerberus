package logql

import (
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// lowerLiteral handles LogQL's `LiteralExpr` — a bare numeric literal
// like `5`, `3.14`, or `-2.5` used as the leg of a binary expression
// (`5 * count_over_time({...}[5m])`) or as a standalone metric query
// (Grafana's `1+1` datasource health probe folds to a single
// LiteralExpr by Loki's parser-time `reduceBinOp`).
//
// A literal reaches the lowering pass only through one of those paths;
// `vector(N)` is a separate expression, lowered by [lowerVector].
// Mirror the PromQL `synthesizedScalarVector` shape: a Project over
// `chplan.OneRow` materialising a 1-row synthetic vector whose
// `Value` is the literal and whose stream-identity (ResourceAttributes)
// is the empty map. Lang.ProjectSamples re-shapes this into the canonical
// chclient.Sample contract on the engine side.
//
// The synthesised row carries no MetricName / TimeUnix columns — the
// LogQL pipeline only ever consumes ResourceAttributes + Value out of
// the inner plan, and Lang.ProjectSamples synthesises the wire-wrap
// MetricName + TimeUnix from `now64(9)` rather than from the row.
//
// Loki's parser stashes any "unparseable float" failure inside
// LiteralExpr's unexported `err` field; the public `Value()` accessor
// surfaces it, so we use that as the canonical readiness check
// instead of touching `Val` directly.
func lowerLiteral(e *syntax.LiteralExpr, s schema.Logs) (chplan.Node, error) {
	v, err := e.Value()
	if err != nil {
		return nil, err
	}
	return syntheticLogScalar(&chplan.LitFloat{V: v}, s), nil
}

// lowerVector handles LogQL's `VectorExpr` — `vector(5)` and friends.
// Loki's parser only accepts a scalar float literal in this position
// (`VectorExpr.Val float64`).
//
// Loki evaluates `vector(N)` at every step of a range query: the answer
// is one `{}` series carrying N at each step, and as an operand of a
// binary or set operation it matches step by step. In range mode the
// lowering is therefore [syntheticLogStepVector], one Sample-shaped row
// per request step. An instant query has a single evaluation, so it keeps
// the 1-row synthetic vector [lowerLiteral] builds.
//
// The bare `*chplan.LitFloat` value flows through unchanged — the
// central `Builder.Expr` LitFloat path wraps every emitted LitFloat
// in `toFloat64(?)` so the Float64 wire-shape pin happens at the SQL
// layer (clickhouse-go/v2 otherwise renders `float64(1.0)` as the
// bare SQL literal `1`, CH narrows to UInt8, downstream
// `UInt8 OP UInt8` promotes to UInt16, and the
// `chclient.Sample.Value` (`*float64`) Scan fails with
// `converting UInt16 to *float64 is unsupported`).
func lowerVector(e *syntax.VectorExpr, s schema.Logs, lc lowerCtx) (chplan.Node, error) {
	v, err := e.Value()
	if err != nil {
		return nil, err
	}
	if lc.rangeMode() {
		return syntheticLogStepVector(&chplan.LitFloat{V: v}, lc), nil
	}
	return syntheticLogScalar(&chplan.LitFloat{V: v}, s), nil
}

// syntheticLogScalar builds a Project-over-OneRow that materialises a
// single LogQL metric-shape row with empty ResourceAttributes and the
// supplied Value. Used by [lowerLiteral] and the instant [lowerVector] —
// both are LogQL constructs that produce one labelled-empty sample per
// evaluation, mirroring PromQL's `time()` / `vector(scalar)` plan
// shape but emitting only the LogQL-shape (ResourceAttributes, Value)
// the rest of the LogQL pipeline consumes.
//
// Lang.ProjectSamples wraps the engine output with synthetic
// MetricName + TimeUnix, so the inner plan only carries the columns
// the LogQL surface uses.
func syntheticLogScalar(valueExpr chplan.Expr, s schema.Logs) chplan.Node {
	return &chplan.Project{
		Roles: logRoles(s),
		Input: &chplan.OneRow{},
		Projections: []chplan.Projection{
			{Expr: emptyAttrsMap(), Alias: s.ResourceAttributesColumn},
			{Expr: valueExpr, Alias: rangeAggSynthValueColumn},
		},
	}
}

// syntheticLogStepVector builds the range-mode counterpart of
// [syntheticLogScalar]: a Project over a [chplan.StepGrid] that emits one
// `{}` sample per request step carrying valueExpr, already in the
// canonical Sample shape (MetricName, Attributes, TimeUnix, Value), so
// every consumer — [Lang.ProjectSamples], the vector-join and set-op leg
// shaping, the vector-aggregation bucket — reads the step from TimeUnix.
// Mirrors PromQL's range-mode `vector(scalar)` (syntheticScalarVector).
func syntheticLogStepVector(valueExpr chplan.Expr, lc lowerCtx) chplan.Node {
	return &chplan.Project{
		Roles: logSampleRoles(),
		Input: &chplan.StepGrid{Start: lc.Start.UTC(), End: lc.End.UTC(), Step: lc.Step},
		Projections: []chplan.Projection{
			{Expr: &chplan.LitString{V: ""}, Alias: sampleMetricNameCol},
			{Expr: emptyAttrsMap(), Alias: sampleAttributesCol},
			{Expr: &chplan.ColumnRef{Name: chplan.RangeWindowAnchorColumn}, Alias: sampleTimeUnixCol},
			{Expr: valueExpr, Alias: sampleValueCol},
		},
	}
}
