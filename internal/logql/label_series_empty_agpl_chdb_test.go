//go:build chdb_agpl_oracle

package logql

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// emptyLabelRecord is a record whose line gives each label of fields, in order,
// a value or none, and whose stream stores the labels stored, beside job. An
// empty one of these is no label.
type emptyLabelRecord struct {
	fields []string
	stored map[string]string
}

// emptyLabelRecords tell a label with an empty value from no label and from any
// other value, beside a second such label and beside a stream label zone that is
// empty, has a value or is not there. The values of n add up to another sum for each set of records.
var emptyLabelRecords = []emptyLabelRecord{
	{fields: []string{"n=1", "p="}},
	{fields: []string{"n=2"}},
	{fields: []string{"n=4", "p=a"}},
	{fields: []string{"n=8", "p=a", "q="}},
	{fields: []string{"n=16", "q=b"}, stored: map[string]string{"zone": ""}},
	{fields: []string{"n=32", "p="}, stored: map[string]string{"zone": ""}},
	{fields: []string{"n=64"}, stored: map[string]string{"zone": ""}},
	{fields: []string{"n=128"}, stored: map[string]string{"zone": "z"}},
	{fields: []string{"n=256", "p="}, stored: map[string]string{"zone": "z"}},
	{fields: []string{"n=512", "zone="}, stored: map[string]string{"zone": ""}},
	{fields: []string{"n=1024", "zone="}, stored: map[string]string{"zone": "z"}},
	{fields: []string{"n=2048", "zone="}},
}

func (r emptyLabelRecord) logfmt() string { return strings.Join(r.fields, " ") }

func (r emptyLabelRecord) json() string {
	var line strings.Builder
	line.WriteString(`{"_entry":"x"`)
	for _, field := range r.fields {
		name, value, _ := strings.Cut(field, "=")
		fmt.Fprintf(&line, `,"%s":"%s"`, name, value)
	}
	return line.String() + "}"
}

// emptyLabelParsers are stages that find the labels of one encoding of the lines.
var emptyLabelParsers = []struct {
	line   func(emptyLabelRecord) string
	stages []string
}{
	{emptyLabelRecord.json, []string{`| json`, `| json n, p`, `| json n, r="p"`, `| json n, zone="nope"`, `| json n, zone`, `| unpack`}},
	{emptyLabelRecord.logfmt, []string{
		`| logfmt`,
		`| logfmt --keep-empty`,
		`| logfmt n, p`,
		`| logfmt n, zone`,
		`| logfmt n | logfmt --keep-empty`,
		"| regexp `n=(?P<n>\\d+)( p=(?P<p>\\w*))?`",
		"| logfmt | pattern `<_> p=<r>`",
	}},
}

// emptyLabelStages follow a parser: they write an empty value, copy one, and
// delete or select by one.
var emptyLabelStages = []string{
	``,
	`| label_format r=p`,
	`| label_format p=q`,
	`| label_format p=""`,
	`| label_format r="{{.p}}"`,
	`| label_format r="{{.p}}", p=q`,
	`| drop p`,
	`| drop p=""`,
	`| keep n, p`,
	`| keep n, p=""`,
	`| p=""`,
	`| p!=""`,
	`| drop p | label_format p=q`,
	`| label_format zone=""`,
	`| label_format zone=p`,
	`| label_format p=zone`,
	`| label_format zone="{{.zone}}"`,
	`| drop zone | label_format zone=p`,
	`| drop zone`,
	`| zone=""`,
}

