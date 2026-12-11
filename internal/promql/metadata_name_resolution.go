package promql

import (
	"slices"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// resolvedNameMatchers splits the regex `__name__` matchers (`=~` and `!~`)
// out of matchers, and returns the predicate that stands in for them on a
// scan of tables whose rows lie in window: the stored metric names they
// accept, as membership in a set ClickHouse resolves first —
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
// indexHint keeps that read to the parts window can reach without
// filtering a row, so the projection still serves it; a part without the
// projection is read for MetricName alone, within the window's parts. The
// set may hold a name with no row in the scan's own window — the scan's
// time predicate still drops its rows — but never misses one with a row
// there, as window covers every instant the scan reads.
//
// When window is nil — the lowering cannot bound the instants the scan
// reads ([nameResolutionWindow]) — or when matchers hold no regex
// `__name__` matcher, matchers come back unchanged with a nil predicate.
// tables are the tables the scan reads, never one known not to exist
// ([lowerCtx.scanTables]), so the resolution reads none either.
func resolvedNameMatchers(
	matchers []*labels.Matcher, tables []string, wireName func() chplan.Expr, s schema.Metrics, window *readWindow,
) (rest []*labels.Matcher, membership chplan.Expr) {
	if window == nil {
		return matchers, nil
	}
	var regex []*labels.Matcher
	for _, m := range matchers {
		if isRegexNameMatcher(m) {
			regex = append(regex, m)
		} else {
			rest = append(rest, m)
		}
	}
	if len(regex) == 0 {
		return matchers, nil
	}
	return rest, nameResolution(tables, func() chplan.Expr {
		var pred chplan.Expr
		for _, m := range regex {
			pred = andExpr(pred, metricNamePredicateOn(m, s, wireName))
		}
		return pred
	}, s, *window)
}

// nameResolution returns `MetricName IN (<names>)`, the stored names of
// tables in the parts window reaches for which accepted holds — the set
// [resolvedNameMatchers] documents. accepted mints a fresh predicate tree
// per call: plans are rewritten in place, so arms must not share nodes.
func nameResolution(tables []string, accepted func() chplan.Expr, s schema.Metrics, window readWindow) chplan.Expr {
	arms := make([]chplan.Node, 0, len(tables))
	for _, t := range tables {
		var input chplan.Node = &chplan.Scan{Roles: metricScanRoles(s, t), Table: t}
		if hint := metadataWindowPredicate(nil, window.start, window.end, s); hint != nil {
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
	return &chplan.InSubquery{
		Left:     &chplan.ColumnRef{Name: s.MetricNameColumn},
		Subquery: names,
	}
}

// HistogramBaseNameFilter returns the predicate over the stored MetricName
// of a classic-histogram row that keeps the rows of every name the
// metadata matcher fan-out classifies against the histogram bases in a
// window [start, end]; nil when the classification reads every name.
//
// The fan-out classifies two kinds of match[] selector by the wire
// spelling of the stored names ([format.WireMetricName]):
//
//   - bases are bare names pinned by a `__name__` equality, each asking
//     whether it is a histogram base. A stored name's wire spelling is that
//     name only when the name is a Prometheus-grammar spelling whose
//     equality candidates hold the stored name, or the stored name itself,
//     so the equality's own predicate ([metricNamePredicate]) holds every
//     such stored name. An equality on a value holding U+FFFD reads as the
//     regex accepting that value ([matchReplacementCharNames]), resolved
//     first ([nameResolution]).
//   - unpinned holds the `__name__` matchers of each selector with no
//     equality, asking which bases have a synthetic companion name every
//     matcher accepts. The stored names its positive regex matchers accept
//     under some companion suffix, resolved first, hold every such base, and
//     the fan-out then applies every matcher to the wire spellings exactly.
//     A selector with no positive regex matcher accepts nearly every name,
//     and its classification reads them all.
func HistogramBaseNameFilter(bases []string, unpinned [][]*labels.Matcher, s schema.Metrics, start, end time.Time) chplan.Expr {
	if s.HistogramTable == "" {
		return nil
	}
	tables := []string{s.HistogramTable}
	window := readWindow{start: start, end: end}
	var filter chplan.Expr
	for _, base := range bases {
		filter = foldPredicate(filter, chplan.OpOr, MetricNameEqualityFilter(base, tables, s, start, end))
	}
	suffixes := histogramSyntheticSuffixes(s)
	for _, names := range unpinned {
		var positive []*labels.Matcher
		for _, m := range names {
			if m.Type == labels.MatchRegexp {
				positive = append(positive, m)
			}
		}
		if len(positive) == 0 {
			return nil
		}
		filter = foldPredicate(filter, chplan.OpOr, nameResolution(tables, func() chplan.Expr {
			var anySuffix chplan.Expr
			for _, suffix := range suffixes {
				var all chplan.Expr
				for _, m := range positive {
					all = andExpr(all, metricNamePredicateOn(m, s, syntheticMetricName(s, suffix)))
				}
				anySuffix = foldPredicate(anySuffix, chplan.OpOr, all)
			}
			return anySuffix
		}, s, window))
	}
	return filter
}

// MetricNameEqualityFilter returns the predicate a `__name__` equality on
// name tests the stored MetricName of a row of tables by
// ([metricNamePredicate]), which holds for name itself and for every
// stored name the wire spells name ([format.WireMetricName]). An equality
// on a name holding U+FFFD reads as the regex accepting that name alone
// ([matchReplacementCharNames]), resolved first over the stored names of
// tables in the parts the window [start, end] reaches ([nameResolution]);
// a zero bound leaves that side of the window open.
func MetricNameEqualityFilter(name string, tables []string, s schema.Metrics, start, end time.Time) chplan.Expr {
	eq := &labels.Matcher{Type: labels.MatchEqual, Name: model.MetricNameLabel, Value: name}
	if re, ok := replacementCharNameRegex(eq); ok {
		return nameResolution(tables, func() chplan.Expr { return metricNamePredicate(re, s) }, s, readWindow{start: start, end: end})
	}
	return metricNamePredicate(eq, s)
}

// readWindow is a span of stored instants, each bound inclusive; a zero
// bound leaves that side open.
type readWindow struct {
	start, end time.Time
}

// nameResolutionWindow returns the instants a name resolution for the
// scans of selector v must cover: the metadata request's own [start, end]
// window, or, for a query, the span holding every sample the lowering of
// v reads, which the domain fit recorded from the read Prometheus bounds
// the selector with ([domainFit.selectorReadSpan]). It returns nil when v
// holds no regex `__name__` matcher, and when the
// lowering has no such span — an evaluation with no instant, a selector
// read in a shifted frame or region, or one whose read Prometheus bounds
// with wrapped sums — and the selector's regex
// `__name__` matchers are then tested row by row.
func nameResolutionWindow(v *parser.VectorSelector, ctx lowerCtx) *readWindow {
	if !slices.ContainsFunc(v.LabelMatchers, isRegexNameMatcher) {
		// Nothing to resolve: the selector's matchers test no metric name
		// by regex.
		return nil
	}
	if ctx.metadataFullRange {
		return &readWindow{start: ctx.start, end: ctx.end}
	}
	if ctx.shiftMillis != 0 {
		// A shifted region reads storage at instants other than the ones
		// the fit spanned.
		return nil
	}
	lo, hi, ok := ctx.domain.selectorReadSpan(v)
	if !ok {
		return nil
	}
	return &readWindow{start: lo, end: hi}
}

// isRegexNameMatcher reports whether m is a regex `__name__` matcher
// (`=~` or `!~`), the matchers a name resolution stands in for.
func isRegexNameMatcher(m *labels.Matcher) bool {
	return m.Name == model.MetricNameLabel && (m.Type == labels.MatchRegexp || m.Type == labels.MatchNotRegexp)
}

// storedMetricName is the wireName of an arm whose rows carry their stored
// MetricName on the wire.
func storedMetricName(s schema.Metrics) func() chplan.Expr {
	return func() chplan.Expr { return &chplan.ColumnRef{Name: s.MetricNameColumn} }
}
