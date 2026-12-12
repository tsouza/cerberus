package prom

import (
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/promql/promparse"
)

// prettyCases are expressions that exercise every node prettier.go renders,
// each long enough to split at some level and short enough at another.
var prettyCases = []string{
	`up`,
	`sum by (job, instance) (rate(http_server_request_duration_seconds_count{job="api-server", handler="/api/v1/query"}[5m])) / sum by (job, instance) (rate(http_server_request_duration_seconds_count[5m]))`,
	`topk by (job) (5, sum by (job, instance, handler, method, status_code, le, cluster) (rate(http_requests_total{cluster="production-eu-west-1"}[5m])))`,
	`count_values without (instance, pod, namespace) ("value_label_name", label_replace(very_long_metric_name_for_testing_purposes_total{job="a"}, "dst", "$1", "src", "(.*)"))`,
	`-(sum(rate(a_very_long_metric_name_that_takes_up_a_lot_of_characters_on_a_line_total{job="api-server"}[5m])))`,
	`-sum(rate(a_very_long_metric_name_that_takes_up_a_lot_of_characters_on_a_line_total{job="api-server"}[5m]))`,
	`--(((a_very_long_metric_name_that_takes_up_a_lot_of_characters_on_a_line_total{job="api-server", x="y"})))`,
	`max_over_time(sum by (job) (rate(a_very_long_metric_name_that_takes_up_a_lot_of_characters_total{job="api"}[5m]))[1h:1m] offset 5m)`,
	`sum by (job) (rate(a_very_long_metric_name_that_takes_up_a_lot_of_characters_total{job="api", z="q"}[5m]))[1h:1m] @ 100`,
	`a_long_metric_name_on_the_left_hand_side_total{job="a"} + on (job, instance) group_left (pod, namespace) a_long_metric_name_on_the_right_hand_side_total`,
	`a_long_metric_name_on_the_left_hand_side_total{job="a"} > bool ignoring (instance) a_long_metric_name_on_the_right_hand_side_total`,
	`histogram_quantile(0.99, sum by (le, job, instance, handler) (rate(http_request_duration_seconds_bucket{job="api", handler!~"/metrics|/healthz"}[5m])))`,
	`label_join(some_rather_long_metric_name_total{job="api"}, "destination_label", ",", "source_label_one", "source_label_two", "source_label_three")`,
	`quantile(0.9, rate(a_very_long_metric_name_that_takes_up_a_lot_of_characters_on_a_line_total{job="api-server"}[5m]))`,
	`"a string literal that is long enough to be more than one hundred characters long when it is printed out as is"`,
	`vector(1) + vector(2) * vector(3) - vector(4) / vector(5) % vector(6) ^ vector(7) and vector(8) or vector(9) unless vector(10)`,
	`(((((((((((((((((((((((((((((((((((((((((((((((((((((((up)))))))))))))))))))))))))))))))))))))))))))))))))))))))`,
	`foo[5m:1m] offset -(1m)`,
	`rate(foo[(1m+1m)])`,
	`abs(-sum(rate(a_very_long_metric_name_that_takes_up_a_lot_of_characters_on_a_line_total{job="api-server"}[5m])))`,
}

// TestPrettyExpr_MatchesPrettyZero pins prettyExpr's bytes to the pinned
// parser's expr.Pretty(0), over every node kind and over a long chain of
// binary operators.
func TestPrettyExpr_MatchesPrettyZero(t *testing.T) {
	t.Parallel()
	p := promparse.New()
	cases := append([]string{}, prettyCases...)
	const chainTerms = 400
	cases = append(cases, strings.Repeat("1+", chainTerms-1)+"1", strings.Repeat("foo + ", chainTerms-1)+"foo")
	for _, q := range cases {
		expr, err := p.ParseExpr(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		if got, want := prettyExpr(expr), expr.Pretty(0); got != want {
			t.Errorf("prettyExpr(%q) =\n%s\nPretty(0) =\n%s", q, got, want)
		}
	}
}

// prettyChainBudget bounds rendering the 6,001-byte `1+1+…+1` query of
// #4198: Pretty(0) takes tens of seconds on it, prettyExpr well under a
// second.
const prettyChainBudget = 5 * time.Second

// prettyChainTerms is that query's term count, and prettyChainBytes the
// length of its rendering, which Pretty(0) answers too (5,953 lines).
const (
	prettyChainTerms = 3001
	prettyChainBytes = 17_731_105
)

// TestPrettyExpr_LinearOnALongChain pins that prettyExpr renders the long
// chain within prettyChainBudget, and to the byte count Pretty(0) answers.
func TestPrettyExpr_LinearOnALongChain(t *testing.T) {
	t.Parallel()
	expr, err := promparse.New().ParseExpr(strings.Repeat("1+", prettyChainTerms-1) + "1")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got := prettyExpr(expr)
	if took := time.Since(start); took > prettyChainBudget {
		t.Errorf("prettyExpr took %s on a %d-term chain, over %s", took, prettyChainTerms, prettyChainBudget)
	}
	if len(got) != prettyChainBytes {
		t.Errorf("prettyExpr rendered %d bytes, Pretty(0) renders %d", len(got), prettyChainBytes)
	}
}
