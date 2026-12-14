//go:build chdb

// Package spec — chDB-backed round-trip executor.
//
// This file is compiled only when the `chdb` build tag is set, which
// also implies the chdb-go driver and libchdb.so are present (see
// `just chdb-install`). The default `just test` lane stays
// CGO_ENABLED=0 and never sees this code.
//
// The executor opens an ephemeral in-process chDB session, runs the
// fixture's `seed:` DDL+INSERT statements, executes the emitted `sql:`
// (with `args:` bound), and asserts the resulting rows match the
// `expected_rows:` JSON. Map columns are wrapped server-side in
// `toJSONString(...)` to dodge the native parquet Map scan panic
// documented by the chDB driver probe.
package spec

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/testsql"

	_ "github.com/chdb-io/chdb-go/chdb/driver"
)

// chdbEngineMu serializes ALL access to the chDB engine across the whole
// test process.
//
// chDB / libchdb is an EMBEDDED ClickHouse: a single native engine is
// shared by every `sql.Open("chdb", "")` in the process — `chdb.NewSession`
// (the chdb-go package the driver delegates to) caches ONE process-wide
// `*chdb.Session` in a package-level variable and hands it back to every
// caller, ignoring the DSN, for the LIFE OF THE PROCESS — see [OpenChDB]'s
// doc comment for why nothing tears it down anymore. That engine is also
// NOT thread-safe for concurrent in-process execution. The observed
// failure mode of racing it is an intermittent
//
//	SIGABRT: abort / signal arrived during cgo execution
//
// inside chdb-purego.(*result).Free, which fires when a *sql.Rows is
// closed and when a *sql.DB is closed (driver teardown). To make this
// safe, every chDB engine call — Open/Ping/Exec(SET), seed Exec, Query,
// row iteration, rows.Close, AND the per-case database create/use/drop —
// runs under this mutex. Only the parse / lower / SQL-build work of
// OTHER cases stays parallel; the engine span itself is single-threaded.
var chdbEngineMu sync.Mutex

// nowAnchorLiteral, substituteNow64, the seed-statement splitter, the
// idempotency promotion, and the ResourceAttributes backfill now live in the
// build-tag-free roundtrip_prep.go so the `integration`-tagged strict-scan
// differential shares the exact same seed + SQL prep pipeline. defaultNowAnchor
// stays here because its only consumers (the eval-instant sweep and
// TestNowAnchorLiteralMatchesDefault) are themselves chdb-tagged; the
// integration lane anchors via the exported SubstituteNow64 / nowAnchorLiteral
// seam and never needs the time.Time value.

// defaultNowAnchor is the deterministic eval instant every fixed-anchor
// round-trip fixture is seeded against. It mirrors the instant-eval
// anchor `internal/promql/lower_test.go` feeds into `LowerAt`
// (`time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)`), so each round-trip
// fixture sees the same wall-clock the lowering pass used to compute
// filter bounds. [nowAnchorLiteral] is `CHNow64Literal(defaultNowAnchor)`
// by construction (asserted in TestNowAnchorLiteralMatchesDefault), so
// the fixed-anchor and per-eval substitution paths share one source of
// truth for the default instant.
var defaultNowAnchor = time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)

// CHNow64Literal renders a `time.Time` as the CH DateTime64(9) literal
// shape `substituteNow64` splices in — `toDateTime64('YYYY-MM-DD
// HH:MM:SS.fffffffff', 9, 'UTC')`. The nanosecond field is always nine
// digits so the parser sees a fractional-second literal (matching
// [nowAnchorLiteral]'s shape). Used by the eval-instant sweep to anchor
// the residual outer-projection `now64(?)` to the swept eval time T.
func CHNow64Literal(at time.Time) string {
	u := at.UTC()
	return fmt.Sprintf(
		"toDateTime64('%04d-%02d-%02d %02d:%02d:%02d.%09d', 9, 'UTC')",
		u.Year(), int(u.Month()), u.Day(),
		u.Hour(), u.Minute(), u.Second(), u.Nanosecond(),
	)
}

// isolatedChDBSeq disambiguates two fixtures whose t.Name() folds to the
// same ClickHouse identifier.
var isolatedChDBSeq atomic.Uint64

// defaultChDBDatabase is the database the shared chDB session starts in,
// and the one each fixture's cleanup returns it to so no later caller ever
// finds the session pointing at a database that was just dropped.
const defaultChDBDatabase = "default"

