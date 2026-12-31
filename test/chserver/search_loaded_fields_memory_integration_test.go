//go:build integration

package chserver

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// loadedFieldsBuilds are the builds the sentinel runs on: the oldest LTS line
// cerberus supports and the line its releases are measured on.
var loadedFieldsBuilds = []string{
	"clickhouse/clickhouse-server:26.3.17.56-alpine",
	"clickhouse/clickhouse-server:26.8.36.3-alpine",
}

// loadedFieldsQuery is the search the sentinel measures, over the request
// window loadedFieldsStartUnix plus loadedFieldsWindow, keeping
// loadedFieldsLimit traces: the latency gate's status_and_kind_combined
// fixture.
const (
	loadedFieldsQuery     = `{ status = error && kind = server }`
	loadedFieldsLimit     = 20
	loadedFieldsStartUnix = 1772704800
	loadedFieldsWindow    = time.Hour
)

// loadedFieldsReference is cerberus v1.25.0's statement for the request, its
// arguments written in.
const loadedFieldsReference = "testdata/status_and_kind_search_v1.25.0.sql"

// loadedFieldsSeed is the fixture's three spans, one trace inside the request
// window: the root an erroring server span, its two children clients.
const loadedFieldsSeed = `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, StatusCode, SpanKind, SpanName, ServiceName) VALUES
    ('2026-03-05 10:30:00', 'a0000000000000000000000000000001', '0000000000000001', '', 'Error', 'Server', 'r', 's'),
    ('2026-03-05 10:30:01', 'a0000000000000000000000000000001', '0000000000000002', '0000000000000001', 'Ok', 'Client', 'c', 's'),
    ('2026-03-05 10:30:02', 'a0000000000000000000000000000001', '0000000000000003', '0000000000000001', 'Unset', 'Client', 'c', 's')`

// The measurement: each statement runs loadedFieldsRuns times, and its peak
// memory is the median memory_usage the query log records, every allocation
// counted as it is made (max_untracked_memory = 0). Measured so, v1.25.0's
// statement for the request and today's differ only by the two loaded fields:
// projected as the values the filter fixes, they add about 3% on 26.3 and
// 26.8; computed per span from the columns, about 13%. The bound sits between.
const (
	loadedFieldsRuns            = 5
	loadedFieldsFixedFieldBound = 1.05
)

// TestSearchLoadedFieldsMemory pins how a search projects a loaded field every
// span it answers with fixes: the first statement /api/search sends for
// `{ status = error && kind = server }`, the span rows it answers with,
// carries the status and kind reference Tempo's fetch layer loads for each
// span, and every such span holds `error` and `server`, so the statement
// projects those values rather than computing them per span. The test holds
// the statement's peak memory over v1.25.0's statement for the same request,
// which carries no loaded field, to loadedFieldsFixedFieldBound. It measures
// the projection of the fields, not the search's cost against v1.25.0: under
// the latency gate's settings the same statement allocates about 1.24 times
// v1.25.0's (CHANGELOG, Known costs, #4930). Peak memory is the measure
// because a statement's few milliseconds of CPU at this size sit below the
// noise of any runner.
func TestSearchLoadedFieldsMemory(t *testing.T) {
	reference, err := os.ReadFile(loadedFieldsReference)
	if err != nil {
		t.Fatalf("read v1.25.0's statement: %v", err)
	}
	before := boundStatement{sql: strings.TrimSpace(string(reference))}
	after := loadedFieldsStatement(t)
	for _, image := range loadedFieldsBuilds {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), serverBootBudget)
			defer cancel()
			s := startServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Traces}); err != nil {
				t.Fatalf("%s: apply DDL: %v", image, err)
			}
			s.exec(ctx, t, loadedFieldsSeed)

			if b, a := s.loadedFieldsSpans(ctx, t, before), s.loadedFieldsSpans(ctx, t, after); a != b {
				t.Fatalf("%s: the statement answers %s, v1.25.0's %s", image, a, b)
			}
			beforePeak, afterPeak := s.medianPeak(ctx, t, before, "loaded-fields-before", loadedFieldsRuns), s.medianPeak(ctx, t, after, "loaded-fields-after", loadedFieldsRuns)
			ratio := float64(afterPeak) / float64(beforePeak)
			t.Logf("%s: peak memory v1.25.0 %d bytes, now %d bytes, %.3fx", image, beforePeak, afterPeak, ratio)
			if ratio > loadedFieldsFixedFieldBound {
				t.Errorf("%s: the statement allocates %.3fx v1.25.0's peak memory (%d against %d bytes), past %.2fx: its loaded fields are computed per span",
					image, ratio, afterPeak, beforePeak, loadedFieldsFixedFieldBound)
			}
		})
	}
}

