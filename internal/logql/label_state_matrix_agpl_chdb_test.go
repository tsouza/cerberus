//go:build chdb_agpl_oracle

package logql

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	lokisyntax "github.com/grafana/loki/v3/pkg/logql/syntax"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// matrixLabel is a label the matrix filters on: the keys the stream and the
// structured metadata store it under, and the two values a record gives it.
type matrixLabel struct {
	name, a, b string
	keys       []matrixKeys
}

type matrixKeys struct{ stream, metadata string }

// matrixLabels are a plain name, a name stored under dotted spellings and the
// derived level.
var matrixLabels = []matrixLabel{
	{name: "msg", a: "a", b: "b", keys: []matrixKeys{{"msg", "msg"}}},
	{name: "k8s_pod", a: "a", b: "b", keys: []matrixKeys{{"k8s.pod", "k8s_pod"}, {"k8s_pod", "k8s.pod"}, {"k8s.pod", "k8s.pod"}}},
	{name: "detected_level", a: "error", b: "warn", keys: []matrixKeys{{"detected_level", "detected_level"}}},
}

// matrixAbsent stands for a place that does not have the label.
const matrixAbsent = "-"

// matrixRow is a record of the matrix, with what the stream, the structured
// metadata and the line hold the label with.
type matrixRow struct {
	labelStateRow
	stream, metadata, field string
	// dotted is set where the stream stores the label under a dotted key.
	dotted bool
}

// rows are the records of l's stream, one for every combination of what the
// stream, the structured metadata and the line hold it with, the line being
// logfmt or JSON. Every line is its own, so an answer names its records.
func (l matrixLabel) rows() []matrixRow {
	var rows []matrixRow
	for _, keys := range l.keys {
		for _, stream := range []string{matrixAbsent, "", l.a, l.b} {
			for _, metadata := range []string{matrixAbsent, "", l.a, l.b} {
				for _, field := range []string{matrixAbsent, l.a, l.b} {
					for _, json := range []bool{false, true} {
						rows = append(rows, l.row(len(rows), keys, stream, metadata, field, json))
					}
				}
			}
		}
	}
	return rows
}

func (l matrixLabel) row(id int, keys matrixKeys, stream, metadata, field string, json bool) matrixRow {
	rec := strconv.Itoa(id)
	r := labelStateRow{
		line: "id=" + rec, severity: "INFO", level: "info",
		resource: map[string]string{"job": l.name},
		metadata: map[string]string{matrixRecord: rec, "n": "3"},
	}
	if stream != matrixAbsent {
		r.resource[keys.stream] = stream
	}
	if metadata != matrixAbsent {
		r.metadata[keys.metadata] = metadata
	}
	if metadata != matrixAbsent && metadata != "" && l.name == DetectedLevelLabel {
		r.level = metadata
	}
	if field != matrixAbsent {
		r.line += " " + l.name + "=" + field
	}
	if json {
		r.line = `{"` + strings.NewReplacer("=", `":"`, " ", `","`).Replace(r.line) + `"}`
	}
	return matrixRow{labelStateRow: r, stream: stream, metadata: metadata, field: field, dotted: keys.stream != l.name}
}