// chdbSessionSettingsApplied guards the one-time, process-lifetime session
// settings below -- see the comment on the SET statement in OpenChDB for
// what it does and why it only needs to run once. Read and written only
// under chdbEngineMu (OpenChDB's own calling contract), so it needs no
// separate synchronization of its own.
var chdbSessionSettingsApplied bool

// chdbActiveDatabases maps a fixture subtest's t.Name() to the isolated
// database OpenChDB already created for it, so a fixture that calls
// OpenChDB more than once (RunRoundTripSQL, then RunParity --
// test/spec/parity_chdb.go's RunParity opens its own chDB session too)
// pays ONE CREATE DATABASE / DROP DATABASE cycle for the
// whole fixture rather than one per call. Every call still re-issues USE,
// which is a single, cheap statement, so a later call is never left
// pointing at a database an earlier call's cleanup already dropped out
// from under it. Read and written only under chdbEngineMu.
var chdbActiveDatabases = map[string]string{}

// OpenChDB returns a chDB session switched to a DATABASE private to this
// fixture, genuinely isolated from every other fixture that has run in
// this process (issue #1987) -- without ever tearing down and reopening
// the underlying native chDB engine.
//
// The empty DSN routes through chdb-go's `chdb.NewSession()`, which caches
// its result in a package-level variable and hands the SAME session back
// to every caller regardless of DSN -- see [chdbEngineMu]'s doc comment.
// Left entirely alone, that makes a fixture's executability depend on
// which sibling fixtures happened to run before it in the same test
// binary: a table one fixture creates (and rows it inserts) silently
// survive for the next fixture to read, so a fixture whose own `seed:` is
// NOT self-sufficient for its `sql:` can still pass as part of a
// whole-package run while failing the narrowed
// `go test -run '^TestName$/^subtest$' ./internal/<pkg>/` reproduction
// invariant 5 calls for.
//
// This used to be solved by tearing the whole native engine down and
// rebuilding it fresh for every fixture (`resetChDBSession`, now removed).
// That traded #1987's isolation bug for a WORSE one: every teardown+rebuild
// is a `chdb_connect()` call, and `chdb_connect()` briefly resets the
// kernel's SIGSEGV/SIGABRT/SIGBUS/SIGILL/SIGFPE/SIGURG handlers to
// libchdb's own -- even with chdb-go's issue #30 guard in place, which only
// closes the window around the call, it does not eliminate it
// (chdb-purego's own binding.go documents this: "chdb_connect -- even
// after chdb_set_signal_handlers_enabled(0) -- still resets the kernel
// sigaction table... on the first call"). POSIX signal handlers are
// PROCESS-WIDE, not per-goroutine, so ANY goroutine in the whole binary
// that needs SIGSEGV for stack growth during that window -- not just the
// one calling chdb_connect -- can be misrouted into libchdb's own
// crash-handling code, which is exactly the failure class chdb-purego's
// own stress_test.go documents (issue #30's "rare std::mutex::unlock
// crash"; on Linux the same race can manifest as a hang instead of a
// crash, sitting forever in libchdb's own signal-adjacent locking rather
// than terminating). Walking ~536 fixtures sequentially in one process
// paid that ~500+ times per `roundtrip (promql)` run; see #2096 for the
// reproduced hang this caused and why "just replace chdb_connect with a
// database switch" (this function's first cut) was not enough on its
// own: chdb-purego's Query() path has NO signal or panic protection at
// all (unlike NewConnection, which wraps every call in
// guardSignalHandlers()+recover()), so the SAME class of native-call
// hazard can still be reached through an ordinary query or DDL statement,
// not only through chdb_connect. Reducing the TOTAL VOLUME of native
// calls -- not just connect() calls -- is what actually moves the needle:
// caching the isolated database per FIXTURE rather than per OpenChDB call
// keeps a parity-enrolled fixture (RunRoundTripSQL then RunParity, each
// calling OpenChDB once) to ONE create/drop cycle instead of two.
//
// Isolating via a DATABASE -- CREATE DATABASE / USE / (on cleanup) DROP
// DATABASE, dropping back to `default` first -- achieves the SAME
// cross-fixture guarantee #1987 wanted (no leaked tables or rows: a
// dropped database takes every table in it with it), the same technique
// `internal/chsqltest.OpenIsolatedChDB` already uses for #2074. The
// isolation is process-global, exactly as chdb-go's cached session is, so
// it is sound only while these tests run serially -- none of them calls
// t.Parallel; see [WalkShard]'s doc comment for why that must stay true.
func OpenChDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping chdb: %v", err)
	}
	// Enable the experimental timeSeries*ToGrid aggregate family at the
	// session level so the native-rate fixtures (RangeWindowGridNative ->
	// timeSeriesRateToGrid) run. The setting is harmless for every other
	// fixture -- it gates only those aggregates, which no other fixture
	// emits -- and chDB does not enforce the gate, so this is belt-and-
	// braces for forward-compatibility if a future chDB starts to. The
	// production chclient sends the same setting per-query (only on the
	// native path); see internal/chclient.WithTSGridSetting. The spelling
	// is the CANONICAL `allow_experimental_time_series_aggregate_functions`
	// (ClickHouse PR #80590 renamed the gate before the v25.6 release; the
	// old `..._ts_to_grid_aggregate_function` survives only as an alias --
	// see chclient.SettingExperimentalTSGridAggregate). A chDB build older
	// than the family's introduction would reject the SET -- the linked
	// libchdb answers `SELECT version()` with 26.5.1.1, well past the
	// v25.6 floor.
	//
	// A SET applies to the whole session, which now lives for the entire
	// process rather than one fixture, so it only needs to run once --
	// re-running it on every call would be harmless but wasteful.
	if !chdbSessionSettingsApplied {
		if _, err := db.Exec("SET allow_experimental_time_series_aggregate_functions = 1"); err != nil {
			t.Fatalf("enable experimental ts-grid aggregate: %v", err)
		}
		chdbSessionSettingsApplied = true
	}

	// Registered BEFORE the isolated-database cleanup below so it runs
	// AFTER it: t.Cleanup is LIFO, and dropping the database needs this
	// call's own *sql.DB handle to still be open.
	t.Cleanup(func() {
		chdbEngineMu.Lock()
		defer chdbEngineMu.Unlock()
		_ = db.Close()
	})

	name, ok := chdbActiveDatabases[t.Name()]
	if !ok {
		name = isolatedChDBDatabaseName(t.Name())
		// A run that died before its cleanup leaves the database behind in
		// a reused chDB data directory; recovering costs one statement.
		if _, err := db.Exec("DROP DATABASE IF EXISTS " + name); err != nil {
			t.Fatalf("drop stale database %s: %v", name, err)
		}
		if _, err := db.Exec("CREATE DATABASE " + name); err != nil {
			t.Fatalf("create database %s: %v", name, err)
		}
		chdbActiveDatabases[t.Name()] = name

		// Runs AFTER the caller returns and has released chdbEngineMu, so
		// it takes the lock itself here. (OpenChDB itself is always called
		// with chdbEngineMu already held by the caller, hence no lock
		// around the Exec calls in this function otherwise.) Registered
		// AFTER this call's own db.Close cleanup above, so LIFO runs this
		// one FIRST -- dropping the database while this handle (the one
		// that created it) is still open, before it gets closed.
		t.Cleanup(func() {
			chdbEngineMu.Lock()
			defer chdbEngineMu.Unlock()
			delete(chdbActiveDatabases, t.Name())
			// Leave the isolated database before dropping it: dropping
			// the CURRENT database leaves the shared session pointing at
			// one that no longer exists, which breaks the NEXT caller
			// rather than this one.
			if _, err := db.Exec("USE " + defaultChDBDatabase); err != nil {
				t.Errorf("restore %s database: %v", defaultChDBDatabase, err)
			}
			if _, err := db.Exec("DROP DATABASE IF EXISTS " + name); err != nil {
				t.Errorf("drop database %s: %v", name, err)
			}
		})
	}
	if _, err := db.Exec("USE " + name); err != nil {
		t.Fatalf("use database %s: %v", name, err)
	}
	return db
}

