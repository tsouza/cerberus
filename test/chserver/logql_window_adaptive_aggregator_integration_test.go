//go:build integration

package chserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chopttest"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// The seed: two services of logWindowLines lines each over the five minutes
// before logWindowEnd. Each line of logWindowManyService carries a request id
// of its own, so its labels name a series with one sample; the lines of
// logWindowFewService come in bursts that share a request id,
// logWindowFewSeries of them, so new series keep arriving over the window.
const (
	logWindowLines       = 1_000_000
	logWindowFewSeries   = 1_000
	logWindowSpan        = 5 * time.Minute
	logWindowManyService = "many-series"
	logWindowFewService  = "few-series"
)

// logWindowThreads fixes how many tables a statement's rows are split over.
// The adaptive aggregator freezes a thread's table at 16384 keys or 4 MiB of
// state: with this many threads each one passes the key count on
// logWindowManyService, and on logWindowFewService none can, while the
// samples of each pass the byte limit.
const logWindowThreads = 2

// The settings of the adaptive aggregator, and the counter of the bytes it
// staged: rows, labels included, held back for the merge because a frozen
// table does not know their series.
const (
	logWindowSwitch     = "enable_adaptive_aggregator"
	logWindowByteLimit  = "adaptive_aggregator_freeze_threshold_bytes"
	logWindowNoLimit    = "0"
	logWindowStagedRows = "AdaptiveAggregationStagedBytes"
)

var logWindowEnd = time.Date(2026, time.May, 14, 11, 0, 0, 0, time.UTC)

// TestLogQLWindowsStageOnlyLinesOfTheirOwnSeries serves LogQL range
// aggregations on a 26.8 server as cerberus does and with the
// histogram_adaptive_aggregator_off rule switched off. A LogQL window keeps
// the adaptive aggregator without its byte limit, so:
//
//   - over lines that each name a series of their own, it stages them, as the
//     server's default does, instead of holding every series once per thread;
//   - over few series with many samples, it stages nothing, where the server's
//     default freezes the tables on the samples' size and stages the rest.
//
// Both arms answer the same: every value is whole, so a sum does not depend on
// the order the threads add it in. The bytes staged separate the arms on every
// run; the peak memory also depends on how the threads share the rows, so it is
// logged and not compared. ClickHouse skips the adaptive path for a statement
// whose group count it remembers, so the runs switch those statistics off.
func TestLogQLWindowsStageOnlyLinesOfTheirOwnSeries(t *testing.T) {
	ctx := context.Background()
	s := startServer(ctx, t, classicBuild268)
	set, _, err := chopt.Resolve(chopt.Config{Optimizations: chopt.SelectionAuto, Capability: chopt.CapabilityAvailable}, s.version)
	if err != nil {
		t.Fatalf("resolve auto on %s: %v", s.version, err)
	}
	seedLogWindows(ctx, t, s)

	rules := choptwire.SettingsRules(set, schema.DefaultOTelMetrics(), schema.DefaultOTelTraces(), schema.DefaultOTelLogs())
	mux := func(rule bool) http.Handler {
		armRules := rules
		armRules.HistogramAdaptiveAggregatorOff = rule
		h := loki.New(s.client(t, adminUser, adminPassword, chclient.Config{}), schema.DefaultOTelLogs(), nil)
		h.Engine.SetSettings(armRules)
		m := http.NewServeMux()
		h.Mount(m)
		return m
	}
	served, serverDefault := mux(rules.HistogramAdaptiveAggregatorOff), mux(false)

	for _, tc := range []struct {
		name, service, query string
		staged               bool
	}{
		{"unwrap over one sample per series", logWindowManyService, `sum(sum_over_time({service_name="%s"} | logfmt | unwrap n [5m]))`, true},
		{"count over one line per series", logWindowManyService, `sum(count_over_time({service_name="%s"}[5m]))`, true},
		{"unwrap over few series", logWindowFewService, `sum(sum_over_time({service_name="%s"} | logfmt | unwrap n [5m]))`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := fmt.Sprintf(tc.query, tc.service)
			got, want := s.runLogWindow(ctx, t, served, query), s.runLogWindow(ctx, t, serverDefault, query)
			t.Logf("%s: %s peaks at %d bytes staging %d; under the server's defaults %d staging %d",
				s.version, query, got.peak, got.staged, want.peak, want.staged)
			chopttest.AssertQuerySettingStamped(ctx, t, s.admin.Conn(), got.queryID, logWindowByteLimit, logWindowNoLimit)
			chopttest.AssertQuerySettingAbsent(ctx, t, s.admin.Conn(), got.queryID, logWindowSwitch)
			if want.staged == 0 {
				t.Fatalf("the server's defaults staged nothing for %s, so the comparison measures nothing", query)
			}
			if staged := got.staged > 0; staged != tc.staged {
				t.Errorf("%s staged %d bytes in the adaptive aggregator; want some = %v", query, got.staged, tc.staged)
			}
			if got.answer != want.answer {
				t.Errorf("%s answers %s; under the server's defaults %s", query, got.answer, want.answer)
			}
		})
	}
}

