//go:build integration

package chserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// The churn seed of the partial-groups guard: every series has
// classicPartialGroupsBounds finite bounds, scraped at classicRangeStep over
// the hour before classicMergeEvalTime, and every scrape changes the layout,
// so each sample of a window is a level-one group of its own.
const classicPartialGroupsBounds = 10

// The churn seeds' series counts. classicPartialGroupsBoundarySeries is
// priced against a pinned ceiling; classicPartialGroupsAnsweredSeries sits
// far under the default ceiling and classicPartialGroupsRefusedSeries far
// over it, beyond what slicing the grid brings back under it.
const (
	classicPartialGroupsBoundarySeries = 10
	classicPartialGroupsAnsweredSeries = 250
	classicPartialGroupsRefusedSeries  = 3_000
)

// classicPartialGroupsUnitsPerGroup is what the guard charges a level-one
// group of the churn seed: 2w + 2 units for its w = bounds + 1 ladder rungs.
const classicPartialGroupsUnitsPerGroup = 2*(classicPartialGroupsBounds+1) + 2

// classicPartialGroupsRefusalPeakCeiling bounds what any statement of a
// refused query may peak at: half the query cap, where the collapse the
// guard refuses ran unguarded into the cap itself.
const classicPartialGroupsRefusalPeakCeiling = classicMergeQueryMemoryBytes / 2

// classicPartialGroupsPerSeries counts the level-one groups one churn series
// makes over the range grid: one per (anchor, sample) pair whose sample lies
// in the anchor's window, since no two samples share a layout.
func classicPartialGroupsPerSeries() int64 {
	var groups int64
	for anchor := 0; anchor <= classicKernelBlockPoints; anchor++ {
		anchorAge := time.Duration(anchor) * classicKernelBlockStep
		for sample := range classicRangeSamples {
			sampleAge := time.Duration(sample) * classicRangeStep
			if sampleAge >= anchorAge && sampleAge < anchorAge+classicWindowRange {
				groups++
			}
		}
	}
	return groups
}

// classicPartialGroupsQuery is the range quantile the guard tests issue.
func classicPartialGroupsQuery(metric string) string {
	return fmt.Sprintf("histogram_quantile(%v, avg_over_time(%s_bucket[%ds]))", classicRangeQuantile, metric, int(classicWindowRange/time.Second))
}

// TestClassicBucketRange_PartialGroupsGuard pins the partial-groups guard of
// the two-level classic window stage on 26.3 and 26.8, through the
// production handler under the 1 GiB query memory cap.
//
// Against a pinned fold-cost ceiling C, the guard's limit is twice C. The
// boundary churn seed costs exactly classicPartialGroupsPerSeries x
// classicPartialGroupsUnitsPerGroup units a series, an even number, so its
// statement completes when twice C equals that cost and is refused by the
// guard at the next limit down, one C lower. At the default ceiling, a churn
// seed far under the limit answers, and one far over it is refused by the
// guard, with no statement reaching ClickHouse's cap.
func TestClassicBucketRange_PartialGroupsGuard(t *testing.T) {
	for _, image := range classicKernelBlockBuilds {
		t.Run(image, func(t *testing.T) {
			ctx := context.Background()
			s := startServer(ctx, t, image, classicServerThreadsConfig())
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("%s: apply DDL: %v", s.image, err)
			}

			t.Run("boundary", func(t *testing.T) {
				metric := seedClassicPartialGroupsChurn(ctx, t, s, classicPartialGroupsBoundarySeries)
				units := int64(classicPartialGroupsBoundarySeries) * classicPartialGroupsPerSeries() * classicPartialGroupsUnitsPerGroup
				for _, c := range []struct {
					name    string
					ceiling int64
					refused bool
				}{
					{name: "at_the_limit", ceiling: units / 2},
					{name: "one_step_short", ceiling: units/2 - 1, refused: true},
				} {
					t.Run(c.name, func(t *testing.T) {
						mux := classicMergeMux(ctx, t, s, "auto", withFoldCostCeiling(c.ceiling))
						qid := fmt.Sprintf("classic-partial-groups-%s-%s-%d", s.version, c.name, time.Now().UnixNano())
						serveClassicWindowFold(chclient.WithQueryID(ctx, qid), mux, classicPartialGroupsQuery(metric))
						refusal := s.classicGuardRefusal(ctx, t, qid)
						if c.refused && !strings.Contains(refusal, chsql.RangeBucketFanoutGroupBudgetMessage) {
							t.Fatalf("%s: %d units against a %d-unit limit: statement %s was not refused by the guard (exception %q)", s.version, units, 2*c.ceiling, qid, refusal)
						}
						if !c.refused && refusal != "" {
							t.Fatalf("%s: %d units against a %d-unit limit: statement %s refused: %s", s.version, units, 2*c.ceiling, qid, refusal)
						}
					})
				}
			})

			t.Run("answered_under_the_default", func(t *testing.T) {
				metric := seedClassicPartialGroupsChurn(ctx, t, s, classicPartialGroupsAnsweredSeries)
				code, body := serveClassicWindowFold(ctx, classicMergeMux(ctx, t, s, "auto"), classicPartialGroupsQuery(metric))
				if code != http.StatusOK {
					t.Fatalf("%s: HTTP %d: %s; want the quantile answered", s.version, code, body)
				}
				var resp struct {
					Data struct {
						Result []struct{} `json:"result"`
					} `json:"data"`
				}
				decodeJSON(t, body, &resp)
				if len(resp.Data.Result) != classicPartialGroupsAnsweredSeries {
					t.Fatalf("%s: %d series in the answer; want %d", s.version, len(resp.Data.Result), classicPartialGroupsAnsweredSeries)
				}
			})

			t.Run("refused_over_the_default", func(t *testing.T) {
				metric := seedClassicPartialGroupsChurn(ctx, t, s, classicPartialGroupsRefusedSeries)
				code, body := serveClassicWindowFold(ctx, classicMergeMux(ctx, t, s, "auto"), classicPartialGroupsQuery(metric))
				if code != http.StatusUnprocessableEntity || !strings.Contains(body, chsql.RangeBucketFanoutGroupBudgetMessage) {
					t.Fatalf("%s: HTTP %d: %s; want 422 with %q", s.version, code, body, chsql.RangeBucketFanoutGroupBudgetMessage)
				}
				for _, st := range s.classicStatementsOver(ctx, t, metric) {
					if st.code != classicGuardExceptionCode {
						t.Errorf("%s: a statement ended with exception code %d; want every statement refused by the guard (%d)", s.version, st.code, classicGuardExceptionCode)
					}
					if st.peak > classicPartialGroupsRefusalPeakCeiling {
						t.Errorf("%s: a refused statement peaked at %d bytes; want under %d", s.version, st.peak, classicPartialGroupsRefusalPeakCeiling)
					}
				}
			})
		})
	}
}

