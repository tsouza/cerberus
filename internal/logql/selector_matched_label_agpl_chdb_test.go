//go:build chdb_agpl_oracle

package logql

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	_ "github.com/chdb-io/chdb-go/chdb/driver"

	"github.com/tsouza/cerberus/internal/chsql"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// matchedLabelRowTime is the timestamp of the one row each case seeds,
// and matchedLabelEvalTime the instant the reference engine counts the
// answered lines at: one minute later, inside matchedLabelRange.
var (
	matchedLabelRowTime  = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	matchedLabelEvalTime = matchedLabelRowTime.Add(time.Minute)
)

// matchedLabelRange is the range the reference engine counts over. It
// only has to cover the one seeded row.
const matchedLabelRange = "[1h]"

// TestSelectorAnswersStreamsCarryingTheMatchedLabel asks, for every
// top-level OTel-CH column a stream matcher reads ([resourceFallbackColumn]),
// a log query whose selector matches a row that carries the value in the
// column alone, and hands the streams cerberus answers to the real Loki
// engine under the same selector.
//
// Loki answers a selector only with streams whose labels the selector
// matches, so applying the selector to its own answer keeps every line.
// Cerberus's answer must be closed the same way: the reference engine,
// counting the lines the selector selects from that answer, must count
// every one of them. A stream answered without the label the selector
// matched (the row's ResourceAttributes do not carry it) is a stream Loki
// never answers, and the reference engine drops its line.
//
// The reference sees only the streams cerberus answered, never the
// table: it cannot be shown the top-level columns, and the property
// checked is about the answer's labels, not about which rows match.
//
// Each selector is asked alone and under a `| drop` that removes
// detected_level from every row, or from the rows it matches: the level
// shares a map with the matched labels, and dropping it must keep them.
func TestSelectorAnswersStreamsCarryingTheMatchedLabel(t *testing.T) {
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.Exec("CREATE OR REPLACE TABLE otel_logs (" +
		"Timestamp DateTime64(9), Body String, " +
		"SeverityText LowCardinality(String) DEFAULT '', SeverityNumber Int32 DEFAULT 0, " +
		"ScopeName String DEFAULT '', ScopeVersion String DEFAULT '', " +
		"TraceId String DEFAULT '', SpanId String DEFAULT '', TraceFlags UInt8 DEFAULT 0, " +
		"ServiceName String DEFAULT '', " +
		"ResourceAttributes Map(String,String), LogAttributes Map(String,String)" +
		") ENGINE = Memory"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec("INSERT INTO otel_logs "+
		"(Timestamp, Body, SeverityText, SeverityNumber, ScopeName, ScopeVersion, "+
		" TraceId, SpanId, TraceFlags, ServiceName, ResourceAttributes) VALUES "+
		"(?, 'a', 'INFO', 9, 'scope', 'v1', 'abc', 'def', 1, 'api', map('job', 'api'))",
		matchedLabelRowTime); err != nil {
		t.Fatalf("seed: %v", err)
	}

	s := schema.DefaultOTelLogs()
	cases := []struct{ label, value string }{
		{s.SeverityColumn, "INFO"},
		{s.SeverityNumberColumn, "9"},
		{s.ScopeNameColumn, "scope"},
		{s.ScopeVersionColumn, "v1"},
		{s.TraceIDColumn, "abc"},
		{s.SpanIDColumn, "def"},
		{s.TraceFlagsColumn, "1"},
		{"service_name", "api"},
	}
	for _, tc := range cases {
		if col := resourceFallbackColumn(s, tc.label); col == "" {
			t.Fatalf("%q is not a hoisted top-level column on the default schema — "+
				"the case list has drifted from resourceFallbackColumn", tc.label)
		}
		// An equality, and a regular expression that the value matches:
		// the label a stream carries is the value the matcher read,
		// whichever operator read it.
		for _, selector := range []string{
			`{` + tc.label + `="` + tc.value + `"}`,
			`{job="api", ` + tc.label + `=~"` + tc.value + `.*"}`,
		} {
			for _, stage := range []string{``, ` | drop detected_level`, ` | drop detected_level="info"`} {
				query := selector + stage
				t.Run(query, func(t *testing.T) {
					streams := answeredStreams(t, db, s, query)
					if len(streams) == 0 {
						t.Fatalf("%s answered no line; the seeded row carries %s=%q in its column",
							query, tc.label, tc.value)
					}
					assertSelectorKeepsEveryLine(t, selector, query, streams)
				})
			}
		}
	}
}

// assertSelectorKeepsEveryLine hands streams, cerberus's answer to query,
// to the reference engine and requires selector to select every line.
func assertSelectorKeepsEveryLine(t *testing.T, selector, query string, streams []oracle.Stream) {
	t.Helper()
	got, err := oracle.Evaluate(t, streams, oracle.Query{
		Expr:  `sum(count_over_time(` + selector + matchedLabelRange + `))`,
		Start: matchedLabelEvalTime,
		End:   matchedLabelEvalTime,
	})
	if err != nil {
		t.Fatalf("reference engine: %v", err)
	}
	var kept float64
	for _, r := range got {
		kept += r.Value
	}
	if want := float64(countEntries(streams)); kept != want {
		t.Fatalf("%s: the reference engine selects %v of the %v line(s) cerberus answered; "+
			"the rest are answered under labels the selector does not match: %v",
			query, kept, want, streams)
	}
}

// answeredStreams lowers query as a log query, runs it, and groups
// the rows into the streams the answer carries: one per label set.
func answeredStreams(t *testing.T, db *sql.DB, s schema.Logs, query string) []oracle.Stream {
	t.Helper()
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", query, err)
	}
	plan, err := Lower(context.Background(), expr, s)
	if err != nil {
		t.Fatalf("Lower(%q): %v", query, err)
	}
	sqlStr, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit(%q): %v", query, err)
	}
	// The Map column is read as JSON text: chdb-go's native Map scan
	// panics inside its parquet reader.
	rows, err := db.Query("SELECT `"+LogLineColumn+"`, toJSONString(`"+sampleAttributesCol+"`), "+
		"toUnixTimestamp64Milli(`"+sampleTimeUnixCol+"`) FROM ("+sqlStr+")", args...)
	if err != nil {
		t.Fatalf("%s: run: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	byLabels := map[string]*oracle.Stream{}
	var order []string
	for rows.Next() {
		var line, attrs string
		var ts int64
		if err := rows.Scan(&line, &attrs, &ts); err != nil {
			t.Fatalf("%s: scan: %v", query, err)
		}
		lbls := map[string]string{}
		if err := json.Unmarshal([]byte(attrs), &lbls); err != nil {
			t.Fatalf("%s: decode labels %q: %v", query, attrs, err)
		}
		if _, ok := byLabels[attrs]; !ok {
			byLabels[attrs] = &oracle.Stream{Labels: lbls}
			order = append(order, attrs)
		}
		byLabels[attrs].Entries = append(byLabels[attrs].Entries, oracle.Entry{TMillis: ts, Line: line})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: rows: %v", query, err)
	}
	out := make([]oracle.Stream, 0, len(order))
	for _, key := range order {
		out = append(out, *byLabels[key])
	}
	return out
}

func countEntries(streams []oracle.Stream) int {
	n := 0
	for _, s := range streams {
		n += len(s.Entries)
	}
	return n
}