// isolatedChDBDatabaseName folds a fixture/test name into a ClickHouse
// identifier, exactly as internal/chsqltest.isolatedDBName does for its
// own, separate package-local database sequence. Test names carry `/` for
// subtests and may carry any rune a t.Run label contains, so everything
// outside [A-Za-z0-9_] folds to `_`.
func isolatedChDBDatabaseName(testName string) string {
	var b strings.Builder
	b.WriteString("spec_chdb_")
	for _, r := range testName {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return fmt.Sprintf("%s_%d", b.String(), isolatedChDBSeq.Add(1))
}

// ApplySeed splits a multi-statement script on top-level semicolons
// and exec's each piece. Statements wrapped in single-quoted strings
// keep their semicolons literal (handled by a tiny state machine).
//
// The applier remains idempotent for direct harness callers: it promotes bare
// `CREATE TABLE` to `CREATE OR REPLACE TABLE` so a repeated application inside
// one fixture does not trip TABLE_ALREADY_EXISTS. The normal parity path does
// not rely on that tolerance: [RunRoundTripSQL] applies the seed once and
// returns a [RoundTripResult] proving it, then [RunParity] reuses the same
// isolated database. Fixture authors who want strict CH semantics can opt out
// by writing `CREATE OR REPLACE TABLE` / `CREATE TABLE IF NOT EXISTS`
// themselves.
func ApplySeed(t *testing.T, db *sql.DB, seed string) {
	t.Helper()
	stmts := testsql.BackfillMetricsColumns(testsql.SplitStatements(seed))
	// Also backfill the otel_traces columns wrapWithSampleProjection reads
	// unconditionally (TraceId / SpanId / ParentSpanId / SpanName / Duration /
	// Timestamp / ResourceAttributes) — a no-op for promql/logql seeds, which
	// never declare a table named otel_traces. Needed so
	// the traceql lane's [SQLReconstructor] wrap-projected SQL doesn't
	// fail with an unknown-column error against a fixture seed that
	// (deliberately) only declares the columns its OWN pre-wrap `-- sql --`
	// touches. Mirrors applyStrictScanSeed's identical backfill in
	// strictscan_integration_test.go.
	stmts = testsql.BackfillTracesColumns(stmts)
	for _, stmt := range stmts {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		stmt = testsql.PromoteCreateTable(stmt)
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed exec failed:\n--- stmt ---\n%s\n--- err ---\n%v", stmt, err)
		}
	}
}

