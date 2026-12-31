package engine_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/internal/traceql/ast"
)

const (
	settingQCC                  = "use_query_condition_cache"
	settingProjectionFiltering  = "optimize_use_projection_filtering"
	shapeDefectTestTraceIDValue = "0123456789abcdef0123456789abcdef"
)

// shapeDefectFleetRules is a fleet carrying ClickHouse#119168, #120286, the
// join runtime-filter defect and the set-subquery defect, with the condition cache and the trace-id
// bitmap filter resolved in.
func shapeDefectFleetRules() engine.SettingsRules {
	return engine.SettingsRules{
		ConditionCache:                        true,
		TraceIDBitmapFilter:                   true,
		ConversionConditionCacheDefect:        true,
		JoinRuntimeFilterConditionCacheDefect: true,
		SetSubqueryConditionCacheDefect:       true,
		NegatedConjunctionProjectionDefect:    true,
		Metrics:                               schema.DefaultOTelMetrics(),
		Traces:                                schema.DefaultOTelTraces(),
		Logs:                                  schema.DefaultOTelLogs(),
	}
}

func lowerLogQL(t *testing.T, q string) chplan.Node {
	t.Helper()
	expr, err := lsyntax.ParseExpr(q)
	if err != nil {
		t.Fatalf("parse %s: %v", q, err)
	}
	plan, err := logql.Lower(context.Background(), expr, schema.DefaultOTelLogs())
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	return plan
}

func lowerTraceQL(t *testing.T, q string) chplan.Node {
	t.Helper()
	root, err := ast.Parse(q)
	if err != nil {
		t.Fatalf("parse %s: %v", q, err)
	}
	plan, err := traceql.Lower(context.Background(), root, schema.DefaultOTelTraces())
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	return plan
}

func lowerPromQL(t *testing.T, q string) chplan.Node {
	t.Helper()
	expr, err := parser.NewParser(parser.Options{}).ParseExpr(q)
	if err != nil {
		t.Fatalf("parse %s: %v", q, err)
	}
	plan, err := promql.Lower(context.Background(), expr, schema.DefaultOTelMetrics())
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	return plan
}

