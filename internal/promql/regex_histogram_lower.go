package promql

import (
	"slices"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// hasUnpinnedMetricNameMatcher identifies selectors whose visible metric
// name is not pinned to a literal — a regex matcher, a negated matcher, or
// no `__name__` matcher at all. All three shapes need the histogram arms
// below because classic histogram rows store the bare base name while
// Prometheus exposes only synthetic `_bucket`, `_count`, and `_sum` names;
// "no `__name__` matcher at all" is strictly less pinned than a regex one
// and must take the same fan-out, not the narrower TablesForUnknownName
// path a literal absence would otherwise fall through to. Delegates to
// wireArms's WireNamePinned split (#1756) rather than re-deriving the
// pinned/unpinned line: a selector is unpinned exactly when it carries no
// WireArmWireNamePinned matcher.
func hasUnpinnedMetricNameMatcher(matchers []*labels.Matcher) bool {
	return len(wireArms(matchers).WireNamePinned()) == 0
}

// Classification is delegated to wireArms (#1756): the union of
// WireArmWireNamePinned + WireArmWireNameUnpinned (via WireName()) is the
// `names` split — both pin-nesses land here unchanged, since this
// consumer resolves the wire name via a post-projection Filter over an
// already-aliased synthetic-name column (see buildRegexHistogramCompanionArm
// / buildRegexHistogramBucketArm) rather than a rewritten predicate, so it
// has no need for wireArms's ResolveName decision.
func splitRegexHistogramMatchers(matchers []*labels.Matcher) (names, scan, le []*labels.Matcher) {
	w := wireArms(matchers)
	for i, m := range matchers {
		switch w.Arms[i] {
		case WireArmWireNamePinned, WireArmWireNameUnpinned:
			names = append(names, m)
		case WireArmWireBound:
			le = append(le, m)
		default:
			scan = append(scan, m)
		}
	}
	return names, scan, le
}

func syntheticMetricNameExpr(s schema.Metrics, suffix string) chplan.Expr {
	return &chplan.FuncCall{
		Fn: chplan.FnConcat,
		Args: []chplan.Expr{
			&chplan.ColumnRef{Name: s.MetricNameColumn},
			&chplan.InlineString{V: suffix},
		},
	}
}

func regexHistogramNamePredicate(names []*labels.Matcher, s schema.Metrics) chplan.Expr {
	if len(names) == 0 {
		return nil
	}
	return buildPredicate(names, s)
}

// regexHistogramScanTable scans table for the rows matchers accept and, when
// non-nil, membership admits (see [resolvedNameMatchers]).
func regexHistogramScanTable(table string, s schema.Metrics, matchers []*labels.Matcher, membership chplan.Expr, mode staleMarkerMode) chplan.Node {
	scan := &chplan.Scan{Roles: metricScanRoles(s, table), Table: table}
	if pred := andExpr(membership, withStaleMarkerDrop(buildPredicate(matchers, s), mode, s)); pred != nil {
		return &chplan.Filter{Input: scan, Predicate: pred}
	}
	return scan
}

func regexHistogramScan(s schema.Metrics, matchers []*labels.Matcher, membership chplan.Expr, mode staleMarkerMode) chplan.Node {
	return regexHistogramScanTable(s.HistogramTable, s, matchers, membership, mode)
}

// syntheticMetricName is the wireName ([resolvedNameMatchers]) of an arm
// whose rows carry the companion spelling `<stored name><suffix>`.
func syntheticMetricName(s schema.Metrics, suffix string) func() chplan.Expr {
	return func() chplan.Expr { return syntheticMetricNameExpr(s, suffix) }
}

// buildRegexHistogramCompanionArm builds one classic-histogram companion
// arm: the `Count` or `Sum` column of the histogram table's row projected
// under the synthesized `<base><suffix>` wire name.
func buildRegexHistogramCompanionArm(
	s schema.Metrics, ctx lowerCtx, window *readWindow, names, scanMatchers []*labels.Matcher, suffix, sourceColumn string, mode staleMarkerMode,
) chplan.Node {
	cat := ctx.catalog
	table := s.HistogramTable
	names, membership := resolvedNameMatchers(names, []string{table}, syntheticMetricName(s, suffix), s, window)
	input := regexHistogramScanTable(table, s, scanMatchers, membership, mode)
	project := &chplan.Project{
		Roles: metricRoles(s),
		Input: input,
		Projections: append([]chplan.Projection{
			{Expr: syntheticMetricNameExpr(s, suffix), Alias: s.MetricNameColumn},
		}, append(
			catalogAttributesProjections(cat, s, selectorAttributesSource(cat, s)),
			chplan.Projection{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
			chplan.Projection{
				Expr: staleMarkerValueExpr(&chplan.FuncCall{
					Fn:   chplan.FnToFloat64,
					Args: []chplan.Expr{&chplan.ColumnRef{Name: sourceColumn}},
				}, mode, s),
				Alias: s.ValueColumn,
			},
		)...),
	}
	if pred := regexHistogramNamePredicate(names, s); pred != nil {
		return &chplan.Filter{Input: project, Predicate: pred}
	}
	return project
}

func buildRegexHistogramBucketArm(
	s schema.Metrics, ctx lowerCtx, window *readWindow, names, scanMatchers, leMatchers []*labels.Matcher, mode staleMarkerMode,
	layout staleLayoutWindow,
) chplan.Node {
	names, membership := resolvedNameMatchers(names, []string{s.HistogramTable}, syntheticMetricName(s, bucketSuffix), s, window)
	input := regexHistogramScan(s, scanMatchers, membership, mode)
	input = wrapHistogramBucketFanout(input, "", leMatchers, s, ctx.catalog, mode, layout)
	if pred := regexHistogramNamePredicate(names, s); pred != nil {
		input = &chplan.Filter{Input: input, Predicate: pred}
	}
	return input
}

// buildRegexExpHistogramBareArm builds the arm reading the exp-histogram
// rows under their own stored name with a placeholder Value — the series a
// native histogram is in Prometheus, for the consumers of an unpinned
// selector that read no value: metadata enumeration, info()'s
// second-argument selector (ctx.infoMetricSelector — cerberus issue #2584,
// the regex/negated-matcher sibling of expHistogramSelectorRouting's
// pinned case, #2574) and absent()/absent_over_time()'s presence-only
// selector (ctx.absencePresenceSelector). None of them reads the Value:
// chplan.InfoJoin reads only the info side's labels (see lowerInfoMetric's
// doc comment), absent() only counts rows, and metadata enumerates labels.
// sourceColumn mirrors expHistogramSelectorRouting's choice of
// s.CountColumn as the placeholder.
func buildRegexExpHistogramBareArm(s schema.Metrics, ctx lowerCtx, window *readWindow, matchers []*labels.Matcher, sourceColumn string, mode staleMarkerMode) chplan.Node {
	cat := ctx.catalog
	scan := &chplan.Scan{Roles: metricScanRoles(s, s.ExpHistogramTable), Table: s.ExpHistogramTable}
	var input chplan.Node = scan
	matchers, membership := resolvedNameMatchers(matchers, []string{s.ExpHistogramTable}, storedMetricName(s), s, window)
	if pred := andExpr(membership, withStaleMarkerDrop(buildPredicate(matchers, s), mode, s)); pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}
	projections := []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
	}
	projections = append(projections, catalogAttributesProjections(cat, s, selectorAttributesSource(cat, s))...)
	projections = append(
		projections,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
		chplan.Projection{
			Expr: staleMarkerValueExpr(&chplan.FuncCall{
				Fn:   chplan.FnToFloat64,
				Args: []chplan.Expr{&chplan.ColumnRef{Name: sourceColumn}},
			}, mode, s),
			Alias: s.ValueColumn,
		},
	)
	return &chplan.Project{Roles: metricRoles(s), Input: input, Projections: projections}
}

