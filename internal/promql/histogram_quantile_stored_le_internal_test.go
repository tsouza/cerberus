package promql

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestStoredBucketBoundNames pins which selectors the naming assumption
// covers: every plain-named selector whose `le` could reach the output,
// across both operands of a binary operation and every argument of a call,
// and none for a shape whose label algebra rules `le` out on its own.
func TestStoredBucketBoundNames(t *testing.T) {
	t.Parallel()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
	s := schema.DefaultOTelMetrics()
	for q, want := range map[string][]string{
		`up * 2`:                          {"up"},
		`abs(up)`:                         {"up"},
		`up * on() group_left reqs`:       {"reqs", "up"},
		`clamp(up, 0, 1)`:                 {"up"},
		`max_over_time(lat[5m]) - lat`:    {"lat"},
		`lat_count * 1`:                   {"lat", "lat_count"},
		`lat_sum + lat_count`:             {"lat", "lat_count", "lat_sum"},
		`info(up)`:                        {"target_info", "up"},
		`topk(2, up)`:                     {"up"},
		`sum by (job) (up)`:               nil,
		`sum(up) * 2`:                     nil,
		`vector(1)`:                       nil,
		`count_values by (job) ("v", up)`: nil,
	} {
		expr, err := p.ParseExpr(q)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", q, err)
		}
		var names []string
		carries := bucketBoundAlgebra{plainNamed: func(name string) bool {
			names = append(names, storedBucketBoundNames(name, s)...)
			return true
		}}.may(expr)
		slices.Sort(names)
		names = slices.Compact(names)
		if carries != (want != nil) || !slices.Equal(names, want) {
			t.Errorf("%s: carries %v, names %v; want names %v", q, carries, names, want)
		}
		if mayCarryBucketBound(expr) {
			t.Errorf("%s: mayCarryBucketBound = true; want the naming assumption to rule `le` out", q)
		}
	}
}

// TestStoredBucketBoundGate pins when the lowering consults the stored-`le`
// index instead of assuming a plain name stores no `le`: only when the index
// serves every table the argument reads.
func TestStoredBucketBoundGate(t *testing.T) {
	t.Parallel()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
	base := schema.DefaultOTelMetrics()
	served := func(tables ...string) schema.Metrics {
		s := base
		s.LeIndex = &schema.LeIndex{}
		s.LeIndex.Store(tables, nil)
		return s
	}
	for name, tc := range map[string]struct {
		query string
		s     schema.Metrics
		gated bool
	}{
		"no index":            {`up * 2`, base, false},
		"index serves none":   {`up * 2`, served(), false},
		"index serves gauge":  {`up * 2`, served(base.GaugeTable), false},
		"index serves both":   {`up * 2`, served(base.GaugeTable, base.SumTable), true},
		"aggregation drops":   {`sum by (job) (up)`, served(base.GaugeTable, base.SumTable), false},
		"companion unserved":  {`lat_count * 1`, served(base.GaugeTable, base.SumTable), false},
		"companion all three": {`lat_count * 1`, served(base.GaugeTable, base.SumTable, base.HistogramTable), true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr: %v", err)
			}
			at := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
			plan, err := LowerAt(context.Background(), &parser.Call{
				Func: parser.Functions["histogram_quantile"],
				Args: parser.Expressions{&parser.NumberLiteral{Val: 0.9}, expr},
			}, tc.s, at, at)
			if err != nil {
				t.Fatalf("LowerAt: %v", err)
			}
			if got := planHasStoredBucketBoundProbe(plan); got != tc.gated {
				t.Errorf("gated = %v; want %v", got, tc.gated)
			}
			if !tc.gated && !planProvablyEmpty(plan) {
				t.Error("an ungated plan must be the empty-vector fold")
			}
		})
	}
}

// planHasStoredBucketBoundProbe reports whether one of plan's Filters
// carries the stored-`le` probe, a scalar subquery in its conjunction.
func planHasStoredBucketBoundProbe(plan chplan.Node) bool {
	var probes func(e chplan.Expr) bool
	probes = func(e chplan.Expr) bool {
		switch v := e.(type) {
		case *chplan.ScalarSubquery:
			return true
		case *chplan.Binary:
			return probes(v.Left) || probes(v.Right)
		}
		return false
	}
	found := false
	chplan.Walk(plan, func(n chplan.Node) bool {
		if f, ok := n.(*chplan.Filter); ok && probes(f.Predicate) {
			found = true
		}
		return true
	})
	return found
}

