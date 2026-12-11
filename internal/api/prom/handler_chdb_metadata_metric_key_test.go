//go:build chdb

// chDB round-trips of the `metric` parameter of /api/v1/metadata, which
// names a key of the endpoint's unfiltered answer: it answers the entry
// that answer holds under the key, and nothing for a name it holds no
// entry under — a stored spelling the endpoint keys by another spelling
// included, as Prometheus answers `metric=<name>` with the family it keys
// `<name>` and nothing for a name it does not hold.

package prom_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// spellingMetadataKeys is every key /api/v1/metadata answers over
// spellingSeed, sorted: a gauge or sum family under the wire spelling of
// its stored name, a classic-histogram family under the spelling of its
// companions less the suffix.
var spellingMetadataKeys = []string{
	"q.w.e.r.t.y.u",
	"spell-dash",
	"spell-dash.dotted",
	"spell-lat",
	"spell_dotted_gauge",
	"spell_hist_seconds",
	"spell_lat_count",
	"spell_plain",
	"spell�_invalid",
	"spell�_seconds",
	"spéll_utf8",
	"straddle_seconds",
	"straddle_seconds_count",
}

// spellingUnkeyedStored is every metric name spellingSeed stores that
// /api/v1/metadata keys by another spelling, sorted.
var spellingUnkeyedStored = []string{
	"spell.dotted.gauge",
	"spell.hist.seconds",
	"spell\xFF_invalid",
	"spell\xFF_seconds",
}

// metadataEntries issues one /api/v1/metadata request and decodes its data,
// failing on a non-200 status.
func metadataEntries(t *testing.T, srvURL string, params url.Values) map[string][]prom.MetricMetaEntry {
	t.Helper()
	resp, err := http.Get(srvURL + "/api/v1/metadata?" + params.Encode())
	if err != nil {
		t.Fatalf("GET /api/v1/metadata?%s: %v", params.Encode(), err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/metadata?%s: status=%d body=%s", params.Encode(), resp.StatusCode, body)
	}
	var parsed metadataResponse
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	var data map[string][]prom.MetricMetaEntry
	if err := json.Unmarshal(parsed.Data, &data); err != nil {
		t.Fatalf("decode data %s: %v", parsed.Data, err)
	}
	return data
}

// storedMetricNames returns the distinct metric names stored in the gauge,
// sum and classic-histogram tables of s, sorted.
func storedMetricNames(t *testing.T, c *chclienttest.Client, s schema.Metrics) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, table := range []string{s.GaugeTable, s.SumTable, s.HistogramTable} {
		sql, args := chsql.NewQuery().
			Select(chsql.Col(s.MetricNameColumn)).
			From(chsql.PhysicalTable(table)).
			Build()
		names, err := c.QueryStrings(t.Context(), sql, args...)
		if err != nil {
			t.Fatalf("stored names of %s: %v", table, err)
		}
		for _, n := range names {
			seen[n] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// TestMetadata_MetricParamAnswersTheEntryUnderItsKey_ChDB pins that
// `metric=<name>` answers exactly the entry the unfiltered answer holds
// under the key `<name>`, for every key of that answer, and answers nothing
// for a name it holds no entry under: every stored spelling keyed by
// another spelling, and the spellings of a stored name that no endpoint
// advertises.
func TestMetadata_MetricParamAnswersTheEntryUnderItsKey_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, spellingSeed())
	s := schema.DefaultOTelMetrics()
	h := prom.New(c, s, nil)
	// The endpoint takes no window: it reads the names with a sample in the
	// lookback before now, which this lookback stretches back to the seed.
	h.MetadataLookback = time.Since(spellingStart)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	all := metadataEntries(t, srv.URL, url.Values{})
	if keys := slices.Sorted(maps.Keys(all)); !slices.Equal(keys, spellingMetadataKeys) {
		t.Fatalf("/api/v1/metadata keys:\n got  %q\n want %q", keys, spellingMetadataKeys)
	}
	for key, entries := range all {
		t.Run(strconv.QuoteToASCII(key), func(t *testing.T) {
			got := metadataEntries(t, srv.URL, url.Values{"metric": {key}})
			if want := map[string][]prom.MetricMetaEntry{key: entries}; !reflect.DeepEqual(got, want) {
				t.Errorf("metric=%q answers %+v, want %+v", key, got, want)
			}
		})
	}

	var unkeyedStored []string
	for _, stored := range storedMetricNames(t, c, s) {
		if _, keyed := all[stored]; !keyed {
			unkeyedStored = append(unkeyedStored, stored)
		}
	}
	if !slices.Equal(unkeyedStored, spellingUnkeyedStored) {
		t.Fatalf("stored names no key spells:\n got  %q\n want %q", unkeyedStored, spellingUnkeyedStored)
	}
	unkeyed := append(
		slices.Clone(unkeyedStored),
		// The grammar spelling of a classic-histogram base whose companions
		// are spelled as stored: its equality candidates hold that base.
		"q_w_e_r_t_y_u",
		// Rewritten spellings of stored names the endpoint keys as stored,
		// as they hold a character no candidate re-expands.
		"spell-dash_dotted",
		"spell_lat",
		// A companion of a classic-histogram family, never a family key.
		"spell_hist_seconds_bucket",
	)
	for _, name := range unkeyed {
		t.Run(strconv.QuoteToASCII(name), func(t *testing.T) {
			if got := metadataEntries(t, srv.URL, url.Values{"metric": {name}}); len(got) != 0 {
				t.Errorf("metric=%q answers %+v, want nothing", name, got)
			}
		})
	}
}
