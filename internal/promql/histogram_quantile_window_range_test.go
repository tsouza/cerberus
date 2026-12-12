// Tests in this file pin the invariant the two aggregated histogram-quantile
// lowerings rest on: every [histogramAggShape] that [matchHistogramAggIdiom]
// yields carries a STRICTLY POSITIVE windowRange. Both
// [lowerHistogramQuantileAgg] and [lowerHistogramQuantileNativeAgg] bind the
// window's left bound and its staleness lower bound unconditionally from that
// field, so a non-positive value would emit a degenerate window — a
// zero-width `TimeUnix` range on the classic path, and a scan with no lower
// time bound at all once the staleness predicate is dropped.
package promql

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/promql/promparse"
	"github.com/tsouza/cerberus/internal/schema"
)

// windowRangeProbeParser IS the parser every production cerberus entry point
// parses with, not a copy of its options: [promparse.New] is the single
// construction site, so this pin cannot stay green while a production site
// diverges. It used to spell `parser.Options{EnableExperimentalFunctions: true}`
// itself, which made it an eleventh copy asserting about the other ten.
//
// promparse.New parses duration expressions, whose zero Range
// [TestPreprocessReadsMatrixRangeFromItsExpression] pins the matcher never
// reads.
var windowRangeProbeParser = promparse.New()

