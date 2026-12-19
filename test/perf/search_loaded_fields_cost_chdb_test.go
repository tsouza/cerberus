//go:build chdb

// Sentinel: the span rows a TraceQL search answers with cost no more peak
// memory than cerberus v1.25.0's statement for the same request, now that
// each span carries the fields reference Tempo's fetch layer loads for it.
//
// A loaded field is one more value per span row: the projection renders its
// text, guarded by the conditions under which the fetch layer loads it. On a
// gate fixture of a few spans that projection is most of what the statement
// allocates beyond v1.25.0's. The test runs the statement cerberus sends
// today and the one v1.25.0 sent (testdata/status_and_kind_search_v1.25.0.sql,
// for the same request, arguments written in) over the latency gate's
// status_and_kind_combined seed, and holds today's peak memory to the latency
// gate's floor over v1.25.0's. Peak memory is the measure: at a few spans a
// statement's CPU time is a few milliseconds of planning, below the noise of
// any runner.
package perf

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chdb-io/chdb-go/chdb"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/test/perf/profile"
)

// loadedFieldsDatabase is the database the seed is written to, dropped when
// the test ends.
const loadedFieldsDatabase = "search_loaded_fields_cost"

// loadedFieldsQuery is the search the sentinel measures, over the request
// window loadedFieldsStartUnix plus loadedFieldsWindow, keeping
// loadedFieldsLimit traces.
const (
	loadedFieldsQuery     = `{ status = error && kind = server }`
	loadedFieldsLimit     = 20
	loadedFieldsStartUnix = 1772704800
	loadedFieldsWindow    = time.Hour
)

// loadedFieldsReference is v1.25.0's statement for the request.
const loadedFieldsReference = "testdata/status_and_kind_search_v1.25.0.sql"

// loadedFieldsSeed is the status_and_kind_combined fixture's three spans, one
// trace inside the request window: the root an erroring server span, its two
// children clients.
const loadedFieldsSeed = `INSERT INTO otel_traces (Timestamp, TraceId, SpanId, ParentSpanId, StatusCode, SpanKind, SpanName, ServiceName) VALUES
    ('2026-03-05 10:30:00', 'a0000000000000000000000000000001', '0000000000000001', '', 'Error', 'Server', 'r', 's'),
    ('2026-03-05 10:30:01', 'a0000000000000000000000000000001', '0000000000000002', '0000000000000001', 'Ok', 'Client', 'c', 's'),
    ('2026-03-05 10:30:02', 'a0000000000000000000000000000001', '0000000000000003', '0000000000000001', 'Unset', 'Client', 'c', 's')`

// loadedFieldsMemoryRatioBound is the latency gate's floor: today's statement
// may allocate at most 5% more than v1.25.0's.
const loadedFieldsMemoryRatioBound = 1.05

func TestSearchLoadedFieldsCost_ChDB(t *testing.T) {
	sess, err := chdb.NewSession("")
	if err != nil {
		t.Fatalf("open chdb session: %v", err)
	}
	for _, stmt := range []string{"DROP DATABASE IF EXISTS " + loadedFieldsDatabase, "CREATE DATABASE " + loadedFieldsDatabase, "USE " + loadedFieldsDatabase} {
		if _, err := chdbCostRun(sess, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		_, _ = chdbCostRun(sess, "USE default")
		_, _ = chdbCostRun(sess, "DROP DATABASE IF EXISTS "+loadedFieldsDatabase)
	})
	stmts, err := ddl.RenderAll(ddl.Config{Database: loadedFieldsDatabase}, []ddl.Signal{ddl.Traces})
	if err != nil {
		t.Fatalf("render the traces DDL: %v", err)
	}
	for _, stmt := range append(stmts, loadedFieldsSeed) {
		if _, err := chdbCostRun(sess, stmt); err != nil {
			t.Fatalf("seed: %.300v", err)
		}
	}

	reference, err := os.ReadFile(loadedFieldsReference)
	if err != nil {
		t.Fatalf("read v1.25.0's statement: %v", err)
	}
	before := strings.TrimSpace(string(reference))
	after := loadedFieldsStatement(t)

	if b, a := loadedFieldsSpans(t, sess, before), loadedFieldsSpans(t, sess, after); a != b {
		t.Fatalf("the statement answers %s, v1.25.0's %s", a, b)
	}
	beforePeak, afterPeak := chdbCostPeak(t, sess, before), chdbCostPeak(t, sess, after)
	ratio := float64(afterPeak) / float64(beforePeak)
	t.Logf("peak memory: v1.25.0 %d bytes, now %d bytes, %.3fx", beforePeak, afterPeak, ratio)
	if ratio > loadedFieldsMemoryRatioBound {
		t.Errorf("the statement allocates %.3fx v1.25.0's peak memory (%d against %d bytes), past %.2fx", ratio, afterPeak, beforePeak, loadedFieldsMemoryRatioBound)
	}
}

// loadedFieldsStatement is the statement /api/search sends first for the
// request, its arguments written in: the search lowered over the request
// window with its trace limit's complement left out, as the handler sends it
// before it knows whether the window's traces leave places for the
// complement to fill (runTraceLimitComplemented).
func loadedFieldsStatement(t *testing.T) string {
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
	return profile.InlineArgs(sql, args)
}

// loadedFieldsSpans is the spans statement answers with, as their sorted
// (TraceId, SpanId) pairs.
func loadedFieldsSpans(t *testing.T, sess *chdb.Session, statement string) string {
	t.Helper()
	out, err := chdbCostRun(sess, "SELECT arraySort(groupArray((Attributes['__cerberus_traceID'], Attributes['__cerberus_spanID']))) AS spans FROM ("+statement+")")
	if err != nil {
		t.Fatalf("answer: %.300v", err)
	}
	var answer struct {
		Data []struct {
			Spans [][]string `json:"spans"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil || len(answer.Data) != 1 {
		t.Fatalf("decode the answer %.300q: %v", out, err)
	}
	b, err := json.Marshal(answer.Data[0].Spans)
	if err != nil {
		t.Fatalf("encode the answer: %v", err)
	}
	return string(b)
}
