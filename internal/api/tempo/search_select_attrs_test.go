package tempo_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclient"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
)

// TestSearch_SelectAttributes_Surfaced pins the /api/search response
// shaping of the span attributes a search returns: the lowering projects
// each field reference Tempo's fetch layer reads under a reserved alias
// (traceql.SpanAttributeAliasPrefix, its position, its kind and its name) as
// its value text, the wrap projection carries them through the Labels map,
// and toTraceSummaries pivots them into spanSets[].spans[].attributes —
// int-typed entries surface as OTLP intValue (nested-set intrinsics; zero
// values INCLUDED, matching reference Tempo's explicit-selection
// behaviour), the enum intrinsics and strings as stringValue, an empty text
// (a field the span does not return) dropped — and the span name lands on
// the dedicated `name` field exactly where reference Tempo puts it
// (tempopb.Span.Name), not in the attribute list.
func TestSearch_SelectAttributes_Surfaced(t *testing.T) {
	t.Parallel()

	attr := func(ordinal int, kind traceql_lower.GroupValueKind, name string) string {
		return traceql_lower.SpanAttributeAliasPrefix + traceql_lower.AttributeLabel(ordinal, kind, name)
	}
	present := func(v string) string { return traceql_lower.AttributeValuePresent + v }
	var (
		nestedSetParent = attr(0, traceql_lower.GroupValueInt, "nestedSetParent")
		kind            = attr(1, traceql_lower.GroupValueEnum, "kind")
		status          = attr(2, traceql_lower.GroupValueEnum, "status")
		serviceName     = attr(3, traceql_lower.GroupValueString, "service.name")
		nestedSetLeft   = attr(5, traceql_lower.GroupValueInt, "nestedSetLeft")
		nestedSetRight  = attr(6, traceql_lower.GroupValueInt, "nestedSetRight")
	)
	ts := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	q := &stubQuerier{samples: []chclient.Sample{
		{
			MetricName: "GET /home",
			Labels: map[string]string{
				"service.name":              "frontend",
				"__cerberus_traceID":        "a1",
				"__cerberus_parentSpanID":   "",
				"__cerberus_spanID":         "1000000000000001",
				traceql_lower.SpanNameAlias: present("GET /home"),
				nestedSetParent:             present("-1"),
				nestedSetLeft:               present("1"),
				nestedSetRight:              present("8"),
				status:                      present("unset"),
				serviceName:                 present("frontend"),
				// kind = server does not hold for this span: the fetch
				// layer does not return its kind.
				kind: "",
			},
			Timestamp: ts,
			Value:     1000,
		},
		{
			MetricName: "checkout",
			Labels: map[string]string{
				"service.name":              "checkout",
				"__cerberus_traceID":        "a1",
				"__cerberus_parentSpanID":   "1000000000000001",
				"__cerberus_spanID":         "1000000000000003",
				traceql_lower.SpanNameAlias: present("checkout"),
				nestedSetParent:             present("1"),
				nestedSetLeft:               present("4"),
				nestedSetRight:              present("7"),
				status:                      present("error"),
				serviceName:                 present("checkout"),
				kind:                        present("server"),
			},
			Timestamp: ts.Add(2 * time.Millisecond),
			Value:     700,
		},
	}}
	srv := newServer(q, "v-test")
	t.Cleanup(srv.Close)

	query := url.QueryEscape(`({ nestedSetParent < 0 } &>> { kind = server }) || ({ nestedSetParent < 0 }) | select(status, resource.service.name, name, nestedSetParent, nestedSetLeft, nestedSetRight)`)
	resp, err := http.Get(srv.URL + "/api/search?q=" + query + "&spss=20")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}

	// The emitted query must carry the reserved attribute slots so the rows
	// can round-trip the values. The map() keys are LitString expressions →
	// bound as `?` args, so assert on the bound arg list rather than the SQL
	// text.
	for _, needle := range []string{
		nestedSetParent, kind, status, serviceName, traceql_lower.SpanNameAlias, nestedSetLeft, nestedSetRight,
	} {
		if !slices.Contains(q.lastArgs, any(needle)) {
			t.Errorf("emitted query missing reserved slot %q in bound args\nargs: %v", needle, q.lastArgs)
		}
	}

	var sr tempo.SearchResponse
	if err := json.Unmarshal([]byte(body), &sr); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	if len(sr.Traces) != 1 || len(sr.Traces[0].SpanSets) != 1 {
		t.Fatalf("want 1 trace with 1 spanset, got %s", body)
	}
	spans := sr.Traces[0].SpanSets[0].Spans
	if len(spans) != 2 {
		t.Fatalf("want 2 spans in spanset, got %d (%s)", len(spans), body)
	}

	type wantSpan struct {
		name  string
		ints  map[string]string
		strs  map[string]string
		nKeys int
	}
	wants := map[string]wantSpan{
		"1000000000000001": {
			name: "GET /home",
			ints: map[string]string{"nestedSetParent": "-1", "nestedSetLeft": "1", "nestedSetRight": "8"},
			strs: map[string]string{"status": "unset", "service.name": "frontend"},
			// 3 int + 2 str; the empty kind entry is dropped.
			nKeys: 5,
		},
		"1000000000000003": {
			name:  "checkout",
			ints:  map[string]string{"nestedSetParent": "1", "nestedSetLeft": "4", "nestedSetRight": "7"},
			strs:  map[string]string{"status": "error", "service.name": "checkout", "kind": "server"},
			nKeys: 6,
		},
	}
	for _, sp := range spans {
		want, ok := wants[sp.SpanID]
		if !ok {
			t.Errorf("unexpected span %q in spanset", sp.SpanID)
			continue
		}
		if sp.Name != want.name {
			t.Errorf("span %s name = %q, want %q", sp.SpanID, sp.Name, want.name)
		}
		if len(sp.Attributes) != want.nKeys {
			t.Errorf("span %s has %d attributes, want %d: %+v", sp.SpanID, len(sp.Attributes), want.nKeys, sp.Attributes)
		}
		got := map[string]tempo.AnyValue{}
		for i, kv := range sp.Attributes {
			got[kv.Key] = kv.Value
			// Deterministic alphabetical key order.
			if i > 0 && sp.Attributes[i-1].Key >= kv.Key {
				t.Errorf("span %s attributes not sorted: %q before %q", sp.SpanID, sp.Attributes[i-1].Key, kv.Key)
			}
		}
		for k, v := range want.ints {
			av, ok := got[k]
			if !ok || av.IntValue == nil || *av.IntValue != v {
				t.Errorf("span %s attr %q = %+v, want intValue %q", sp.SpanID, k, av, v)
			}
		}
		for k, v := range want.strs {
			av, ok := got[k]
			if !ok || av.StringValue == nil || *av.StringValue != v {
				t.Errorf("span %s attr %q = %+v, want stringValue %q", sp.SpanID, k, av, v)
			}
		}
		if _, ok := got["kind"]; ok && sp.SpanID == "1000000000000001" {
			t.Errorf("span %s carries an empty-valued kind attr; reference omits a field it does not return", sp.SpanID)
		}
	}
}
