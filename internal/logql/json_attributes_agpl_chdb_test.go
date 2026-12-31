//go:build chdb_agpl_oracle

package logql

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	oracle "github.com/tsouza/cerberus/test/spec/parityoracle/logql"
)

// jsonLogsTableName is the copy of otel_logs whose attribute columns are JSON.
const jsonLogsTableName = "otel_logs_json"

// TestJSONAttributesAnswerTheReference requires the reference engine's own answer
// of the queries over a selector that matched a top-level column where
// ResourceAttributes and LogAttributes are ClickHouse JSON columns.
func TestJSONAttributesAnswerTheReference(t *testing.T) {
	db := seriesKeyTable(t)
	ctx, s := jsonLogs(t, db, "SELECT * REPLACE (toJSONString(ResourceAttributes) AS ResourceAttributes, toJSONString(LogAttributes) AS LogAttributes) FROM otel_logs")

	for i, template := range jsonAttributesQueries() {
		sel := seriesKeySelectors[i%len(seriesKeySelectors)]
		q := sel.query
		q.Expr = strings.NewReplacer("SEL", sel.selector, "LABEL", sel.label).Replace(template)
		t.Run(fmt.Sprintf("%s step %v", q.Expr, q.Step), func(t *testing.T) {
			got, err := clickHouseAnswerOver(ctx, t, db, s, q)
			if err != nil {
				t.Fatal(err)
			}
			requireSameSamples(t, q.Expr, q, got, referenceAnswer(t, seriesKeyReferenceStreams(sel.label, false), q))
		})
	}
}

// jsonLogs creates jsonLogsTableName holding rows, the body of an INSERT, and
// returns the context and the schema a query reads it under.
func jsonLogs(t *testing.T, db *sql.DB, rows string) (context.Context, schema.Logs) {
	t.Helper()
	for _, stmt := range []string{
		"CREATE OR REPLACE TABLE " + jsonLogsTableName + " (Timestamp DateTime64(9), TraceId String, SpanId String, ServiceName LowCardinality(String), SeverityText LowCardinality(String), SeverityNumber UInt8, Body String, " +
			"ResourceAttributes JSON, LogAttributes JSON) ENGINE = MergeTree ORDER BY Timestamp",
		"INSERT INTO " + jsonLogsTableName + " " + rows,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("store the logs in JSON columns: %v", err)
		}
	}
	s := schema.DefaultOTelLogs()
	s.LogsTable = jsonLogsTableName
	return chsql.WithSchemaStrategies(context.Background(), chsql.SchemaStrategies{Attrs: chsql.AttrStrategies{
		s.ResourceAttributesColumn: chsql.AttrStrategyJSON,
		s.AttributesColumn:         chsql.AttrStrategyJSON,
	}}), s
}

