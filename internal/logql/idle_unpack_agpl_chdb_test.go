//go:build chdb_agpl_oracle

package logql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// The queries of [TestIdleUnpackMatchesReference] read a window of idleRange,
// at idleEnd alone or at each idleStep of the idleSpan before it.
const (
	idleRange = 2 * time.Minute
	idleStep  = time.Minute
	idleSpan  = 3 * time.Minute
)

var idleEnd = time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)

// idleStreams are, by their job and zone, the packed lines the queries read,
// one every 20 seconds back from idleEnd. The bare ones hold nothing but the
// line they pack. A packed label with an empty value tells a series from the one
// without the label.
var idleStreams = map[[2]string][]string{
	{"packed", "z1"}: {
		`{"n":"1","_entry":"short"}`, `{"n":"2","msg":"m","_entry":"tiny"}`, `{"n":"3","msg":"a","_entry":"msg=z n=9"}`,
		`{"n":"4","msg":"a"}`, `{"msg":"b","_entry":"{\"msg\":\"c\",\"_entry\":\"inner\"}"}`, `{"n":"1","_entry":"short _entry"}`,
	},
	{"packed", "z2"}: {`{"n":"2","_entry":"shorter"}`, `{"n":"2","msg":"","_entry":"shorter still"}`, `{"_entry":""}`, `{"n":"1","msg":"m","_entry":"a longer entry"}`},
	{"nested", "z1"}: {
		`{"n":"1","_entry":"{\"n\":\"2\",\"_entry\":\"inner\"}"}`, `{"_entry":"{\"n\":\"3\"}"}`,
		`{"msg":"m","_entry":"{\"msg\":\"a\",\"_entry\":\"deep inside\"}"}`,
	},
	{"bare", "z1"}:      {`{"_entry":"short"}`, `{"_entry":"tiny"}`, `{"_entry":"{\"_entry\":\"inner\"}"}`, `{"_entry":"short again"}`},
	{"bare", "z2"}:      {`{"_entry":"tiny"}`, `{"_entry":"a longer entry"}`, `{"_entry":"short"}`},
	{"malformed", "z1"}: {`plain text short`, `{"n":"1","_entry":"short"}`, `{"n":`, `["_entry"]`, ``},
}

// idlePipelines are pipelines around `| unpack`, with and without a stage that
// needs a label. A second parser of packed lines reads the nested ones: the
// reference refuses a query that needs a label and has a line fail to parse.
var idlePipelines = []string{
	`{job="packed"} | unpack`,
	`{job="packed"} | unpack |= "short"`,
	`{job="packed"} | unpack |= "_entry"`,
	`{job="packed"} | unpack != "msg"`,
	`{job="packed"} |= "msg" | unpack |= "_entry"`,
	`{job="nested"} | unpack | unpack`,
	`{job="nested"} | unpack | unpack |= "inner"`,
	`{job="nested"} | json | unpack |= "deep"`,
	`{job="nested"} | unpack | json n |= "msg"`,
	`{job="packed"} | unpack | logfmt |= "_entry"`,
	`{job="packed"} | logfmt | unpack |= "_entry"`,
	`{job="packed"} | unpack | regexp "(?P<x>[a-z]+)" |= "_entry"`,
	`{job="packed"} | unpack | pattern "<_>:<x>," |= "_entry"`,
	`{job="packed"} | unpack | decolorize |= "_entry"`,
	`{job="packed"} | unpack | drop n |= "_entry"`,
	`{job="packed"} | drop n="1" | unpack |= "_entry"`,
	`{job="packed"} | unpack | keep n, msg="m" |= "_entry"`,
	`{job="packed"} | unpack | line_format "{{__line__}}!" |= "_entry"`,
	`{job="packed"} | unpack | line_format "{{.n}}"`,
	`{job="packed"} | line_format "{\"_entry\":\"packed\"}" | unpack`,
	`{job="packed"} | line_format "{\"_entry\":\"{{.zone}}\"}" | unpack`,
	`{job="packed"} | unpack | line_format "{{if eq 1 2}}{{.n}}{{end}}{{__line__}}"`,
	`{job="packed"} | unpack | line_format "{{with .n}}{{.}}{{else}}{{__line__}}{{end}}"`,
	`{job="packed"} | unpack | label_format a="b" |= "_entry"`,
	`{job="packed"} | unpack | label_format a=n |= "_entry"`,
	`{job="packed"} | unpack | label_format a="{{.n}}" |= "_entry"`,
	`{job="packed"} | unpack | label_format a="{{$.n}}" |= "_entry"`,
	`{job="packed"} | unpack | line_format "{{$.zone}}{{__line__}}"`,
	`{job="packed"} | unpack | line_format "{{(trunc 1 .n)}}{{__line__}}"`,
	`{job="packed"} | unpack | line_format "{{if true}}{{else}}{{.n}}{{end}}{{__line__}}"`,
	`{job="packed"} | unpack | n="1"`,
	`{job="packed"} | unpack | n="1" |= "_entry"`,
	`{job="packed"} | unpack | n>1 or msg="m"`,
	`{job="packed"} | unpack | n=~".*" |= "_entry"`,
	`{job="packed"} | unpack | n=~"((.*))" |= "_entry"`,
	`{job="packed"} | unpack | n=~".*?" |= "_entry"`,
	`{job="packed"} | unpack | n=~"" |= "_entry"`,
	`{job="packed"} | unpack | zone=~""`,
	`{job="packed"} | unpack | n=~"(.)*" |= "_entry"`,
	`{job="packed"} | unpack | n!=".*"`,
	`{job="packed"} | unpack | n!~".*" |= "_entry"`,
	`{job="packed"} | unpack | n=~".*" or msg=~".*" |= "_entry"`,
	`{job="packed"} | unpack | n=~".*" and msg="m" |= "t"`,
	`{job="packed"} | unpack | n=~".+" |= "short"`,
	`{job="packed"} | zone="z1" | unpack |= "_entry"`,
	`{job="packed"} | unpack | __error__="" |= "_entry"`,
}

