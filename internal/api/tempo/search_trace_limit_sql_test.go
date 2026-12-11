package tempo_test

// Handler-level SQL-shape pins for the /api/search trace-limit pushdown
// (the summaries-drain OOM fix). The spec/traceql golden lane threads no
// search limit, so the SearchTraceLimit wrap is a no-op there and the
// emitted top-N subquery never shows up in a txtar golden — these tests
// drive the real handler (which threads `limit` + window into lowering)
// and assert against the SQL the engine handed the querier
// (stubQuerier.querySQL, or the first trace-id statement for a two-phase
// search).

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chclient"
)

// TestSearch_NegatedTwoPhase_SQLShape pins (non-chdb lane) that a negated
// recursive search `!>>` routes two-phase: the phase-A ranking narrows the same
// LEFT ANTI JOIN shape to the top-N per trace (min(Timestamp) over GROUP BY
// TraceId). The R-side top-N restriction that keeps phase B correct is proven
// end-to-end by TestSearch_NegatedTwoPhase_Parity_ChDB.
func TestSearch_NegatedTwoPhase_SQLShape(t *testing.T) {
	t.Parallel()
	q := url.QueryEscape(`{ resource.service.name = "root-svc" } !>> { resource.service.name = "leaf-svc" }`)
	sql := phaseASQL(t, "/api/search?q="+q+"&limit=3")

	for _, want := range []string{
		"LEFT ANTI JOIN",
		"GROUP BY `TraceId`",
		"min(`Timestamp`)",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("negated phase-A SQL missing %q (two-phase did not engage?):\n%s", want, sql)
		}
	}
}

// TestSearch_UnionTwoPhase_SQLShape pins (non-chdb lane) that a union recursive
// search `&>>` routes two-phase: the phase-A ranking narrows the two-arm UNION to
// the top-N per trace (min(Timestamp) over GROUP BY TraceId). Byte-identical
// parity + the memory bound are proven end-to-end by
// TestSearch_UnionTwoPhase_Parity_ChDB.
func TestSearch_UnionTwoPhase_SQLShape(t *testing.T) {
	t.Parallel()
	q := url.QueryEscape(`{ resource.service.name = "root-svc" } &>> { resource.service.name = "leaf-svc" }`)
	sql := phaseASQL(t, "/api/search?q="+q+"&limit=3")

	for _, want := range []string{
		"UNION",
		"GROUP BY `TraceId`",
		"min(`Timestamp`)",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("union phase-A SQL missing %q (two-phase did not engage?):\n%s", want, sql)
		}
	}
}

// TestSearch_WrappedSelectTwoPhase_SQLShape pins (in the non-chdb lane) that a
// `>> | select(...)` query routes two-phase: the phase-A ranking query the
// engine emits carries the min(Timestamp) top-N over GROUP BY TraceId. A
// single-query fallback (had the Project not been unwrapped) would emit the wide
// closure with no such ranking, so these assertions prove the wrapped shape
// engaged the seam.
func TestSearch_WrappedSelectTwoPhase_SQLShape(t *testing.T) {
	t.Parallel()
	q := url.QueryEscape(`{ resource.service.name = "root-svc" } >> { resource.service.name = "leaf-svc" } | select(resource.service.name)`)
	sql := phaseASQL(t, "/api/search?q="+q+"&limit=3")

	// The structural phase-A ranks per trace by min(Timestamp) aliased to rankTs
	// (buildStructuralPhaseAPlan), then ORDER BY that alias — so assert the
	// aggregate + group-by that only the two-phase ranking emits, not the inline
	// ORDER BY form the plain-search pushdown uses.
	for _, want := range []string{
		"GROUP BY `TraceId`",
		"min(`Timestamp`)",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("wrapped-select phase-A SQL missing %q (two-phase did not engage?):\n%s", want, sql)
		}
	}
	if strings.Contains(sql, "max(`Timestamp`)") {
		t.Errorf("phase-A must rank by min(Timestamp), not max:\n%s", sql)
	}
}

// searchStub drives one /api/search request through the full handler
// pipeline over a stub querier answering no rows and no trace ids, and
// returns the stub, which captured every statement. An empty sample set is
// fine — we assert on SQL shape, not rows.
func searchStub(t *testing.T, query string) *stubQuerier {
	t.Helper()
	q := &stubQuerier{samples: []chclient.Sample{}}
	srv := newServer(q, "v-test")
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + query)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	return q
}

// searchSQL is the search statement searchStub's request sent through the
// engine: the plain shape's own statement, not the statement choosing the
// overlapping traces outside the window that follows it when it answers
// fewer traces than the limit.
func searchSQL(t *testing.T, query string) string {
	t.Helper()
	q := searchStub(t, query)
	if q.querySQL == "" {
		t.Fatalf("no search statement captured for %q", query)
	}
	return q.querySQL
}

