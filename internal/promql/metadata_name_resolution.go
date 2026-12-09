package promql

import (
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// resolvedNameMatchers splits the regex `__name__` matchers (`=~` and `!~`)
// out of matchers when ctx enumerates metadata, and returns the predicate
// that stands in for them on a scan of tables: the stored metric names
// they accept, as membership in a set ClickHouse resolves first —
//
//	MetricName IN (
//	    SELECT MetricName FROM <t1> WHERE indexHint(<window>)
//	    GROUP BY MetricName HAVING <the regex matchers over wireName>
//	    UNION ALL …)
//
// wireName renders the metric name the arm's rows carry on the wire from
// the stored MetricName: the column itself for a gauge or sum row, the
// companion spelling (`concat(MetricName, '_count')`) for a
// classic-histogram arm. Each regex matcher keeps the predicate
// [metricNamePredicateOn] gives it, so the set holds exactly the stored
// names whose rows the matchers accept, and a row's name is in it exactly
// when the matchers accept the row.
//
// The set is the reason: the MetricName primary key prunes the scan to
// the rows of the names in it, where the matchers themselves are
// evaluated row by row and prune nothing. The set's own read groups by
// MetricName alone, which ClickHouse serves from the proj_metric_metadata
// (or proj_series) aggregating projection, one row per name and part.
// indexHint keeps that read to the parts the window can reach without
// filtering a row, so the projection still serves it; a part without the
// projection is read for MetricName alone, within the window's parts.
//
// Outside a metadata lowering, or when matchers hold no regex `__name__`
// matcher, matchers come back unchanged with a nil predicate.
func resolvedNameMatchers(
	matchers []*labels.Matcher, tables []string, wireName func() chplan.Expr, s schema.Metrics, ctx lowerCtx,
) (rest []*labels.Matcher, membership chplan.Expr) {
	if !ctx.metadataFullRange {
		return matchers, nil
	}
	var regex []*labels.Matcher
	for _, m := range matchers {
		if m.Name == model.MetricNameLabel && (m.Type == labels.MatchRegexp || m.Type == labels.MatchNotRegexp) {
			regex = append(regex, m)
		} else {
			rest = append(rest, m)
		}
	}
	if len(regex) == 0 {
		return matchers, nil
	}
	// Each arm gets its own predicate tree: plans are rewritten in place,
	// so arms must not share nodes.
	accepted := func() chplan.Expr {
		var pred chplan.Expr
		for _, m := range regex {
			pred = andExpr(pred, metricNamePredicateOn(m, s, wireName))
		}
		return pred
	}
	arms := make([]chplan.Node, 0, len(tables))
	for _, t := range tables {
		var input chplan.Node = &chplan.Scan{Roles: metricScanRoles(s, t), Table: t}
		if hint := metadataWindowPredicate(nil, ctx.start, ctx.end, s); hint != nil {
			input = &chplan.Filter{
				Input:     input,
				Predicate: &chplan.FuncCall{Fn: chplan.FnIndexHint, Args: []chplan.Expr{hint}},
			}
		}
		arms = append(arms, &chplan.Aggregate{
			Roles:          metricRoles(s),
			Input:          input,
			GroupBy:        []chplan.Expr{&chplan.ColumnRef{Name: s.MetricNameColumn}},
			GroupByAliases: []string{s.MetricNameColumn},
			Having:         accepted(),
		})
	}
	names := arms[0]
	if len(arms) > 1 {
		names = &chplan.UnionAll{Inputs: arms}
	}
	return rest, &chplan.InSubquery{
		Left:     &chplan.ColumnRef{Name: s.MetricNameColumn},
		Subquery: names,
	}
}

// storedMetricName is the wireName of an arm whose rows carry their stored
// MetricName on the wire.
func storedMetricName(s schema.Metrics) func() chplan.Expr {
	return func() chplan.Expr { return &chplan.ColumnRef{Name: s.MetricNameColumn} }
}
