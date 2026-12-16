//go:build chdb

package prom_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// tieSeriesKeyExprs are the range tie-order cases whose TopK breaks ties on
// a grid node's per-series key: a bare selector (the native staleness
// resample), a scalar arithmetic over one, and a classic bucket selector or
// native rate grid under histogram_quantile.
var tieSeriesKeyExprs = []string{
	`topk(2, tie_flat)`,
	`bottomk(2, tie_flat)`,
	`limitk(2, tie_flat)`,
	`topk(2, tie_step)`,
	`bottomk(2, tie_step)`,
	`topk by (grp) (2, tie_step)`,
	`bottomk without (inst, shard) (2, tie_step)`,
	`limitk by (grp) (2, tie_step)`,
	`topk(scalar(tie_k), tie_step)`,
	`limitk(scalar(tie_k), tie_flat)`,
	`topk(2, tie_step * 2)`,
	`topk(3, tie_nan)`,
	`bottomk(3, tie_nan)`,
	`topk by (grp) (2, tie_nan)`,
	`histogram_quantile(0.5, topk by (le) (5, tie_hist_bucket))`,
	`histogram_quantile(0.5, topk by (le) (2, rate(tie_hist_bucket[5m])))`,
	`histogram_quantile(0.5, bottomk by (le) (2, tie_hist_bucket))`,
	`histogram_quantile(0.5, bottomk by (le) (3, rate(tie_hist_bucket[5m])))`,
}

// tieFoldSeriesKeyExprs are the range tie-order cases whose TopK breaks
// ties on the per-series key of a node the key is folded or unioned onto: a
// range-matrix window over raw samples, the union of a counter's
// cumulative and delta arms, and a label_replace relabelling either one.
// Each label_replace rewrites `shard`, the stored Map's first key, so the
// relabelled series order differs from the stored one. The label_replace
// over the counter's union reads only the series one arm holds: a label set
// both arms hold is two series of one label set after the relabel, which
// label_replace refuses.
var tieFoldSeriesKeyExprs = []string{
	`topk(2, sum_over_time(tie_flat[5m]))`,
	`bottomk(3, sum_over_time(tie_step[5m]))`,
	`topk by (grp) (2, max_over_time(tie_step[5m]))`,
	`limitk(scalar(tie_k), sum_over_time(tie_flat[5m]))`,
	`topk(2, rate(tie_ctr_total[5m]))`,
	`bottomk(3, rate(tie_ctr_total[5m]))`,
	`topk by (grp) (2, increase(tie_ctr_total[5m]))`,
	`limitk(3, rate(tie_ctr_total[5m]))`,
	`topk(scalar(tie_k), rate(tie_ctr_total[5m]))`,
	`topk(2, label_replace(tie_flat, "shard", "z$1", "inst", "(.*)"))`,
	`bottomk(2, label_replace(tie_step, "shard", "z$1", "inst", "(.*)"))`,
	`topk(2, label_replace(rate(tie_ctr_total{inst=~"[0-1].|[4-5]."}[5m]), "shard", "z$1", "inst", "(.*)"))`,
	`topk(2, label_replace(sum_over_time(tie_flat[5m]), "shard", "z$1", "inst", "(.*)"))`,
}

// TestTopKSeriesKeyMatchesTiedOrder_ChDB pins that a range TopK ordering
// ties by a grid node's per-series key keeps exactly the rows the same plan
// keeps when it orders ties by the label-set columns themselves.
func TestTopKSeriesKeyMatchesTiedOrder_ChDB(t *testing.T) {
	seed, _ := tieSeed(t)
	assertSeriesKeyMatchesTiedOrder(t, seed, tieSeriesKeyExprs)
}

// TestTopKFoldedSeriesKeyMatchesTiedOrder_ChDB pins the same for the keys
// folded onto a range-matrix window, unioned over a counter's temporality
// arms, and relabelled by a label_replace. The counter's arms overlap: half
// its series are stored in both, so the union ranks one label set read from
// two arms.
func TestTopKFoldedSeriesKeyMatchesTiedOrder_ChDB(t *testing.T) {
	seed, _ := tieSeed(t)
	assertSeriesKeyMatchesTiedOrder(t, seed+tieCounterSeed(t), tieFoldSeriesKeyExprs)
}

// The tie counter, tie_ctr_total: a counter name, so a rate over it reads
// the sum table's cumulative and delta arms. It holds tieSeriesCount
// cumulative series and as many delta series, the delta ones shifted by
// tieCounterOverlap indices so that the cumulative series from that index on
// share their label set with a delta series. Every series grows by
// tieCounterSlow per sample, except one in tieCounterFastPeriod, which grows
// by tieCounterFast, so every rate ties within its class.
const (
	tieCounterOverlap    = tieSeriesCount / 2
	tieCounterFastPeriod = 3
	tieCounterSlow       = 1
	tieCounterFast       = 4
)

