//go:build integration

package ddl_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/testcontainers/testcontainers-go"
	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// materializeTTL forces immediate application of every TTL rule on table —
// table-level AND column-level — via `ALTER TABLE ... MATERIALIZE TTL`,
// deliberately NOT `OPTIMIZE TABLE ... FINAL`. Verified directly against a
// real ClickHouse 25.9 server: `OPTIMIZE ... FINAL` against a table where a
// data-skipping index depends on a column that also carries a column TTL
// (idx_lower_body + a Body TTL is exactly this shape) reliably raises a
// client-visible `Code: 10. NOT_FOUND_COLUMN_IN_BLOCK` error — reproduced
// on a minimal two-column table carrying only that combination, so it is
// not specific to this test's schema, and independent of whether the
// affected partition genuinely has merge work pending (it recurs on a
// retry). The underlying data is unaffected either way (a plain SELECT
// after the OPTIMIZE error still shows correct post-TTL values), but
// MATERIALIZE TTL is both the semantically precise statement (it targets
// exactly the TTL rules) and the one that completes without this error —
// see docs/operations.md's "Materializing a column TTL on existing parts".
//
// `SETTINGS mutations_sync = 1` is REQUIRED, not cosmetic: like every
// ALTER-driven mutation, MATERIALIZE TTL queues asynchronous background
// work and returns as soon as it is queued, not once it is applied — an
// immediate SELECT right after a bare MATERIALIZE TTL is a genuine race
// (this surfaced as a real, environment-dependent CI failure: the assert
// below saw the pre-TTL data on a slower/busier runner despite passing
// reliably on a faster one). `mutations_sync = 1` blocks the ALTER itself
// until the local replica's mutation completes, making the following
// SELECT deterministic — verified directly against a real ClickHouse 25.9
// server on this exact index+TTL combination.
func materializeTTL(ctx context.Context, t *testing.T, conn driver.Conn, database, table string) {
	t.Helper()
	if err := conn.Exec(ctx, fmt.Sprintf(
		"ALTER TABLE %s.%s MATERIALIZE TTL SETTINGS mutations_sync = 1", database, table,
	)); err != nil {
		t.Fatalf("ALTER TABLE %s.%s MATERIALIZE TTL: %v", database, table, err)
	}
}