// phaseASQL is the first trace-id statement searchStub's request sent: a
// two-phase search's phase-A ranking.
func phaseASQL(t *testing.T, query string) string {
	t.Helper()
	q := searchStub(t, query)
	if len(q.stringsCalls) == 0 {
		t.Fatalf("no trace-id statement captured for %q", query)
	}
	return q.stringsCalls[0].sql
}

// TestSearch_TraceLimitPushdown_SQLShape pins that a plain `{}` search
// carries the top-N trace subquery: the outer drain is restricted to
// `TraceId GLOBAL IN (SELECT TraceId FROM (...) GROUP BY TraceId ORDER BY
// min(Timestamp) DESC, TraceId LIMIT <limit>)`. This is the SQL that
// bounds the Go-side drain to the kept traces' spans instead of every
// matching row. GLOBAL is load-bearing, not cosmetic: the subquery reads
// the traces table through a derived table, which ClickHouse's
// distributed_product_mode=global rewrite never reaches, so a plain IN
// re-fans the ranking out on every data shard (cerberus issues #3128 /
// #3141 — chsql.InSubquery writes GLOBAL for every subquery that scans a
// physical table; see its doc).
func TestSearch_TraceLimitPushdown_SQLShape(t *testing.T) {
	t.Parallel()
	sql := searchSQL(t, "/api/search?q=%7B%7D&limit=3")

	// The GLOBAL IN-subquery restriction over the trace-id column.
	if !strings.Contains(sql, "`TraceId` GLOBAL IN (SELECT `TraceId` FROM (") {
		t.Errorf("plain {} search SQL missing TraceId GLOBAL IN (subquery) restriction:\n%s", sql)
	}
	if strings.Contains(sql, "`TraceId` IN (SELECT") {
		t.Errorf("plain {} search SQL restricts with a plain IN — re-fans the ranking subquery out on every data shard:\n%s", sql)
	}
	// Top-N ranking: newest-by-min-start, TraceId tie-break — NEVER max.
	if !strings.Contains(sql, "GROUP BY `TraceId`") {
		t.Errorf("SQL missing GROUP BY TraceId:\n%s", sql)
	}
	if !strings.Contains(sql, "ORDER BY min(`Timestamp`) DESC, `TraceId`") {
		t.Errorf("SQL missing min(Timestamp) DESC, TraceId ranking (parity key is min, not max):\n%s", sql)
	}
	if strings.Contains(sql, "max(`Timestamp`)") {
		t.Errorf("SQL ranks by max(Timestamp) — parity verdict is min(Timestamp):\n%s", sql)
	}
	// The request limit is pushed into the subquery LIMIT.
	if !strings.Contains(sql, "LIMIT 3") {
		t.Errorf("SQL missing LIMIT 3 (the request limit):\n%s", sql)
	}
}

// TestSearch_TraceLimitPushdown_DefaultLimit pins that the subquery
// LIMIT defaults to DefaultSearchLimit when the request omits `limit`,
// matching TruncateSummaries' Go-side default.
func TestSearch_TraceLimitPushdown_DefaultLimit(t *testing.T) {
	t.Parallel()
	sql := searchSQL(t, "/api/search?q=%7B%7D")
	if !strings.Contains(sql, "`TraceId` GLOBAL IN (SELECT `TraceId` FROM (") {
		t.Fatalf("default-limit search SQL missing GLOBAL IN (subquery):\n%s", sql)
	}
	if !strings.Contains(sql, "LIMIT 20") {
		t.Errorf("SQL missing LIMIT 20 (DefaultSearchLimit):\n%s", sql)
	}
}

// TestSearch_TraceLimitPushdown_LimitClamped pins the P3 hardening: a
// client-supplied `limit` above MaxSearchLimit is clamped, so the pushed
// subquery LIMIT is the ceiling (1000), not the requested value. Without the
// clamp an unauthenticated caller could make the summary shaper buffer the
// spans of an unbounded number of traces.
func TestSearch_TraceLimitPushdown_LimitClamped(t *testing.T) {
	t.Parallel()
	sql := searchSQL(t, "/api/search?q=%7B%7D&limit=999999")
	if !strings.Contains(sql, "LIMIT 1000") {
		t.Errorf("oversized limit must clamp to MaxSearchLimit (LIMIT 1000):\n%s", sql)
	}
	if strings.Contains(sql, "LIMIT 999999") {
		t.Errorf("SQL carries the un-clamped requested limit:\n%s", sql)
	}
}

