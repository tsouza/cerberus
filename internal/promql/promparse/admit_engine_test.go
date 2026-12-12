package promparse

import (
	"context"
	"errors"
	"testing"
	"time"

	prometheus "github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/util/teststorage"
)

// engineMaxSamples and engineTimeout bound the reference engine the
// refusal parity test builds queries with; no query it builds reads a
// sample.
const (
	engineMaxSamples = 1000
	engineTimeout    = time.Minute
)

// TestPrepareRefusesWhatPrometheusRefuses pins every duration refusal
// against the pinned Prometheus engine itself: for each query, instant and
// range, Prepare refuses with the error text, position included, the
// engine's query construction refuses it with, and admits what the engine
// builds. A parse error the grammar raises itself (`foo[5s/0d]`) never
// reaches Prepare, as it never reaches the engine's PreprocessExpr.
func TestPrepareRefusesWhatPrometheusRefuses(t *testing.T) {
	t.Parallel()
	storage := teststorage.New(t)
	t.Cleanup(func() { _ = storage.Close() })
	engine := prometheus.NewEngine(prometheus.EngineOpts{
		MaxSamples:           engineMaxSamples,
		Timeout:              engineTimeout,
		EnableAtModifier:     true,
		EnableNegativeOffset: true,
		Parser:               New(),
	})
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	start, step := end.Add(-time.Hour), time.Minute
	for _, q := range []string{
		`rate(m[2m-2m])`,
		`rate(m[1m+1m])`,
		`rate(m[1m-step()])`,
		`rate(m[step()])`,
		`max_over_time(m[5m:step()])`,
		`max_over_time(m[range():1m])`,
		`m offset (1m / (1m - 1m))`,
		`rate(m[1m] offset (2m % (1m - 1m)))`,
		`m offset +(5m)`,
		`m offset -(-5m)`,
		`m offset -(2m)`,
		`max_over_time(m[10m:1m] offset +(5m))`,
		`sum_over_time(m[max_of(1m, 2m)])`,
		`sum_over_time(m[min_of(1m, -2m)])`,
		`rate(m[10^400])`,
		`m offset (10^400)`,
		`rate(m[step()*1e9*1e9])`,
		`rate(m[1ms/2])`,
		`max_over_time(m[1m:1ms/2])`,
		`rate(m[2m-2m]) + max_over_time(m[1m:1m-1m])`,
		`max_over_time(m[1m-1m:1m-1m] offset (1m/(1m-1m)))`,
	} {
		for _, rq := range []struct {
			name string
			req  Request
			eval func() error
		}{
			{"instant", Request{}, func() error {
				_, err := engine.NewInstantQuery(context.Background(), storage, nil, q, end)
				return err
			}},
			{"range", Request{Step: step, Range: end.Sub(start)}, func() error {
				_, err := engine.NewRangeQuery(context.Background(), storage, nil, q, start, end, step)
				return err
			}},
		} {
			t.Run(rq.name+"/"+q, func(t *testing.T) {
				expr, err := New().ParseExpr(q)
				if err != nil {
					t.Fatalf("ParseExpr(%q): %v", q, err)
				}
				_, got := Prepare(expr, rq.req)
				want := rq.eval()
				switch {
				case want == nil && got != nil:
					t.Fatalf("Prepare refused %q with %v; Prometheus builds it", q, got)
				case want != nil && got == nil:
					t.Fatalf("Prepare admitted %q; Prometheus refuses it with %v", q, want)
				case want != nil:
					var de *DurationError
					if !errors.As(got, &de) || got.Error() != want.Error() {
						t.Fatalf("Prepare refused %q with %v, want the *DurationError %q", q, got, want)
					}
				}
			})
		}
	}
}
