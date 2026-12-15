package promql

import (
	"slices"
	"strings"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// Stored `le` labels on plain-named series.
//
// Prometheus's histogram_quantile reads the `le` label of every float sample
// it is given, whatever the series is named (funcHistogramQuantile in the
// promql package's functions.go, through EvalNodeHelper.resetHistograms in
// its engine.go, in tsouza/prometheus v0.316.0-cerberus-parser.2), so a gauge
// stored
// with `le` labels is a bucket ladder to it. [mayCarryBucketBound]'s selector
// rule assumes instead that a series named without the `_bucket` suffix
// stores no `le`, which lets histogram_quantile over it fold to the empty
// vector without reading anything. Where the stored-`le` index
// ([schema.LeIndex]) serves every table the argument reads, the lowering
// checks that assumption against the index instead of trusting it: the
// argument's reads are gated on a probe that finds a row of one of the
// assumed names carrying `le`. The index skips every granule holding no such
// row, so for a metric that stores no `le` the probe reads no row, the gate
// is false, and the argument's own scans read nothing either.

// storedBucketBoundProbeLimit is how many rows the probe needs to find: one
// row carrying `le` settles that the names may.
const storedBucketBoundProbeLimit = 1

// storedBucketBoundProbeTimeout bounds the query path's probe statement
// ([storedBucketBoundSites.narrowing]). The index answers it from its own
// granule sets in milliseconds; one that runs this long is reading rows, and
// the query answers by the naming assumption instead.
const storedBucketBoundProbeTimeout = time.Second

// storedBucketBoundSampleValue is the Value the narrowing probe's rows carry:
// the engine reads only whether the probe found a row.
const storedBucketBoundSampleValue = 0.0

// narrowingStoredBucketBounds names the [Narrowing] of a query gated on
// stored `le` labels.
const narrowingStoredBucketBounds = "stored le labels of plain-named series"

// storedBucketBoundSite is one histogram_quantile argument whose `le`
// depends on the naming assumption alone: the stored metric names the
// assumption covers, and the tables the argument reads.
type storedBucketBoundSite struct {
	tables, names []string
}

// storedBucketBoundGate returns, for an argument arg whose `le` depends on
// [mayCarryBucketBound]'s naming assumption alone, the site whose rows decide
// whether arg may carry `le`, in the tables inner, arg's lowering, reads. It
// reports false when the label algebra rules `le` out whatever the series
// store, and when the stored-`le` index does not serve every table inner
// reads: the naming assumption then stands, as it did before the index
// existed.
func storedBucketBoundGate(arg parser.Expr, inner chplan.Node, s schema.Metrics) (storedBucketBoundSite, bool) {
	var names []string
	carries := bucketBoundAlgebra{plainNamed: func(name string) bool {
		names = append(names, storedBucketBoundNames(name, s)...)
		return true
	}}.may(arg)
	tables := leafScanTables(inner)
	unserved := func(t string) bool { return !s.LeIndex.Serves(t) }
	if !carries || len(tables) == 0 || slices.ContainsFunc(tables, unserved) {
		return storedBucketBoundSite{}, false
	}
	slices.Sort(names)
	return storedBucketBoundSite{tables: tables, names: slices.Compact(names)}, true
}

// predicate is the site's gate: true when one of its tables stores a row of
// one of its names carrying `le` ([storedBucketBoundProbe]).
func (site storedBucketBoundSite) predicate(s schema.Metrics) chplan.Expr {
	return storedBucketBoundProbe(site.tables, site.names, s)
}

// storedBucketBoundSites collects the gated sites of one query lowering, for
// the query path's [Narrowing] ([lowerFitted]).
type storedBucketBoundSites struct {
	sites []storedBucketBoundSite
}

// record adds site; a nil collector records nothing.
func (c *storedBucketBoundSites) record(site storedBucketBoundSite) {
	if c == nil {
		return
	}
	c.sites = append(c.sites, site)
}

// probe returns the narrowing probe over every recorded site: at most one
// row, as a canonical Sample, of a site's name carrying `le` in one of the
// site's tables. It finds a row exactly when some site's gate holds. Each
// table is read in an arm of its own, as [storedBucketBoundProbe] reads it.
func (c *storedBucketBoundSites) probe(s schema.Metrics) chplan.Node {
	var arms []chplan.Node
	for _, site := range c.sites {
		for _, t := range site.tables {
			arms = append(arms, &chplan.Project{
				Roles: metricRoles(s),
				Input: &chplan.Limit{
					Count: storedBucketBoundProbeLimit,
					Input: &chplan.Filter{
						Input:     &chplan.Scan{Roles: metricScanRoles(s, t), Table: t},
						Predicate: storedBucketBoundRows(site.names, s),
					},
				},
				Projections: []chplan.Projection{
					{Expr: &chplan.ColumnRef{Name: s.MetricNameColumn}, Alias: s.MetricNameColumn},
					{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
					{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}, Alias: s.TimestampColumn},
					{Expr: &chplan.LitFloat{V: storedBucketBoundSampleValue}, Alias: s.ValueColumn},
				},
			})
		}
	}
	rows := arms[0]
	if len(arms) > 1 {
		rows = &chplan.UnionAll{Inputs: arms}
	}
	return &chplan.Limit{Count: storedBucketBoundProbeLimit, Input: rows}
}

// narrowing returns the query path's [Narrowing] of a query whose gated
// sites c recorded: fold, the query lowered with every site folded to the
// empty vector, answers it when no site's gate holds, which the probe
// settles in a statement of its own, so a query over metrics storing no
// `le` never plans its gated reads. A probe that fails or outlives
// [storedBucketBoundProbeTimeout] answers by the naming assumption, the
// fold, as the lowering did before the index existed.
func (c *storedBucketBoundSites) narrowing(fold chplan.Node, guards []ScalarGuard, s schema.Metrics) Narrowing {
	return Narrowing{
		Name:           narrowingStoredBucketBounds,
		Probe:          c.probe(s),
		Plan:           fold,
		Guards:         guards,
		ProbeTimeout:   storedBucketBoundProbeTimeout,
		FailureNarrows: true,
	}
}

// storedBucketBoundNames returns the stored metric names a selector pinning
// name reads rows of: name itself and, for a histogram companion name
// (`<base>_count`, `<base>_sum`), the base the histogram row is stored under.
func storedBucketBoundNames(name string, s schema.Metrics) []string {
	names := []string{name}
	for _, suffix := range s.HistogramCompanionSuffixes() {
		if base, ok := strings.CutSuffix(name, suffix); ok && base != "" {
			names = append(names, base)
		}
	}
	return names
}

// storedBucketBoundProbe is the gate predicate over tables:
//
//	(SELECT count() FROM (
//	    SELECT MetricName FROM <table> WHERE MetricName IN (<names>)
//	      AND if(has(mapKeys(Attributes), 'le') OR has(mapKeys(ResourceAttributes), 'le'), MetricName, '') IN (<names>)
//	    LIMIT 1
//	  UNION ALL …one arm per table…)) > 0
//
// The second conjunct is the stored-`le` index's own expression, which is
// what lets ClickHouse answer it from the index. Each table is probed in an
// arm of its own, projecting the one column every table has: through
// merge(), ClickHouse 26.8 reads every granule of the names instead of
// skipping them by the index.
func storedBucketBoundProbe(tables, names []string, s schema.Metrics) chplan.Expr {
	arms := make([]chplan.Node, 0, len(tables))
	for _, t := range tables {
		arms = append(arms, &chplan.Project{
			Roles: metricRoles(s),
			Input: &chplan.Limit{
				Count: storedBucketBoundProbeLimit,
				Input: &chplan.Filter{
					Input:     &chplan.Scan{Roles: metricScanRoles(s, t), Table: t},
					Predicate: storedBucketBoundRows(names, s),
				},
			},
			Projections: []chplan.Projection{{
				Expr:  &chplan.ColumnRef{Name: s.MetricNameColumn},
				Alias: s.MetricNameColumn,
			}},
		})
	}
	rows := arms[0]
	if len(arms) > 1 {
		rows = &chplan.UnionAll{Inputs: arms}
	}
	found := &chplan.Aggregate{
		Roles:    metricRoles(s),
		Input:    rows,
		AggFuncs: []chplan.AggFunc{{Fn: chplan.FnCount, Alias: s.ValueColumn}},
	}
	return &chplan.Binary{
		Op:    chplan.OpGt,
		Left:  &chplan.ScalarSubquery{Input: found},
		Right: &chplan.LitInt{V: 0},
	}
}

// storedBucketBoundRows is the probe's row predicate: a row stored under one
// of names whose Attributes or ResourceAttributes hold `le`, stated as the
// stored-`le` index's expression.
func storedBucketBoundRows(names []string, s schema.Metrics) chplan.Expr {
	nameList := func() []chplan.Expr {
		list := make([]chplan.Expr, 0, len(names))
		for _, n := range names {
			list = append(list, &chplan.LitString{V: n})
		}
		return list
	}
	carriesBound := storedBucketBoundKey(s.AttributesColumn)
	if s.ResourceAttributesColumn != "" {
		carriesBound = &chplan.Binary{
			Op:    chplan.OpOr,
			Left:  carriesBound,
			Right: storedBucketBoundKey(s.ResourceAttributesColumn),
		}
	}
	indexed := &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		carriesBound,
		&chplan.ColumnRef{Name: s.MetricNameColumn},
		&chplan.LitString{V: ""},
	}}
	return &chplan.Binary{
		Op:    chplan.OpAnd,
		Left:  &chplan.InList{Left: &chplan.ColumnRef{Name: s.MetricNameColumn}, List: nameList()},
		Right: &chplan.InList{Left: indexed, List: nameList()},
	}
}

