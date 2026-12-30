//go:build chdb_agpl_oracle

package logql

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/chdb-io/chdb-go/chdb/driver"
	lokisyntax "github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/api/format"
)

// labelStateRow is one stored record.
type labelStateRow struct {
	line               string
	severity, level    string
	resource, metadata map[string]string
}

// labelStateRows holds records of each level, and each way a record carries
// k8s_pod_name: under the dotted resource attribute, under its own name, in
// the structured metadata, in the line, and not at all.
var labelStateRows = []labelStateRow{
	{line: `status=500 n=3 msg=a`, severity: "INFO", level: "info", resource: map[string]string{"job": "api", "zone": "z1", "k8s.pod.name": "p1"}},
	{line: `status=200 n=4 msg=error k8s_pod_name=p1`, severity: "ERROR", level: "error", resource: map[string]string{"job": "api", "zone": "z1"}},
	{line: `status=500 n=5 msg=c`, severity: "WARN", level: "warn", resource: map[string]string{"job": "api", "zone": "z2", "k8s.pod.name": "p2"}},
	{line: `status=404 n=6 msg=debug`, severity: "ERROR", level: "error", resource: map[string]string{"job": "api", "k8s_pod_name": "p1"}},
	{line: `status=404 n=7 msg=d`, severity: "ERROR", level: "error", resource: map[string]string{"job": "api", "zone": "z1", "k8s.pod.name": "7"}},
	{line: `status=200 n=8 msg=e`, severity: "INFO", level: "info", resource: map[string]string{"job": "api"}, metadata: map[string]string{"k8s_pod_name": "p1"}},
}

// stream is the stream labels the reference holds for the record: the
// resource attributes as its OTLP ingestion names them, without the empty
// ones.
func (r labelStateRow) stream() labels.Labels {
	stream := map[string]string{}
	for k, v := range r.resource {
		if v != "" {
			stream[strings.NewReplacer(".", "_", "/", "_").Replace(k)] = v
		}
	}
	return labels.FromMap(stream)
}

// structured is the structured metadata the reference holds for the record,
// which its distributor stamps the level into.
func (r labelStateRow) structured() labels.Labels {
	metadata := map[string]string{DetectedLevelLabel: r.level}
	for k, v := range r.metadata {
		if v != "" {
			metadata[strings.ReplaceAll(k, ".", "_")] = v
		}
	}
	return labels.FromMap(metadata)
}

func matchesAll(stream labels.Labels, matchers []*labels.Matcher) bool {
	for _, m := range matchers {
		if !m.Matches(stream.Get(m.Name)) {
			return false
		}
	}
	return true
}

// levelStages are pipelines that delete, keep or write detected_level, on
// every row or on some, once and several times over.
func levelStages() []string {
	return []string{
		`| drop job`,
		`| drop detected_level`,
		`| drop detected_level="error"`,
		`| drop detected_level!="error", job`,
		`| drop detected_level=~"err.*", zone`,
		`| drop detected_level="error", detected_level="warn"`,
		`| keep job`,
		`| keep detected_level`,
		`| keep detected_level="error"`,
		`| keep detected_level="error", detected_level="info", job`,
		`| label_format detected_level="debug"`,
		`| label_format detected_level=zone`,
		`| label_format detected_level=missing`,
		`| label_format detected_level="{{.detected_level}}-x"`,
		`| label_format detected_level="{{.detected_level | trunc 3}}"`,
		`| label_format lvl=detected_level`,
		`| label_format lvl="{{.detected_level}}"`,
		`| label_format detected_level=detected_level`,
		`| label_format lvl=detected_level, detected_level=job`,
		"| drop detected_level | pattern `<_> msg=<detected_level>`",
		`| keep job | logfmt | label_format detected_level=msg`,
		`| drop detected_level="error" | label_format detected_level=zone`,
		`| drop detected_level | label_format detected_level="debug" | drop detected_level="debug"`,
		`| drop detected_level="info" | drop detected_level="error" | drop job`,
		`| keep detected_level="error" | label_format lvl=detected_level | drop zone`,
		`| label_format detected_level="debug" | keep detected_level="debug"`,
		`| label_format detected_level=zone | keep detected_level="z1", job`,
		`| label_format detected_level=zone | keep job | drop zone`,
		`| label_format detected_level=zone | drop detected_level | label_format detected_level=job`,
		`| label_format detected_level=zone | label_format zone=detected_level`,
		`| detected_level="error" | drop detected_level | drop zone`,
	}
}

