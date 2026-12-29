//go:build chdb_agpl_oracle

package logql

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// renameSource is a parser stage that extracts `lvl`, and a line that gives it
// a value, an empty one and none, and one the parser does not read. %d in a
// line is the record.
type renameSource struct {
	stage                         string
	valued, empty, absent, unread string
}

var renameSources = []renameSource{
	{`| logfmt`, `id=%d lvl=error n=7`, `id=%d lvl= n=7`, `id=%d n=7`, `%d plain text`},
	{`| logfmt`, `id=%d lvl="error"`, `id=%d lvl="" n=7`, `id=%d`, ``},
	{`| logfmt --keep-empty`, `id=%d lvl=error n=7`, `id=%d lvl= n=7`, `id=%d n=7`, `%d`},
	{`| logfmt lvl`, `id=%d lvl=error n=7`, `id=%d lvl= n=7`, `id=%d n=7`, `%d plain text`},
	{`| json`, `{"id":%d,"lvl":"error"}`, `{"id":%d,"lvl":""}`, `{"id":%d}`, `%d plain text`},
	{`| json lvl`, `{"id":%d,"lvl":"error"}`, `{"id":%d,"lvl":""}`, `{"id":%d}`, `%d plain text`},
	{"| regexp `lvl=(?P<lvl>\\w*)`", `%d lvl=error`, `%d lvl=`, `%d`, ``},
	{"| regexp `^\\d+( lvl=(?P<lvl>\\w+))?$`", `%d lvl=error`, `%d`, `%d lvl=`, `%d plain text`},
	{"| pattern `<_> lvl=<lvl> end`", `%d lvl=error end`, `%d lvl= end`, `%d end`, `%d plain text`},
	{`| unpack`, `{"_entry":"%d","lvl":"error"}`, `{"_entry":"%d","lvl":""}`, `{"_entry":"%d"}`, `%d plain text`},
}

// renameTargets are what a rename of `lvl` writes over: the level, a label the
// structured metadata holds and one the stream holds.
var renameTargets = []string{DetectedLevelLabel, "held", "zone"}

// rows are two records for each of p's lines, whose targets hold the value the
// line gives and another one.
func (p renameSource) rows() []labelStateRow {
	var rows []labelStateRow
	for _, form := range []string{p.valued, p.empty, p.absent, p.unread} {
		for _, stored := range []string{"error", "info"} {
			id := len(rows) + 1
			rows = append(rows, labelStateRow{
				line: strings.Replace(form, "%d", strconv.Itoa(id), 1), severity: strings.ToUpper(stored), level: stored,
				resource: map[string]string{"job": "api", "zone": stored},
				metadata: map[string]string{matrixRecord: strconv.Itoa(id), "held": stored},
			})
		}
	}
	return rows
}

// TestRenameOfExtractedLabelMatchesReference renames the label each parser
// extracts, from a line that holds a value, an empty one, none, and one the
// parser does not read, onto a label the record has, and compares what a filter
// and a grouping read with the reference.
func TestRenameOfExtractedLabelMatchesReference(t *testing.T) {
	db := labelStateTable(t)
	for _, p := range renameSources {
		rows := p.rows()
		if _, err := db.Exec("TRUNCATE TABLE otel_logs"); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		insertLabelStateRows(t, db, rows)
		for _, target := range renameTargets {
			l := matrixLabel{name: target}
			chain := fmt.Sprintf(`{job="api"} %s | label_format %s=lvl`, p.stage, target)
			var queries []matrixQuery
			for _, m := range []string{`="error"`, `!="error"`, `=""`} {
				queries = append(queries, matrixQuery{text: chain + " | " + target + m})
			}
			for i, have := range matrixAnswers(t, db, l, queries) {
				if want := l.referenceLines(t, queries[i].text, rows); !slices.Equal(have, want) {
					t.Errorf("%s\n%s", queries[i].text, lineDifference(have, want))
				}
			}
			metric := fmt.Sprintf(`sum by (%s, %s) (count_over_time(%s [5m]))`, matrixRecord, target, chain)
			if have, want := labelStateAnswer(t, db, metric), labelStateReference(t, metric, rows); !slices.Equal(have, want) {
				t.Errorf("%s\n%s", metric, lineDifference(have, want))
			}
		}
	}
}

// TestFixedNameParserKeepsDottedStreamLabel extracts a label the stream stores
// under a dotted spelling, which keeps the stream's value and leaves the line's
// under another name. A filter on the label itself after a parser alone does not
// find the dotted key (#5112).
func TestFixedNameParserKeepsDottedStreamLabel(t *testing.T) {
	var rows []labelStateRow
	for _, resource := range []map[string]string{{"k8s.pod.name": "p1"}, {"k8s.pod.name": "p2"}, {"k8s_pod_name": "p1"}, {}} {
		for _, line := range []string{"k8s_pod_name=p2 rec=%d", "rec=%d", `{"k8s_pod_name":"p2","rec":%d}`} {
			resource["job"] = "api"
			rec := strconv.Itoa(len(rows))
			rows = append(rows, labelStateRow{
				line: strings.Replace(line, "%d", rec, 1), severity: "INFO", level: "info",
				resource: resource, metadata: map[string]string{matrixRecord: rec},
			})
		}
	}
	db := labelStateTable(t)
	insertLabelStateRows(t, db, rows)
	for _, stage := range []string{
		"| regexp `k8s_pod_name\\W+(?P<k8s_pod_name>\\w+)`",
		`| logfmt k8s_pod_name`,
		`| json k8s_pod_name | drop __error__`,
	} {
		for _, grouping := range []string{"k8s_pod_name", "k8s_pod_name, k8s_pod_name_extracted"} {
			q := fmt.Sprintf(`sum by (%s, %s) (count_over_time({job="api"} %s [5m]))`, matrixRecord, grouping, stage)
			if got, want := labelStateAnswer(t, db, q), labelStateReference(t, q, rows); !slices.Equal(got, want) {
				t.Errorf("%s\n%s", q, lineDifference(got, want))
			}
		}
		q := `{job="api"} ` + stage + ` | k8s_pod_name_extracted="p2"`
		l := matrixLabel{name: "k8s_pod_name_extracted"}
		if got, want := matrixAnswers(t, db, l, []matrixQuery{{text: q}})[0], l.referenceLines(t, q, rows); !slices.Equal(got, want) {
			t.Errorf("%s\n%s", q, lineDifference(got, want))
		}
	}
}
