// Package promqlanswer compares the Prometheus HTTP answers cerberus gives
// with the Prometheus engine's answer over the same samples, and holds the
// series and queries the PromQL handler pins read.
package promqlanswer

import (
	"cmp"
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

	"github.com/prometheus/prometheus/model/labels"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// Serve starts a test server whose mux mount populates.
func Serve(t *testing.T, mount func(*http.ServeMux)) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mount(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// Sample is one sample of an answer: a series, a timestamp and a
// value — a float, or a native histogram's count and sum — comparable
// across the handler's wire answer and the reference engine's.
type Sample struct {
	labels  map[string]string
	tMillis int64
	value   float64
	// histogram is the native histogram's count and sum, nil for a float
	// sample.
	histogram *histogramDigest
}

// histogramDigest is the count and sum of a native histogram sample: what
// tells the histogram samples of an order pin apart.
type histogramDigest struct {
	count, sum float64
}

func (s Sample) String() string {
	value := strconv.FormatFloat(s.value, 'g', -1, 64)
	if h := s.histogram; h != nil {
		value = fmt.Sprintf("histogram{count=%s, sum=%s}", strconv.FormatFloat(h.count, 'g', -1, 64), strconv.FormatFloat(h.sum, 'g', -1, 64))
	}
	return fmt.Sprintf("%s @%d = %s", labels.FromMap(s.labels).String(), s.tMillis, value)
}

// sameValue reports whether a and b carry the same value: equal floats
// within the parity oracle's comparison, or histograms of equal count and
// sum.
func sameValue(a, b Sample) bool {
	if (a.histogram == nil) != (b.histogram == nil) {
		return false
	}
	if a.histogram != nil {
		return oracle.EqualValues(a.histogram.count, b.histogram.count) && oracle.EqualValues(a.histogram.sum, b.histogram.sum)
	}
	return oracle.EqualValues(a.value, b.value)
}

// HandlerAnswer asks the handler for query — /api/v1/query at end when step
// is zero, /api/v1/query_range over [start, end] otherwise — and returns its
// samples in the order the response lists them.
func HandlerAnswer(t *testing.T, server *httptest.Server, query string, start, end time.Time, step time.Duration) []Sample {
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
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d: %s", query, resp.StatusCode, body)
	}
	var parsed struct {
		Data struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric     map[string]string `json:"metric"`
				Value      []any             `json:"value"`
				Histogram  []any             `json:"histogram"`
				Values     [][]any           `json:"values"`
				Histograms [][]any           `json:"histograms"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatal(err)
	}
	var out []Sample
	for _, series := range parsed.Data.Result {
		// A matrix series lists its float points, then its histogram
		// points, as the reference engine's Matrix holds them.
		points := append(slices.Clone(series.Values), series.Histograms...)
		if parsed.Data.ResultType == "vector" {
			points = [][]any{series.Value}
			if series.Histogram != nil {
				points = [][]any{series.Histogram}
			}
		}
		for _, point := range points {
			out = append(out, answerPoint(t, query, series.Metric, point))
		}
	}
	return out
}

// millisPerSecondF converts between the wire's float seconds and Unix
// milliseconds.
const millisPerSecondF = 1000.0

func answerPoint(t *testing.T, query string, metric map[string]string, point []any) Sample {
	t.Helper()
	const pointArity = 2
	if len(point) != pointArity {
		t.Fatalf("%s: malformed point %v", query, point)
	}
	stamp, ok := point[0].(float64)
	if !ok {
		t.Fatalf("%s: point timestamp %v is not a number", query, point[0])
	}
	out := Sample{labels: metric, tMillis: int64(stamp*millisPerSecondF + 0.5)}
	if h, ok := point[1].(map[string]any); ok {
		out.histogram = &histogramDigest{count: wireFloat(t, query, h["count"]), sum: wireFloat(t, query, h["sum"])}
		return out
	}
	out.value = wireFloat(t, query, point[1])
	return out
}

// wireFloat reads a wire value: a float rendered as a JSON string.
func wireFloat(t *testing.T, query string, raw any) float64 {
	t.Helper()
	text, ok := raw.(string)
	if !ok {
		t.Fatalf("%s: value %v is not a string", query, raw)
	}
	v, err := strconv.ParseFloat(text, 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// ReferenceAnswer evaluates query over series on the Prometheus engine, in
// the engine's own order.
func ReferenceAnswer(t *testing.T, series []oracle.Series, query string, start, end time.Time, step time.Duration) []Sample {
	t.Helper()
	results, err := oracle.EvaluateInEngineOrder(t, series, oracle.Query{Expr: query, Start: start, End: end, Step: step})
	if err != nil {
		t.Fatalf("%s: reference engine: %v", query, err)
	}
	out := make([]Sample, 0, len(results))
	for _, r := range results {
		sample := Sample{labels: r.Labels, tMillis: r.TMillis, value: r.Value}
		if h := r.Histogram; h != nil {
			sample.histogram = &histogramDigest{count: h.Count, sum: h.Sum}
		}
		out = append(out, sample)
	}
	return out
}

// AssertSameAnswer fails unless got and want hold the same samples, each
// value equal within the parity oracle's comparison. inOrder additionally
// requires the same order, for an answer whose order is part of it.
func AssertSameAnswer(t *testing.T, query string, got, want []Sample, inOrder bool) {
	t.Helper()
	if !inOrder {
		got, want = sortedAnswer(got), sortedAnswer(want)
	}
	same := len(got) == len(want)
	for i := 0; same && i < len(got); i++ {
		same = labels.Equal(labels.FromMap(got[i].labels), labels.FromMap(want[i].labels)) &&
			got[i].tMillis == want[i].tMillis && sameValue(got[i], want[i])
	}
	if !same {
		t.Fatalf("%s answered\n%s\nPrometheus answers\n%s", query, Render(got), Render(want))
	}
}

func sortedAnswer(a []Sample) []Sample {
	out := slices.Clone(a)
	slices.SortFunc(out, func(x, y Sample) int {
		if c := labels.Compare(labels.FromMap(x.labels), labels.FromMap(y.labels)); c != 0 {
			return c
		}
		return cmp.Compare(x.tMillis, y.tMillis)
	})
	return out
}

func Render(a []Sample) string {
	lines := make([]string, 0, len(a))
	for _, s := range a {
		lines = append(lines, "  "+s.String())
	}
	return strings.Join(lines, "\n")
}
