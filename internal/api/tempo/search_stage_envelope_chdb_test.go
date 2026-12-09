//go:build chdb

// chDB-backed pins for the /api/search envelope — the spansets each trace
// answers, their attributes and their spans' — for the TraceQL stages that
// follow select() or by(), spanset aggregates, and spanset operations over
// such pipelines, on /api/search and /api/metrics. Each query runs against a
// seed with materialization off and on, and must answer as reference Tempo
// does:
//
//   - select() returns its input spansets unchanged
//     (SelectOperation.evaluate).
//   - by() splits a trace's spans into one spanset per key value, and gives
//     each spanset the attribute `by(<expr>)` (GroupOperation.evaluate); a
//     spanset aggregate gives each spanset it keeps the attribute `<agg>`
//     (Aggregate.evaluate), after the earlier stages'; coalesce() and a
//     spanset operation return spansets with none.
//   - a search whose last stage collapses its spans (an aggregate, by(),
//     coalesce()) still answers each trace's spansets and their spans.
//   - each span carries every field the fetch layer loaded for it
//     (asTraceSearchMetadata): a field one of the query's conditions reads
//     with no predicate (a select(), a by() key, an aggregate operand, `!=
//     nil`), or whose value satisfies one of the conditions that compare it;
//     the name in the span's name, the rest as attributes. An unscoped
//     attribute is two fields, the span's and the resource's.
//   - a structural operator over an operand holding more than one spanset for
//     a trace fails with errSpansetOperationMultiple, which Tempo's querier
//     answers as HTTP 500 with the error's text.
//
// The OTel-ClickHouse attribute map stores every attribute value as text, so
// a span attribute the query does not type (docs/engine.md, "TraceQL search
// attribute types") renders as a string where the reference ingests an int or
// a bool (#4717), and a spanset lists its spans in start-time order, where
// the reference's order is its fetch's (#4609); every other part of each expectation
// is the reference's answer over the same spans.
package tempo_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/traceql"
)

// renderSearch runs query on /api/search and renders its answer as one line
// per trace: the trace ID, then each spanset as
// `[<spanset attributes>] <span>{<span attributes>} … m=<matched>`, spansets
// in sorted order (reference Tempo's order is unspecified). Span IDs are
// their last three hex digits. A non-200 answer renders as its status and
// body.
func renderSearch(t *testing.T, srv *httptest.Server, query string) string {
	t.Helper()
	return renderSearchWindow(t, srv, query, "1777593600", "1777680000")
}

// renderSearchWindow is renderSearch over the request window [start, end],
// in Unix seconds.
func renderSearchWindow(t *testing.T, srv *httptest.Server, query, start, end string) string {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/search?q=" + url.QueryEscape(query) + "&start=" + start + "&end=" + end + "&limit=20&spss=20")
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
			parts := []string{"[" + strings.Join(keyValueTexts(ss.Attributes), ",") + "]"}
			for _, sp := range ss.Spans {
				id := sp.SpanID[max(0, len(sp.SpanID)-3):]
				if sp.Name != "" {
					id += "(" + sp.Name + ")"
				}
				parts = append(parts, id+"{"+renderKeyValues(sp.Attributes)+"}")
			}
			sets = append(sets, strings.Join(parts, " ")+fmt.Sprintf(" m=%d", ss.Matched))
		}
		sort.Strings(sets)
		lines = append(lines, tr.TraceID[len(tr.TraceID)-3:]+": "+strings.Join(sets, " | "))
	}
	return strings.Join(lines, "\n")
}

// renderKeyValues renders OTLP attributes as `key=<type>:<value>`, sorted
// (reference Tempo's span attribute order is its map's, unspecified).
func renderKeyValues(kvs []tempo.KeyValue) string {
	out := keyValueTexts(kvs)
	slices.Sort(out)
	return strings.Join(out, ",")
}

// keyValueTexts renders OTLP attributes as `key=<type>:<value>`, in their
// order: a spanset's attributes follow its pipeline's by() stages.
func keyValueTexts(kvs []tempo.KeyValue) []string {
	out := make([]string, 0, len(kvs))
	for _, kv := range kvs {
		v := kv.Value
		switch {
		case v.StringValue != nil:
			out = append(out, kv.Key+"=s:"+*v.StringValue)
		case v.BoolValue != nil:
			out = append(out, fmt.Sprintf("%s=b:%t", kv.Key, *v.BoolValue))
		case v.IntValue != nil:
			out = append(out, kv.Key+"=i:"+*v.IntValue)
		case v.DoubleValue != nil:
			out = append(out, fmt.Sprintf("%s=d:%g", kv.Key, *v.DoubleValue))
		default:
			out = append(out, kv.Key+"=?")
		}
	}
	return out
}

// spansetOperationMultiple is the answer reference Tempo's querier gives a
// structural operator over several spansets per trace.
var spansetOperationMultiple = `500 {"traceID":"","spanID":"","error":true,"message":"` + traceql.SpansetOperationMultipleMessage + `"}`