// withFoldCostCeiling pins the handler's fold-cost ceiling to units.
func withFoldCostCeiling(units int64) func(*prom.Handler) {
	return func(h *prom.Handler) { h.Engine.RangeBucketFanoutFoldCostMaxUnits = units }
}

// classicGuardExceptionCode is ClickHouse's FUNCTION_THROW_IF_VALUE_IS_NON_ZERO,
// the code a throwIf guard raises.
const classicGuardExceptionCode = 395

// seedClassicPartialGroupsChurn inserts series churn series under their own
// metric name and returns that name. Sample k of every series carries the
// layout 1 + k/1000, …, classicPartialGroupsBounds + k/1000.
func seedClassicPartialGroupsChurn(ctx context.Context, t *testing.T, s *server, series int) string {
	t.Helper()
	metric := fmt.Sprintf("classic_partial_groups_%d_%d", series, classicPartialGroupsBounds)
	s.exec(ctx, t, fmt.Sprintf(`INSERT INTO otel_metrics_histogram (MetricName, Attributes, TimeUnix, BucketCounts, ExplicitBounds)
SELECT '%s', map('svc', toString(intDiv(number, %d))),
  toDateTime64('%s', 9) - toIntervalMillisecond((number %% %d) * %d),
  arrayWithConstant(%d, toUInt64(1)),
  arrayMap(j -> toFloat64(j) + (number %% %d) / 1000, range(1, %d))
FROM numbers(%d)`,
		metric, classicRangeSamples,
		classicMergeEvalTime.Format("2006-01-02 15:04:05"), classicRangeSamples, classicRangeStep.Milliseconds(),
		classicPartialGroupsBounds+1,
		classicRangeSamples, classicPartialGroupsBounds+1,
		series*classicRangeSamples))
	return metric
}

// classicGuardRefusal is the exception system.query_log records for the
// statement qid, or "" when it completed.
func (s *server) classicGuardRefusal(ctx context.Context, t *testing.T, qid string) string {
	t.Helper()
	s.flushLogs(ctx, t)
	var finished, failed uint64
	var exception string
	if err := s.admin.Conn().QueryRow(ctx,
		"SELECT countIf(type = 'QueryFinish'), countIf(type = 'ExceptionWhileProcessing'), anyIf(exception, type = 'ExceptionWhileProcessing') FROM system.query_log WHERE query_id = ?",
		qid).Scan(&finished, &failed, &exception); err != nil {
		t.Fatalf("read query_log for %s: %v", qid, err)
	}
	if finished+failed == 0 {
		t.Fatalf("%s: no statement ran as %s", s.version, qid)
	}
	return exception
}

// classicStatement is one finished or failed statement in system.query_log.
type classicStatement struct {
	code int32
	peak uint64
}

// classicStatementsOver returns every statement that read metric.
func (s *server) classicStatementsOver(ctx context.Context, t *testing.T, metric string) []classicStatement {
	t.Helper()
	s.flushLogs(ctx, t)
	rows, err := s.admin.Conn().Query(ctx,
		"SELECT exception_code, memory_usage FROM system.query_log WHERE type IN ('QueryFinish', 'ExceptionWhileProcessing') AND query_kind = 'Select' AND position(query, ?) > 0",
		"'"+metric+"'")
	if err != nil {
		t.Fatalf("read query_log for %s: %v", metric, err)
	}
	defer rows.Close()
	var out []classicStatement
	for rows.Next() {
		var st classicStatement
		if err := rows.Scan(&st.code, &st.peak); err != nil {
			t.Fatalf("scan query_log: %v", err)
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read query_log for %s: %v", metric, err)
	}
	if len(out) == 0 {
		t.Fatalf("%s: no statement read %s", s.version, metric)
	}
	return out
}
