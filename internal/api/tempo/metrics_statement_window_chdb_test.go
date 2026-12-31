//go:build chdb

// chDB-backed end-to-end pin for the span a TraceQL metrics statement reads.
//
// /api/metrics/query_range wraps the metric in a RangeWindow whose first
// anchor, start, reads (start - step, start], so the statement reads
// (start - step, end]: the metric's own span rows read that span. Everything
// a trace is evaluated against reads it widened by the maximum trace duration
// on both sides, and no further: a per-trace lookup (rootName), a membership
// subquery (traceDuration), a structural relation's partner side, root walk
// and closure, and the nested-set numbering. The test drives the real handler, so the
// RangeWindow it checks is the one execMetricsRange builds, not a test-built
// copy, and asserts the decoded samples.
package tempo_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclienttest"
)

// The request window: start 10:01:00, end 10:02:00, step 60s, so the
// statement reads (10:00:00, 10:02:00] and the per-trace subqueries read
// (09:00:00, 11:02:00] under the default one-hour maximum trace duration.
const (
	statementWindowStart = time.Duration(1778580060) * time.Second // 2026-05-12T10:01:00Z
	statementWindowEnd   = time.Duration(1778580120) * time.Second // 2026-05-12T10:02:00Z
	statementWindowStep  = time.Minute
)

// statementWindowSeed holds eight traces around the window. Every span lasts
// 100ms, so a trace read as one span alone lasts 0.1s.
//
//	trace 01  both spans in (start - step, start)
//	  a1 root 'r' 10:00:20
//	  a2 ⤷ a1 'c' 10:00:30
//	trace 02  root in (start - step, start), child after start
//	  b1 root 'r' 10:00:50
//	  b2 ⤷ b1 'c' 10:01:30
//	trace 03  root on the statement's exclusive lower bound
//	  c1 root 'r' 10:00:00   not a span row; read by the per-trace reads
//	  c2 ⤷ c1 'c' 10:00:10
//	trace 04  root before the statement's span, inside the per-trace lookback
//	  d1 root 'k' 09:30:00   read by the per-trace reads only
//	  d2 ⤷ d1 'k' 10:00:40
//	trace 05  root before the per-trace lookback
//	  e1 root 'z' 08:00:00   read by no read
//	  e2 ⤷ e1 'z' 10:00:45
//	trace 06  child after end, inside the per-trace lookback
//	  f1 root 'u' 10:01:40
//	  f2 ⤷ f1 'u' 10:30:00   read by the per-trace reads only
//	trace 07  child after the per-trace lookback
//	  71 root 'v' 10:01:50
//	  72 ⤷ 71 'v' 13:00:00   read by no read
//	trace 08  a grandchild reached through a parent outside the statement's span
//	  81 root 'r' 10:00:05
//	  82 ⤷ 81 'c' 09:59:30   read by the per-trace reads only
//	  83 ⤷ 82 'c' 10:00:15
//
// The span rows are a1, a2, b1, c2, d2, e2, 81 and 83 in the first bucket,
// (10:00:00, 10:01:00], and b2, f1 and 71 in the second, (10:01:00, 10:02:00].
// Measured over the per-trace window, traces 05 and 07 last 0.1s and every
// other trace lasts more than 1s. Trace 05 lasts longer than the maximum
// trace duration, so its root lies past the lookback: reference Tempo,
// reading the whole stored trace, would also number e2 and count it as a
// child, where cerberus reads no span of a trace further than that duration
// outside the statement's span.
const statementWindowSeed = `INSERT INTO otel_traces VALUES
    ('f0000000000000000000000000000001', '00000000000000a1', '',                 'r', 'Server',   100000000, toDateTime64('2026-05-12 10:00:20', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000001', '00000000000000a2', '00000000000000a1', 'c', 'Internal', 100000000, toDateTime64('2026-05-12 10:00:30', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000002', '00000000000000b1', '',                 'r', 'Server',   100000000, toDateTime64('2026-05-12 10:00:50', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000002', '00000000000000b2', '00000000000000b1', 'c', 'Internal', 100000000, toDateTime64('2026-05-12 10:01:30', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000003', '00000000000000c1', '',                 'r', 'Server',   100000000, toDateTime64('2026-05-12 10:00:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000003', '00000000000000c2', '00000000000000c1', 'c', 'Internal', 100000000, toDateTime64('2026-05-12 10:00:10', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000004', '00000000000000d1', '',                 'k', 'Server',   100000000, toDateTime64('2026-05-12 09:30:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000004', '00000000000000d2', '00000000000000d1', 'k', 'Internal', 100000000, toDateTime64('2026-05-12 10:00:40', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000005', '00000000000000e1', '',                 'z', 'Server',   100000000, toDateTime64('2026-05-12 08:00:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000005', '00000000000000e2', '00000000000000e1', 'z', 'Internal', 100000000, toDateTime64('2026-05-12 10:00:45', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000006', '00000000000000f1', '',                 'u', 'Server',   100000000, toDateTime64('2026-05-12 10:01:40', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000006', '00000000000000f2', '00000000000000f1', 'u', 'Internal', 100000000, toDateTime64('2026-05-12 10:30:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000007', '00000000000000g1', '',                 'v', 'Server',   100000000, toDateTime64('2026-05-12 10:01:50', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000007', '00000000000000g2', '00000000000000g1', 'v', 'Internal', 100000000, toDateTime64('2026-05-12 13:00:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000008', '00000000000000h1', '',                 'r', 'Server',   100000000, toDateTime64('2026-05-12 10:00:05', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000008', '00000000000000h2', '00000000000000h1', 'c', 'Internal', 100000000, toDateTime64('2026-05-12 09:59:30', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000008', '00000000000000h3', '00000000000000h2', 'c', 'Internal', 100000000, toDateTime64('2026-05-12 10:00:15', 9), 'Unset', '', '', '', map(), map('service.name', 'svc'));`