// RunRoundTrip executes a fixture's seed + rewritten SQL against an
// ephemeral chDB session and asserts the resulting rows match
// `expected_rows:`. Caller passes the loaded fixture; if it's not a
// round-trip fixture, the call is a no-op.
//
// Determinism contract: cerberus's emitted instant-query SQL does not
// carry a top-level ORDER BY (PromQL's instant-query result is a set
// of (labels, value) pairs — no order is promised by the wire shape),
// so RunRoundTrip canonicalises both sides through [sortRows] before
// `reflect.DeepEqual`. Fixtures that rely on a stable order must
// emit one explicitly in the seed/SQL — none do today.
// Map column comparison uses reflect.DeepEqual on map[string]any so
// JSON key ordering is irrelevant.
func RunRoundTrip(t *testing.T, c *Case, opts ...RoundTripOption) {
	t.Helper()
	cfg := newRoundTripConfig(opts)
	rt, err := LoadRoundTrip(c)
	if err != nil {
		t.Fatalf("LoadRoundTrip: %v", err)
	}
	if !rt.IsRoundTrip() {
		return
	}
	if strings.TrimSpace(rt.SQL) == "" {
		t.Fatalf("fixture %s has seed/expected_rows but missing sql section", c.Name)
	}

	sql, args := rt.SQL, rt.Args

	// A lane whose fixtures record SQL from an earlier pipeline stage than
	// the one production sends supplies a reconstruction (see
	// [WithSQLReconstructor]); it replaces the recorded SQL/args before the
	// chDB prep pipeline runs, so `expected_rows:` is pinned against the SQL
	// production actually executes. Lanes whose fixtures already record the
	// production stage pass no option and execute what they recorded.
	if cfg.reconstruct != nil {
		if reSQL, reArgs, ok, err := cfg.reconstruct(c); err != nil {
			t.Fatalf("fixture %s: sql reconstruction: %v", c.Name, err)
		} else if ok {
			sql, args = reSQL, reArgs
		}
	}

	// expected_rows is ground truth for the pre-optimizer SQL above, so a
	// mismatch here is safe to fold into GOLDEN_UPDATE.
	_ = runRoundTripSQL(t, c, rt, sql, args, true)
}