// TestJSONTypedAttributesAnswerTheReference requires the reference engine's own
// answer of the queries where a JSON column stores labels as numbers, floats
// and booleans: a label is text to the reference, which holds the value's.
func TestJSONTypedAttributesAnswerTheReference(t *testing.T) {
	const lines = 4
	records := []struct {
		resource, metadata string
		labels             map[string]string
	}{
		{`{"zone":"z1","port":8080,"up":true,"ratio":1.5}`, `{"status":500}`, map[string]string{"zone": "z1", "port": "8080", "up": "true", "ratio": "1.5", "status": "500"}},
		{`{"zone":"z2","port":9090,"up":false,"ratio":-3}`, `{"status":404}`, map[string]string{"zone": "z2", "port": "9090", "up": "false", "ratio": "-3", "status": "404"}},
		{`{"zone":"z1","port":"8080","up":"true","ratio":0}`, `{"status":"500"}`, map[string]string{"zone": "z1", "port": "8080", "up": "true", "ratio": "0", "status": "500"}},
		{`{"zone":7,"port":"http","ratio":0.25}`, `{"status":"none"}`, map[string]string{"zone": "7", "port": "http", "ratio": "0.25", "status": "none"}},
		{`{"zone":true}`, `{}`, map[string]string{"zone": "true"}},
		{`{"up":true,"port":-1}`, `{"status":true}`, map[string]string{"up": "true", "port": "-1", "status": "true"}},
	}
	var rows []string
	var streams, metadataStreams []oracle.Stream
	for i, r := range records {
		job := fmt.Sprintf("j%d", i%2)
		stream := oracle.Stream{Labels: map[string]string{"service_name": "typed", "job": job, DetectedLevelLabel: "info"}}
		maps.Copy(stream.Labels, r.labels)
		for l := range lines + i {
			at := seriesKeyStart.Add(time.Duration(l*50+i) * time.Second)
			rows = append(rows, fmt.Sprintf("(toDateTime64('%s', 9), '', '', 'typed', 'INFO', 0, 'line', '%s', '%s')",
				at.Format(time.DateTime), strings.Replace(r.resource, "{", `{"job":"`+job+`",`, 1), r.metadata))
			stream.Entries = append(stream.Entries, oracle.Entry{TMillis: at.UnixMilli(), Line: "line"})
		}
		metadataStreams = append(metadataStreams, stream)
		stream.Labels = maps.Clone(stream.Labels)
		delete(stream.Labels, "status")
		streams = append(streams, stream)
	}
	db := logsTable(t, []string{logRow(seriesKeyStart, nil, "info", "", nil, nil)})
	ctx, s := jsonLogs(t, db, "VALUES "+strings.Join(rows, ", "))

	ask := func(streams []oracle.Stream, expr string) {
		for _, q := range []oracle.Query{seriesKeyInstant, seriesKeyGrid} {
			q.Expr = expr
			t.Run(fmt.Sprintf("%s step %v", q.Expr, q.Step), func(t *testing.T) {
				got, err := clickHouseAnswerOver(ctx, t, db, s, q)
				if err != nil {
					t.Fatal(err)
				}
				requireSameSamples(t, q.Expr, q, got, referenceAnswer(t, streams, q))
			})
		}
	}
	const sel = `service_name="typed"`
	for _, matcher := range []string{
		// A text only a string reads as, and one another value reads as.
		`zone="z1"`, `zone!="z1"`, `port="http"`, `port!="http"`,
		`port="8080"`, `port!="8080"`, `up="true"`, `up!="true"`, `up="false"`, `ratio="1.5"`, `ratio="-3"`, `zone="7"`, `zone="true"`,
		// A missing label is an empty one, and a number is not.
		`port=""`, `port!=""`, `up=""`, `up!=""`, `zone=""`,
		`zone=~"z1|z2"`, `zone!~"z1|z2"`, `zone=~"z1"`, `zone=~"z.|7"`, `port=~"80.+"`, `port!~"80.+"`, `port=~".*"`, `up=~"t.*|f"`,
	} {
		ask(streams, `count_over_time({`+sel+`, `+matcher+`}[5m])`)
		ask(streams, `sum by (job) (count_over_time({`+sel+`} | `+matcher+` [5m]))`)
	}
	for _, expr := range []string{
		`count_over_time({SEL, up=~"t.*|"}[5m])`,
		`sum by (zone) (count_over_time({SEL}[5m]))`,
		`sum by (zone, port, up) (count_over_time({SEL}[5m]))`,
		`max by (ratio) (count_over_time({SEL, zone="z1"}[5m]))`,
		`sum by (zone) (count_over_time({SEL, zone="z1"}[5m]))`,
		`count_over_time({SEL} | port != "http" | port > 8080 [5m])`,
		`count_over_time({SEL} | port != "http" | port = 8080 [5m])`,
		`sum by (port) (count_over_time({SEL} | ratio < 1 [5m]))`,
		`sum by (zone) (sum_over_time({SEL, port!="http", port!=""} | unwrap port [5m]))`,
		`max_over_time({SEL} | ratio != "" | unwrap ratio [5m]) by (job)`,
		`count_over_time({SEL} | keep port, up [5m])`,
		`count_over_time({SEL} | drop port [5m])`,
		`sum by (x) (count_over_time({SEL} | label_format x=port [5m]))`,
		`sum by (x) (count_over_time({SEL} | label_format x="{{.up}}-{{.ratio}}" [5m]))`,
		`bytes_over_time({SEL} | line_format "{{.port}} {{.up}}" [5m])`,
		`label_replace(sum by (port) (count_over_time({SEL}[5m])), "x", "$1", "port", "(.).*")`,
	} {
		ask(streams, strings.ReplaceAll(expr, "SEL", sel))
	}
	for _, expr := range []string{
		`sum by (status) (count_over_time({SEL}[5m]))`,
		`sum by (job) (count_over_time({SEL} | status="500" [5m]))`,
		`sum by (job) (count_over_time({SEL} | status!="none" [5m]))`,
		`sum by (job) (count_over_time({SEL} | status="none" [5m]))`,
		`sum by (job) (count_over_time({SEL} | status=~"[45].." [5m]))`,
		`sum by (status) (count_over_time({SEL} | status != "none" | status != "true" | status >= 500 [5m]))`,
	} {
		ask(metadataStreams, strings.ReplaceAll(expr, "SEL", sel))
	}
}

// jsonAttributesQueries are read as [seriesKeyQueries] are: LABEL is the label
// the selector SEL matched.
func jsonAttributesQueries() []string {
	return append(jsonWholeKeyQueries(), jsonControlQueries()...)
}

// jsonWholeKeyQueries key their series by the stored labels less the matched
// one, which takes that label out of the bare attribute column
// ([chplan.MapWithoutKeys]).
func jsonWholeKeyQueries() []string {
	const count = `count_over_time(SEL[5m])`
	return []string{
		`max(` + count + `)`,
		`avg(rate(SEL[5m]))`,
		count,
		`count(` + count + `)`,
		`bytes_rate(SEL[5m])`,
		`topk(2, ` + count + `)`,
		`sum(` + count + ` > 1)`,
		`sum without (pod) (` + count + `)`,
		`max without (LABEL) (` + count + `)`,
		`count_over_time(SEL |= "n" [5m])`,
		`count_over_time(SEL | line_format "x" [5m])`,
		`count_over_time(SEL | decolorize [5m])`,
		`count_over_time(SEL | LABEL!="" [5m])`,
	}
}

// jsonControlQueries never take a label out of the bare attribute column: they
// read single labels of it, or a map that another map function already built.
// They are controls: they pin that those reads answer on a JSON column too, and
// say nothing about the read [jsonWholeKeyQueries] cover.
func jsonControlQueries() []string {
	const count = `count_over_time(SEL[5m])`
	return []string{
		`sum(` + count + `)`,
		`sum by (LABEL) (` + count + `)`,
		`count by (job, LABEL) (` + count + `)`,
		`count_over_time(SEL | logfmt [5m])`,
		`count_over_time(SEL | drop job [5m])`,
		`count_over_time(SEL | drop LABEL [5m])`,
		`count_over_time(SEL | keep job, LABEL [5m])`,
		`count_over_time(SEL | label_format x=LABEL [5m])`,
		`max(count_over_time(SEL | drop detected_level [5m]))`,
		`max_over_time(SEL | logfmt | unwrap n [5m])`,
		`max_over_time(SEL | logfmt | unwrap n [5m]) without (pod)`,
		`label_replace(` + count + `, "x", "$1", "LABEL", "(.).*")`,
		`label_replace(` + count + `, "x", "$1", "job", "(.).*")`,
	}
}
