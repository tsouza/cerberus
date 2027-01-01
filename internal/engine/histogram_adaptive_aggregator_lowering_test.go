package engine_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
)

const (
	settingAdaptiveAggregator = "enable_adaptive_aggregator"
	// adaptiveAggregatorOff is the literal value the #3986 measurement
	// validated, written out so a rule that stamped 1 (a no-op) would fail.
	adaptiveAggregatorOff = 0

	settingFreezeThresholdBytes = "adaptive_aggregator_freeze_threshold_bytes"
	// noFreezeByteLimit is the literal value the #5062 measurement
	// validated: any other one keeps a byte limit.
	noFreezeByteLimit = 0

	adaptiveExpMetric     = "svc_http_request_duration_seconds_native_exp_hist"
	adaptiveClassicMetric = "svc_http_request_duration_seconds_bucket"
)

var (
	adaptiveServer268 = chopt.Version{Major: 26, Minor: 8, Patch: 36}
	adaptiveServer266 = chopt.Version{Major: 26, Minor: 6, Patch: 8}
	adaptiveEvalEnd   = time.Unix(1787044440, 0).UTC()
)

// adaptiveDispatch resolves the auto selection on server and returns the
// boot wiring cmd/cerberus builds from it: the lowerer table and the
// settings rules.
func adaptiveDispatch(t *testing.T, server chopt.Version) (promql.RangeLowerers, engine.SettingsRules) {
	t.Helper()
	set, _, err := chopt.Resolve(chopt.Config{Optimizations: chopt.SelectionAuto, Capability: chopt.CapabilityAvailable}, server)
	if err != nil {
		t.Fatalf("resolve auto on %s: %v", server, err)
	}
	rules := choptwire.SettingsRules(set, schema.DefaultOTelMetrics(), schema.DefaultOTelTraces(), schema.DefaultOTelLogs())
	return choptwire.RangeLowerers(set), rules
}

// lowerPromQLWith lowers q through lowerers, as an instant query at
// adaptiveEvalEnd or as a one-hour query_range at a one-minute step.
func lowerPromQLWith(t *testing.T, lowerers promql.RangeLowerers, q string, rangeQuery bool) chplan.Node {
	t.Helper()
	expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(q)
	if err != nil {
		t.Fatalf("parse %s: %v", q, err)
	}
	start, step := adaptiveEvalEnd, time.Duration(0)
	if rangeQuery {
		start, step = adaptiveEvalEnd.Add(-time.Hour), time.Minute
	}
	plan, err := promql.LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelMetrics(), start, adaptiveEvalEnd, step, promql.LowerOpts{Lowerers: lowerers})
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	return plan
}