// settled reports whether another open defect leaves cerberus's answer for r
// alone after the stages of chain, so that the matrix compares it. It does not
// where
//   - no `| drop`, `| keep` or `| label_format` ran and two places name the
//     label, or one names it empty (#4918);
//   - the stream has a `detected_level`, which collides with the derived one,
//     and no `| drop` or `| keep` compared it (#4918);
//   - a parser ran and the stream has the label empty (#5023);
//   - a bare `| logfmt` or `| json` ran after a stage that may have deleted the
//     label, and the stream has it under a dotted key and the line has it too
//     (#5112);
//   - the first stage is a parser, which finds the label only the line has,
//     and a later filter refuses it (#5097);
//   - a parser of named keys follows a `| label_format` that wrote the label
//     (#5118).
func (l matrixLabel) settled(chain string, r matrixRow) bool {
	var changed, compared, parsed, parsedFirst, bareAfterChange bool
	wrote := map[string]bool{}
	for i, stage := range strings.Split(strings.TrimPrefix(chain, "| "), " | ") {
		op, args, _ := strings.Cut(stage, " ")
		switch op {
		case "drop", "keep", "label_format":
			changed = true
			name, _, _ := strings.Cut(args, "=")
			if op == "label_format" {
				wrote[name] = true
			} else if name == l.name && strings.Contains(args, "=") {
				compared = true
			}
		case "logfmt", "json", "regexp":
			name, _, _ := strings.Cut(args, "=")
			if op != "regexp" && wrote[name] {
				return false
			}
			bareAfterChange = bareAfterChange || changed && args == ""
			parsed, parsedFirst = true, parsedFirst || i == 0
		}
	}
	held := func(value string) bool { return value != matrixAbsent && value != "" }
	switch {
	case !changed && (r.stream == "" || r.metadata == "" || held(r.stream) && held(r.metadata)),
		l.name == DetectedLevelLabel && held(r.stream) && !compared,
		!changed && parsed && r.stream == matrixAbsent && r.metadata != matrixAbsent,
		parsed && r.stream == "",
		bareAfterChange && r.dotted && held(r.stream) && r.field != matrixAbsent,
		parsedFirst && r.field != matrixAbsent && !held(r.stream) && !held(r.metadata):
		return false
	}
	return true
}

// settledPrint is [matrixLabel.settled] for what the answer prints of the
// labels, which also depends on
//   - an empty label of the stream (#5023);
//   - the name the reference gives a label that the structured metadata has too:
//     the parser's, and the stream's under a dotted key, which the response
//     folds with the metadata unless a stage compared the label (#4918);
//   - the name a bare `| logfmt` or `| json` gives a label that the stream has
//     under a dotted key (#5112).
func (l matrixLabel) settledPrint(chain string, r matrixRow) bool {
	parses := strings.Contains(chain, "logfmt") || strings.Contains(chain, "json") || strings.Contains(chain, "regexp")
	collides := parses && r.field != matrixAbsent || r.dotted && !strings.Contains(chain, l.name+`="`)
	bare := slices.ContainsFunc(strings.Split(chain, "| "), func(stage string) bool {
		return slices.Contains([]string{"logfmt", "json"}, strings.TrimSpace(stage))
	})
	if bare && r.dotted && r.stream != matrixAbsent && r.field != matrixAbsent {
		return false
	}
	return r.stream != "" && (r.metadata == matrixAbsent || !collides)
}

// matrixCopy is the label a stage of the matrix renames another to.
const matrixCopy = "m2"

// stages are the stages the matrix runs ahead of a filter on l.
func (l matrixLabel) stages() []string {
	return []string{
		"| drop zone",
		"| drop " + l.name,
		"| drop " + l.name + `="` + l.a + `"`,
		"| drop " + l.name + `="q"`,
		"| keep " + l.name + ", " + matrixCopy,
		"| keep " + l.name + `="` + l.a + `"`,
		"| keep " + l.name + `="q"`,
		"| label_format " + matrixCopy + "=" + l.name,
		"| label_format " + l.name + "=" + matrixCopy,
		"| label_format " + l.name + "=job",
		"| label_format " + matrixCopy + `="{{.` + l.name + `}}"`,
		"| label_format " + l.name + `="{{.` + l.name + `}}x"`,
		"| logfmt",
		"| logfmt " + l.name,
		"| json",
		"| json " + l.name,
		"| json " + matrixCopy + `="` + l.name + `"`,
		"| regexp `" + l.name + `\W+(?P<` + l.name + `>\w+)` + "`",
		"| regexp `" + l.name + `\W+(?P<` + matrixCopy + `>\w+)` + "`",
		"| n > 2",
	}
}

// matchers are the matchers a filter on l compares it with: two that tell the
// label's two values and its absence apart, and the other kinds.
func (l matrixLabel) matchers() (telling, others []string) {
	return []string{`="` + l.a + `"`, `!=""`}, []string{`!="` + l.a + `"`, `=""`, `=~"` + l.a + `|q"`}
}

// filters are the filters the matrix runs after chain, one per matcher.
func (l matrixLabel) filters(chain string, matchers []string) []string {
	var filters []string
	for _, m := range matchers {
		filters = append(filters, l.name+m)
		if strings.Contains(chain, matrixCopy+"=") {
			filters = append(filters, matrixCopy+m)
		}
	}
	return filters
}

