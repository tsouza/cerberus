//go:build integration

package chserver

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chopttest"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// joinRuntimeFilterBuilds are the pinned builds of the join runtime-filter
// probe, each with whether its reproduction poisons the condition cache. The
// probe runs under each build's default join runtime filters, except where
// forceRuntimeFilters turns them on for the query, as an operator profile
// can on 26.1, whose default leaves them off. Every line the defect reaches
// is pinned at its latest release, since none received a fix:
//
//   - 25.12.11.4: the last release of the line before the range, at its
//     default (join runtime filters off).
//   - 26.1.12.23: the latest 26.1 release, with join runtime filters on.
//   - 26.2.19.43, 26.3.77.6, 26.4.5.143, 26.5.7.64, 26.6.8.7: the latest
//     release of each line, at the default (on from 26.2).
//   - 26.7.1.1315: the first release of the first line the reproduction comes
//     back clean on.
var joinRuntimeFilterBuilds = []struct {
	image               string
	forceRuntimeFilters bool
	poisons             bool
}{
	{"clickhouse/clickhouse-server:25.12.11.4-alpine", false, false},
	{"clickhouse/clickhouse-server:26.1.12.23-alpine", true, true},
	{"clickhouse/clickhouse-server:26.2.19.43-alpine", false, true},
	{"clickhouse/clickhouse-server:26.3.77.6-alpine", false, true},
	{"clickhouse/clickhouse-server:26.4.5.143-alpine", false, true},
	{"clickhouse/clickhouse-server:26.5.7.64-alpine", false, true},
	{"clickhouse/clickhouse-server:26.6.8.7-alpine", false, true},
	{"clickhouse/clickhouse-server:26.7.1.1315-alpine", false, false},
}

// settingJoinRuntimeFilters is ClickHouse's join runtime-filter switch,
// which the probe turns on per query on a build whose default leaves it off.
const settingJoinRuntimeFilters = "enable_join_runtime_filters"

// joinRuntimeFilterRawProbe is the defect's reproduction in plain SQL: two
// joins over merge() whose left reads share the predicate k = 'l'. The first
// matches nothing, so its runtime filter empties the left granule; the second
// matches one row. %s is the SETTINGS clause.
const (
	joinRuntimeFilterRawTable = "rf_probe"
	joinRuntimeFilterRawJoin  = "SELECT count() FROM (SELECT j FROM merge(currentDatabase(), '^" + joinRuntimeFilterRawTable + "$') WHERE k = 'l') AS L " +
		"INNER JOIN (SELECT j FROM merge(currentDatabase(), '^" + joinRuntimeFilterRawTable + "$') WHERE k = '%s') AS R ON L.j = R.j SETTINGS %s"
	// joinRuntimeFilterRawMatches is the second join's answer: the one right
	// row that shares the left row's j.
	joinRuntimeFilterRawMatches = 1
)

// joinRuntimeFilterPromQL are the cerberus-shaped reproduction: two default
// vector matches sharing the left operand dup_b, each an INNER JOIN on the
// label set alone. The first matches nothing (dup_a carries other labels);
// the second matches both dup_b series with themselves.
var joinRuntimeFilterPromQL = []string{
	`dup_b + dup_a`,
	`dup_b + dup_b`,
}

// joinRuntimeFilterSecondSeries is the second query's answer: each dup_b
// series doubled.
var joinRuntimeFilterSecondSeries = []string{"1=2", "2=4"}

// joinRuntimeFilterAt is the instant both PromQL queries evaluate at; every
// seeded sample sits one minute before it.
var joinRuntimeFilterAt = time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)