// histogramQuantileShapeCorpus enumerates the histogram_quantile arguments
// that can reach [matchHistogramAggIdiom]: both histogram families, every
// selector spelling the matcher's own name test distinguishes, every
// aggregation wrapper, both window arms (the #1692 no-range-wrapper arm and
// each supported range-vector function), and every eval modifier.
//
// The phi argument is deliberately absent: the matcher only ever inspects
// `c.Args[1]`, so varying `c.Args[0]` would multiply the corpus without
// reaching a single new shape.
func histogramQuantileShapeCorpus() []string {
	metrics := []string{
		"http_req_duration_seconds_bucket",
		"http_req_duration_exp_hist",
	}
	selectors := []string{
		"%s",
		`%s{job="api"}`,
		`%s{le="0.5"}`,
		`%s{le=~"0\\.5|1"}`,
		`%s{job!="api", le!="+Inf"}`,
		`{__name__=~"%s"}`,
	}
	// "" is the #1692 arm: an aggregation directly over a bucket selector,
	// with no range-vector wrapper at all.
	windows := []string{
		"",
		"rate(%s[1s])",
		"rate(%s[30s])",
		"rate(%s[5m])",
		"rate(%s[1h])",
		"rate(%s[1d])",
		"increase(%s[1s])",
		"increase(%s[5m])",
		"sum_over_time(%s[5m])",
		"sum_over_time(%s[2h])",
	}
	aggregations := []string{
		"",
		"sum",
		"sum by(le)",
		"sum by(le, job)",
		"sum without(le)",
		"sum without(job)",
		"sum by(job)",
		"avg by(le)",
		"max by(le)",
		"min by(le)",
		"count by(le)",
		"group by(le)",
		"stddev by(le)",
		"quantile by(le)",
		"topk by(le)",
	}
	modifiers := []string{"", " offset 5m", " offset -5m", " @ 1700000000", " @ start()", " @ end()"}

	seen := map[string]bool{}
	var out []string
	for _, metric := range metrics {
		for _, selector := range selectors {
			base := fmt.Sprintf(selector, metric)
			for _, modifier := range modifiers {
				for _, window := range windows {
					inner := base + modifier
					if window != "" {
						// The modifier binds inside the range-vector call:
						// `rate(m[5m] offset 5m)`.
						inner = strings.TrimSuffix(fmt.Sprintf(window, base), ")") + modifier + ")"
					}
					for _, aggregation := range aggregations {
						arg := inner
						switch {
						case aggregation == "":
						case strings.HasPrefix(aggregation, "quantile"), strings.HasPrefix(aggregation, "topk"):
							arg = aggregation + "(2, " + inner + ")"
						default:
							arg = aggregation + "(" + inner + ")"
						}
						q := "histogram_quantile(0.9, " + arg + ")"
						if !seen[q] {
							seen[q] = true
							out = append(out, q)
						}
					}
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// TestMatchHistogramAggIdiomAlwaysYieldsPositiveWindowRange sweeps
// [histogramQuantileShapeCorpus] and pins that no accepted shape carries a
// non-positive windowRange.
//
// The two assignments the matcher makes are
// histogram_quantile.go:`windowRange: lookback` (the #1692
// no-range-wrapper arm; the query's staleness window, which this sweep
// passes as instantLookback, qlcommon.InstantLookback, 5m) and
// histogram_quantile.go:`windowRange: ms.Range` (the rate / increase /
// sum_over_time arm), and this test fails the moment either stops being
// strictly positive.
func TestMatchHistogramAggIdiomAlwaysYieldsPositiveWindowRange(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	corpus := histogramQuantileShapeCorpus()
	matched := 0
	for _, q := range corpus {
		expr, err := windowRangeProbeParser.ParseExpr(q)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", q, err)
		}
		call, ok := expr.(*parser.Call)
		if !ok || len(call.Args) != 2 {
			t.Fatalf("ParseExpr(%q) is not a two-argument Call: %T", q, expr)
		}
		shape, ok := matchHistogramAggIdiom(call.Args[1], s, instantLookback)
		if !ok {
			continue
		}
		matched++
		if shape.windowRange <= 0 {
			t.Fatalf("matchHistogramAggIdiom(%q) yielded windowRange = %v; "+
				"lowerHistogramQuantileAgg and lowerHistogramQuantileNativeAgg "+
				"bind the window's left bound and staleness lower bound from it "+
				"unconditionally, so a non-positive value emits a degenerate window",
				q, shape.windowRange)
		}
	}
	// A corpus that stopped matching would pass the loop above vacuously.
	if matched < len(corpus)/2 {
		t.Fatalf("matchHistogramAggIdiom accepted %d of %d corpus arguments; "+
			"the corpus has stopped exercising the matcher", matched, len(corpus))
	}
}

// TestPreprocessReadsMatrixRangeFromItsExpression pins the other half of the
// invariant: `ms.Range`, the matcher's second windowRange source, is never
// read as the zero the grammar leaves for a duration expression, and a
// computed range that is not positive never reaches the window-bound
// helpers.
//
// The grammar rejects a non-positive literal range outright. A duration
// EXPRESSION (`[1m+1m]`, `[2m-2m]`, `[step()]`) parses, with MatrixSelector.Range
// left at zero and the value in RangeExpr; [preprocessQuery], which every
// lowering entry point runs before anything reads the AST, either evaluates it
// into Range or refuses the query with a *promparse.DurationError, as
// Prometheus's engine does. The guard holds with no parser option: the parser
// accepts every expression below.
//
// An expression under a millisecond (`[1ms/2]`) passes the engine's
// positivity check and truncates to a zero range, as Prometheus reads it too.
// lowerHistogramQuantile answers that window with the empty vector before
// the aggregated lowerings bind it; the spec fixtures
// histogram_quantile_classic_submillisecond_range_expr and
// histogram_quantile_native_submillisecond_range_expr pin that such a window
// answers what Prometheus answers.
func TestPreprocessReadsMatrixRangeFromItsExpression(t *testing.T) {
	t.Parallel()

	for _, q := range []string{
		"rate(http_req_duration_seconds_bucket[0s])",
		"rate(http_req_duration_seconds_bucket[0m])",
		"rate(http_req_duration_seconds_bucket[0])",
		"rate(http_req_duration_seconds_bucket[-5m])",
		"histogram_quantile(0.9, sum by(le)(rate(http_req_duration_seconds_bucket[0s])))",
	} {
		if _, err := windowRangeProbeParser.ParseExpr(q); err == nil {
			t.Fatalf("ParseExpr(%q) succeeded; the grammar refuses a non-positive literal range", q)
		}
	}

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	requests := map[string]struct {
		start, end time.Time
		step       time.Duration
	}{
		"instant": {start, start, 0},
		"range":   {start, start.Add(time.Hour), time.Minute},
	}
	for _, q := range []string{
		"rate(http_req_duration_seconds_bucket[1m+1m])",
		"rate(http_req_duration_seconds_bucket[2m-2m])",
		"rate(http_req_duration_seconds_bucket[1m*0])",
		"rate(http_req_duration_seconds_bucket[step()])",
		"rate(http_req_duration_seconds_bucket[range()])",
		"rate(http_req_duration_seconds_bucket[1m-step()])",
		"histogram_quantile(0.9, sum by(le)(rate(http_req_duration_seconds_bucket[1m+1m])))",
		"histogram_quantile(0.9, sum by(le)(rate(http_req_duration_seconds_bucket[2m-2m])))",
		"histogram_quantile(0.9, sum by(le)(rate(http_req_duration_seconds_bucket[step()])))",
		"rate(http_req_duration_seconds_bucket[1ms/2])",
		"histogram_quantile(0.9, sum by(le)(rate(http_req_duration_seconds_bucket[1ms/2])))",
		"histogram_quantile(0.9, sum(rate(http_req_duration_exp_hist[1ms/2])))",
		"histogram_quantile(0.9, sum by(le)(increase(http_req_duration_seconds_bucket[1ms/2])))",
	} {
		expr, err := windowRangeProbeParser.ParseExpr(q)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", q, err)
		}
		for name, req := range requests {
			pre, err := preprocessQuery(expr, req.start, req.end, req.step)
			if err != nil {
				var de *promparse.DurationError
				if !errors.As(err, &de) {
					t.Fatalf("%s %q: preprocessQuery refused with %v, want a *promparse.DurationError", name, q, err)
				}
				continue
			}
			var window time.Duration
			parser.Inspect(pre, func(node parser.Node, _ []parser.Node) error {
				ms, ok := node.(*parser.MatrixSelector)
				if !ok || ms.RangeExpr == nil {
					return nil
				}
				want, _ := promparse.EvalDuration(ms.RangeExpr, req.step, req.end.Sub(req.start), false)
				if ms.Range != want {
					t.Fatalf("%s %q: a MatrixSelector reaches the lowering with Range %v, want its expression's %v", name, q, ms.Range, want)
				}
				window = ms.Range
				return nil
			})
			call, ok := pre.(*parser.Call)
			if !ok || call.Func.Name != "histogram_quantile" {
				continue
			}
			s := schema.DefaultOTelMetrics()
			shape, ok := matchHistogramAggIdiom(call.Args[1], s, instantLookback)
			if !ok || shape.windowRange != window {
				t.Fatalf("%s %q: matchHistogramAggIdiom = %v, windowRange %v; want a match with the window %v", name, q, ok, shape.windowRange, window)
			}
			if window > 0 {
				continue
			}
			plan, err := lowerHistogramQuantile(call, s, lowerCtx{
				start: req.start, end: req.end, step: req.step,
				lowerers:       RangeLowerers{}.withDefaults(),
				resourceBounds: DefaultResourceBounds().withDefaults(),
			})
			if err != nil || !planProvablyEmpty(plan) {
				t.Fatalf("%s %q: the window %v lowers to %T, %v; want the empty vector, without reaching the window-bound helpers", name, q, window, plan, err)
			}
		}
	}
}
