//go:build chdb

// chDB-backed pins for the values reference Tempo's FieldExpression.execute
// computes span by span (pkg/traceql/ast_execute.go), on /api/search, with
// attribute materialization off and on:
//
//   - a bare attribute where a boolean is required (a spanset filter's
//     predicate, an operand of `&&` or `||`) reads the attribute's boolean
//     value, and an absent or non-boolean operand makes `&&` / `||` false;
//     a `!` over an operand that is not a boolean fails the query;
//   - arithmetic over two integers truncates `/`, computes `^` as the right
//     operand raised to the left one, and fails `/` or `%` by zero;
//   - a by() key comparing traceDuration groups the spans of each trace by
//     its own trace's duration.
package tempo_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/traceql"
)

// evaluationSeed is two traces. Trace `…e01` (3ms) is a root `001` (flag
// true, num 5, http.status_code 200) with children `002` (no attributes) and
// `003` (flag false, num 7, http.status_code 404), nested-set lefts 1, 2 and
// 4. Trace `…e02` (500µs) is one root span `004` whose num is the float 2.5.
// Reference Tempo ingests flag as a bool, num as an int (a float on `004`)
// and http.status_code as an int; OTel-CH stores each as its text.
const evaluationSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('e0000000000000000000000000000e01', '0000000000000001', '', 'root', 'Server', 3000000, toDateTime64('2026-05-01 11:00:00.000000001', 9), 'Unset', map('flag', 'true', 'num', '5', 'http.status_code', '200'), map('service.name', 'gateway')),
    ('e0000000000000000000000000000e01', '0000000000000002', '0000000000000001', 'b', 'Client', 1000, toDateTime64('2026-05-01 11:00:00.000000002', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('e0000000000000000000000000000e01', '0000000000000003', '0000000000000001', 'c', 'Client', 1000, toDateTime64('2026-05-01 11:00:00.000000003', 9), 'Unset', map('flag', 'false', 'num', '7', 'http.status_code', '404'), map('service.name', 'gateway')),
    ('e0000000000000000000000000000e02', '0000000000000004', '', 'solo', 'Server', 500000, toDateTime64('2026-05-01 11:00:01.000000000', 9), 'Unset', map('num', '2.5'), map('service.name', 'gateway'));`

// renderSpansets runs query on /api/search and renders each trace's
// spansets as `<trace>: [<spanset attributes>] <span> …`, the spansets in
// sorted order (reference Tempo's order is unspecified) and each span as the
// last three hex digits of its ID. A non-200 answer renders as its status
// and error message.
func renderSpansets(t *testing.T, srv *httptest.Server, query string) string {
	t.Helper()
	resp, err := http.Get(srv.URL + "/api/search?q=" + url.QueryEscape(query) + "&start=1777593600&end=1777680000&limit=20&spss=20")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("decode error body: %v\nbody: %s", err, body)
		}
		return fmt.Sprintf("%d %s", resp.StatusCode, e.Message)
	}
	var sr tempo.SearchResponse
	if err := json.Unmarshal([]byte(body), &sr); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	lines := make([]string, 0, len(sr.Traces))
	for _, tr := range sr.Traces {
		sets := make([]string, 0, len(tr.SpanSets))
		for _, ss := range tr.SpanSets {
			parts := []string{"[" + strings.Join(keyValueTexts(ss.Attributes), ",") + "]"}
			for _, sp := range ss.Spans {
				parts = append(parts, sp.SpanID[len(sp.SpanID)-3:])
			}
			sort.Strings(parts[1:])
			sets = append(sets, strings.Join(parts, " "))
		}
		sort.Strings(sets)
		lines = append(lines, tr.TraceID[len(tr.TraceID)-3:]+": "+strings.Join(sets, " | "))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func TestSearchFieldExpressionEvaluation_ChDB(t *testing.T) {
	cases := []struct {
		issue, query, want string
	}{
		// A bare attribute in a boolean position reads its boolean value.
		{"4575", `{ span.flag }`, "e01: [] 001"},
		{"4575", `{ .flag }`, "e01: [] 001"},
		{"4575", `{ span.flag && span.num > 1 }`, "e01: [] 001"},
		// An absent or non-boolean operand makes `||` false: `002` is named
		// "b" but carries no flag. A scoped attribute on the left of `||`
		// leaves the fetch request's AllConditions set, so the fetch layer
		// returns only spans that carry span.flag and are named "b", and no
		// span does. An unscoped one clears it, so `001` is fetched and kept.
		{"4575", `{ span.flag || name = "b" }`, ""},
		{"4575", `{ .flag || name = "b" }`, "e01: [] 001"},
		{
			"4575", `{ } | by(span.flag && span.num > 1) | select(name)`,
			"e01: [by(span.flag && (span.num > 1))=b:false] 002 003 | [by(span.flag && (span.num > 1))=b:true] 001\n" +
				"e02: [by(span.flag && (span.num > 1))=b:false] 004",
		},
		// `!` over a boolean negates it; over any other operand it fails the
		// query, naming the operand's type.
		{
			"4575", `{ span.flag != nil } | by(!span.flag) | select(name)`,
			"e01: [by(!span.flag)=b:false] 001 | [by(!span.flag)=b:true] 003",
		},
		{"4575", `{ } | by(!span.flag) | select(name)`, "500 expression (!span.flag) expected a boolean, but got TypeNil"},
		{"4575", `{ name = "root" } | by(!span.num) | select(name)`, "500 expression (!span.num) expected a boolean, but got TypeInt"},
		{"4575", `{ name = "solo" } | by(!span.num) | select(name)`, "500 expression (!span.num) expected a boolean, but got TypeFloat"},
		{"4575", `{ } | by(!resource.service.name) | select(name)`, "500 expression (!resource.service.name) expected a boolean, but got TypeString"},
		{"4575", `{ } | by(!instrumentation.flag) | select(name)`, "500 expression (!instrumentation.flag) expected a boolean, but got TypeNil"},

		// Integer `/` truncates; a float operand divides as a float, and an
		// absent one makes the key false.
		{
			"4576", `{ } | by(nestedSetLeft / 3) | select(name)`,
			"e01: [by(nestedSetLeft / 3)=i:0] 001 002 | [by(nestedSetLeft / 3)=i:1] 003\n" +
				"e02: [by(nestedSetLeft / 3)=i:0] 004",
		},
		{
			"4576", `{ } | by(span.num / 2) | select(name)`,
			"e01: [by(span.num / 2)=b:false] 002 | [by(span.num / 2)=i:2] 001 | [by(span.num / 2)=i:3] 003\n" +
				"e02: [by(span.num / 2)=d:1.25] 004",
		},
		{
			"4576", `{ } | by(span.http.status_code / 100) | select(name)`,
			"e01: [by(span.http.status_code / 100)=b:false] 002 | [by(span.http.status_code / 100)=i:2] 001 | [by(span.http.status_code / 100)=i:4] 003\n" +
				"e02: [by(span.http.status_code / 100)=b:false] 004",
		},
		{"4576", `{ span.num / 2 = 3 }`, "e01: [] 003"},
		// Integer `^` raises the right operand to the left one.
		{"4576", `{ nestedSetLeft ^ 2 = 2 } | select(nestedSetLeft)`, "e01: [] 001\ne02: [] 004"},
		{
			"4576", `{ } | by(nestedSetLeft ^ 2) | select(name)`,
			"e01: [by(nestedSetLeft ^ 2)=i:16] 003 | [by(nestedSetLeft ^ 2)=i:2] 001 | [by(nestedSetLeft ^ 2)=i:4] 002\n" +
				"e02: [by(nestedSetLeft ^ 2)=i:2] 004",
		},
		// Integer `/` and `%` by zero fail the query.
		{"4576", `{ span.num / 0 > 1 }`, "500 " + traceql.DivisionByZeroMessage},
		{"4576", `{ span.num % 0 > 1 }`, "500 " + traceql.ModuloByZeroMessage},
		{"4576", `{ } | by(nestedSetLeft % 0) | select(name)`, "500 " + traceql.ModuloByZeroMessage},
		{"4576", `{ nestedSetLeft / 0 = 1 }`, "500 " + traceql.DivisionByZeroMessage},
		{"4576", `{ name = "b" && nestedSetLeft % 0 = 1 }`, "500 " + traceql.ModuloByZeroMessage},
		// No span is evaluated, so nothing fails.
		{"4576", `{ name = "absent" && nestedSetLeft / 0 = 1 }`, ""},

		// A by() key comparing traceDuration reads each trace's own duration.
		{
			"4577", `{ } | by(traceDuration > 1ms) | select(name)`,
			"e01: [by(traceDuration > 1ms)=b:true] 001 002 003\n" +
				"e02: [by(traceDuration > 1ms)=b:false] 004",
		},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, evaluationSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/#%s/%s", materialized, tc.issue, tc.query), func(t *testing.T) {
				if got := renderSpansets(t, srv, tc.query); got != tc.want {
					t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
				}
			})
		}
	}
}