// chains are l's chains of no stage, of one and of two.
func (l matrixLabel) chains() (short, pairs []string) {
	short = append([]string{""}, l.stages()...)
	for _, first := range l.stages() {
		for _, second := range l.stages() {
			pairs = append(pairs, first+" "+second)
		}
	}
	return short, pairs
}

// matrixQuery is a query that filters after the stages of chain.
type matrixQuery struct{ chain, text string }

// queries are the log queries that filter after each of chains by matchers.
func (l matrixLabel) queries(chains, matchers []string) []matrixQuery {
	var queries []matrixQuery
	for _, chain := range chains {
		for _, filter := range l.filters(chain, matchers) {
			queries = append(queries, matrixQuery{chain, strings.Join(strings.Fields(`{job="`+l.name+`"} `+chain+" | "+filter), " ")})
		}
	}
	return queries
}

// All pairs of stages take the lane too long: it runs one in matrixPairStep,
// from matrixPairFirst on. The step shares no factor with the number of stages,
// so every stage comes first and second in the sample.
const (
	matrixPairFirst = 3
	matrixPairStep  = 17
)

// Queries one statement answers: ClickHouse plans the shared table once.
const matrixQueriesPerStatement = 20

// matrixRecord is the structured metadata label that tells the records apart.
const matrixRecord = "rec"

// TestLabelFilterAfterStagesMatrixMatchesReference compares, for every place a
// record can hold a label in, the lines a label filter keeps after the stages
// ahead of it, and what they print of the label, with the reference's own
// pipeline.
func TestLabelFilterAfterStagesMatrixMatchesReference(t *testing.T) {
	db := labelStateTable(t)
	for _, l := range matrixLabels {
		rows := l.rows()
		insertLabelStateRows(t, db, stored(rows))
		chains, pairs := l.chains()
		var sample []string
		for i := matrixPairFirst; i < len(pairs); i += matrixPairStep {
			sample = append(sample, pairs[i])
		}
		telling, others := l.matchers()
		queries := append(l.queries(append(chains, sample...), telling), l.queries(chains[:1], others)...)
		for batch := range slices.Chunk(queries, matrixQueriesPerStatement) {
			got := matrixAnswers(t, db, l, batch)
			for i, q := range batch {
				settled, prints := map[string]bool{}, map[string]bool{}
				for _, r := range rows {
					settled[r.line], prints[r.line] = l.settled(q.chain, r), l.settledPrint(q.chain, r)
				}
				compared := func(answers []string) []string {
					var out []string
					for _, answer := range answers {
						line, _, _ := strings.Cut(answer, matrixPrints)
						if settled[line] && prints[line] {
							out = append(out, answer)
						} else if settled[line] {
							out = append(out, line)
						}
					}
					return out
				}
				have, want := compared(got[i]), compared(l.referenceLines(t, q.text, stored(rows)))
				if !slices.Equal(have, want) {
					t.Errorf("%s\n%s", q.text, lineDifference(have, want))
				}
			}
		}
	}
}

// TestLabelValueAfterStagesMatrixMatchesReference compares the value each
// record's label has after a stage that names it, by grouping on it, with the
// one the reference has. It leaves out a stream that has the label empty (#5023).
func TestLabelValueAfterStagesMatrixMatchesReference(t *testing.T) {
	db := labelStateTable(t)
	for _, l := range matrixLabels {
		rows := slices.DeleteFunc(l.rows(), func(r matrixRow) bool { return r.stream == "" })
		insertLabelStateRows(t, db, stored(rows))
		for _, stage := range l.stages() {
			_, args, _ := strings.Cut(strings.TrimPrefix(stage, "| "), " ")
			if !strings.HasPrefix(args, l.name) && !strings.HasPrefix(args, matrixCopy) || strings.Contains(stage, "logfmt") || strings.Contains(stage, "json") {
				continue
			}
			q := fmt.Sprintf(`sum by (%s, %s, %s) (count_over_time({job="%s"} %s [5m]))`, matrixRecord, l.name, matrixCopy, l.name,
				strings.Replace(stage, "| keep ", "| keep "+matrixRecord+", ", 1))
			if got, want := labelStateAnswer(t, db, q), labelStateReference(t, q, stored(rows)); !slices.Equal(got, want) {
				t.Errorf("%s\n%s", q, lineDifference(got, want))
			}
		}
	}
}