// RunRoundTripSQL is [RunRoundTrip]'s post-optimizer twin: it executes a
// CALLER-SUPPLIED sql/args pair — typically chsql.Emit of the OPTIMIZED
// plan (see spec.AssertScanTimeBoundAccepts's return value) — against the
// same fixture's `seed:` and asserts the resulting rows still match
// `expected_rows:`.
//
// This exists because production always runs the optimizer before
// chsql.Emit (internal/engine/engine.go's Parse → ProjectSamples →
// Optimize → Emit order), but every *.txtar fixture's own `sql:` /
// `chplan:` sections — and, until now, the `expected_rows:` round-trip
// itself — only ever validated the PRE-optimizer plan (issue #1700). The
// optimizer is meant to be semantics-preserving, so the optimized SQL's
// result set should be byte-identical to the pre-optimizer SQL's; a
// mismatch here is a real optimizer bug, not a golden to regenerate — so,
// unlike RunRoundTrip, GOLDEN_UPDATE=1 never rewrites `expected_rows` from
// this path. `expected_rows` stays anchored to the pre-optimizer
// execution that RunRoundTrip captures; this function only ever compares
// against it.
//
// On success it returns the opaque seed/projection handoff [RunParity]
// consumes. A fixture that never opted into round-trip execution returns the
// zero result, just as RunRoundTrip is a no-op for it.
func RunRoundTripSQL(t *testing.T, c *Case, sql string, args []any) RoundTripResult {
	t.Helper()
	rt, err := LoadRoundTrip(c)
	if err != nil {
		t.Fatalf("LoadRoundTrip: %v", err)
	}
	if !rt.IsRoundTrip() {
		return RoundTripResult{}
	}
	if strings.TrimSpace(sql) == "" {
		t.Fatalf("fixture %s: optimized SQL is empty", c.Name)
	}
	return runRoundTripSQL(t, c, rt, sql, args, false)
}

// runRoundTripSQL is the shared chDB-execution core both RunRoundTrip and
// RunRoundTripSQL delegate to: it seeds an ephemeral chDB session, executes
// sql/args, and asserts the resulting rows match rt.ExpectedRows.
// allowGoldenUpdate gates whether a mismatch under GOLDEN_UPDATE=1 rewrites
// `expected_rows` in place (RunRoundTrip, the pre-optimizer ground truth)
// or fails outright (RunRoundTripSQL, the post-optimizer check — a
// mismatch there must never silently become the new "expected", since
// that would launder a real optimizer bug into a passing golden).
func runRoundTripSQL(
	t *testing.T,
	c *Case,
	rt *RoundTripSections,
	sql string,
	args []any,
	allowGoldenUpdate bool,
) RoundTripResult {
	t.Helper()

	// Acquire the process-global chDB engine lock for the FULL engine
	// span of this case: open/ping/seed, query, row iteration, and
	// rows.Close (whose driver teardown calls native result Free — the
	// site of the SIGABRT under parallel cases). The unlock is deferred
	// FIRST so it runs LAST (after the deferred rows.Close below, defers
	// being LIFO), keeping the lock held across the entire result
	// lifecycle. The interleaved SQL-build helpers below are pure string
	// work; holding the lock across them costs microseconds and keeps the
	// scope coarse and deadlock-free. db.Close runs later, in t.Cleanup,
	// which re-acquires this lock itself.
	chdbEngineMu.Lock()
	defer chdbEngineMu.Unlock()

	db := OpenChDB(t)
	ApplySeed(t, db, rt.Seed)

	query, queryArgs, colCount := prepareSeededQuery(sql, args, rt.Seed)
	query += chdbAnalyzerClause(t, db, c)

	rows, err := db.Query(query, queryArgs...)
	if err != nil {
		t.Fatalf("query failed:\n--- query ---\n%s\n--- args ---\n%#v\n--- err ---\n%v",
			query, queryArgs, err)
	}
	defer func() { _ = rows.Close() }()
	// Read the projection names from the same driver result parity values use.
	// rows.Columns avoids the Map-sensitive ColumnTypes path and costs no extra
	// execution: the driver already has this metadata for the open result set.
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("rows.Columns: %v", err)
	}
	if len(cols) == 0 {
		t.Fatalf("fixture %s: driver returned an empty SELECT projection", c.Name)
	}
	result := RoundTripResult{
		fixtureName:       c.Name,
		projectionColumns: append([]string(nil), cols...),
		tableColumns:      testsql.SeedTableColumns(rt.Seed),
		seeded:            true,
	}

	if colCount == 0 {
		// Wildcard outer projection (`SELECT R.* FROM ...`): the
		// fixture seed determines the actual column count. `rows.
		// Columns()` returns names without instantiating the
		// driver's column-type table, so it sidesteps the Map
		// `rows.ColumnTypes()` panic.
		colCount = len(cols)
	}

	got := scanDecodedRows(t, rows, colCount, rt.RawStrings)

	// Coerce expected rows in-place: JSON numbers always decode as
	// float64; the runner normalizes the actual scan output through
	// the same lens so DeepEqual is symmetric. Same for Map columns
	// (already decoded as map[string]any on the got side).
	want := normalizeExpected(rt.ExpectedRows)
	gotNorm := normalizeExpected(got)

	// PromQL instant-query results are sets — the chDB engine is
	// free to return groups in any order when the emitted SQL lacks
	// a top-level ORDER BY (which it does). Sort both sides through
	// the same canonical form so DeepEqual reflects set-equality.
	sortRows(want)
	sortRows(gotNorm)

	if !reflect.DeepEqual(gotNorm, want) {
		// GOLDEN_UPDATE=1: rewrite `expected_rows` in-place rather
		// than failing — same flow as the text-equality goldens in
		// internal/promql/lower_test.go. Lets dev/CI regenerate the
		// round-trip cells after a semantically-correct query
		// change (e.g., PromQL `__name__`-drop fix in #355) without
		// hand-editing 70+ fixtures. Never taken from the
		// post-optimizer path (see RunRoundTripSQL's doc comment).
		if allowGoldenUpdate && os.Getenv(envGoldenUpdate) == "1" {
			Match(t, c, map[string]string{
				"expected_rows": formatExpectedRows(gotNorm),
			})
			return result
		}
		t.Fatalf("round-trip mismatch (fixture %s)\n got = %s\nwant = %s",
			c.Name, mustJSON(gotNorm), mustJSON(want))
	}
	return result
}

