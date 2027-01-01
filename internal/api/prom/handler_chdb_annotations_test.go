//go:build chdb

package prom_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/promql"
)

// newAnnotationServer is [newTrimServer] with the classic histogram table
// too, which histogram_quantile reads.
func newAnnotationServer(t *testing.T) *httptest.Server {
	t.Helper()
	client := chclienttest.NewChDB(t)
	client.Seed(t, trimSeed()+classicHistogramTableDDL)
	handler := prom.New(client, schema.DefaultOTelMetrics(), nil)
	mux := http.NewServeMux()
	handler.Mount(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

const classicHistogramTableDDL = `
CREATE TABLE otel_metrics_histogram (
 MetricName String, Attributes Map(String,String),
 ResourceAttributes Map(String,String) DEFAULT map(), ServiceName String DEFAULT '',
 TimeUnix DateTime64(9), Count UInt64, Sum Float64, BucketCounts Array(UInt64), ExplicitBounds Array(Float64)
) ENGINE=MergeTree ORDER BY (MetricName,Attributes,TimeUnix);
`

// wireAnnotationLists reads a response body's warnings and infos.
func wireAnnotationLists(t *testing.T, body string) (warnings, infos []string) {
	t.Helper()
	var parsed struct {
		Status   string   `json:"status"`
		Warnings []string `json:"warnings"`
		Infos    []string `json:"infos"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Status != "success" {
		t.Fatalf("not a success body: %s", body)
	}
	return parsed.Warnings, parsed.Infos
}

// assertAnnotationParity answers query over the trim seed on both
// cerberus and the reference, and requires the same warnings and infos —
// text and position — and that at least one side raised one exactly when
// raised is true.
func assertAnnotationParity(t *testing.T, query string, step time.Duration, raised bool) {
	t.Helper()
	srv := newAnnotationServer(t)
	_, want, err := oracle.EvaluateAnnotated(t, trimOracleSeries(), trimOracleQuery(query, step))
	if err != nil {
		t.Fatalf("reference: %v", err)
	}
	status, body := trimGet(t, srv, query, step)
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	warnings, infos := wireAnnotationLists(t, body)
	if !slices.Equal(warnings, want.Warnings) || !slices.Equal(infos, want.Infos) {
		t.Fatalf("wire warnings=%q infos=%q, reference warnings=%q infos=%q", warnings, infos, want.Warnings, want.Infos)
	}
	if got := len(want.Warnings)+len(want.Infos) > 0; got != raised {
		t.Fatalf("reference raised annotations=%v, the case expects %v: warnings=%q infos=%q", got, raised, want.Warnings, want.Infos)
	}
}

// TestParameterAnnotationsMatchReference_ChDB pins the warnings reference
// Prometheus raises from a query's parameters and shape alone — a
// quantile outside [0, 1] (histogram_quantile, histogram_quantiles, the
// quantile aggregation), a limit_ratio ratio outside [-1, 1], and a sort
// function evaluated over more than one instant — with their text and
// position, and their absence where the reference raises none: a ratio of
// 0, a sort over one instant, a step-invariant sort in a range query, a
// subquery of one instant.
func TestParameterAnnotationsMatchReference_ChDB(t *testing.T) {
	for _, tc := range []struct {
		query  string
		step   time.Duration
		raised bool
	}{
		{`histogram_quantile(1.01, foo)`, 0, true},
		{`histogram_quantile(1.01, foo)`, trimRangeStep, true},
		{`histogram_quantile(-0.5, trim_exp_hist)`, 0, true},
		{`histogram_quantile(NaN, foo)`, 0, true},
		{`histogram_quantile((1.5), foo)`, 0, true},
		{`histogram_quantile(0.5 + 1, foo)`, 0, true},
		{`histogram_quantile(0.5, foo)`, 0, false},
		{`histogram_quantile(1.01, foo) + histogram_quantile(1.01, foo)`, 0, true},
		{`histogram_quantile(1.01, foo) or histogram_quantile(2, foo)`, trimRangeStep, true},
		{`histogram_quantiles(foo, "q", 0.5, 1.5, -2)`, 0, true},
		{`quantile(1.5, trim_float)`, 0, true},
		{`quantile(-1, foo)`, trimRangeStep, true},
		{`quantile(NaN, trim_float)`, 0, true},
		{`quantile(Inf, trim_float)`, 0, true},
		{`count_values("v", quantile(2, trim_float))`, 0, true},
		{`limit_ratio(1.5, foo)`, 0, true},
		{`limit_ratio(-1.5, trim_float)`, trimRangeStep, true},
		{`limit_ratio(2, trim_float) + limit_ratio(-3, trim_float)`, 0, true},
		{`limit_ratio(0, trim_float)`, 0, false},
		{`limit_ratio(0.5, trim_float)`, 0, false},
		{`sort(foo)`, trimRangeStep, true},
		{`sort(foo)`, 0, false},
		{`sort_desc(trim_float)`, trimRangeStep, true},
		{`sort_by_label(trim_float, "series")`, trimRangeStep, true},
		{`sort_by_label_desc(trim_float, "series")`, trimRangeStep, true},
		{`sort(sort(trim_float))`, trimRangeStep, true},
		{`topk(2, sort(trim_float))`, trimRangeStep, true},
		{`vector(0) and on() sort(trim_float)`, trimRangeStep, true},
		{`sort(vector(1))`, trimRangeStep, false},
		{`sort(trim_float @ 100)`, trimRangeStep, false},
		{`sort(trim_float)[5m:1m]`, 0, true},
		{`max_over_time(sort(trim_float)[1m:1m])`, 0, true},
		{`max_over_time(sort(trim_float)[1m:1m])`, trimRangeStep, true},
	} {
		t.Run(fmt.Sprintf("%s/step=%s", tc.query, tc.step), func(t *testing.T) {
			assertAnnotationParity(t, tc.query, tc.step, tc.raised)
		})
	}
}

// TestIssueAnnotationRequests_ChDB pins the three requests the reference
// answers with an annotation, by their exact wire text.
func TestIssueAnnotationRequests_ChDB(t *testing.T) {
	srv := newAnnotationServer(t)
	for _, tc := range []struct {
		query    string
		step     time.Duration
		warnings []string
	}{
		{`histogram_quantile(1.01, foo)`, 0, []string{"PromQL warning: quantile value should be between 0 and 1, got 1.01 (1:20)"}},
		{`sort(foo)`, trimRangeStep, []string{"PromQL warning: sort is ineffective for range queries since results are always ordered by labels (1:1)"}},
		{`limit_ratio(1.5, foo)`, 0, []string{"PromQL warning: ratio value should be between -1 and 1, got 1.5, capping to 1 (1:13)"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			status, body := trimGet(t, srv, tc.query, tc.step)
			if status != http.StatusOK {
				t.Fatalf("status=%d body=%s", status, body)
			}
			warnings, infos := wireAnnotationLists(t, body)
			if !slices.Equal(warnings, tc.warnings) || len(infos) != 0 {
				t.Fatalf("warnings=%q infos=%q, want warnings=%q", warnings, infos, tc.warnings)
			}
		})
	}
}

// TestTrimInfosMatchReference_ChDB pins the incompatible-sample-types info
// reference Prometheus attaches when a trim operator drops a pair of
// samples — float/float, float/histogram and histogram/histogram, against
// a scalar or matched across two vectors, at the root and nested — with
// its text and position, and its absence where no dropped pair is met: a
// histogram trimmed by a float, an operand with no sample in the window,
// two vectors whose samples do not match.
func TestTrimInfosMatchReference_ChDB(t *testing.T) {
	for _, tc := range []struct {
		query  string
		raised bool
	}{
		{`trim_float </ 3`, true},
		{`3 </ trim_float`, true},
		{`vector(1) </ 1`, true},
		{`trim_float >/ trim_float`, true},
		{`trim_float </ on(series) trim_float`, true},
		{`label_replace(trim_float, "__name__", "foo", "", "") </ trim_float`, true},
		{`trim_exp_hist </ trim_exp_hist`, true},
		{`3 >/ trim_exp_hist`, true},
		{`trim_float >/ trim_exp_hist`, true},
		{`(trim_exp_hist or trim_other) </ 3`, true},
		{`trim_other </ (trim_exp_hist or trim_other)`, true},
		{`(trim_float </ 3) or (3 >/ trim_exp_hist)`, true},
		{`sum(trim_exp_hist </ trim_exp_hist)`, true},
		{`count(trim_float </ 3) or vector(0)`, true},
		{`(trim_float </ 3) or (trim_float </ 4)`, true},
		{`trim_float </ trim_point`, false},
		{`(trim_exp_hist or trim_other) </ trim_float`, false},
		{`trim_exp_hist </ 3`, false},
		{`trim_exp_hist </ trim_float`, false},
		{`trim_float @ 100 </ 3`, false},
		{`nosuch </ 3`, false},
		{`trim_float </ nosuch`, false},
	} {
		for _, step := range []time.Duration{0, trimRangeStep} {
			t.Run(fmt.Sprintf("%s/step=%s", tc.query, step), func(t *testing.T) {
				assertAnnotationParity(t, tc.query, step, tc.raised)
			})
		}
	}
}

// TestTrimInfosOverMixedOperands_ChDB covers a trim whose operand holds
// both sample kinds at one step. The reference keeps one info per step,
// that of the last dropped pair it iterated, in an order that varies from
// run to run; the answer reports each pairing the step met. So the wire
// holds exactly the pairings the data meets, and the reference's info is
// one of them.
func TestTrimInfosOverMixedOperands_ChDB(t *testing.T) {
	info := func(pairing string) string {
		return "PromQL info: incompatible sample types encountered for binary operator \"</\": " + pairing + " (1:1)"
	}
	for _, tc := range []struct {
		query string
		infos []string
	}{
		{`3 </ (trim_exp_hist or trim_other)`, []string{info("float </ float"), info("float </ histogram")}},
		{`(trim_exp_hist or trim_other) </ (trim_exp_hist or trim_other)`, []string{info("float </ float"), info("histogram </ histogram")}},
	} {
		for _, step := range []time.Duration{0, trimRangeStep} {
			t.Run(fmt.Sprintf("%s/step=%s", tc.query, step), func(t *testing.T) {
				srv := newAnnotationServer(t)
				_, want, err := oracle.EvaluateAnnotated(t, trimOracleSeries(), trimOracleQuery(tc.query, step))
				if err != nil {
					t.Fatalf("reference: %v", err)
				}
				status, body := trimGet(t, srv, tc.query, step)
				if status != http.StatusOK {
					t.Fatalf("status=%d body=%s", status, body)
				}
				warnings, infos := wireAnnotationLists(t, body)
				if len(warnings) != 0 || !slices.Equal(infos, tc.infos) {
					t.Fatalf("wire warnings=%q infos=%q, want infos=%q", warnings, infos, tc.infos)
				}
				if len(want.Warnings) != 0 || len(want.Infos) == 0 {
					t.Fatalf("reference warnings=%q infos=%q, want an info", want.Warnings, want.Infos)
				}
				for _, ref := range want.Infos {
					if !slices.Contains(tc.infos, ref) {
						t.Fatalf("reference info %q is not a pairing the data meets: %q", ref, tc.infos)
					}
				}
			})
		}
	}
}