// stored are the records rows insert.
func stored(rows []matrixRow) []labelStateRow {
	out := make([]labelStateRow, len(rows))
	for i, r := range rows {
		out[i] = r.labelStateRow
	}
	return out
}

// matrixPrints is between a line and what it prints of the matrix's labels.
const matrixPrints = " prints "

// printed is line with the labels of lbls that a query of l names.
func (l matrixLabel) printed(line string, lbls map[string]string) string {
	return fmt.Sprintf("%s%s%s=%q %s=%q", line, matrixPrints, l.name, lbls[l.name], matrixCopy, lbls[matrixCopy])
}

// matrixAnswers is the sorted lines ClickHouse answers each of queries with, as
// [matrixLabel.printed].
func matrixAnswers(t *testing.T, db *sql.DB, l matrixLabel, queries []matrixQuery) [][]string {
	t.Helper()
	var statements []string
	for i, q := range queries {
		statements = append(statements, fmt.Sprintf("SELECT %d, `%s`, toJSONString(`%s`), `Metadata` FROM (%s)", i, LogLineColumn, sampleAttributesCol, labelStateStatement(t, q.text)))
	}
	rows, err := db.Query(strings.Join(statements, " UNION ALL "))
	if err != nil {
		t.Fatalf("query: %v\n%v", err, queries)
	}
	defer func() { _ = rows.Close() }()
	out := make([][]string, len(queries))
	for rows.Next() {
		var i int
		var line, attrs, metadata string
		if err := rows.Scan(&i, &line, &attrs, &metadata); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[i] = append(out[i], l.printed(line, logRowLabels(t, attrs, metadata)))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	for _, lines := range out {
		slices.Sort(lines)
	}
	return out
}

// referenceLines is the sorted lines the reference's pipeline keeps of rows, as
// [matrixLabel.printed].
func (l matrixLabel) referenceLines(t *testing.T, q string, rows []labelStateRow) []string {
	t.Helper()
	expr, err := lokisyntax.ParseExpr(q)
	if err != nil {
		t.Fatalf("reference parse %s: %v", q, err)
	}
	var lines []string
	for _, kept := range referenceEntries(t, expr.(lokisyntax.LogSelectorExpr), rows) {
		lines = append(lines, l.printed(kept.line, kept.labels.Map()))
	}
	slices.Sort(lines)
	return lines
}

// lineDifference names what only one of two answers has.
func lineDifference(got, want []string) string {
	only := func(a, b []string) string {
		var out []string
		for _, line := range a {
			if !slices.Contains(b, line) {
				out = append(out, line)
			}
		}
		return strings.Join(out, "\n    ")
	}
	return "  not in the reference's answer:\n    " + only(got, want) + "\n  missing:\n    " + only(want, got)
}

// labelStateStatement is the statement q runs as, its arguments inlined.
func labelStateStatement(t *testing.T, q string) string {
	t.Helper()
	return labelStateStatementAt(t, q, 0)
}

// labelStateStatementAt is [labelStateStatement] of a range query of two
// points, step apart, or of an instant one for no step.
func labelStateStatementAt(t *testing.T, q string, step time.Duration) string {
	t.Helper()
	end := time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)
	l := &Lang{Schema: schema.DefaultOTelLogs(), Start: end.Add(-step), End: end, Step: step}
	if strings.HasPrefix(q, "{") {
		l.Start, l.LogLineLimit, l.LogLineBackward = end.Add(-5*time.Minute), 1000, true
	}
	plan, meta, err := l.Parse(context.Background(), q)
	if err != nil {
		t.Fatalf("lower %s: %v", q, err)
	}
	if plan, err = l.ProjectSamples(plan, meta); err != nil {
		t.Fatalf("project %s: %v", q, err)
	}
	stmt, args, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("emit %s: %v", q, err)
	}
	return inlineOracleArgs(t, stmt, args)
}