// storedBucketBoundKey is `has(mapKeys(<column>), 'le')`, the stored-`le`
// index's own spelling: ClickHouse matches a skip index only against the
// expression it was declared with, and the newer builds rewrite a query's
// mapContains to mapContainsKey, which ClickHouse 25.3 and older do not know,
// so no mapContains spelling is declared alike on every build.
func storedBucketBoundKey(column string) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnArrayHas, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnMapKeys, Args: []chplan.Expr{&chplan.ColumnRef{Name: column}}},
		&chplan.LitString{V: schema.BucketBoundLabel},
	}}
}

// leafScanTables returns the tables the Scans of n read, each once, in the
// order they are first read.
func leafScanTables(n chplan.Node) []string {
	var tables []string
	chplan.Walk(n, func(node chplan.Node) bool {
		scan, ok := node.(*chplan.Scan)
		if !ok {
			return true
		}
		read := scan.UnionTables
		if scan.Table != "" {
			read = []string{scan.Table}
		}
		for _, t := range read {
			if !slices.Contains(tables, t) {
				tables = append(tables, t)
			}
		}
		return true
	})
	return tables
}

// gateLeafScans returns n with gate() ANDed into the rows each of its Scans
// reads: into the predicate of a Filter directly over a Scan, or as a new
// Filter over a Scan with none. Each Scan gets its own gate expression, so the
// plan stays a tree.
func gateLeafScans(n chplan.Node, gate func() chplan.Expr) chplan.Node {
	switch v := n.(type) {
	case *chplan.Filter:
		if _, ok := v.Input.(*chplan.Scan); ok {
			gated := *v
			gated.Predicate = andExpr(v.Predicate, gate())
			return &gated
		}
	case *chplan.Scan:
		return &chplan.Filter{Input: v, Predicate: gate()}
	}
	out, _ := chplan.RewriteChildren(n, func(child chplan.Node) (chplan.Node, bool) {
		return gateLeafScans(child, gate), true
	})
	return out
}