// levelMatchers are each kind of matcher on detected_level, with a value
// that is no level and the empty one that a row without the label has.
func levelMatchers() []string {
	return []string{
		`detected_level="error"`,
		`detected_level!="error"`,
		`detected_level=~"debug|error|z1"`,
		`detected_level!~"info|err.*"`,
		`detected_level=""`,
		`detected_level!=""`,
	}
}

// labelStateLogQueries are the log queries whose lines and labels
// [TestPipelineLabelStateMatchesReference] compares with the reference.
func labelStateLogQueries() []string {
	queries := []string{
		`{job="api"} | drop detected_level | detected_level="error" or detected_level=""`,
		`{job="api"} | drop detected_level | detected_level="error" or detected_level="info"`,
		`{job="api"} | label_format detected_level="debug" | detected_level="info" or detected_level="debug"`,
		`{job="api"} | label_format detected_level=zone | detected_level="error" and zone="" or detected_level="z1"`,
		`{job="api"} | drop detected_level="error" | label_format lvl=detected_level | lvl=""`,
		`{job="api"} | drop detected_level="error" | label_format lvl="<{{.detected_level}}>" | lvl="<>"`,
		`{job="api"} | drop detected_level | line_format "<{{.detected_level}}>" |= "<>"`,
		`{job="api"} | label_format detected_level=zone | line_format "<{{.detected_level}}>" |= "z1"`,
		`{job="api"} | label_format detected_level=k8s_pod_name | detected_level="p1"`,
		`{job="api"} | logfmt | drop detected_level | label_format detected_level=n | detected_level > 5`,
	}
	for _, stage := range append(levelStages(), `| drop detected_level | logfmt detected_level="msg"`) {
		for _, matcher := range levelMatchers() {
			queries = append(queries, `{job="api"} `+stage+` | `+matcher)
		}
	}
	for _, stage := range dottedStages() {
		for _, filter := range []string{`k8s_pod_name="p1"`, `k8s_pod_name!="p1"`, `k8s_pod_name=~"p.*"`, `k8s_pod_name=""`} {
			queries = append(queries, `{job="api"} `+stage+` | `+filter)
		}
	}
	return queries
}