// statementWindowCase is one metrics shape and the count_over_time() it
// answers at the two anchors, start and end.
type statementWindowCase struct {
	query string
	want  []float64
	// why names the spans each anchor counts and what a different window
	// would count instead.
	why string
}

var statementWindowCases = []statementWindowCase{
	{
		query: `{ } | count_over_time()`,
		want:  []float64{8, 3},
		why:   "the span rows themselves; a span on 10:00:00 or before, or after 10:02:00, is not one",
	},
	{
		query: `{ } > { } | count_over_time()`,
		want:  []float64{4, 1},
		why: "a2, c2, d2 and 83, then b2, whose parents c1 (on 10:00:00), d1 and 82 lie before the statement's " +
			"span inside the lookback; read over the statement's span alone the relation counts a2 and b2 (1, 1), " +
			"and e2's parent lies past the lookback",
	},
	{
		query: `{ } >> { } | count_over_time()`,
		want:  []float64{4, 1},
		why: "a2, c2, d2 and 83, then b2, 83 reached through 82 before the statement's span; read over the " +
			"statement's span alone the closure counts a2 and b2 (1, 1), and e2's ancestor lies past the lookback",
	},
	{
		query: `{ nestedSetLeft > 0 } | count_over_time()`,
		want:  []float64{7, 3},
		why: "a1, a2, b1, c2, d2, 81 and 83, then b2, f1 and 71, numbered from roots inside the lookback; numbered " +
			"over the statement's span alone c2, d2 and 83 are not (4, 3), and e2's root lies past the lookback",
	},
	{
		// The structural arm matches nothing, so the answer is the spanset
		// operation's: c2's partner c1 lies on 10:00:00, outside the
		// statement's span, and Tempo evaluates `&&` over the whole trace.
		query: `({ name = "c" } && { name = "r" }) || ({ name = "zzz" } > { name = "zzz" }) | count_over_time()`,
		want:  []float64{6, 1},
		why: "the `c` and `r` spans of every trace holding both: a1, a2, b1, c2, 81 and 83, then b2; read over " +
			"the statement's span alone, c2 loses its `r` partner c1 (5, 1)",
	},
	{
		query: `{ } > ({ name = "c" } && { name = "r" }) | count_over_time()`,
		want:  []float64{3, 1},
		why: "a2, c2 and 83, then b2: the `c` spans with a parent, of every trace holding both names; read over " +
			"the statement's span alone c2 loses its `r` partner c1",
	},
	{
		// The filter reads intrinsics only, so Tempo's metrics engine counts
		// the spans its fetch layer returns without evaluating the filter
		// (engine_metrics.go optimize), and those are every span row.
		query: `{ rootName = name } | count_over_time()`,
		want:  []float64{8, 3},
		why:   "every span row: the filter reads two intrinsics with no predicate, and Tempo evaluates no filter then",
	},
	{
		query: `{ rootName = name && resource.service.name = "svc" } | count_over_time()`,
		want:  []float64{4, 2},
		why: "a1, b1, d2 and 81, then f1 and 71, d2's root d1 lying inside the lookback; read inside the " +
			"statement's span alone d2 has no root (3, 2), and read past the lookback e2 resolves root 'z' (5, 2)",
	},
	{
		query: `{ traceDuration > 1s } | count_over_time()`,
		want:  []float64{7, 2},
		why: "every span row but e2, then b2 and f1; measured inside the statement's span alone traces 03, 04 " +
			"and 06 last 0.1s (5, 1), and measured past the lookback traces 05 and 07 last over 2h (8, 3)",
	},
	{
		query: `{ traceDuration > duration } | count_over_time()`,
		want:  []float64{8, 3},
		why:   "every span row: the filter reads two intrinsics with no predicate, and Tempo evaluates no filter then",
	},
	{
		query: `{ traceDuration > duration && resource.service.name = "svc" } | count_over_time()`,
		want:  []float64{7, 2},
		why: "the spans of every trace longer than its 0.1s spans: every span row but e2, then b2 and f1; " +
			"measured inside the statement's span alone (5, 1), and measured past the lookback (8, 3)",
	},
}