// bodyLengthsByTraceID returns length(Body) keyed by TraceId, for the logs
// table's column-TTL assertions below.
func bodyLengthsByTraceID(ctx context.Context, t *testing.T, conn driver.Conn, database string) map[string]int64 {
	t.Helper()
	rows, err := conn.Query(ctx, fmt.Sprintf(
		"SELECT TraceId, toInt64(length(Body)) FROM %s.otel_logs", database,
	))
	if err != nil {
		t.Fatalf("query Body lengths: %v", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var traceID string
		var n int64
		if err := rows.Scan(&traceID, &n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[traceID] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	return out
}

// TestApply_LogsBodyColumnTTL is the end-to-end proof for the FIRST central
// design question cerberus issue #2769 left unresolved: whether
// `MODIFY COLUMN ... TTL` is accepted on Body — which carries the
// idx_lower_body tokenbf_v1 skip index — without dropping or recreating the
// index, and whether the table's `ttl_only_drop_parts=1` setting (baked
// into every auto-created table) blocks it. Neither question is answerable
// against chDB or a stubbed connection; only a real ClickHouse settles it.
func TestApply_LogsBodyColumnTTL(t *testing.T) {
	conn, database := startClickHouse(t)
	ctx := context.Background()

	const bodyTTL = 5 * time.Second
	cfg := ddl.Config{
		Database:  database,
		ColumnTTL: ddl.ColumnTTL{LogsBody: bodyTTL},
	}
	if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Logs}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	createSQL := createTableQuery(ctx, t, conn, database, "otel_logs")
	if !strings.Contains(createSQL, "idx_lower_body") {
		t.Fatalf("idx_lower_body missing from otel_logs after the Body column TTL ALTER — an indexed column's index must survive untouched:\n%s", createSQL)
	}
	if !strings.Contains(createSQL, "TTL toDateTime(Timestamp) + toIntervalSecond(5)") {
		t.Fatalf("Body column TTL clause missing from otel_logs:\n%s", createSQL)
	}
	if !strings.Contains(createSQL, "ttl_only_drop_parts = 1") {
		t.Fatalf("precondition failed: otel_logs lost its ttl_only_drop_parts=1 setting — this test could not tell the two apart:\n%s", createSQL)
	}

	// One row old enough for Body to have expired (Timestamp far in the
	// past) and one row that can never cross the TTL boundary during this
	// test (Timestamp far in the FUTURE) — using a future timestamp for
	// the "fresh" row avoids any wall-clock race between the INSERT and
	// the MATERIALIZE TTL below.
	insert := fmt.Sprintf(`
		INSERT INTO %s.otel_logs (Timestamp, TraceId, SpanId, SeverityNumber, ServiceName, Body)
		VALUES
		  (now() - INTERVAL 1 HOUR, 'trace-old', 'span-old', 9, 'svc', 'expired body text with keyword banana'),
		  (now() + INTERVAL 1 HOUR, 'trace-new', 'span-new', 9, 'svc', 'fresh body text with keyword banana')
	`, database)
	if err := conn.Exec(ctx, insert); err != nil {
		t.Fatalf("insert: %v", err)
	}

	materializeTTL(ctx, t, conn, database, "otel_logs")

	lengths := bodyLengthsByTraceID(ctx, t, conn, database)
	if got := lengths["trace-old"]; got != 0 {
		t.Errorf("expired row's Body length = %d, want 0 (the column TTL should have cleared it)", got)
	}
	if got := lengths["trace-new"]; got == 0 {
		t.Errorf("fresh row's Body length = 0, want > 0 (the column TTL should not have touched it)")
	}

	// Re-materializing the index after the TTL has cleared the expired
	// row's Body must still succeed — the index stays consistent, not
	// stale or corrupted, after a column TTL fires on the column it
	// indexes.
	if err := conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.otel_logs MATERIALIZE INDEX idx_lower_body", database)); err != nil {
		t.Fatalf("MATERIALIZE INDEX after TTL expiry: %v", err)
	}

	// A query filtering through idx_lower_body after expiry must return
	// exactly the fresh row: the expired row's Body is now empty, so it
	// correctly drops out of the match — proof that the index itself
	// stays correct, not that cerberus's own read path is parity-safe
	// (that is internal/api/loki's separate HeaderBodyTTLWindow
	// mitigation, covered by its own unit tests).
	var traceID string
	if err := conn.QueryRow(ctx, fmt.Sprintf(
		"SELECT TraceId FROM %s.otel_logs WHERE lower(Body) LIKE '%%banana%%'", database,
	)).Scan(&traceID); err != nil {
		t.Fatalf("query through idx_lower_body after TTL expiry: %v", err)
	}
	if traceID != "trace-new" {
		t.Errorf("query through idx_lower_body after TTL expiry: got TraceId=%q, want trace-new", traceID)
	}
}

// nestedTTLRow is one otel_traces span's Nested subcolumns, rendered by
// ClickHouse's toString so a wiped, shifted or resized array shows up as a
// plain string mismatch. eventsTimestamp renders whether each event
// timestamp still equals the span's own.
type nestedTTLRow struct {
	eventsName      string
	eventsAttrs     string
	eventsTimestamp string
	linksTraceID    string
	linksSpanID     string
	linksTraceState string
	linksAttrs      string
}

// nestedTTLOldSpans / nestedTTLNewSpans are INSERT VALUES rows for
// otel_traces: two spans whose Timestamp lies age in the past (a ClickHouse
// INTERVAL), and two whose Timestamp lies hours in the future so no column
// TTL can expire them during a test. The spans carry different event and
// link counts, so a size written into a Nested block's shared sizes stream
// for the wrong span shows up as a length mismatch in a sibling subcolumn.
func nestedTTLOldSpans(age string) string {
	return strings.ReplaceAll(`
		  (now() - AGE, 'trace-a-old', 'span-a', 'svc', 'op', 100,
		   [now() - AGE, now() - AGE], ['ev-a1', 'ev-a2'], [map('msg', 'a1'), map('msg', 'a2')],
		   ['lt-a1'], ['ls-a1'], ['st-a1'], [map('k', 'a1')]),
		  (now() - AGE, 'trace-c-old', 'span-c', 'svc', 'op', 300,
		   [now() - AGE], ['ev-c1'], [map('msg', 'c1')],
		   ['lt-c1', 'lt-c2', 'lt-c3'], ['ls-c1', 'ls-c2', 'ls-c3'], ['st-c1', 'st-c2', 'st-c3'], [map('k', 'c1'), map('k', 'c2'), map('k', 'c3')])`,
		"AGE", age)
}

const nestedTTLNewSpans = `
		  (now() + INTERVAL 1 HOUR, 'trace-b-new', 'span-b', 'svc', 'op', 200,
		   [now() + INTERVAL 1 HOUR], ['ev-b1'], [map('msg', 'b1')],
		   ['lt-b1', 'lt-b2'], ['ls-b1', 'ls-b2'], ['st-b1', 'st-b2'], [map('k', 'b1'), map('k', 'b2')]),
		  (now() + INTERVAL 2 HOUR, 'trace-d-new', 'span-d', 'svc', 'op', 400,
		   [now() + INTERVAL 2 HOUR, now() + INTERVAL 2 HOUR, now() + INTERVAL 2 HOUR], ['ev-d1', 'ev-d2', 'ev-d3'], [map('msg', 'd1'), map('msg', 'd2'), map('msg', 'd3')],
		   ['lt-d1'], ['ls-d1'], ['st-d1'], [map('k', 'd1')])`

// nestedTTLIntactRows is every span of nestedTTLOldSpans and
// nestedTTLNewSpans exactly as inserted.
func nestedTTLIntactRows() map[string]nestedTTLRow {
	return map[string]nestedTTLRow{
		"trace-a-old": {
			eventsName: "['ev-a1','ev-a2']", eventsAttrs: "[{'msg':'a1'},{'msg':'a2'}]", eventsTimestamp: "[1,1]",
			linksTraceID: "['lt-a1']", linksSpanID: "['ls-a1']", linksTraceState: "['st-a1']", linksAttrs: "[{'k':'a1'}]",
		},
		"trace-b-new": {
			eventsName: "['ev-b1']", eventsAttrs: "[{'msg':'b1'}]", eventsTimestamp: "[1]",
			linksTraceID: "['lt-b1','lt-b2']", linksSpanID: "['ls-b1','ls-b2']", linksTraceState: "['st-b1','st-b2']",
			linksAttrs: "[{'k':'b1'},{'k':'b2'}]",
		},
		"trace-c-old": {
			eventsName: "['ev-c1']", eventsAttrs: "[{'msg':'c1'}]", eventsTimestamp: "[1]",
			linksTraceID: "['lt-c1','lt-c2','lt-c3']", linksSpanID: "['ls-c1','ls-c2','ls-c3']",
			linksTraceState: "['st-c1','st-c2','st-c3']", linksAttrs: "[{'k':'c1'},{'k':'c2'},{'k':'c3'}]",
		},
		"trace-d-new": {
			eventsName: "['ev-d1','ev-d2','ev-d3']", eventsAttrs: "[{'msg':'d1'},{'msg':'d2'},{'msg':'d3'}]",
			eventsTimestamp: "[1,1,1]",
			linksTraceID:    "['lt-d1']", linksSpanID: "['ls-d1']", linksTraceState: "['st-d1']", linksAttrs: "[{'k':'d1'}]",
		},
	}
}

// wideTracesSettings forces every otel_traces part to the Wide format.
var wideTracesSettings = []schema.KV{
	{Key: "min_bytes_for_wide_part", Value: 0},
	{Key: "min_rows_for_wide_part", Value: 0},
}

// insertNestedTTLSpans inserts INSERT VALUES rows built from
// nestedTTLOldSpans / nestedTTLNewSpans into database.otel_traces.
func insertNestedTTLSpans(ctx context.Context, t *testing.T, conn driver.Conn, database, values string) {
	t.Helper()
	insert := fmt.Sprintf(`
		INSERT INTO %s.otel_traces
		  (Timestamp, TraceId, SpanId, ServiceName, SpanName, Duration,
		   `+"`Events.Timestamp`, `Events.Name`, `Events.Attributes`,"+`
		   `+"`Links.TraceId`, `Links.SpanId`, `Links.TraceState`, `Links.Attributes`"+`)
		VALUES %s`, database, values)
	if err := conn.Exec(ctx, insert); err != nil {
		t.Fatalf("insert: %v", err)
	}
}

// assertWideParts fails unless every active otel_traces part is Wide: only a
// Wide part stores the Nested block's shared sizes stream a pre-fix server
// corrupts, so a Compact part would hide the corruption.
func assertWideParts(ctx context.Context, t *testing.T, conn driver.Conn, database string) {
	t.Helper()
	var parts, wide uint64
	if err := conn.QueryRow(
		ctx,
		"SELECT count(), countIf(part_type = 'Wide') FROM system.parts WHERE database = ? AND table = 'otel_traces' AND active",
		database,
	).Scan(&parts, &wide); err != nil {
		t.Fatalf("read otel_traces part types: %v", err)
	}
	if parts == 0 || wide != parts {
		t.Fatalf("otel_traces has %d active parts, %d of them Wide; want every part Wide", parts, wide)
	}
}

// assertNestedTTLRows compares every span's Nested subcolumns against want.
func assertNestedTTLRows(ctx context.Context, t *testing.T, conn driver.Conn, database, when string, want map[string]nestedTTLRow) {
	t.Helper()
	rows, err := conn.Query(ctx, fmt.Sprintf(
		"SELECT TraceId, toString(`Events.Name`), toString(`Events.Attributes`), "+
			"toString(arrayMap(x -> x = Timestamp, `Events.Timestamp`)), "+
			"toString(`Links.TraceId`), toString(`Links.SpanId`), toString(`Links.TraceState`), "+
			"toString(`Links.Attributes`) FROM %s.otel_traces",
		database,
	))
	if err != nil {
		t.Fatalf("query Nested subcolumns: %v", err)
	}
	defer rows.Close()
	got := map[string]nestedTTLRow{}
	for rows.Next() {
		var traceID string
		var r nestedTTLRow
		if err := rows.Scan(&traceID, &r.eventsName, &r.eventsAttrs, &r.eventsTimestamp,
			&r.linksTraceID, &r.linksSpanID, &r.linksTraceState, &r.linksAttrs); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got[traceID] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d spans %s, want %d: %+v", len(got), when, len(want), got)
	}
	for traceID, w := range want {
		g, ok := got[traceID]
		if !ok {
			t.Errorf("span %s missing %s", traceID, when)
			continue
		}
		if g != w {
			t.Errorf("span %s Nested subcolumns %s:\n got %+v\nwant %+v", traceID, when, g, w)
		}
	}
}

// waitPastColumnTTL waits until every old span is past a 5-second column TTL
// by the server's clock.
func waitPastColumnTTL(ctx context.Context, t *testing.T, conn driver.Conn, database string) {
	t.Helper()
	const (
		deadline = 30 * time.Second
		poll     = 500 * time.Millisecond
	)
	for start := time.Now(); ; time.Sleep(poll) {
		var live uint64
		if err := conn.QueryRow(ctx, fmt.Sprintf(
			"SELECT count() FROM %s.otel_traces WHERE TraceId LIKE '%%-old' AND toDateTime(Timestamp) + INTERVAL 5 SECOND >= now()",
			database,
		)).Scan(&live); err != nil {
			t.Fatalf("count old spans inside the column TTL: %v", err)
		}
		if live == 0 {
			return
		}
		if time.Since(start) > deadline {
			t.Fatalf("%d old spans still inside the column TTL after %s", live, deadline)
		}
	}
}

// eventsLinksColumnTTLClauses counts the column TTL clauses a 5-second
// TracesEventsLinks renders in otel_traces' CREATE statement.
func eventsLinksColumnTTLClauses(ctx context.Context, t *testing.T, conn driver.Conn, database string) int {
	t.Helper()
	return tableColumnTTLClauses(ctx, t, conn, database, "otel_traces")
}

// tableColumnTTLClauses counts the column TTL clauses a 5-second
// TracesEventsLinks renders in table's CREATE statement.
func tableColumnTTLClauses(ctx context.Context, t *testing.T, conn driver.Conn, database, table string) int {
	t.Helper()
	return strings.Count(createTableQuery(ctx, t, conn, database, table), "TTL toDateTime(Timestamp) + toIntervalSecond(5)")
}

// addEventsLinksColumnTTL puts the column TTL an earlier cerberus applied
// with TracesEventsLinks = 5s on table's Events.Attributes and
// Links.Attributes, and asserts both took.
func addEventsLinksColumnTTL(ctx context.Context, t *testing.T, conn driver.Conn, database, table string) {
	t.Helper()
	for _, col := range []string{"Events.Attributes", "Links.Attributes"} {
		if err := conn.Exec(ctx, fmt.Sprintf(
			"ALTER TABLE %s.%s MODIFY COLUMN `%s` Array(Map(LowCardinality(String), String)) "+
				"TTL toDateTime(Timestamp) + toIntervalSecond(5)",
			database, table, col,
		)); err != nil {
			t.Fatalf("add the column TTL on %s.%s: %v", table, col, err)
		}
	}
	if n := tableColumnTTLClauses(ctx, t, conn, database, table); n != 2 {
		t.Fatalf("%s carries %d column TTL clauses after adding them, want 2", table, n)
	}
}

// serverFleet reads the connected server's build and returns it as a fully
// read one-server fleet, the reading cerberus's fleet probe gives a
// single-node deployment, for ddl.Config.Fleet.
func serverFleet(ctx context.Context, t *testing.T, conn driver.Conn) (chopt.Version, func(context.Context) chopt.Fleet) {
	t.Helper()
	var raw string
	if err := conn.QueryRow(ctx, "SELECT version()").Scan(&raw); err != nil {
		t.Fatalf("read version: %v", err)
	}
	server, ok := chopt.ParseVersion(raw)
	if !ok {
		t.Fatalf("unparseable server version %q", raw)
	}
	return server, func(context.Context) chopt.Fleet {
		return chopt.Fleet{Versions: []chopt.Version{server}, Complete: true}
	}
}

// TestApply_TracesEventsLinksColumnTTL proves the traces Events.Attributes /
// Links.Attributes column TTL against a server carrying the Nested column
// TTL fix (chopt.NestedColumnTTLDefect): `ALTER TABLE ... MATERIALIZE TTL`
// turns an expired span's Events.Attributes / Links.Attributes into arrays of
// empty maps of the SAME length, and leaves every sibling subcolumn
// (Events.Name, Events.Timestamp, Links.TraceId, Links.SpanId,
// Links.TraceState) of every span — expired or not — exactly as inserted.
// The table is forced to Wide parts, and the test asserts it got them.
func TestApply_TracesEventsLinksColumnTTL(t *testing.T) {
	conn, database := startClickHouse(t)
	ctx := context.Background()
	server, fleet := serverFleet(ctx, t, conn)
	if !chopt.NestedColumnTTLSafe(server) {
		t.Fatalf("server %s lacks the Nested column TTL fix; this test needs one that carries it", server)
	}

	const eventsLinksTTL = 5 * time.Second
	cfg := ddl.Config{
		Database:  database,
		ColumnTTL: ddl.ColumnTTL{TracesEventsLinks: eventsLinksTTL},
		Settings:  wideTracesSettings,
		Fleet:     fleet,
	}
	if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	createSQL := createTableQuery(ctx, t, conn, database, "otel_traces")
	for _, col := range []string{"Events.Attributes", "Links.Attributes"} {
		wantSubstr := fmt.Sprintf("`%s` Array(Map(LowCardinality(String), String))", col)
		if !strings.Contains(createSQL, wantSubstr) {
			t.Fatalf("otel_traces CREATE missing materialized Nested subcolumn %q:\n%s", wantSubstr, createSQL)
		}
	}
	if n := eventsLinksColumnTTLClauses(ctx, t, conn, database); n != 2 {
		t.Fatalf("otel_traces CREATE has %d column-TTL clauses reading toIntervalSecond(5), want 2 (Events.Attributes and Links.Attributes):\n%s", n, createSQL)
	}

	// Spans of both kinds in one INSERT, so they share a part wherever they
	// share a partition.
	insertNestedTTLSpans(ctx, t, conn, database, nestedTTLOldSpans("INTERVAL 1 MINUTE")+","+nestedTTLNewSpans)
	materializeTTL(ctx, t, conn, database, "otel_traces")
	assertWideParts(ctx, t, conn, database)

	// The expired spans' Attributes keep their length and hold empty maps;
	// every other subcolumn of every span is untouched.
	want := nestedTTLIntactRows()
	a, c := want["trace-a-old"], want["trace-c-old"]
	a.eventsAttrs, a.linksAttrs = "[{},{}]", "[{}]"
	c.eventsAttrs, c.linksAttrs = "[{}]", "[{},{},{}]"
	want["trace-a-old"], want["trace-c-old"] = a, c
	assertNestedTTLRows(ctx, t, conn, database, "after MATERIALIZE TTL", want)
}

// preFixImage is the last 26.8 release before the Nested column TTL fix
// (26.8.48.11): a pinned, immutable tag on a supported line.
const preFixImage = "clickhouse/clickhouse-server:26.8.47.5-alpine"

// startPreFixClickHouse starts preFixImage, with any further container
// options, asserts the server it got lacks the Nested column TTL fix, and
// returns its build as the fleet the deployment's probe would read.
func startPreFixClickHouse(t *testing.T, opts ...testcontainers.ContainerCustomizer) (driver.Conn, string, string, func(context.Context) chopt.Fleet) {
	t.Helper()
	conn, database := startClickHouseImage(t, preFixImage, opts...)
	server, fleet := serverFleet(context.Background(), t, conn)
	if chopt.NestedColumnTTLSafe(server) {
		t.Fatalf("server %s is not a pre-fix build; this test needs one", server)
	}
	return conn, database, server.String(), fleet
}

// TestApply_TracesEventsLinksColumnTTL_RefusedBeforeNestedTTLFix proves the
// refusal: with a fleet holding a server without the Nested column TTL fix,
// Apply refuses a non-zero TracesEventsLinks before it creates any traces
// table, naming the knob, the defect, the builds that carry the fix and the
// server's own build. A fleet the probe did not read in full is refused too.
// The logs schema applies alongside the refused traces schema, and a zero
// TracesEventsLinks applies the traces schema with no column TTL.
func TestApply_TracesEventsLinksColumnTTL_RefusedBeforeNestedTTLFix(t *testing.T) {
	conn, database, raw, fleet := startPreFixClickHouse(t)
	ctx := context.Background()

	cfg := ddl.Config{
		Database:  database,
		ColumnTTL: ddl.ColumnTTL{TracesEventsLinks: time.Hour},
		Fleet:     fleet,
	}
	err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces})
	if err == nil {
		t.Fatalf("Apply with TracesEventsLinks on ClickHouse %s succeeded; want a refusal", raw)
	}
	for _, want := range []string{
		"CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL",
		chopt.NestedColumnTTLDefect,
		chopt.NestedColumnTTLFixedVersions(),
		raw,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err, want)
		}
	}
	if tables := listTables(ctx, t, conn, database); len(tables) != 0 {
		t.Fatalf("refused Apply created tables %v; want none", tables)
	}

	// A fleet the probe did not read in full is refused as well, even when
	// every build it did read carries the fix.
	unread := cfg
	unread.Fleet = func(context.Context) chopt.Fleet {
		return chopt.Fleet{Versions: []chopt.Version{{Major: 26, Minor: 12}}, Complete: false}
	}
	if err := ddl.ApplyWithConfig(ctx, conn, unread, []ddl.Signal{ddl.Traces}); err == nil ||
		!strings.Contains(err.Error(), "not known") {
		t.Fatalf("Apply with a partly read fleet: err = %v; want the unknown-fleet refusal", err)
	}

	// The refusal holds back the traces schema alone: the logs schema in the
	// same apply is created.
	err = ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces, ddl.Logs})
	if err == nil || !strings.Contains(err.Error(), chopt.NestedColumnTTLDefect) {
		t.Fatalf("Apply traces and logs with TracesEventsLinks set: err = %v; want the Nested column TTL refusal", err)
	}
	if tables := listTables(ctx, t, conn, database); !slices.Contains(tables, "otel_logs") || slices.Contains(tables, "otel_traces") {
		t.Fatalf("Apply traces and logs under the refusal created %v; want otel_logs and no otel_traces", tables)
	}

	// With the knob at its zero default the traces schema applies, with no
	// column TTL on either Nested subcolumn.
	cfg.ColumnTTL.TracesEventsLinks = 0
	if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces}); err != nil {
		t.Fatalf("Apply traces with TracesEventsLinks = 0: %v", err)
	}
	if createSQL := createTableQuery(ctx, t, conn, database, "otel_traces"); strings.Contains(createSQL, "TTL toDateTime(Timestamp) + toInterval") {
		t.Fatalf("otel_traces carries a TTL with TracesEventsLinks = 0:\n%s", createSQL)
	}
}

