package promql

import (
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestQuantileRankWalk_ReachesEveryConstructionSite pins the ONE thing
// promql.QuantileRankWalkLowerer's boot-wired seam depends on that no
// TXTAR fixture can reach: every one of the FOUR places that build a
// chplan.HistogramQuantile node propagates ctx.lowerers.QuantileRankWalk
// into UseNativeQuantileAggregate. Unlike the ClickHouse-native
// timeSeries*ToGrid family, the spec lane's marker-section mechanism
// (internal/promql/lower_test.go's wireNativeStrategies) only threads
// LowerOpts.Lowerers through the RANGE-mode branch — the two INSTANT
// construction sites (lowerHistogramQuantileClassicBare,
// lowerHistogramQuantileAgg) and the float-domain one
// (lowerHistogramQuantileClassicFloat) are unreachable from a TXTAR
// fixture's marker section, since promql.LowerAt itself takes no
// LowerOpts. This test is what closes that gap for the wiring; the
// emitted SQL shape those four sites feed is independently proven correct
// by internal/chsql's own real-CH differential
// (TestHistogramQuantile_RankWalkNative_DifferentialRealCH) and by
// test/spec/promql/histogram_quantile_classic_range_step_native.txtar
// (the one shape reachable through the marker-section mechanism).
//
// The float-domain site keeps a signed ladder (topk over sum_over_time) off
// the native rank walk whichever lowerer is wired, so its wiring is pinned
// through the native bucket-rate route, whose ladder is non-negative; the
// signed case pins that it stays off.
func TestQuantileRankWalk_ReachesEveryConstructionSite(t *testing.T) {
	t.Parallel()
	for _, tt := range rankWalkSites {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, native := range []bool{false, true} {
				var rankWalk QuantileRankWalkLowerer
				if native {
					rankWalk = NativeQuantileRankWalkLowerer{}
				}
				hq := findHistogramQuantile(tt.lower(t, rankWalk))
				if hq == nil {
					t.Fatalf("lower(%q, native=%v): plan has no HistogramQuantile node", tt.query, native)
				}
				got := hq.UseNativeQuantileAggregate
				want := native && !tt.signedLadder
				if got != want {
					t.Errorf("lower(%q, native=%v): HistogramQuantile.UseNativeQuantileAggregate = %v, want %v",
						tt.query, native, got, want)
				}
				if hq.BucketCountsSigned != tt.signedLadder {
					t.Errorf("lower(%q, native=%v): HistogramQuantile.BucketCountsSigned = %v, want %v",
						tt.query, native, hq.BucketCountsSigned, tt.signedLadder)
				}
			}
		})
	}
}

// TestKernelQuantileRankWalk_MarksWhatTheKernelAnswers: the kernel strategy
// names its function on every classic quantile at a literal phi, whichever
// strategy it wraps, and on no other node; and the plan without the name is the
// one the wrapped strategy lowers alone.
func TestKernelQuantileRankWalk_MarksWhatTheKernelAnswers(t *testing.T) {
	t.Parallel()

	const function = "xCerbHistogramQuantile_test"
	type choice struct {
		rankWalkSite
		kernel bool
	}
	choices := []choice{
		{rankWalkSite{name: "computed phi", query: `histogram_quantile(scalar(phi), http_server_request_duration_bucket)`}, false},
		{rankWalkSite{name: "fraction", query: `histogram_fraction(0, 0.2, http_server_request_duration_bucket)`}, false},
		{rankWalkSite{name: "phi above 1", query: `histogram_quantile(2, http_server_request_duration_bucket)`}, true},
		{rankWalkSite{name: "plural", query: `histogram_quantiles(http_server_request_duration_bucket, "q", 0.5, 0.9, -1)`}, true},
	}
	for _, site := range rankWalkSites {
		choices = append(choices, choice{site, true})
	}
	for _, tt := range choices {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, fallback := range []QuantileRankWalkLowerer{FanoutQuantileRankWalkLowerer{}, NativeQuantileRankWalkLowerer{}} {
				plan := tt.lower(t, KernelQuantileRankWalkLowerer{Function: function, Fallback: fallback})
				want := ""
				if tt.kernel {
					want = function
				}
				found := 0
				chplan.WalkDeep(plan, func(n chplan.Node) bool {
					hq, ok := n.(*chplan.HistogramQuantile)
					if plural, isPlural := n.(*chplan.HistogramQuantiles); isPlural {
						hq, ok = plural.Histogram, true
					}
					if ok {
						found++
						if hq.NativeKernel != want {
							t.Errorf("%T: NativeKernel = %q, want %q", fallback, hq.NativeKernel, want)
						}
					}
					return true
				})
				if found == 0 {
					t.Fatalf("%T: the plan holds no classic quantile", fallback)
				}
				if chplan.HasNativeKernel(plan) != tt.kernel {
					t.Errorf("%T: HasNativeKernel = %v, want %v", fallback, !tt.kernel, tt.kernel)
				}
				if alone := tt.lower(t, fallback); !chplan.WithoutNativeKernels(plan).Equal(alone) {
					t.Errorf("%T: the plan without its kernel is not the one the strategy lowers alone", fallback)
				}
			}
		})
	}
}

