package promql

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
)

// Planning-cost pins for histogram_quantile's emitted statements. On a small
// window, ClickHouse spends a histogram quantile's CPU and peak memory on
// analysing and planning the statement, not on reading rows, so the cost
// follows the statement's size and the analyzer passes it triggers. These
// tests pin both, over the shapes the latency gate measures.

// queryLogCutLength is ClickHouse's default log_queries_cut_to_length: the
// longest statement text system.query_log keeps. A longer statement is logged
// truncated, and anything that replays a dispatched statement from the log —
// the perf-nightly planning prong's EXPLAIN PIPELINE — replays a statement cut
// in half.
const queryLogCutLength = 100_000

// planningCostAt is the instant every statement below is lowered at.
var planningCostAt = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// planningCostRangeStart is the start of the range lowerings: fifteen
// one-minute steps before planningCostAt.
var planningCostRangeStart = planningCostAt.Add(-15 * time.Minute)

// planningCostStep is the range lowerings' step.
const planningCostStep = time.Minute

// emitOptimized lowers q, at planningCostAt or over the range ending there,
// runs the default optimizer over the plan, as the engine does, and emits it.
func emitOptimized(t *testing.T, q string, rangeMode bool) (string, []any) {
	t.Helper()
	expr := mustParseExperimental(t, q)
	s := schema.DefaultOTelMetrics()
	var (
		plan chplan.Node
		err  error
	)
	if rangeMode {
		plan, err = LowerAtRange(context.Background(), expr, s, planningCostRangeStart, planningCostAt, planningCostStep)
	} else {
		plan, err = LowerAt(context.Background(), expr, s, planningCostAt, planningCostAt)
	}
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	sql, args, err := chsql.Emit(context.Background(), optimizer.Default().Run(context.Background(), plan))
	if err != nil {
		t.Fatalf("emit %s: %v", q, err)
	}
	return sql, args
}

// renderedLength is the length of sql once its arguments are bound into its
// placeholders, as the driver sends it: a string argument quoted, any other
// argument in its plain text form.
func renderedLength(sql string, args []any) int {
	n := len(sql) - strings.Count(sql, "?")
	for _, arg := range args {
		if text, ok := arg.(string); ok {
			n += len(text) + len(`''`)
			continue
		}
		n += len(fmt.Sprint(arg))
	}
	return n
}

// TestHistogramQuantilesNative_StatementFitsTheQueryLog pins the plural native
// quantile's statement under queryLogCutLength, with the nightly sentinel's
// own query and its single-phi planning peer. The plural statement rendered
// one quantile per level, about 160,000 characters for three levels, so the
// query log kept a truncated statement and the planning prong failed to parse
// it; one quantile for every level keeps it near the single-phi statement's
// size.
func TestHistogramQuantilesNative_StatementFitsTheQueryLog(t *testing.T) {
	t.Parallel()

	for _, q := range []string{
		`histogram_quantiles(sum by (http_route) (rate(http_server_duration_exp_hist[5m])), "quantile", 0.5, 0.9, 0.95)`,
		`histogram_quantile(0.95, sum by (http_route) (rate(http_server_duration_exp_hist[5m])))`,
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			sql, args := emitOptimized(t, q, false)
			if got := renderedLength(sql, args); got > queryLogCutLength {
				t.Errorf("the statement renders %d characters, past the %d system.query_log keeps", got, queryLogCutLength)
			}
		})
	}
}

// TestHistogramQuantile_ProjectionsSpellNoAnd pins that a histogram quantile's
// statement carries no `AND` in a projection outside a lambda body. ClickHouse's
// analyzer answers such an `and` of comparisons with its compare-chain pass,
// which walks the whole query tree beneath the projection; over a quantile's
// stacked stages that walk measured a third or more of the request's
// ClickHouse CPU on 26.3 and 26.8. The kernels spell their row-level
// conjunctions as nested if()s instead (chsql's hqAllOf). A filter clause's
// conjunction (WHERE, PREWHERE, HAVING) and a lambda body's are outside the
// pin.
func TestHistogramQuantile_ProjectionsSpellNoAnd(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		q         string
		rangeMode bool
	}{
		{`histogram_quantile(0.5, lat_hist_bucket)`, false},
		{`histogram_quantile(0.5, lat_hist_bucket)`, true},
		{`histogram_quantile(0.9, sum by (le) (rate(lat_hist_bucket[5m])))`, true},
		{`histogram_quantile(0.95, http_server_duration_exp_hist)`, false},
		{`histogram_quantile(0.25, http_server_duration_exp_hist)`, true},
		{`histogram_quantile(0.95, sum by (http_route) (rate(http_server_duration_exp_hist[5m])))`, false},
		{`histogram_quantiles(sum by (http_route) (rate(http_server_duration_exp_hist[5m])), "quantile", 0.5, 0.9, 0.95)`, false},
	} {
		name := tc.q + "/instant"
		if tc.rangeMode {
			name = tc.q + "/range"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sql, _ := emitOptimized(t, tc.q, tc.rangeMode)
			for _, at := range projectionConjunctions(sql) {
				t.Errorf("a projection spells AND at offset %d: …%s…", at, sql[max(0, at-120):min(len(sql), at+120)])
			}
		})
	}
}