// prepareSeededQuery runs sql/args through the chDB prep pipeline every
// seeded execution shares — the now64 anchor substitution, the star
// expansion against seed's tables, and the Map-projection rewrites — and
// returns the query, its args and its projection width (0 for a wildcard
// outer projection, which the caller resolves from rows.Columns).
//
// substituteNow64 must run BEFORE rewriteMapProjections so the
// `now64(?)`-consumed args are dropped before the Map rewrite inspects the
// SQL. The two passes are independent textually but the args side is
// global, and ordering them this way keeps the argIdx accounting in
// substituteNow64 simple.
func prepareSeededQuery(sql string, args []any, seed string) (string, []any, int) {
	query, queryArgs := substituteNow64(sql, args)
	query = testsql.ExpandStarProjection(query, testsql.SeedTableColumns(seed))
	query = testsql.RewriteMapProjections(query)
	query = testsql.NestMapOrderBy(query)
	query = testsql.NestMapWhere(query)
	return query, queryArgs, testsql.ProjectionCount(query)
}

// scanDecodedRows drains rows into colCount-wide decoded cells.
//
// It scans into *interface{} so it receives the chdb-go driver's native Go
// value (string, int64, float64, time.Time, []byte) per
// chdb/driver/parquet.go's switch table. This sidesteps rows.ColumnTypes()
// (which panics on Map columns per the chDB driver probe).
func scanDecodedRows(t *testing.T, rows *sql.Rows, colCount int, rawStrings bool) [][]any {
	t.Helper()
	var got [][]any
	for rows.Next() {
		cells := make([]any, colCount)
		ptrs := make([]any, colCount)
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan: %v", err)
		}
		row := make([]any, colCount)
		for i, v := range cells {
			row[i] = DecodeCell(v, rawStrings)
		}
		got = append(got, row)
	}
	if err := testsql.TolerantRowsErr(rows.Err()); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	return got
}