func TestSearchStagesAfterSelectAndBy_ChDB(t *testing.T) {
	cases := []struct {
		issue, query, want string
	}{
		// select() after by() and coalesce(): one spanset per group, each
		// carrying its by() attribute; each span its selected attribute.
		{
			"4386", `{ } | by(span.rpc.method) | select(span.rpc.method)`,
			"001: [by(span.rpc.method)=s:ChildA] 002{rpc.method=s:ChildA} m=1 | " +
				"[by(span.rpc.method)=s:ChildB] 003{rpc.method=s:ChildB} m=1 | " +
				"[by(span.rpc.method)=s:Root] 001{rpc.method=s:Root} m=1",
		},
		{
			"4386", `{ kind = client } | coalesce() | select(span.rpc.method)`,
			"001: [] 002{kind=s:client,rpc.method=s:ChildA} 003{kind=s:client,rpc.method=s:ChildB} m=2",
		},
		{
			"4386", `{ } | by(kind) | select(name)`,
			"001: [by(kind)=s:client] 002(child-a){kind=s:client} 003(child-b){kind=s:client} m=2 | " +
				"[by(kind)=s:server] 001(root){kind=s:server} m=1",
		},
		{
			"4386", `{ } | by(kind = server) | select(span.rpc.method)`,
			"001: [by(kind = server)=b:false] 002{rpc.method=s:ChildA} 003{rpc.method=s:ChildB} m=2 | " +
				"[by(kind = server)=b:true] 001{kind=s:server,rpc.method=s:Root} m=1",
		},
		// Each by() attribute is typed as Tempo types the key's value: a
		// duration as its Go duration text.
		{
			"4386", `{ } | by(duration) | select(name)`,
			"001: [by(duration)=s:1µs] 002(child-a){} 003(child-b){} m=2 | " +
				"[by(duration)=s:3µs] 001(root){} m=1",
		},
		{
			"4386", `{ } | by(kind) | by(span.rpc.method) | select(span.rpc.method)`,
			"001: [by(kind)=s:client,by(span.rpc.method)=s:ChildA] 002{kind=s:client,rpc.method=s:ChildA} m=1 | " +
				"[by(kind)=s:client,by(span.rpc.method)=s:ChildB] 003{kind=s:client,rpc.method=s:ChildB} m=1 | " +
				"[by(kind)=s:server,by(span.rpc.method)=s:Root] 001{kind=s:server,rpc.method=s:Root} m=1",
		},
		// A select() operand of a spanset operation: its attributes decorate
		// every span the operation returns.
		{
			"4385", `({ kind = server } | select(span.rpc.method)) || ({ kind = client } > { kind = client })`,
			"001: [] 001{kind=s:server,rpc.method=s:Root} m=1",
		},
		{
			"4385", `({ kind = server } | select(span.rpc.method)) || ({ kind = client })`,
			"001: [] 001{kind=s:server,rpc.method=s:Root} 002{kind=s:client,rpc.method=s:ChildA} 003{kind=s:client,rpc.method=s:ChildB} m=3",
		},
		{
			"4385", `({ kind = server } | select(name)) || ({ kind = client } | select(span.rpc.method))`,
			"001: [] 001(root){kind=s:server,rpc.method=s:Root} 002(child-a){kind=s:client,rpc.method=s:ChildA} 003(child-b){kind=s:client,rpc.method=s:ChildB} m=3",
		},
		// A spanset operation over a by() or coalesce() pipeline.
		{"4335", `({ } | by(rootName)) && ({ })`, "001: [] 001{} 002{} 003{} m=3"},
		{"4335", `({ } | by(resource.service.name)) && ({ })`, "001: [] 001{service.name=s:gateway} 002{service.name=s:gateway} 003{service.name=s:gateway} m=3"},
		{"4335", `({ } | coalesce()) || ({ kind = server })`, "001: [] 001{kind=s:server} 002{} 003{} m=3"},
		{"4335", `({ } | count() > 0) && ({ })`, "001: [] 001{} 002{} 003{} m=3"},
		// && returns the spans of both sides (uniqueSpans).
		{"4335", `({ } | by(name)) && ({ kind = client })`, "001: [] 001(root){} 002(child-a){kind=s:client} 003(child-b){kind=s:client} m=3"},
		// A structural operator over an operand that by() splits into
		// several spansets of a trace fails; over one spanset, or with no
		// right-side spans in the trace, it answers. by(name) names the name
		// intrinsic, so the spans carry their names.
		{"4377", `({ } | by(name)) >> ({ })`, spansetOperationMultiple},
		{"4377", `({ kind = server } | coalesce()) > ({ kind = client } | by(name))`, spansetOperationMultiple},
		{"4377", `({ } | by(name)) !>> ({ })`, spansetOperationMultiple},
		{"4377", `({ } | by(name)) &> ({ })`, spansetOperationMultiple},
		{"4377", `({ } | by(name) | coalesce()) >> ({ })`, "001: [] 002(child-a){} 003(child-b){} m=2"},
		{"4377", `({ kind = server } | by(name)) > ({ kind = client })`, "001: [] 002(child-a){kind=s:client} 003(child-b){kind=s:client} m=2"},
		{"4377", `({ kind = server } | coalesce()) > ({ kind = client } | by(kind))`, "001: [] 002{kind=s:client} 003{kind=s:client} m=2"},
		{"4377", `({ } | by(name)) >> ({ name = "absent" })`, ""},
		{"4377", `({ } | by(name)) || ({ kind = server })`, "001: [] 001(root){kind=s:server} 002(child-a){} 003(child-b){} m=3"},
		// A stage after select() reads every column of the spans select()
		// passes through, and the spans keep the selected fields.
		{"4373", `{ } | select(name) | count() > 1`, "001: [count()=i:3] 001(root){} 002(child-a){} 003(child-b){} m=3"},
		{"4373", `{ } | by(name) | select(name) | count() > 1`, ""},
		{"4373", `{ } | by(kind) | select(name) | count() > 1`, "001: [by(kind)=s:client,count()=i:2] 002(child-a){kind=s:client} 003(child-b){kind=s:client} m=2"},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedSelectServer(t, materialized)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s/materialized=%t/%s", tc.issue, materialized, tc.query), func(t *testing.T) {
				if got := renderSearch(t, srv, tc.query); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}

// TestStagesAfterSelectReadEverySpanColumn_ChDB pins that select() passes
// its spansets through unchanged to the metrics function after it (#4373,
// #4290): each query answers exactly what it answers without the select(),
// and that answer is not an error. A search keeps the selected fields on its
// spans, so TestSearchStagesAfterSelectAndBy_ChDB pins those.
func TestStagesAfterSelectReadEverySpanColumn_ChDB(t *testing.T) {
	const metricsWindow = "&start=1777633200&end=1777636800&step=3600s"
	pairs := []struct {
		path, query, withoutSelect string
	}{
		{"/api/metrics/query_range", `{ } | select(name) | avg_over_time(duration)`, `{ } | avg_over_time(duration)`},
		{"/api/metrics/query_range", `{ } | select(span.rpc.method) | rate() by (span.rpc.method)`, `{ } | rate() by (span.rpc.method)`},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedSelectServer(t, materialized)
		get := func(t *testing.T, path, query string) string {
			t.Helper()
			params := "&start=1777593600&end=1777680000&limit=20&spss=20"
			if path != "/api/search" {
				params = metricsWindow
			}
			resp, err := http.Get(srv.URL + path + "?q=" + url.QueryEscape(query) + params)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", query, resp.StatusCode, body)
			}
			return body
		}
		for _, p := range pairs {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, p.query), func(t *testing.T) {
				got, want := get(t, p.path, p.query), get(t, p.path, p.withoutSelect)
				if got != want {
					t.Errorf("%s answers\n%s\n%s answers\n%s", p.query, got, p.withoutSelect, want)
				}
			})
		}
	}
}

