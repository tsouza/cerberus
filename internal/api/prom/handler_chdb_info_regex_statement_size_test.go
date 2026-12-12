//go:build chdb

package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// TestQuery_InfoOverRegexSelectorsAnswers_ChDB pins that info() over a
// regex-named data selector and a regex-named info selector — names spread
// across every metric table — composes to a statement ClickHouse parses and
// is answered, as reference Prometheus answers it, rather than refused by
// the emitted-SQL statement-size bound.
//
// websvc_g0 carries job=a; the info metric target_info carries job=a plus
// k8s=x and matches on Prometheus's default identifying labels (instance,
// job), so the answer is websvc_g0 with k8s=x added and its own value. The
// histogram, exponential-histogram and summary names the data regex also
// selects exist only to spread the selection across every table.
func TestQuery_InfoOverRegexSelectorsAnswers_ChDB(t *testing.T) {
	seedTime := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	ts := seedTime.Format("2006-01-02 15:04:05.000")
	seed := catalogGaugeDDL + catalogSumDDL + catalogHistogramDDL +
		catalogExpHistogramDDL + catalogSummaryDDL + fmt.Sprintf(`
INSERT INTO otel_metrics_gauge VALUES
    ('websvc_g0', map('job', 'a'), toDateTime64('%[1]s', 9), 7.0),
    ('target_info', map('job', 'a', 'k8s', 'x'), toDateTime64('%[1]s', 9), 1.0);
INSERT INTO otel_metrics_sum VALUES
    ('websvc_requests_total', map('job', 'b'), toDateTime64('%[1]s', 9), 3.0);
INSERT INTO otel_metrics_histogram VALUES
    ('websvc_latency', map('job', 'c'), toDateTime64('%[1]s', 9), 3, 1.5, [1, 2, 0], [0.1, 1]);
INSERT INTO otel_metrics_exponential_histogram VALUES
    ('websvc_exp', map('job', 'd'), toDateTime64('%[1]s', 9), 3, 1.5, 2, 0, 1, [1, 2], 0, []);
INSERT INTO otel_metrics_summary VALUES
    ('websvc_summary', map('job', 'e'), toDateTime64('%[1]s', 9), 3, 1.5);`, ts)
	srv, _ := newChDBServer(t, seed)

	q := `info({__name__=~"websvc_.+"}, {__name__=~".+_info", __name__!~"websvc_.+"})`
	resp, err := http.Get(fmt.Sprintf("%s/api/v1/query?query=%s&time=%d", srv.URL, url.QueryEscape(q), seedTime.Unix()))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	var parsed struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("unmarshal: %v\nbody=%s", err, body)
	}
	for _, s := range parsed.Data.Result {
		if s.Metric["__name__"] != "websvc_g0" {
			continue
		}
		if s.Metric["k8s"] != "x" || s.Value[1] != "7" {
			t.Fatalf("websvc_g0 = %v %v, want k8s=\"x\" added and value 7", s.Metric, s.Value[1])
		}
		return
	}
	t.Fatalf("websvc_g0 missing from the answer: %s", body)
}