// TestGateLeafScans pins where the gate lands: ANDed into a Filter directly
// over a Scan, as a new Filter over a bare Scan, and once per Scan, each with
// its own expression.
func TestGateLeafScans(t *testing.T) {
	t.Parallel()
	matcher := &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "MetricName"}, Right: &chplan.LitString{V: "up"}}
	plan := &chplan.UnionAll{Inputs: []chplan.Node{
		&chplan.Project{Input: &chplan.Filter{Input: &chplan.Scan{Table: "g"}, Predicate: matcher}},
		&chplan.Scan{Table: "s"},
	}}
	var made []chplan.Expr
	gate := func() chplan.Expr {
		e := &chplan.LitBool{V: false}
		made = append(made, e)
		return e
	}
	got := gateLeafScans(plan, gate)
	want := &chplan.UnionAll{Inputs: []chplan.Node{
		&chplan.Project{Input: &chplan.Filter{
			Input:     &chplan.Scan{Table: "g"},
			Predicate: &chplan.Binary{Op: chplan.OpAnd, Left: matcher, Right: &chplan.LitBool{V: false}},
		}},
		&chplan.Filter{Input: &chplan.Scan{Table: "s"}, Predicate: &chplan.LitBool{V: false}},
	}}
	if !got.Equal(want) {
		t.Errorf("gateLeafScans = %#v; want %#v", got, want)
	}
	if len(made) != 2 || made[0] == made[1] {
		t.Errorf("gate built %d expressions; want one per Scan", len(made))
	}
	if !plan.Inputs[0].(*chplan.Project).Input.(*chplan.Filter).Predicate.Equal(matcher) {
		t.Error("gateLeafScans changed its input plan")
	}
}

// TestStoredBucketBoundNarrowing pins the query path's half of the gate: a
// query gating an argument on stored `le` labels, lowered with a narrowing
// sink, carries the gated plan, and a [Narrowing] whose probe reads at most
// one row of the gated names carrying `le`, one arm per table, and whose
// plan is the empty-vector fold; a failing or slow probe answers through
// that fold. An ungated query offers no narrowing.
func TestStoredBucketBoundNarrowing(t *testing.T) {
	t.Parallel()
	p := parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
	s := schema.DefaultOTelMetrics()
	s.LeIndex = &schema.LeIndex{}
	s.LeIndex.Store([]string{s.GaugeTable, s.SumTable}, nil)
	at := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	for _, tc := range []struct {
		query  string
		narrow bool
	}{
		{`histogram_quantile(0.9, up * 2)`, true},
		{`histogram_quantile(0.9, up * 2) + histogram_quantile(0.5, abs(reqs))`, true},
		{`histogram_quantile(0.9, sum by (job) (up))`, false},
		{`histogram_quantile(0.9, up_bucket)`, false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr: %v", err)
			}
			var guards []ScalarGuard
			var narrowing Narrowing
			plan, err := LowerAtRangeOpts(context.Background(), expr, s, at, at, 0,
				LowerOpts{Guards: &guards, Narrowing: &narrowing})
			if err != nil {
				t.Fatalf("LowerAtRangeOpts: %v", err)
			}
			if !tc.narrow {
				if narrowing.Probe != nil {
					t.Errorf("narrowing = %+v; want none", narrowing)
				}
				return
			}
			if !planHasStoredBucketBoundProbe(plan) {
				t.Error("the main plan is not gated")
			}
			if narrowing.Name != narrowingStoredBucketBounds || !narrowing.FailureNarrows ||
				narrowing.ProbeTimeout != storedBucketBoundProbeTimeout {
				t.Errorf("narrowing = %q, FailureNarrows %v, ProbeTimeout %v; want %q, true, %v",
					narrowing.Name, narrowing.FailureNarrows, narrowing.ProbeTimeout,
					narrowingStoredBucketBounds, storedBucketBoundProbeTimeout)
			}
			if planHasStoredBucketBoundProbe(narrowing.Plan) || !planProvablyEmptyEverywhere(narrowing.Plan) {
				t.Error("the narrowing's plan is not the empty-vector fold")
			}
			limit, ok := narrowing.Probe.(*chplan.Limit)
			if !ok || limit.Count != storedBucketBoundProbeLimit {
				t.Fatalf("probe = %#v; want a one-row Limit", narrowing.Probe)
			}
			var tables []string
			chplan.Walk(narrowing.Probe, func(n chplan.Node) bool {
				if scan, ok := n.(*chplan.Scan); ok {
					if scan.Table == "" {
						t.Errorf("the probe reads %v through merge(); want one arm per table", scan.UnionTables)
					}
					tables = append(tables, scan.Table)
				}
				return true
			})
			sites := strings.Count(tc.query, "histogram_quantile")
			if len(tables) != 2*sites {
				t.Errorf("probe arms read %v; want the gauge and sum tables once per gated argument", tables)
			}
		})
	}
}

// planProvablyEmptyEverywhere reports whether plan answers no row: the
// empty-vector fold itself, or a binary operation over two such plans.
func planProvablyEmptyEverywhere(plan chplan.Node) bool {
	if planProvablyEmpty(plan) {
		return true
	}
	for _, child := range plan.Children() {
		if !planProvablyEmptyEverywhere(child) {
			return false
		}
	}
	return len(plan.Children()) > 0
}
