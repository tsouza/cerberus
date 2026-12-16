//go:build chdb

package prom_test

import (
	"context"
	"slices"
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

// TestTopKSeriesKeyMatchesTiedOrder_ChDB pins that a range TopK ordering
// ties by a grid node's per-series key keeps exactly the rows the same plan
// keeps when it orders ties by the label-set columns themselves. Each case
// lowers through the native lowerers the substrate resolves, must carry a
// series key, and its answer must equal, row for row, the answer of the
// plan with the key stripped and the label-set tie keys restored, over the
// tie seed's several parts.
func TestTopKSeriesKeyMatchesTiedOrder_ChDB(t *testing.T) {
	seed, _ := tieSeed(t)
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed)
	lowerers := nativeLowerers(t, client)

	const (
		rangeStart = 5 * time.Minute
		rangeEnd   = 15 * time.Minute
	)
	for _, expr := range tieSeriesKeyExprs {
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
			tied, keyed := withLabelSetTieKeys(plan)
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
// columns instead (MetricName when it outputs one, then Attributes), every
// grid node drops its SeriesKey and every Project drops the key column, and
// the number of TopKs it rewrote.
func withLabelSetTieKeys(plan chplan.Node) (chplan.Node, int) {
	rewritten := 0
	var strip func(n chplan.Node) chplan.Node
	strip = func(n chplan.Node) chplan.Node {
		switch v := n.(type) {
		case *chplan.RangeWindowGridNative:
			c := *v
			c.SeriesKey = nil
			return &c
		case *chplan.RangeWindowStaleResample:
			c := *v
			c.SeriesKey = nil
			return &c
		case *chplan.Filter:
			c := *v
			c.Input = strip(v.Input)
			return &c
		case *chplan.Project:
			c := *v
			c.Input = strip(v.Input)
			c.Projections = slices.DeleteFunc(slices.Clone(v.Projections), func(p chplan.Projection) bool {
				return chplan.ProjectionOutputName(p) == chplan.SeriesKeyColumn
			})
			c.Roles = slices.DeleteFunc(slices.Clone(v.Roles), func(r chplan.Column) bool { return r.Name == chplan.SeriesKeyColumn })
			if len(v.Roles) == 0 {
				c.Roles = nil
			}
			return &c
		default:
			return n
		}
	}
	keyRef := &chplan.ColumnRef{Name: chplan.SeriesKeyColumn}
	var rewrite func(n chplan.Node) (chplan.Node, bool)
	rewrite = func(n chplan.Node) (chplan.Node, bool) {
		topk, ok := n.(*chplan.TopK)
		if !ok || len(topk.TieKeys) != 1 || !topk.TieKeys[0].Equal(keyRef) {
			return chplan.RewriteChildren(n, rewrite)
		}
		rewritten++
		c := *topk
		c.Input = strip(topk.Input)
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
