//go:build chdb

// chDB-backed pins for the numeric operand of a TraceQL aggregate read from
// every attribute carrier: the String-valued attribute map, the numeric
// materialized column (`http.status_code`, Nullable(Int32)) and the JSON
// attribute column. The spanset aggregates on /api/search, the
// `*_over_time` metrics and `histogram_over_time` on /api/metrics all read
// the same seeded spans, and every deployment must give the same answer.
//
// The expected answers are reference Tempo's for the seeded numbers as OTel
// int attributes, which the exporter writes into the attribute map as their
// decimal text. The JSON deployment holds the same text as JSON strings:
// that is the JSON value this read sees, and a JSON number reads as absent
// (#4588). A string-typed attribute whose text is a number is a different
// reference answer, which the String carriers cannot tell apart (#4595).
package tempo_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// carrierSpan is one seeded span; attrs are its span attributes as stored
// text, the only form both the Map and the JSON carriers share.
type carrierSpan struct {
	traceID, spanID, parentID, name, ts string
	attrs                               map[string]string
}

// carrierSpans seeds two traces in one 60s step. Trace c…01 carries
// http.status_code 200 / 503 / 404 (avg 369, sum 1107, max 503) and the
// histogram operands trace.index 5 and child.index 2 and 3. Trace c…02 never
// carries http.status_code, and its child.index values are the ones
// reference Tempo's histogram drops: not a number, a float, below 2, absent.
// Its trace.index 16 is an exact power of two.
var carrierSpans = []carrierSpan{
	{
		"c0000000000000000000000000000001", "3000000000000001", "", "root", "2026-05-01 11:00:00.000000001",
		map[string]string{"rpc.method": "Root", "http.status_code": "200", "trace.index": "5"},
	},
	{
		"c0000000000000000000000000000001", "3000000000000002", "3000000000000001", "child-a", "2026-05-01 11:00:00.000000002",
		map[string]string{"rpc.method": "ChildA", "http.status_code": "503", "child.index": "2"},
	},
	{
		"c0000000000000000000000000000001", "3000000000000003", "3000000000000001", "child-b", "2026-05-01 11:00:00.000000003",
		map[string]string{"rpc.method": "ChildB", "http.status_code": "404", "child.index": "3"},
	},
	{
		"c0000000000000000000000000000002", "3000000000000011", "", "edge-root", "2026-05-01 11:00:01",
		map[string]string{"trace.index": "16"},
	},
	{
		"c0000000000000000000000000000002", "3000000000000012", "3000000000000011", "edge-text", "2026-05-01 11:00:01.000000001",
		map[string]string{"child.index": "abc"},
	},
	{
		"c0000000000000000000000000000002", "3000000000000013", "3000000000000011", "edge-float", "2026-05-01 11:00:01.000000002",
		map[string]string{"child.index": "2.5"},
	},
	{
		"c0000000000000000000000000000002", "3000000000000014", "3000000000000011", "edge-one", "2026-05-01 11:00:01.000000003",
		map[string]string{"child.index": "1"},
	},
	{
		"c0000000000000000000000000000002", "3000000000000015", "3000000000000011", "edge-absent", "2026-05-01 11:00:01.000000004",
		map[string]string{},
	},
}

// carrierSeed renders carrierSpans as an INSERT into table, writing each
// attribute set through attrs (a Map literal or a JSON document).
func carrierSeed(table string, attrs func(map[string]string) string) string {
	rows := make([]string, 0, len(carrierSpans))
	for _, s := range carrierSpans {
		rows = append(rows, fmt.Sprintf(
			"('%s', '%s', '%s', '%s', 'Server', 1000, toDateTime64('%s', 9), 'Unset', %s, %s)",
			s.traceID, s.spanID, s.parentID, s.name, s.ts, attrs(s.attrs), attrs(map[string]string{"service.name": "gateway"}),
		))
	}
	return fmt.Sprintf("INSERT INTO %s (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES\n    %s;",
		table, strings.Join(rows, ",\n    "))
}

// mapLiteral renders attrs as a ClickHouse map(...) literal.
func mapLiteral(attrs map[string]string) string {
	args := make([]string, 0, 2*len(attrs))
	for _, k := range slices.Sorted(maps.Keys(attrs)) {
		args = append(args, fmt.Sprintf("'%s', '%s'", k, attrs[k]))
	}
	return "map(" + strings.Join(args, ", ") + ")"
}

// jsonLiteral renders attrs as a JSON document literal.
func jsonLiteral(attrs map[string]string) string {
	b, err := json.Marshal(attrs)
	if err != nil {
		panic(err)
	}
	return "'" + string(b) + "'"
}

// carrierJSONTable is the JSON-typed spans table of the JSON deployment.
const carrierJSONTable = "aggregate_input_carrier_json"