// tieCounterSeed renders tie_ctr_total as otel_metrics_sum rows, both
// temporality arms in one table.
func tieCounterSeed(t *testing.T) string {
	t.Helper()
	stampSQL := func(n int) string {
		return "toDateTime64('" + tieSeedStart.Add(time.Duration(n)*vmScrapeInterval).Format("2006-01-02 15:04:05") + "', 9)"
	}
	growth := func(i int) int {
		if i%tieCounterFastPeriod == 0 {
			return tieCounterFast
		}
		return tieCounterSlow
	}
	const span = tieSeriesCount + tieCounterOverlap
	var rows []string
	for i := range tieSeriesCount {
		attrs, _ := tieAttributes(i, span)
		for n := range tieSamples {
			rows = append(rows, fmt.Sprintf("('tie_ctr_total', %s, %s, %d, %d)", attrs, stampSQL(n), (n+1)*growth(i), schema.AggregationTemporalityCumulative))
		}
		delta := i + tieCounterOverlap
		attrs, _ = tieAttributes(delta, span)
		for n := range tieSamples {
			rows = append(rows, fmt.Sprintf("('tie_ctr_total', %s, %s, %d, %d)", attrs, stampSQL(n), growth(delta), schema.AggregationTemporalityDelta))
		}
	}
	ddl := strings.Replace(rangeOffsetSumDDL, "Value Float64",
		fmt.Sprintf("Value Float64, AggregationTemporality Int32 DEFAULT %d", schema.AggregationTemporalityCumulative), 1)
	return ddl + "\n" + tieInserts(t, "otel_metrics_sum (MetricName,Attributes,TimeUnix,Value,AggregationTemporality)", rows)
}

// assertSeriesKeyMatchesTiedOrder seeds a chDB client with seed and, for
// each of exprs, lowers it through the native lowerers the substrate
// resolves, requires its plan to carry a series key, and requires its answer
// to equal, row for row, the answer of the plan with the key stripped and
// the label-set tie keys restored ([withLabelSetTieKeys]).
func assertSeriesKeyMatchesTiedOrder(t *testing.T, seed string, exprs []string) {
	t.Helper()
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed)
	lowerers := nativeLowerers(t, client)

	const (
		rangeStart = 5 * time.Minute
		rangeEnd   = 15 * time.Minute
	)
	for _, expr := range exprs {
		t.Run(expr, func(t *testing.T) {
			parsed, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(expr)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			plan, err := promql.LowerAtRangeOpts(context.Background(), parsed, schema.DefaultOTelMetrics(),
				tieSeedStart.Add(rangeStart), tieSeedStart.Add(rangeEnd), time.Minute, promql.LowerOpts{Lowerers: lowerers})
			if err != nil {
				t.Fatalf("lower: %v", err)
			}
			plan = optimizer.Default().Run(context.Background(), plan)
			tied, keyed := withLabelSetTieKeys(t, plan)
			if keyed == 0 {
				t.Fatalf("plan carries no series key:\n%v", plan)
			}
			got := tieAnswerRows(t, client, plan)
			want := tieAnswerRows(t, client, tied)
			if len(want) == 0 {
				t.Fatalf("the tied plan answered no rows")
			}
			if !slices.Equal(got, want) {
				t.Fatalf("series-key answer differs from the tied answer:\n got %v\nwant %v", got, want)
			}
		})
	}
}

// nativeLowerers resolves the optimizations the chDB substrate's version
// selects, with the experimental grid family available, and returns their
// range lowerers.
func nativeLowerers(t *testing.T, client *chclienttest.Client) promql.RangeLowerers {
	t.Helper()
	versions, err := client.QueryStrings(context.Background(), "SELECT version()")
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the substrate's version: %v %v", versions, err)
	}
	version, ok := chopt.ParseVersion(versions[0])
	if !ok {
		t.Fatalf("parse the substrate's version %q", versions[0])
	}
	set, _, err := chopt.Resolve(chopt.Config{Optimizations: chopt.SelectionAuto, Mode: chopt.Enforcing, Capability: chopt.CapabilityAvailable}, version)
	if err != nil {
		t.Fatalf("resolve the optimizations for %s: %v", version, err)
	}
	return choptwire.RangeLowerers(set)
}

