//go:build chdb_agpl_oracle

package logql

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/chdb-io/chdb-go/chdb/driver"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// seriesKeyStream is one stored stream: the value of each column a selector
// matches a label through, the stored labels, and how many lines it has.
type seriesKeyStream struct {
	columns map[string]string
	stored  map[string]string
	tenant  string // structured metadata
	level   string
	lines   int
}

// seriesKeyStreams hold several values of each matched column under the same
// stored labels, and one value under several. No two sets of streams have the
// same number of lines, so no two series tie, and a series merged with another
// shows in every answer.
var seriesKeyStreams = []seriesKeyStream{
	{map[string]string{"TraceId": "t1", "SpanId": "s1", "service_name": "alpha"}, map[string]string{"job": "a", "pod": "p1"}, "a", "info", 1},
	{map[string]string{"TraceId": "t2", "SpanId": "s1", "service_name": "alpha"}, map[string]string{"job": "a", "pod": "p1"}, "a", "info", 2},
	{map[string]string{"TraceId": "t1", "SpanId": "s2", "service_name": "beta"}, map[string]string{"job": "a", "pod": "p1"}, "a", "info", 4},
	{map[string]string{"TraceId": "t2", "SpanId": "s2", "service_name": "beta"}, map[string]string{"job": "a", "pod": "p2"}, "c", "info", 8},
	{map[string]string{"TraceId": "t3", "SpanId": "s3", "service_name": "alpha"}, map[string]string{"job": "b", "pod": "p1"}, "b", "error", 16},
	{map[string]string{"TraceId": "t3", "SpanId": "s4", "service_name": "beta"}, map[string]string{"job": "b", "pod": "p1"}, "b", "info", 32},
}

// seriesKeyStart is when the streams start; their lines are a few seconds
// apart, so that a range query's windows hold different numbers of them.
var seriesKeyStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// line is the stream's i-th line and when it was logged.
func (s seriesKeyStream) line(i int) (string, time.Time) {
	at := seriesKeyStart.Add(time.Duration(i*5+s.lines) * time.Second)
	return fmt.Sprintf("n=%d msg=m%d", (i*i+3*s.lines)%23, i%3), at
}

// seriesKeySelectors are a selector on each matched column, its label, and the
// kind of query it is asked as.
var seriesKeySelectors = []struct {
	label, selector string
	query           oracle.Query
}{
	{"TraceId", `{TraceId=~"t.+"}`, seriesKeyInstant},
	{"TraceId", `{TraceId=~"t.+"}`, seriesKeyGrid},
	{"service_name", `{service_name="alpha"}`, seriesKeyGrid},
	{"service_name", `{service_name=~"alpha|beta"}`, seriesKeyInstant},
}

// seriesKeyInstant and seriesKeyGrid are the evaluations of the queries.
var (
	seriesKeyInstant = oracle.Query{Start: seriesKeyStart.Add(4 * time.Minute), End: seriesKeyStart.Add(4 * time.Minute)}
	seriesKeyGrid    = oracle.Query{Start: seriesKeyStart.Add(time.Minute), End: seriesKeyStart.Add(8 * time.Minute), Step: 2 * time.Minute}
)

