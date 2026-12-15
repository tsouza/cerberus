package promql_test

import (
	"context"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// experimentalParser returns a PromQL parser with the experimental
// function set enabled so `limitk` / `limit_ratio` parse. The default
// parser used elsewhere in the package keeps experimental functions
// OFF, mirroring the production handler's pre-parse experimental gate.
func experimentalParser() parser.Parser {
	return parser.NewParser(parser.Options{EnableExperimentalFunctions: true})
}

// TestLower_LimitK_Shape pins the lowered chplan + emitted SQL shape for
// PromQL's experimental `limitk(K, v)` aggregator. limitk returns up to
// K series per aggregation group with their samples unchanged — no value
// ranking. The lowering reuses chplan.TopK with Unordered=true and the
// label-set TieKeys, so the emitter keeps, per partition, the K rows
// whose (MetricName, Attributes, ...) tuples sort first: a
// `groupArraySorted(K)` over a tuple that leads with the tie keys and
// carries no value rank, grouped by the partition.
func TestLower_LimitK_Shape(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := experimentalParser()
	const (
		keptPrefix = "((`MetricName`, `Attributes`, `TimeUnix`, `Value`)) AS `_topk_rows`"
		keptTail   = ") ARRAY JOIN `_topk_rows` AS `_topk_row`"
	)

	cases := []struct {
		name     string
		query    string
		wantK    int64
		wantKept string // the kept-rows aggregate the emitted SQL must contain
		wantTail string // how the kept-rows subquery ends: its partition GROUP BY, or none
	}{
		{
			name:     "by job",
			query:    `limitk(3, up) by (job)`,
			wantK:    3,
			wantKept: "groupArraySorted(3)" + keptPrefix,
			wantTail: "GROUP BY `Attributes`[?]" + keptTail,
		},
		{
			name:     "without instance",
			query:    `limitk(2, up) without (instance)`,
			wantK:    2,
			wantKept: "groupArraySorted(2)" + keptPrefix,
			wantTail: "GROUP BY mapFilter((k, v) -> NOT (k IN (?)), `Attributes`)" + keptTail,
		},
		{
			name:     "bare (no grouping)",
			query:    `limitk(5, up)`,
			wantK:    5,
			wantKept: "groupArraySorted(5)" + keptPrefix,
			// The input subquery closes, then the kept-rows subquery
			// closes with no GROUP BY of its own.
			wantTail: "GROUP BY `MetricName`, `Attributes`))" + keptTail,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.query, err)
			}
			plan, err := promql.Lower(context.Background(), expr, s)
			if err != nil {
				t.Fatalf("Lower(%q): %v", tc.query, err)
			}
			tk, ok := plan.(*chplan.TopK)
			if !ok {
				t.Fatalf("Lower(%q) = %T, want *chplan.TopK", tc.query, plan)
			}
			if !tk.Unordered {
				t.Fatalf("Lower(%q): TopK.Unordered = false, want true (limitk has no ranking)", tc.query)
			}
			if tk.SortExpr != nil {
				t.Fatalf("Lower(%q): TopK.SortExpr = %#v, want nil (limitk does not rank)", tc.query, tk.SortExpr)
			}
			if tk.K != tc.wantK {
				t.Fatalf("Lower(%q): K = %d, want %d", tc.query, tk.K, tc.wantK)
			}

			sql, _, err := chsql.Emit(context.Background(), plan)
			if err != nil {
				t.Fatalf("Emit(%q): %v", tc.query, err)
			}
			if !strings.Contains(sql, tc.wantKept) {
				t.Errorf("Emit(%q): SQL missing %q.\nSQL: %s", tc.query, tc.wantKept, sql)
			}
			if !strings.HasSuffix(sql, tc.wantTail) {
				t.Errorf("Emit(%q): SQL does not end with the partition %q.\nSQL: %s", tc.query, tc.wantTail, sql)
			}
		})
	}
}

