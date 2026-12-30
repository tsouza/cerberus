//go:build chdb_agpl_oracle

package logql

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	_ "github.com/chdb-io/chdb-go/chdb/driver"
	lokisyntax "github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chsql"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// keyReadRow is one stored line, its stream labels and its structured
// metadata.
type keyReadRow struct {
	line             string
	stream, metadata string // map(…) arguments
	streamLabels     []string
	metadataLabels   []string
}

// keyReadRows covers, for the labels the queries of
// [labelKeyReadQueries] read, a name held by the stream, by the metadata and
// by neither, and a `| label_format` destination the row already holds.
var keyReadRows = []keyReadRow{
	{line: "both", stream: `'job','j','tenant','t1'`, metadata: `'env','m-env','lvl','error'`, streamLabels: []string{"job", "j", "tenant", "t1"}, metadataLabels: []string{"env", "m-env", "lvl", "error"}},
	{line: "stream", stream: `'job','j','env','prod'`, metadata: `'num','7'`, streamLabels: []string{"job", "j", "env", "prod"}, metadataLabels: []string{"num", "7"}},
	{line: "metadata", stream: `'job','j'`, metadata: `'env','prod','tenant','t2','num','70'`, streamLabels: []string{"job", "j"}, metadataLabels: []string{"env", "prod", "tenant", "t2", "num", "70"}},
	{line: "neither", stream: `'job','j'`, metadata: `'other','x'`, streamLabels: []string{"job", "j"}, metadataLabels: []string{"other", "x"}},
	{line: "stream destination", stream: `'job','j','dst','s-dst'`, metadata: `'env','prod'`, streamLabels: []string{"job", "j", "dst", "s-dst"}, metadataLabels: []string{"env", "prod"}},
	{line: "metadata destination", stream: `'job','j','env','s-env'`, metadata: `'dst','m-dst'`, streamLabels: []string{"job", "j", "env", "s-env"}, metadataLabels: []string{"dst", "m-dst"}},
}

// TestLabelFilterAfterStageMatchesReference runs each query of
// [labelKeyReadQueries] and [nestedStageQueries] over [keyReadRows] and requires the lines ClickHouse
// returns to be those the reference engine's own pipeline keeps.
func TestLabelFilterAfterStageMatchesReference(t *testing.T) {
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("CREATE OR REPLACE TABLE otel_logs (Timestamp DateTime64(9), ServiceName LowCardinality(String), SeverityText LowCardinality(String), SeverityNumber UInt8, Body String, " +
		"ResourceAttributes Map(LowCardinality(String), String), LogAttributes Map(LowCardinality(String), String)) ENGINE = MergeTree ORDER BY Timestamp"); err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, r := range keyReadRows {
		if _, err := db.Exec("INSERT INTO otel_logs SELECT toDateTime64('2026-01-01 00:00:30', 9), 'svc', '', 0, '" + r.line + "', map(" + r.stream + "), map(" + r.metadata + ")"); err != nil {
			t.Fatalf("seed %s: %v", r.line, err)
		}
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	kept := map[bool]int{}
	for _, q := range slices.Concat(labelKeyReadQueries, nestedStageQueries) {
		t.Run(q, func(t *testing.T) {
			expr, err := syntax.ParseExpr(q)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			plan, err := LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelLogs(), start, start.Add(time.Minute), 0, LowerOpts{LogLineLimit: 100, LogLineBackward: true})
			if err != nil {
				t.Fatalf("lower: %v", err)
			}
			stmt, args, err := chsql.Emit(context.Background(), plan)
			if err != nil {
				t.Fatalf("emit: %v", err)
			}
			stmt = inlineOracleArgs(t, stmt, args)
			rows, err := db.Query("SELECT Line FROM (" + stmt + ") ORDER BY Line")
			if err != nil {
				t.Fatalf("query: %v\nsql: %s", err, stmt)
			}
			defer func() { _ = rows.Close() }()
			var got []string
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					t.Fatalf("scan: %v", err)
				}
				got = append(got, line)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("rows: %v", err)
			}

			ref, err := lokisyntax.ParseLogSelector(q, true)
			if err != nil {
				t.Fatalf("reference parse: %v", err)
			}
			pipeline, err := ref.Pipeline()
			if err != nil {
				t.Fatalf("reference pipeline: %v", err)
			}
			var want []string
			for _, r := range keyReadRows {
				_, _, ok := pipeline.ForStream(labels.FromStrings(r.streamLabels...)).ProcessString(start.UnixNano(), r.line, labels.FromStrings(r.metadataLabels...))
				kept[ok]++
				if ok {
					want = append(want, r.line)
				}
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("ClickHouse keeps %q, the reference %q\nsql: %s", got, want, stmt)
			}
		})
	}
	if kept[true] == 0 || kept[false] == 0 {
		t.Errorf("the queries keep %d rows and drop %d; the corpus must do both", kept[true], kept[false])
	}
}