// buildRegexMetricArm builds the arm reading the plain-Sample tables, the
// gauge and sum tables of [schema.Metrics.TablesForUnknownName] the
// selector reads.
func buildRegexMetricArm(s schema.Metrics, ctx lowerCtx, window *readWindow, tables []string, matchers []*labels.Matcher, mode staleMarkerMode) chplan.Node {
	cat := ctx.catalog
	scan := scanFromTables(tables, s)
	var input chplan.Node = scan
	matchers, membership := resolvedNameMatchers(matchers, tables, storedMetricName(s), s, window)
	if pred := andExpr(membership, withStaleMarkerDrop(buildPredicate(matchers, s), mode, s)); pred != nil {
		input = &chplan.Filter{Input: scan, Predicate: pred}
	}
	projections := []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
	}
	projections = append(projections, catalogAttributesProjections(cat, s, selectorAttributesSource(cat, s))...)
	projections = append(
		projections,
		chplan.Projection{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
		chplan.Projection{
			Expr:  staleMarkerValueExpr(&chplan.ColumnRef{Name: s.ValueColumn}, mode, s),
			Alias: s.ValueColumn,
		},
	)
	return &chplan.Project{Roles: metricRoles(s), Input: input, Projections: projections}
}

// unpinnedSelectorTables returns the metric tables the lowering of an
// unpinned selector reads ([lowerRegexHistogramSelector]): the gauge and sum
// tables and the classic histogram table, and, for a consumer that reads no
// value (readsExpHistograms), the exponential histogram table. The
// exponential histogram table holds native histograms, whose samples carry
// no float value: an unpinned selector evaluated as a value reads them
// through its split native-histogram half
// ([splitRegexExpHistogramSelectors]) instead. The consumers that read no
// value are metadata enumeration, info()'s second-argument selector and
// absent()/absent_over_time()'s presence-only selector.
func unpinnedSelectorTables(s schema.Metrics, readsExpHistograms bool) []string {
	tables := append(s.TablesForUnknownName(), s.HistogramTable)
	if readsExpHistograms && s.ExpHistogramTable != "" {
		tables = append(tables, s.ExpHistogramTable)
	}
	return tables
}

