//go:build chdb_agpl_oracle

package logql

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// emptyLabelRecord is a record whose line gives each label of fields, in order, a
// value or none, and whose stream stores the labels stored beside job. An empty
// one of these is no label.
type emptyLabelRecord struct {
	fields []string
	stored map[string]string
}

func (r emptyLabelRecord) logfmt() string { return strings.Join(r.fields, " ") }

// json is the line as an object, which `| unpack` reads as well for its _entry.
func (r emptyLabelRecord) json() string {
	var line strings.Builder
	line.WriteString(`{"_entry":"x"`)
	for _, field := range r.fields {
		name, value, _ := strings.Cut(field, "=")
		fmt.Fprintf(&line, `,%q:%q`, name, value)
	}
	return line.String() + "}"
}

// linesPerSecond puts the longest set of records in the window of the queries.
const linesPerSecond = 4

// emptyLabelTable is a table of records as line encodes them, and
// the streams the reference reads them from.
func emptyLabelTable(t *testing.T, records []emptyLabelRecord, line func(emptyLabelRecord) string) (*sql.DB, []oracle.Stream) {
	t.Helper()
	var rows []string
	var streams []oracle.Stream
	byLabels := map[string]int{}
	for i, r := range records {
		at := seriesKeyStart.Add(time.Duration(i/linesPerSecond) * time.Second)
		resource := map[string]string{"job": "web"}
		lbls := map[string]string{"job": "web", DetectedLevelLabel: "info"}
		for name, value := range r.stored {
			resource[name] = value
			if value != "" {
				lbls[name] = value
			}
		}
		rows = append(rows, logRow(at, nil, "info", line(r), resource, nil))
		key := fmt.Sprint(lbls)
		if _, ok := byLabels[key]; !ok {
			byLabels[key] = len(streams)
			streams = append(streams, oracle.Stream{Labels: lbls})
		}
		s := &streams[byLabels[key]]
		s.Entries = append(s.Entries, oracle.Entry{TMillis: at.UnixMilli(), Line: line(r)})
	}
	return logsTable(t, rows), streams
}

// emptyLabelForms are the queries whose answer depends on which records are one
// series. SEL is a selector and its stages.
var emptyLabelForms = []string{
	`max_over_time(SEL | unwrap n [5m])`,
	`sum_over_time(SEL | unwrap n [5m])`,
	`max_over_time(SEL | unwrap n [5m]) without (q)`,
	`sum(max_over_time(SEL | unwrap n [5m]))`,
	`sum(avg_over_time(SEL | unwrap n [5m]))`,
	`count(max_over_time(SEL | unwrap n [5m]))`,
	`min(sum_over_time(SEL | unwrap n [5m]))`,
	`max(sum_over_time(SEL | unwrap n [5m]))`,
	`avg(max_over_time(SEL | unwrap n [5m]))`,
	`topk(3, max_over_time(SEL | unwrap n [5m]))`,
	`sum by (job) (max_over_time(SEL | unwrap n [5m]))`,
	`sum without (q) (max_over_time(SEL | unwrap n [5m]))`,
	`max_over_time(SEL | unwrap n [5m]) * 2`,
}

// emptyLabelRangeStep is how many forms there are to one that is a range query as
// well.
const emptyLabelRangeStep = 4

// requireEmptyLabelAnswers requires the reference's answer of each form over sel,
// at an instant and, for some, over a range.
func requireEmptyLabelAnswers(t *testing.T, db *sql.DB, streams []oracle.Stream, sel string, forms []string) {
	t.Helper()
	for i, form := range forms {
		q := strings.ReplaceAll(form, "SEL", sel)
		times := []oracle.Query{seriesKeyInstant}
		if i%emptyLabelRangeStep == 0 {
			times = append(times, seriesKeyGrid)
		}
		for _, at := range times {
			at.Expr = q
			t.Run(fmt.Sprintf("%s step %s", q, at.Step), func(t *testing.T) {
				requireReferenceAnswer(t, db, streams, at)
			})
		}
	}
}

// TestUnwrappedSeriesDifferInAnEmptyLabel: a label that a stage writes empty on
// one line and not at all on another tells two series apart, behind an unwrap.
func TestUnwrappedSeriesDifferInAnEmptyLabel(t *testing.T) {
	records := []emptyLabelRecord{
		{fields: []string{"n=1", "p="}},
		{fields: []string{"n=2"}},
		{fields: []string{"n=4", "p=a"}},
		{fields: []string{"n=8", "p=a", "q="}},
		{fields: []string{"n=16", "q=b"}},
	}
	for _, enc := range []struct {
		line   func(emptyLabelRecord) string
		stages []string
	}{
		{emptyLabelRecord.json, []string{`| json`, `| unpack`, `| json | drop q`, `| json n | unpack`}},
		{emptyLabelRecord.logfmt, []string{
			`| logfmt --keep-empty`,
			"| logfmt n | pattern `<_> p=<p>`",
			"| regexp `n=(?P<n>\\d+)` | regexp `p=(?P<p>[a-z]*)`",
		}},
	} {
		db, streams := emptyLabelTable(t, records, enc.line)
		for _, stages := range enc.stages {
			requireEmptyLabelAnswers(t, db, streams, `{job="web"} `+stages, emptyLabelForms)
		}
	}
}

