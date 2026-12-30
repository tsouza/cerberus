//go:build chdb_agpl_oracle

package logql

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// emptyLabelRecord is a record whose line gives each label of fields, in order,
// a value or none, and whose stream stores the label env with an empty value
// where emptyStream is set.
type emptyLabelRecord struct {
	fields      []string
	emptyStream bool
}

// emptyLabelRecords tell a label with an empty value from no label and from any
// other value, beside a second such label and beside a stream label that is
// empty. The values of n add up to another sum for each set of records.
var emptyLabelRecords = []emptyLabelRecord{
	{fields: []string{"n=1", "p="}},
	{fields: []string{"n=2"}},
	{fields: []string{"n=4", "p=a"}},
	{fields: []string{"n=8", "p=a", "q="}},
	{fields: []string{"n=16", "q=b"}, emptyStream: true},
	{fields: []string{"n=32", "p="}, emptyStream: true},
	{fields: []string{"n=64"}, emptyStream: true},
}

func (r emptyLabelRecord) logfmt() string { return strings.Join(r.fields, " ") }

func (r emptyLabelRecord) json() string {
	var line strings.Builder
	line.WriteString(`{"_entry":"x"`)
	for _, field := range r.fields {
		name, value, _ := strings.Cut(field, "=")
		line.WriteString(fmt.Sprintf(`,"%s":"%s"`, name, value))
	}
	return line.String() + "}"
}

// emptyLabelParsers are stages that find the labels of one encoding of the lines.
var emptyLabelParsers = []struct {
	line   func(emptyLabelRecord) string
	stages []string
}{
	{emptyLabelRecord.json, []string{`| json`, `| json n, p`, `| json n, r="p"`, `| unpack`}},
	{emptyLabelRecord.logfmt, []string{
		`| logfmt`,
		`| logfmt --keep-empty`,
		`| logfmt n, p`,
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
	`max_over_time(SEL | n="1" | unwrap n [5m]) / max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) / on (p, r) max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) / ignoring (q) max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) / ignoring (q) group_left max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | unwrap n [5m]) and max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | n="1" | unwrap n [5m]) or max_over_time(SEL | n="2" | unwrap n [5m])`,
	`max_over_time(SEL | unwrap n [5m]) unless ignoring (r) max_over_time(SEL | n="2" | unwrap n [5m])`,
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
// binary operation matches either like no label. The response names no empty
// label, so two series of an answer can look alike.
func TestSeriesHoldEmptyLabelsLikeReference(t *testing.T) {
	at := seriesKeyStart
	turn := 0
	for _, parser := range emptyLabelParsers {
		var rows []string
		var entries []oracle.Entry
		for _, r := range emptyLabelRecords {
			stored := map[string]string{"job": "web"}
			if r.emptyStream {
				stored["env"] = ""
			}
			rows = append(rows, logRow(at, nil, "info", parser.line(r), stored, nil))
			entries = append(entries, oracle.Entry{TMillis: at.UnixMilli(), Line: parser.line(r)})
		}
		db := logsTable(t, rows)
		streams := []oracle.Stream{{Labels: map[string]string{"job": "web", DetectedLevelLabel: "info"}, Entries: entries}}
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

// withoutEmpty deletes the empty labels of lbls, which the response leaves out.
func withoutEmpty(lbls map[string]string) {
	maps.DeleteFunc(lbls, func(_, v string) bool { return v == "" })
}