func lowerRegexHistogramSelector(v *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	names, scanMatchers, leMatchers := splitRegexHistogramMatchers(v.LabelMatchers)
	staleMode := ctx.staleMarkerMode(s)
	window := nameResolutionWindow(v, ctx)
	// Every table the arms below read; an arm over a table known not to
	// exist is left out.
	readsExpHistograms := ctx.metadataFullRange || ctx.infoMetricSelector || ctx.absencePresenceSelector
	read, err := ctx.scanTables(unpinnedSelectorTables(s, readsExpHistograms))
	if err != nil {
		return nil, err
	}
	metricTables := s.TablesForUnknownName()
	var inputs []chplan.Node
	if tables := slices.DeleteFunc(metricTables, func(t string) bool { return !slices.Contains(read, t) }); len(tables) > 0 {
		inputs = append(inputs, buildRegexMetricArm(s, ctx, window, tables, v.LabelMatchers, staleMode))
	}

	layout, err := staleLayoutWindowFor(v, ctx)
	if err != nil {
		return nil, err
	}
	if slices.Contains(read, s.HistogramTable) {
		for _, suffix := range s.HistogramCompanionSuffixes() {
			_, sourceColumn, ok := s.HistogramCompanionColumn("base" + suffix)
			if !ok {
				continue
			}
			inputs = append(inputs, buildRegexHistogramCompanionArm(s, ctx, window, names, scanMatchers, suffix, sourceColumn, staleMode))
		}
		inputs = append(inputs, buildRegexHistogramBucketArm(s, ctx, window, names, scanMatchers, leMatchers, staleMode, layout))
	}

	// A consumer that reads no value reads the exponential histograms here
	// ([unpinnedSelectorTables]), under the histogram's own name, the one
	// series Prometheus holds for a native histogram.
	if readsExpHistograms && slices.Contains(read, s.ExpHistogramTable) {
		inputs = append(inputs, buildRegexExpHistogramBareArm(s, ctx, window, v.LabelMatchers, s.CountColumn, staleMode))
	}

	selectorInput := chplan.Node(&chplan.UnionAll{Inputs: inputs})
	anchor, err := selectorAnchor(v, ctx)
	if err != nil {
		return nil, err
	}
	if ctx.inRangeVector {
		if hasModifier(v) {
			return &chplan.Filter{Input: selectorInput, Predicate: timeBoundExpr(s.TimestampColumn, anchor)}, nil
		}
		return selectorInput, nil
	}
	if ctx.rangeMode() {
		if hasAbsoluteAt(v) {
			return wrapRangeAbsoluteAtBroadcast(selectorInput, nil, anchor, ctx, s, spellingsVary), nil
		}
		return wrapRangeLatestPerSeries(selectorInput, nil, anchor, ctx, s, spellingsVary), nil
	}
	if ctx.metadataFullRange {
		if ctx.catalog != nil {
			return wrapMetadataCatalog(selectorInput, nil, ctx.start, ctx.end, s, ctx.catalog), nil
		}
		return wrapMetadataFullRange(selectorInput, nil, ctx.start, ctx.end, s), nil
	}
	return wrapInstantLatestPerSeries(selectorInput, nil, anchor, ctx.lookback(), s, spellingsVary), nil
}