// boundStatement is a statement, the arguments it binds and the settings it
// runs with.
type boundStatement struct {
	sql      string
	args     []any
	settings clickhouse.Settings
}

// loadedFieldsStatement is the statement /api/search sends first for the
// request: the search lowered over the request
// window with its trace limit's complement left out, as the handler sends it
// before it knows whether the window's traces leave places for the
// complement to fill (runTraceLimitComplemented).
func loadedFieldsStatement(t *testing.T) boundStatement {
	t.Helper()
	start := time.Unix(loadedFieldsStartUnix, 0).UTC()
	ctx := tempo.ExplainContext(context.Background(), start, start.Add(loadedFieldsWindow), loadedFieldsLimit)
	s := schema.DefaultOTelTraces()
	lang := tempo.NewExplainLang(s, time.Minute)
	plan, meta, err := lang.Parse(ctx, loadedFieldsQuery)
	if err != nil {
		t.Fatalf("lower: %v", err)
	}
	limited := 0
	chplan.Walk(plan, func(n chplan.Node) bool {
		if stl, ok := n.(*chplan.SearchTraceLimit); ok && stl.Complement != nil {
			stl.Complement, stl.Overlap = nil, chplan.TraceOverlap{}
			limited++
		}
		return true
	})
	if limited != 1 {
		t.Fatalf("the search carries %d complemented trace limits, want 1", limited)
	}
	if plan, err = lang.ProjectSamples(plan, meta); err != nil {
		t.Fatalf("project: %v", err)
	}
	sql, args, err := chsql.Emit(chsql.WithSpansTable(ctx, s.SpansTable), optimizer.Default().Run(ctx, plan))
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	return boundStatement{sql: sql, args: args}
}

// loadedFieldsSpans is the spans statement answers with, as its sorted
// (TraceId, SpanId) pairs.
func (s *server) loadedFieldsSpans(ctx context.Context, t *testing.T, statement boundStatement) string {
	t.Helper()
	var spans []string
	if err := s.admin.Conn().QueryRow(ctx,
		"SELECT arraySort(groupArray(concat(Attributes['__cerberus_traceID'], '/', Attributes['__cerberus_spanID']))) FROM ("+statement.sql+")",
		statement.args...).
		Scan(&spans); err != nil {
		t.Fatalf("%s: answer: %v", s.image, err)
	}
	return strings.Join(spans, ",")
}

// medianPeak is the peak memory of medianCost.
func (s *server) medianPeak(ctx context.Context, t *testing.T, statement boundStatement, label string, runs int) int64 {
	t.Helper()
	return s.medianCost(ctx, t, statement, label, runs).peak
}

// statementCost is what the query log records a statement to have cost: its
// peak memory in bytes and its CPU time in microseconds.
type statementCost struct{ peak, cpu int64 }

// medianCost runs statement runs times and returns the medians of the costs
// the query log records for the runs, every allocation counted as it is made
// (max_untracked_memory = 0) and the query condition cache off.
func (s *server) medianCost(ctx context.Context, t *testing.T, statement boundStatement, label string, runs int) statementCost {
	t.Helper()
	settings := clickhouse.Settings{
		"use_query_condition_cache": 0,
		"max_untracked_memory":      0,
	}
	for name, v := range statement.settings {
		settings[name] = v
	}
	peaks, cpus := make([]int64, 0, runs), make([]int64, 0, runs)
	for i := range runs {
		qid := fmt.Sprintf("%s-%d-%d", label, i, time.Now().UnixNano())
		runCtx := clickhouse.Context(ctx, clickhouse.WithQueryID(qid), clickhouse.WithSettings(settings))
		rows, err := s.admin.Conn().Query(runCtx, statement.sql, statement.args...)
		if err != nil {
			t.Fatalf("%s: run: %v", s.image, err)
		}
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: run: %v", s.image, err)
		}
		_ = rows.Close()
		s.flushLogs(ctx, t)
		var cost statementCost
		if err := s.admin.Conn().QueryRow(ctx,
			"SELECT toInt64(memory_usage), toInt64(ProfileEvents['UserTimeMicroseconds'] + ProfileEvents['SystemTimeMicroseconds']) FROM system.query_log WHERE type = 'QueryFinish' AND query_id = ?", qid).
			Scan(&cost.peak, &cost.cpu); err != nil {
			t.Fatalf("%s: read the query log: %v", s.image, err)
		}
		peaks, cpus = append(peaks, cost.peak), append(cpus, cost.cpu)
	}
	slices.Sort(peaks)
	slices.Sort(cpus)
	return statementCost{peak: peaks[len(peaks)/2], cpu: cpus[len(cpus)/2]}
}