// TestSearchSpanAttributes_ChDB pins the fields each matched span carries
// (#4388, #4387), the spansets of a search whose last stage collapses its
// spans (#4316) and the attributes a spanset aggregate gives its spansets
// (#4573), over materializedSelectSeed.
func TestSearchSpanAttributes_ChDB(t *testing.T) {
	cases := []struct {
		issue, query, want string
	}{
		// A condition's field is loaded where its value satisfies the
		// condition; the name is returned as the span's name.
		{"4388", `{ kind = client }`, "001: [] 002{kind=s:client} 003{kind=s:client} m=2"},
		{"4388", `{ kind = client } | select(span.rpc.method)`, "001: [] 002{kind=s:client,rpc.method=s:ChildA} 003{kind=s:client,rpc.method=s:ChildB} m=2"},
		{"4388", `{ span.rpc.method = "ChildA" || kind = server }`, "001: [] 001{kind=s:server} 002{rpc.method=s:ChildA} m=2"},
		{"4388", `{ name = "child-a" || kind = server }`, "001: [] 001{kind=s:server} 002(child-a){} m=2"},
		{"4388", `{ status = unset && kind = server }`, "001: [] 001{kind=s:server,status=s:unset} m=1"},
		{"4388", `{ statusMessage = "" && kind = server }`, "001: [] 001{kind=s:server,statusMessage=s:} m=1"},
		{"4388", `{ nestedSetParent < 0 }`, "001: [] 001{nestedSetParent=i:-1} m=1"},
		{"4388", `{ } | select(nestedSetLeft, nestedSetRight, nestedSetParent)`, "001: [] 001{nestedSetLeft=i:1,nestedSetParent=i:-1,nestedSetRight=i:6} 002{nestedSetLeft=i:2,nestedSetParent=i:1,nestedSetRight=i:3} 003{nestedSetLeft=i:4,nestedSetParent=i:1,nestedSetRight=i:5} m=3"},
		{"4388", `{ span.http.status_code =~ "5.*" }`, "001: [] 002{http.status_code=s:503} m=1"},
		{"4388", `{ span.rpc.method != "Root" }`, "001: [] 002{rpc.method=s:ChildA} 003{rpc.method=s:ChildB} m=2"},
		{"4388", `{ resource.k8s.namespace.name = "ns-a" || span.http.status_code = "404" }`, "001: [] 002{k8s.namespace.name=s:ns-a} 003{http.status_code=s:404} m=2"},
		{"4388", `{ kind = server } > { kind = client }`, "001: [] 002{kind=s:client} 003{kind=s:client} m=2"},
		{"4388", `{ kind = server } >> { span.rpc.method = "ChildB" }`, "001: [] 003{rpc.method=s:ChildB} m=1"},
		{"4388", `({ } | count() > 2) && ({ kind = client })`, "001: [] 001{} 002{kind=s:client} 003{kind=s:client} m=3"},
		// An unscoped attribute is the span's and the resource's.
		{"4387", `{ kind = client } | select(.rpc.method)`, "001: [] 002{kind=s:client,rpc.method=s:ChildA} 003{kind=s:client,rpc.method=s:ChildB} m=2"},
		{"4387", `{ .rpc.method = "ChildB" }`, "001: [] 003{rpc.method=s:ChildB} m=1"},
		{"4387", `{ kind = server } | select(.service.name)`, "001: [] 001{kind=s:server,service.name=s:gateway} m=1"},
		// A search whose last stage collapses its spans answers their
		// spansets.
		{"4316", `{ kind = server } | by(name)`, "001: [by(name)=s:root] 001(root){kind=s:server} m=1"},
		{"4316", `{ kind = server } | count() > 0`, "001: [count()=i:1] 001{kind=s:server} m=1"},
		{"4316", `{ } | count() > 1`, "001: [count()=i:3] 001{} 002{} 003{} m=3"},
		{"4316", `{ kind = client } | coalesce()`, "001: [] 002{kind=s:client} 003{kind=s:client} m=2"},
		{"4316", `{ kind = client } | by(span.rpc.method) | coalesce()`, "001: [] 002{kind=s:client,rpc.method=s:ChildA} 003{kind=s:client,rpc.method=s:ChildB} m=2"},
		{"4316", `{ } | count() > 0 | by(kind)`, "001: [count()=i:3,by(kind)=s:client] 002{kind=s:client} 003{kind=s:client} m=2 | " +
			"[count()=i:3,by(kind)=s:server] 001{kind=s:server} m=1"},
		{"4316", `{ } | min(duration) > 0`, "001: [min(duration)=s:1µs] 001{} 002{} 003{} m=3"},
		// A spanset aggregate's attribute follows the earlier stages'.
		{"4573", `{ } | count() > 1 | select(name)`, "001: [count()=i:3] 001(root){} 002(child-a){} 003(child-b){} m=3"},
		{"4573", `{ } | by(name) | count() > 0 | select(name)`, "001: [by(name)=s:child-a,count()=i:1] 002(child-a){} m=1 | " +
			"[by(name)=s:child-b,count()=i:1] 003(child-b){} m=1 | " +
			"[by(name)=s:root,count()=i:1] 001(root){} m=1"},
		{"4573", `{ } | avg(duration) > 0 | select(name)`, "001: [avg(duration)=s:1.666µs] 001(root){} 002(child-a){} 003(child-b){} m=3"},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedSelectServer(t, materialized)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s/materialized=%t/%s", tc.issue, materialized, tc.query), func(t *testing.T) {
				if got := renderSearch(t, srv, tc.query); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}

// groupedStagesSeed is two traces. `…001`: a Server root `…001` and Client
// children `…002`, `…003`, all with trace.index=2, child.index 0 / 2 / 3, and
// custom_tag checkout / checkout / cart. `…002`: a lone Server span `…004`,
// earlier, with custom_tag cart, child.index 0, trace.index 0, in another
// service.
const groupedStagesSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('c0000000000000000000000000000001', '3000000000000001', '', 'root', 'Server', 3000, toDateTime64('2026-05-01 11:00:00.000000001', 9), 'Unset', map('custom_tag', 'checkout', 'child.index', '0', 'trace.index', '2'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000001', '3000000000000002', '3000000000000001', 'child-a', 'Client', 1000, toDateTime64('2026-05-01 11:00:00.000000002', 9), 'Unset', map('custom_tag', 'checkout', 'child.index', '2', 'trace.index', '2'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000001', '3000000000000003', '3000000000000001', 'child-b', 'Client', 1000, toDateTime64('2026-05-01 11:00:00.000000003', 9), 'Unset', map('custom_tag', 'cart', 'child.index', '3', 'trace.index', '2'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000002', '3000000000000004', '', 'solo', 'Server', 2000, toDateTime64('2026-05-01 10:00:00.000000001', 9), 'Unset', map('custom_tag', 'cart', 'child.index', '0', 'trace.index', '0'), map('service.name', 'other'));`

// TestSearchStagesAfterGrouping_ChDB pins the stages after a regrouping
// stage that #4290 lists, and the field aggregates after coalesce() or
// another field aggregate that #4407 lists: each answers the spansets
// reference Tempo answers, with the aggregate attributes in stage order
// (#4573, #4316).
func TestSearchStagesAfterGrouping_ChDB(t *testing.T) {
	cases := []struct{ query, want string }{
		{`{ span.custom_tag = "checkout" } | by(resource.service.name) | count() > 0`, "001: [by(resource.service.name)=s:gateway,count()=i:2] 001{custom_tag=s:checkout,service.name=s:gateway} 002{custom_tag=s:checkout,service.name=s:gateway} m=2"},
		{`{ } | by(name) | count() > 0`, "001: [by(name)=s:child-a,count()=i:1] 002(child-a){} m=1 | " +
			"[by(name)=s:child-b,count()=i:1] 003(child-b){} m=1 | " +
			"[by(name)=s:root,count()=i:1] 001(root){} m=1\n" +
			"002: [by(name)=s:solo,count()=i:1] 004(solo){} m=1"},
		{`{ } | by(rootName) | coalesce()`, "001: [] 001{} 002{} 003{} m=3\n002: [] 004{} m=1"},
		{`{ } | coalesce() | by(name)`, "001: [by(name)=s:child-a] 002(child-a){} m=1 | [by(name)=s:child-b] 003(child-b){} m=1 | " +
			"[by(name)=s:root] 001(root){} m=1\n002: [by(name)=s:solo] 004(solo){} m=1"},
		{`{ } | by(span.child.index > 1) | count() > 0`, "001: [by(span.child.index > 1)=b:false,count()=i:1] 001{} m=1 | " +
			"[by(span.child.index > 1)=b:true,count()=i:2] 002{child.index=i:2} 003{child.index=i:3} m=2\n" +
			"002: [by(span.child.index > 1)=b:false,count()=i:1] 004{} m=1"},
		{`{ } | by(span.child.index > 1) | count() > 1`, "001: [by(span.child.index > 1)=b:true,count()=i:2] 002{child.index=i:2} 003{child.index=i:3} m=2"},
		{`{ } >> { } | by(span.child.index > 1) | count() > 0`, "001: [by(span.child.index > 1)=b:true,count()=i:2] 002{child.index=i:2} 003{child.index=i:3} m=2"},
		{`{ } | by(resource.service.name) | max(span.trace.index) > 1`, "001: [by(resource.service.name)=s:gateway,max(span.trace.index)=i:2] 001{service.name=s:gateway,trace.index=i:2} 002{service.name=s:gateway,trace.index=i:2} 003{service.name=s:gateway,trace.index=i:2} m=3"},
		{`{ } | coalesce() | max(span.trace.index) > 1`, "001: [max(span.trace.index)=i:2] 001{trace.index=i:2} 002{trace.index=i:2} 003{trace.index=i:2} m=3"},
		{`{ } | max(span.trace.index) > 0 | max(span.trace.index) > 0`, "001: [max(span.trace.index)=i:2,max(span.trace.index)=i:2] 001{trace.index=i:2} 002{trace.index=i:2} 003{trace.index=i:2} m=3"},
		{`{ } >> { } | max(span.child.index) > 0 | max(span.child.index) > 0`, "001: [max(span.child.index)=i:3,max(span.child.index)=i:3] 002{child.index=i:2} 003{child.index=i:3} m=2"},
		{`{ } | count() > 0 | max(span.trace.index) > 0`, "001: [count()=i:3,max(span.trace.index)=i:2] 001{trace.index=i:2} 002{trace.index=i:2} 003{trace.index=i:2} m=3"},
		{`{ } | count() > 0 | by(span.custom_tag) | count() > 1`, "001: [count()=i:3,by(span.custom_tag)=s:checkout,count()=i:2] 001{custom_tag=s:checkout} 002{custom_tag=s:checkout} m=2"},
		// avg() of a number is a float, of a duration a duration; sum()
		// keeps its operand's type.
		{`{ } | avg(span.child.index) > 0`, "001: [avg(span.child.index)=d:1.6666666666666667] 001{child.index=i:0} 002{child.index=i:2} 003{child.index=i:3} m=3"},
		{`{ } | by(span.custom_tag) | avg(duration) > 0`, "001: [by(span.custom_tag)=s:cart,avg(duration)=s:1µs] 003{custom_tag=s:cart} m=1 | " +
			"[by(span.custom_tag)=s:checkout,avg(duration)=s:2µs] 001{custom_tag=s:checkout} 002{custom_tag=s:checkout} m=2\n" +
			"002: [by(span.custom_tag)=s:cart,avg(duration)=s:2µs] 004{custom_tag=s:cart} m=1"},
		{`{ } | sum(span.child.index) > 0`, "001: [sum(span.child.index)=i:5] 001{child.index=i:0} 002{child.index=i:2} 003{child.index=i:3} m=3"},
		{`{ } | by(span.custom_tag) | count() > 1 | select(name)`, "001: [by(span.custom_tag)=s:checkout,count()=i:2] 001(root){custom_tag=s:checkout} 002(child-a){custom_tag=s:checkout} m=2"},
		{
			`{ } | by(name) | select(rootName)`,
			"001: [by(name)=s:child-a] 002(child-a){} m=1 | [by(name)=s:child-b] 003(child-b){} m=1 | " +
				"[by(name)=s:root] 001(root){} m=1\n002: [by(name)=s:solo] 004(solo){} m=1",
		},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, groupedStagesSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got := renderSearch(t, srv, tc.query); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}

// valueKeySeed is one trace `…005`: a Server root `…001` (num=5, flag=true,
// rpc.method=Root, span service.name=span-svc) and Client children `…002`
// (ChildA, no num, no flag) and `…003` (num=7, flag=false, ChildB), all in
// resource service gateway. The reference ingests num as an int attribute and
// flag as a bool one.
const valueKeySeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('c0000000000000000000000000000005', '3000000000000001', '', 'root', 'Server', 3000, toDateTime64('2026-05-01 12:00:00.000000001', 9), 'Unset', map('num', '5', 'flag', 'true', 'rpc.method', 'Root', 'service.name', 'span-svc'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000005', '3000000000000002', '3000000000000001', 'child-a', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000002', 9), 'Unset', map('rpc.method', 'ChildA'), map('service.name', 'gateway')),
    ('c0000000000000000000000000000005', '3000000000000003', '3000000000000001', 'child-b', 'Client', 1000, toDateTime64('2026-05-01 12:00:00.000000003', 9), 'Unset', map('num', '7', 'flag', 'false', 'rpc.method', 'ChildB'), map('service.name', 'gateway'));`

// TestSearchByValueKeys_ChDB pins by() keys that reference Tempo evaluates
// span by span (FieldExpression.execute) over valueKeySeed: a comparison or
// arithmetic over the absent num is false (BinaryOperation.execute answers
// StaticFalse for a nil operand), a NOT negates, numbers keep their type, the
// spanset attributes follow the by() stages in order, and a structural
// operator counts each of those groups as a spanset.
func TestSearchByValueKeys_ChDB(t *testing.T) {
	cases := []struct{ query, want string }{
		{
			`{ } | by(span.num > 1) | select(name)`,
			"005: [by(span.num > 1)=b:false] 002(child-a){} m=1 | " +
				"[by(span.num > 1)=b:true] 001(root){num=i:5} 003(child-b){num=i:7} m=2",
		},
		{
			`{ } | by(span.num > 6) | select(name)`,
			"005: [by(span.num > 6)=b:false] 001(root){} 002(child-a){} m=2 | " +
				"[by(span.num > 6)=b:true] 003(child-b){num=i:7} m=1",
		},
		{
			`{ } | by(!(span.num > 6)) | select(name)`,
			"005: [by(!(span.num > 6))=b:false] 003(child-b){num=i:7} m=1 | " +
				"[by(!(span.num > 6))=b:true] 001(root){} 002(child-a){} m=2",
		},
		{
			`{ } | by(!(span.rpc.method = "Root")) | select(name)`,
			"005: [by(!(span.rpc.method = `Root`))=b:false] 001(root){rpc.method=s:Root} m=1 | " +
				"[by(!(span.rpc.method = `Root`))=b:true] 002(child-a){} 003(child-b){} m=2",
		},
		{
			`{ } | by(span.num + 1) | select(name)`,
			"005: [by(span.num + 1)=b:false] 002(child-a){} m=1 | " +
				"[by(span.num + 1)=i:6] 001(root){num=i:5} m=1 | " +
				"[by(span.num + 1)=i:8] 003(child-b){num=i:7} m=1",
		},
		{
			`{ } | by(span.num * 1.5) | select(name)`,
			"005: [by(span.num * 1.5)=b:false] 002(child-a){} m=1 | " +
				"[by(span.num * 1.5)=d:10.5] 003(child-b){num=i:7} m=1 | " +
				"[by(span.num * 1.5)=d:7.5] 001(root){num=i:5} m=1",
		},
		// Arithmetic is an integer when both operands are and a float
		// otherwise, durations included; a unary minus keeps its operand's
		// type; a non-finite float is proto3 JSON's "Infinity".
		{
			`{ } | by(span.num + span.num) | select(name)`,
			"005: [by(span.num + span.num)=b:false] 002(child-a){} m=1 | " +
				"[by(span.num + span.num)=i:10] 001(root){num=i:5} m=1 | " +
				"[by(span.num + span.num)=i:14] 003(child-b){num=i:7} m=1",
		},
		{
			`{ span.num != nil } | by(-span.num) | select(name)`,
			"005: [by(-span.num)=i:-5] 001(root){num=i:5} m=1 | " +
				"[by(-span.num)=i:-7] 003(child-b){num=i:7} m=1",
		},
		{
			`{ } | by(span.num % 2) | select(name)`,
			"005: [by(span.num % 2)=b:false] 002(child-a){} m=1 | " +
				"[by(span.num % 2)=i:1] 001(root){num=i:5} 003(child-b){num=i:7} m=2",
		},
		{
			`{ } | by(duration * 2) | select(name)`,
			"005: [by(duration * 2)=d:2000] 002(child-a){} 003(child-b){} m=2 | " +
				"[by(duration * 2)=d:6000] 001(root){} m=1",
		},
		{
			`{ } | by(nestedSetLeft / 0.0) | select(name)`,
			"005: [by(nestedSetLeft / 0.0)=d:+Inf] 001(root){nestedSetLeft=i:1} 002(child-a){nestedSetLeft=i:2} 003(child-b){nestedSetLeft=i:4} m=3",
		},
		// A NOT over a bare boolean attribute negates the attribute's value.
		{
			`{ span.flag != nil } | by(!span.flag) | select(name)`,
			"005: [by(!span.flag)=b:false] 001(root){flag=s:true} m=1 | " +
				"[by(!span.flag)=b:true] 003(child-b){flag=s:false} m=1",
		},
		// A key folded to IN carries Tempo's spelling of the operator.
		{
			`{ } | by(span.num = 5 || span.num = 7) | select(name)`,
			"005: [by(span.num IN [5, 7])=b:false] 002(child-a){} m=1 | " +
				"[by(span.num IN [5, 7])=b:true] 001(root){num=i:5} 003(child-b){num=i:7} m=2",
		},
		// A key computing over a nested-set intrinsic reads the numbering.
		{
			`{ } | by(nestedSetLeft > 1) | select(name)`,
			"005: [by(nestedSetLeft > 1)=b:false] 001(root){} m=1 | " +
				"[by(nestedSetLeft > 1)=b:true] 002(child-a){nestedSetLeft=i:2} 003(child-b){nestedSetLeft=i:4} m=2",
		},
		{
			`{ } | by(nestedSetParent) | select(name)`,
			"005: [by(nestedSetParent)=i:-1] 001(root){nestedSetParent=i:-1} m=1 | " +
				"[by(nestedSetParent)=i:1] 002(child-a){nestedSetParent=i:1} 003(child-b){nestedSetParent=i:1} m=2",
		},
		{
			`{ } | by(span.rpc.method) | by(kind) | select(name)`,
			"005: [by(span.rpc.method)=s:ChildA,by(kind)=s:client] 002(child-a){kind=s:client,rpc.method=s:ChildA} m=1 | " +
				"[by(span.rpc.method)=s:ChildB,by(kind)=s:client] 003(child-b){kind=s:client,rpc.method=s:ChildB} m=1 | " +
				"[by(span.rpc.method)=s:Root,by(kind)=s:server] 001(root){kind=s:server,rpc.method=s:Root} m=1",
		},
		{
			`{ } | by(name) | by(name) | select(name)`,
			"005: [by(name)=s:child-a,by(name)=s:child-a] 002(child-a){} m=1 | " +
				"[by(name)=s:child-b,by(name)=s:child-b] 003(child-b){} m=1 | " +
				"[by(name)=s:root,by(name)=s:root] 001(root){} m=1",
		},
		// One name selected in two scopes is two attributes.
		{
			`({ kind = server } | select(span.service.name)) || ({ kind = client } | select(resource.service.name))`,
			"005: [] 001{kind=s:server,service.name=s:gateway,service.name=s:span-svc} 002{kind=s:client,service.name=s:gateway} 003{kind=s:client,service.name=s:gateway} m=3",
		},
		// An unscoped attribute is the span's and the resource's: a span
		// returns each one its conditions load.
		{`{ } | select(.service.name)`, "005: [] 001{service.name=s:gateway,service.name=s:span-svc} 002{service.name=s:gateway} 003{service.name=s:gateway} m=3"},
		{`{ .service.name = "span-svc" }`, "005: [] 001{service.name=s:span-svc} m=1"},
		{`{ .service.name = "gateway" }`, "005: [] 002{service.name=s:gateway} 003{service.name=s:gateway} m=2"},
		{`{ } | by(.service.name)`, "005: [by(.service.name)=s:gateway] 002{service.name=s:gateway} 003{service.name=s:gateway} m=2 | " +
			"[by(.service.name)=s:span-svc] 001{service.name=s:gateway,service.name=s:span-svc} m=1"},
		{`({ } | by(span.num > 1)) >> ({ })`, spansetOperationMultiple},
		{`({ kind = client } | by(span.num + 1)) >> ({ })`, spansetOperationMultiple},
		{`({ } | by(!(span.rpc.method = "Root"))) >> ({ })`, spansetOperationMultiple},
		{`({ kind = client } | by(span.num > 6)) >> ({ })`, spansetOperationMultiple},
		{`({ kind = client } | by(span.num > 8)) >> ({ })`, ""},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, valueKeySeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got := renderSearch(t, srv, tc.query); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}

// TestSpansetGuardReadsTheSearchedTraces_ChDB pins that a structural
// operator fails with errSpansetOperationMultiple only for a trace the search
// evaluates: over a window holding only groupedStagesSeed's lone-span trace
// `…002`, the by() operand returns one spanset for it, so the query answers,
// though trace `…001` an hour later splits into several.
func TestSpansetGuardReadsTheSearchedTraces_ChDB(t *testing.T) {
	const (
		start = "1777627800" // 2026-05-01T09:30:00Z
		end   = "1777631400" // 2026-05-01T10:30:00Z
	)
	cases := []struct{ query, want string }{
		{`({ } | by(name)) >> ({ })`, ""},
		{`({ } | by(name)) ~ ({ })`, ""},
		{`({ } | by(kind)) > ({ })`, ""},
		{`({ } | by(name)) || ({ })`, "002: [] 004(solo){} m=1"},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, groupedStagesSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got := renderSearchWindow(t, srv, tc.query, start, end); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}

// guardWindowSeed is two traces around the window 10:00-10:30. `…a01`
// overlaps it: Server spans `a` (09:40, lasting 30m) and `b` (09:41), and a
// Client `c` under `b` at 10:10. `…a02` ends before it: Internal spans `a`
// and `b` at 09:20 and a Consumer under `b`. `…a03` lies inside it: an
// Internal `a` at 10:10 with a Consumer child `c`.
const guardWindowSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('a0000000000000000000000000000a01', '4000000000000001', '', 'a', 'Server', 1800000000000, toDateTime64('2026-05-01 09:40:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('a0000000000000000000000000000a01', '4000000000000002', '4000000000000001', 'b', 'Server', 1000, toDateTime64('2026-05-01 09:41:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('a0000000000000000000000000000a01', '4000000000000003', '4000000000000002', 'c', 'Client', 1000, toDateTime64('2026-05-01 10:10:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('a0000000000000000000000000000a02', '5000000000000001', '', 'a', 'Internal', 1000, toDateTime64('2026-05-01 09:20:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('a0000000000000000000000000000a02', '5000000000000002', '5000000000000001', 'b', 'Internal', 1000, toDateTime64('2026-05-01 09:20:01', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('a0000000000000000000000000000a02', '5000000000000003', '5000000000000002', 'c', 'Consumer', 1000, toDateTime64('2026-05-01 09:20:02', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('a0000000000000000000000000000a03', '6000000000000001', '', 'a', 'Internal', 1000, toDateTime64('2026-05-01 10:10:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('a0000000000000000000000000000a03', '6000000000000002', '6000000000000001', 'c', 'Consumer', 1000, toDateTime64('2026-05-01 10:10:01', 9), 'Unset', map(), map('service.name', 'gateway'));`

// TestSpansetGuardRaisesForEvaluatedTraces_ChDB pins that the guard fails a
// trace the search evaluates through either operand, and only such a trace,
// over guardWindowSeed and the window 10:00-10:30. In `…a01` only the Client
// operand has spans inside the window, yet its Server operand splits into two
// spansets over the whole trace, so Tempo fails, whichever operand the
// relation returns; `…a02`, outside the window, splits the inner operand of a
// nested operation, which Tempo never evaluates.
func TestSpansetGuardRaisesForEvaluatedTraces_ChDB(t *testing.T) {
	const (
		start = "1777629600" // 2026-05-01T10:00:00Z
		end   = "1777631400" // 2026-05-01T10:30:00Z
	)
	cases := []struct{ query, want string }{
		{`({ kind = server } | by(name)) >> ({ kind = client })`, spansetOperationMultiple},
		{`({ kind = server } | by(name)) !>> ({ kind = client })`, spansetOperationMultiple},
		{`({ kind = consumer } | by(kind)) >> (({ kind = internal } | by(name)) > ({ kind = consumer }))`, ""},
		{`(({ kind = internal } | by(name)) > ({ kind = consumer })) || ({ kind = consumer })`, "a03: [] 002(c){kind=s:consumer} m=1"},
		{`(({ kind = server } | by(name)) > ({ kind = client })) && ({ name = "c" })`, spansetOperationMultiple},
		// The relation returns its Server operand, both of whose spans lie
		// before the window; the trace overlaps it, so Tempo evaluates it
		// and fails (#4310).
		{`({ kind = client } | select(name)) << ({ kind = server } | by(name))`, spansetOperationMultiple},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, guardWindowSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got := renderSearchWindow(t, srv, tc.query, start, end); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}

// windowEdgeSeed is one trace straddling the start of the window 11:30-13:00:
// a root `…001` at 11:00 (span.num 9) and two children `…002` and `…003` at
// 12:00 (span.num 2 and 4).
const windowEdgeSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('e0000000000000000000000000000001', '7000000000000001', '', 'root', 'Server', 1000, toDateTime64('2026-05-01 11:00:00', 9), 'Unset', map('num', '9'), map('service.name', 'gateway')),
    ('e0000000000000000000000000000001', '7000000000000002', '7000000000000001', 'child-a', 'Client', 1000, toDateTime64('2026-05-01 12:00:00', 9), 'Unset', map('num', '2'), map('service.name', 'gateway')),
    ('e0000000000000000000000000000001', '7000000000000003', '7000000000000001', 'child-b', 'Client', 1000, toDateTime64('2026-05-01 12:00:01', 9), 'Unset', map('num', '4'), map('service.name', 'gateway'));`

// TestSearchAggregateEndingReadsTheWholeTrace_ChDB pins that a search ending in a
// spanset aggregate evaluates it over the whole trace, over windowEdgeSeed and
// the window 11:30-13:00: the trace overlaps the window, so reference Tempo
// evaluates the pipeline over all of its spans (pkg/traceql/engine.go's second
// pass over each trace vparquet4's createTraceIterator fetches), the root
// before the window included. Every spanset aggregate of the pipeline reads
// those same spans, whether it ends the query or a later stage reads it
// (#4610), and the spansets hold every span the aggregate counted.
func TestSearchAggregateEndingReadsTheWholeTrace_ChDB(t *testing.T) {
	const (
		start = "1777635000" // 2026-05-01T11:30:00Z
		end   = "1777640400" // 2026-05-01T13:00:00Z
	)
	cases := []struct{ query, want string }{
		{`{ } | count() > 0`, "001: [count()=i:3] 001{} 002{} 003{} m=3"},
		{`{ } | count() = 2`, ""},
		{`{ } | count() > 2`, "001: [count()=i:3] 001{} 002{} 003{} m=3"},
		{`{ } | avg(span.num) > 0`, "001: [avg(span.num)=d:5] 001{num=i:9} 002{num=i:2} 003{num=i:4} m=3"},
		{`{ } | max(span.num) < 5`, ""},
		{`{ } | by(name) | count() > 0`, "001: [by(name)=s:child-a,count()=i:1] 002(child-a){} m=1 | [by(name)=s:child-b,count()=i:1] 003(child-b){} m=1 | [by(name)=s:root,count()=i:1] 001(root){} m=1"},
		{`{ } | by(resource.service.name) | count() = 2`, ""},
		// Both count()s read the whole trace (#4610).
		{`{ } | count() > 0 | count() > 1`, "001: [count()=i:3,count()=i:3] 001{} 002{} 003{} m=3"},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, windowEdgeSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got := renderSearchWindow(t, srv, tc.query, start, end); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}