// TestApply_RemovesEventsLinksColumnTTLBeforeNestedTTLFix proves the
// protective removal on a server without the Nested column TTL fix. The
// traces table of an existing deployment already carries the column TTL;
// Apply removes it whatever TracesEventsLinks says — with the knob set it
// removes it and still returns the refusal, with the knob at zero it removes
// it and succeeds — and a later Apply finds nothing to remove. Spans that
// that expire under the removed TTL after they are inserted, merged with live
// spans into one Wide part and put through MATERIALIZE TTL, keep every Nested
// subcolumn: on a pre-fix server the TTL left in place makes that mutation
// rewrite the Nested blocks' shared sizes from the emptied Attributes,
// wiping the expired spans' siblings and shifting elements into the live
// spans.
func TestApply_RemovesEventsLinksColumnTTLBeforeNestedTTLFix(t *testing.T) {
	conn, database, raw, fleet := startPreFixClickHouse(t)
	ctx := context.Background()

	// The table carries a row TTL, as a deployment with retention does, so
	// MATERIALIZE TTL below stays a valid statement once the column TTL is
	// gone; it is far longer than any span's age here.
	cfg := ddl.Config{
		Database: database,
		Settings: wideTracesSettings,
		TTL:      ddl.TTL{Traces: 30 * 24 * time.Hour},
		Fleet:    fleet,
	}
	if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// What an earlier cerberus applied with TracesEventsLinks = 5s.
	addColumnTTL := func() {
		t.Helper()
		addEventsLinksColumnTTL(ctx, t, conn, database, "otel_traces")
	}

	addColumnTTL()
	cfg.ColumnTTL.TracesEventsLinks = 5 * time.Second
	err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces})
	if err == nil || !strings.Contains(err.Error(), chopt.NestedColumnTTLDefect) {
		t.Fatalf("Apply with TracesEventsLinks on ClickHouse %s: err = %v; want the Nested column TTL refusal", raw, err)
	}
	if n := eventsLinksColumnTTLClauses(ctx, t, conn, database); n != 0 {
		t.Fatalf("refused Apply left %d column TTL clauses on otel_traces, want 0", n)
	}

	addColumnTTL()
	cfg.ColumnTTL.TracesEventsLinks = 0
	for range 2 {
		if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces}); err != nil {
			t.Fatalf("Apply with TracesEventsLinks = 0: %v", err)
		}
		if n := eventsLinksColumnTTLClauses(ctx, t, conn, database); n != 0 {
			t.Fatalf("Apply left %d column TTL clauses on otel_traces, want 0", n)
		}
	}

	// The old spans are inserted live and expire under the removed 5-second
	// TTL a few seconds later, before the merge and the mutation.
	insertNestedTTLSpans(ctx, t, conn, database, nestedTTLOldSpans("INTERVAL 2 SECOND"))
	insertNestedTTLSpans(ctx, t, conn, database, nestedTTLNewSpans)
	waitPastColumnTTL(ctx, t, conn, database)
	if err := conn.Exec(ctx, fmt.Sprintf("OPTIMIZE TABLE %s.otel_traces FINAL", database)); err != nil {
		t.Fatalf("OPTIMIZE TABLE otel_traces FINAL: %v", err)
	}
	materializeTTL(ctx, t, conn, database, "otel_traces")
	assertWideParts(ctx, t, conn, database)
	assertNestedTTLRows(ctx, t, conn, database, "after a merge and MATERIALIZE TTL", nestedTTLIntactRows())
}