// TestHistogramAdaptiveAggregatorOff_RealLowerings runs the
// enable_adaptive_aggregator=0 rule over what production lowers on a 26.8
// server: the auto selection, choptwire's lowerer table and settings rules,
// and the full shared settings seam. A statement whose every sample reduction
// is a per-series window or sits above one is stamped. An instant query's
// classic-histogram window, a histogram selector's lookback and a histogram
// merge with no window beneath it are no such window, so a statement carrying one of
// them is not stamped, because the setting covers every subquery (#3986,
// #4934). A range query's latest-sample grid is a window that stages nothing,
// so a statement of those alone is not stamped either (#5196).
func TestHistogramAdaptiveAggregatorOff_RealLowerings(t *testing.T) {
	lowerers, rules := adaptiveDispatch(t, adaptiveServer268)
	if !rules.HistogramAdaptiveAggregatorOff {
		t.Fatalf("auto selection on %s leaves HistogramAdaptiveAggregatorOff off", adaptiveServer268)
	}

	plural := `histogram_quantiles(sum by (http_route) (rate(` + adaptiveExpMetric + `[5m])), "quantile", 0.5, 0.9, 0.95)`
	single := `histogram_quantile(0.95, sum by (http_route) (rate(` + adaptiveExpMetric + `[5m])))`
	classicRate := `histogram_quantile(0.95, sum by (http_route, le) (rate(` + adaptiveClassicMetric + `[5m])))`
	classicMerge := `histogram_quantile(0.95, sum by (http_route, le) (` + adaptiveClassicMetric + `))`
	bareExp := `histogram_quantile(0.9, sum by (http_route) (` + adaptiveExpMetric + `))`

	const both, instantOnly, rangeOnly, neither = "instant range", "instant", "range", ""
	tests := []struct {
		name    string
		query   string
		stamped string
	}{
		{"plural quantile over rate", plural, both},
		{"single quantile over rate", single, both},
		{"quantile over increase", `histogram_quantile(0.5, sum by (http_route) (increase(` + adaptiveExpMetric + `[5m])))`, both},
		{"quantile over irate", `histogram_quantile(0.5, sum by (http_route) (irate(` + adaptiveExpMetric + `[5m])))`, both},
		{"two counter windows", single + ` / on(http_route) ` + plural, both},
		{"aggregate over a counter window's aggregate", `max(sum by (http_route) (histogram_count(rate(` + adaptiveExpMetric + `[5m]))))`, both},
		{"classic quantile over rate", classicRate, rangeOnly},
		{"classic merge", classicMerge, neither},
		{"bare exponential selector", bareExp, neither},
		{"exp sum_over_time", `histogram_quantile(0.9, sum by (http_route) (sum_over_time(` + adaptiveExpMetric + `[5m])))`, neither},
		{"scalar rate", `sum by (job) (rate(http_requests_total[5m]))`, both},
		{"scalar avg_over_time", `sum by (job) (avg_over_time(up[5m]))`, both},
		{"scalar max_over_time", `max by (job) (max_over_time(up[5m]))`, both},
		{"scalar bare selector", `sum by (job) (up)`, instantOnly},
		{"scalar bare selector beside a bare exponential selector", bareExp + ` / on() count(up)`, neither},
		{"classic merge beside a counter window", classicMerge + ` / on(http_route) ` + single, neither},
		{"bare exponential selector beside a counter window", bareExp + ` / on(http_route) ` + single, neither},
		{"scalar rate beside a counter window", `rate(http_requests_total[5m]) and on() count(histogram_count(rate(` + adaptiveExpMetric + `[5m])))`, both},
	}
	for _, tc := range tests {
		for _, rangeQuery := range []bool{false, true} {
			mode := "instant"
			if rangeQuery {
				mode = "range"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				got := engine.SharedQuerySettingsForTest(rules, lowerPromQLWith(t, lowerers, tc.query, rangeQuery), telemetry.QLPromQL)[settingAdaptiveAggregator]
				stamped := strings.Contains(tc.stamped, mode)
				if stamped && got != adaptiveAggregatorOff {
					t.Errorf("%s = %v; want %v", settingAdaptiveAggregator, got, adaptiveAggregatorOff)
				}
				if !stamped && got != nil {
					t.Errorf("%s = %v; want absent", settingAdaptiveAggregator, got)
				}
			})
		}
	}
}

// TestManyGroupsAboveAWindowKeepTheAdaptiveAggregator lowers PromQL as
// production does on 26.8 and requires a range query that keeps a group per
// step of each series, or of each group another aggregate or a match on some
// labels reads again, to carry neither adaptive-aggregator setting:
// per-thread tables would hold a copy of each group per thread (#5196). A
// range query over latest samples alone carries neither whatever it groups,
// because its windows stage nothing. The same query at one instant, and any
// other query whose groups nothing reads again, switches the aggregator off.
func TestManyGroupsAboveAWindowKeepTheAdaptiveAggregator(t *testing.T) {
	lowerers, rules := adaptiveDispatch(t, adaptiveServer268)
	const wide, narrow = true, false
	for _, tc := range []struct {
		query string
		wide  bool
	}{
		{`count(count by (namespace, pod) (up))`, wide},
		{`max by (node) (sum by (node, pod) (rate(http_requests_total[5m])))`, wide},
		{`up * on(pod) group_left(node) kube_pod_info`, wide},
		{`sum by (node) (up * on(pod) group_left(node) kube_pod_info)`, wide},
		{`rate(a_total[5m]) / ignoring(code) rate(b_total[5m])`, wide},
		{`sum by (namespace, pod) (up)`, wide},
		{`max by (instance) (up) + on(instance) max by (instance) (up)`, wide},
		{`max by (instance) (up) and max by (instance) (up)`, wide},
		{`sum by (job) (avg_over_time(up[5m]))`, narrow},
		{`topk(5, sum by (pod) (rate(http_requests_total[5m])))`, narrow},
		{`rate(a_total[5m]) / rate(b_total[5m])`, narrow},
		{`sum by (job) (rate(a_total[5m])) / on(job) sum by (job) (rate(b_total[5m]))`, wide},
		{`sum by (job) (rate(a_total[5m])) / sum by (job) (rate(b_total[5m]))`, narrow},
		{`sum by (job) (increase(a_total[5m])) or sum by (job) (increase(b_total[5m]))`, narrow},
		{`histogram_quantile(0.95, sum by (http_route, le) (rate(` + adaptiveClassicMetric + `[5m])))`, narrow},
	} {
		for _, rangeQuery := range []bool{false, true} {
			if !rangeQuery && strings.Contains(tc.query, adaptiveClassicMetric) {
				continue // an instant classic window carries neither setting
			}
			got := engine.SharedQuerySettingsForTest(rules, lowerPromQLWith(t, lowerers, tc.query, rangeQuery), telemetry.QLPromQL)
			var wantOff any = adaptiveAggregatorOff
			if tc.wide && rangeQuery {
				wantOff = nil
			}
			if off, limit := got[settingAdaptiveAggregator], got[settingFreezeThresholdBytes]; off != wantOff || limit != nil {
				t.Errorf("%s (range %v): %s = %v, %s = %v; want %v and none", tc.query, rangeQuery,
					settingAdaptiveAggregator, off, settingFreezeThresholdBytes, limit, wantOff)
			}
		}
	}
}