// TestUnwrappedSeriesOfAccessLogs is the same over lines of a request log, of
// which three in ten have an empty user and three in ten none.
func TestUnwrappedSeriesOfAccessLogs(t *testing.T) {
	const lines, tenths, empty, absent, users = 600, 10, 3, 6, 5
	records := make([]emptyLabelRecord, lines)
	for i := range records {
		h := i * 7919 % 10007 // spreads the fields over each other
		records[i].fields = []string{
			fmt.Sprintf("n=%d", 20<<(h%5)),
			fmt.Sprintf("status=%d", 200+h/5%3),
			fmt.Sprintf("route=/%d", h/15%4),
		}
		switch u := h / 60 % tenths; {
		case u < empty:
			records[i].fields = append(records[i].fields, "user=")
		case u >= absent:
			records[i].fields = append(records[i].fields, fmt.Sprintf("user=u%d", h/600%users))
		}
	}
	db, streams := emptyLabelTable(t, records, emptyLabelRecord.json)
	requireEmptyLabelAnswers(t, db, streams, `{job="web"} | json`, []string{
		`max_over_time(SEL | unwrap n [5m])`,
		`sum by (status) (max_over_time(SEL | unwrap n [5m]))`,
		`count(max_over_time(SEL | unwrap n [5m]))`,
		`max(sum_over_time(SEL | unwrap n [5m]))`,
		`sum(avg_over_time(SEL | unwrap n [5m]))`,
	})
}

// TestUnwrappedSeriesWithoutAnEmptyLabel: an empty label that a stream stores or
// that a `| logfmt` finds is no label, and one that a stage writes on every line
// tells no series apart.
func TestUnwrappedSeriesWithoutAnEmptyLabel(t *testing.T) {
	stored := map[string]string{"zone": ""}
	records := []emptyLabelRecord{
		{fields: []string{"n=1", "p="}, stored: stored},
		{fields: []string{"n=2", "p="}},
		{fields: []string{"n=4"}, stored: stored},
		{fields: []string{"n=8"}},
		{fields: []string{"n=16", "p=a"}, stored: map[string]string{"zone": "z"}},
	}
	for _, enc := range []struct {
		line   func(emptyLabelRecord) string
		stages []string
	}{
		{emptyLabelRecord.json, []string{
			`| json`, `| unpack`, `| json n, p`, `| json n, p | label_format zone=""`,
		}},
		{emptyLabelRecord.logfmt, []string{
			`| logfmt`, `| logfmt --keep-empty`, `| logfmt n, p | label_format zone=""`,
			"| regexp `n=(?P<n>\\d+)( p=(?P<p>[a-z]*))?` | label_format zone=\"\"",
			"| logfmt | regexp `(?P<r>n)=`",
		}},
	} {
		db, streams := emptyLabelTable(t, records, enc.line)
		for _, stages := range enc.stages {
			requireEmptyLabelAnswers(t, db, streams, `{job="web"} `+stages, emptyLabelForms)
		}
	}
}

// TestUnwrappedSeriesOfALabelWrittenEmptyOverTheStreams: a label that a stage writes
// empty is one for a stream that stores a value for it as for one that does not.
func TestUnwrappedSeriesOfALabelWrittenEmptyOverTheStreams(t *testing.T) {
	db, streams := emptyLabelTable(t, []emptyLabelRecord{
		{fields: []string{"n=1", "p=a"}, stored: map[string]string{"zone": "z"}},
		{fields: []string{"n=2", "p=a"}},
	}, emptyLabelRecord.logfmt)
	requireEmptyLabelAnswers(t, db, streams,
		"{job=\"web\"} | logfmt n | regexp `p=(?P<p>[a-z]*)` | label_format zone=\"\"", emptyLabelForms)
}

// TestUnwrappedSeriesOfAMatchedColumnDifferInAnEmptyLabel is the same where the
// selector matches a column, so that an aggregation keeps the hash of the labels.
func TestUnwrappedSeriesOfAMatchedColumnDifferInAnEmptyLabel(t *testing.T) {
	var rows []string
	var streams []oracle.Stream
	for _, trace := range []string{"t1", "t2"} {
		s := oracle.Stream{Labels: map[string]string{"job": "web", "TraceId": trace, DetectedLevelLabel: "info"}}
		for i, line := range []string{`{"n":"1","p":""}`, `{"n":"2"}`, `{"n":"4","p":"a"}`} {
			at := seriesKeyStart.Add(time.Duration(i) * time.Second)
			rows = append(rows, logRow(at, map[string]string{"TraceId": trace}, "info", line, map[string]string{"job": "web"}, nil))
			s.Entries = append(s.Entries, oracle.Entry{TMillis: at.UnixMilli(), Line: line})
		}
		streams = append(streams, s)
	}
	requireEmptyLabelAnswers(t, logsTable(t, rows), streams, `{TraceId=~"t.+"} | json`, []string{
		`count(max_over_time(SEL | unwrap n [5m]))`,
		`max by (job) (sum_over_time(SEL | unwrap n [5m]))`,
	})
}
