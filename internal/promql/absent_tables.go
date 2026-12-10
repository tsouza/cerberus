package promql

import (
	"context"
	"errors"
	"slices"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/parser/posrange"

	"github.com/tsouza/cerberus/internal/schema"
)

// ErrReadsNoTable is the error a metadata lowering ([LowerMetadataRange],
// [LowerMetadataLabelNames], [LowerMetadataLabelValues]) answers for a
// selector every table of which is known not to exist ([WithAbsentTables])
// or is configured as none: the selector matches no series, and the
// metadata endpoint's answer holds none of it.
var ErrReadsNoTable = errors.New("promql: the selector reads only metric tables that do not exist")

// absentTablesKey is the context key [WithAbsentTables] stores under.
type absentTablesKey struct{}

// WithAbsentTables returns ctx carrying tables, metric tables known not to
// exist. A selector lowered under ctx that reads one of them beside a
// table that exists reads only the tables that exist, by scan and by name
// resolution ([lowerCtx.scanTables]), as an absent table holds no series.
// Without it, a scan over the gauge and sum tables reads them through
// `merge()`, which skips an absent table and fails only when both are,
// while every other read names its table and fails the request with
// UNKNOWN_TABLE.
func WithAbsentTables(ctx context.Context, tables []string) context.Context {
	if len(tables) == 0 {
		return ctx
	}
	return context.WithValue(ctx, absentTablesKey{}, tables)
}

// absentTablesFrom returns the tables [WithAbsentTables] stored in ctx.
func absentTablesFrom(ctx context.Context) []string {
	tables, _ := ctx.Value(absentTablesKey{}).([]string)
	return tables
}

// scanTables returns the tables a selector configured to read tables
// reads: every one of them that is configured and not known absent. When
// none is left, the selector matches no series: a metadata lowering
// answers [ErrReadsNoTable], and the metadata endpoint drops the selector.
// A query lowering never lowers such a selector: the instant-domain fit
// replaces the expression it sits in with the empty vector first
// ([lowerCtx.withTablelessSelectors]), so the tables come back as
// configured only for a selector the fit leaves in place: info()'s
// info-metric selector, which ClickHouse then rejects; #4769 tracks
// answering it as no info series.
func (c lowerCtx) scanTables(tables []string) ([]string, error) {
	if !slices.ContainsFunc(tables, c.unreadTable) {
		return tables, nil
	}
	readable := slices.DeleteFunc(slices.Clone(tables), c.unreadTable)
	switch {
	case len(readable) > 0:
		return readable, nil
	case c.metadataFullRange:
		return nil, ErrReadsNoTable
	default:
		return tables, nil
	}
}

// unreadTable reports whether t is a metric table no lowering reads: one
// configured as none, or known not to exist.
func (c lowerCtx) unreadTable(t string) bool {
	return t == "" || slices.Contains(c.absentTables, t)
}

// tablelessSelectors are, by position, the selectors of a query every
// metric table of which is configured as none or known not to exist. Such
// a selector matches no series, as a selector over no series does in
// Prometheus: the instant-domain fit replaces the expression it sits in
// with the empty vector ClickHouse answers ([emptyInstantVector]), and
// absent() and absent_over_time() of it answer from its matchers alone.
type tablelessSelectors map[posrange.PositionRange]struct{}

// withTablelessSelectors returns c knowing the [tablelessSelectors] of
// expr. A deployment whose every metric table is configured and none known
// absent has none, and c comes back as it is.
func (c lowerCtx) withTablelessSelectors(expr parser.Expr, s schema.Metrics) lowerCtx {
	if !c.unreadTable(s.GaugeTable) && !c.unreadTable(s.SumTable) && !c.unreadTable(s.HistogramTable) && !c.unreadTable(s.ExpHistogramTable) {
		return c
	}
	c.tableless = tablelessSelectorsOf(expr, s, c)
	return c
}

// tablelessSelectorsOf returns the [tablelessSelectors] of expr lowered at
// ctx.
func tablelessSelectorsOf(expr parser.Expr, s schema.Metrics, ctx lowerCtx) tablelessSelectors {
	presence := map[*parser.VectorSelector]bool{}
	native := map[*parser.VectorSelector]bool{}
	var tableless tablelessSelectors
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		switch n := node.(type) {
		case *parser.Call:
			if vs, _, ok := absentSelector(n); ok {
				presence[vs] = true
			}
			if vs, ok := histogramValueFnSelector(n); ok {
				native[vs] = true
			}
		case *parser.VectorSelector:
			tables := selectorTables(n, s, ctx, presence[n])
			if native[n] {
				// A native-histogram function scans its direct selector's
				// exponential histograms alone.
				tables = []string{s.ExpHistogramTable}
			}
			if len(tables) > 0 && !slices.ContainsFunc(tables, func(t string) bool { return !ctx.unreadTable(t) }) {
				if tableless == nil {
					tableless = tablelessSelectors{}
				}
				tableless[n.PosRange] = struct{}{}
			}
		}
		return nil
	})
	return tableless
}

// histogramValueFnSelector returns the selector a native-histogram function
// call c takes directly as its histogram argument ([lowerHistogramValueFn]).
func histogramValueFnSelector(c *parser.Call) (*parser.VectorSelector, bool) {
	if !isHistogramValueFn(c.Func.Name) || len(c.Args) == 0 {
		return nil, false
	}
	vs, ok := unwrapParens(c.Args[len(c.Args)-1]).(*parser.VectorSelector)
	return vs, ok
}

// selectorTables returns the metric tables the lowering of vs reads, nil
// when it cannot tell, through the lowering's own routing: an unpinned
// selector's [unpinnedSelectorTables], whose presence-only consumers —
// absent() and absent_over_time() — read the exponential histogram table
// too; a pinned selector's [resolveSelectorRouting].
func selectorTables(vs *parser.VectorSelector, s schema.Metrics, ctx lowerCtx, presence bool) []string {
	if ctx.isExpHistogramPart(vs) {
		return []string{s.ExpHistogramTable}
	}
	if hasUnpinnedMetricNameMatcher(vs.LabelMatchers) && s.HistogramTable != "" {
		return unpinnedSelectorTables(s, presence)
	}
	name := metricNameFromMatchers(vs.LabelMatchers)
	if s.IsExpHistogramMetric(name) {
		return []string{s.ExpHistogramTable}
	}
	tables := s.TablesForUnknownName()
	if name != "" {
		tables = s.TablesFor(name)
	}
	route, err := resolveSelectorRouting(name, s, ctx, tables, vs.LabelMatchers)
	if err != nil {
		return nil
	}
	if !route.expHistogramCompanion && needCompanionUnion(s, route.companionValueColumn, route.companionSuffixed, route.companionBare) {
		return append([]string{s.HistogramTable}, literalCompanionValueTables(s)...)
	}
	return route.tables
}