// TestHistogramAdaptiveAggregatorOff_RealLoweringBelow268StampsNothing pins
// the version gate end to end: on 26.6 the auto selection leaves the feature
// out, so a counter window carries no setting a 26.6 server would reject.
func TestHistogramAdaptiveAggregatorOff_RealLoweringBelow268StampsNothing(t *testing.T) {
	lowerers, rules := adaptiveDispatch(t, adaptiveServer266)
	q := `histogram_quantile(0.95, sum by (http_route) (rate(` + adaptiveExpMetric + `[5m])))`
	if got := engine.SharedQuerySettingsForTest(rules, lowerPromQLWith(t, lowerers, q, false), telemetry.QLPromQL)[settingAdaptiveAggregator]; got != nil {
		t.Errorf("%s on %s = %v; want absent", settingAdaptiveAggregator, adaptiveServer266, got)
	}
}

// TestLogQLWindowsKeepTheAdaptiveAggregator lowers LogQL range aggregations
// as production does and requires each to keep the adaptive aggregator and
// drop its byte limit: a log line's labels often name a series of its own,
// which per-thread tables hold several copies of (#5062). A plan with no
// window, and every plan below 26.8, carries neither setting.
func TestLogQLWindowsKeepTheAdaptiveAggregator(t *testing.T) {
	const windowed, plain = true, false
	tests := []struct {
		query    string
		windowed bool
	}{
		{`sum(sum_over_time({service_name="a"} | logfmt | unwrap n [5m]))`, windowed},
		{`sum by (route) (quantile_over_time(0.9, {service_name="a"} | logfmt | unwrap n [5m]))`, windowed},
		{`max_over_time({service_name="a"} | logfmt | unwrap n [5m])`, windowed},
		{`sum(count_over_time({service_name="a"}[5m]))`, windowed},
		{`sum(bytes_over_time({service_name="a"}[5m]))`, windowed},
		{`sum(rate({service_name="a"} | logfmt [5m]))`, windowed},
		{`{service_name="a"} | logfmt`, plain},
	}
	for _, server := range []chopt.Version{adaptiveServer268, adaptiveServer266} {
		_, rules := adaptiveDispatch(t, server)
		for _, tc := range tests {
			for _, step := range []time.Duration{0, time.Minute} {
				lang := &logql.Lang{Schema: schema.DefaultOTelLogs(), Start: adaptiveEvalEnd, End: adaptiveEvalEnd, Step: step}
				if step > 0 {
					lang.Start = adaptiveEvalEnd.Add(-time.Hour)
				}
				dr, err := (&engine.Engine{Optimizer: optimizer.Default()}).DryRunSQL(context.Background(), lang, tc.query)
				if err != nil {
					t.Fatalf("lower %s: %v", tc.query, err)
				}
				got := engine.SharedQuerySettingsForTest(rules, dr.Plan, lang.Name())
				if off := got[settingAdaptiveAggregator]; off != nil {
					t.Errorf("%s: %s at step %s: %s = %v; want absent", server, tc.query, step, settingAdaptiveAggregator, off)
				}
				var want any
				if tc.windowed && server == adaptiveServer268 {
					want = noFreezeByteLimit
				}
				if limit := got[settingFreezeThresholdBytes]; limit != want {
					t.Errorf("%s: %s at step %s: %s = %v; want %v", server, tc.query, step, settingFreezeThresholdBytes, limit, want)
				}
			}
		}
	}
}
