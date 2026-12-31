//go:build integration

package chserver

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chopttest"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// setSubqueryBuilds are the pinned builds of the set-subquery probe, each with
// whether its reproduction poisons the condition cache:
//
//   - 26.4.5.143: the latest release of the last line before the range.
//   - 26.5.7.64, 26.6.8.7, 26.7.13.12, 26.8.36.3, 26.9.25.15, 26.10.2.103,
//     26.11.36.6: a release of every affected line.
//   - 26.12.1.2964: the first release of the first line the reproduction comes
//     back clean on.
var setSubqueryBuilds = []struct {
	image   string
	poisons bool
}{
	{"clickhouse/clickhouse-server:26.4.5.143-alpine", false},
	{"clickhouse/clickhouse-server:26.5.7.64-alpine", true},
	{"clickhouse/clickhouse-server:26.6.8.7-alpine", true},
	{"clickhouse/clickhouse-server:26.7.13.12-alpine", true},
	{"clickhouse/clickhouse-server:26.8.36.3-alpine", true},
	{"clickhouse/clickhouse-server:26.9.25.15-alpine", true},
	{"clickhouse/clickhouse-server:26.10.2.103-alpine", true},
	{"clickhouse/clickhouse-server:26.11.36.6-alpine", true},
	{"clickhouse/clickhouse-server:26.12.1.2964-alpine", false},
}

// The plain-SQL reproduction: the set of an IN over a primary-key column,
// read through merge() with the metric in PREWHERE and, in WHERE, a label
// value the bloom filter index knows no granule holds. setSubqueryRawRead then
// counts the metric's rows, setSubqueryRawRows of them.
const (
	setSubqueryRawTable = "set_probe"
	setSubqueryRawMerge = "merge(currentDatabase(), '^" + setSubqueryRawTable + "$')"
	setSubqueryRawSet   = "SELECT count() FROM " + setSubqueryRawMerge + " PREWHERE k = 'load' WHERE a GLOBAL IN (" +
		"SELECT a FROM " + setSubqueryRawMerge + " PREWHERE k = 'up' WHERE a['job'] = 'node') SETTINGS " + settingQCC + " = 1"
	setSubqueryRawRead = "SELECT count() FROM " + setSubqueryRawTable + " PREWHERE k = 'up' SETTINGS " + settingQCC + " = 1"
	setSubqueryRawRows = 2
)

// The seed of the cerberus-shaped reproduction: setSubquerySeries series of
// setup, all of job api and each with a sample of 1 every second for
// setSubquerySamples seconds up to setSubqueryAt. The samples fill enough
// granules for the condition cache to keep a verdict about them, and share a
// partition.
const (
	setSubquerySeries  = 20
	setSubquerySamples = 20_000
)

var setSubqueryAt = time.Date(2026, 1, 1, 23, 0, 0, 0, time.UTC)

// setSubqueryUnless are the `unless` queries of the cerberus-shaped
// reproduction. Which of them poisons the cache, and for which of
// setSubqueryReads, differs by line: by what a line builds the set of while
// planning, and by the predicate it keeps the verdict under.
var setSubqueryUnless = []string{
	`setup unless on(i) setup{i="1"}`,
	`setup unless on() setup{i="1"}`,
	`setup unless on() setup{job="node"}`,
}

// setSubqueryReads are the queries run after each `unless`.
var setSubqueryReads = []string{
	`setup`,
	`count_over_time(setup[5h])`,
}

// setSubqueryReference returns the Prometheus reference's answer to every query
// of the cerberus-shaped reproduction over its seed, in the form joinSeries
// returns.
func setSubqueryReference(t *testing.T) map[string][]string {
	t.Helper()
	series := make([]oracle.Series, setSubquerySeries)
	for i := range series {
		series[i].Labels = map[string]string{"__name__": "setup", "job": "api", "i": strconv.Itoa(i)}
		for n := range setSubquerySamples {
			at := setSubqueryAt.Add(-time.Duration(setSubquerySamples-1-n) * time.Second)
			series[i].Points = append(series[i].Points, oracle.Point{TMillis: at.UnixMilli(), Value: 1})
		}
	}
	answers := map[string][]string{}
	for _, q := range slices.Concat(setSubqueryUnless, setSubqueryReads) {
		results, err := oracle.Evaluate(t, series, oracle.Query{Expr: q, Start: setSubqueryAt, End: setSubqueryAt})
		if err != nil {
			t.Fatalf("%s: reference engine: %v", q, err)
		}
		answer := make([]string, 0, len(results))
		for _, r := range results {
			answer = append(answer, fmt.Sprintf("%s=%v", r.Labels["i"], r.Value))
		}
		slices.Sort(answer)
		answers[q] = answer
	}
	return answers
}

