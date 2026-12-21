package chsql_test

import (
	"context"
	"strings"
	"testing"

	promparser "github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// A scalar subquery a statement reads at several places is written once, on
// the outermost statement, wherever its readers sit: a reader inside a nested
// stage query (the classic quantile's rank-search stage, the native deriv's
// grid) renders the binding's name like a reader in the outer SELECT
// (#4965). Each copy written out is a whole statement ClickHouse analyses
// again.
func TestScalarSubqueryInNestedStageRendersOnce(t *testing.T) {
	t.Parallel()

	// The scalar(phi_k) subquery's own projection, and the native deriv
	// unit probe's error text, each appear once per written copy.
	const (
		scalarBody = "`_cerb_scnt` = "
		probeBody  = "reports its slope in an unknown unit"
	)
	instant := func(q string) string {
		t.Helper()
		expr, err := promparser.NewParser(promparser.Options{EnableExperimentalFunctions: true}).ParseExpr(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		plan, err := promql.Lower(context.Background(), expr, schema.DefaultOTelMetrics())
		if err != nil {
			t.Fatalf("lower %q: %v", q, err)
		}
		sql, _, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("emit %q: %v", q, err)
		}
		return sql
	}
	native := func(q string) string {
		t.Helper()
		lowerers := promql.RangeLowerers{Deriv: promql.NativeDerivLowerer{Fallback: promql.FanoutDerivLowerer{}}}
		sql, _, err := chsql.Emit(context.Background(), lowerRangeNative(t, q, lowerers))
		if err != nil {
			t.Fatalf("emit %q: %v", q, err)
		}
		return sql
	}
	cases := []struct {
		name, sql, body string
	}{
		{"plural quantiles, computed phi", instant(`histogram_quantiles(http_server_request_duration_bucket, "q", scalar(phi_k))`), scalarBody},
		{"quantile, computed phi", instant(`histogram_quantile(scalar(threshold), http_server_request_duration_bucket)`), scalarBody},
		{"native deriv unit probe", native(`sum by(host) (deriv(disk_used_bytes[5m]))`), probeBody},
	}
	for _, tc := range cases {
		if got := strings.Count(tc.sql, tc.body); got != 1 {
			t.Errorf("%s: the scalar subquery is written %d times, want once:\n%s", tc.name, got, tc.sql)
		}
	}
}
