//go:build chdb

// chDB-backed pins for the spans reference Tempo's fetch layer hands its
// engine: a spanset filter is evaluated only over the spans the storage
// layer returns for the query's fetch conditions (pkg/traceql
// ast_conditions.go; vparquet createAllIterator). Without an OR every
// condition must hold, with one any must; a negation hands the layer its
// operand's conditions un-negated, a span-free operand none, and a literal on
// the left of a comparison keeps the operator as written.
package tempo_test

import (
	"fmt"
	"testing"
)

// fetchLayerSeed is two traces. Trace `…c01` (service checkout) is a root
// Server span `001` with a Client child `002` in error (child.index "0") and
// an Internal child `003` (child.index "3"). Trace `…c02` (service payments)
// is a root Server span `004` with a Client child `005` (child.index "1") and
// a Server child `006` in error (child.index "2"). No span is named after its
// service.
const fetchLayerSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('c0000000000000000000000000000c01', '0000000000000001', '', 'GET /checkout', 'Server', 3000000, toDateTime64('2026-05-01 11:00:00.000000001', 9), 'Unset', map(), map('service.name', 'checkout')),
    ('c0000000000000000000000000000c01', '0000000000000002', '0000000000000001', 'charge', 'Client', 1000, toDateTime64('2026-05-01 11:00:00.000000002', 9), 'Error', map('child.index', '0'), map('service.name', 'checkout')),
    ('c0000000000000000000000000000c01', '0000000000000003', '0000000000000001', 'render', 'Internal', 1000, toDateTime64('2026-05-01 11:00:00.000000003', 9), 'Unset', map('child.index', '3'), map('service.name', 'checkout')),
    ('c0000000000000000000000000000c02', '0000000000000004', '', 'GET /payments', 'Server', 3000000, toDateTime64('2026-05-01 11:00:01.000000001', 9), 'Unset', map(), map('service.name', 'payments')),
    ('c0000000000000000000000000000c02', '0000000000000005', '0000000000000004', 'lookup', 'Client', 1000, toDateTime64('2026-05-01 11:00:01.000000002', 9), 'Unset', map('child.index', '1'), map('service.name', 'payments')),
    ('c0000000000000000000000000000c02', '0000000000000006', '0000000000000004', 'settle', 'Server', 1000, toDateTime64('2026-05-01 11:00:01.000000003', 9), 'Error', map('child.index', '2'), map('service.name', 'payments'));`

// fetchLayerCases are the shapes of #4311, #4402 and #4406 over
// fetchLayerSeed, each with the spansets reference Tempo answers.
var fetchLayerCases = []struct{ issue, query, want string }{
	// Both fields are read with no predicate, so every span is fetched and
	// the negation is evaluated.
	{"4311", `{ !(name = resource.service.name) }`, "c01: [] 001 002 003\nc02: [] 004 005 006"},
	{"4311", `{ !(rootName = name) }`, "c01: [] 002 003\nc02: [] 005 006"},
	// The negated comparison fetches its own spans and rejects each.
	{"4311", `{ !(name = "GET /checkout") }`, ""},
	// Every condition must hold: the fetched spans are the checkout Server
	// spans, and the client spans in error; the negation rejects each.
	{"4402", `{ resource.service.name = "checkout" && !(kind = server) }`, ""},
	{"4402", `{ kind = client && !(status = error) }`, ""},
	// An OR fetches the spans of any condition; a span-free operand fetches
	// none of its own, and the filter holds for every fetched span.
	{"4402", `{ (kind = server && status = error) || true }`, "c01: [] 001 002\nc02: [] 004 006"},
	{"4402", `{ (kind = server && status = error) || !("a" = "b") }`, "c01: [] 001 002\nc02: [] 004 006"},
	{"4402", `{ !(kind = client) || true }`, "c01: [] 002\nc02: [] 005"},
	// The two filters share one fetch request: the checkout spans and the
	// Server spans.
	{"4402", `{ resource.service.name = "checkout" || !("test" = "other") } && { kind = server }`, "c01: [] 001 002 003\nc02: [] 004 006"},
	// A trace-level condition in an OR filters no span.
	{"4402", `{ traceDuration > 1000s || !("a" = "b") }`, "c01: [] 001 002 003\nc02: [] 004 005 006"},
	// A literal on the left of an OR leaves every condition required.
	{"4402", `{ true || (kind = server && status = error) }`, "c02: [] 006"},
	// A literal on the left keeps the operator as written: the fetch
	// condition is `span.child.index < "2"`.
	{"4402", `{ "2" < span.child.index || true }`, "c01: [] 002\nc02: [] 005"},
	{"4406", `{ "2" < span.child.index }`, ""},
	{"4406", `{ span.child.index > "2" }`, "c01: [] 003"},
}

func TestSearchFetchLayer_ChDB(t *testing.T) {
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, fetchLayerSeed)
		for _, tc := range fetchLayerCases {
			t.Run(fmt.Sprintf("materialized=%t/#%s/%s", materialized, tc.issue, tc.query), func(t *testing.T) {
				if got := renderSpansets(t, srv, tc.query); got != tc.want {
					t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
				}
			})
		}
	}
}