// labelStateMetricQueries are the metric queries whose series
// [TestPipelineLabelStateMatchesReference] compares with the reference.
func labelStateMetricQueries() []string {
	queries := []string{
		`sum(sum_over_time({job="api"} | logfmt | drop detected_level | unwrap n | detected_level="error" [5m]))`,
		`sum(sum_over_time({job="api"} | logfmt | drop detected_level | unwrap n | detected_level!="error" [5m]))`,
		`sum(sum_over_time({job="api"} | logfmt | label_format detected_level="debug" | unwrap n | detected_level="debug" [5m]))`,
		`sum by (detected_level) (count_over_time({job="api"} | label_format detected_level=missing [5m]))`,
		`sum by (detected_level) (count_over_time({job="api"} | drop detected_level="info" | label_format detected_level=missing [5m]))`,
		`sum by (detected_level) (count_over_time({job="api"} | label_format detected_level="debug" [5m]))`,
		`sum by (detected_level) (count_over_time({job="api"} | label_format detected_level="{{.detected_level}}-x" [5m]))`,
		`sum by (detected_level) (count_over_time({job="api"} | label_format detected_level=zone [5m]))`,
		`sum by (detected_level) (count_over_time({job="api"} | drop detected_level | label_format detected_level=job [5m]))`,
		`sum by (level) (count_over_time({job="api"} | label_format detected_level="debug" [5m]))`,
		`sum(sum_over_time({job="api"} | drop zone | unwrap k8s_pod_name | __error__="" [5m]))`,
		`sum(sum_over_time({job="api"} | logfmt | drop detected_level="error" | drop zone | unwrap n | detected_level="" [5m]))`,
		`sum(sum_over_time({job="api"} | logfmt | keep n, detected_level | unwrap n | detected_level="error" [5m]))`,
	}
	// The reference extracts the key of a label the record has under another
	// name; the sums compare what the filter kept.
	parsers := []string{"| pattern `<_> msg=<detected_level>`", "| drop detected_level=\"error\" | pattern `<_> msg=<detected_level>`"}
	for _, stage := range append(parsers, levelStages()...) {
		for _, matcher := range levelMatchers() {
			queries = append(queries, `sum(count_over_time({job="api"} `+stage+` | `+matcher+` [5m]))`)
		}
		queries = append(queries, `sum by (job) (count_over_time({job="api"} `+stage+` | detected_level="error" [5m]))`)
	}
	for _, stage := range dottedStages() {
		queries = append(
			queries,
			`sum(count_over_time({job="api"} `+stage+` | k8s_pod_name="p1" [5m]))`,
			`sum(count_over_time({job="api"} `+stage+` | k8s_pod_name="" [5m]))`,
		)
	}
	return queries
}

// dottedStages are pipelines whose last stage leaves, deletes, moves or
// writes k8s_pod_name, which most of [labelStateRows] store in
// ResourceAttributes under its dotted spelling.
func dottedStages() []string {
	return []string{
		`| drop zone`,
		`| drop zone | drop job`,
		`| drop k8s_pod_name`,
		`| drop k8s_pod_name="p1"`,
		`| drop k8s_pod_name=~"p1|p3" | drop zone`,
		`| keep zone`,
		`| keep k8s_pod_name`,
		`| keep k8s_pod_name="p1"`,
		`| keep k8s_pod_name!="p1", job | drop job`,
		`| label_format zone="x"`,
		`| label_format pod=k8s_pod_name`,
		`| label_format pod=k8s_pod_name | label_format k8s_pod_name=pod`,
		`| label_format pod=k8s_pod_name | drop k8s_pod_name="" | keep pod, k8s_pod_name`,
		`| label_format pod="{{.k8s_pod_name}}" | drop zone`,
		`| label_format k8s_pod_name="p1"`,
		`| label_format k8s_pod_name=zone`,
		`| k8s_pod_name="p1" | drop zone`,
		`| drop zone | k8s_pod_name!="p2" | drop k8s_pod_name="p1" | drop job`,
		"| pattern `status=<status> <_>`",
		`| logfmt | drop zone`,
		`| logfmt | drop k8s_pod_name=""`,
		`| logfmt | keep k8s_pod_name="p1", job`,
		`| regexp "status=(?P<status>[0-9]+)" | drop k8s_pod_name="p1" | label_format x="y"`,
		`| regexp "status=(?P<status>[0-9]+)" | drop zone | label_format zone=k8s_pod_name`,
		"| pattern `status=<status> <_>` | drop k8s_pod_name=\"p1\" | label_format zone=status",
	}
}

// TestPipelineLabelStateMatchesReference runs each query over
// [labelStateRows] and requires of ClickHouse the lines, with their labels,
// or the series, that the reference engine's own pipeline produces: a label
// filter sees each label as the stages before it left it.
func TestPipelineLabelStateMatchesReference(t *testing.T) {
	db := labelStateTable(t)
	insertLabelStateRows(t, db, labelStateRows)

	answered := 0
	for _, q := range slices.Concat(labelStateLogQueries(), labelStateMetricQueries()) {
		t.Run(q, func(t *testing.T) {
			got := labelStateAnswer(t, db, q)
			want := labelStateReference(t, q, labelStateRows)
			answered += len(want)
			if !slices.Equal(got, want) {
				t.Errorf("answers differ from the reference\n got  %s\n want %s", strings.Join(got, "\n      "), strings.Join(want, "\n      "))
			}
		})
	}
	if answered == 0 {
		t.Error("the reference answers no query; the corpus compares nothing")
	}
}