// TestShapeDefects_RealLowerings runs the shape-defect gates over what the
// heads actually lower, so a lowering that moves its String-to-float parse or
// its negation out of reach of the plan-shape facts fails here rather than in
// a wrong answer. Each lowering that emits toFloat64OrZero / toFloat64OrNull
// into a filter, each that INNER JOINs a merge() read, and each that builds an
// IN set from one, is a row with the cache off; the representative unaffected shapes keep it on — a counter
// window's prefix LEFT JOIN, an `or`, a trace join over plain tables
// among them — and only the negated mixed conjunction loses the projection
// index.
func TestShapeDefects_RealLowerings(t *testing.T) {
	tests := []struct {
		name           string
		plan           func(*testing.T) chplan.Node
		wantQCC        any
		wantProjection any
	}{
		{"logql numeric label filter", func(t *testing.T) chplan.Node {
			return lowerLogQL(t, `sum(count_over_time({service_name="a"} | ccv = 1.1e-300 [1h]))`)
		}, 0, nil},
		{"logql numeric label filter after a parser", func(t *testing.T) chplan.Node {
			return lowerLogQL(t, `{service_name="a"} | logfmt | ccv > 2`)
		}, 0, nil},
		{"logql bytes label filter", func(t *testing.T) chplan.Node {
			return lowerLogQL(t, `{service_name="a"} | ccv > 2KB`)
		}, 0, nil},
		{"logql numeric label filter behind nested stages", func(t *testing.T) chplan.Node {
			return lowerLogQL(t, `sum(count_over_time({service_name="a"} | logfmt | label_format x=ccv | logfmt | label_format y=x | logfmt | y > 2 [1h]))`)
		}, 0, nil},
		{"logql string label filter behind nested stages", func(t *testing.T) chplan.Node {
			return lowerLogQL(t, `sum(count_over_time({service_name="a"} | logfmt | label_format x=ccv | logfmt | label_format y=x | logfmt | y = "2" [1h]))`)
		}, 1, nil},
		{"logql line filter", func(t *testing.T) chplan.Node {
			return lowerLogQL(t, `sum(count_over_time({service_name="a"} |= "line" [1h]))`)
		}, 1, nil},
		{"logql string label filter", func(t *testing.T) chplan.Node {
			return lowerLogQL(t, `{service_name="a"} | ccv = "x"`)
		}, 1, nil},
		{"traceql numeric attribute compare", func(t *testing.T) chplan.Node {
			return lowerTraceQL(t, `{ span.foo > 5 }`)
		}, 0, nil},
		{"traceql string attribute compare", func(t *testing.T) chplan.Node {
			return lowerTraceQL(t, `{ span.foo = "x" }`)
		}, 1, nil},
		{"promql histogram_quantile over float bucket series", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `histogram_quantile(0.9, topk(2, rate(http_request_duration_seconds_bucket[5m])))`)
		}, 0, nil},
		{"promql histogram_quantile folding the bucket arrays", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `histogram_quantile(0.9, sum by (le) (rate(http_request_duration_seconds_bucket[5m])))`)
		}, 1, nil},
		{"promql selector", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `rate(http_requests_total{job="api"}[5m])`)
		}, 1, nil},
		{"promql vector-vector division", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `dup_b / dup_c`)
		}, 0, nil},
		{"promql group_left", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `dup_b + on(job) group_left dup_a`)
		}, 0, nil},
		{"promql window compared with a selector", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `max_over_time(dup_b[5m]) > on(job) dup_c`)
		}, 0, nil},
		{"promql join of two counter windows over the sum table alone", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `rate(a_total[5m]) > on(job) rate(b_total[5m])`)
		}, 1, nil},
		{"promql set operator", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `dup_b or on(job) dup_a`)
		}, 1, nil},
		{"promql and before it is flattened", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `dup_b and on(job) dup_a`)
		}, 0, nil},
		{"promql unless", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `dup_b unless on(job) dup_a`)
		}, 0, nil},
		{"promql unless over the sum table alone", func(t *testing.T) chplan.Node {
			return lowerPromQL(t, `rate(a_total[5m]) unless on(job) rate(b_total[5m])`)
		}, 1, nil},
		{"promql metric name resolved by a subquery", func(t *testing.T) chplan.Node {
			// Its native-histogram arm keeps the condition-cache rule from
			// stamping the 1 (applyFacts); the gate stamps no 0.
			return lowerPromQL(t, `{__name__=~"dup_.*"}`)
		}, nil, nil},
		{"logql unless", func(t *testing.T) chplan.Node {
			return lowerLogQL(t, `sum by (a) (rate({service_name="a"}[5m])) unless sum by (a) (rate({service_name="b"}[5m]))`)
		}, 1, nil},
		{"traceql structural join", func(t *testing.T) chplan.Node {
			return lowerTraceQL(t, `{ span.foo = "x" } >> { span.bar = "y" }`)
		}, 1, nil},
		{"traceql trace-id lookup", func(t *testing.T) chplan.Node {
			return lowerTraceQL(t, `{ trace:id = "`+shapeDefectTestTraceIDValue+`" }`)
		}, 1, nil},
		{"traceql trace-id with a negated mixed conjunction", func(t *testing.T) chplan.Node {
			// The unscoped .foo clears reference Tempo's AllConditions, so the
			// fetch layer implies no part of the negated conjunction and the
			// filter keeps it (internal/traceql/fetch_layer.go), as
			// test/chserver's projection-filtering probe does.
			return lowerTraceQL(t, `{ trace:id = "`+shapeDefectTestTraceIDValue+`" && !(trace:id = "`+shapeDefectTestTraceIDValue+`" && .foo = "nope") }`)
		}, 1, 0},
		{"traceql trace-id with a negated disjunction", func(t *testing.T) chplan.Node {
			return lowerTraceQL(t, `{ trace:id = "`+shapeDefectTestTraceIDValue+`" && !(trace:id = "`+shapeDefectTestTraceIDValue+`" || span.foo = "nope") }`)
		}, 1, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := engine.SharedQuerySettingsForTest(shapeDefectFleetRules(), tc.plan(t), strings.Fields(tc.name)[0])
			if got[settingQCC] != tc.wantQCC {
				t.Errorf("%s = %v; want %v", settingQCC, got[settingQCC], tc.wantQCC)
			}
			if got[settingProjectionFiltering] != tc.wantProjection {
				t.Errorf("%s = %v; want %v", settingProjectionFiltering, got[settingProjectionFiltering], tc.wantProjection)
			}
		})
	}
}

