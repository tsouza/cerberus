//go:build chdb

package chsql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chdb-io/chdb-go/chdb"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	tql "github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/internal/traceql/ast"
	"github.com/tsouza/cerberus/test/perf/profile"
)

// compactFormDDL is the spans table with the event and link columns the
// event comparisons read.
const compactFormDDL = `CREATE TABLE otel_traces (
    Timestamp DateTime64(9), TraceId String, SpanId String, ParentSpanId String, SpanName String,
    SpanKind LowCardinality(String), ServiceName LowCardinality(String), ResourceAttributes Map(String, String),
    SpanAttributes Map(String, String), Duration Int64, StatusCode LowCardinality(String), StatusMessage String,
    ScopeName String, ScopeVersion String,
    Events Nested (Timestamp DateTime64(9), Name LowCardinality(String), Attributes Map(LowCardinality(String), String)),
    Links Nested (TraceId String, SpanId String, TraceState String, Attributes Map(LowCardinality(String), String))
) ENGINE = MergeTree ORDER BY (Timestamp, TraceId)`

// compactFormSpans is how many spans compactFormSeed writes, and
// compactFormPath how many of them make the first trace: a path, each span
// the parent of the next, deeper than a chain of compactFormOperands
// relations. The rest make the second trace: a root over siblings.
const (
	compactFormSpans = 48
	compactFormPath  = 44
)

// compactFormSeed writes compactFormSpans spans in the search window whose
// fields take values across the literals the queries of compactFormQueries
// compare them with, so a span holds some of a query's comparisons and not
// others: span k carries the span attribute `a` and the event attribute `e`
// = k (`a` the text "x" for every seventh span and absent for every fifth),
// the resource attribute `r` = 2k, the name `n<k>` (the bytes 0xff for span
// 11), and the duration k.
func compactFormSeed() string {
	start, _ := scanWindowEmitBounds()
	rows := make([]string, compactFormSpans)
	for k := range rows {
		trace, span, parent := "f1", fmt.Sprintf("%016d", k+1), fmt.Sprintf("%016d", k)
		switch {
		case k == 0:
			parent = ""
		case k == compactFormPath:
			trace, parent = "f2", ""
		case k > compactFormPath:
			trace, parent = "f2", fmt.Sprintf("%016d", compactFormPath+1)
		}
		attrs := fmt.Sprintf("map('a', '%d')", k)
		switch {
		case k%5 == 0:
			attrs = "map()"
		case k%7 == 0:
			attrs = "map('a', 'x')"
		}
		name := fmt.Sprintf("'n%d'", k)
		if k == 11 {
			name = "unhex('ff')"
		}
		ts := start.Add(time.Duration(k) * time.Second).Format("2006-01-02 15:04:05.000")
		rows[k] = fmt.Sprintf("(toDateTime64('%s', 9), '%s', '%s', '%s', %s, 'Server', 'svc', map('r', '%d'), %s, %d, 'Unset', '', '', '', "+
			"[toDateTime64('%s', 9)], ['event'], [map('e', '%d')], [], [], [], [])",
			ts, trace, span, parent, name, 2*k, attrs, k, ts, k)
	}
	return "INSERT INTO otel_traces VALUES " + strings.Join(rows, ", ")
}

// compactFormOperands is how many comparisons a filter of
// compactFormQueries joins, past the logical-chain length the compact form
// groups; compactFormChainOperands how many filters a chain joins, past the
// written fold's distinct operands and shallower than the seed's path is
// deep in spans each filter admits.
const (
	compactFormOperands      = 40
	compactFormChainOperands = 24
)

