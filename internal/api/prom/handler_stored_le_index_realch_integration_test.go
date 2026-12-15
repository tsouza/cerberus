//go:build integration

// Real-ClickHouse pins for the stored-`le` index, on the supported floor and
// on a 26.8 build:
//
//   - the schema apply adds idx_attr_le to a metrics table that lacks it and
//     queues its MATERIALIZE INDEX without waiting for it, and the index
//     serves the table only once that mutation is done: while it is pending,
//     even with the index present, histogram_quantile over a plain-named
//     selector keeps answering as though the name stored no `le`;
//   - histogram_quantile(0.9, up * 2) over a metric with no `le` reads no row
//     and no byte, before the backfill (the empty-vector fold) and after it
//     (the gated argument, whose probe the index answers), as v1.24.0 read;
//   - once the index serves the tables, histogram_quantile(0.5, lat * 1) over
//     a gauge stored with `le` labels answers Prometheus's value.
//
// Run locally with:
//
//	just stored-le-index-integration
package prom_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// storedLeIndexCHImages are the supported floor and a 26.8 LTS build.
var storedLeIndexCHImages = []string{
	"clickhouse/clickhouse-server:26.3.17.56-alpine",
	"clickhouse/clickhouse-server:26.8.10.6-alpine",
}

// The seed: storedLeUpSeries `up` series, one sample a minute over the hour
// before the evaluation instant, beside metrics whose names sort on either
// side of `up` and whose rows carry `le`, so granules holding `up` rows hold
// `le` rows of other names too.
const (
	storedLeUpSeries      = 2000
	storedLeSamples       = 60
	storedLeNeighbourRows = 20000
	storedLeServerTimeout = 10 * time.Minute
	// storedLeServeWait bounds how long the follow-up takes to see a
	// finished backfill: a few of its polls.
	storedLeServeWait = 2 * time.Minute
)

// storedLeIndexName is the index the schema apply adds.
const storedLeIndexName = "idx_attr_le"

// storedLeIndexExpr is the index expression the probe statement filters on,
// as the emitter spells it; storedLeGate is the scalar subquery a gated
// argument's scans carry.
const (
	storedLeIndexExpr = "if((has(mapKeys(`Attributes`), 'le') OR has(mapKeys(`ResourceAttributes`), 'le')), `MetricName`, '')"
	storedLeGate      = "(SELECT toFloat64(count())"
)

// storedLeTables are the merge()-unioned metrics tables the index goes on.
var storedLeTables = []string{"otel_metrics_gauge", "otel_metrics_sum", "otel_metrics_histogram"}

func TestStoredLeIndex_RealCH(t *testing.T) {
	for _, image := range storedLeIndexCHImages {
		t.Run(image, func(t *testing.T) {
			client := startStaleMarkerCH(t, image)
			ctx, cancel := context.WithTimeout(t.Context(), storedLeServerTimeout)
			defer cancel()
			conn := client.Conn()
			exec := func(stmt string) {
				t.Helper()
				if err := conn.Exec(ctx, stmt); err != nil {
					t.Fatalf("%v\n%s", err, stmt)
				}
			}
			cfg := ddl.Config{Database: "otel"}

			// A deployment from before the index: the tables without it,
			// holding data.
			if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("apply metrics DDL: %v", err)
			}
			for _, table := range storedLeTables {
				exec(fmt.Sprintf("ALTER TABLE otel.%s DROP INDEX %s", table, storedLeIndexName))
			}
			eval := time.Now().UTC().Truncate(time.Minute)
			seedStoredLe(t, exec, eval)

			// Hold every mutation pending, then apply the schema again: it
			// adds the index and queues the backfill without waiting.
			for _, table := range storedLeTables {
				exec("SYSTEM STOP MERGES otel." + table)
			}
			followUp, err := ddl.ApplyWithFollowUp(ctx, conn, cfg, []ddl.Signal{ddl.Metrics})
			if err != nil {
				t.Fatalf("re-apply metrics DDL: %v", err)
			}
			leIndex := &schema.LeIndex{}
			runCtx, stopRun := context.WithCancel(ctx)
			t.Cleanup(stopRun)
			go followUp.PublishingLeIndex(leIndex).Run(runCtx, conn, func([]string) {})
			waitStoredLe(t, "the follow-up to report the pending backfills", func() bool {
				return slices.Equal(leIndex.Pending(), storedLeTables)
			})
			for _, table := range storedLeTables {
				if !storedLeIndexPresent(ctx, t, client, table) {
					t.Fatalf("the re-apply did not add %s to %s", storedLeIndexName, table)
				}
				if leIndex.Serves(table) {
					t.Fatalf("the index serves %s while its backfill is pending", table)
				}
			}

			s := schema.DefaultOTelMetrics()
			s.LeIndex = leIndex
			mux := http.NewServeMux()
			prom.New(client, s, nil).Mount(mux)

			t.Run("pending: up * 2 reads nothing", func(t *testing.T) {
				assertStoredLeReadsNothing(ctx, t, client, mux, eval, false)
			})
			t.Run("pending: lat * 1 keeps the naming assumption", func(t *testing.T) {
				if got := storedLeQuery(t, mux, `histogram_quantile(0.5, lat * 1)`, eval, ""); len(got) != 0 {
					t.Errorf("answer before the backfill finished = %v; want the empty vector the naming assumption gives", got)
				}
			})

			for _, table := range storedLeTables {
				exec("SYSTEM START MERGES otel." + table)
			}
			waitStoredLe(t, "the index to serve every table once the backfills finish", func() bool {
				return !slices.ContainsFunc(storedLeTables, func(table string) bool { return !leIndex.Serves(table) })
			})
			if got := leIndex.Pending(); len(got) != 0 {
				t.Errorf("Pending once every table is served = %v; want none", got)
			}

			t.Run("served: up * 2 reads nothing", func(t *testing.T) {
				assertStoredLeReadsNothing(ctx, t, client, mux, eval, true)
			})
			t.Run("served: lat * 1 answers Prometheus's value", func(t *testing.T) {
				got := storedLeQuery(t, mux, `histogram_quantile(0.5, lat * 1)`, eval, "")
				want := []storedLeSample{{labels: map[string]string{"job": "x"}, value: 1}}
				if !slices.EqualFunc(got, want, func(a, b storedLeSample) bool {
					return a.value == b.value && fmt.Sprint(a.labels) == fmt.Sprint(b.labels)
				}) {
					t.Errorf("answer = %v; want %v", got, want)
				}
			})
		})
	}
}