// formatExpectedRows renders a row set in the canonical TXTAR
// `expected_rows:` shape: outer `[`/`]` on their own lines, each row
// on its own line indented with two spaces, cells rendered compact-JSON
// with `, ` separators (matching the byte shape every hand-authored
// fixture in test/spec/{promql,logql,traceql}/ pins).
//
// We don't lean on `json.Marshal` for the row itself because the
// stdlib produces no-space separators (`","`), so manual fixtures and
// regenerated ones would drift by whitespace alone. Each cell flows
// through json.Marshal individually, then we join with `, `.
func formatExpectedRows(rows [][]any) string {
	if len(rows) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteString("[\n")
	for i, row := range rows {
		b.WriteString("  [")
		for j, cell := range row {
			if j > 0 {
				b.WriteString(", ")
			}
			b.WriteString(formatExpectedCell(cell))
		}
		b.WriteByte(']')
		if i < len(rows)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("]")
	return b.String()
}

// formatExpectedCell renders one cell of an `expected_rows:` row.
// Maps render with spaces between key/value pairs (`{"k": "v", ...}`)
// to match the hand-authored fixture shape; everything else delegates
// to json.Marshal of the infSafe-wrapped value.
func formatExpectedCell(v any) string {
	if m, ok := v.(map[string]any); ok {
		return formatExpectedMap(m)
	}
	raw, err := json.Marshal(infSafe(v))
	if err != nil {
		return fmt.Sprintf(`"<json err: %v>"`, err)
	}
	return string(raw)
}

// formatExpectedMap renders a JSON object with deterministic key order
// (`sort.Strings`) and `, ` separators between pairs and `: ` between
// keys/values, matching the hand-authored fixture style. Used only by
// the GOLDEN_UPDATE regeneration path; the read path goes through
// `json.Unmarshal` which is whitespace-insensitive.
func formatExpectedMap(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		raw, err := json.Marshal(k)
		if err != nil {
			raw = fmt.Appendf(nil, `"<json err: %v>"`, err)
		}
		b.Write(raw)
		b.WriteString(": ")
		b.WriteString(formatExpectedCell(m[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// sortRows canonicalises a result set by sorting rows in-place on the
// JSON encoding of their cells. The encoding is deterministic for the
// types the runner emits (string, float64, bool, nil, []any,
// map[string]any), so any two row sets that compare set-equal end up
// with identical post-sort orderings.
func sortRows(rows [][]any) {
	sort.Slice(rows, func(i, j int) bool {
		return mustJSON(rows[i]) < mustJSON(rows[j])
	})
}

// DecodeCell turns a chdb-go driver-native value into the Go value
// used for comparison. The driver hands back time.Time, int64,
// float64, bool, string, []byte — see chdb/driver/parquet.go's
// switch table.
//
// For Map columns we wrapped server-side in toJSONString(...), the
// driver returns a string; we try JSON-decode and fall back to the
// raw string. time.Time values are normalized to RFC3339Nano so
// fixture authors can write them as quoted strings.
//
// When rawStrings is true the JSON-decode pass on String/[]byte cells
// is skipped — the runner returns the raw string. Fixtures opt in
// via the `raw_strings:` section when they need to assert literal
// brace-prefixed payloads against the SQL output.
func DecodeCell(v any, rawStrings bool) any {
	switch x := v.(type) {
	case nil:
		return nil
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case []byte:
		if rawStrings {
			return string(x)
		}
		return decodeBytes(x)
	case string:
		if rawStrings {
			return x
		}
		return decodeString(x)
	default:
		return v
	}
}

func decodeBytes(b []byte) any {
	return decodeString(string(b))
}

func decodeString(s string) any {
	trim := strings.TrimSpace(s)
	if len(trim) > 0 && (trim[0] == '{' || trim[0] == '[') {
		var v any
		if err := json.Unmarshal([]byte(trim), &v); err == nil {
			return v
		}
	}
	return s
}

// Non-finite sample sentinels.
//
// JSON has no token for ±Inf or NaN, so `expected_rows:` encodes them as
// these strings and both the round-trip comparison (below) and the parity
// comparison (parity_chdb.go) read the same vocabulary. Keeping the
// spellings here, named, is what stops the two readers from drifting into
// disagreeing about what a fixture's cell means.
const (
	sentinelNaN     = "NaN"
	sentinelPosInf  = "+Inf"
	sentinelNegInf  = "-Inf"
	sentinelBareInf = "Inf" // accepted spelling of sentinelPosInf
)

// normalizeExpected walks a [][]any and coerces numeric cells to
// float64 so JSON-decoded numbers compare equal to scanned values.
func normalizeExpected(rows [][]any) [][]any {
	out := make([][]any, len(rows))
	for i, row := range rows {
		nr := make([]any, len(row))
		for j, v := range row {
			nr[j] = normalizeValue(v)
		}
		out[i] = nr
	}
	return out
}

func normalizeValue(v any) any {
	switch x := v.(type) {
	case int:
		return float64(x)
	case int8:
		return float64(x)
	case int16:
		return float64(x)
	case int32:
		return float64(x)
	case int64:
		return float64(x)
	case uint8:
		return float64(x)
	case uint16:
		return float64(x)
	case uint32:
		return float64(x)
	case uint64:
		return float64(x)
	case float32:
		return float64(x)
	case float64:
		// Non-finite floats normalize to the same string sentinels the
		// expected side uses (below). Comparing through strings — not
		// through math.NaN() — is load-bearing for NaN cells:
		// reflect.DeepEqual(math.NaN(), math.NaN()) is FALSE (IEEE NaN
		// inequality), so a NaN-valued fixture cell could never match
		// if both sides normalized to the float.
		switch {
		case math.IsNaN(x):
			return sentinelNaN
		case math.IsInf(x, +1):
			return sentinelPosInf
		case math.IsInf(x, -1):
			return sentinelNegInf
		}
		return x
	case string:
		// JSON cannot represent ±Inf / NaN natively (json.Unmarshal
		// would reject the bare tokens). Fixture authors encode them
		// as string sentinels in `expected_rows:`; canonicalise the
		// spelling so "Inf" and "+Inf" compare equal and the actual
		// side's float64 specials (normalized above) line up.
		switch x {
		case sentinelBareInf, sentinelPosInf:
			return sentinelPosInf
		case sentinelNegInf:
			return sentinelNegInf
		case sentinelNaN:
			return sentinelNaN
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, vv := range x {
			out[k] = normalizeValue(vv)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, vv := range x {
			out[i] = normalizeValue(vv)
		}
		return out
	default:
		return v
	}
}

func mustJSON(v any) string {
	// json.Marshal rejects non-finite float64 values; route them
	// through the same sentinel strings normalizeValue accepts on
	// the read path so sortRows can keep delegating to JSON
	// without per-call error handling for ±Inf / NaN cells.
	b, err := json.MarshalIndent(infSafe(v), "", "  ")
	if err != nil {
		return fmt.Sprintf("<json err: %v>", err)
	}
	return string(b)
}

// infSafe walks v and substitutes non-finite float64 values with the
// JSON-friendly string sentinels normalizeValue understands ("+Inf",
// "-Inf", "NaN"). Other types pass through unchanged. Used only by
// the mustJSON sort key — the cell values themselves are still
// compared via reflect.DeepEqual at full float64 precision.
func infSafe(v any) any {
	switch x := v.(type) {
	case float64:
		switch {
		case math.IsNaN(x):
			return sentinelNaN
		case math.IsInf(x, +1):
			return sentinelPosInf
		case math.IsInf(x, -1):
			return sentinelNegInf
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, vv := range x {
			out[k] = infSafe(vv)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, vv := range x {
			out[i] = infSafe(vv)
		}
		return out
	}
	return v
}

// chdbServerVersion is the chDB build's own version(), read once per process
// under chdbEngineMu.
var chdbServerVersion *chopt.Version

// chdbAnalyzerClause returns the SETTINGS clause that runs a fixture's query
// under the analyzer cerberus's engine chooses for chDB's own build, or "".
//
// The engine stamps enable_analyzer=0 on a plan reaching the native-histogram
// machinery unless the server build withholds it: the analyzer is mandatory
// there (chopt.AnalyzerMandatory) or runs those plans faster
// (chopt.NativeHistogramAnalyzerFaster). A fixture's `-- settings --` section
// is spec.FormatQuerySettings's read-out of that stamp, resolved with both of
// those build facts at their zero value, which keeps the stamp. This resolves
// the same two facts for the chDB build actually running, through the same
// chopt predicates the engine's fleet probe uses, and applies the recorded
// enable_analyzer=0 only when that build keeps the stamp. A recorded section
// is therefore never replayed on a build the engine would not stamp.
func chdbAnalyzerClause(t *testing.T, db *sql.DB, c *Case) string {
	t.Helper()
	recorded, _ := c.Section("settings")
	if !slices.Contains(strings.Split(recorded, "\n"), "enable_analyzer=0") {
		return ""
	}
	if chdbServerVersion == nil {
		var raw string
		if err := db.QueryRow("SELECT version()").Scan(&raw); err != nil {
			t.Fatalf("read chDB version: %v", err)
		}
		v, ok := chopt.ParseVersion(raw)
		if !ok {
			t.Fatalf("chDB version %q does not parse", raw)
		}
		chdbServerVersion = &v
	}
	if chopt.AnalyzerMandatory(*chdbServerVersion) || chopt.NativeHistogramAnalyzerFaster(*chdbServerVersion) {
		return ""
	}
	return " SETTINGS enable_analyzer=0"
}