// TestLower_LimitK_KDomain pins the reference-faithful K parameter
// domain for limitk — shared verbatim with topk/bottomk (topKDomain):
//
//   - K < 1 (0, negatives, sub-1 fractions) → an EMPTY result, not an
//     error: the lowering folds to a constant-false Filter over the
//     lowered input so the canonical column shape survives.
//   - Fractional K >= 1 truncates toward zero (`int64(fParam)`).
//   - NaN / int64-overflow K are rejected exactly where the reference
//     engine rejects them.
func TestLower_LimitK_KDomain(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := experimentalParser()

	t.Run("K below one folds to constant-false filter", func(t *testing.T) {
		t.Parallel()
		for _, q := range []string{
			`limitk(0, up)`,
			`limitk(-1, up)`,
			`limitk(0.5, up)`,
			`limitk(0, up) by (job)`,
		} {
			expr, err := p.ParseExpr(q)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", q, err)
			}
			plan, err := promql.Lower(context.Background(), expr, s)
			if err != nil {
				t.Fatalf("Lower(%q): %v", q, err)
			}
			f, ok := plan.(*chplan.Filter)
			if !ok {
				t.Fatalf("Lower(%q) = %T, want *chplan.Filter", q, plan)
			}
			lit, ok := f.Predicate.(*chplan.LitBool)
			if !ok || lit.V {
				t.Fatalf("Lower(%q) predicate = %#v, want LitBool{false}", q, f.Predicate)
			}
		}
	})

	t.Run("fractional K truncates toward zero", func(t *testing.T) {
		t.Parallel()
		expr, err := p.ParseExpr(`limitk(2.9, up)`)
		if err != nil {
			t.Fatalf("ParseExpr: %v", err)
		}
		plan, err := promql.Lower(context.Background(), expr, s)
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		tk, ok := plan.(*chplan.TopK)
		if !ok {
			t.Fatalf("Lower = %T, want *chplan.TopK", plan)
		}
		if tk.K != 2 {
			t.Fatalf("K = %d, want 2 (int64 truncation of 2.9)", tk.K)
		}
	})
}

// TestLower_LimitK_Errors covers limitk's observable error contract.
// NaN / overflow K are shared with topKDomain and match upstream, which
// rejects a K that does not convert to int64. They are the whole of the
// contract: every scalar-valued K the grammar admits lowers (see
// TestLower_LimitK_ComputedK), so a literal outside the int64 domain is
// the only shape left to reject.
func TestLower_LimitK_Errors(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := experimentalParser()

	cases := []struct {
		name    string
		query   string
		wantErr string
	}{
		{
			name:    "NaN K rejected",
			query:   `limitk(NaN, up)`,
			wantErr: "Parameter value is NaN",
		},
		{
			name:    "overflow K rejected",
			query:   `limitk(1e300, up)`,
			wantErr: "overflows int64",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := p.ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tc.query, err)
			}
			_, err = promql.Lower(context.Background(), expr, s)
			if err == nil {
				t.Fatalf("Lower(%q): expected error containing %q, got nil", tc.query, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Lower(%q): error %q does not contain %q", tc.query, err.Error(), tc.wantErr)
			}
		})
	}
}

// TestLower_LimitK_ComputedK pins the accept side of the guard relaxed
// for #1787: reference Prometheus answers `limitk(scalar(v), v)`, so
// cerberus lowers it to a chplan.TopK carrying KExpr (the single-row
// scalar relation) rather than the constant-folded K slot. Unordered
// stays true — limitk's arbitrary-selection contract is independent of
// how K is supplied.
func TestLower_LimitK_ComputedK(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelMetrics()
	p := experimentalParser()

	expr, err := p.ParseExpr(`limitk(scalar(up), http_requests_total)`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	plan, err := promql.Lower(context.Background(), expr, s)
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}
	topk := findTopK(plan)
	if topk == nil {
		t.Fatal("lowered plan has no chplan.TopK node")
	}
	if topk.KExpr == nil {
		t.Fatal("TopK.KExpr is nil; computed K was not threaded into the plan")
	}
	if topk.K != 0 {
		t.Fatalf("TopK.K = %d, want 0 (K and KExpr are mutually exclusive)", topk.K)
	}
	if !topk.Unordered {
		t.Fatal("TopK.Unordered = false, want true for limitk")
	}
	if topk.SortExpr != nil {
		t.Fatalf("TopK.SortExpr = %v, want nil for an unordered limitk", topk.SortExpr)
	}
}
