//go:build chdb_agpl_oracle

package logql

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// jsonLogsTableName is the copy of otel_logs whose attribute columns are JSON.
const jsonLogsTableName = "otel_logs_json"

// TestJSONAttributesAnswerTheReference requires the reference engine's own answer
// of the queries over a selector that matched a top-level column where
// ResourceAttributes and LogAttributes are ClickHouse JSON columns.
func TestJSONAttributesAnswerTheReference(t *testing.T) {
	db := seriesKeyTable(t)
	for _, ddl := range []string{
		"CREATE OR REPLACE TABLE " + jsonLogsTableName + " (Timestamp DateTime64(9), TraceId String, SpanId String, ServiceName LowCardinality(String), SeverityText LowCardinality(String), SeverityNumber UInt8, Body String, " +
			"ResourceAttributes JSON, LogAttributes JSON) ENGINE = MergeTree ORDER BY Timestamp",
		"INSERT INTO " + jsonLogsTableName + " SELECT * REPLACE (toJSONString(ResourceAttributes) AS ResourceAttributes, toJSONString(LogAttributes) AS LogAttributes) FROM otel_logs",
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("copy the logs into JSON columns: %v", err)
		}
	}
	s := schema.DefaultOTelLogs()
	s.LogsTable = jsonLogsTableName
	ctx := chsql.WithSchemaStrategies(context.Background(), chsql.SchemaStrategies{Attrs: chsql.AttrStrategies{
		s.ResourceAttributesColumn: chsql.AttrStrategyJSON,
		s.AttributesColumn:         chsql.AttrStrategyJSON,
	}})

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
