//go:build chdb_agpl_oracle

package logql

import (
	"context"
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
	"github.com/tsouza/cerberus/internal/chsql"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// labelStateRow is one stored record.
type labelStateRow struct {
	line               string
	severity, level    string
	resource, metadata map[string]string
}

// labelStateRows holds records of each level, and each way a record carries
// k8s_pod_name: under the dotted resource attribute, under its own name, in
// the structured metadata, in the line, and not at all. The records of job
// "both" carry it as a stream label and, with another value, in the structured
// metadata, which the reference names k8s_pod_name_extracted.
var labelStateRows = []labelStateRow{
	{line: `status=500 n=3 msg=a`, severity: "INFO", level: "info", resource: map[string]string{"job": "api", "zone": "z1", "k8s.pod.name": "p1"}},
	{line: `status=200 n=4 msg=error k8s_pod_name=p1`, severity: "ERROR", level: "error", resource: map[string]string{"job": "api", "zone": "z1"}},
	{line: `status=500 n=5 msg=c`, severity: "WARN", level: "warn", resource: map[string]string{"job": "api", "zone": "z2", "k8s.pod.name": "p2"}},
	{line: `status=404 n=6 msg=debug`, severity: "ERROR", level: "error", resource: map[string]string{"job": "api", "k8s_pod_name": "p1"}},
	{line: `status=404 n=7 msg=d`, severity: "ERROR", level: "error", resource: map[string]string{"job": "api", "zone": "z1", "k8s.pod.name": "7"}},
	{line: `status=200 n=8 msg=e`, severity: "INFO", level: "info", resource: map[string]string{"job": "api"}, metadata: map[string]string{"k8s_pod_name": "p1"}},
	{line: `status=500 n=3 msg=a`, severity: "INFO", level: "info", resource: map[string]string{"job": "both", "zone": "z1", "k8s.pod.name": "p1"}, metadata: map[string]string{"k8s_pod_name": "p2", "size": "5"}},
	{line: `status=200 n=4 msg=b`, severity: "ERROR", level: "error", resource: map[string]string{"job": "both", "k8s_pod_name": "p2"}, metadata: map[string]string{"k8s.pod.name": "p1", "size": "6"}},
	{line: `status=200 n=5 msg=c`, severity: "WARN", level: "warn", resource: map[string]string{"job": "both", "k8s_pod_name": "p2"}, metadata: map[string]string{"size": "7"}},
}

// stream is the stream labels the reference holds for the record: the
// resource attributes as its OTLP ingestion names them.
func (r labelStateRow) stream() labels.Labels {
	stream := map[string]string{}
	for k, v := range r.resource {
		stream[strings.ReplaceAll(k, ".", "_")] = v
	}
	return labels.FromMap(stream)
}

// structured is the structured metadata the reference holds for the record,
// which its distributor stamps the level into.
func (r labelStateRow) structured() labels.Labels {
	metadata := map[string]string{DetectedLevelLabel: r.level}
	for k, v := range r.metadata {
		metadata[strings.ReplaceAll(k, ".", "_")] = v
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
	// The sums compare what the filter kept, as the renamed label is not in
	// cerberus's answer (#4918). For want of that rename a filter ahead of every
	// stage tests the structured metadata, so none is among the stages.
	for _, stage := range append(dottedStages(), `| size > 4`, `| size > 4 | drop zone`) {
		if strings.HasPrefix(stage, `| k8s_pod_name`) {
			continue
		}
		for _, filter := range []string{`k8s_pod_name="p1"`, `k8s_pod_name!="p1"`, `k8s_pod_name=~"p.*"`, `k8s_pod_name=""`} {
			queries = append(queries, `sum(count_over_time({job="both"} `+stage+` | `+filter+` [5m]))`)
		}
	}
	for _, rename := range []string{`pod=k8s_pod_name`, `pod="{{.k8s_pod_name}}"`} {
		queries = append(queries, `sum(count_over_time({job="both"} | label_format `+rename+` | pod="p1" [5m]))`)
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
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("CREATE OR REPLACE TABLE otel_logs (Timestamp DateTime64(9), TraceId String, ServiceName LowCardinality(String), SeverityText LowCardinality(String), SeverityNumber UInt8, Body String, " +
		"ResourceAttributes Map(LowCardinality(String), String), LogAttributes Map(LowCardinality(String), String)) ENGINE = MergeTree ORDER BY Timestamp"); err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, r := range labelStateRows {
		if _, err := db.Exec("INSERT INTO otel_logs SELECT toDateTime64('2026-01-01 00:04:30', 9), '', '', '" + r.severity + "', 0, '" + r.line + "', " + mapLiteral(r.resource) + ", " + mapLiteral(r.metadata)); err != nil {
			t.Fatalf("seed %s: %v", r.line, err)
		}
	}

	answered := 0
	for _, q := range slices.Concat(labelStateLogQueries(), labelStateMetricQueries()) {
		t.Run(q, func(t *testing.T) {
			got := labelStateAnswer(t, db, q)
			want := labelStateReference(t, q)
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
	end := time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)
	expr, err := syntax.ParseExpr(q)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	l := &Lang{Schema: schema.DefaultOTelLogs(), Start: end, End: end}
	columns := "'', toJSONString(`" + sampleAttributesCol + "`), '', toString(`" + sampleValueCol + "`)"
	if _, isLog := expr.(syntax.LogSelectorExpr); isLog {
		l.Start, l.LogLineLimit, l.LogLineBackward = end.Add(-5*time.Minute), 100, true
		columns = "`" + LogLineColumn + "`, toJSONString(`" + sampleAttributesCol + "`), `Metadata`, ''"
	}
	plan, meta, err := l.Parse(context.Background(), q)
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
	stmt = inlineOracleArgs(t, stmt, args)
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
		lbls := map[string]string{}
		if metadata != "" {
			if err := json.Unmarshal([]byte(metadata), &lbls); err != nil {
				t.Fatalf("metadata %q: %v", metadata, err)
			}
		}
		if err := json.Unmarshal([]byte(attrs), &lbls); err != nil {
			t.Fatalf("labels %q: %v", attrs, err)
		}
		if value != "" {
			// The HTTP response leaves an empty label out of a series.
			maps.DeleteFunc(lbls, func(_, v string) bool { return v == "" })
		}
		out = append(out, answerText(line, value, format.NormalizeLabelMap(lbls)))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	slices.Sort(out)
	return out
}

// labelStateReference is the sorted lines or series the reference engine's
// pipeline produces for q.
func labelStateReference(t *testing.T, q string) []string {
	t.Helper()
	expr, err := lokisyntax.ParseExpr(q)
	if err != nil {
		t.Fatalf("reference parse: %v", err)
	}
	ts := time.Date(2026, 1, 1, 0, 4, 30, 0, time.UTC).UnixNano()
	var out []string
	if selector, isLog := expr.(lokisyntax.LogSelectorExpr); isLog {
		pipeline, err := selector.Pipeline()
		if err != nil {
			t.Fatalf("reference pipeline: %v", err)
		}
		for _, r := range labelStateRows {
			stream := r.stream()
			if !matchesAll(stream, selector.Matchers()) {
				continue
			}
			if line, lbls, ok := pipeline.ForStream(stream).ProcessString(ts, r.line, r.structured()); ok {
				out = append(out, answerText(line, "", lbls.Labels().Map()))
			}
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
	for _, r := range labelStateRows {
		stream := r.stream()
		if !matchesAll(stream, matchers[0].Matchers) {
			continue
		}
		samples, ok := extractors[0].ForStream(stream).ProcessString(ts, r.line, r.structured())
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

// referenceAggregation is the series of expr, a range aggregation or vector
// aggregations around one, over the samples its extractor answers.
func referenceAggregation(t *testing.T, expr lokisyntax.SampleExpr, extracted []*referenceSeries) []*referenceSeries {
	t.Helper()
	switch e := expr.(type) {
	case *lokisyntax.RangeAggregationExpr:
		for _, s := range extracted {
			s.values = []float64{aggregateValues(t, strings.TrimSuffix(e.Operation, "_over_time"), s.values)}
		}
		return extracted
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
	}
	t.Fatalf("no reference for %q", op)
	return 0
}

// answerText is one answered line or series, as text to compare.
func answerText(line, value string, lbls map[string]string) string {
	return fmt.Sprintf("%s %q %s", labels.FromMap(lbls), line, value)
}
