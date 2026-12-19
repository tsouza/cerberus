//go:build chdb

// chDB-backed correctness proof for cerberus issue #2829 (Loki's `limit`
// pushed into a real SQL `ORDER BY Timestamp {DESC|ASC} LIMIT N`).
//
// Every pipeline stage runs in the SQL, so for every pipeline shape SQL
// truncating the result set is IDENTICAL to the decode-everything-then-
// Go-clamp path — see TestLimitPushdown_SafeShapes_IdenticalToGoOnlyClamp_ChDB,
// which runs the SAME query through the SAME buildRangeData post-processing
// pipeline twice — once against a plan with no SQL Limit and once against
// the pushed-down plan — and asserts the two *QueryData results are deeply
// equal.
package loki

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/schema"
)

// limitPushdownLogsDDL is the otel_logs projection the log-line
// wrap-projection (internal/logql/lang.go's ProjectSamples) always
// selects — Body, LogAttributes, ResourceAttributes, SeverityNumber,
// SeverityText, Timestamp — regardless of which columns the query itself
// touches, so every column has to exist even for the bare-selector case. `__error__`
// rides as an ordinary ResourceAttributes key in the unsafe-shape test —
// see its doc comment for why that is a faithful, not contrived, way to
// exercise [FiltersErrorLabel]'s SQL-fallback path.
const limitPushdownLogsDDL = `CREATE TABLE otel_logs (
    Timestamp DateTime64(9),
    Body String,
    SeverityText LowCardinality(String) DEFAULT '',
    SeverityNumber UInt8 DEFAULT 0,
    ResourceAttributes Map(String, String),
    LogAttributes Map(String, String)
) ENGINE = Memory;`

// newLimitPushdownEngine seeds ddl into a fresh chDB instance and returns
// an engine.Engine wired exactly like [New] wires Handler.Engine, so the
// plan lifecycle (wrap-projection, optimize, emit, execute) this test
// drives is the same one production traffic runs.
func newLimitPushdownEngine(t *testing.T, ddl string) *engine.Engine {
	t.Helper()
	c := chclienttest.NewChDB(t)
	c.Seed(t, ddl)
	h := New(c, schema.DefaultOTelLogs(), nil)
	return h.Engine
}

// insertRows renders n INSERT rows (one per second starting at start,
// each row's timestamp unique — sidestepping the tie-break
// non-determinism [clampLogRows]'s doc comment already flags as
// pre-existing, CH's natural row order for equal sort keys being
// unspecified, which would otherwise confound a byte-identical-output
// assertion with a question this change does not touch) and returns the
// full DDL+INSERT statement seedable via chclienttest.
func insertRows(n int, start time.Time, attrs func(i int) map[string]string, body func(i int) string) string {
	const tsFmt = "2006-01-02 15:04:05.000000000"
	var stmt strings.Builder
	stmt.WriteString(limitPushdownLogsDDL + "\nINSERT INTO otel_logs (Timestamp, Body, ResourceAttributes) VALUES\n")
	for i := range n {
		ts := start.Add(time.Duration(i) * time.Second).Format(tsFmt)
		var m strings.Builder
		m.WriteString("map(")
		first := true
		for k, v := range attrs(i) {
			if !first {
				m.WriteString(", ")
			}
			first = false
			fmt.Fprintf(&m, "'%s', '%s'", k, v)
		}
		m.WriteString(")")
		if i > 0 {
			stmt.WriteString(",\n")
		}
		fmt.Fprintf(&stmt, "    (toDateTime64('%s', 9), '%s', %s)", ts, body(i), m.String())
	}
	return stmt.String() + ";"
}