// logWindowRun is one request's query id, peak memory, bytes staged in the
// adaptive aggregator, and answer.
type logWindowRun struct {
	queryID      string
	peak, staged uint64
	answer       string
}

// runLogWindow serves query at logWindowEnd through mux.
func (s *server) runLogWindow(ctx context.Context, t *testing.T, mux http.Handler, query string) logWindowRun {
	t.Helper()
	run := logWindowRun{queryID: "log-window-" + strconv.FormatInt(time.Now().UnixNano(), 10)}
	runCtx := chclient.WithQueryID(ctx, run.queryID)
	runCtx = chclient.WithQuerySetting(runCtx, "collect_hash_table_stats_during_aggregation", 0)
	runCtx = chclient.WithQuerySetting(runCtx, "max_threads", logWindowThreads)
	var body struct {
		Data struct {
			Result json.RawMessage `json:"result"`
		} `json:"data"`
	}
	serveJSON(runCtx, t, mux, "/loki/api/v1/query?"+url.Values{
		"query": {query}, "time": {strconv.FormatInt(logWindowEnd.UnixNano(), 10)},
	}.Encode(), &body)
	run.answer = string(body.Data.Result)
	s.flushLogs(ctx, t)
	run.peak = s.peakMemory(ctx, t, run.queryID)
	run.staged = s.profileEvent(ctx, t, run.queryID, logWindowStagedRows)
	return run
}

// seedLogWindows creates the logs table and fills both services, the
// request id a stream label of each line and a field of its body. The
// unwrapped value is a whole number, so the order rows reach a sum in does not
// change it.
func seedLogWindows(ctx context.Context, t *testing.T, s *server) {
	t.Helper()
	if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Logs}); err != nil {
		t.Fatalf("apply the logs schema: %v", err)
	}
	for service, burst := range map[string]int{logWindowManyService: 1, logWindowFewService: logWindowLines / logWindowFewSeries} {
		requestID := fmt.Sprintf("concat('req-', leftPad(toString(intDiv(number, %d)), 32, '0'))", burst)
		s.exec(ctx, t, fmt.Sprintf(`INSERT INTO otel_logs (Timestamp, ServiceName, Body, ResourceAttributes) `+
			`SELECT toDateTime64(%d, 9) - toIntervalNanosecond(number * %d), '%s', `+
			`concat('request_id=', %s, ' n=', toString(number %% 100)), `+
			`map('service.name', '%s', 'request', %s) FROM numbers(%d)`,
			logWindowEnd.Unix(), logWindowSpan.Nanoseconds()/logWindowLines, service, requestID, service, requestID, logWindowLines))
	}
}