// TestMetricsStatementWindow_ChDB answers each metrics shape over
// statementWindowSeed and asserts its samples at start and end.
func TestMetricsStatementWindow_ChDB(t *testing.T) {
	runStatementWindowCases(t, statementWindowSeed, statementWindowCases)
}

// structuralRelativesSeed holds one trace longer than the statement's span,
// (10:00:00, 10:02:00], on both sides, one of the same shape wholly before
// it, and a lone root inside it.
//
//	trace 11
//	  a1 root 'a' 09:50:00   before the span
//	  a2 ⤷ a1 'b' 10:00:20
//	  a3 ⤷ a2 'c' 10:01:30
//	  a4 ⤷ a3 'd' 10:20:00   after the span
//	  a5 ⤷ a1 'e' 10:00:40
//	trace 12
//	  b1 root 'a' 09:55:00, b2 ⤷ b1 'b' 09:56:00, b3 ⤷ b2 'c' 09:57:00,
//	  b4 ⤷ b3 'd' 09:58:00, b5 ⤷ b1 'e' 09:59:00
//	trace 13
//	  c1 root 'c' 10:01:10
const structuralRelativesSeed = `INSERT INTO otel_traces VALUES
    ('f0000000000000000000000000000011', '00000000000000a1', '', 'a', 'Internal', 100000000, toDateTime64('2026-05-12 09:50:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000011', '00000000000000a2', '00000000000000a1', 'b', 'Internal', 100000000, toDateTime64('2026-05-12 10:00:20', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000011', '00000000000000a3', '00000000000000a2', 'c', 'Internal', 100000000, toDateTime64('2026-05-12 10:01:30', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000011', '00000000000000a4', '00000000000000a3', 'd', 'Internal', 100000000, toDateTime64('2026-05-12 10:20:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000011', '00000000000000a5', '00000000000000a1', 'e', 'Internal', 100000000, toDateTime64('2026-05-12 10:00:40', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000012', '00000000000000b1', '', 'a', 'Internal', 100000000, toDateTime64('2026-05-12 09:55:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000012', '00000000000000b2', '00000000000000b1', 'b', 'Internal', 100000000, toDateTime64('2026-05-12 09:56:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000012', '00000000000000b3', '00000000000000b2', 'c', 'Internal', 100000000, toDateTime64('2026-05-12 09:57:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000012', '00000000000000b4', '00000000000000b3', 'd', 'Internal', 100000000, toDateTime64('2026-05-12 09:58:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000012', '00000000000000b5', '00000000000000b1', 'e', 'Internal', 100000000, toDateTime64('2026-05-12 09:59:00', 9), 'Unset', '', '', '', map(), map('service.name', 'svc')),
    ('f0000000000000000000000000000013', '00000000000000c1', '', 'c', 'Internal', 100000000, toDateTime64('2026-05-12 10:01:10', 9), 'Unset', '', '', '', map(), map('service.name', 'svc'));`