// TestConditionCache_JoinRuntimeFilterAcrossBuilds runs the join
// runtime-filter reproduction, in plain SQL and through cerberus, on every
// pinned build and requires:
//
//   - the plain-SQL reproduction to poison exactly the builds
//     chopt.ShapeDefectJoinRuntimeFilterConditionCache holds, and the
//     cerberus-shaped one through a handler that pins the cache on to poison
//     the same builds (the control that makes the gate observable);
//   - the production wiring — the resolved set, its settings rules and the
//     client-wide override — to answer the second PromQL query correctly on
//     every build, with the join's effective use_query_condition_cache read
//     back from system.query_log: 0 wherever the defect reaches.
func TestConditionCache_JoinRuntimeFilterAcrossBuilds(t *testing.T) {
	slots := make(chan struct{}, conditionCacheConcurrentBuilds)
	for _, build := range joinRuntimeFilterBuilds {
		t.Run(build.image, func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			s := startServer(ctx, t, build.image)
			if build.forceRuntimeFilters {
				ctx = chclient.WithQuerySetting(ctx, settingJoinRuntimeFilters, 1)
			}
			seedJoinRuntimeFilterProbe(ctx, t, s)

			rawPoisoned := s.rawJoinRuntimeFilterPoisoned(ctx, t, build.forceRuntimeFilters)
			if rawPoisoned != build.poisons {
				t.Errorf("plain-SQL reproduction poisoned = %v; want %v", rawPoisoned, build.poisons)
			}
			if got := chopt.KnownShapeDefect(chopt.ShapeDefectJoinRuntimeFilterConditionCache, s.version); got != rawPoisoned {
				t.Errorf("chopt says the join runtime-filter defect affects %s = %v, but the reproduction poisoned = %v", s.version, got, rawPoisoned)
			}

			raw := newProbeMux(t, s.client(t, adminUser, adminPassword, chclient.Config{}), engine.SettingsRules{})
			s.dropConditionCache(ctx, t)
			raw.joinSeries(ctx, t, joinRuntimeFilterAt, joinRuntimeFilterPromQL[0], 1)
			if poisoned := !slices.Equal(raw.joinSeries(ctx, t, joinRuntimeFilterAt, joinRuntimeFilterPromQL[1], 1), joinRuntimeFilterSecondSeries); poisoned != build.poisons {
				t.Errorf("cerberus-shaped reproduction with the cache pinned on poisoned = %v; want %v", poisoned, build.poisons)
			}

			set := chopttest.ResolveEnabledSet(ctx, t, s.admin, chopt.SelectionAuto)
			rules := choptwire.SettingsRules(set, schema.DefaultOTelMetrics(), schema.DefaultOTelTraces(), schema.DefaultOTelLogs())
			if rules.ResultCache {
				t.Fatal("the resolved set enabled result_cache; every probe answer must be computed, not served from cache")
			}
			prodClient := s.client(t, adminUser, adminPassword, chclient.Config{})
			prodClient.SetQueryConditionCacheDisabled(chopt.KnownUnsafe(chopt.FeatureConditionCache, s.version))
			prod := newProbeMux(t, prodClient, rules)

			s.dropConditionCache(ctx, t)
			firstID := fmt.Sprintf("rf-probe-first-%d", time.Now().UnixNano())
			prod.joinSeries(chclient.WithQueryID(ctx, firstID), t, joinRuntimeFilterAt, joinRuntimeFilterPromQL[0], -1)
			if got := prod.joinSeries(ctx, t, joinRuntimeFilterAt, joinRuntimeFilterPromQL[1], -1); !slices.Equal(got, joinRuntimeFilterSecondSeries) {
				t.Errorf("production answer to %s after %s = %v; want %v", joinRuntimeFilterPromQL[1], joinRuntimeFilterPromQL[0], got, joinRuntimeFilterSecondSeries)
			}
			if build.poisons {
				s.assertEffectiveSetting(ctx, t, firstID, settingQCC, "0")
			}
		})
	}
}

// seedJoinRuntimeFilterProbe creates the plain-SQL probe's table and seeds
// the PromQL probe's series through cerberus's own DDL: dup_b holds two
// series in job x, dup_a one in job y, dup_c one in job x.
func seedJoinRuntimeFilterProbe(ctx context.Context, t *testing.T, s *server) {
	t.Helper()
	s.exec(ctx, t, "CREATE TABLE "+joinRuntimeFilterRawTable+" (k String, j String) ENGINE = MergeTree ORDER BY k")
	s.exec(ctx, t, "INSERT INTO "+joinRuntimeFilterRawTable+" VALUES ('l', 'x'), ('r1', 'y'), ('r2', 'x')")
	if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
		t.Fatalf("%s: apply DDL: %v", s.image, err)
	}
	s.exec(ctx, t, fmt.Sprintf(`
INSERT INTO otel_metrics_gauge (ServiceName, MetricName, Attributes, TimeUnix, Value) VALUES
    ('svc', 'dup_b', map('job', 'x', 'i', '1'), toDateTime64(%[1]d, 9), 1),
    ('svc', 'dup_b', map('job', 'x', 'i', '2'), toDateTime64(%[1]d, 9), 2),
    ('svc', 'dup_a', map('job', 'y'), toDateTime64(%[1]d, 9), 5),
    ('svc', 'dup_c', map('job', 'x'), toDateTime64(%[1]d, 9), 10)`,
		joinRuntimeFilterAt.Add(-time.Minute).Unix()))
}

// rawJoinRuntimeFilterPoisoned runs the plain-SQL reproduction through the
// cache and reports whether the second join lost its match.
func (s *server) rawJoinRuntimeFilterPoisoned(ctx context.Context, t *testing.T, forceRuntimeFilters bool) bool {
	t.Helper()
	settings := settingQCC + " = 1"
	if forceRuntimeFilters {
		settings += ", " + settingJoinRuntimeFilters + " = 1"
	}
	s.dropConditionCache(ctx, t)
	var n uint64
	for _, right := range []string{"r1", "r2"} {
		if err := s.admin.Conn().QueryRow(ctx, fmt.Sprintf(joinRuntimeFilterRawJoin, right, settings)).Scan(&n); err != nil {
			t.Fatalf("plain-SQL reproduction (right %s): %v", right, err)
		}
	}
	return n != joinRuntimeFilterRawMatches
}

// joinSeries runs the instant PromQL query q at at and returns each sample as
// <i label>=<value>, sorted. qcc pins use_query_condition_cache, or leaves it to
// the handler when negative.
func (p probeMux) joinSeries(ctx context.Context, t *testing.T, at time.Time, q string, qcc int) []string {
	t.Helper()
	params := url.Values{}
	params.Set("query", q)
	params.Set("time", strconv.FormatInt(at.Unix(), 10))
	var resp struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	serveJSON(cacheCtx(ctx, qcc), t, p.mux, "/api/v1/query?"+params.Encode(), &resp)
	out := make([]string, 0, len(resp.Data.Result))
	for _, r := range resp.Data.Result {
		if len(r.Value) != promSampleFields {
			t.Fatalf("series %v: value %v is not a [timestamp, value] pair", r.Metric, r.Value)
		}
		out = append(out, fmt.Sprintf("%s=%v", r.Metric["i"], r.Value[1]))
	}
	slices.Sort(out)
	return out
}