// carrierDeployments are the three ways the seeded attributes are stored:
// the attribute map alone, the map with the default materialized columns
// routed, and JSON-typed SpanAttributes and ResourceAttributes holding each
// value as a JSON string.
var carrierDeployments = map[string]func(t *testing.T) *httptest.Server{
	"map": func(t *testing.T) *httptest.Server {
		return newMaterializedServer(t, false, carrierSeed("otel_traces", mapLiteral))
	},
	"materialized": func(t *testing.T) *httptest.Server {
		return newMaterializedServer(t, true, carrierSeed("otel_traces", mapLiteral))
	},
	"json": func(t *testing.T) *httptest.Server {
		c := chclienttest.NewChDB(t)
		c.Seed(t, jsonAttrTracesDDL(carrierJSONTable, "JSON", "JSON"))
		c.Seed(t, carrierSeed(carrierJSONTable, jsonLiteral))
		s := schema.DefaultOTelTraces()
		s.SpansTable = carrierJSONTable
		h := tempo.New(c, s, "v-test", nil)
		h.Strategies = chsql.NewSchemaStrategiesCell(chsql.ResolvedSchemaStrategies{Traces: threadingJSONStrategies})
		return serve(t, h)
	},
}

// The metrics window: anchors 11:00 .. 11:02 at 60s, so every seeded span
// lands in the (11:00, 11:01] step.
const (
	carrierStartUnix = "1777633200" // 2026-05-01T11:00:00Z
	carrierEndUnix   = "1777633320" // +2m
	carrierStepMs    = 1777633260000
)

// carrierSeries runs a metrics range query and returns each series' samples
// keyed by its rendered label set; a non-200 answer fails the test.
func carrierSeries(t *testing.T, srv *httptest.Server, q string) map[string][]tempo.MetricsSample {
	t.Helper()
	body := getOK(t, metricsQueryRangeURL(srv.URL, q, map[string]string{
		"start": carrierStartUnix, "end": carrierEndUnix, "step": "60s",
	}))
	var out tempo.MetricsQueryRangeResponse
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	series := map[string][]tempo.MetricsSample{}
	for _, s := range out.Series {
		labels := make([]string, 0, len(s.Labels))
		for _, l := range s.Labels {
			labels = append(labels, l.Key+"="+l.Value)
		}
		series["{"+strings.Join(labels, ",")+"}"] = s.Samples
	}
	return series
}

// nonZeroSamples keeps the samples carrying a value, so a series reads the
// same whether a backend zero-fills its empty steps or omits them.
func nonZeroSamples(series map[string][]tempo.MetricsSample) map[string][]tempo.MetricsSample {
	out := map[string][]tempo.MetricsSample{}
	for k, samples := range series {
		for _, s := range samples {
			if s.Value != 0 {
				out[k] = append(out[k], s)
			}
		}
	}
	return out
}

// TestAggregateInputCarrier_MetricsOverTime_ChDB pins the `*_over_time`
// metrics over http.status_code: every span that carries a number counts,
// and a span without one is skipped (FloatizeAttribute answers TypeNil).
// An ungrouped series is named after its aggregation, as reference's
// UngroupedAggregator names it. quantile_over_time reads the same numbers
// through its power-of-two buckets and is labelled by its quantile.
func TestAggregateInputCarrier_MetricsOverTime_ChDB(t *testing.T) {
	at := func(v float64) []tempo.MetricsSample {
		return []tempo.MetricsSample{{TimestampMs: carrierStepMs, Value: v}}
	}
	cases := []struct {
		query string
		want  map[string][]tempo.MetricsSample
	}{
		{`{ } | avg_over_time(span.http.status_code)`, map[string][]tempo.MetricsSample{"{__name__=avg_over_time}": at(369)}},
		{`{ } | sum_over_time(span.http.status_code)`, map[string][]tempo.MetricsSample{"{__name__=sum_over_time}": at(1107)}},
		{`{ } | avg_over_time(span.http.status_code) by (span.rpc.method)`, map[string][]tempo.MetricsSample{
			"{span.rpc.method=Root}": at(200), "{span.rpc.method=ChildA}": at(503), "{span.rpc.method=ChildB}": at(404),
		}},
		{`{ } | max_over_time(.http.status_code)`, map[string][]tempo.MetricsSample{"{__name__=max_over_time}": at(503)}},
		// The status codes bucket as 256:1 and 512:2. Reference's
		// Log2Quantile reads p=.5 as ceil(.5*3) = 2 samples: the 256
		// bucket holds 1, so the quantile lands halfway (1 of the 512
		// bucket's 2) between log2(256) and log2(512), 2^8.5.
		{`{ } | quantile_over_time(span.http.status_code, .5)`, map[string][]tempo.MetricsSample{"{p=0.5}": at(math.Pow(2, 8.5))}},
	}
	for name, deploy := range carrierDeployments {
		t.Run(name, func(t *testing.T) {
			srv := deploy(t)
			for _, tc := range cases {
				t.Run(tc.query, func(t *testing.T) {
					if got := nonZeroSamples(carrierSeries(t, srv, tc.query)); fmt.Sprint(got) != fmt.Sprint(tc.want) {
						t.Errorf("series = %v, want %v", got, tc.want)
					}
				})
			}
		})
	}
}

