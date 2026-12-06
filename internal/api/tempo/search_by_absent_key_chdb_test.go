//go:build chdb

// chDB-backed pins for a by() key on an attribute some spans do not carry, on
// /api/search. Reference Tempo evaluates such a key to nil for a span without
// the attribute (Attribute.execute), and Static.MapKey keeps nil apart from
// the empty string, so GroupOperation.evaluate puts the spans without the
// attribute in a spanset of their own, labelled "nil", next to the spanset of
// the spans whose value is "". Each query runs with materialization off and
// on: rpc.method and k8s.namespace.name are materialized keys, foo is not.
package tempo_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
)

// absentKeySeed is one trace `…007`: a Server root `…001` whose foo,
// rpc.method and k8s.namespace.name are all the empty string, a Client child
// `…002` carrying none of them, and a Client child `…003` carrying foo=x,
// rpc.method=x and k8s.namespace.name=ns.
const absentKeySeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('c0000000000000000000000000000007', '3000000000000001', '', 'root', 'Server', 3000, toDateTime64('2026-05-01 12:00:00.000000001', 9), 'Unset', map('foo', '', 'rpc.method', ''), map('service.name', 'gateway', 'k8s.namespace.name', '')),
    ('c0000000000000000000000000000007', '3000000000000002', '3000000000000001', 'child-a', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000002', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('c0000000000000000000000000000007', '3000000000000003', '3000000000000001', 'child-b', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000003', 9), 'Unset', map('foo', 'x', 'rpc.method', 'x'), map('service.name', 'gateway', 'k8s.namespace.name', 'ns'));`

// renderGroupedSearch runs query on /api/search and renders its answer as one
// line per trace: the trace ID, then each spanset as `[<by() attributes>]
// <span> … m=<matched>`, spansets sorted. It keeps only the spanset
// attributes a by() stage adds and the span IDs (their last three hex
// digits), the parts a by() key decides. A non-200 answer renders as its
// status and body.
func renderGroupedSearch(t *testing.T, base, query string) string {
	t.Helper()
	resp, err := http.Get(base + "/api/search?q=" + url.QueryEscape(query) + "&start=1777593600&end=1777680000&limit=20&spss=20")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(body))
	}
	var sr tempo.SearchResponse
	if err := json.Unmarshal([]byte(body), &sr); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	var lines []string
	for _, tr := range sr.Traces {
		var sets []string
		for _, ss := range tr.SpanSets {
			var attrs []string
			for _, kv := range ss.Attributes {
				if !strings.HasPrefix(kv.Key, "by(") {
					continue
				}
				attrs = append(attrs, keyValueTexts([]tempo.KeyValue{kv})...)
			}
			parts := []string{"[" + strings.Join(attrs, ",") + "]"}
			for _, sp := range ss.Spans {
				parts = append(parts, sp.SpanID[max(0, len(sp.SpanID)-3):])
			}
			sets = append(sets, strings.Join(parts, " ")+fmt.Sprintf(" m=%d", ss.Matched))
		}
		sort.Strings(sets)
		lines = append(lines, tr.TraceID[len(tr.TraceID)-3:]+": "+strings.Join(sets, " | "))
	}
	return strings.Join(lines, "\n")
}

// absentKeyCases are the queries over absentKeySeed and reference Tempo's
// answers, as renderGroupedSearch renders them. The spans of `…001` (the
// empty string) and `…002` (no attribute) never share a spanset.
var absentKeyCases = []struct{ query, want string }{
	{`{ } | by(span.foo) | select(name)`, "007: [by(span.foo)=s:] 001 m=1 | [by(span.foo)=s:nil] 002 m=1 | [by(span.foo)=s:x] 003 m=1"},
	{`{ } | by(.foo) | select(name)`, "007: [by(.foo)=s:] 001 m=1 | [by(.foo)=s:nil] 002 m=1 | [by(.foo)=s:x] 003 m=1"},
	{
		`{ } | by(span.rpc.method) | select(name)`,
		"007: [by(span.rpc.method)=s:] 001 m=1 | [by(span.rpc.method)=s:nil] 002 m=1 | [by(span.rpc.method)=s:x] 003 m=1",
	},
	{
		`{ } | by(resource.k8s.namespace.name) | select(name)`,
		"007: [by(resource.k8s.namespace.name)=s:] 001 m=1 | [by(resource.k8s.namespace.name)=s:nil] 002 m=1 | " +
			"[by(resource.k8s.namespace.name)=s:ns] 003 m=1",
	},
	{
		`{ } | by(.k8s.namespace.name) | select(name)`,
		"007: [by(.k8s.namespace.name)=s:] 001 m=1 | [by(.k8s.namespace.name)=s:nil] 002 m=1 | [by(.k8s.namespace.name)=s:ns] 003 m=1",
	},
	{`{ kind = client } | by(span.foo) | select(name)`, "007: [by(span.foo)=s:nil] 002 m=1 | [by(span.foo)=s:x] 003 m=1"},
	{
		`{ } | by(span.foo) | by(kind) | select(name)`,
		"007: [by(span.foo)=s:,by(kind)=s:server] 001 m=1 | [by(span.foo)=s:nil,by(kind)=s:client] 002 m=1 | " +
			"[by(span.foo)=s:x,by(kind)=s:client] 003 m=1",
	},
	// The schema has no instrumentation-scope map: no span carries the key.
	{`{ } | by(instrumentation.foo) | select(name)`, "007: [by(instrumentation.foo)=s:nil] 001 002 003 m=3"},
	// A later stage sees the two groups apart: neither holds two spans, so
	// the trace does not match.
	{`{ } | by(span.foo) | count() > 1`, ""},
	{`{ } | by(span.rpc.method) | count() > 1`, ""},
	// A structural operator counts them as two spansets of the trace.
	{`({ name != "child-b" } | by(span.foo)) >> ({ })`, spansetOperationMultiple},
	{`({ name != "child-b" } | by(span.rpc.method)) >> ({ })`, spansetOperationMultiple},
}

func TestSearchByAbsentAttributeKey_ChDB(t *testing.T) {
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, absentKeySeed)
		for _, tc := range absentKeyCases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got := renderGroupedSearch(t, srv.URL, tc.query); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}
