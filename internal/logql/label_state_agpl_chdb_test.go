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

// labelStateRow is one stored record. TraceId and ServiceName are its
// top-level columns, which its resource attributes need not repeat.
type labelStateRow struct {
	line                 string
	traceID, serviceName string
	severity, level      string
	resource, metadata   map[string]string
}

// labelStateRows holds each way a record carries a label: in the top-level
// column alone, in the column and under the dotted resource attribute, and
// under the label's own name alone. The records of the job net carry an
// address in each place a label filter looks: a dotted resource attribute, the
// line, the structured metadata, and none. Those of the job again hold what two
// parsers extract alike and what only the second does, that of the job packed
// is one `| unpack` takes labels from, those of the job hollow a stream
// attribute without a value, and that of the job meta a label its line repeats.
var labelStateRows = []labelStateRow{
	{line: `status=500 n=3 msg=a`, traceID: "abc", serviceName: "svc", severity: "INFO", level: "info", resource: map[string]string{"job": "api", "service.name": "svc", "k8s.pod.name": "p1"}},
	{line: `status=200 n=4 TraceId=q service_name=inner`, traceID: "abc", serviceName: "svc", severity: "ERROR", level: "error", resource: map[string]string{"job": "api"}},
	{line: `status=500 n=5 msg=c`, severity: "WARN", level: "warn", resource: map[string]string{"job": "api", "service_name": "svc", "TraceId": "abc", "k8s.pod.name": "p2"}},
	{line: `status=404 n=6 msg=d`, serviceName: "other", severity: "ERROR", level: "error", resource: map[string]string{"job": "api", "service.name": "other"}},
	{line: `n=7 msg=e`, serviceName: "7", severity: "INFO", level: "info", resource: map[string]string{"job": "seven", "service.name": "7"}},
	{line: `msg=stream-in`, severity: "INFO", level: "info", resource: map[string]string{"job": "net", "host.ip": "10.0.0.1"}},
	{line: `msg=stream-out`, severity: "INFO", level: "info", resource: map[string]string{"job": "net", "host.ip": "192.168.0.1"}},
	{line: `msg=line-in host_ip=10.0.0.2`, severity: "INFO", level: "info", resource: map[string]string{"job": "net"}},
	{line: `msg=line-out host_ip=192.168.0.2`, severity: "INFO", level: "info", resource: map[string]string{"job": "net"}},
	{line: `msg=metadata-in`, severity: "INFO", level: "info", resource: map[string]string{"job": "net"}, metadata: map[string]string{"host_ip": "10.0.0.3"}},
	{line: `msg=metadata-out`, severity: "INFO", level: "info", resource: map[string]string{"job": "net"}, metadata: map[string]string{"host_ip": "192.168.0.3"}},
	{line: `msg=none`, severity: "INFO", level: "info", resource: map[string]string{"job": "net"}},
	{line: `n=1 msg=a d=x y=k`, severity: "INFO", level: "info", resource: map[string]string{"job": "again", "pod": "p1"}},
	{line: `msg=b n=2 d=z pod=own`, severity: "WARN", level: "warn", resource: map[string]string{"job": "again", "pod": "p2"}},
	{line: `{"n":"3","msg":"c","y":"7"}`, severity: "INFO", level: "info", resource: map[string]string{"job": "again", "pod": "p1"}},
	{line: `{"msg":"c","n":"4","_entry":"msg=z d=5"}`, severity: "INFO", level: "info", resource: map[string]string{"job": "packed", "pod": "p1"}},
	{line: `n=4 msg=a`, severity: "INFO", level: "info", resource: map[string]string{"job": "hollow", "zone": "", "region": "r1"}},
	{line: `n=5 msg=b`, severity: "INFO", level: "info", resource: map[string]string{"job": "hollow", "zone": "z1"}},
	{line: `n=6 msg=c`, severity: "INFO", level: "info", resource: map[string]string{"job": "hollow"}},
	{line: `n=7 msg=line`, severity: "INFO", level: "info", resource: map[string]string{"job": "meta"}, metadata: map[string]string{"msg": "metadata"}},
}