// idleAggregations are queries around a range aggregation of a pipeline, which
// ends with UNPACK. An ungrouped one over the packed streams has a series for
// each label set the lines hold, and over the bare ones for each stream. A
// `without` names the level, which the reference's querier does not store.
var idleAggregations = []string{
	`sum(bytes_over_time({job="packed"} | UNPACK [2m]))`,
	`sum(count_over_time({job="packed"} | UNPACK [2m]))`,
	`sum(bytes_rate({job="packed"} | UNPACK [2m]))`,
	`sum(rate({job="packed"} | UNPACK [2m]))`,
	`sum by () (bytes_over_time({job="packed"} | UNPACK [2m]))`,
	`sum by (zone) (bytes_over_time({job="packed"} | UNPACK [2m]))`,
	`sum by (n) (bytes_over_time({job="packed"} | UNPACK [2m]))`,
	`sum(bytes_over_time({job="packed"} | UNPACK [2m] offset 1m))`,
	`sum(bytes_over_time({job="malformed"} | UNPACK [2m]))`,
	`absent_over_time({job="packed"} | UNPACK [2m])`,
	`topk(1, sum(bytes_over_time({job="packed"} | UNPACK [2m])))`,
	`topk(1, sum by (zone) (bytes_over_time({job="packed"} | UNPACK [2m])))`,
	`sum(sum by (zone) (bytes_over_time({job="packed"} | UNPACK [2m])))`,
	`max(sum(bytes_over_time({job="packed"} | UNPACK [2m])))`,
	`sum(bytes_over_time({job="packed"} | UNPACK [2m])) / sum(count_over_time({job="packed"} | UNPACK [2m]))`,
	`sum(bytes_over_time({job="packed"} [2m])) - sum by (job) (bytes_over_time({job="packed"} | UNPACK [2m]))`,
	`sum without (detected_level) (bytes_over_time({job="bare"} | UNPACK [2m]))`,
	`sum without (zone, detected_level) (bytes_over_time({job="bare"} | UNPACK [2m]))`,
	`max(sum without () (bytes_over_time({job="bare"} | UNPACK [2m])))`,
	`variants(sum(bytes_over_time({job="packed"} | UNPACK [2m]))) of ({job="packed"} | UNPACK [2m])`,
	`avg(bytes_over_time({job="bare"} | UNPACK [2m]))`,
	`avg by () (bytes_rate({job="bare"} | UNPACK [2m]))`,
	`min(bytes_over_time({job="bare"} | UNPACK [2m]))`,
	`max(count_over_time({job="bare"} | UNPACK [2m]))`,
	`count(rate({job="bare"} | UNPACK [2m]))`,
	`count(count_over_time({job="packed"} | UNPACK [2m]))`,
	`max(bytes_over_time({job="packed"} | UNPACK [2m]))`,
	`avg(bytes_over_time({job="packed"} | UNPACK [2m]))`,
	`count(count_over_time({job="packed"} | UNPACK [2m]) > 1)`,
	`sum(bytes_over_time({job="packed"} | UNPACK [2m]) * 2)`,
	`sum(bytes_over_time({job="packed"} | UNPACK [2m]) > 0)`,
	`sum(max by (n) (bytes_over_time({job="packed"} | UNPACK [2m])))`,
	`sum(topk(2, bytes_over_time({job="packed"} | UNPACK [2m])))`,
	`sum(bytes_over_time({job="packed"} | UNPACK | drop msg [2m]) + bytes_over_time({job="packed"} | UNPACK | drop msg [2m]))`,
	`sum by (job) (absent_over_time({job="bare"} | UNPACK |= "_entry\":\"short" [2m]))`,
	`sum(absent_over_time({job="bare"} | UNPACK |= "nowhere" [2m]))`,
}