// seriesKeyQueries are the queries on one selector. In them LABEL is the
// matched label and SEL the selector.
func seriesKeyQueries() []string {
	const count = `count_over_time(SEL[5m])`
	queries := []string{
		`topk(2, ` + count + `)`,
		`bottomk(2, ` + count + `)`,
		`topk by (job) (1, ` + count + `)`,
		`topk without (LABEL) (1, ` + count + `)`,
		`sort(` + count + `)`,
		`sort_desc(` + count + `)`,
		`absent_over_time(SEL[5m])`,
		`absent_over_time(SEL | logfmt | unwrap n [5m])`,

		`topk(1, sum by (LABEL) (` + count + `))`,
		`topk(1, sum(` + count + `))`,
		`max(sum by (LABEL) (` + count + `))`,
		`max(sum by (LABEL, pod) (` + count + `))`,
		`max(sum(` + count + `))`,
		`count(sum by (pod) (` + count + `))`,
		`count(sum without (LABEL) (` + count + `))`,
		`sum(max(` + count + `))`,

		`sum(` + count + ` > 5)`,
		`sum(` + count + ` > 0)`,
		`sum by (LABEL) (` + count + ` >= 0)`,
		`sum(rate(SEL | logfmt | label_format n="-{{.n}}" | unwrap n [5m]) > 0)`,
		`sum(sum_over_time(SEL | logfmt | unwrap n [5m]) != 0)`,
		`sum(` + count + `) / sum(bytes_over_time(SEL[5m]))`,
		`max(` + count + `) / count(` + count + `)`,
		count + ` / bytes_over_time(SEL[5m])`,
		count + ` / on (job, pod, LABEL, detected_level) bytes_over_time(SEL[5m])`,
		`sum by (LABEL) (` + count + `) / on (LABEL) sum by (LABEL) (bytes_over_time(SEL[5m]))`,
		`sum by (LABEL, job) (` + count + `) / ignoring (LABEL) group_left sum by (job) (` + count + `)`,
		`sum by (job, LABEL) (` + count + `) * on (LABEL) group_left max by (LABEL) (` + count + `)`,
		count + ` / on (job) group_left sum by (job) (` + count + `)`,
		`sum(` + count + `) or sum by (LABEL) (` + count + `)`,
		`sum by (LABEL) (` + count + `) unless on (LABEL) (sum by (LABEL) (` + count + `) > 7)`,
		count + ` and on (LABEL) (max by (LABEL) (` + count + `) > 7)`,
		`sum by (job) (` + count + `) / on (job) group_right sum by (job, LABEL) (` + count + `)`,
		`max by (job) (` + count + `) - ignoring (LABEL) group_right max by (LABEL, job) (` + count + `)`,
		`max by (LABEL, pod) (` + count + `) unless max by (LABEL, pod) (` + count + ` > 7)`,
		`max by (LABEL, job) (` + count + `) > min by (LABEL, job) (` + count + `)`,
		`max by (LABEL, job) (` + count + `) + min by (LABEL, job) (` + count + `)`,

		`sort(max by (LABEL, pod) (` + count + `))`,
		`sort_desc(avg by (LABEL) (` + count + `))`,
		`bottomk(1, max by (LABEL, pod) (` + count + `))`,
		`absent_over_time(SEL | LABEL="none" [5m])`,
		`absent_over_time(SEL | logfmt LABEL="msg" | LABEL="m1" [5m])`,

		`label_replace(` + count + `, "x", "$1", "LABEL", "(.).*")`,
		`label_replace(sum(` + count + `), "x", "$1", "LABEL", "(.).*")`,
		`label_replace(sum by (LABEL) (` + count + `), "x", "$1", "LABEL", "(.).*")`,

		`variants(sum(` + count + `), sum(bytes_over_time(SEL[5m]))) of (SEL[5m])`,
		`variants(sum(` + count + `), max(` + count + `)) of (SEL[5m])`,
		`variants(sum(` + count + `), ` + count + `) of (SEL[5m])`,
	}
	for _, stages := range []string{
		`| drop LABEL`,
		`| drop job`,
		`| keep job`,
		`| keep LABEL`,
		`| label_format LABEL="z"`,
	} {
		rng := `(count_over_time(SEL ` + stages + ` [5m]))`
		for _, op := range []string{`sum`, `count`, `sum by (LABEL)`, `max by (LABEL)`, `sum without (job)`, `max without (LABEL)`} {
			queries = append(queries, op+` `+rng)
		}
	}
	for _, op := range []string{`sum`, `sum by (was)`, `max by (was)`, `sum by (LABEL)`} {
		queries = append(queries, op+` (count_over_time(SEL | label_format was=LABEL [5m]))`)
	}
	for _, grouping := range []string{`(LABEL)`, `(LABEL_extracted)`, `(LABEL, LABEL_extracted)`, `(x)`, `(LABEL, x)`} {
		queries = append(
			queries,
			`sum by `+grouping+` (count_over_time(SEL | pattern "n=<_> msg=<LABEL>" [5m]))`,
			`max by `+grouping+` (max_over_time(SEL | logfmt LABEL="msg" | logfmt | unwrap n [5m]))`,
			`max by `+grouping+` (max_over_time(SEL | logfmt | label_format x=LABEL | unwrap n [5m]))`,
			`sum by `+grouping+` (count_over_time(SEL | regexp "msg=(?P<x>m.)" [5m]))`,
		)
	}
	for _, stages := range []string{
		`| LABEL="t1"`,
		`| LABEL=~"alpha|t2"`,
		`| LABEL!="t1"`,
		`| LABEL=""`,
		`| LABEL="alpha" or n="3"`,
		`| label_format x="{{.LABEL}}-"`,
		`| label_format x=LABEL | x!="t1"`,
		`| label_format LABEL=pod | LABEL="p1"`,
		`| drop LABEL="t1" | LABEL=""`,
		`| keep LABEL=~"alpha|t3" | LABEL!=""`,
		`| logfmt LABEL="msg" | LABEL_extracted="m1"`,
		`| drop LABEL | logfmt LABEL="msg"`,
		`| regexp "msg=(?P<LABEL>m.)" | LABEL!="m1"`,
		`| pattern "n=<_> msg=<LABEL>" | LABEL_extracted="m1"`,
	} {
		queries = append(queries, `count_over_time(SEL `+stages+` [5m])`)
	}
	for _, rng := range []string{
		`rate(SEL[5m])`,
		`bytes_rate(SEL[5m])`,
		`rate(SEL | logfmt | unwrap n [5m])`,
		`min_over_time(SEL | logfmt | unwrap n [5m])`,
		`stddev_over_time(SEL | logfmt | unwrap n [5m])`,
		`quantile_over_time(0.5, SEL | logfmt | unwrap n [5m])`,
		`last_over_time(SEL | logfmt | unwrap n [5m])`,
		`max_over_time(SEL | logfmt | unwrap n [5m]) by (job)`,
		`max_over_time(SEL | logfmt | unwrap n [5m]) without (LABEL)`,
	} {
		queries = append(queries, rng, `sum(`+rng+`)`, `max by (job) (`+rng+`)`)
	}
	for _, op := range []string{`sum`, `count`, `min`, `max`, `avg`, `stddev`, `stdvar`} {
		for _, grouping := range []string{``, ` by (job)`, ` by (LABEL)`, ` by (pod, LABEL)`, ` by (detected_level)`, ` by (absent)`, ` without (LABEL)`, ` without (pod)`} {
			queries = append(queries, op+grouping+` (`+count+`)`)
		}
	}
	for _, rng := range []string{
		`bytes_over_time(SEL[5m])`,
		`sum_over_time(SEL | logfmt | unwrap n [5m])`,
		`avg_over_time(SEL | logfmt | unwrap n [5m])`,
		`max_over_time(SEL | logfmt | unwrap n [5m])`,
	} {
		for _, grouping := range []string{``, ` by (LABEL)`, ` without (LABEL)`} {
			queries = append(queries, `sum`+grouping+` (`+rng+`)`, `max`+grouping+` (`+rng+`)`)
		}
	}
	return queries
}