// shardedTracesCluster is the <remote_servers> cluster the sharded test's
// server defines: one shard on the server itself, enough for the ON CLUSTER
// DDL and the Distributed wrapper DataShardCount > 1 renders to resolve.
const shardedTracesCluster = "cerberus_sharded"

// TestApply_RemovesEventsLinksColumnTTLFromShardLocalTable proves the
// removal under DataShardCount > 1, where the column TTL lives on the
// per-shard local table and otel_traces is a Distributed wrapper with no
// column TTL of its own. On a server without the Nested column TTL fix Apply
// finds the TTL on otel_traces_local and removes it ON CLUSTER, with the knob
// set (still refusing) and at zero; reading the wrapper would find nothing.
func TestApply_RemovesEventsLinksColumnTTLFromShardLocalTable(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "sharded.xml")
	server := strings.Replace(
		fmt.Sprintf(replicatedServerConfigTemplate, replicatedKeeperOperationTimeout.Milliseconds(),
			replicatedTestCluster, replicatedTestCluster),
		"    </remote_servers>",
		"        <"+shardedTracesCluster+">\n            <shard>\n                <replica>\n"+
			"                    <host>localhost</host>\n                    <port>9000</port>\n                </replica>\n"+
			"            </shard>\n        </"+shardedTracesCluster+">\n    </remote_servers>",
		1,
	)
	if err := os.WriteFile(cfgPath, []byte(server), 0o644); err != nil {
		t.Fatalf("write sharded config: %v", err)
	}
	conn, database, raw, fleet := startPreFixClickHouse(t, tcclickhouse.WithConfigFile(cfgPath))
	ctx := context.Background()

	const local = "otel_traces" + ddl.DataShardLocalSuffix
	cfg := ddl.Config{
		Database:       database,
		Cluster:        shardedTracesCluster,
		DataShardCount: 2,
		Fleet:          fleet,
	}
	if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if engine := createTableQuery(ctx, t, conn, database, "otel_traces"); !strings.Contains(engine, "ENGINE = Distributed") {
		t.Fatalf("premise: otel_traces is not a Distributed wrapper:\n%s", engine)
	}

	addEventsLinksColumnTTL(ctx, t, conn, database, local)
	cfg.ColumnTTL.TracesEventsLinks = 5 * time.Second
	err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces})
	if err == nil || !strings.Contains(err.Error(), chopt.NestedColumnTTLDefect) {
		t.Fatalf("Apply with TracesEventsLinks on ClickHouse %s: err = %v; want the Nested column TTL refusal", raw, err)
	}
	if n := tableColumnTTLClauses(ctx, t, conn, database, local); n != 0 {
		t.Fatalf("refused Apply left %d column TTL clauses on %s, want 0", n, local)
	}

	addEventsLinksColumnTTL(ctx, t, conn, database, local)
	cfg.ColumnTTL.TracesEventsLinks = 0
	if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces}); err != nil {
		t.Fatalf("Apply with TracesEventsLinks = 0: %v", err)
	}
	if n := tableColumnTTLClauses(ctx, t, conn, database, local); n != 0 {
		t.Fatalf("Apply left %d column TTL clauses on %s, want 0", n, local)
	}
}
