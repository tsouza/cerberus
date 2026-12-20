package tempo_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclient"
)

// compareRow builds one compare-SQL row as the engine's Sample decoder
// surfaces it — the internal __is_sel / __attr / __val / __is_total /
// __rank label scheme the Sample projection (wrapCompareForSample) emits.
func compareRow(isSel, attr, val, isTotal, rank string, ts time.Time, count float64) chclient.Sample {
	return chclient.Sample{
		Labels: map[string]string{
			"__is_sel":   isSel,
			"__attr":     attr,
			"__val":      val,
			"__is_total": isTotal,
			"__rank":     rank,
		},
		Timestamp: ts,
		Value:     count,
	}
}

// compareSeriesRows builds the rows of one compare() series: one per
// anchor, as the SQL returns them.
func compareSeriesRows(isSel, attr, val, isTotal, rank string, anchors []time.Time, counts ...float64) []chclient.Sample {
	rows := make([]chclient.Sample, len(anchors))
	for i, a := range anchors {
		rows[i] = compareRow(isSel, attr, val, isTotal, rank, a, counts[i])
	}
	return rows
}

// TestMetricsQueryRange_CompareDrilldownVerbatim — consumer-grade: the
// exact query Grafana Traces Drilldown's Comparison tab issues returns
// 200 with the __meta_type-labelled series shape Grafana renders.
// (Crawl signature traceql-metrics-compare-unsupported-422 pinned the
// prior 422.)
func TestMetricsQueryRange_CompareDrilldownVerbatim(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	anchors := []time.Time{t0, t0.Add(time.Minute), t0.Add(2 * time.Minute), t0.Add(3 * time.Minute)}
	var rows []chclient.Sample
	// Listed totals first and selection first, so the handler's own
	// series order is what the assertions below read.
	rows = append(rows, compareSeriesRows("1", "resource.service.name", "nil", "1", "0", anchors, 0, 1, 0, 0)...)
	rows = append(rows, compareSeriesRows("0", "resource.service.name", "nil", "1", "0", anchors, 0, 3, 0, 0)...)
	rows = append(rows, compareSeriesRows("1", "resource.service.name", "shop", "0", "1", anchors, 0, 1, 0, 0)...)
	rows = append(rows, compareSeriesRows("0", "resource.service.name", "shop", "0", "1", anchors, 0, 3, 0, 0)...)
	q := &stubQuerier{samples: rows}
	srv := newServer(q, "v1.0.0-test")
	t.Cleanup(srv.Close)

	u := metricsQueryRangeURL(srv.URL,
		"{nestedSetParent<0 && true} | compare({status = error}, 10)",
		map[string]string{
			"start": fixtureStartUnix,
			"end":   fixtureEndUnix,
			"step":  "60s",
		})

	resp, err := http.Get(u)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, readBody(t, resp))
	}

	var body tempo.MetricsQueryRangeResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// 2 value series + 2 totals series.
	if len(body.Series) != 4 {
		t.Fatalf("series count = %d, want 4: %+v", len(body.Series), body.Series)
	}
	var metas []string
	for _, s := range body.Series {
		if len(s.Labels) != 2 || s.Labels[0].Key != "__meta_type" {
			t.Fatalf("every compare() series must be {__meta_type, <attr>}; got %+v", s.Labels)
		}
		metas = append(metas, s.Labels[0].Value)
		if len(s.Samples) != len(anchors) {
			t.Errorf("series %+v has %d samples, want %d", s.Labels, len(s.Samples), len(anchors))
		}
		for i, sm := range s.Samples {
			if sm.TimestampMs != anchors[i].UnixMilli() {
				t.Errorf("series %+v sample[%d] at %d, want %d (ascending anchors)", s.Labels, i, sm.TimestampMs, anchors[i].UnixMilli())
			}
		}
		if s.Exemplars == nil {
			t.Errorf("series %+v: exemplars must be [], not null", s.Labels)
		}
	}
	want := []string{"baseline", "selection", "baseline_total", "selection_total"}
	if strings.Join(metas, ",") != strings.Join(want, ",") {
		t.Errorf("__meta_type order = %v, want %v (value series by cohort, then totals)", metas, want)
	}
}

// TestMetricsQueryInstant_Compare — the instant endpoint collapses each
// compare() series to a single value (translateQueryRangeToInstant).
func TestMetricsQueryInstant_Compare(t *testing.T) {
	t.Parallel()

	// Instant evaluation anchors at `end`.
	end := time.Unix(1778580180, 0).UTC()
	q := &stubQuerier{samples: []chclient.Sample{
		compareRow("0", "status", "ok", "0", "1", end, 5),
		compareRow("1", "status", "error", "0", "1", end, 2),
		compareRow("0", "status", "nil", "1", "0", end, 5),
		compareRow("1", "status", "nil", "1", "0", end, 2),
	}}
	srv := newServer(q, "v1.0.0-test")
	t.Cleanup(srv.Close)

	vals := url.Values{}
	vals.Set("q", `{} | compare({status = error})`)
	vals.Set("start", fixtureStartUnix)
	vals.Set("end", fixtureEndUnix)
	u := srv.URL + "/api/metrics/query?" + vals.Encode()

	resp, err := http.Get(u)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, readBody(t, resp))
	}

	var body tempo.MetricsQueryInstantResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Series) != 4 {
		t.Fatalf("series count = %d, want 4: %+v", len(body.Series), body.Series)
	}
	byMeta := map[string]float64{}
	for _, s := range body.Series {
		if len(s.Labels) == 0 || s.Labels[0].Key != "__meta_type" {
			t.Fatalf("instant compare() series must lead with __meta_type; got %+v", s.Labels)
		}
		byMeta[s.Labels[0].Value] = s.Value
	}
	if byMeta["baseline"] != 5 || byMeta["selection"] != 2 {
		t.Errorf("instant values = %v, want baseline=5 selection=2", byMeta)
	}
	if byMeta["baseline_total"] != 5 || byMeta["selection_total"] != 2 {
		t.Errorf("instant totals = %v, want baseline_total=5 selection_total=2", byMeta)
	}
}
