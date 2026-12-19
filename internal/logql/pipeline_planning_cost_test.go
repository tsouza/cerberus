package logql_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/testsql"
)

// Planning-cost pins for the LogQL pipeline's emitted statements. ClickHouse
// spends a pipeline query's CPU over a few streams analysing its statement,
// so the cost follows the statement's size and the analyzer passes it
// triggers. These tests pin both over the label-filter and unwrap
// conversions, the pipeline's largest statements.

// pipelinePlanningAt is the end of the window every statement below is
// lowered over, and pipelinePlanningStep its step.
var pipelinePlanningAt = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

const pipelinePlanningStep = time.Minute

// pipelinePlanningWindow is how far before pipelinePlanningAt the window
// starts: fifteen steps.
const pipelinePlanningWindow = 15 * pipelinePlanningStep

// emitPipeline lowers q over the range ending at pipelinePlanningAt, runs
// the default optimizer over the plan, as the engine does, and emits it.
func emitPipeline(t *testing.T, q string) string {
	t.Helper()
	expr, err := logql.ParseExprPermissive(q)
	if err != nil {
		t.Fatalf("parse %s: %v", q, err)
	}
	plan, err := logql.LowerAtRange(context.Background(), expr, schema.DefaultOTelLogs(),
		pipelinePlanningAt.Add(-pipelinePlanningWindow), pipelinePlanningAt, pipelinePlanningStep)
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	sql, _, err := chsql.Emit(context.Background(), optimizer.Default().Run(context.Background(), plan))
	if err != nil {
		t.Fatalf("emit %s: %v", q, err)
	}
	return sql
}

// TestPipeline_ProjectionsSpellNoAnd pins that the label filters' and the
// unwrap conversions' row-level conjunctions are spelled as nested if()s
// (chplan.AllOf): no `AND` in a projection outside a lambda body. ClickHouse
// answers such an `and` of comparisons with its compare-chain pass, which
// walks the operands' whole expression trees; over the duration and bytes
// parses that walk measured a tenth or more of the request's ClickHouse CPU
// on 26.8. A filter clause's conjunction and a lambda body's are outside the
// pin ([testsql.ProjectionConjunctions]).
func TestPipeline_ProjectionsSpellNoAnd(t *testing.T) {
	t.Parallel()

	for _, q := range []string{
		`sum(rate({service_name="api"} | logfmt | unwrap duration(latency) [5m]))`,
		`sum(rate({service_name="api"} | logfmt | unwrap bytes(size) [5m]))`,
		`sum(count_over_time({service_name="api"} | logfmt | latency > 250ms [5m]))`,
		`{service_name="api"} | logfmt | size > 1KB`,
		`sum(count_over_time({service_name="api"} | logfmt | status >= 400 or latency > 1s [5m]))`,
		`{service_name="api"} | unpack`,
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			sql := emitPipeline(t, q)
			for _, at := range testsql.ProjectionConjunctions(sql) {
				t.Errorf("a projection spells AND at offset %d: …%s…", at, sql[max(0, at-120):min(len(sql), at+120)])
			}
		})
	}
}

// TestPipeline_ParsesRenderEachValueOnce pins that a duration or bytes
// conversion renders each value its parse reads several times once: the
// fraction fold of a Go duration's components (goLeadingFraction), and the
// lowercased, trimmed unit of a byte count. The parse defines them on the
// row stage, and every reader reads the column; written out at every read,
// the fold rendered eight times and the unit about forty times in a
// statement, each copy analysed again by ClickHouse.
func TestPipeline_ParsesRenderEachValueOnce(t *testing.T) {
	t.Parallel()

	const (
		fractionFold = "arrayFold((__dur_frac_acc"
		bytesUnit    = "lower(replaceRegexpOne("
	)
	for _, tc := range []struct {
		q, value string
	}{
		{`sum(rate({service_name="api"} | logfmt | unwrap duration(latency) [5m]))`, fractionFold},
		{`sum(count_over_time({service_name="api"} | logfmt | latency > 250ms [5m]))`, fractionFold},
		{`sum(rate({service_name="api"} | logfmt | unwrap bytes(size) [5m]))`, bytesUnit},
		{`{service_name="api"} | logfmt | size > 1KB`, bytesUnit},
	} {
		t.Run(tc.q, func(t *testing.T) {
			t.Parallel()
			if n := strings.Count(emitPipeline(t, tc.q), tc.value); n != 1 {
				t.Errorf("the statement renders %q %d times, want once", tc.value, n)
			}
		})
	}
}