// seriesKeyMetadataQueries read the structured metadata of the streams. In
// them LABEL and SEL are as in [seriesKeyQueries].
func seriesKeyMetadataQueries() []string {
	var queries []string
	for _, op := range []string{`sum`, `max`, `count`, `avg`} {
		for _, grouping := range []string{`(tenant)`, `(tenant, LABEL)`, `(x, LABEL)`} {
			for _, stages := range []string{``, `| tenant!="a"`, `| tenant=~"a|b"`, `| label_format x=tenant`, `| drop tenant`, `| keep tenant, LABEL, job, pod, detected_level`} {
				queries = append(queries, op+` by `+grouping+` (count_over_time(SEL `+stages+` [5m]))`)
			}
		}
	}
	return queries
}

// seriesKeyScaledQueries aggregate something else than the series: their value
// times a number, a join, another aggregation or a label_replace. In them LABEL and SEL are as in [seriesKeyQueries].
func seriesKeyScaledQueries() []string {
	const count = `count_over_time(SEL[5m])`
	return []string{
		`sum(` + count + ` > bool 0)`,
		`sum(` + count + ` - 1)`,
		`sum(rate(SEL[5m]) * 60)`,
		`sum(2 * (` + count + ` / 4))`,
		`sum(2 / ` + count + `)`,
		`sum by (LABEL) (` + count + ` * 2)`,
		`max without (LABEL) (2 * ` + count + `)`,
		`max(` + count + ` / ` + count + `)`,
		`sum by (job) (max by (job, LABEL) (` + count + `))`,
		`count by (LABEL) (sort(` + count + `))`,
		`sum by (x) (label_replace(` + count + `, "x", "$1", "LABEL", "(.*)"))`,
	}
}

// logRow is the VALUES tuple of one row of [logsTable].
func logRow(at time.Time, columns map[string]string, level, line string, resource, attributes map[string]string) string {
	return fmt.Sprintf("(toDateTime64('%s', 9), '%s', '%s', '%s', '%s', 0, '%s', %s, %s)",
		at.Format(time.DateTime), columns["TraceId"], columns["SpanId"], columns["service_name"], strings.ToUpper(level), line, mapLiteral(resource), mapLiteral(attributes))
}