// setSubqueryGateQueries are PromQL shapes that build a set, that read
// through merge(), or both; the two gridSet ones build theirs over a
// synthetic step grid in range mode.
var setSubqueryGateQueries = []struct {
	query   string
	gridSet bool
}{
	{query: `dup_b`},
	{query: `{__name__=~"dup_.*"}`},
	{query: `dup_b unless on(job) dup_a{i="1"}`},
	{query: `dup_b unless dup_a`},
	{query: `dup_b unless dup_a unless dup_c`},
	{query: `dup_b and on(job) dup_a`},
	{query: `dup_b and (dup_a unless on(job) dup_c)`},
	{query: `dup_b or on(job) dup_a`},
	{query: `rate(a_total[5m]) unless on(job) dup_a`},
	{query: `dup_a unless on(job) rate(a_total[5m])`},
	{query: `sum by (job) (dup_b unless on(job) dup_a) > 1`},
	{query: `max_over_time((dup_b unless on(job) dup_a)[10m:1m])`},
	{query: `dup_b + on(job) (dup_a unless on(job) dup_c)`},
	{query: `dup_b unless on(job) sum by (job) (dup_a) > 1`},
	{query: `histogram_quantile(0.9, h_bucket) unless on(job) dup_a`},
	{query: `vector(1) unless on() dup_a`},
	{query: `label_replace(dup_b, "x", "$1", "job", "(.*)") and on(x) dup_a`},
	{query: `topk(1, dup_b) unless on(job) topk(1, dup_a)`},
	{query: `absent_over_time(dup_b[5m])`, gridSet: true},
	{query: `absent(dup_b)`, gridSet: true},
}

// TestSetSubqueryGate_FollowsTheEmittedSets holds the set-subquery gate to
// the SQL the optimized plans render: the cache is off exactly on a statement
// with an IN whose subquery text calls merge(). A new node that renders such a
// set without the plan facts knowing of it fails here.
func TestSetSubqueryGate_FollowsTheEmittedSets(t *testing.T) {
	rules := engine.SettingsRules{ConditionCache: true, SetSubqueryConditionCacheDefect: true, Metrics: schema.DefaultOTelMetrics()}
	end := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	gated := 0
	for _, tc := range setSubqueryGateQueries {
		for _, mode := range []struct {
			name  string
			start time.Time
			step  time.Duration
		}{{"instant", end, 0}, {"range", end.Add(-time.Hour), time.Minute}} {
			t.Run(tc.query+"/"+mode.name, func(t *testing.T) {
				expr, err := parser.NewParser(parser.Options{}).ParseExpr(tc.query)
				if err != nil {
					t.Fatalf("parse: %v", err)
				}
				plan, err := promql.LowerAtRange(context.Background(), expr, schema.DefaultOTelMetrics(), mode.start, end, mode.step)
				if err != nil {
					t.Fatalf("lower: %v", err)
				}
				plan = optimizer.Default().Run(context.Background(), plan)
				sql, _, err := chsql.Emit(context.Background(), plan)
				if err != nil {
					t.Fatalf("emit: %v", err)
				}
				want := setSubqueryCallsMerge(sql) && !tc.gridSet
				if want {
					gated++
				}
				if got := engine.SharedQuerySettingsForTest(rules, plan, "promql")[settingQCC]; (got == 0) != want {
					t.Errorf("%s = %v; want it off: %v, for\n%s", settingQCC, got, want, sql)
				}
			})
		}
	}
	if gated == 0 {
		t.Error("no query rendered a set over merge(); the scan of the emitted SQL finds nothing")
	}
}

// setSubqueryCallsMerge reports whether sql holds an IN whose subquery, up to
// its closing parenthesis, calls merge().
func setSubqueryCallsMerge(sql string) bool {
	const in = " IN ("
	for rest := sql; ; {
		i := strings.Index(rest, in)
		if i < 0 {
			return false
		}
		rest = rest[i+len(in):]
		body := rest[:closingParen(rest)]
		if strings.HasPrefix(strings.TrimLeft(body, "("), "SELECT ") && strings.Contains(body, "merge(currentDatabase()") {
			return true
		}
	}
}

// closingParen returns the index in s of the parenthesis that closes the one
// opened just before s, skipping string literals; len(s) when none does.
func closingParen(s string) int {
	depth, quoted := 1, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quoted && c == '\\':
			i++
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(s)
}
