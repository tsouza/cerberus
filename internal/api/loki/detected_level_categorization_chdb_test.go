//go:build chdb

package loki_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
)

// Exercise the projection and HTTP encoding together. Grafana uses the category
// of detected_level to choose the filter for a log line permalink (#4909).
func TestCategorizedDetectedLevel(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, lokiDrainLogsDDL+`
INSERT INTO otel_logs (Timestamp, Body, SeverityText, ResourceAttributes, LogAttributes) VALUES
    (toDateTime64('2026-05-14 12:00:01',9), 'first', '', map('job','api'), map('id','a')),
    (toDateTime64('2026-05-14 12:00:02',9), 'INFO', 'INFO', map('job','api'), map('id','b')),
    (toDateTime64('2026-05-14 12:00:03',9), 'indexed', 'INFO', map('job','other','detected_level','custom'), map()),
    (toDateTime64('2026-05-14 12:00:04',9), 'explicit', 'INFO', map('job','attr'), map('detected_level','WARNING')),
    (toDateTime64('2026-05-14 12:00:05',9), '{"detected_level":"crit"}', 'ERROR', map('job','json'), map());
`)
	mux := http.NewServeMux()
	loki.New(c, schema.DefaultOTelLogs(), nil).Mount(mux)
	query := func(t *testing.T, mux http.Handler, path, expr string, categorize bool) []loki.Stream {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/loki/api/v1/"+path+"&query="+url.QueryEscape(expr), nil)
		if categorize {
			req.Header.Set("X-Loki-Response-Encoding-Flags", "categorize-labels")
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var response struct {
			Data struct {
				Result []loki.Stream `json:"result"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("status %d, decode %v: %s", rec.Code, err, rec.Body)
		}
		return response.Data.Result
	}
	const (
		instant  = "query?time=1778760060"
		window   = "query_range?start=1778759940&end=1778760060"
		selector = `{job="api"}`
	)
	for _, path := range []string{instant, window} {
		t.Run(path, func(t *testing.T) {
			got := query(t, mux, path, selector, true)
			if len(got) != 1 || len(got[0].Values) != 2 || len(got[0].Stream) != 1 || got[0].Stream["job"] != "api" {
				t.Fatalf("want one indexed stream with two entries, got %+v", got)
			}
			for i, level := range []string{"unknown", "info"} {
				v := got[0].Values[i]
				if !v.Categorize || v.Metadata["detected_level"] != level || v.Metadata["id"] != []string{"a", "b"}[i] {
					t.Errorf("entry %d: %+v", i, v)
				}
			}
		})
	}
	t.Run("without LogAttributes", func(t *testing.T) {
		logs := schema.DefaultOTelLogs()
		logs.AttributesColumn = ""
		other := http.NewServeMux()
		loki.New(c, logs, nil).Mount(other)
		got := query(t, other, window, selector, true)
		if len(got) != 1 || len(got[0].Values) != 2 || got[0].Values[0].Metadata["detected_level"] != "unknown" || got[0].Values[1].Metadata["detected_level"] != "info" {
			t.Fatalf("unexpected metadata: %+v", got)
		}
	})
	t.Run("plain", func(t *testing.T) {
		got := query(t, mux, window, selector, false)
		if len(got) != 2 {
			t.Fatalf("got %+v", got)
		}
		for _, s := range got {
			if s.Stream["detected_level"] == "" || len(s.Values) != 1 || s.Values[0].Categorize {
				t.Errorf("plain stream %+v", s)
			}
		}
	})
	for _, tc := range []struct{ name, expr, key, value, level string }{
		{"normalized", `{job="attr"}`, "job", "attr", "warn"},
		{"drilldown", selector + ` | detected_level="unknown" | json | logfmt | drop __error__, __error_details__`, "job", "api", "unknown"},
		{"drop explicit", `{job="attr"} | drop detected_level`, "job", "attr", ""},
		{"overwrite", `{job="attr"} | label_format detected_level="custom"`, "detected_level", "custom", ""},
		{"keep level", `{job="attr"} | keep job, detected_level`, "job", "attr", "warn"},
		{"filter", selector + ` | detected_level="info"`, "job", "api", "info"},
		{"drop", selector + ` | detected_level="info" | drop detected_level`, "job", "api", ""},
		{"keep", selector + ` | detected_level="info" | keep job`, "job", "api", ""},
		{"rename", selector + ` | detected_level="info" | label_format severity=detected_level`, "severity", "info", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := query(t, mux, window, tc.expr, true)
			if len(got) != 1 || len(got[0].Values) != 1 || got[0].Stream[tc.key] != tc.value || got[0].Values[0].Metadata["detected_level"] != tc.level {
				t.Fatalf("%s: %+v", tc.expr, got)
			}
			if _, ok := got[0].Stream["detected_level"]; ok && tc.key != "detected_level" {
				t.Errorf("unexpected indexed level in %+v", got)
			}
		})
	}
	// A row whose labels already carry a detected_level, an indexed one or
	// one a parser extracted, keeps that label and still returns the
	// synthesized level in its metadata, as reference Loki's distributor
	// stamps it whatever the stream carries. Loki renames the colliding
	// key `detected_level_extracted` (#4918), so the metadata key name is
	// left out of the assertion.
	for _, tc := range []struct{ name, expr, labelled, level string }{
		{"indexed collision", `{job="other"}`, "custom", "info"},
		{"parsed collision", `{job="json"} | json`, "crit", "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := query(t, mux, window, tc.expr, true)
			if len(got) != 1 || len(got[0].Values) != 1 || got[0].Stream["detected_level"] != tc.labelled {
				t.Fatalf("%s: want one stream keeping detected_level=%q, got %+v", tc.expr, tc.labelled, got)
			}
			if !slices.Contains(slices.Collect(maps.Values(got[0].Values[0].Metadata)), tc.level) {
				t.Errorf("%s: metadata %v lacks the synthesized level %q", tc.expr, got[0].Values[0].Metadata, tc.level)
			}
		})
	}
}