// logsTable is an otel_logs table of rows, each a [logRow].
func logsTable(t *testing.T, rows []string) *sql.DB {
	t.Helper()
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("CREATE OR REPLACE TABLE otel_logs (Timestamp DateTime64(9), TraceId String, SpanId String, ServiceName LowCardinality(String), SeverityText LowCardinality(String), SeverityNumber UInt8, Body String, " +
		"ResourceAttributes Map(LowCardinality(String), String), LogAttributes Map(LowCardinality(String), String)) ENGINE = MergeTree ORDER BY Timestamp"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec("INSERT INTO otel_logs VALUES " + strings.Join(rows, ", ")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return db
}

// TestAggregationOverMatchedColumnMatchesReference requires the reference
// engine's own answer of every aggregation over the series of a selector that
// matched a top-level column. What the aggregation reads of the series decides
// their key: series merge under a `sum` alone, and each aggregation that would
// answer otherwise for merged series is among the queries.
func TestAggregationOverMatchedColumnMatchesReference(t *testing.T) {
	var rows []string
	for _, s := range seriesKeyStreams {
		for i := range s.lines {
			line, at := s.line(i)
			rows = append(rows, logRow(at, s.columns, s.level, line, s.stored, map[string]string{"tenant": s.tenant}))
		}
	}
	db := logsTable(t, rows)

	ask := func(label, selector, template string, metadata bool, q oracle.Query) {
		q.Expr = strings.NewReplacer("SEL", selector, "LABEL", label).Replace(template)
		t.Run(fmt.Sprintf("%s step %v", q.Expr, q.Step), func(t *testing.T) {
			requireReferenceAnswer(t, db, seriesKeyReferenceStreams(label, metadata), q)
		})
	}
	plain, metadata := seriesKeyQueries(), seriesKeyMetadataQueries()
	for i, template := range slices.Concat(plain, metadata) {
		// Every query as each selector asks it takes the lane too long. The turn
		// moves on by one each time around, so that no list of the queries, whose
		// lengths are even, meets one selector alone.
		sel := seriesKeySelectors[(i+i/len(seriesKeySelectors))%len(seriesKeySelectors)]
		ask(sel.label, sel.selector, template, i >= len(plain), sel.query)
	}
	for _, sel := range seriesKeySelectors {
		for _, template := range seriesKeyScaledQueries() {
			ask(sel.label, sel.selector, template, false, sel.query)
		}
	}
}

// requireReferenceAnswer requires of ClickHouse the samples the reference's
// engine answers q with over streams.
func requireReferenceAnswer(t *testing.T, db *sql.DB, streams []oracle.Stream, q oracle.Query) {
	t.Helper()
	want, err := oracle.Evaluate(t, streams, q)
	if err != nil {
		t.Fatalf("reference engine: %v", err)
	}
	requireSameSamples(t, q.Expr, q, seriesKeyAnswer(t, db, q), want)
}

// TestSeriesOfMatchedColumnTellEmptyValues requires the reference engine's own
// answer where the column a selector matched is empty, or a label the stream
// stores is: neither is a label, and an empty one a stage wrote is, which the
// answer names. LABEL is the matched label, which a stream can store under a
// dotted key.
func TestSeriesOfMatchedColumnTellEmptyValues(t *testing.T) {
	at := seriesKeyStart
	records := []struct {
		column, line string
		stored       string
		env          bool // whether the stream stores an empty one
	}{
		{column: "t1", line: `{"n":"1","p":""}`},
		{column: "t1", line: `{"n":"1"}`, env: true},
		{column: "t1", line: `{"n":"1","p":""}`, stored: "empty"},
		{line: `{"n":"1","p":"","LABEL":""}`, stored: "t1"},
		{line: `{"n":"1"}`, stored: "t1"},
		{column: "t2", line: `{"n":"1","LABEL":""}`},
		{column: "t2", line: `{"n":"1","p":"a"}`, stored: "t2", env: true},
	}
	for _, label := range []struct{ name, key, selector string }{
		{"TraceId", "TraceId", `{TraceId="t1"}`},
		{"TraceId", "TraceId", `{TraceId=~"t.+"}`},
		{"service_name", "service.name", `{service_name=~"t.+"}`},
	} {
		var rows []string
		var streams []oracle.Stream
		for _, r := range records {
			stored, value := map[string]string{}, r.column
			switch r.stored {
			case "":
			case "empty":
				stored[label.key] = ""
			default:
				stored[label.key], value = r.stored, r.stored
			}
			if r.env {
				stored["env"] = ""
			}
			line := strings.ReplaceAll(r.line, "LABEL", label.name)
			rows = append(rows, logRow(at, map[string]string{label.name: r.column}, "info", line, stored, nil))
			lbls := map[string]string{DetectedLevelLabel: "info", label.name: value}
			streams = append(streams, oracle.Stream{Labels: lbls, Entries: []oracle.Entry{{TNanos: at.UnixNano(), Line: line}}})
		}
		db := logsTable(t, rows)
		ask := func(form, stages string) {
			q := seriesKeyInstant
			q.Expr = strings.ReplaceAll(strings.ReplaceAll(form, "SEL", label.selector+" "+stages), "LABEL", label.name)
			t.Run(q.Expr, func(t *testing.T) { requireReferenceAnswer(t, db, streams, q) })
		}
		for _, stages := range []string{
			``, `| json`, `| json n, p`, `| json n, LABEL`, `| drop LABEL`, `| json | drop LABEL`,
			`| json | label_format env=""`, `| label_format LABEL=p`, `| json | label_format q=LABEL`, `| json | keep p, LABEL`,
		} {
			for _, form := range []string{
				`count_over_time(SEL [5m])`,
				`count(count_over_time(SEL [5m]))`,
				`count without (env) (count_over_time(SEL [5m]))`,
				`count by (LABEL) (count_over_time(SEL [5m]))`,
				`max without (LABEL) (count_over_time(SEL [5m]))`,
				`sum(count_over_time(SEL [5m]))`,
				`max_over_time(SEL | label_format v="2" | unwrap v [5m]) without (env)`,
			} {
				ask(form, stages)
			}
		}
		// The stage writes the label that a stream stores empty.
		for _, form := range []string{`count_over_time(SEL [5m])`, `count(count_over_time(SEL [5m]))`, `max without (env) (count_over_time(SEL [5m]))`} {
			ask(form, `| json | label_format LABEL=""`)
		}
	}
}

// TestSeriesHoldMatchedColumnOnce: the label a selector matched in the ServiceName
// column is one with what the stream stores under service.name.
func TestSeriesHoldMatchedColumnOnce(t *testing.T) {
	at := seriesKeyStart
	columns := map[string]string{"service_name": "api"}
	db := logsTable(t, []string{
		logRow(at, columns, "info", "api", map[string]string{"job": "web"}, nil),
		logRow(at, columns, "info", "b", map[string]string{"job": "web", "service.name": "api"}, nil),
	})
	entries := []oracle.Entry{{TNanos: at.UnixNano(), Line: "api"}, {TNanos: at.UnixNano(), Line: "b"}}
	streams := []oracle.Stream{{Labels: map[string]string{"job": "web", "service_name": "api", DetectedLevelLabel: "info"}, Entries: entries}}
	for _, q := range []string{
		`count_over_time({service_name="api"}[5m])`,
		`count_over_time({service_name=~"a.+"} | drop pod [5m])`,
		`max(count_over_time({service_name=~"a.+"} | drop pod [5m]))`,
		`max by (service_name) (count_over_time({service_name="api"}[5m]))`,
		`max without (pod) (count_over_time({service_name=~"a.+"}[5m]))`,
		`sum by (service_name) (count_over_time({service_name="api"}[5m]))`,
		`sum by (service_name) (count_over_time({service_name="api"} | drop service_name [5m]))`,
		`sum by (service_name) (count_over_time({service_name="api"} | label_format service_name="x" [5m]))`,
		`max(count_over_time({service_name="api"} | label_format service_name="{{__line__}}" [5m]))`,
		// The rename writes on one line the label the other keeps.
		`count(count_over_time({service_name="api"} | regexp "^(?P<name>api)$" | label_format service_name=name [5m]))`,
		`max_over_time({service_name="api"} | regexp "(?P<n>.*)" | label_format n="2" | unwrap n [5m]) by (service_name)`,
		`max_over_time({service_name="api"} | regexp "(?P<n>.*)" | label_format n="2" | unwrap n [5m]) without (pod)`,
		`max_over_time({service_name="api"} | regexp "(?P<n>.*)" | label_format n="2" | unwrap n [5m]) without (service_name)`,
		`max(max_over_time({service_name=~"a.+"} | regexp "(?P<n>.*)" | label_format n="2" | unwrap n [5m]))`,
	} {
		t.Run(q, func(t *testing.T) {
			requireReferenceAnswer(t, db, streams, oracle.Query{Expr: q, Start: seriesKeyInstant.Start, End: seriesKeyInstant.End})
		})
	}
}

// TestSeriesDropMatchedLabel: an unwrap takes the label it reads out of the series
// and a stage the one it deletes or writes, also one that a selector matched in a
// column.
func TestSeriesDropMatchedLabel(t *testing.T) {
	at := seriesKeyStart
	db := logsTable(t, []string{
		logRow(at, map[string]string{"TraceId": "7"}, "info", "a", map[string]string{"job": "web"}, nil),
		logRow(at, map[string]string{"TraceId": "8"}, "info", "b", map[string]string{"job": "web"}, nil),
	})
	var streams []oracle.Stream
	for id, line := range map[string]string{"7": "a", "8": "b"} {
		streams = append(streams, oracle.Stream{
			Labels:  map[string]string{"job": "web", "TraceId": id, DetectedLevelLabel: "info"},
			Entries: []oracle.Entry{{TNanos: at.UnixNano(), Line: line}},
		})
	}
	for _, q := range []string{
		`sum_over_time({TraceId="7"} | unwrap TraceId [5m])`,
		`count(sum_over_time({TraceId=~".+"} | unwrap TraceId [5m]))`,
		`sum by (TraceId) (count_over_time({TraceId=~".+"} | drop TraceId [5m]))`,
		`sum by (TraceId) (count_over_time({TraceId=~".+"} | drop TraceId="7" [5m]))`,
		`max by (TraceId) (count_over_time({TraceId=~".+"} | label_format TraceId="x" [5m]))`,
	} {
		requireReferenceAnswer(t, db, streams, oracle.Query{Expr: q, Start: seriesKeyInstant.Start, End: seriesKeyInstant.End})
	}
}

// TestErrorSeriesHoldsMatchedColumnOnce: a sample whose unwrap failed has every
// label of its record, whatever the grouping
// (pkg/logql/log/labels.go::LabelsBuilder.GroupedLabels). The reference's engine
// answers a query with such a series by its error alone.
func TestErrorSeriesHoldsMatchedColumnOnce(t *testing.T) {
	db := logsTable(t, []string{
		logRow(seriesKeyStart, map[string]string{"service_name": "api"}, "info", "n=x", map[string]string{"job": "web", "service.name": "api"}, nil),
		logRow(seriesKeyStart, map[string]string{"service_name": "api"}, "info", "n=x", map[string]string{"job": "web"}, nil),
	})
	const q = `max_over_time({service_name="api"} | logfmt | unwrap n [5m]) by (job)`
	want := map[string]string{"job": "web", "service_name": "api", DetectedLevelLabel: "info", "n": "x", "__error__": "SampleExtractionErr"}
	got := seriesKeyAnswer(t, db, oracle.Query{Expr: q, Start: seriesKeyInstant.Start, End: seriesKeyInstant.End})
	if len(got) != 1 {
		t.Fatalf("%s answers %v, want one series", q, got)
	}
	delete(got[0].Labels, "__error_details__")
	if !maps.Equal(got[0].Labels, want) {
		t.Errorf("%s answers %v, want %v", q, got[0].Labels, want)
	}
}

// TestLogQueryReadsMatchedLabel requires the lines the reference answers of a log
// query whose stages read a label that the record holds in its column alone.
func TestLogQueryReadsMatchedLabel(t *testing.T) {
	at := seriesKeyStart
	const text, json = `TraceId=parsed`, `{"TraceId":"parsed"}`
	db := logsTable(t, []string{
		logRow(at, map[string]string{"TraceId": "abc", "service_name": "api"}, "info", "a", map[string]string{"job": "web"}, nil),
		logRow(at, map[string]string{"TraceId": "abd", "service_name": "api"}, "info", "b", map[string]string{"job": "web", "service.name": "api"}, nil),
		logRow(at, map[string]string{"TraceId": "stream", "service_name": "other"}, "info", text, map[string]string{"job": "web"}, nil),
		logRow(at, map[string]string{"TraceId": "stream", "service_name": "other"}, "info", json, map[string]string{"job": "web"}, nil),
	})
	streams := []oracle.Stream{
		{Labels: map[string]string{"job": "web", "TraceId": "stream", "service_name": "other"}, Entries: []oracle.Entry{{TNanos: at.UnixNano(), Line: text}, {TNanos: at.UnixNano(), Line: json}}},
		{Labels: map[string]string{"job": "web", "TraceId": "abc", "service_name": "api"}, Entries: []oracle.Entry{{TNanos: at.UnixNano(), Line: "a"}}},
		{Labels: map[string]string{"job": "web", "TraceId": "abd", "service_name": "api"}, Entries: []oracle.Entry{{TNanos: at.UnixNano(), Line: "b"}}},
	}
	for q, want := range map[string][]string{
		`{TraceId="abc"} | TraceId="abc"`:                                           {"a"},
		`{TraceId="abc"} | TraceId!="abc"`:                                          nil,
		`{TraceId=~"ab."} | TraceId="abd"`:                                          {"b"},
		`{TraceId=~"ab."} | TraceId!="abd"`:                                         {"a"},
		`{service_name="api"} | service_name="api"`:                                 {"a", "b"},
		`{TraceId=~"ab.", service_name="api"} | TraceId="abd" | service_name="api"`: {"b"},
		`{TraceId=~"ab."} | label_format id=TraceId | id="abc"`:                     {"a"},
		`{TraceId=~"ab."} | drop TraceId="abc" | TraceId=""`:                        {"a"},
		// A parser names a key of that name otherwise.
		`{TraceId="stream"} | logfmt | TraceId="stream" | TraceId_extracted="parsed"`:                            {text},
		`{TraceId="stream"} | logfmt TraceId | TraceId="stream" | TraceId_extracted="parsed"`:                    {text},
		`{TraceId="stream"} | json | TraceId="stream" | TraceId_extracted="parsed"`:                              {json},
		`{TraceId="stream"} | json TraceId="TraceId" | TraceId="stream" | TraceId_extracted="parsed"`:            {json},
		"{TraceId=\"stream\"} | pattern `TraceId=<TraceId>` | TraceId=\"stream\" | TraceId_extracted=\"parsed\"": {text},
		"{TraceId=\"stream\"} | regexp `=(?P<TraceId>.+)` | TraceId=\"stream\" | TraceId_extracted=\"parsed\"":   {text},
		`{TraceId="stream"} | logfmt | TraceId="parsed"`:                                                         nil,
	} {
		counted, err := oracle.Evaluate(t, streams, oracle.Query{Expr: `sum(count_over_time(` + q + `[5m]))`, Start: at.Add(time.Minute), End: at.Add(time.Minute)})
		if err != nil {
			t.Fatalf("reference engine: %v", err)
		}
		lines := 0.0
		for _, r := range counted {
			lines += r.Value
		}
		if lines != float64(len(want)) {
			t.Fatalf("%s: the reference answers %v lines, want %v", q, lines, want)
		}
		rows, err := db.Query("SELECT `" + LogLineColumn + "` FROM (" + labelStateStatement(t, q) + ") ORDER BY 1")
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var got []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			got = append(got, line)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s answers %v, want %v", q, got, want)
		}
	}
}

// TestLogQueryAnswersStreamsWithMatchedLabel requires the streams the reference
// answers of a log query whose selector matches a label that a record holds in its
// column, in its stored labels, or in both.
func TestLogQueryAnswersStreamsWithMatchedLabel(t *testing.T) {
	at := seriesKeyStart
	const parsed = `TraceId=p service_name=q n=1`
	records := []struct {
		traceID, service, line string
		stored                 map[string]string
	}{
		{"t1", "api", parsed, map[string]string{"job": "web"}},
		{"t1", "api", "b", map[string]string{"job": "web", "TraceId": "t1", "service.name": "api"}},
		{"", "", "c", map[string]string{"job": "web", "TraceId": "t1", "service_name": "api"}},
		{"t1", "api", `{"TraceId":"p","n":"1"}`, map[string]string{"job": "web"}},
		{"t2", "other", "e", map[string]string{"job": "batch"}},
		{"", "", "f", map[string]string{"job": "web"}},
		{"", "", "g", map[string]string{"job": "web", "TraceId": "t1", "service.name": "api"}},
		{"", "", "h", map[string]string{"job": "web", "TraceId": "t3", "service/name": "other"}},
		{"t1", "api", "i", map[string]string{"job": "web", "TraceId": "inner", "service.name": "inner"}},
		{"t1", "api", "j", map[string]string{"job": "web", "service_name": "inner", "service.name": "other"}},
	}
	var rows []string
	for _, r := range records {
		rows = append(rows, logRow(at, map[string]string{"TraceId": r.traceID, "service_name": r.service}, "info", r.line, r.stored, nil))
	}
	db := logsTable(t, rows)

	for _, sel := range []struct {
		selector string
		labels   []string // that it matches through a column
	}{
		{`{TraceId="t1"}`, []string{"TraceId"}},
		{`{TraceId=~"t.+"}`, []string{"TraceId"}},
		{`{job="web", TraceId!=""}`, []string{"TraceId"}},
		{`{service_name="api"}`, []string{"service_name"}},
		{`{service_name=~"api|other"}`, []string{"service_name"}},
		{`{TraceId=~"t.+", service_name="api"}`, []string{"TraceId", "service_name"}},
	} {
		var streams []oracle.Stream
		for _, r := range records {
			lbls := format.NormalizeLabelMap(r.stored)
			lbls[DetectedLevelLabel] = "info"
			for _, name := range sel.labels {
				if value := map[string]string{"TraceId": r.traceID, "service_name": r.service}[name]; value != "" {
					lbls[name] = value
				}
			}
			streams = append(streams, oracle.Stream{Labels: lbls, Entries: []oracle.Entry{{TNanos: at.UnixNano(), Line: r.line}}})
		}
		for _, stages := range []string{
			``,
			` | TraceId="t1"`,
			` | drop TraceId`,
			` | drop TraceId="t1"`,
			` | drop service_name, job`,
			` | keep job`,
			` | keep TraceId=~".*2", job`,
			` | keep service_name`,
			` | label_format TraceId="x"`,
			` | label_format was=TraceId`,
			` | label_format TraceId=job, service_name="{{.TraceId}}"`,
			` | drop TraceId | label_format TraceId="x"`,
			` | logfmt`,
			` |= "{" | json`,
			` |= "{" | json TraceId="n"`,
			` |= "n=1" | logfmt TraceId, service_name`,
			` | regexp "TraceId=(?P<TraceId>.)" | drop TraceId`,
			` | drop detected_level`,
			` | drop detected_level, TraceId | logfmt`,
		} {
			q := sel.selector + stages
			t.Run(q, func(t *testing.T) { requireReferenceStreams(t, db, streams, q) })
		}
	}
}

// TestLogQueryAnswersStreamsWithMatchedNumber requires the streams the reference
// answers of a log query whose selector matches a label in a column of numbers,
// where 0 stands for none. ClickHouse refuses to compare such a column with a text.
func TestLogQueryAnswersStreamsWithMatchedNumber(t *testing.T) {
	db := logsTable(t, []string{logRow(seriesKeyStart, nil, "", "unselected", nil, nil)})
	if _, err := db.Exec("ALTER TABLE otel_logs ADD COLUMN TraceFlags UInt8"); err != nil {
		t.Fatalf("add the column: %v", err)
	}
	records := []struct {
		severity, flags int
		line            string
		stored          map[string]string
	}{
		{9, 1, "SeverityNumber=5 a=1", nil},
		{17, 0, "b", nil},
		{17, 1, "c", map[string]string{"SeverityNumber": "17", "TraceFlags": "1"}},
		{0, 0, "d", map[string]string{"SeverityNumber": "9", "TraceFlags": "1"}},
		{5, 0, "e", nil},
	}
	for _, r := range records {
		if _, err := db.Exec(fmt.Sprintf("INSERT INTO otel_logs (Timestamp, SeverityText, SeverityNumber, TraceFlags, Body, ResourceAttributes) VALUES ('%s', 'INFO', %d, %d, '%s', %s)",
			seriesKeyStart.Format(time.DateTime), r.severity, r.flags, r.line, mapLiteral(r.stored))); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	for _, sel := range []struct {
		selector, label string
		column          func(severity, flags int) int
	}{
		{`{SeverityNumber=~"9|17"}`, "SeverityNumber", func(severity, _ int) int { return severity }},
		{`{SeverityNumber!=""}`, "SeverityNumber", func(severity, _ int) int { return severity }},
		{`{TraceFlags!=""}`, "TraceFlags", func(_, flags int) int { return flags }},
	} {
		var streams []oracle.Stream
		for _, r := range records {
			lbls := map[string]string{DetectedLevelLabel: "info"}
			maps.Copy(lbls, r.stored)
			if value := sel.column(r.severity, r.flags); value != 0 {
				lbls[sel.label] = strconv.Itoa(value)
			}
			streams = append(streams, oracle.Stream{Labels: lbls, Entries: []oracle.Entry{{TNanos: seriesKeyStart.UnixNano(), Line: r.line}}})
		}
		for _, stages := range []string{``, ` | logfmt`, ` | SeverityNumber="17"`, ` | drop SeverityNumber`, ` | keep TraceFlags`, ` | label_format x=SeverityNumber`} {
			requireReferenceStreams(t, db, streams, sel.selector+stages)
		}
	}
}

// requireReferenceStreams requires of ClickHouse the lines, each with the labels
// of its stream, that the reference answers the log query q with over streams.
func requireReferenceStreams(t *testing.T, db *sql.DB, streams []oracle.Stream, q string) {
	t.Helper()
	want, err := oracle.EvaluateLogs(t, streams, oracle.LogQuery{Expr: q, Start: seriesKeyStart, End: seriesKeyStart.Add(time.Minute)})
	if err != nil {
		t.Fatalf("%s: reference engine: %v", q, err)
	}
	if len(want) == 0 {
		t.Fatalf("%s: the reference answers no line", q)
	}
	var wanted []string
	for _, s := range want {
		for _, e := range s.Entries {
			wanted = append(wanted, fmt.Sprint(s.Labels, e.Line))
		}
	}
	slices.Sort(wanted)
	if got := answeredLines(t, db, q); !slices.Equal(got, wanted) {
		t.Errorf("%s answers\n got  %q\n want %q", q, got, wanted)
	}
}

// answeredLines is each line that ClickHouse answers the log query q with, behind
// the labels of its stream as the HTTP response names them, in order.
func answeredLines(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	rows, err := db.Query("SELECT `" + LogLineColumn + "`, toJSONString(`" + sampleAttributesCol + "`) FROM (" + labelStateStatement(t, q) + ")")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var line, attrs string
		if err := rows.Scan(&line, &attrs); err != nil {
			t.Fatalf("scan: %v", err)
		}
		var lbls map[string]string
		if err := json.Unmarshal([]byte(attrs), &lbls); err != nil {
			t.Fatalf("labels %q: %v", attrs, err)
		}
		out = append(out, fmt.Sprint(format.NormalizeLabelMap(lbls), line))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	slices.Sort(out)
	return out
}

// TestSeriesHashTellsLabelsApart pins that label sets hash alike only when they
// are the same, also where a name or value holds what [hashedIdentity] writes
// between them.
func TestSeriesHashTellsLabelsApart(t *testing.T) {
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sets := []string{
		`map()`,
		`map('a', '')`,
		`map('a', '1', 'b', '2')`,
		`map('a', '2', 'b', '1')`,
		`map('a', '1', 'c', '2')`,
		`map('a', '1,b:2')`,
		`map('a', '1\',\'b\':\'2')`,
		`map('a', '1\\', 'b', '2')`,
		`map('a\':\'1', '')`,
	}
	var arms []string
	for _, set := range append(sets, sets...) {
		arms = append(arms, "SELECT CAST("+set+", 'Map(LowCardinality(String), String)') AS m")
	}
	var hashes int
	query := "SELECT uniqExact(" + emittedSQL(t, hashedIdentity(&chplan.ColumnRef{Name: "m"}, nil)) + ") FROM (" + strings.Join(arms, " UNION ALL ") + ")"
	if err := db.QueryRow(query).Scan(&hashes); err != nil {
		t.Fatalf("query: %v\nsql: %s", err, query)
	}
	if hashes != len(sets) {
		t.Errorf("%d label sets have %d hashes", len(sets), hashes)
	}
}

// seriesKeyReferenceStreams is [seriesKeyStreams] as the reference holds them
// for a selector that matches label, with their structured metadata if metadata
// is set: cerberus answers it only where the query names it.
func seriesKeyReferenceStreams(label string, metadata bool) []oracle.Stream {
	var out []oracle.Stream
	for _, s := range seriesKeyStreams {
		lbls := maps.Clone(s.stored)
		lbls[label], lbls[DetectedLevelLabel] = s.columns[label], s.level
		if metadata {
			lbls["tenant"] = s.tenant
		}
		stream := oracle.Stream{Labels: lbls}
		for i := range s.lines {
			line, at := s.line(i)
			stream.Entries = append(stream.Entries, oracle.Entry{TNanos: at.UnixNano(), Line: line})
		}
		out = append(out, stream)
	}
	return out
}

// seriesKeyAnswer is what ClickHouse answers q with.
func seriesKeyAnswer(t *testing.T, db *sql.DB, q oracle.Query) []oracle.Result {
	t.Helper()
	out, err := clickHouseAnswer(t, db, q)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// clickHouseAnswer is what ClickHouse answers q with, or the error it or the
// lowering refuses it with.
func clickHouseAnswer(t *testing.T, db *sql.DB, q oracle.Query) ([]oracle.Result, error) {
	t.Helper()
	l := &Lang{Schema: schema.DefaultOTelLogs(), Start: q.Start, End: q.End, Step: q.Step}
	plan, meta, err := l.Parse(context.Background(), q.Expr)
	if err != nil {
		return nil, fmt.Errorf("lower: %w", err)
	}
	if plan, err = l.ProjectSamples(plan, meta); err != nil {
		return nil, fmt.Errorf("project: %w", err)
	}
	stmt, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		return nil, fmt.Errorf("emit: %w", err)
	}
	stmt = inlineOracleArgs(t, stmt, args)
	rows, err := db.Query("SELECT toJSONString(`" + sampleAttributesCol + "`), toUnixTimestamp64Milli(toDateTime64(`" + sampleTimeUnixCol + "`, 9)), toFloat64(`" + sampleValueCol + "`) FROM (" + stmt + ")")
	if err != nil {
		return nil, fmt.Errorf("query: %w\nsql: %s", err, stmt)
	}
	defer func() { _ = rows.Close() }()
	named := answersEmptyLabelsOf(t, q.Expr)
	var out []oracle.Result
	for rows.Next() {
		var attrs string
		var r oracle.Result
		if err := rows.Scan(&attrs, &r.TMillis, &r.Value); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		if err := json.Unmarshal([]byte(attrs), &r.Labels); err != nil {
			return nil, fmt.Errorf("labels %q: %w", attrs, err)
		}
		if !named {
			withoutEmpty(r.Labels)
		}
		r.Labels = format.NormalizeLabelMap(r.Labels)
		out = append(out, r)
	}
	return out, rows.Err()
}

// compareSamples orders samples by their labels, which fmt prints in key order,
// and time.
func compareSamples(a, b oracle.Result) int {
	return cmp.Or(strings.Compare(fmt.Sprint(a.Labels), fmt.Sprint(b.Labels)), cmp.Compare(a.TMillis, b.TMillis), cmp.Compare(a.Value, b.Value))
}

// sampleTolerance is the relative difference that adding the same floats in
// another order can make.
const sampleTolerance = 1e-9

// sameSample reports whether two samples are the same but for the order their
// values were added in.
func sameSample(a, b oracle.Result) bool {
	return maps.Equal(a.Labels, b.Labels) && a.TMillis == b.TMillis &&
		math.Abs(a.Value-b.Value) <= sampleTolerance*max(1, math.Abs(b.Value))
}
