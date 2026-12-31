//go:build chdb

// chDB-backed coverage of Loki statements over a JSON-typed
// ResourceAttributes column that reach ClickHouse outside the metadata
// builders attr_strategy_fullmap_chdb_test.go covers: the /tail poll
// (the query path every poll runs) and the /query_range Lang (langForRangeRequest). A Map
// subscript over a JSON column is rejected by ClickHouse
// (ILLEGAL_TYPE_OF_ARGUMENT); the tail logs that failure and closes the
// socket having sent nothing, so its delivered lines and labels are
// asserted, not only that it connected.
//
// Lives in package loki (not loki_test) to reuse tail_overflow_chdb_test.go's
// dialTailFrom and the unexported tailPollInterval, which it mutates — so,
// like that file, it must NOT t.Parallel().

package loki

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// jsonStrategiesLogsTable is the JSON-typed logs table this file seeds.
const jsonStrategiesLogsTable = "strategies_json_logs"

// mapStrategiesLogsTable is the Map-typed twin of jsonStrategiesLogsTable,
// seeded with the same rows.
const mapStrategiesLogsTable = "strategies_map_logs"

// newJSONStrategiesLogsServer seeds jsonStrategiesLogsTable with two api
// lines and one web line at base, base+1ms, base+2ms, and serves a handler
// whose cell resolves ResourceAttributes to JSON.
func newJSONStrategiesLogsServer(t *testing.T, base time.Time) *httptest.Server {
	t.Helper()
	return newStrategiesLogsServer(t, base, jsonStrategiesLogsTable, chsql.AttrStrategyJSON)
}