// idleQueries are the metric queries over the streams that run at one instant
// alone, and those that run over a range too.
func idleQueries() (instant, both []string) {
	for _, pipeline := range idlePipelines {
		instant = append(instant, `sum(bytes_over_time(`+pipeline+` [2m]))`)
	}
	for _, aggregation := range idleAggregations {
		for _, unpack := range []string{`unpack`, `unpack |= "_entry"`} {
			both = append(both, strings.ReplaceAll(aggregation, "UNPACK", unpack))
		}
	}
	return instant, append(
		both,
		`sum(sum_over_time({job="packed"} | unpack | n!="" | unwrap n [2m]))`,
		`sum(sum_over_time({job="packed"} | unpack |= "short" | unwrap n [2m]))`,
		`max_over_time({job="packed"} | unpack |= "short" | unwrap n [2m]) by ()`,
		`absent_over_time({job="packed"} | unpack |= "tiny" | unwrap n [2m])`,
	)
}

// TestIdleUnpackMatchesReference compares the answers of metric queries over
// packed lines, at one instant and over a range, with the reference's engine.
func TestIdleUnpackMatchesReference(t *testing.T) {
	db := labelStateTable(t)
	var streams []oracle.Stream
	var records []string
	for of, lines := range idleStreams {
		stream := oracle.Stream{Labels: map[string]string{"job": of[0], "zone": of[1]}}
		for i, line := range lines {
			at := idleEnd.Add(-time.Duration(20*(len(lines)-i)) * time.Second)
			stream.Entries = append(stream.Entries, oracle.Entry{TMillis: at.UnixMilli(), Line: line})
			records = append(records, fmt.Sprintf("(toDateTime64(%d, 9), '', '', '', 0, '%s', %s, map())",
				at.Unix(), strings.ReplaceAll(line, `\`, `\\`), mapLiteral(stream.Labels)))
		}
		streams = append(streams, stream)
	}
	if _, err := db.Exec("INSERT INTO otel_logs VALUES " + strings.Join(records, ", ")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	instant, both := idleQueries()
	for i, q := range slices.Concat(instant, both, both) {
		query := oracle.Query{Expr: q, Start: idleEnd, End: idleEnd}
		if i >= len(instant)+len(both) {
			query.Start, query.Step = idleEnd.Add(-idleSpan), idleStep
		}
		t.Run(fmt.Sprintf("%s step %s", q, query.Step), func(t *testing.T) {
			results, err := oracle.Evaluate(t, streams, query)
			if err != nil {
				t.Fatalf("reference: %v", err)
			}
			var want []string
			for _, r := range results {
				want = append(want, sampleText(r.Labels, r.TMillis, r.Value))
			}
			slices.Sort(want)
			if got := idleAnswer(t, db, query); !slices.Equal(got, want) {
				t.Errorf("%s", lineDifference(got, want))
			}
		})
	}
}

// idleAnswer is the samples ClickHouse answers query with, sorted.
func idleAnswer(t *testing.T, db *sql.DB, query oracle.Query) []string {
	t.Helper()
	l := &Lang{Schema: schema.DefaultOTelLogs(), Start: query.Start, End: query.End, Step: query.Step}
	plan, meta, err := l.Parse(context.Background(), query.Expr)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	if plan, err = l.ProjectSamples(plan, meta); err != nil {
		t.Fatalf("project: %v", err)
	}
	stmt, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	rows, err := db.Query(fmt.Sprintf("SELECT toJSONString(`%s`), toUnixTimestamp64Milli(toDateTime64(`%s`, 3)), toFloat64(`%s`) FROM (%s)",
		sampleAttributesCol, sampleTimeUnixCol, sampleValueCol, inlineOracleArgs(t, stmt, args)))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var attrs string
		var at int64
		var value float64
		if err := rows.Scan(&attrs, &at, &value); err != nil {
			t.Fatalf("scan: %v", err)
		}
		var lbls map[string]string
		if err := json.Unmarshal([]byte(attrs), &lbls); err != nil {
			t.Fatalf("labels %q: %v", attrs, err)
		}
		out = append(out, sampleText(lbls, at, value))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	slices.Sort(out)
	return out
}

// sampleText is one sample, as text to compare. An answer leaves an empty label
// out of a series, and a rate rounds in its last digits.
func sampleText(lbls map[string]string, at int64, value float64) string {
	named := map[string]string{}
	for name, v := range lbls {
		if v != "" {
			named[name] = v
		}
	}
	return fmt.Sprintf("%s @%d %.12g", labels.FromMap(named), at, value)
}