// rankWalkSite is one query whose lowering builds a chplan.HistogramQuantile,
// and the lowering state it needs.
type rankWalkSite struct {
	name      string
	query     string
	rangeMode bool
	// nativeRateGrid wires the native rate-grid strategy, whose bucket
	// rates the float-domain reassembly folds into a non-negative ladder.
	nativeRateGrid bool
	// signedLadder marks a float-domain ladder of an arbitrary float
	// expression (chplan.HistogramQuantile.BucketCountsSigned): it stays
	// off the native rank walk whichever lowerer is wired.
	signedLadder bool
}

// rankWalkSites cover every place a chplan.HistogramQuantile is built.
var rankWalkSites = []rankWalkSite{
	{name: "instant bare selector", query: `histogram_quantile(0.9, http_server_request_duration_bucket)`},
	{name: "instant cross-series merge", query: `histogram_quantile(0.5, quantile by (le) (0.9, rate(http_server_request_duration_bucket[5m])))`},
	{name: "float-domain over native bucket rates", query: `histogram_quantile(0.9, sum by(le)(rate(http_server_request_duration_bucket[5m])))`, rangeMode: true, nativeRateGrid: true},
	{name: "float-domain signed ladder (topk)", query: `histogram_quantile(0.5, topk by(le) (2, sum_over_time(http_server_request_duration_bucket[5m])))`, signedLadder: true},
	{name: "range bare selector", query: `histogram_quantile(0.9, http_server_request_duration_bucket)`, rangeMode: true},
	{name: "range aggregated", query: `histogram_quantile(0.9, sum by(le)(rate(http_server_request_duration_bucket[5m])))`, rangeMode: true},
}

// lower lowers the site's query with rankWalk as the quantile strategy.
func (site rankWalkSite) lower(t *testing.T, rankWalk QuantileRankWalkLowerer) chplan.Node {
	t.Helper()
	expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(site.query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", site.query, err)
	}
	lowerers := RangeLowerers{QuantileRankWalk: rankWalk}
	if site.nativeRateGrid {
		lowerers.Rate = NativeRateLowerer{Fallback: FanoutRateLowerer{}}
	}
	ctx := lowerCtx{lowerers: lowerers.withDefaults(), resourceBounds: DefaultResourceBounds()}
	if site.rangeMode {
		ctx.start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		ctx.end = ctx.start.Add(5 * time.Minute)
		ctx.step = time.Minute
	}
	plan, err := lowerRoot(expr, schema.DefaultOTelMetrics(), ctx)
	if err != nil {
		t.Fatalf("lower(%q, %T): %v", site.query, rankWalk, err)
	}
	return plan
}

// findHistogramQuantile returns the first *chplan.HistogramQuantile node in
// root, or nil when the plan carries none.
func findHistogramQuantile(root chplan.Node) *chplan.HistogramQuantile {
	var found *chplan.HistogramQuantile
	var walk func(chplan.Node)
	walk = func(n chplan.Node) {
		if n == nil || found != nil {
			return
		}
		if hq, isHQ := n.(*chplan.HistogramQuantile); isHQ {
			found = hq
			return
		}
		for _, c := range n.Children() {
			walk(c)
		}
	}
	walk(root)
	return found
}
