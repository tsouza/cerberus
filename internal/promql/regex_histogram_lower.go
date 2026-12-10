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

// buildRegexHistogramCompanionArmTable builds one companion arm (a `Count`
// or `Sum` column projected as the synthesized `<base><suffix>` wire name)
// scanning `table`. Shared by the classic-histogram companion arms
// (table = s.HistogramTable) and the exp-histogram companion arms
// (table = s.ExpHistogramTable, see buildRegexExpHistogramCompanionArm) —
// both physical layouts store Count/Sum as columns on a single row under
// the same synthetic-name convention, so only the source table differs.
func buildRegexHistogramCompanionArmTable(
	table string, s schema.Metrics, ctx lowerCtx, window *readWindow, names, scanMatchers []*labels.Matcher, suffix, sourceColumn string, mode staleMarkerMode,
) chplan.Node {
	cat := ctx.catalog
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

// buildRegexHistogramCompanionArm builds a classic-histogram companion arm
// (table = s.HistogramTable) — the thin wrapper the pre-#1549r1 call sites
// use; see buildRegexHistogramCompanionArmTable for the shared body.
func buildRegexHistogramCompanionArm(
	s schema.Metrics, ctx lowerCtx, window *readWindow, names, scanMatchers []*labels.Matcher, suffix, sourceColumn string, mode staleMarkerMode,
) chplan.Node {
	return buildRegexHistogramCompanionArmTable(s.HistogramTable, s, ctx, window, names, scanMatchers, suffix, sourceColumn, mode)
}

// buildRegexExpHistogramCompanionArm builds an exp-histogram companion arm
// (table = s.ExpHistogramTable) — the residue-1 fix for #1549. Consumes the
// SAME suffix/column policy expHistogramSelectorRouting (lower.go) applies
// to the pinned path — `_count`/`_sum` only, via
// s.HistogramCompanionColumn — rather than re-deriving it: both physical
// layouts (classic and exp-histogram) store Count/Sum as columns on a
// single row, keyed by the bare metric name, so the only thing that
// differs between the two arms is the source table. Unlike the classic
// path there is no bucket-fanout arm here: an exp-histogram row carries no
// ExplicitBounds ladder (Scale/PositiveBucketCounts/NegativeBucketCounts
// instead), so `<base>_exp_hist_bucket` is not a wire-reachable series and
// gets no arm — matching the pinned path, which never builds one either.
//
// A bare exp-histogram selector (`<base>_exp_hist`, no companion suffix)
// also gets no arm here, for the same reason the pinned path (lower.go's
// expHistogramSelectorRouting) rejects it outside histogram_quantile() /
// histogram_count() / histogram_sum(): that row shape has no scalar Value
// column. Unlike the pinned path this is not a hard error — a regex
// `__name__` matcher fans across every metric it matches, most of which
// are ordinary Gauge/Sum/classic-histogram series the query is perfectly
// well-formed for, so rejecting the whole selector because ONE possible
// match is a bare exp-histogram name would be wrong; that portion of the
// union simply contributes zero rows, the same way a regex matching a
// bare CLASSIC-histogram name already does (that name isn't Prom-wire
// visible either, and gets no arm in buildRegexMetricArm/
// buildRegexHistogramCompanionArm).
func buildRegexExpHistogramCompanionArm(
	s schema.Metrics, ctx lowerCtx, window *readWindow, names, scanMatchers []*labels.Matcher, suffix, sourceColumn string, mode staleMarkerMode,
) chplan.Node {
	return buildRegexHistogramCompanionArmTable(s.ExpHistogramTable, s, ctx, window, names, scanMatchers, suffix, sourceColumn, mode)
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

// buildRegexExpHistogramBareArm builds an info()-second-argument-only arm
// that reads the BARE exp-histogram row's identity Attributes with a
// placeholder Value — the regex/negated-matcher counterpart of
// expHistogramSelectorRouting's ctx.infoMetricSelector case (lower.go,
// cerberus issue #2574). The companion arms above
// (buildRegexExpHistogramCompanionArm) only ever synthesize a
// `<base>_count`/`<base>_sum` suffixed name, so a `__name__` matcher that
// is a regex or negation (routed here rather than through
// expHistogramSelectorRouting — see hasUnpinnedMetricNameMatcher) and
// matches an exp-histogram metric's own BARE name never gets an arm to
// join through, even though info()'s join only ever reads the info
// side's LABELS (chplan.InfoJoin never reads its Value for real — see
// lowerInfoMetric's doc comment). Cerberus issue #2584.
//
// Gated on ctx.infoMetricSelector for the identical reason the pinned
// path is: this exemption only holds for a consumer that never reads a
// real Value, and sourceColumn mirrors expHistogramSelectorRouting's
// choice of s.CountColumn as the placeholder.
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

func lowerRegexHistogramSelector(v *parser.VectorSelector, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	names, scanMatchers, leMatchers := splitRegexHistogramMatchers(v.LabelMatchers)
	staleMode := ctx.staleMarkerMode(s)
	window := nameResolutionWindow(v, ctx)
	// Every table the arms below read; an arm over a table known not to
	// exist is left out.
	metricTables := s.TablesForUnknownName()
	read, err := ctx.scanTables(append(slices.Clone(metricTables), s.HistogramTable, s.ExpHistogramTable))
	if err != nil {
		return nil, err
	}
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

	// Exp-histogram companion arms (#1549 residue 1): same `_count`/`_sum`
	// suffix set as the classic arms above, read from ExpHistogramTable
	// instead — see buildRegexExpHistogramCompanionArm. No bucket arm: an
	// exp-histogram row has no ExplicitBounds ladder to fan.
	if s.ExpHistogramTable != "" && slices.Contains(read, s.ExpHistogramTable) {
		for _, suffix := range s.HistogramCompanionSuffixes() {
			_, sourceColumn, ok := s.HistogramCompanionColumn("base" + suffix)
			if !ok {
				continue
			}
			inputs = append(inputs, buildRegexExpHistogramCompanionArm(s, ctx, window, names, scanMatchers, suffix, sourceColumn, staleMode))
		}

		// info()'s second-argument selector (ctx.infoMetricSelector —
		// cerberus issue #2584, the regex/negated-matcher sibling of #2574)
		// and absent()/absent_over_time()'s presence-only selector
		// (ctx.absencePresenceSelector — cerberus issue #2443's own
		// regex/negated-matcher sibling) both get an arm here too: a bare
		// exp-histogram row itself, matched by its own unsuffixed name,
		// would otherwise contribute zero rows to the union — see
		// buildRegexExpHistogramBareArm. Every OTHER consumer of an
		// unpinned selector still gets none: that row shape has no scalar
		// Value column, and both exemptions exist only because neither
		// info()'s join nor absent()'s row-count check ever reads one for
		// real.
		if ctx.infoMetricSelector || ctx.absencePresenceSelector {
			inputs = append(inputs, buildRegexExpHistogramBareArm(s, ctx, window, v.LabelMatchers, s.CountColumn, staleMode))
		}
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
			return wrapRangeAbsoluteAtBroadcast(selectorInput, nil, anchor, ctx, s), nil
		}
		return wrapRangeLatestPerSeries(selectorInput, nil, anchor, ctx, s), nil
	}
	if ctx.metadataFullRange {
		if ctx.catalog != nil {
			return wrapMetadataCatalog(selectorInput, nil, ctx.start, ctx.end, s, ctx.catalog), nil
		}
		return wrapMetadataFullRange(selectorInput, nil, ctx.start, ctx.end, s), nil
	}
	return wrapInstantLatestPerSeries(selectorInput, nil, anchor, s), nil
}
