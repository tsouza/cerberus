//go:build chdb

package promql_test

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// desFoldMetric is this file's own metric name, distinct from every other
// name sharing the package's single chDB session.
const desFoldMetric = "double_exponential_smoothing_fold_test_metric"

// desFoldStart, desFoldEnd and desFoldStep are the range every query below
// is evaluated over; desFoldWindow is its range-vector window.
var (
	desFoldStart  = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	desFoldEnd    = desFoldStart.Add(5 * time.Minute)
	desFoldStep   = 30 * time.Second
	desFoldWindow = 2 * time.Minute
)

// desFoldSample is one seeded sample.
type desFoldSample struct {
	at    time.Time
	value float64
}

// desFoldSamples is one series whose values stress the fold's arithmetic —
// magnitudes far apart, so a reordered or fused operation rounds
// differently, and an infinity — at irregular spacing, so the windows hold
// from two to five samples.
func desFoldSamples() []desFoldSample {
	values := []float64{1e20, 1, -3.5, 7.25, 1e-300, 123456.789, 0.1, 0.2, math.Inf(1), 0.3, -2, 5e15, 3}
	offsets := []time.Duration{-110, -95, -60, -40, -35, 0, 25, 50, 90, 130, 150, 200, 290}
	out := make([]desFoldSample, len(values))
	for i, v := range values {
		out[i] = desFoldSample{at: desFoldStart.Add(offsets[i] * time.Second), value: v}
	}
	return out
}

func desFoldSeed(samples []desFoldSample) string {
	rows := make([]string, len(samples))
	for i, s := range samples {
		rows[i] = fmt.Sprintf("('%s', map('host', 'a'), toDateTime64('%s', 9), %s)",
			desFoldMetric, s.at.Format("2006-01-02 15:04:05"), strconv.FormatFloat(s.value, 'g', -1, 64))
	}
	return dupTSMetricsDDL + "\nINSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value) VALUES\n    " +
		strings.ReplaceAll(strings.Join(rows, ",\n    "), "+Inf", "inf") + ";\n"
}

// desFoldFinite is the literal-factor fold for finite factors, operation
// for operation: the fold seeded with the window's second sample and its
// first difference, the recurrence applied from the third sample on, with
// each product rounded on its own (the explicit conversions forbid a fused
// multiply-add).
func desFoldFinite(window []float64, sf, tf float64) float64 {
	oneMinusSf, oneMinusTf := 1-sf, 1-tf
	s, b := window[1], window[1]-window[0]
	for _, x := range window[2:] {
		newS := float64(sf*x) + float64(oneMinusSf*(s+b))
		b = float64(tf*(newS-s)) + float64(oneMinusTf*b)
		s = newS
	}
	return s
}

// TestDoubleExponentialSmoothing_FiniteLiteralFold_ChDB pins that a finite
// literal factor pair answers exactly what the fold always answered: every
// anchor's value, bit for bit, is the fold seeded with the second sample.
// Handling a NaN factor in the seed must not move a finite pair's answer.
func TestDoubleExponentialSmoothing_FiniteLiteralFold_ChDB(t *testing.T) {
	samples := desFoldSamples()
	fixture := newChDBFixture(t, desFoldSeed(samples))
	for _, factors := range [][2]float64{{0.5, 0.5}, {0.1, 0.9}, {0.3, 0.7}, {0.999, 0.001}} {
		sf, tf := factors[0], factors[1]
		query := fmt.Sprintf("double_exponential_smoothing(%s[2m], %v, %v)", desFoldMetric, sf, tf)
		expr, err := experimentalParser().ParseExpr(query)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", query, err)
		}
		plan, err := promql.LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelMetrics(),
			desFoldStart, desFoldEnd, desFoldStep, promql.LowerOpts{})
		if err != nil {
			t.Fatalf("lower %q: %v", query, err)
		}
		sqlText, args, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("emit %q: %v", query, err)
		}
		rows := fixture.queryOverEmitted(t, "toUnixTimestamp64Nano(TimeUnix), toString(reinterpretAsUInt64(Value))", sqlText, args)
		got := map[int64]uint64{}
		for rows.Next() {
			var at int64
			var bits string
			if err := rows.Scan(&at, &bits); err != nil {
				t.Fatalf("scan %q: %v", query, err)
			}
			if got[at], err = strconv.ParseUint(bits, 10, 64); err != nil {
				t.Fatalf("parse %q: %v", bits, err)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows %q: %v", query, err)
		}
		_ = rows.Close()

		want := map[int64]float64{}
		for anchor := desFoldStart; !anchor.After(desFoldEnd); anchor = anchor.Add(desFoldStep) {
			var window []float64
			for _, s := range samples {
				if s.at.After(anchor.Add(-desFoldWindow)) && !s.at.After(anchor) {
					window = append(window, s.value)
				}
			}
			if len(window) >= 2 {
				want[anchor.UnixNano()] = desFoldFinite(window, sf, tf)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d anchors answered, want %d", query, len(got), len(want))
		}
		for at, w := range want {
			g := math.Float64frombits(got[at])
			same := math.Float64bits(g) == math.Float64bits(w) || (math.IsNaN(g) && math.IsNaN(w))
			if !same {
				t.Errorf("%s @ %s: %v (%#x), want %v (%#x)", query, time.Unix(0, at).UTC().Format(time.TimeOnly),
					g, got[at], w, math.Float64bits(w))
			}
		}
	}
}
