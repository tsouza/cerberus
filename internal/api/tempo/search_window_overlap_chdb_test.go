//go:build chdb

package tempo_test

import (
	"fmt"
	"testing"

	"github.com/tsouza/cerberus/internal/traceql"
)

// overlapWindowSeed is six traces around the window 10:00-10:30, each a root
// `root-op` with one child `work`:
//
//	c01 root 09:50 lasting 30m, child 09:55: every span starts before the
//	    window, and the root ends inside it
//	c02 root 09:58, child 10:05 inside the window
//	c03 root 09:40, child 09:41: wholly before the window
//	c04 root 10:40, child 10:41: wholly after it
//	c05 root 10:25 inside it, child 10:35 after it
//	c06 root 09:59, child 10:40: no span reaches into the window, the trace
//	    spans it
//
// The traces that overlap the window are c01, c02, c05 and c06.
const overlapWindowSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('b0000000000000000000000000000c01', '1000000000000001', '',                 'root-op', 'Server', 1800000000000, toDateTime64('2026-05-01 09:50:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c01', '1000000000000002', '1000000000000001', 'work',    'Client', 1000000000,    toDateTime64('2026-05-01 09:55:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c02', '2000000000000001', '',                 'root-op', 'Server', 1000000000,    toDateTime64('2026-05-01 09:58:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c02', '2000000000000002', '2000000000000001', 'work',    'Client', 1000000000,    toDateTime64('2026-05-01 10:05:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c03', '3000000000000001', '',                 'root-op', 'Server', 1000000000,    toDateTime64('2026-05-01 09:40:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c03', '3000000000000002', '3000000000000001', 'work',    'Client', 1000000000,    toDateTime64('2026-05-01 09:41:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c04', '4000000000000001', '',                 'root-op', 'Server', 1000000000,    toDateTime64('2026-05-01 10:40:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c04', '4000000000000002', '4000000000000001', 'work',    'Client', 1000000000,    toDateTime64('2026-05-01 10:41:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c05', '5000000000000001', '',                 'root-op', 'Server', 1000000000,    toDateTime64('2026-05-01 10:25:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c05', '5000000000000002', '5000000000000001', 'work',    'Client', 1000000000,    toDateTime64('2026-05-01 10:35:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c06', '6000000000000001', '',                 'root-op', 'Server', 1000000000,    toDateTime64('2026-05-01 09:59:00', 9), 'Unset', map(), map('service.name', 'gateway')),
    ('b0000000000000000000000000000c06', '6000000000000002', '6000000000000001', 'work',    'Client', 1000000000,    toDateTime64('2026-05-01 10:40:00', 9), 'Unset', map(), map('service.name', 'gateway'));`

// TestSearchChoosesOverlappingTraces_ChDB pins that a windowed search returns
// every trace whose extent overlaps the window — its earliest span start at
// or before the window's end, its latest span end at or after its start — and
// evaluates each over all of its spans (#4310), over overlapWindowSeed and the
// window 10:00-10:30. Reference Tempo fetches those traces
// (tempodb/encoding/vparquet4/block_traceql.go createTraceIterator, the
// trace's start and end against the request's) and runs the pipeline over
// each one's spans (pkg/traceql/engine.go, ExecuteSearch's second pass), so
// a trace whose matches all lie outside the window is returned too: c01, all
// of whose spans start before the window, through its root's end; c06 through
// its spans on both sides.
func TestSearchChoosesOverlappingTraces_ChDB(t *testing.T) {
	const (
		start = "1777629600" // 2026-05-01T10:00:00Z
		end   = "1777631400" // 2026-05-01T10:30:00Z
	)
	cases := []struct{ query, want string }{
		{`{ name = "root-op" }`, "c05: [] 001(root-op){} m=1\nc06: [] 001(root-op){} m=1\nc02: [] 001(root-op){} m=1\nc01: [] 001(root-op){} m=1"},
		{`{ name = "work" }`, "c06: [] 002(work){} m=1\nc05: [] 002(work){} m=1\nc02: [] 002(work){} m=1\nc01: [] 002(work){} m=1"},
		{`{ } | count() > 1`, "c05: [count()=i:2] 001{} 002{} m=2\nc06: [count()=i:2] 001{} 002{} m=2\nc02: [count()=i:2] 001{} 002{} m=2\nc01: [count()=i:2] 001{} 002{} m=2"},
		{`{ name = "root-op" } > { name = "work" }`, "c06: [] 002(work){} m=1\nc05: [] 002(work){} m=1\nc02: [] 002(work){} m=1\nc01: [] 002(work){} m=1"},
		{`{ name = "root-op" } >> { name = "work" }`, "c06: [] 002(work){} m=1\nc05: [] 002(work){} m=1\nc02: [] 002(work){} m=1\nc01: [] 002(work){} m=1"},
		{`{ name = "root-op" } && { name = "work" }`, "c05: [] 001(root-op){} 002(work){} m=2\nc06: [] 001(root-op){} 002(work){} m=2\nc02: [] 001(root-op){} 002(work){} m=2\nc01: [] 001(root-op){} 002(work){} m=2"},
		{`{ name = "root-op" } | select(nestedSetParent)`, "c05: [] 001(root-op){nestedSetParent=i:-1} m=1\nc06: [] 001(root-op){nestedSetParent=i:-1} m=1\nc02: [] 001(root-op){nestedSetParent=i:-1} m=1\nc01: [] 001(root-op){nestedSetParent=i:-1} m=1"},
		{`({ nestedSetParent < 0 } &>> { kind = server }) || ({ nestedSetParent < 0 }) | select(nestedSetParent)`, "c05: [] 001{kind=s:server,nestedSetParent=i:-1} m=1\nc06: [] 001{kind=s:server,nestedSetParent=i:-1} m=1\nc02: [] 001{kind=s:server,nestedSetParent=i:-1} m=1\nc01: [] 001{kind=s:server,nestedSetParent=i:-1} m=1"},
		{`{ } | by(name)`, "c05: [by(name)=s:root-op] 001(root-op){} m=1 | [by(name)=s:work] 002(work){} m=1\nc06: [by(name)=s:root-op] 001(root-op){} m=1 | [by(name)=s:work] 002(work){} m=1\nc02: [by(name)=s:root-op] 001(root-op){} m=1 | [by(name)=s:work] 002(work){} m=1\nc01: [by(name)=s:root-op] 001(root-op){} m=1 | [by(name)=s:work] 002(work){} m=1"},
		{`{ name = "work" } | coalesce()`, "c06: [] 002(work){} m=1\nc05: [] 002(work){} m=1\nc02: [] 002(work){} m=1\nc01: [] 002(work){} m=1"},
		{`{ } >> { name = "work" } | by(name)`, "c06: [by(name)=s:work] 002(work){} m=1\nc05: [by(name)=s:work] 002(work){} m=1\nc02: [by(name)=s:work] 002(work){} m=1\nc01: [by(name)=s:work] 002(work){} m=1"},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedServer(t, materialized, overlapWindowSeed)
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got := renderSearchWindow(t, srv, tc.query, start, end); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}

// evaluationErrorSeed is one trace overlapping the window 10:00-11:00: a
// root `w` at 10:30 and its child `z` at 09:50, before the window, carrying
// span.n "0".
const evaluationErrorSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('e0000000000000000000000000000e01', '1000000000000001', '',                 'w', 'Server', 1000, toDateTime64('2026-05-01 10:30:00', 9), 'Unset', map(),           map('service.name', 'gateway')),
    ('e0000000000000000000000000000e01', '1000000000000002', '1000000000000001', 'z', 'Client', 1000, toDateTime64('2026-05-01 09:50:00', 9), 'Unset', map('n', '0'), map('service.name', 'gateway'));`

// evaluationErrorOutsideSeed is evaluationErrorSeed's spans shifted an hour
// earlier, into a trace wholly before the window 10:00-11:00 but inside the
// window widened by the maximum trace duration: `w` at 09:30, `z` at 08:50
// and a second child `y` at 09:20 carrying span.n "0".
const evaluationErrorOutsideSeed = `INSERT INTO otel_traces (TraceId, SpanId, ParentSpanId, SpanName, SpanKind, Duration, Timestamp, StatusCode, SpanAttributes, ResourceAttributes) VALUES
    ('e0000000000000000000000000000e02', '2000000000000001', '',                 'w', 'Server', 1000, toDateTime64('2026-05-01 09:30:00', 9), 'Unset', map(),           map('service.name', 'gateway')),
    ('e0000000000000000000000000000e02', '2000000000000002', '2000000000000001', 'z', 'Client', 1000, toDateTime64('2026-05-01 08:50:00', 9), 'Unset', map('n', '0'), map('service.name', 'gateway')),
    ('e0000000000000000000000000000e02', '2000000000000003', '2000000000000001', 'y', 'Client', 1000, toDateTime64('2026-05-01 09:20:00', 9), 'Unset', map('n', '0'), map('service.name', 'gateway'));`

// TestSearchReportsEvaluationErrorsOfEvaluatedTraces_ChDB pins that a
// windowed search reports an evaluation error any span of a trace it
// evaluates raises, inside the window or outside it, and no error raised only
// by spans of traces it does not evaluate (#4686), over the window
// 10:00-11:00. Reference Tempo evaluates every span of each trace that
// overlaps the window (pkg/traceql/engine.go, ExecuteSearch's second pass
// over each trace createTraceIterator fetches) and fails the request on the
// first error: `1 / span.n` divides by zero on `z`.
func TestSearchReportsEvaluationErrorsOfEvaluatedTraces_ChDB(t *testing.T) {
	const (
		start = "1777629600" // 2026-05-01T10:00:00Z
		end   = "1777633200" // 2026-05-01T11:00:00Z
	)
	divisionByZero := `500 {"traceID":"","spanID":"","error":true,"message":"` + traceql.DivisionByZeroMessage + `"}`
	cases := []struct{ trace, seed, query, want string }{
		// z is the relation's partner side, read over the widened window.
		{"overlapping", evaluationErrorSeed, `{ 1 / span.n > 0 } > { name = "w" }`, divisionByZero},
		// z is the answer side, which matches no span inside the window.
		{"overlapping", evaluationErrorSeed, `{ 1 / span.n > 0 }`, divisionByZero},
		{"overlapping", evaluationErrorSeed, `{ name = "w" } && { 1 / span.n > 0 }`, divisionByZero},
		// z's span.n is an aggregate's argument.
		{"overlapping", evaluationErrorSeed, `{ } | avg(1 / span.n) > 0`, divisionByZero},
		{"overlapping", evaluationErrorSeed, `{ } | max(1 / span.n) > 0`, divisionByZero},
		// The trace overlaps no part of the window: Tempo never evaluates
		// it.
		{"outside", evaluationErrorOutsideSeed, `{ 1 / span.n > 0 } > { name = "w" }`, ""},
		{"outside", evaluationErrorOutsideSeed, `{ 1 / span.n > 0 }`, ""},
		{"outside", evaluationErrorOutsideSeed, `{ name = "w" } && { 1 / span.n > 0 }`, ""},
		{"outside", evaluationErrorOutsideSeed, `{ } | avg(1 / span.n) > 0`, ""},
		{"outside", evaluationErrorOutsideSeed, `{ } | max(1 / span.n) > 0`, ""},
	}
	for _, materialized := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("materialized=%t/%s/%s", materialized, tc.trace, tc.query), func(t *testing.T) {
				srv := newMaterializedServer(t, materialized, tc.seed)
				if got := renderSearchWindow(t, srv, tc.query, start, end); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
	}
}