// seedStoredLe writes `up` and its `le`-carrying neighbours into the gauge
// table, plain counters into the sum table, and a classic histogram, each
// table merged to one part.
func seedStoredLe(t *testing.T, exec func(string), eval time.Time) {
	t.Helper()
	from := eval.Add(-storedLeSamples * time.Minute).Format("2006-01-02 15:04:05")
	ts := func(sample string) string {
		return fmt.Sprintf("toDateTime64('%s', 9) + toIntervalMinute(%s)", from, sample)
	}
	exec(fmt.Sprintf(`INSERT INTO otel.otel_metrics_gauge (MetricName, Attributes, ResourceAttributes, ServiceName, TimeUnix, Value)
SELECT 'up', map('instance', toString(number %% %d)), map(), 'svc', %s, 1 FROM numbers(%d)`,
		storedLeUpSeries, ts(fmt.Sprintf("intDiv(number, %d) + 1", storedLeUpSeries)), storedLeUpSeries*storedLeSamples))
	for _, name := range []string{"uo_neighbour", "uq_neighbour"} {
		exec(fmt.Sprintf(`INSERT INTO otel.otel_metrics_gauge (MetricName, Attributes, ResourceAttributes, ServiceName, TimeUnix, Value)
SELECT '%s', map('instance', toString(number %% 50), 'le', toString(number %% 3)), map(), 'svc', %s, 1 FROM numbers(%d)`,
			name, ts(fmt.Sprintf("intDiv(number, %d) %% %d + 1", storedLeNeighbourRows/storedLeSamples, storedLeSamples)), storedLeNeighbourRows))
	}
	exec(fmt.Sprintf(`INSERT INTO otel.otel_metrics_gauge (MetricName, Attributes, ResourceAttributes, ServiceName, TimeUnix, Value) VALUES
    ('lat', map('job', 'x', 'le', '1'), map(), '', %[1]s, 5),
    ('lat', map('job', 'x', 'le', '2'), map(), '', %[1]s, 8),
    ('lat', map('job', 'x', 'le', '+Inf'), map(), '', %[1]s, 10)`, ts(strconv.Itoa(storedLeSamples))))
	exec(fmt.Sprintf(`INSERT INTO otel.otel_metrics_sum (MetricName, Attributes, ResourceAttributes, ServiceName, TimeUnix, Value, AggregationTemporality, IsMonotonic)
SELECT 'reqs_total', map('instance', toString(number %% %d)), map(), 'svc', %s, number, 2, true FROM numbers(%d)`,
		storedLeUpSeries, ts(fmt.Sprintf("intDiv(number, %d) + 1", storedLeUpSeries)), storedLeUpSeries*storedLeSamples))
	exec(fmt.Sprintf(`INSERT INTO otel.otel_metrics_histogram (MetricName, Attributes, ResourceAttributes, ServiceName, TimeUnix, Count, Sum, BucketCounts, ExplicitBounds, AggregationTemporality)
SELECT 'latency', map('instance', toString(number %% 100)), map(), 'svc', %s, 3, 1.5, [1, 2], [0.5], 2 FROM numbers(%d)`,
		ts(fmt.Sprintf("intDiv(number, 100) %% %d + 1", storedLeSamples)), storedLeNeighbourRows))
	for _, table := range storedLeTables {
		exec("OPTIMIZE TABLE otel." + table + " FINAL")
	}
}

