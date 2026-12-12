//go:build chdb

package prom_test

import (
	"slices"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/test/promqlanswer"
)

// TestOneInstantRange_MatchesPrometheus_ChDB asks query_range requests whose
// start is their end — the shaping aggregations over range functions a range
// of one instant used to fail with an unknown TimeUnix, and the operators
// whose rows it used to report at ClickHouse's own clock — and requires the
// one-step matrix the Prometheus engine answers, with the fan-out lowerings
// and with the native range-window strategies a range query takes.
func TestOneInstantRange_MatchesPrometheus_ChDB(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lowerers promql.RangeLowerers
	}{
		{"fan-out", promql.RangeLowerers{}},
		{"native", promql.RangeLowerers{
			Rate:          promql.NativeRateLowerer{Fallback: promql.FanoutRateLowerer{}},
			Increase:      promql.NativeIncreaseLowerer{Fallback: promql.FanoutIncreaseLowerer{}},
			Deriv:         promql.NativeDerivLowerer{Fallback: promql.FanoutDerivLowerer{}},
			PredictLinear: promql.NativePredictLinearLowerer{Fallback: promql.FanoutPredictLinearLowerer{}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := chclienttest.NewChDB(t)
			client.Seed(t, promqlanswer.ChDBSeed(promqlanswer.OneInstantSeries))
			h := prom.New(client, schema.DefaultOTelMetrics(), nil)
			h.Lowerers = tc.lowerers
			promqlanswer.AssertOneInstantRangesMatchPrometheus(t, promqlanswer.Serve(t, h.Mount))
		})
	}
}

// fractionalStartOffset puts a range's start, and so every step of it, half
// a second into a second.
const fractionalStartOffset = 500 * time.Millisecond

// TestFractionalStartRange_NativeMatchesPrometheus_ChDB asks range queries
// whose start falls inside a second, with the native range-window strategies
// wired. The native grid's bounds are whole seconds, so such a window stays on
// the fan-out and every step answers at its own instant.
func TestFractionalStartRange_NativeMatchesPrometheus_ChDB(t *testing.T) {
	client := chclienttest.NewChDB(t)
	client.Seed(t, promqlanswer.ChDBSeed(promqlanswer.OneInstantSeries))
	h := prom.New(client, schema.DefaultOTelMetrics(), nil)
	h.Lowerers = promql.RangeLowerers{
		Deriv:         promql.NativeDerivLowerer{Fallback: promql.FanoutDerivLowerer{}},
		PredictLinear: promql.NativePredictLinearLowerer{Fallback: promql.FanoutPredictLinearLowerer{}},
		LastOverTime:  promql.NativeLastOverTimeLowerer{Fallback: promql.FanoutLastOverTimeLowerer{}},
	}
	server := promqlanswer.Serve(t, h.Mount)
	start := promqlanswer.OneInstantAt.Add(-time.Minute + fractionalStartOffset)
	end := promqlanswer.OneInstantAt.Add(fractionalStartOffset)
	reference := promqlanswer.OracleSeries(promqlanswer.OneInstantSeries)
	for _, query := range []string{`deriv(xg[5m])`, `predict_linear(xg[5m], 60)`, `last_over_time(xg[5m])`} {
		t.Run(query, func(t *testing.T) {
			want := promqlanswer.ReferenceAnswer(t, reference, query, start, end, promqlanswer.OneInstantStep/2)
			if len(want) == 0 {
				t.Fatalf("%s: the reference engine answers no sample", query)
			}
			promqlanswer.AssertSameAnswer(t, query, promqlanswer.HandlerAnswer(t, server, query, start, end, promqlanswer.OneInstantStep/2), want, false)
		})
	}
}

// TestLargeMagnitudeRegression_NativeMatchesPrometheus_ChDB asks a handler
// wired with the native deriv and predict_linear lowerers for series whose
// values sit near 1e6 and 1e9 (range deriv, instant and range predict_linear)
// and requires the Prometheus engine's answer within the parity oracle's
// bound.
func TestLargeMagnitudeRegression_NativeMatchesPrometheus_ChDB(t *testing.T) {
	client := chclienttest.NewChDB(t)
	client.Seed(t, promqlanswer.ChDBSeed(promqlanswer.LargeMagnitudeSeries))
	h := prom.New(client, schema.DefaultOTelMetrics(), nil)
	h.Lowerers = promql.RangeLowerers{
		Deriv:         promql.NativeDerivLowerer{Fallback: promql.FanoutDerivLowerer{}},
		PredictLinear: promql.NativePredictLinearLowerer{Fallback: promql.FanoutPredictLinearLowerer{}},
	}
	promqlanswer.AssertLargeMagnitudeMatchesPrometheus(t, promqlanswer.Serve(t, h.Mount),
		slices.Concat(promqlanswer.LargeMagnitudePredictLinear, promqlanswer.LargeMagnitudeNativeDeriv))
}