// emptyLabelForms are the queries over SEL, a selector and its stages. A binary
// operation reads one record on each side: two series that differ in an empty
// label alone are one to it, which it refuses.
var emptyLabelForms = []string{
	`max_over_time(SEL | unwrap n [5m])`,
	`sum(max_over_time(SEL | unwrap n [5m]))`,
	`count(max_over_time(SEL | unwrap n [5m]))`,
	`count_over_time(SEL [5m])`,
	`count(count_over_time(SEL [5m]))`,
	`stddev(max_over_time(SEL | unwrap n [5m]))`,
	`topk(3, max_over_time(SEL | unwrap n [5m]))`,
	`max_over_time(SEL | unwrap n [5m]) without (q)`,
	`max_over_time(SEL | unwrap n [5m]) by (job)`,
	`sum without (q) (max_over_time(SEL | unwrap n [5m]))`,
	`count without (job) (count_over_time(SEL | drop n [5m]))`,
	`sum by (job) (max_over_time(SEL | unwrap n [5m]))`,
	`sum(count_over_time(SEL [5m]))`,
	`sort(max_over_time(SEL | unwrap n [5m]))`,
	`label_replace(max_over_time(SEL | unwrap n [5m]), "z", "$1", "p", "(.*)")`,
	`label_replace(max_over_time(SEL | unwrap n [5m]), "z", "$1", "job", "(x+)")`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) / max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) / on (p, r) max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) / ignoring (q) max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) / ignoring (q) group_left max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | unwrap n [5m]) and max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) or max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | unwrap n [5m]) unless ignoring (r) max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) by (job, none) or max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max without (q) (max_over_time(SEL | n="1" | unwrap n [5m])) or max_over_time(SEL | n="2" | unwrap n [5m])`,
	`label_replace(max_over_time(SEL | n="1" | unwrap n [5m]), "y", "", "p", "(.*)") / max by (job, _entry, detected_level) (max_over_time(SEL | n="2" | unwrap n [5m]))`,
}

// emptyLabelOperandForms aggregate something else than the series themselves. A
// range query of these answers an error (#5126).
var emptyLabelOperandForms = []string{
	`sum(topk(2, max_over_time(SEL | unwrap n [5m])))`,
	`sum(max_over_time(SEL | unwrap n [5m]) * 2)`,
	`count(label_replace(max_over_time(SEL | unwrap n [5m]), "z", "$1", "p", "(.*)"))`,
}

// emptyLabelFormStep is how many forms there are to one that runs over a chain of
// stages, as all of them take the lane too long. Every form runs over the first
// chain of each encoding that keeps an empty label.
const emptyLabelFormStep = 11

// TestSeriesHoldEmptyLabelsLikeReference requires the reference engine's own
// answer over records whose labels are empty: a label with an empty value that a
// stage wrote makes a series of its own, one the stream stores does not, and a
// binary operation matches either like no label. An answer names the label where
// the reference's does.
func TestSeriesHoldEmptyLabelsLikeReference(t *testing.T) {
	at := seriesKeyStart
	turn := 0
	for _, parser := range emptyLabelParsers {
		var rows []string
		var streams []oracle.Stream
		for _, r := range emptyLabelRecords {
			stored := map[string]string{"job": "web"}
			maps.Copy(stored, r.stored)
			rows = append(rows, logRow(at, nil, "info", parser.line(r), stored, nil))
			held := maps.Clone(stored)
			withoutEmpty(held)
			held[DetectedLevelLabel] = "info"
			entry := oracle.Entry{TMillis: at.UnixMilli(), Line: parser.line(r)}
			if i := slices.IndexFunc(streams, func(s oracle.Stream) bool { return maps.Equal(s.Labels, held) }); i >= 0 {
				streams[i].Entries = append(streams[i].Entries, entry)
			} else {
				streams = append(streams, oracle.Stream{Labels: held, Entries: []oracle.Entry{entry}})
			}
		}
		db := logsTable(t, rows)
		for _, parse := range parser.stages {
			for _, stage := range emptyLabelStages {
				turn++
				every := stage == "" && slices.Contains([]string{`| json`, `| logfmt --keep-empty`}, parse)
				for i, form := range slices.Concat(emptyLabelForms, emptyLabelOperandForms) {
					if !every && (i+turn)%emptyLabelFormStep != 0 {
						continue
					}
					q := seriesKeyInstant
					if i < len(emptyLabelForms) && (i/emptyLabelFormStep+turn)%2 == 0 {
						q = seriesKeyGrid
					}
					q.Expr = strings.ReplaceAll(form, "SEL", strings.TrimSpace(`{job="web"} `+parse+` `+stage))
					t.Run(fmt.Sprintf("%s step %v", q.Expr, q.Step), func(t *testing.T) {
						requireReferenceAnswer(t, db, streams, q)
					})
				}
			}
		}
	}
}

// TestMatchRefusesSeriesOfOneKey requires a binary operation to refuse an operand
// with two series that only an empty label, or nothing, tells apart, as the
// reference does.
func TestMatchRefusesSeriesOfOneKey(t *testing.T) {
	at := seriesKeyStart
	var rows []string
	var entries []oracle.Entry
	for _, line := range []string{`{"n":"4","p":""}`, `{"n":"5"}`, `{"n":"6","p":"a"}`} {
		rows = append(rows, logRow(at, nil, "info", line, map[string]string{"job": "web"}, nil))
		entries = append(entries, oracle.Entry{TMillis: at.UnixMilli(), Line: line})
	}
	db := logsTable(t, rows)
	streams := []oracle.Stream{{Labels: map[string]string{"job": "web", DetectedLevelLabel: "info"}, Entries: entries}}
	const x = `max_over_time({job="web"} | json | unwrap n [5m])`
	for _, form := range []string{
		x + ` / ` + x,
		x + ` / ignoring (q) ` + x,
		x + ` / on (p) ` + x,
		`sum without (n) (` + x + `) / sum without (n) (` + x + `)`,
		`label_replace(` + x + `, "p", "b", "p", ".*") / label_replace(` + x + `, "p", "b", "p", ".*")`,
	} {
		for _, q := range []oracle.Query{seriesKeyInstant, seriesKeyGrid} {
			q.Expr = form
			t.Run(fmt.Sprintf("%s step %v", q.Expr, q.Step), func(t *testing.T) {
				if want, err := oracle.Evaluate(t, streams, q); err == nil {
					t.Fatalf("the reference answers %v", want)
				}
				if got, err := clickHouseAnswer(t, db, q); err == nil {
					t.Errorf("answered %v, want an error", got)
				}
			})
		}
	}
}

// TestSeriesOfUnchangedLabelsLeaveOutEmptyOnes requires the reference's answer
// where no stage changed a label: an empty label the stream stores tells no two
// series apart, whatever column the selector reads.
func TestSeriesOfUnchangedLabelsLeaveOutEmptyOnes(t *testing.T) {
	at := seriesKeyStart
	columns := map[string]string{"service_name": "api", "TraceId": "t1"}
	db := logsTable(t, []string{
		logRow(at, columns, "info", "a", map[string]string{"job": "web", "env": ""}, nil),
		logRow(at, columns, "info", "b", map[string]string{"job": "web"}, nil),
	})
	entries := []oracle.Entry{{TMillis: at.UnixMilli(), Line: "a"}, {TMillis: at.UnixMilli(), Line: "b"}}
	for selector, matched := range map[string]string{`{TraceId="t1"}`: "TraceId", `{service_name="api"}`: "service_name", `{job="web"}`: "", `{SeverityText="INFO"}`: "SeverityText"} {
		held := map[string]string{"job": "web", DetectedLevelLabel: "info"}
		if matched != "" {
			held[matched] = map[string]string{"TraceId": "t1", "service_name": "api", "SeverityText": "INFO"}[matched]
		}
		streams := []oracle.Stream{{Labels: held, Entries: entries}}
		for _, form := range []string{
			`count_over_time(SEL[5m])`, `count(count_over_time(SEL[5m]))`, `sum(count_over_time(SEL[5m]))`, `count by (job) (count_over_time(SEL[5m]))`,
			`count_over_time(SEL | json | label_format env="" | drop __error__, __error_details__ [5m])`,
			`count_over_time(SEL | logfmt | label_format env="" [5m])`,
		} {
			for _, q := range []oracle.Query{seriesKeyInstant, seriesKeyGrid} {
				q.Expr = strings.ReplaceAll(form, "SEL", selector)
				t.Run(fmt.Sprintf("%s step %v", q.Expr, q.Step), func(t *testing.T) {
					requireReferenceAnswer(t, db, streams, q)
				})
			}
		}
	}
}

// TestStageWritesOverAnEmptyStreamLabel requires the reference's answer where a
// stage writes a label with an empty value that one stream stores empty, another
// with a value and a third not at all.
func TestStageWritesOverAnEmptyStreamLabel(t *testing.T) {
	at := seriesKeyStart
	for line, forms := range map[string][]string{
		`n=4 p=`: {
			`sum(max_over_time({job="web"} | logfmt n | label_format zone="" | unwrap n [5m]))`,
			`count(count_over_time({job="web"} | label_format zone="" [5m]))`,
			`max(count_over_time({job="web"} | logfmt p | label_format zone=p [5m]))`,
			`max_over_time({job="web"} | logfmt n | label_format zone="" | unwrap n [5m]) / max_over_time({job="web"} | logfmt n | label_format zone="" | unwrap n [5m])`,
			`count_over_time({job="web"} | label_format zone="" [5m])`,
			`count_over_time({job="web"} | logfmt n, zone="nope" [5m])`,
			`count_over_time({job="web"} | label_format zone="" | drop zone [5m])`,
			`count_over_time({job="web"} | drop zone | label_format zone="" [5m])`,
		},
		`{"n":"4","zone":""}`: {
			`count_over_time({job="web"} | json [5m])`,
			`absent_over_time({job="none", p=""} | json [5m])`,
			`count_over_time({job="web"} | json n, zone [5m])`,
			`count_over_time({job="web"} | json n, job="zone" [5m])`,
			`count(max_over_time({job="web"} | json | unwrap n [5m]))`,
		},
	} {
		zones := []map[string]string{{"zone": ""}, {"zone": "z"}, {}}
		rows := make([]string, len(zones))
		for i, stored := range zones {
			stored["job"] = "web"
			rows[i] = logRow(at, nil, "info", line, stored, nil)
		}
		db := logsTable(t, rows)
		entry := oracle.Entry{TMillis: at.UnixMilli(), Line: line}
		streams := []oracle.Stream{
			{Labels: map[string]string{"job": "web", DetectedLevelLabel: "info"}, Entries: []oracle.Entry{entry, entry}},
			{Labels: map[string]string{"job": "web", "zone": "z", DetectedLevelLabel: "info"}, Entries: []oracle.Entry{entry}},
		}
		for _, form := range forms {
			for _, q := range []oracle.Query{seriesKeyInstant, seriesKeyGrid} {
				q.Expr = form
				t.Run(fmt.Sprintf("%s step %v", q.Expr, q.Step), func(t *testing.T) {
					requireReferenceAnswer(t, db, streams, q)
				})
			}
		}
	}
}

// answersEmptyLabelsOf reports whether the response to query names empty labels.
func answersEmptyLabelsOf(t *testing.T, query string) bool {
	t.Helper()
	expr, err := syntax.ParseExpr(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	return AnswersEmptyLabels(expr)
}

// withoutEmpty deletes the empty labels of lbls.
func withoutEmpty(lbls map[string]string) {
	maps.DeleteFunc(lbls, func(_, v string) bool { return v == "" })
}