// assertStoredLeReadsNothing runs histogram_quantile(0.9, up * 2) and holds
// its statements to reading no row and no byte, as v1.24.0's empty-vector
// fold read. When served, the query first probes the index in a statement
// of its own and, finding no row, runs the fold: no statement carries the
// gated argument.
func assertStoredLeReadsNothing(ctx context.Context, t *testing.T, client *chclient.Client, mux *http.ServeMux, eval time.Time, served bool) {
	t.Helper()
	queryID := fmt.Sprintf("stored-le-%d", time.Now().UnixNano())
	if got := storedLeQuery(t, mux, `histogram_quantile(0.9, up * 2)`, eval, queryID); len(got) != 0 {
		t.Errorf("answer = %v; want the empty vector", got)
	}
	conn := client.Conn()
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush logs: %v", err)
	}
	var statements, rows, bytes uint64
	var queries []string
	row := conn.QueryRow(ctx, `SELECT count(), toUInt64(sum(read_rows)), toUInt64(sum(read_bytes)), groupArray(query)
FROM system.query_log WHERE query_id = ? AND type = 'QueryFinish'`, queryID)
	if err := row.Scan(&statements, &rows, &bytes, &queries); err != nil {
		t.Fatalf("read query_log for %s: %v", queryID, err)
	}
	t.Logf("statements=%d read_rows=%d read_bytes=%d", statements, rows, bytes)
	if statements == 0 {
		t.Fatalf("query_log holds no finished statement for %s", queryID)
	}
	if rows != 0 || bytes != 0 {
		t.Errorf("read %d rows and %d bytes; want none, as v1.24.0 read; statements:\n%s", rows, bytes, strings.Join(queries, "\n"))
	}
	probes := 0
	for _, q := range queries {
		if strings.Contains(q, storedLeIndexExpr) {
			probes++
		}
		if strings.Contains(q, storedLeGate) {
			t.Errorf("a statement carries the gated argument:\n%s", q)
		}
	}
	if want := map[bool]int{false: 0, true: 1}[served]; probes != want {
		t.Errorf("%d statements probe the index; want %d:\n%s", probes, want, strings.Join(queries, "\n"))
	}
}

// storedLeSample is one sample of an instant answer.
type storedLeSample struct {
	labels map[string]string
	value  float64
}

// storedLeQuery runs query as an instant query at eval through mux, stamping
// its statements with queryID when it is not empty, and returns its samples.
func storedLeQuery(t *testing.T, mux *http.ServeMux, query string, eval time.Time, queryID string) []storedLeSample {
	t.Helper()
	params := url.Values{"query": {query}, "time": {strconv.FormatInt(eval.Unix(), 10)}}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/query?"+params.Encode(), nil)
	if queryID != "" {
		req = req.WithContext(chclient.WithQueryID(req.Context(), queryID))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	body, err := io.ReadAll(rec.Result().Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", query, rec.Code, body)
	}
	var parsed struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("%s: decode %s: %v", query, body, err)
	}
	out := make([]storedLeSample, 0, len(parsed.Data.Result))
	for _, r := range parsed.Data.Result {
		raw, _ := r.Value[1].(string)
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			t.Fatalf("%s: value %v: %v", query, r.Value, err)
		}
		out = append(out, storedLeSample{labels: r.Metric, value: v})
	}
	return out
}

// storedLeIndexPresent reports whether table carries the index.
func storedLeIndexPresent(ctx context.Context, t *testing.T, client *chclient.Client, table string) bool {
	t.Helper()
	var n uint64
	row := client.Conn().QueryRow(ctx, `SELECT count() FROM system.data_skipping_indices
WHERE database = 'otel' AND table = ? AND name = ?`, table, storedLeIndexName)
	if err := row.Scan(&n); err != nil {
		t.Fatalf("read the indexes of %s: %v", table, err)
	}
	return n > 0
}

// waitStoredLe polls done until it holds, failing after storedLeServeWait.
func waitStoredLe(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(storedLeServeWait)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Second)
	}
}