// newStrategiesLogsServer seeds table with newJSONStrategiesLogsServer's
// rows, its ResourceAttributes stored as the strategy says, and serves a
// handler whose cell resolves ResourceAttributes to that strategy.
func newStrategiesLogsServer(t *testing.T, base time.Time, table string, strategy chsql.AttrStrategy) *httptest.Server {
	t.Helper()
	const dt64Layout = "2006-01-02 15:04:05.000000000"
	ts := func(i int) string { return base.Add(time.Duration(i) * time.Millisecond).Format(dt64Layout) }
	attrsType, attrs := "Map(String, String)", func(job, svc string) string {
		return fmt.Sprintf("map('job', '%s', 'service.name', '%s')", job, svc)
	}
	if strategy == chsql.AttrStrategyJSON {
		attrsType, attrs = "JSON", func(job, svc string) string {
			return fmt.Sprintf(`'{"job":"%s","service.name":"%s"}'`, job, svc)
		}
	}
	c := chclienttest.NewChDB(t)
	c.Seed(t, fmt.Sprintf(`CREATE TABLE %[1]s (
    Timestamp DateTime64(9),
    Body String,
    SeverityText String,
    SeverityNumber UInt8,
    LogAttributes Map(String, String),
    ResourceAttributes %[2]s
) ENGINE = Memory;
INSERT INTO %[1]s (Timestamp, Body, LogAttributes, ResourceAttributes) VALUES
    (toDateTime64('%[3]s', 9), 'api-1', map(), %[6]s),
    (toDateTime64('%[4]s', 9), 'web-1', map(), %[7]s),
    (toDateTime64('%[5]s', 9), 'api-2', map(), %[6]s);`,
		table, attrsType, ts(0), ts(1), ts(2), attrs("api", "svc-a"), attrs("web", "svc-b")))
	s := schema.DefaultOTelLogs()
	s.LogsTable = table
	h := New(c, s, nil)
	h.Strategies = chsql.NewSchemaStrategiesCell(chsql.ResolvedSchemaStrategies{Logs: chsql.SchemaStrategies{
		Attrs: chsql.AttrStrategies{s.ResourceAttributesColumn: strategy},
	}})
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestTail_ChDB_JSONResourceAttributes pins that /tail matches its stream
// selector against a JSON-typed ResourceAttributes and delivers each
// matching line under the stream labels read from it.
func TestTail_ChDB_JSONResourceAttributes(t *testing.T) {
	prev := tailPollInterval
	tailPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { tailPollInterval = prev })

	base := time.Now().UTC().Add(-time.Second)
	srv := newJSONStrategiesLogsServer(t, base)
	conn := dialTailFrom(t, srv, `{job="api"}`, 10, base)

	want := []string{"api-1", "api-2"}
	var got []string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(got) < len(want) {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, payload, err := conn.ReadMessage()
		if err != nil {
			break
		}
		var chunk struct {
			Streams []struct {
				Stream map[string]string `json:"stream"`
				Values [][]string        `json:"values"`
			} `json:"streams"`
		}
		if err := json.Unmarshal(payload, &chunk); err != nil {
			t.Fatalf("unmarshal: %v (payload=%s)", err, payload)
		}
		for _, st := range chunk.Streams {
			if st.Stream["job"] != "api" || st.Stream["service_name"] != "svc-a" {
				t.Errorf("stream labels = %v, want job=api service_name=svc-a", st.Stream)
			}
			for _, v := range st.Values {
				got = append(got, v[1])
			}
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tail delivered %v, want %v", got, want)
	}
}

// TestQueryRange_ChDB_JSONResourceAttributes pins that /query_range — the
// Lang langForRangeRequest builds — matches a stream selector against a
// JSON-typed ResourceAttributes and labels each line from it.
func TestQueryRange_ChDB_JSONResourceAttributes(t *testing.T) {
	base := time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC)
	srv := newJSONStrategiesLogsServer(t, base)
	resp, err := http.Get(srv.URL + "/loki/api/v1/query_range?" + url.Values{
		"query":     {`{job="api"}`},
		"start":     {strconv.FormatInt(base.Add(-time.Minute).UnixNano(), 10)},
		"end":       {strconv.FormatInt(base.Add(time.Minute).UnixNano(), 10)},
		"direction": {"forward"},
	}.Encode())
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var out struct {
		Data struct {
			Result []struct {
				Stream map[string]string `json:"stream"`
				Values [][]string        `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var got []string
	for _, r := range out.Data.Result {
		if r.Stream["job"] != "api" || r.Stream["service_name"] != "svc-a" {
			t.Errorf("stream labels = %v, want job=api service_name=svc-a", r.Stream)
		}
		for _, v := range r.Values {
			got = append(got, v[1])
		}
	}
	if want := []string{"api-1", "api-2"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("query_range lines = %v, want %v", got, want)
	}
}

// TestQueryRange_ChDB_JSONResourceAttributesRangeAggregation pins that a
// range aggregation over a JSON-typed ResourceAttributes answers. Its row
// stage passes ResourceAttributes through Project layers as a bare column,
// which must reach the layer that reads it under the same name.
func TestQueryRange_ChDB_JSONResourceAttributesRangeAggregation(t *testing.T) {
	base := time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC)
	srv := newJSONStrategiesLogsServer(t, base)
	series := map[string]string{"detected_level": "unknown", "job": "api", "service_name": "svc-a"}
	for _, tc := range []struct {
		query string
		want  map[string][][]any
	}{
		{
			// api-1 sits exactly on base and api-2 2ms after it, so each of
			// the two steps' (t-1m, t] windows holds one line.
			query: `count_over_time({job="api"}[1m])`,
			want:  map[string][][]any{fmt.Sprint(series): {{float64(base.Unix()), "1"}, {float64(base.Add(time.Minute).Unix()), "1"}}},
		},
		{
			// No line is JSON, so no line carries level="x".
			query: `count_over_time({job="api"} | json | level="x" [1m])`,
			want:  map[string][][]any{},
		},
	} {
		t.Run(tc.query, func(t *testing.T) {
			resp, err := http.Get(srv.URL + "/loki/api/v1/query_range?" + url.Values{
				"query": {tc.query},
				"start": {strconv.FormatInt(base.Add(-time.Minute).UnixNano(), 10)},
				"end":   {strconv.FormatInt(base.Add(time.Minute).UnixNano(), 10)},
				"step":  {"60"},
			}.Encode())
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d: %s", resp.StatusCode, body)
			}
			var out struct {
				Data struct {
					ResultType string `json:"resultType"`
					Result     []struct {
						Metric map[string]string `json:"metric"`
						Values [][]any           `json:"values"`
					} `json:"result"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatalf("decode %s: %v", body, err)
			}
			if out.Data.ResultType != "matrix" {
				t.Fatalf("resultType = %q, want matrix", out.Data.ResultType)
			}
			got := map[string][][]any{}
			for _, r := range out.Data.Result {
				got[fmt.Sprint(r.Metric)] = r.Values
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("matrix = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestQueryRange_ChDB_JSONResourceAttributesGroupedRangeAggregation pins
// that a vector aggregation grouping a range aggregation answers over a
// JSON-typed ResourceAttributes the series it answers over a Map-typed one
// holding the same rows. Above the range aggregation's per-row stage,
// ResourceAttributes names the stream's computed label map, a
// Map(String, String), so the grouping keys read it as a Map whatever type
// the stored column has.
func TestQueryRange_ChDB_JSONResourceAttributesGroupedRangeAggregation(t *testing.T) {
	base := time.Date(2026, 5, 14, 12, 0, 0, 0, time.UTC)
	queries := []string{
		`sum by (job) (count_over_time({job="api"} | logfmt [1m]))`,
		`sum by (service_name) (rate({job="api"}[1m]))`,
		`sum by (job) (count_over_time({job="api"}[1m]))`,
		`sum by (detected_level) (count_over_time({job="api"}[1m]))`,
		`sum by (n) (count_over_time({job="api"} | regexp "api-(?P<n>\\d)" [1m]))`,
		// The key of an unwrapped series reads the labels the stream stores empty.
		`max_over_time({job="api"} | regexp "api-(?P<n>\\d)" | pattern "<p>-<_>" | unwrap n [1m])`,
		`sum by (job) (max_over_time({job="api"} | regexp "api-(?P<n>\\d)" | pattern "<p>-<_>" | unwrap n [1m]))`,
	}
	answer := func(t *testing.T, srv *httptest.Server, query string) string {
		t.Helper()
		resp, err := http.Get(srv.URL + "/loki/api/v1/query_range?" + url.Values{
			"query": {query},
			"start": {strconv.FormatInt(base.Add(-time.Minute).UnixNano(), 10)},
			"end":   {strconv.FormatInt(base.Add(time.Minute).UnixNano(), 10)},
			"step":  {"60"},
		}.Encode())
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d: %s", resp.StatusCode, body)
		}
		var out struct {
			Data struct {
				Result []struct {
					Metric map[string]string `json:"metric"`
					Values [][]any           `json:"values"`
				} `json:"result"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		if len(out.Data.Result) == 0 {
			t.Fatalf("empty matrix: %s", body)
		}
		got := map[string][][]any{}
		for _, r := range out.Data.Result {
			got[fmt.Sprint(r.Metric)] = r.Values
		}
		return fmt.Sprint(got)
	}
	want := map[string]string{}
	mapSrv := newStrategiesLogsServer(t, base, mapStrategiesLogsTable, chsql.AttrStrategyMap)
	for _, q := range queries {
		want[q] = answer(t, mapSrv, q)
	}
	jsonSrv := newJSONStrategiesLogsServer(t, base)
	for _, q := range queries {
		t.Run(q, func(t *testing.T) {
			if got := answer(t, jsonSrv, q); got != want[q] {
				t.Fatalf("JSON-typed matrix = %s, want the Map-typed %s", got, want[q])
			}
		})
	}
}
