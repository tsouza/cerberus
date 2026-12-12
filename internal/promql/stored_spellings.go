package promql

import (
	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// stored_spellings.go keeps one Prometheus series one series when the
// storage holds it under several metric names. The wire spells a stored
// name in the Prometheus grammar ([format.WireMetricName]), so two stored
// spellings of one name (`sp.m` and `sp_m`) carrying one label set are one
// series to every client, as Prometheus holds them. A selector read as an
// instant vector — the latest sample of each series, at one instant or at
// every step — keys its series by that name ([seriesNameExpr]), so the
// latest-sample collapse picks the latest sample among the spellings. A
// range read keeps the stored name: it reads each spelling's samples
// apart.

// seriesNameExpr is the MetricName a selector projects for a read: for a
// latest-sample read, the series name — the value of the selector's
// `__name__` equality, which every stored spelling it selects is spelled
// as on the wire ([format.MetricNameEqualityCandidates]), or, for an
// unpinned selector, the wire spelling of the stored name ([wireNameExpr]);
// the stored name for a range read and a metadata read, and for an
// equality whose value one stored name alone is spelled as.
func seriesNameExpr(metricName string, ctx lowerCtx, s schema.Metrics) chplan.Expr {
	stored := &chplan.ColumnRef{Name: s.MetricNameColumn}
	switch {
	case ctx.inRangeVector || ctx.metadataFullRange:
		return stored
	case metricName == "":
		return wireNameExpr(stored)
	case len(format.MetricNameEqualityCandidates(metricName)) > 1:
		return &chplan.LitString{V: metricName}
	}
	return stored
}

// wireNameExpr is the wire spelling of the stored metric name name
// ([wireMetricNameExpr]), computed over it as a LowCardinality column: its
// regular expressions run over each block's dictionary of distinct names,
// not once per row.
func wireNameExpr(name chplan.Expr) chplan.Expr {
	return wireMetricNameExpr(&chplan.FuncCall{Fn: chplan.FnToLowCardinality, Args: []chplan.Expr{name}})
}

// seriesNamed is input, an unpinned selector's canonical Sample rows, with
// each row's MetricName the series name [seriesNameExpr] reads it by.
func seriesNamed(input chplan.Node, ctx lowerCtx, s schema.Metrics) chplan.Node {
	name := seriesNameExpr("", ctx, s)
	if ref, ok := name.(*chplan.ColumnRef); ok && ref.Name == s.MetricNameColumn {
		return input
	}
	return &chplan.Project{Roles: metricRoles(s), Input: input, Projections: []chplan.Projection{
		{Expr: name, Alias: s.MetricNameColumn},
		{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
		{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
		{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Alias: s.ValueColumn},
	}}
}