// TestConditionCache_SetSubqueryAcrossBuilds runs the set-subquery
// reproduction, in plain SQL and through cerberus, on every pinned build and
// requires:
//
//   - the plain-SQL reproduction to poison exactly the builds
//     chopt.ShapeDefectSetSubqueryConditionCache holds, and an `unless`
//     through the production wiring without the gate to poison the same builds
//     (the control that makes the gate observable);
//   - the production wiring to answer every `unless` and every read after it as
//     the Prometheus reference does, on every build, with the effective
//     use_query_condition_cache of the `unless` read back from
//     system.query_log: 0 wherever the defect reaches.
func TestConditionCache_SetSubqueryAcrossBuilds(t *testing.T) {
	want := setSubqueryReference(t)
	slots := make(chan struct{}, conditionCacheConcurrentBuilds)
	for _, build := range setSubqueryBuilds {
		t.Run(build.image, func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			s := startServer(ctx, t, build.image)
			seedSetSubqueryProbe(ctx, t, s)

			rawPoisoned := s.rawSetSubqueryPoisoned(ctx, t)
			if rawPoisoned != build.poisons {
				t.Errorf("plain-SQL reproduction poisoned = %v; want %v", rawPoisoned, build.poisons)
			}
			if got := chopt.KnownShapeDefect(chopt.ShapeDefectSetSubqueryConditionCache, s.version); got != rawPoisoned {
				t.Errorf("chopt says the set-subquery defect affects %s = %v, but the reproduction poisoned = %v", s.version, got, rawPoisoned)
			}

			set := chopttest.ResolveEnabledSet(ctx, t, s.admin, chopt.SelectionAuto)
			rules := choptwire.SettingsRules(set, schema.DefaultOTelMetrics(), schema.DefaultOTelTraces(), schema.DefaultOTelLogs())
			if rules.ResultCache {
				t.Fatal("the resolved set enabled result_cache; every probe answer must be computed, not served from cache")
			}
			ungated := rules
			ungated.SetSubqueryConditionCacheDefect = false
			raw := newProbeMux(t, s.client(t, adminUser, adminPassword, chclient.Config{}), ungated)
			poisoned := false
			for _, unless := range setSubqueryUnless {
				for _, read := range setSubqueryReads {
					s.dropConditionCache(ctx, t)
					raw.joinSeries(ctx, t, setSubqueryAt, unless, 1)
					got := raw.joinSeries(ctx, t, setSubqueryAt, read, 1)
					poisoned = poisoned || !slices.Equal(got, want[read])
				}
			}
			if poisoned != build.poisons {
				t.Errorf("cerberus-shaped reproduction without the gate poisoned = %v; want %v", poisoned, build.poisons)
			}

			prodClient := s.client(t, adminUser, adminPassword, chclient.Config{})
			prodClient.SetQueryConditionCacheDisabled(chopt.KnownUnsafe(chopt.FeatureConditionCache, s.version))
			prod := newProbeMux(t, prodClient, rules)

			for i, unless := range setSubqueryUnless {
				s.dropConditionCache(ctx, t)
				setID := fmt.Sprintf("set-probe-unless-%d-%d", i, time.Now().UnixNano())
				got := prod.joinSeries(chclient.WithQueryID(ctx, setID), t, setSubqueryAt, unless, -1)
				if !slices.Equal(got, want[unless]) {
					t.Errorf("production answer to %s = %v; want %v", unless, got, want[unless])
				}
				for _, read := range setSubqueryReads {
					got := prod.joinSeries(ctx, t, setSubqueryAt, read, -1)
					if !slices.Equal(got, want[read]) {
						t.Errorf("production answer to %s after %s = %v; want %v", read, unless, got, want[read])
					}
				}
				if build.poisons {
					s.assertEffectiveSetting(ctx, t, setID, settingQCC, "0")
				}
			}
		})
	}
}

// seedSetSubqueryProbe creates the plain-SQL probe's table and seeds the
// PromQL probe's series, each ending at setSubqueryAt, through
// cerberus's own DDL.
func seedSetSubqueryProbe(ctx context.Context, t *testing.T, s *server) {
	t.Helper()
	s.exec(ctx, t, "CREATE TABLE "+setSubqueryRawTable+" (k String, a Map(String, String), "+
		"INDEX av mapValues(a) TYPE bloom_filter(0.01) GRANULARITY 1) ENGINE = MergeTree ORDER BY (k, a)")
	s.exec(ctx, t, "INSERT INTO "+setSubqueryRawTable+" VALUES ('up', map('job', 'api', 'i', '1')), "+
		"('up', map('job', 'api', 'i', '2')), ('load', map('job', 'api', 'i', '1'))")
	if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
		t.Fatalf("%s: apply DDL: %v", s.image, err)
	}
	s.exec(ctx, t, fmt.Sprintf(`
INSERT INTO otel_metrics_gauge (ServiceName, MetricName, Attributes, TimeUnix, Value)
SELECT 'svc', 'setup', map('job', 'api', 'i', toString(number %% %[1]d)), toDateTime64(%[2]d - intDiv(number, %[1]d), 9), 1
FROM numbers(%[1]d * %[3]d)`,
		setSubquerySeries, setSubqueryAt.Unix(), setSubquerySamples))
}

// rawSetSubqueryPoisoned runs the plain-SQL reproduction through the cache and
// reports whether the read after it lost rows.
func (s *server) rawSetSubqueryPoisoned(ctx context.Context, t *testing.T) bool {
	t.Helper()
	s.dropConditionCache(ctx, t)
	var n uint64
	for _, q := range []string{setSubqueryRawSet, setSubqueryRawRead} {
		if err := s.admin.Conn().QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatalf("plain-SQL reproduction (%s): %v", q, err)
		}
	}
	return n != setSubqueryRawRows
}