// compactFormQueries are filters and chains of compactFormOperands
// comparisons that differ in their literal, one class each: integer, float
// and text comparisons with each operator, under `&&`, `||` and negation, of
// span, resource, unscoped and event attributes, the name and the
// duration; regexes, whose literal patterns compare as `=` and whose others
// match; long `IN` lists; and chains of every structural relation and set
// operation.
func compactFormQueries() map[string]string {
	join := func(op, format string, n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = strings.ReplaceAll(format, "N", strconv.Itoa(i))
		}
		return strings.Join(parts, " "+op+" ")
	}
	filter := func(op, format string) string { return "{ " + join(op, format, compactFormOperands) + " }" }
	chain := func(op, format string) string { return join(op, "{ "+format+" }", compactFormChainOperands) }
	// A negation in a filter reads the spans its operand's conditions
	// fetch, un-negated, as Tempo's fetch layer does: beside the name of a
	// span those conditions fetch, it tells them apart.
	negation := func(op, format string) string {
		return `{ !(` + join(op, format, compactFormOperands) + `) || name = "n1" }`
	}
	return map[string]string{
		"&& span int":         filter("&&", "span.a > N"),
		"|| span int":         filter("||", "span.a < N"),
		"!&& span int":        negation("&&", "span.a > N"),
		"!|| span int":        negation("||", "span.a < N"),
		"&& span float":       filter("&&", "span.a >= N.5"),
		"|| resource int":     filter("||", "resource.r = N"),
		"&& unscoped int":     filter("&&", ".a != N"),
		"|| unscoped int":     filter("||", ".a = N"),
		"&& event int":        filter("&&", "event.e > N"),
		"|| event int":        filter("||", "event.e = N"),
		"&& name":             filter("&&", `name != "nN"`),
		"|| name":             filter("||", `name = "nN"`),
		"|| name regex":       filter("||", `name =~ "nN"`),
		"&& name regex":       filter("&&", `name !~ "nN.*"`),
		"|| name regex match": filter("||", `name =~ "n1N|.*xN"`),
		"&& duration":         filter("&&", "duration > N"),
		">> span int":         chain(">>", "span.a != N"),
		"~ span int":          chain("~", "span.a != N"),
		"&>> name":            chain("&>>", `name != "nN"`),
		"!>> resource int":    chain("!>>", "resource.r != N"),
		"|| chain event":      chain("||", "event.e = N"),
		"&& chain span int":   chain("&&", "span.a != N"),
	}
}

// TestCompactFormAnswersAsFullForm_ChDB pins the compact form
// (literal_tables.go) to the full form it replaces: each query of
// compactFormQueries, lowered as /api/search lowers it, answers over
// compactFormSeed the same rows, matched values included, whichever form
// its statement renders in, and its comparisons tell the seed's spans
// apart, so a compact form answering as some other combination of them
// would differ.
func TestCompactFormAnswersAsFullForm_ChDB(t *testing.T) {
	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	t.Cleanup(func() { _, _ = foldQuery(sess, "DROP TABLE IF EXISTS otel_traces") })
	for _, stmt := range []string{"DROP TABLE IF EXISTS otel_traces", compactFormDDL, compactFormSeed()} {
		if _, err := foldQuery(sess, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	start, end := scanWindowEmitBounds()
	s := schema.DefaultOTelTraces()
	emitCtx := chsql.WithSpansTable(context.Background(), s.SpansTable)
	// rows answers sql, its arguments written in, as its rows' texts in
	// order.
	rows := func(t *testing.T, sql string, args []any) []string {
		t.Helper()
		out, err := foldQuery(sess, "SELECT toString(tuple(*)) AS row FROM ("+profile.InlineArgs(sql, args)+") ORDER BY row")
		if err != nil {
			t.Fatalf("run: %.300v", err)
		}
		var answer struct {
			Data []struct {
				Row string `json:"row"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &answer); err != nil {
			t.Fatalf("decode: %v", err)
		}
		texts := make([]string, len(answer.Data))
		for i, d := range answer.Data {
			texts[i] = d.Row
		}
		return texts
	}
	for name, q := range compactFormQueries() {
		t.Run(name, func(t *testing.T) {
			expr, err := ast.Parse(q)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			ctx := tql.WithSearchWindow(tql.WithSearchTraceLimit(context.Background(), scanWindowEmitLimit), start, end)
			plan, err := tql.Lower(ctx, expr, s)
			if err != nil {
				t.Fatalf("lower: %v", err)
			}
			full, fullArgs, err := chsql.Emit(emitCtx, plan)
			if err != nil {
				t.Fatalf("emit: %.300v", err)
			}
			compact, compactArgs, err := chsql.EmitCompact(emitCtx, plan)
			if err != nil {
				t.Fatalf("emit compact: %.300v", err)
			}
			if !strings.Contains(compact, "_cerberus_literals_") {
				t.Fatalf("the compact form names no list of literals:\n%.600s", compact)
			}
			want, got := rows(t, full, fullArgs), rows(t, compact, compactArgs)
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("the compact form answered %d rows %.600v\nwant the full form's %d %.600v", len(got), got, len(want), want)
			}
			if len(want) == 0 || len(want) == compactFormSpans {
				t.Errorf("the full form answered %d of the %d spans; want the comparisons to tell them apart", len(want), compactFormSpans)
			}
		})
	}
}