// TestLimitPushdown_SafeShapes_IdenticalToGoOnlyClamp_ChDB is the primary
// correctness proof for the shapes this PR pushes a SQL Limit for: for
// each of a bare stream selector and a pipeline whose only stages lower
// to real SQL predicates, decoding the FULL matching window and
// Go-clamping (the [logql.Lang.LogLineLimit] == 0 plan) produces the
// EXACT SAME [QueryData] as letting SQL truncate to the request's limit
// first (LogLineLimit == N) and then running the identical
// [buildRangeData] post-processing on the smaller row set.
//
// Falsifiability: if a stage could still drop a row after the SQL ran,
// the two paths would disagree whenever a dropped-and-not-yet-decoded row would have
// displaced a kept one inside the requested limit — this test's window
// (200 rows, limit 10) gives that scenario ample room to manifest.
func TestLimitPushdown_SafeShapes_IdenticalToGoOnlyClamp_ChDB(t *testing.T) {
	const (
		seedRows = 200
		limit    = 10
	)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Duration(seedRows) * time.Second)
	s := schema.DefaultOTelLogs()

	cases := []struct {
		name  string
		query string
		body  func(i int) string
		attrs func(i int) map[string]string
	}{
		{
			name:  "bare stream selector",
			query: `{app="x"}`,
			body:  func(i int) string { return fmt.Sprintf("line %d", i) },
			attrs: func(i int) map[string]string { return map[string]string{"app": "x"} },
		},
		{
			name:  "line filter",
			query: `{app="x"} |= "even"`,
			body: func(i int) string {
				if i%2 == 0 {
					return fmt.Sprintf("line %d even", i)
				}
				return fmt.Sprintf("line %d odd", i)
			},
			attrs: func(i int) map[string]string { return map[string]string{"app": "x"} },
		},
		{
			name:  "json parser + label filter on an extracted key",
			query: `{app="x"} | json | status="200"`,
			body: func(i int) string {
				status := "500"
				if i%3 == 0 {
					status = "200"
				}
				return fmt.Sprintf(`{"status":"%s"}`, status)
			},
			attrs: func(i int) map[string]string { return map[string]string{"app": "x"} },
		},
		{
			name:  "pattern parser, no downstream error filter",
			query: `{app="x"} | pattern "<lvl> <_>"`,
			body:  func(i int) string { return fmt.Sprintf("info line-%d", i) },
			attrs: func(i int) map[string]string { return map[string]string{"app": "x"} },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ddl := insertRows(seedRows, start, tc.attrs, tc.body)
			eng := newLimitPushdownEngine(t, ddl)

			expr, err := logql.ParseExprPermissive(tc.query)
			if err != nil {
				t.Fatalf("ParseExprPermissive(%q): %v", tc.query, err)
			}

			ctx := context.Background()
			langFull := &logql.Lang{Schema: s, Start: start, End: end}
			langPushed := &logql.Lang{Schema: s, Start: start, End: end, LogLineLimit: limit, LogLineBackward: true}

			resFull, err := eng.Query(ctx, langFull, tc.query)
			if err != nil {
				t.Fatalf("Query (no limit pushed): %v", err)
			}
			resPushed, err := eng.Query(ctx, langPushed, tc.query)
			if err != nil {
				t.Fatalf("Query (limit pushed): %v", err)
			}

			// Anti-vacuous: the pushed plan must actually have asked
			// ClickHouse to truncate — otherwise a byte-identical result
			// would be trivially true regardless of whether the pushdown
			// logic works at all.
			if len(resFull.Samples) <= limit {
				t.Fatalf("fixture too small to be a meaningful check: full window returned %d rows, want > %d", len(resFull.Samples), limit)
			}
			if len(resPushed.Samples) != limit {
				t.Errorf("SQL-pushed query returned %d rows, want exactly %d (SQL should have truncated) — pushdown did not actually engage", len(resPushed.Samples), limit)
			}

			dataFull, err := buildRangeData(expr, resFull.Samples, start, end, time.Minute, s, limit, directionBackward, false)
			if err != nil {
				t.Fatalf("buildRangeData (full decode + Go clamp): %v", err)
			}
			dataPushed, err := buildRangeData(expr, resPushed.Samples, start, end, time.Minute, s, limit, directionBackward, false)
			if err != nil {
				t.Fatalf("buildRangeData (SQL-pushed + Go clamp): %v", err)
			}

			if !reflect.DeepEqual(dataFull, dataPushed) {
				t.Errorf("shape %q: SQL-pushed result diverges from the decode-everything-then-Go-clamp result\nfull:   %#v\npushed: %#v", tc.name, dataFull, dataPushed)
			}
		})
	}
}

// countStreamEntries sums the entry count across every stream in a
// streams-shaped *QueryData, so the two paths above can be compared by a
// single scalar without caring about incidental stream grouping.
func countStreamEntries(t *testing.T, data *QueryData) int {
	t.Helper()
	streams, ok := data.Result.([]Stream)
	if !ok {
		t.Fatalf("QueryData.Result = %T, want []Stream", data.Result)
	}
	n := 0
	for _, s := range streams {
		n += len(s.Values)
	}
	return n
}