// TestSearch_TraceLimitPushdown_WindowFolded pins that an explicit
// start/end window folds a Timestamp range predicate into every scan — the
// inner ranking subquery, the outer drain, and the choice's complement and
// its overlap test — so each is bounded rather than reading the whole table.
func TestSearch_TraceLimitPushdown_WindowFolded(t *testing.T) {
	t.Parallel()
	sql := searchSQL(t, "/api/search?q=%7B%7D&limit=5&start=1000&end=2000")

	// The window must bound every scan, so none reads the whole table.
	const ge = "`Timestamp` >= fromUnixTimestamp64Nano(?)"
	const le = "`Timestamp` <= fromUnixTimestamp64Nano(?)"
	if got, scans := strings.Count(sql, ge), strings.Count(sql, spansScanFrom); got != scans || scans < minWindowedScans {
		t.Errorf("expected the start bound on every scan (%q), got %d of %d scans:\n%s", ge, got, scans, sql)
	}
	if got, scans := strings.Count(sql, le), strings.Count(sql, spansScanFrom); got != scans || scans < minWindowedScans {
		t.Errorf("expected the end bound on every scan (%q), got %d of %d scans:\n%s", le, got, scans, sql)
	}
	if !strings.Contains(sql, "ORDER BY min(`Timestamp`) DESC, `TraceId`") {
		t.Errorf("windowed search SQL missing min-ranking subquery:\n%s", sql)
	}
}

// TestSearch_WindowlessDefaultsLookback_SQLShape pins the L2 fix: a plain
// `{}` search with NO start/end params is clamped by the handler to a
// recent-lookback window (DefaultSearchLookback), so the emitted SQL now
// carries a `Timestamp >=` / `<=` bound on every scan, the inner top-N
// ranking subquery and the outer drain among them — the inner `GROUP BY TraceId` is therefore
// windowed and never aggregates over the whole table. The clock instant is
// not pinned (the handler uses time.Now); the test asserts SQL SHAPE — the
// presence of the bounds — not the literal nanos.
func TestSearch_WindowlessDefaultsLookback_SQLShape(t *testing.T) {
	t.Parallel()
	sql := searchSQL(t, "/api/search?q=%7B%7D")

	// The window must bound every scan, so none reads the whole table.
	const ge = "`Timestamp` >= fromUnixTimestamp64Nano(?)"
	const le = "`Timestamp` <= fromUnixTimestamp64Nano(?)"
	if got, scans := strings.Count(sql, ge), strings.Count(sql, spansScanFrom); got != scans || scans < minWindowedScans {
		t.Errorf("windowless search must clamp to a lookback: expected the start bound on every scan (%q), got %d of %d scans:\n%s", ge, got, scans, sql)
	}
	if got, scans := strings.Count(sql, le), strings.Count(sql, spansScanFrom); got != scans || scans < minWindowedScans {
		t.Errorf("windowless search must clamp to a lookback: expected the end bound on every scan (%q), got %d of %d scans:\n%s", le, got, scans, sql)
	}
	if !strings.Contains(sql, "GROUP BY `TraceId`") {
		t.Errorf("windowless search SQL missing the windowed top-N GROUP BY TraceId:\n%s", sql)
	}
}

// TestSearch_ExplicitWindow_HonoredVerbatim contrasts with the windowless
// clamp above: an explicit start/end is honored as supplied — the default
// lookback never overrides a window the caller provided. Together the two
// tests pin that the L2 clamp fires ONLY on the both-bounds-absent path.
func TestSearch_ExplicitWindow_HonoredVerbatim(t *testing.T) {
	t.Parallel()
	// start=1000s, end=2000s — explicit bounds. The args carry the exact
	// nanos; assert the supplied window reaches the SQL (every scan) rather
	// than being replaced by a now-relative lookback.
	q := &stubQuerier{}
	srv := newServer(q, "v-test")
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/api/search?q=%7B%7D&start=1000&end=2000")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	sql := q.querySQL
	const ge = "`Timestamp` >= fromUnixTimestamp64Nano(?)"
	const le = "`Timestamp` <= fromUnixTimestamp64Nano(?)"
	if got, scans := strings.Count(sql, ge), strings.Count(sql, spansScanFrom); got != scans || scans < minWindowedScans {
		t.Errorf("explicit window must fold on every scan (%q), got %d of %d scans:\n%s", ge, got, scans, sql)
	}
	if got, scans := strings.Count(sql, le), strings.Count(sql, spansScanFrom); got != scans || scans < minWindowedScans {
		t.Errorf("explicit window must fold on every scan (%q), got %d of %d scans:\n%s", le, got, scans, sql)
	}
	// The explicit start (1000s = 1e12 ns) and end (2000s = 2e12 ns) must
	// be the args, proving the supplied window — not a now-relative
	// lookback — reached the SQL.
	const startNanos = int64(1000) * 1_000_000_000
	const endNanos = int64(2000) * 1_000_000_000
	var sawStart, sawEnd bool
	for _, a := range q.queryArgs {
		if v, ok := a.(int64); ok {
			if v == startNanos {
				sawStart = true
			}
			if v == endNanos {
				sawEnd = true
			}
		}
	}
	if !sawStart || !sawEnd {
		t.Errorf("explicit window args not honored verbatim: sawStart=%v sawEnd=%v args=%v", sawStart, sawEnd, q.queryArgs)
	}
}

// spansScanFrom is the FROM clause of a read of the spans table.
const spansScanFrom = "FROM `otel_traces`"

// minWindowedScans is the fewest reads of the spans table a plain search
// makes: its ranking and its drain. Its choice's complement and that
// complement's overlap test read it too.
const minWindowedScans = 2