// structuralRelativesCases is, for each kind of structural relation and for
// the shapes that nest one, the spans the metric counts when a relative that
// decides their place in the answer lies outside the statement's span: a
// trace is evaluated whole, while only the spans inside the span are counted.
// The spans of trace 12 answer every relation and are never counted.
var structuralRelativesCases = []statementWindowCase{
	{query: `{ name = "a" } >> { name = "c" } | count_over_time()`, want: []float64{0, 1}, why: "a3, whose ancestor a1 precedes the span"},
	{query: `{ name = "a" } > { name = "b" } | count_over_time()`, want: []float64{1, 0}, why: "a2, whose parent a1 precedes the span"},
	{query: `{ name = "d" } << { name = "b" } | count_over_time()`, want: []float64{1, 0}, why: "a2, whose descendant a4 follows the span"},
	{query: `{ name = "d" } < { name = "c" } | count_over_time()`, want: []float64{0, 1}, why: "a3, whose child a4 follows the span"},
	{query: `{ name = "b" } ~ { name = "e" } | count_over_time()`, want: []float64{1, 0}, why: "a5, the sibling of a2"},
	{query: `{ name = "a" } !>> { name = "c" } | count_over_time()`, want: []float64{0, 1}, why: "c1 alone: a1 is an ancestor of a3"},
	{query: `{ name = "d" } !<< { name = "c" } | count_over_time()`, want: []float64{0, 1}, why: "c1 alone: a4 is a descendant of a3"},
	{query: `{ name = "a" } !> { name =~ "b|c" } | count_over_time()`, want: []float64{0, 2}, why: "a3 and c1: a1 is the parent of a2"},
	{query: `{ name = "a" } &>> { name = "c" } | count_over_time()`, want: []float64{0, 1}, why: "a3; a1 takes part but precedes the span"},
	{query: `{ name = "d" } &<< { name = "b" } | count_over_time()`, want: []float64{1, 0}, why: "a2; a4 takes part but follows the span"},
	{query: `{ name = "b" } &>> { name = "d" } | count_over_time()`, want: []float64{1, 0}, why: "a2, a left-hand span whose descendant a4 follows the span"},
	{query: `({ name = "a" } >> { name = "b" }) >> { name = "c" } | count_over_time()`, want: []float64{0, 1}, why: "a3, through a2 and a1"},
	{query: `({ name = "a" } >> { name = "b" }) > { name = "c" } | count_over_time()`, want: []float64{0, 1}, why: "a3, the child of a2, a descendant of a1"},
	{query: `{ name = "a" } >> ({ name = "d" } << { name = "c" }) | count_over_time()`, want: []float64{0, 1}, why: "a3, between a1 and a4"},
	{query: `({ name = "a" } >> { name = "c" }) && { name = "d" } | count_over_time()`, want: []float64{0, 1}, why: "a3, in a trace that holds a4 after the span"},
	{query: `({ name = "a" } >> { name = "c" }) || ({ name = "d" } << { name = "b" }) | count_over_time()`, want: []float64{1, 1}, why: "a2 and a3"},
	{query: `({ name = "a" } >> { }) | count() > 3 | count_over_time()`, want: []float64{2, 1}, why: "a2, a5 and a3 of the four descendants of a1, a4 counted by count() after the span"},
	{query: `{ name = "a" } >> { nestedSetLeft > 0 } | count_over_time()`, want: []float64{2, 1}, why: "a2, a5 and a3, numbered from a1"},
}

// TestMetricsStructuralRelatives_ChDB answers structuralRelativesCases over
// structuralRelativesSeed.
func TestMetricsStructuralRelatives_ChDB(t *testing.T) {
	runStatementWindowCases(t, structuralRelativesSeed, structuralRelativesCases)
}

// runStatementWindowCases seeds the spans table with seed, answers each case
// through the real handler over the statement window and asserts its samples
// at start and end.
func runStatementWindowCases(t *testing.T, seed string, cases []statementWindowCase) {
	t.Helper()
	c := chclienttest.NewChDB(t)
	c.Seed(t, tracesDDL)
	c.Seed(t, seed)
	s := bareTraces()
	if s.MaxTraceDuration != time.Hour {
		t.Fatalf("the seed places spans around a one-hour maximum trace duration, the default is %s", s.MaxTraceDuration)
	}
	h := tempo.New(c, s, "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	wantAnchorsMs := []int64{statementWindowStart.Milliseconds(), statementWindowEnd.Milliseconds()}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			u := metricsQueryRangeURL(srv.URL, tc.query, map[string]string{
				"start": strconv.FormatInt(int64(statementWindowStart/time.Second), 10),
				"end":   strconv.FormatInt(int64(statementWindowEnd/time.Second), 10),
				"step":  statementWindowStep.String(),
			})
			resp, err := http.Get(u)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, body)
			}
			var out tempo.MetricsQueryRangeResponse
			if err := json.Unmarshal([]byte(body), &out); err != nil {
				t.Fatalf("decode: %v\nbody: %s", err, body)
			}
			if len(out.Series) != 1 {
				t.Fatalf("want one series, got %d: %s", len(out.Series), body)
			}
			var gotAnchors []int64
			var got []float64
			for _, sm := range out.Series[0].Samples {
				gotAnchors = append(gotAnchors, sm.TimestampMs)
				got = append(got, sm.Value)
			}
			if !slices.Equal(gotAnchors, wantAnchorsMs) {
				t.Fatalf("anchors = %v, want %v: %s", gotAnchors, wantAnchorsMs, body)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("samples = %v, want %v: %s", got, tc.want, tc.why)
			}
		})
	}
}