// TestAggregateInputCarrier_HistogramOverTime_ChDB pins histogram_over_time
// over an attribute: reference Tempo's bucketizeAttribute counts a span whose
// value is an integer of at least 2 under the next power of two at or above
// it, and drops every other span — a value below 2, a float, a value that is
// not a number, an absent attribute. Each observed bucket is one dense
// series.
func TestAggregateInputCarrier_HistogramOverTime_ChDB(t *testing.T) {
	cases := []struct {
		query string
		want  map[string]float64
	}{
		{`{ } | histogram_over_time(span.child.index)`, map[string]float64{"{__bucket=2}": 1, "{__bucket=4}": 1}},
		{`{ } | histogram_over_time(span.trace.index)`, map[string]float64{"{__bucket=8}": 1, "{__bucket=16}": 1}},
		{`{ } | histogram_over_time(span.http.status_code)`, map[string]float64{"{__bucket=256}": 1, "{__bucket=512}": 2}},
		{`{ } | histogram_over_time(.http.status_code)`, map[string]float64{"{__bucket=256}": 1, "{__bucket=512}": 2}},
	}
	for name, deploy := range carrierDeployments {
		t.Run(name, func(t *testing.T) {
			srv := deploy(t)
			for _, tc := range cases {
				t.Run(tc.query, func(t *testing.T) {
					series := carrierSeries(t, srv, tc.query)
					got := map[string]float64{}
					for k, samples := range series {
						if len(samples) != 3 {
							t.Errorf("series %s has %d samples, want 3 (dense over the 11:00..11:02 grid): %v", k, len(samples), samples)
						}
						for _, s := range samples {
							got[k] += s.Value
						}
					}
					if fmt.Sprint(got) != fmt.Sprint(tc.want) {
						t.Errorf("span count per bucket = %v, want %v", got, tc.want)
					}
				})
			}
		})
	}
}

// TestAggregateInputCarrier_SpansetAggregate_ChDB pins the spanset
// aggregates on /api/search over http.status_code: trace c…01 qualifies,
// and trace c…02, none of whose spans carries the attribute, is dropped as
// reference drops a spanset its aggregate skipped every span of.
func TestAggregateInputCarrier_SpansetAggregate_ChDB(t *testing.T) {
	queries := []string{
		`{ } | max(span.http.status_code) > 1`,
		`{ } | avg(span.http.status_code) = 369`,
		`{ } | sum(.http.status_code) = 1107`,
		`{ } | min(span.http.status_code) < 201`,
	}
	for name, deploy := range carrierDeployments {
		t.Run(name, func(t *testing.T) {
			srv := deploy(t)
			for _, q := range queries {
				t.Run(q, func(t *testing.T) {
					body := getOK(t, srv.URL+"/api/search?"+url.Values{
						"q": {q}, "start": {carrierStartUnix}, "end": {carrierEndUnix}, "limit": {"20"},
					}.Encode())
					var sr tempo.SearchResponse
					if err := json.Unmarshal([]byte(body), &sr); err != nil {
						t.Fatalf("decode: %v\nbody: %s", err, body)
					}
					var ids []string
					for _, tr := range sr.Traces {
						ids = append(ids, tr.TraceID+"/"+tr.RootServiceName+"/"+tr.RootTraceName)
					}
					if want := []string{"c0000000000000000000000000000001/gateway/root"}; !slices.Equal(ids, want) {
						t.Errorf("traces = %v, want %v", ids, want)
					}
				})
			}
		})
	}
}

// TestAggregateInputCarrier_HTTPStatusFilter_ChDB pins the filter path over
// the same carriers, unscoped spelling included: the unscoped read is
// span-then-resource, and only the span side is a materialized column.
func TestAggregateInputCarrier_HTTPStatusFilter_ChDB(t *testing.T) {
	for name, deploy := range carrierDeployments {
		t.Run(name, func(t *testing.T) {
			srv := deploy(t)
			for _, q := range []string{`{ .http.status_code > 400 }`, `{ span.http.status_code > 400 }`} {
				t.Run(q, func(t *testing.T) {
					body := getOK(t, srv.URL+"/api/search?"+url.Values{
						"q": {q}, "start": {carrierStartUnix}, "end": {carrierEndUnix}, "limit": {"20"}, "spss": {"20"},
					}.Encode())
					var sr tempo.SearchResponse
					if err := json.Unmarshal([]byte(body), &sr); err != nil {
						t.Fatalf("decode: %v\nbody: %s", err, body)
					}
					var spans []string
					for _, tr := range sr.Traces {
						for _, ss := range tr.SpanSets {
							for _, sp := range ss.Spans {
								spans = append(spans, sp.SpanID)
							}
						}
					}
					slices.Sort(spans)
					if want := []string{"3000000000000002", "3000000000000003"}; !slices.Equal(spans, want) {
						t.Errorf("matched spans = %v, want %v", spans, want)
					}
				})
			}
		})
	}
}