// projectionConjunctions answers the offsets of every ` AND ` in sql that sits
// neither in a lambda body nor in a WHERE, PREWHERE or HAVING clause. A lambda
// body runs from its `->` to the comma or closing parenthesis that ends the
// lambda argument; a filter clause from its keyword to the next clause of its
// query or the parenthesis that closes the query.
func projectionConjunctions(sql string) []int {
	const and = " AND "
	filterKeywords := []string{" PREWHERE ", " WHERE ", " HAVING "}
	clauseEnds := []string{" GROUP BY ", " ORDER BY ", " LIMIT ", " SETTINGS ", " WINDOW ", " QUALIFY "}
	var (
		found   []int
		depth   int
		lambdas []int // depths whose lambda body is open
		filters []int // depths whose filter clause is open
	)
	closeAt := func(stack []int, d int) []int {
		for len(stack) > 0 && stack[len(stack)-1] >= d {
			stack = stack[:len(stack)-1]
		}
		return stack
	}
	inQuote := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if c == '\'' {
			inQuote = !inQuote
		}
		if inQuote {
			continue
		}
		switch {
		case c == '(' || c == '[':
			depth++
		case c == ')' || c == ']':
			lambdas = closeAt(lambdas, depth)
			filters = closeAt(filters, depth)
			depth--
		case c == ',':
			lambdas = closeAt(lambdas, depth)
		case strings.HasPrefix(sql[i:], "->"):
			lambdas = append(lambdas, depth)
		case strings.HasPrefix(sql[i:], and):
			if len(lambdas) == 0 && len(filters) == 0 {
				found = append(found, i)
			}
		}
		for _, keyword := range filterKeywords {
			if strings.HasPrefix(sql[i:], keyword) {
				filters = append(filters, depth)
			}
		}
		for _, end := range clauseEnds {
			if strings.HasPrefix(sql[i:], end) && len(filters) > 0 && filters[len(filters)-1] == depth {
				filters = filters[:len(filters)-1]
			}
		}
	}
	return found
}

// TestClassicBucketLeRegex_MatchesWithoutTheInvalidUTF8Guard pins that a
// regex over a classic bucket's `le` matches the formatted bound with no
// invalid-UTF-8 guard. The bound is Go's 'f' rendering of a Float64
// (promFixedFloatBoundStringExpr), ASCII by its structure (chsql's
// asciiByConstruction), so the guard's validity test and its U+FFFD
// fallback, each a further copy of the rendering, answer nothing the plain
// match does not. A regex over a stored label keeps the guard: the second
// query's `job` matcher is still guarded.
func TestClassicBucketLeRegex_MatchesWithoutTheInvalidUTF8Guard(t *testing.T) {
	t.Parallel()

	const guard = "isValidUTF8("
	for _, tc := range []struct {
		q       string
		guarded bool
	}{
		{`histogram_quantile(0.5, rate(lat_hist_bucket{le=~"1|2.5"}[5m]))`, false},
		{`histogram_quantile(0.5, lat_hist_bucket{le!~"0.5|2.5"})`, false},
		{`histogram_quantile(0.5, rate(lat_hist_bucket{le=~"1|2.5", job=~"a.b"}[5m]))`, true},
	} {
		t.Run(tc.q, func(t *testing.T) {
			t.Parallel()
			sql, _ := emitOptimized(t, tc.q, true)
			if got := strings.Contains(sql, guard); got != tc.guarded {
				t.Errorf("the statement spells %s: %v, want %v", guard, got, tc.guarded)
			}
		})
	}
}