// labelStateTable is a database with an empty table of records.
func labelStateTable(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("CREATE OR REPLACE TABLE otel_logs (Timestamp DateTime64(9), TraceId String, ServiceName LowCardinality(String), SeverityText LowCardinality(String), SeverityNumber UInt8, Body String, " +
		"ResourceAttributes Map(LowCardinality(String), String), LogAttributes Map(LowCardinality(String), String)) ENGINE = MergeTree ORDER BY Timestamp"); err != nil {
		t.Fatalf("create: %v", err)
	}
	return db
}

// insertLabelStateRows stores rows in one part.
func insertLabelStateRows(t *testing.T, db *sql.DB, rows []labelStateRow) {
	t.Helper()
	var records []string
	for _, r := range rows {
		records = append(records, "(toDateTime64('2026-01-01 00:04:30', 9), '', '', '"+r.severity+"', 0, '"+r.line+"', "+mapLiteral(r.resource)+", "+mapLiteral(r.metadata)+")")
	}
	if _, err := db.Exec("INSERT INTO otel_logs VALUES " + strings.Join(records, ", ")); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// mapLiteral is m as a ClickHouse map.
func mapLiteral(m map[string]string) string {
	var entries []string
	for k, v := range m {
		entries = append(entries, `'`+k+`','`+v+`'`)
	}
	return "map(" + strings.Join(entries, ",") + ")"
}

// labelStateAnswer is the sorted lines or series ClickHouse answers q with.
func labelStateAnswer(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	columns := "'', toJSONString(`" + sampleAttributesCol + "`), '', toString(`" + sampleValueCol + "`)"
	if strings.HasPrefix(q, "{") {
		columns = "`" + LogLineColumn + "`, toJSONString(`" + sampleAttributesCol + "`), `Metadata`, ''"
	}
	stmt := labelStateStatement(t, q)
	rows, err := db.Query("SELECT " + columns + " FROM (" + stmt + ")")
	if err != nil {
		t.Fatalf("query: %v\nsql: %s", err, stmt)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var line, attrs, metadata, value string
		if err := rows.Scan(&line, &attrs, &metadata, &value); err != nil {
			t.Fatalf("scan: %v", err)
		}
		lbls := logRowLabels(t, attrs, metadata)
		if value != "" {
			// The HTTP response leaves an empty label out of a series.
			maps.DeleteFunc(lbls, func(_, v string) bool { return v == "" })
		}
		out = append(out, answerText(line, value, lbls))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	slices.Sort(out)
	return out
}

// logRowLabels is the labels of a row as the HTTP response names them, given its
// labels map and its structured metadata, if any, as JSON.
func logRowLabels(t *testing.T, attrs, metadata string) map[string]string {
	t.Helper()
	lbls := map[string]string{}
	if metadata != "" {
		if err := json.Unmarshal([]byte(metadata), &lbls); err != nil {
			t.Fatalf("metadata %q: %v", metadata, err)
		}
	}
	if err := json.Unmarshal([]byte(attrs), &lbls); err != nil {
		t.Fatalf("labels %q: %v", attrs, err)
	}
	return format.NormalizeLabelMap(lbls)
}

// referenceTime is when every record was logged.
var referenceTime = time.Date(2026, 1, 1, 0, 4, 30, 0, time.UTC).UnixNano()

// referenceEntry is a line the reference's pipeline keeps, with its labels.
type referenceEntry struct {
	line   string
	labels labels.Labels
}

// referenceEntries is what the reference's pipeline of selector keeps of rows.
func referenceEntries(t *testing.T, selector lokisyntax.LogSelectorExpr, rows []labelStateRow) []referenceEntry {
	t.Helper()
	pipeline, err := selector.Pipeline()
	if err != nil {
		t.Fatalf("reference pipeline: %v", err)
	}
	var out []referenceEntry
	for _, r := range rows {
		stream := r.stream()
		if !matchesAll(stream, selector.Matchers()) {
			continue
		}
		if line, lbls, ok := pipeline.ForStream(stream).ProcessString(referenceTime, r.line, r.structured()); ok {
			out = append(out, referenceEntry{line: line, labels: lbls.Labels()})
		}
	}
	return out
}

// labelStateReference is the sorted lines or series the reference engine's
// pipeline produces for q over rows.
func labelStateReference(t *testing.T, q string, rows []labelStateRow) []string {
	t.Helper()
	expr, err := lokisyntax.ParseExpr(q)
	if err != nil {
		t.Fatalf("reference parse: %v", err)
	}
	var out []string
	if selector, isLog := expr.(lokisyntax.LogSelectorExpr); isLog {
		for _, kept := range referenceEntries(t, selector, rows) {
			out = append(out, answerText(kept.line, "", kept.labels.Map()))
		}
		slices.Sort(out)
		return out
	}

	sample := expr.(lokisyntax.SampleExpr)
	matchers, err := sample.MatcherGroups()
	if err != nil || len(matchers) != 1 {
		t.Fatalf("reference matchers: %v, %v", matchers, err)
	}
	extractors, err := sample.Extractors()
	if err != nil || len(extractors) != 1 {
		t.Fatalf("reference extractors: %v, %v", extractors, err)
	}
	values := map[string]*referenceSeries{}
	for _, r := range rows {
		stream := r.stream()
		if !matchesAll(stream, matchers[0].Matchers) {
			continue
		}
		samples, ok := extractors[0].ForStream(stream).ProcessString(referenceTime, r.line, r.structured())
		if !ok {
			continue
		}
		for _, s := range samples {
			key := s.Labels.String()
			if values[key] == nil {
				values[key] = &referenceSeries{labels: s.Labels.Labels()}
			}
			values[key].values = append(values[key].values, s.Value)
		}
	}
	for _, s := range referenceAggregation(t, sample, slices.Collect(maps.Values(values))) {
		lbls := s.labels.Map()
		maps.DeleteFunc(lbls, func(_, v string) bool { return v == "" })
		out = append(out, answerText("", fmt.Sprint(s.values[0]), lbls))
	}
	slices.Sort(out)
	return out
}

// referenceSeries is one series of the reference: the samples its extractor
// answers, or the one value an aggregation leaves.
type referenceSeries struct {
	labels labels.Labels
	values []float64
}

// referenceAggregation is the series of expr, a range aggregation, its series
// above a number, or vector aggregations around either, over the samples its extractor answers.
func referenceAggregation(t *testing.T, expr lokisyntax.SampleExpr, extracted []*referenceSeries) []*referenceSeries {
	t.Helper()
	switch e := expr.(type) {
	case *lokisyntax.RangeAggregationExpr:
		for _, s := range extracted {
			s.values = []float64{aggregateValues(t, strings.TrimSuffix(e.Operation, "_over_time"), s.values)}
		}
		return extracted
	case *lokisyntax.BinOpExpr:
		limit, err := e.RHS.(*lokisyntax.LiteralExpr).Value()
		if err != nil || e.Op != lokisyntax.OpTypeGT {
			t.Fatalf("no reference for %s", e)
		}
		return slices.DeleteFunc(referenceAggregation(t, e.SampleExpr, extracted), func(s *referenceSeries) bool { return s.values[0] <= limit })
	case *lokisyntax.VectorAggregationExpr:
		groups := map[string]*referenceSeries{}
		for _, s := range referenceAggregation(t, e.Left, extracted) {
			names := append([]string{}, e.Grouping.Groups...)
			group := s.labels.MatchLabels(!e.Grouping.Without, names...)
			key := group.String()
			if groups[key] == nil {
				groups[key] = &referenceSeries{labels: group}
			}
			groups[key].values = append(groups[key].values, s.values...)
		}
		for _, s := range groups {
			if e.Operation == lokisyntax.OpTypeCount {
				s.values = []float64{float64(len(s.values))}
				continue
			}
			s.values = []float64{aggregateValues(t, e.Operation, s.values)}
		}
		return slices.Collect(maps.Values(groups))
	}
	t.Fatalf("no reference aggregation for %T", expr)
	return nil
}

// aggregateValues is op over values; the extractor counts a line as 1, so a
// range count is their sum.
func aggregateValues(t *testing.T, op string, values []float64) float64 {
	t.Helper()
	total := 0.0
	for _, v := range values {
		total += v
	}
	switch op {
	case "sum", "count":
		return total
	case "max":
		return slices.Max(values)
	}
	t.Fatalf("no reference for %q", op)
	return 0
}

// answerText is one answered line or series, as text to compare.
func answerText(line, value string, lbls map[string]string) string {
	return fmt.Sprintf("%s %q %s", labels.FromMap(lbls), line, value)
}

// TestLabelOfLineAParserDoesNotMatch: a line that a `| regexp` or a typed
// `| json` does not match has no label of the stage's, so that a rename from it
// changes nothing. A typed parser of a line it does read writes an empty label.
func TestLabelOfLineAParserDoesNotMatch(t *testing.T) {
	record := func(line, level string) labelStateRow {
		return labelStateRow{line: line, severity: level, level: level, resource: map[string]string{"job": "api"}}
	}
	rows := []labelStateRow{
		record("msg=error", "info"),
		record("msg=error", "error"),
		record("msg=other", "error"),
		record("plain text", "error"),
		record("plain text 5", "warn"),
		record(`{"msg":"error"}`, "info"),
		record(`{"n":"5"}`, "error"),
		record("", "error"),
	}
	db := labelStateTable(t)
	insertLabelStateRows(t, db, rows)
	for _, c := range []struct {
		query string
		// want is how many lines or series the reference answers.
		want int
	}{
		{"| regexp `msg=(?P<lvl>\\w+)` | label_format detected_level=lvl | detected_level=\"error\"", 5},
		{"| regexp `msg=(?P<lvl>\\w+)` | label_format detected_level=lvl | detected_level!=\"error\"", 3},
		{"| regexp `nothing(?P<lvl>\\w+)` | label_format detected_level=lvl | detected_level=\"error\"", 5},
		{"| regexp `(msg=(?P<lvl>\\w+))?` | label_format detected_level=lvl | detected_level=\"error\"", 2},
		{"| regexp `msg=(?P<lvl>\\w+)`", 8},
		{"| regexp `(?P<k>[a-z])` | regexp `(?P<k>[a-z]+)` | k=~\"m|p\"", 6},
		{"| regexp `(?P<k>[0-9])` | label_format k=\"w\" | regexp `(?P<k>[a-z]+)`", 8},
		{"| json lvl=\"msg\" | drop __error__ | label_format detected_level=lvl | detected_level=\"error\"", 5},
		{"| json lvl=\"msg\" | drop __error__ | label_format detected_level=lvl | detected_level=\"\"", 1},
		{"| logfmt lvl=\"msg\" | label_format detected_level=lvl | detected_level=\"error\"", 2},
	} {
		log := `{job="api"} ` + c.query
		if got, want := labelStateAnswer(t, db, log), labelStateReference(t, log, rows); len(want) != c.want || !slices.Equal(got, want) {
			t.Errorf("%s: the reference answers %d lines, want %d\n%s", log, len(want), c.want, lineDifference(got, want))
		}
		if strings.Contains(c.query, "| logfmt") {
			// In a metric query the reference extracts the names the query
			// requires alone, and lvl is not one of them (#5022).
			continue
		}
		metric := "sum by (detected_level) (count_over_time(" + log + " [5m]))"
		if got, want := labelStateAnswer(t, db, metric), labelStateReference(t, metric, rows); !slices.Equal(got, want) {
			t.Errorf("%s\n%s", metric, lineDifference(got, want))
		}
	}
}