// column is the value of the top-level column a stream matcher on name
// reads, empty when it reads none.
func (r labelStateRow) column(name string) string {
	switch name {
	case "TraceId":
		return r.traceID
	case "service_name":
		return r.serviceName
	}
	return ""
}

// stream is the stream labels the reference holds for the record under
// matchers: the resource attributes as its OTLP ingestion names them, and
// every label a matcher requires that the record carries in a column. A
// stream has no label with an empty value.
func (r labelStateRow) stream(matchers []*labels.Matcher) labels.Labels {
	stream := map[string]string{}
	for k, v := range r.resource {
		if v != "" {
			stream[strings.ReplaceAll(k, ".", "_")] = v
		}
	}
	for _, m := range matchers {
		if v := r.column(m.Name); v != "" && !m.Matches("") {
			stream[m.Name] = v
		}
	}
	return labels.FromMap(stream)
}

// structured is the structured metadata the reference holds for the record,
// which its distributor stamps the level into.
func (r labelStateRow) structured() labels.Labels {
	metadata := map[string]string{DetectedLevelLabel: r.level}
	maps.Copy(metadata, r.metadata)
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

// labelStateLogQueries are the log queries whose lines and labels
// [TestPipelineLabelStateMatchesReference] compares with the reference.
func labelStateLogQueries() []string {
	queries := []string{
		`{TraceId="abc"} | TraceId="abc"`,
		`{TraceId="abc"} | TraceId!="abc"`,
		`{TraceId=~"a.+"} | TraceId=~"ab."`,
		`{TraceId="abc"} | drop TraceId | TraceId="abc"`,
		`{TraceId="abc"} | drop TraceId | TraceId=""`,
		`{TraceId=~"a.+"} | drop TraceId="abc" | TraceId=""`,
		`{TraceId="abc"} | drop TraceId="zzz" | TraceId="abc"`,
		`{TraceId="abc"} | keep TraceId | TraceId="abc"`,
		`{TraceId="abc"} | keep TraceId="abc", job`,
		`{TraceId=~"a.+"} | keep TraceId="zzz", job`,
		`{TraceId="abc"} | keep job | TraceId="abc"`,
		`{TraceId="abc"} | logfmt | TraceId="abc"`,
		`{TraceId="abc"} | logfmt | TraceId_extracted="q"`,
		`{TraceId="abc"} | logfmt TraceId="status" | TraceId="abc"`,
		`{TraceId="abc"} | drop TraceId | logfmt | TraceId="q"`,
		`{TraceId="abc"} | regexp "status=(?P<TraceId>\\d+)" | TraceId_extracted="500"`,
		`{TraceId="abc"} | pattern "status=<TraceId> n=<n> <_>" | TraceId_extracted="500"`,
		`{TraceId="abc"} | label_format trace=TraceId | trace="abc"`,
		`{TraceId="abc"} | label_format trace=TraceId | TraceId="abc"`,
		`{TraceId="abc"} | label_format trace="{{.TraceId}}-x" | trace="abc-x"`,
		`{TraceId="abc"} | label_format TraceId="z" | TraceId="z"`,
		`{TraceId="abc"} | label_format TraceId=job | TraceId="api"`,
		`{TraceId="abc"} | label_format TraceId=missing | TraceId="abc"`,
		`{TraceId="abc"} | line_format "{{.TraceId}}" |= "abc"`,
		`{service_name="svc"} | service_name="svc"`,
		`{service_name="svc"} | logfmt | service_name="svc"`,
		`{service_name="svc"} | logfmt | service_name_extracted="inner"`,
		`{service_name="svc"} | drop service_name`,
		`{service_name="svc"} | drop service_name="svc" | service_name=""`,
		`{service_name="svc"} | label_format svc=service_name | svc="svc"`,
		`{job="api", service_name!="other"} | logfmt | status="500"`,
		`{service_name="svc", TraceId="abc"} | drop job | service_name="svc" | TraceId="abc"`,
		`{job="api"} | drop detected_level="error" | detected_level=""`,
		`{job="api"} | label_format detected_level="debug" | detected_level="info" or detected_level="debug"`,
		// A label ResourceAttributes stores under its dotted spelling.
		`{job="api"} | k8s_pod_name="p1"`,
		`{job="api"} | drop service_name | k8s_pod_name="p1"`,
		`{job="api"} | keep k8s_pod_name | k8s_pod_name="p1"`,
		`{job="api"} | logfmt | k8s_pod_name="p1"`,
		`{job="api"} | logfmt | k8s_pod_name=~"p.*" | status="500"`,
		`{job="api"} | logfmt | k8s_pod_name=""`,
		`{job="api"} | label_format pod=k8s_pod_name | pod="p1"`,
		`{job="api"} | label_format pod=k8s_pod_name | k8s_pod_name="p1"`,
	}
	queries = append(queries, settledLabelPipelines()...)
	// A label no stage decided on is not held back.
	queries = append(queries, `{job="again"} | logfmt y="msg" | drop n | logfmt`)
	// An address filter, wherever the label is.
	for _, stage := range []string{
		``,
		`| logfmt`,
		`| drop host_ip`,
		`| keep host_ip`,
		`| label_format host_ip="10.0.0.9"`,
	} {
		for _, op := range []string{"=", "!="} {
			queries = append(queries, `{job="net"} `+stage+` | host_ip`+op+`ip("10.0.0.0/8")`)
		}
	}
	// detected_level under each kind of matcher after each kind of stage.
	for _, stage := range []string{
		``,
		`| drop job`,
		`| drop detected_level`,
		`| drop detected_level="error"`,
		`| drop detected_level=~"err.*", job`,
		`| keep job`,
		`| keep detected_level`,
		`| keep detected_level="error"`,
		`| keep detected_level="error", detected_level="info", job`,
		`| label_format detected_level="debug"`,
		`| label_format detected_level=job`,
		`| label_format detected_level=missing`,
		`| label_format detected_level="{{.detected_level}}-x"`,
		`| label_format lvl=detected_level`,
		`| label_format detected_level=detected_level`,
		`| drop detected_level="error" | label_format detected_level=service_name`,
		`| drop detected_level | label_format detected_level="debug" | drop detected_level="debug"`,
		`| label_format detected_level="debug" | keep detected_level="debug"`,
		`| drop detected_level | logfmt detected_level="status"`,
	} {
		for _, matcher := range []string{
			`detected_level="error"`, `detected_level!="error"`, `detected_level=~"debug|error"`, `detected_level!~"info|err.*"`,
		} {
			queries = append(queries, `{job="api"} `+stage+` | `+matcher)
		}
	}
	return queries
}

// labelStateMetricQueries are the metric queries whose series
// [TestPipelineLabelStateMatchesReference] compares with the reference.
func labelStateMetricQueries() []string {
	queries := []string{
		`count_over_time({TraceId="abc"} [5m])`,
		`count_over_time({TraceId=~"a.+"} [5m])`,
		`count_over_time({service_name="svc"} [5m])`,
		`count_over_time({TraceId="abc"} | TraceId="abc" [5m])`,
		`count_over_time({TraceId="abc"} | drop TraceId [5m])`,
		`count_over_time({TraceId="abc"} | keep TraceId [5m])`,
		`count_over_time({TraceId="abc"} | keep job [5m])`,
		`count_over_time({TraceId="abc"} | label_format TraceId="z" [5m])`,
		`count_over_time({service_name="svc"} | drop service_name [5m])`,
		`count_over_time({job="api"} | drop service_name, k8s_pod_name [5m])`,
		`count_over_time({job="api"} | keep k8s_pod_name [5m])`,
		`count_over_time({job="api"} | drop service_name | k8s_pod_name="p1" [5m])`,
		`sum by (TraceId) (count_over_time({TraceId="abc"} [5m]))`,
		`sum by (service_name) (count_over_time({service_name="svc"} [5m]))`,
		`sum by (service_name) (count_over_time({service_name="svc"} | logfmt [5m]))`,
		`sum by (service_name) (count_over_time({service_name="svc"} | label_format service_name="z" [5m]))`,
		`sum by (service_name, job) (count_over_time({service_name="svc"} | drop service_name [5m]))`,
		`sum without (service_name, k8s_pod_name) (count_over_time({service_name="svc"} [5m]))`,
		`sum by (job) (count_over_time({job="api"} | logfmt | k8s_pod_name="p1" [5m]))`,
		`sum_over_time({TraceId="abc"} | logfmt | unwrap n [5m])`,
		`sum_over_time({TraceId="abc"} | logfmt | unwrap n | TraceId="abc" [5m])`,
		`sum_over_time({TraceId="abc"} | logfmt | label_format x="y" | unwrap n [5m])`,
		`sum_over_time({TraceId="abc"} | logfmt | drop TraceId | unwrap n [5m])`,
		`sum_over_time({service_name="svc"} | logfmt | keep service_name, n | unwrap n [5m])`,
		`sum_over_time({job="api"} | logfmt | detected_level="error" | unwrap n | detected_level="error" [5m])`,
		`sum_over_time({job="api"} | logfmt | label_format detected_level="debug" | unwrap n | detected_level="debug" [5m])`,
		`sum by (service_name) (sum_over_time({service_name="svc"} | logfmt | unwrap n [5m]))`,
		`sum by (k8s_pod_name) (sum_over_time({job="api"} | logfmt | unwrap n [5m]))`,
	}
	queries = append(queries, unwrapErrorSeriesQueries()...)
	queries = append(queries, rewrittenGroupingQueries()...)
	for _, pipeline := range settledLabelPipelines() {
		queries = append(queries, `sum_over_time(`+pipeline+` | unwrap n [5m])`, `sum by (msg, y) (count_over_time(`+pipeline+` [5m]))`)
	}
	queries = append(queries, hollowLabelQueries()...)
	// A label a parser wrote with an empty value is one a stage deletes.
	queries = append(queries, `sum by (zz) (count_over_time({job="again"} | logfmt zz="absent" | drop zz | label_format zz="k" [5m]))`)
	for _, stage := range []string{
		`| drop detected_level`,
		`| drop detected_level="error"`,
		`| keep job`,
		`| label_format detected_level="debug"`,
		`| label_format detected_level=job`,
	} {
		for _, matcher := range []string{
			`detected_level="error"`, `detected_level!="error"`, `detected_level=~"debug|error|api"`, `detected_level!~"info|err.*"`,
		} {
			rng := `count_over_time({job="api"} ` + stage + ` | ` + matcher + ` [5m])`
			queries = append(queries, rng, `sum(`+rng+`)`, `sum by (detected_level) (`+rng+`)`)
		}
	}
	return queries
}

// settledLabelPipelines run a parser after a stage that deleted, wrote or kept
// a label the line holds: `| logfmt`, `| json`, `| regexp`, `| pattern` and
// `| unpack` leave such a label as it is, and extract one nothing gave the row
// before. A parser that names its labels extracts them again.
func settledLabelPipelines() []string {
	var pipelines []string
	for _, stages := range []string{
		`| logfmt | drop msg | logfmt`,
		`| logfmt | logfmt | drop msg | logfmt`,
		`| logfmt | drop msg, y | logfmt`,
		`| logfmt | drop msg="a" | logfmt`,
		`| logfmt | drop msg | drop d | logfmt | drop y | logfmt`,
		`| logfmt | drop pod_extracted | logfmt`,
		`| logfmt | drop msg | logfmt msg | logfmt`,
		`|= "msg=" | logfmt | drop msg | regexp "msg=(?P<msg>.)"`,
		`| logfmt | drop msg | pattern "<_> msg=<msg> <_>"`,
		`| logfmt | drop msg | pattern "<_> msg=<msg> <_>" | msg="a"`,
		`| logfmt | drop msg | unpack | drop __error__, __error_details__`,
		`| logfmt | keep n, pod | logfmt`,
		`| logfmt | keep msg="a", n | logfmt`,
		`| logfmt | label_format was=msg | logfmt`,
		`| logfmt | drop msg, d | line_format "msg=again d=again" | logfmt`,
		`| logfmt x="msg", n | drop x | logfmt`,
		`| logfmt y="absent", n | drop y | logfmt`,
		`| label_format msg="" | logfmt`,
		`| label_format msg="k" | logfmt`,
		`| label_format n="q" | logfmt n`,
		`| label_format msg="k" | logfmt msg`,
		`| label_format zz="k" | logfmt zz="absent"`,
		`| logfmt | label_format msg="{{.pod}}" | logfmt n, msg`,
		`| drop pod | logfmt`,
		`| drop msg | logfmt`,
		`| drop __error__ | logfmt`,
		// An error is not a label a stage deletes for good.
		`| unpack | drop __error__, __error_details__, msg | unpack`,
		`| unpack | keep pod | drop __error__, __error_details__ | unpack`,
		// A parser that finds nothing extracts nothing.
		"| regexp `zz=(?P<msg>.)` | drop msg | logfmt",
		"| regexp `zz=(?P<msg>.)` | keep pod | logfmt",
		"| regexp `zz=(?P<msg>.)` | label_format y=msg | logfmt",
		"| regexp `d=(?P<msg>.)` | drop msg | logfmt",
		`| json msg | drop msg, __error__, __error_details__ | logfmt`,
	} {
		pipelines = append(pipelines, `{job="again"} `+stages)
	}
	return append(
		pipelines,
		`{job="again"} |= "{" | json | drop msg | json`,
		`{job="again"} |= "{" | json x="msg", y="none" | drop x, y | json`,
		`{job="packed"} | unpack | drop msg | logfmt`,
		`{job="packed"} | json | drop msg | unpack`,
		`{job="again"} | pattern "<_> msg=<msg> <_>" | drop msg | logfmt`,
		`{job="again"} |= "{" | label_format msg="k" | json msg`,
		`{job="again"} |= "{" | label_format msg="k" | json msg, zz="absent"`,
		`{job="again"} |= "{" | label_format zz="k" | json zz="absent"`,
		`{job="meta"} | drop msg | logfmt`,
	)
}

// hollowLabelQueries group by a label that the stream attributes store with an
// empty value, which is no label for a stage to delete, after one that would
// have and another that writes it.
func hollowLabelQueries() []string {
	var queries []string
	for _, stages := range []string{
		`| drop zone`,
		`| keep region`,
		`| keep zone="z1"`,
		`| keep detected_level`,
		`| label_format was=zone`,
		`| drop zone=""`,
		`| logfmt | drop zone`,
		`| label_format zone="" | drop zone`,
		`| label_format zone="w" | drop zone`,
	} {
		queries = append(queries, `sum by (zone) (count_over_time({job="hollow"} `+stages+` | label_format zone="k" [5m]))`)
	}
	return queries
}

// unwrapErrorSeriesQueries unwrap a label that is no number, so that every
// sample carries an error and its series the labels the pipeline left, a
// matched one a stage rewrote among them.
func unwrapErrorSeriesQueries() []string {
	return []string{
		`sum_over_time({service_name="svc"} | label_format service_name="z" | unwrap job [5m])`,
		`sum_over_time({service_name="svc"} | label_format service_name="z" | logfmt | unwrap msg [5m])`,
		`sum_over_time({TraceId="abc"} | logfmt | label_format TraceId="z" | unwrap job [5m])`,
		`sum_over_time({TraceId="abc"} | drop TraceId | logfmt | unwrap job [5m])`,
		`sum_over_time({service_name="svc"} | label_format service_name=job | unwrap job [5m])`,
		`sum_over_time({service_name="svc"} | drop service_name | unwrap job [5m])`,
		`sum by (service_name) (sum_over_time({service_name="svc"} | label_format service_name="z" | unwrap job [5m]))`,
		`sum by (service_name) (sum_over_time({service_name="svc"} | drop service_name | label_format service_name="z" | unwrap job [5m]))`,
		`max_over_time({service_name="svc"} | drop service_name | label_format service_name="z" | unwrap job [5m]) by (service_name)`,
	}
}

// rewrittenGroupingQueries group by a label that a stage deletes and a later
// one writes again. The reference groups such a label as empty where it
// groups the samples themselves, and by what the last stage wrote where it
// groups the series of a range aggregation.
func rewrittenGroupingQueries() []string {
	queries := []string{
		`sum by (service_name) (count_over_time({service_name="7"} | label_format a=service_name, service_name=a [5m]))`,
		`sum by (service_name) (count_over_time({service_name="svc"} | drop service_name | logfmt [5m]))`,
		`sum by (service_name) (count_over_time({service_name="svc"} | drop service_name | logfmt service_name="status" [5m]))`,
		`sum by (detected_level) (count_over_time({job="api"} | drop detected_level | logfmt detected_level="status" [5m]))`,
		`sum by (level) (count_over_time({job="api"} | drop detected_level | logfmt detected_level="status" [5m]))`,
		`sum by (detected_level) (count_over_time({job="api"} | drop detected_level | logfmt [5m]))`,
		`sum by (TraceId) (count_over_time({job="api"} | drop TraceId | logfmt [5m]))`,
		`sum by (service_name, detected_level) (count_over_time({job="api"} | drop detected_level | label_format detected_level="debug" [5m]))`,
		`sum by (msg) (count_over_time({job="api"} | logfmt | drop msg | logfmt [5m]))`,
		`sum by (msg) (count_over_time({job="api"} | logfmt | drop msg="a" | logfmt [5m]))`,
		`sum by (job) (count_over_time({job="api"} | label_format job="z" | drop job="z" | label_format job="y" [5m]))`,
		// The reference runs the pipeline of a variant ahead of the arm's own
		// extractor, which groups by what the last stage wrote.
		`variants(avg_over_time({job="api"} | logfmt | drop job | label_format job="z" | unwrap n [5m]) by (job)) of ({job="api"} | logfmt | drop job | label_format job="z" [5m])`,
	}
	for _, label := range []string{"job", "service_name", "TraceId", "detected_level", "k8s_pod_name"} {
		for _, deleted := range []string{
			`| drop ` + label,
			`| drop ` + label + `=~"error|svc|p1"`,
			`| keep msg`,
			`| keep ` + label + `=~"info|abc|p2"`,
			`| label_format was=` + label,
		} {
			rng := `(count_over_time({service_name="svc"} ` + deleted + ` | label_format ` + label + `="z" [5m]))`
			queries = append(queries, `sum by (`+label+`) `+rng, `max by (`+label+`) `+rng, `count by (`+label+`) `+rng)
		}
		pipeline := `({service_name="svc"} | logfmt | drop ` + label + ` | label_format ` + label + `="z" | unwrap n [5m])`
		queries = append(
			queries,
			`avg_over_time`+pipeline+` by (`+label+`)`,
			`sum by (`+label+`) (avg_over_time`+pipeline+`)`,
			`sum by (`+label+`) (sum_over_time`+pipeline+`)`,
		)
	}
	return queries
}

// TestPipelineLabelStateMatchesReference runs each query over
// [labelStateRows] and requires of ClickHouse the lines, with their labels,
// or the series, that the reference engine's own pipeline produces: a stage,
// a label filter and a series see each label as the stages before it left
// it, and the label a selector matched is among them.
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
		if _, err := db.Exec("INSERT INTO otel_logs SELECT toDateTime64('2026-01-01 00:04:30', 9), '" + r.traceID + "', '" + r.serviceName + "', '" + r.severity + "', 0, '" + r.line + "', " + mapLiteral(r.resource) + ", " + mapLiteral(r.metadata)); err != nil {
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
			stream := r.stream(selector.Matchers())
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
		stream := r.stream(matchers[0].Matchers)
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
	case *lokisyntax.MultiVariantExpr:
		// The corpus has variants of one arm.
		return referenceAggregation(t, e.Variants()[0], extracted)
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
	case "sum":
		return total
	case "count":
		return float64(len(values))
	case "avg":
		return total / float64(len(values))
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