// withLabelSetTieKeys returns a copy of plan in which every TopK that
// orders ties by [chplan.SeriesKeyColumn] orders them by its label-set
// columns instead (MetricName when it outputs one, then Attributes), and the
// number of TopKs it rewrote. Beneath each such TopK every keyed node drops
// its SeriesKey, every Project and Aggregate drops the key column, and a
// key's relabel goes back into the nearest Project above its node as that
// Project's computation of the relabelled column, so the copy is the plan the
// lowering builds without a key.
func withLabelSetTieKeys(t *testing.T, plan chplan.Node) (chplan.Node, int) {
	t.Helper()
	rewritten := 0
	keyRef := &chplan.ColumnRef{Name: chplan.SeriesKeyColumn}
	var rewrite func(n chplan.Node) (chplan.Node, bool)
	rewrite = func(n chplan.Node) (chplan.Node, bool) {
		topk, ok := n.(*chplan.TopK)
		if !ok || len(topk.TieKeys) != 1 || !topk.TieKeys[0].Equal(keyRef) {
			return chplan.RewriteChildren(n, rewrite)
		}
		rewritten++
		c := *topk
		input, relabel := stripSeriesKey(t, topk.Input)
		if relabel != nil {
			t.Fatalf("relabel %v has no Project above its keyed node", relabel)
		}
		c.Input = input
		c.TieKeys = nil
		for _, column := range []string{"MetricName", "Attributes"} {
			if slices.Contains(topk.Columns, column) {
				c.TieKeys = append(c.TieKeys, &chplan.ColumnRef{Name: column})
			}
		}
		return &c, true
	}
	out, _ := rewrite(plan)
	return out, rewritten
}

// stripSeriesKey is [withLabelSetTieKeys]'s rewrite of a keyed TopK's input:
// n without its series key, and the relabel of a key no Project above n's
// keyed node has taken back yet.
func stripSeriesKey(t *testing.T, n chplan.Node) (chplan.Node, *chplan.Projection) {
	t.Helper()
	notKey := func(name string) bool { return name != chplan.SeriesKeyColumn }
	dropKeyRoles := func(roles []chplan.Column) []chplan.Column {
		if len(roles) == 0 {
			return roles
		}
		return slices.DeleteFunc(slices.Clone(roles), func(r chplan.Column) bool { return !notKey(r.Name) })
	}
	relabelOf := func(key *chplan.SeriesKey) *chplan.Projection {
		if key == nil {
			return nil
		}
		return key.Relabel
	}
	switch v := n.(type) {
	case *chplan.RangeWindowGridNative:
		c := *v
		c.SeriesKey = nil
		return &c, relabelOf(v.SeriesKey)
	case *chplan.RangeWindowStaleResample:
		c := *v
		c.SeriesKey = nil
		return &c, relabelOf(v.SeriesKey)
	case *chplan.RangeWindow:
		c := *v
		c.SeriesKey = nil
		return &c, relabelOf(v.SeriesKey)
	case *chplan.UnionAll:
		c := *v
		c.SeriesKey = nil
		return &c, relabelOf(v.SeriesKey)
	case *chplan.Filter:
		c := *v
		input, relabel := stripSeriesKey(t, v.Input)
		c.Input = input
		return &c, relabel
	case *chplan.Aggregate:
		c := *v
		input, relabel := stripSeriesKey(t, v.Input)
		c.Input = input
		c.AggFuncs = slices.DeleteFunc(slices.Clone(v.AggFuncs), func(f chplan.AggFunc) bool { return !notKey(f.Alias) })
		c.Roles = dropKeyRoles(v.Roles)
		return &c, relabel
	case *chplan.Project:
		c := *v
		input, relabel := stripSeriesKey(t, v.Input)
		c.Input = input
		c.Projections = slices.DeleteFunc(slices.Clone(v.Projections), func(p chplan.Projection) bool {
			return !notKey(chplan.ProjectionOutputName(p))
		})
		if relabel != nil {
			i := slices.IndexFunc(c.Projections, func(p chplan.Projection) bool {
				return chplan.ProjectionOutputName(p) == relabel.Alias
			})
			if i < 0 {
				t.Fatalf("Project above relabel %v does not publish %q", relabel, relabel.Alias)
			}
			c.Projections[i] = *relabel
		}
		c.Roles = dropKeyRoles(v.Roles)
		return &c, nil
	default:
		return n, nil
	}
}

// tieAnswerRows emits plan, runs it on client and returns its rows, each
// rendered as one JSON object, sorted.
func tieAnswerRows(t *testing.T, client *chclienttest.Client, plan chplan.Node) []string {
	t.Helper()
	sql, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	rows, err := client.QueryStrings(context.Background(),
		"SELECT formatRowNoNewline('JSONEachRow', *) FROM ("+sql+") SETTINGS "+chclient.SettingExperimentalTSGridAggregate+" = 1", args...)
	if err != nil {
		t.Fatalf("query: %v\nSQL: %s", err, sql)
	}
	slices.Sort(rows)
	return rows
}
