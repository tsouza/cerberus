//go:build chdb || integration

package prom_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/api/prom"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// oracleAnswerServer mounts h on a test server.
func oracleAnswerServer(t *testing.T, h *prom.Handler) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	h.Mount(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// oracleAnswerSample is one sample of an answer: a series, a timestamp and a
// value, comparable across the handler's wire answer and the reference
// engine's.
type oracleAnswerSample struct {
	labels  map[string]string
	tMillis int64
	value   float64
}

func (s oracleAnswerSample) String() string {
	return fmt.Sprintf("%s @%d = %s", labels.FromMap(s.labels).String(), s.tMillis, strconv.FormatFloat(s.value, 'g', -1, 64))
}

// handlerAnswer asks the handler for query — /api/v1/query at end when step
// is zero, /api/v1/query_range over [start, end] otherwise — and returns its
// samples in the order the response lists them.
func handlerAnswer(t *testing.T, server *httptest.Server, query string, start, end time.Time, step time.Duration) []oracleAnswerSample {
	t.Helper()
	params := url.Values{"query": {query}}
	endpoint := "/api/v1/query"
	if step == 0 {
		params.Set("time", strconv.FormatFloat(float64(end.UnixMilli())/millisPerSecondF, 'f', -1, 64))
	} else {
		endpoint = "/api/v1/query_range"
		params.Set("start", strconv.FormatFloat(float64(start.UnixMilli())/millisPerSecondF, 'f', -1, 64))
		params.Set("end", strconv.FormatFloat(float64(end.UnixMilli())/millisPerSecondF, 'f', -1, 64))
		params.Set("step", strconv.FormatFloat(step.Seconds(), 'f', -1, 64))
	}
	resp, err := http.Get(server.URL + endpoint + "?" + params.Encode()) //nolint:noctx // test-local server
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d: %s", query, resp.StatusCode, body)
	}
	var parsed struct {
		Data struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
				Values [][]any           `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatal(err)
	}
	var out []oracleAnswerSample
	for _, series := range parsed.Data.Result {
		points := series.Values
		if step == 0 {
			points = [][]any{series.Value}
		}
		for _, point := range points {
			out = append(out, oracleAnswerPoint(t, query, series.Metric, point))
		}
	}
	return out
}

// millisPerSecondF converts between the wire's float seconds and Unix
// milliseconds.
const millisPerSecondF = 1000.0

func oracleAnswerPoint(t *testing.T, query string, metric map[string]string, point []any) oracleAnswerSample {
	t.Helper()
	const pointArity = 2
	if len(point) != pointArity {
		t.Fatalf("%s: malformed point %v", query, point)
	}
	stamp, ok := point[0].(float64)
	if !ok {
		t.Fatalf("%s: point timestamp %v is not a number", query, point[0])
	}
	raw, ok := point[1].(string)
	if !ok {
		t.Fatalf("%s: point value %v is not a string", query, point[1])
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		t.Fatal(err)
	}
	return oracleAnswerSample{labels: metric, tMillis: int64(stamp*millisPerSecondF + 0.5), value: v}
}

// referenceAnswer evaluates query over series on the Prometheus engine, in
// the engine's own order.
func referenceAnswer(t *testing.T, series []oracle.Series, query string, start, end time.Time, step time.Duration) []oracleAnswerSample {
	t.Helper()
	results, err := oracle.EvaluateInEngineOrder(t, series, oracle.Query{Expr: query, Start: start, End: end, Step: step})
	if err != nil {
		t.Fatalf("%s: reference engine: %v", query, err)
	}
	out := make([]oracleAnswerSample, 0, len(results))
	for _, r := range results {
		out = append(out, oracleAnswerSample{labels: r.Labels, tMillis: r.TMillis, value: r.Value})
	}
	return out
}

// assertSameAnswer fails unless got and want hold the same samples, each
// value equal within the parity oracle's comparison. inOrder additionally
// requires the same order, for an answer whose order is part of it.
func assertSameAnswer(t *testing.T, query string, got, want []oracleAnswerSample, inOrder bool) {
	t.Helper()
	if !inOrder {
		got, want = sortedAnswer(got), sortedAnswer(want)
	}
	same := len(got) == len(want)
	for i := 0; same && i < len(got); i++ {
		same = labels.Equal(labels.FromMap(got[i].labels), labels.FromMap(want[i].labels)) &&
			got[i].tMillis == want[i].tMillis && oracle.EqualValues(got[i].value, want[i].value)
	}
	if !same {
		t.Fatalf("%s answered\n%s\nPrometheus answers\n%s", query, renderAnswer(got), renderAnswer(want))
	}
}

func sortedAnswer(a []oracleAnswerSample) []oracleAnswerSample {
	out := slices.Clone(a)
	slices.SortFunc(out, func(x, y oracleAnswerSample) int {
		if c := labels.Compare(labels.FromMap(x.labels), labels.FromMap(y.labels)); c != 0 {
			return c
		}
		return cmp.Compare(x.tMillis, y.tMillis)
	})
	return out
}

func renderAnswer(a []oracleAnswerSample) string {
	lines := make([]string, 0, len(a))
	for _, s := range a {
		lines = append(lines, "  "+s.String())
	}
	return strings.Join(lines, "\n")
}
