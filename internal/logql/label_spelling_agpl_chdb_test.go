//go:build chdb_agpl_oracle

package logql

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// spelledLabel is a label a resource attribute can store under other names.
const spelledLabel = "k8s_pod"

// spelledStreams are the attributes a stream stores [spelledLabel] with: none,
// or its own name, a dotted one and one with a slash, with the first value of a
// [spelledValueSet], the second and, under another name, an empty one. A parser
// takes an empty value under the label's own name for a label (#5023).
func spelledStreams(v spelledValueSet) []map[string]string {
	streams := []map[string]string{{}, {"k8s.pod": ""}, {"k8s/pod": ""}}
	for _, key := range []string{spelledLabel, "k8s.pod", "k8s/pod"} {
		for _, value := range []string{v.a, v.b} {
			streams = append(streams, map[string]string{key: value})
		}
	}
	return streams
}

// spelledValueSet is two values of [spelledLabel] and the filters that tell
// them apart. ClickHouse takes seconds to plan a log query with one of counted,
// so those run as counts alone.
type spelledValueSet struct {
	a, b             string
	filters, counted []string
}

var spelledValueSets = []spelledValueSet{
	{a: "3", b: "7", filters: []string{`="3"`, `!="3"`, `=~"3|q"`, `!~"3|q"`, `=""`, `!=""`, ` > 5`, ` <= 5`}, counted: []string{` > 5B`}},
	{a: "3s", b: "7s", counted: []string{` > 5s`}},
	{a: "10.0.0.3", b: "10.0.0.7", filters: []string{`=ip("10.0.0.3")`, `!=ip("10.0.0.3")`}},
}

// spelledParser is a line format, %s its fields, and the stages that extract
// [spelledLabel] from it.
type spelledParser struct {
	line   func(id int, value string) string
	stages []string
}

func logfmtLine(id int, value string) string {
	if value == matrixAbsent {
		return fmt.Sprintf("id=%d end=1", id)
	}
	return fmt.Sprintf("id=%d %s=%s end=1", id, spelledLabel, value)
}

func jsonLine(id int, value string) string {
	if value == matrixAbsent {
		return fmt.Sprintf(`{"_entry":"%d"}`, id)
	}
	return fmt.Sprintf(`{"_entry":"%d",%q:%q}`, id, spelledLabel, value)
}

var spelledParsers = []spelledParser{
	{logfmtLine, []string{
		"| logfmt",
		"| logfmt " + spelledLabel,
		"| regexp `" + spelledLabel + `=(?P<` + spelledLabel + `>\S+)` + "`",
		"| pattern `<_> " + spelledLabel + "=<" + spelledLabel + "> end=<_>`",
		"| logfmt | id != \"q\"",
	}},
	{jsonLine, []string{"| json", "| json " + spelledLabel, "| unpack"}},
}

// spelledMetrics are the range aggregations that show what a filter keeps: a
// count and a grouping by the label.
var spelledMetrics = []string{
	`sum by (` + matrixRecord + `) (count_over_time(%s [5m]))`,
	`sum by (` + matrixRecord + `, ` + spelledLabel + `) (count_over_time(%s [5m]))`,
}

// The lane runs a range aggregation over one in spelledMetricStep of the log
// queries it compares, a step that shares no factor with the numbers of stages and filters.
const spelledMetricStep = 5

// spelledMetadata are the structured metadata a record stores [spelledLabel]
// with: none, or the second value under its own name or a dotted one.
func spelledMetadata(v spelledValueSet) []map[string]string {
	return []map[string]string{{}, {spelledLabel: v.b}, {"k8s.pod": v.b}}
}

// spelledRows are a record for every one of v's streams, its structured metadata
// and every value the line holds the label with.
func spelledRows(v spelledValueSet, line func(id int, value string) string) []labelStateRow {
	var rows []labelStateRow
	for _, stream := range spelledStreams(v) {
		for _, metadata := range spelledMetadata(v) {
			for _, field := range []string{matrixAbsent, v.a, v.b} {
				id := len(rows)
				r := labelStateRow{line: line(id, field), severity: "INFO", level: "info", resource: map[string]string{"job": "api"}, metadata: map[string]string{matrixRecord: strconv.Itoa(id)}}
				maps.Copy(r.resource, stream)
				maps.Copy(r.metadata, metadata)
				rows = append(rows, r)
			}
		}
	}
	return rows
}

// spelledQueries are the log queries that filter on [spelledLabel] after each
// of stages.
func spelledQueries(stages, filters []string) []matrixQuery {
	var queries []matrixQuery
	for _, stage := range stages {
		for _, filter := range filters {
			queries = append(queries, matrixQuery{text: `{job="api"} ` + stage + ` | ` + spelledLabel + filter})
		}
	}
	return queries
}

// TestParsedLabelFilterFindsEverySpelling filters on a label right after each
// parser, over streams that store it under each spelling, and compares the
// lines, the counts and the groups with the reference.
func TestParsedLabelFilterFindsEverySpelling(t *testing.T) {
	db := labelStateTable(t)
	l := matrixLabel{name: spelledLabel}
	lines := func(answers []string) []string {
		var out []string
		for _, answer := range answers {
			line, _, _ := strings.Cut(answer, matrixPrints)
			out = append(out, line)
		}
		return out
	}
	for _, p := range spelledParsers {
		for _, v := range spelledValueSets {
			rows := spelledRows(v, p.line)
			if _, err := db.Exec("TRUNCATE TABLE otel_logs"); err != nil {
				t.Fatalf("truncate: %v", err)
			}
			insertLabelStateRows(t, db, rows)
			queries, counted := spelledQueries(p.stages, v.filters), spelledQueries(p.stages, v.counted)
			for batch := range slices.Chunk(queries, matrixQueriesPerStatement) {
				for i, answers := range matrixAnswers(t, db, l, batch) {
					if have, want := lines(answers), lines(l.referenceLines(t, batch[i].text, rows)); !slices.Equal(have, want) {
						t.Errorf("%s\n%s", batch[i].text, lineDifference(have, want))
					}
				}
			}
			for i := 0; i < len(queries); i += spelledMetricStep {
				counted = append(counted, queries[i])
			}
			for i, over := range counted {
				q := fmt.Sprintf(spelledMetrics[i%len(spelledMetrics)], over.text)
				if have, want := labelStateAnswer(t, db, q), labelStateReference(t, q, rows); !slices.Equal(have, want) {
					t.Errorf("%s\n%s", q, lineDifference(have, want))
				}
			}
		}
	}
}
