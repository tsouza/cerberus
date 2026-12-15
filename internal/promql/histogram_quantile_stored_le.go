package promql

import (
	"slices"
	"strings"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// Stored `le` labels on plain-named series.
//
// Prometheus's histogram_quantile reads the `le` label of every float sample
// it is given, whatever the series is named (funcHistogramQuantile,
// promql/functions.go:2535, through EvalNodeHelper.resetHistograms,
// promql/engine.go:1871, in tsouza/prometheus
// v0.316.0-cerberus-parser.2), so a gauge stored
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

// storedBucketBoundGate returns, for an argument arg whose `le` depends on
// [mayCarryBucketBound]'s naming assumption alone, the predicate that holds
// when a row stored under one of the names the assumption covers carries
// `le`, in the tables inner, arg's lowering, reads. It reports false when the
// label algebra rules `le` out whatever the series store, and when the
// stored-`le` index does not serve every table inner reads: the naming
// assumption then stands, as it did before the index existed.
func storedBucketBoundGate(arg parser.Expr, inner chplan.Node, s schema.Metrics) (func() chplan.Expr, bool) {
	var names []string
	carries := bucketBoundAlgebra{plainNamed: func(name string) bool {
		names = append(names, storedBucketBoundNames(name, s)...)
		return true
	}}.may(arg)
	tables := leafScanTables(inner)
	unserved := func(t string) bool { return !s.LeIndex.Serves(t) }
	if !carries || len(tables) == 0 || slices.ContainsFunc(tables, unserved) {
		return nil, false
	}
	slices.Sort(names)
	names = slices.Compact(names)
	return func() chplan.Expr { return storedBucketBoundProbe(tables, names, s) }, true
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
//	      AND if(mapContains(Attributes, 'le') OR mapContains(ResourceAttributes, 'le'), MetricName, '') IN (<names>)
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

// storedBucketBoundKey is `mapContains(<column>, 'le')`.
func storedBucketBoundKey(column string) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnMapContainsKey, Args: []chplan.Expr{
		&chplan.ColumnRef{Name: column},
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
