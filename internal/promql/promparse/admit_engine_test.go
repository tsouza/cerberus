package promparse

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	prometheus "github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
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

// TestDurationArithmeticOutsideDurationsIsNoDurationNode pins the queries
// spelt with duration literals and the duration functions outside a
// range, a subquery step or an offset: the parser reads each as numbers,
// an arithmetic operation, parentheses or a call, with no duration
// expression node in the tree, Prepare admits it, and the pinned
// Prometheus engine answers it, instant and range, with the scalar listed.
// internal/api/prom's chDB suite holds cerberus's answers to the same
// queries to the engine's.
func TestDurationArithmeticOutsideDurationsIsNoDurationNode(t *testing.T) {
	t.Parallel()
	storage := teststorage.New(t)
	t.Cleanup(func() { _ = storage.Close() })
	engine := prometheus.NewEngine(prometheus.EngineOpts{
		MaxSamples: engineMaxSamples,
		Timeout:    engineTimeout,
		Parser:     New(),
	})
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	step := time.Minute
	start := end.Add(-2 * step)
	for _, c := range []struct {
		query string
		want  float64
		// stepped is the answer's dependence on the range step: step()
		// reads it, as zero in an instant query.
		stepped bool
	}{
		{query: `max_of(1m,2m)`, want: 120},
		{query: `1m+1m`, want: 120},
		{query: `(5m)`, want: 300},
		{query: `-(5m)`, want: -300},
		{query: `step()`, stepped: true},
		{query: `2^1m`, want: math.Exp2(60)},
	} {
		t.Run(c.query, func(t *testing.T) {
			t.Parallel()
			expr, err := New().ParseExpr(c.query)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", c.query, err)
			}
			parser.Inspect(expr, func(n parser.Node, _ []parser.Node) error {
				if _, ok := n.(*parser.DurationExpr); ok {
					t.Errorf("%q parses with the duration expression node %s", c.query, n)
				}
				return nil
			})
			for _, req := range []Request{{}, {Step: step, Range: end.Sub(start)}} {
				if _, err := Prepare(expr, req); err != nil {
					t.Fatalf("Prepare(%q, %+v) refused: %v", c.query, req, err)
				}
			}
			instant, err := engine.NewInstantQuery(context.Background(), storage, nil, c.query, end)
			if err != nil {
				t.Fatal(err)
			}
			scalar, err := instant.Exec(context.Background()).Scalar()
			if err != nil {
				t.Fatal(err)
			}
			if scalar.V != c.want {
				t.Errorf("instant %q = %v, want %v", c.query, scalar.V, c.want)
			}
			ranged, err := engine.NewRangeQuery(context.Background(), storage, nil, c.query, start, end, step)
			if err != nil {
				t.Fatal(err)
			}
			matrix, err := ranged.Exec(context.Background()).Matrix()
			if err != nil {
				t.Fatal(err)
			}
			want := c.want
			if c.stepped {
				want = step.Seconds()
			}
			if len(matrix) != 1 || len(matrix[0].Floats) != int(end.Sub(start)/step)+1 {
				t.Fatalf("range %q = %v, want one series with a point per step", c.query, matrix)
			}
			for _, p := range matrix[0].Floats {
				if p.F != want {
					t.Errorf("range %q at %d = %v, want %v", c.query, p.T, p.F, want)
				}
			}
		})
	}
}
