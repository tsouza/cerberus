package chsql

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

// TestEmitSearchTraceLimit_RequiresBothInputRoles pins that both named child-schema roles are required.
func TestEmitSearchTraceLimit_RequiresBothInputRoles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		traceID   string
		timestamp string
		wantErr   bool
	}{
		{name: "both present", traceID: "TraceId", timestamp: "Timestamp", wantErr: false},
		{name: "timestamp unset", traceID: "TraceId", timestamp: "", wantErr: true},
		{name: "trace id unset", traceID: "", timestamp: "Timestamp", wantErr: true},
		{name: "both unset", traceID: "", timestamp: "", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := &chplan.SearchTraceLimit{
				Input:      &chplan.Scan{Table: "otel_traces", Columns: []string{tc.traceID, tc.timestamp}, Roles: []chplan.Column{{Name: tc.traceID, Role: chplan.RoleTraceID}, {Name: tc.timestamp, Role: chplan.RoleTimestamp}}},
				TraceLimit: 7,
			}
			sql, _, err := Emit(context.Background(), n)
			if tc.wantErr {
				if !errors.Is(err, ErrUnsupported) {
					t.Fatalf("Emit err = %v, want ErrUnsupported (SQL: %s)", err, sql)
				}
				return
			}
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
		})
	}
}

// searchTraceLimitRowSource is a closed spans row source whose trace-id and
// timestamp drivers are named traceID and timestamp, filtered to SpanName =
// name so two sources render apart.
func searchTraceLimitRowSource(traceID, timestamp, name string) chplan.Node {
	return &chplan.Filter{
		Input: &chplan.Scan{
			Table:   "otel_traces",
			Columns: []string{traceID, timestamp, "SpanName"},
			Roles:   []chplan.Column{{Name: traceID, Role: chplan.RoleTraceID}, {Name: timestamp, Role: chplan.RoleTimestamp}},
		},
		Predicate: &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "SpanName"}, Right: &chplan.LitString{V: name}},
	}
}

// TestEmitSearchTraceLimit_RankRendersTheRanking pins that a SearchTraceLimit
// with a Rank ranks its traces over Rank and drains them from Input: the outer
// SELECT reads Input, the top-N subquery reads Rank.
func TestEmitSearchTraceLimit_RankRendersTheRanking(t *testing.T) {
	t.Parallel()
	n := &chplan.SearchTraceLimit{
		Input:      searchTraceLimitRowSource("TraceId", "Timestamp", "drain"),
		Rank:       searchTraceLimitRowSource("TraceId", "Timestamp", "rank"),
		TraceLimit: 7,
	}
	sql, args, err := Emit(context.Background(), n)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	ranking := strings.Index(sql, "GLOBAL IN (")
	if ranking < 0 {
		t.Fatalf("no top-N subquery in %s", sql)
	}
	if len(args) != 2 || args[0] != "drain" || args[1] != "rank" {
		t.Fatalf("args = %v, want [drain rank]: the outer drain reads Input, the ranking reads Rank (SQL: %s)", args, sql)
	}
	if strings.Count(sql[:ranking], "?") != 1 || strings.Count(sql[ranking:], "?") != 1 {
		t.Fatalf("drain / rank predicates not split around the top-N subquery: %s", sql)
	}
}

// TestEmitSearchTraceLimit_RankDriverMismatch pins that a Rank whose trace-id
// or timestamp driver is named differently from Input's is rejected: the
// ranking subquery selects and orders by Input's driver names.
func TestEmitSearchTraceLimit_RankDriverMismatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		traceID, timestamp string
		wantErr            bool
	}{
		{name: "same drivers", traceID: "TraceId", timestamp: "Timestamp"},
		{name: "trace id differs", traceID: "Tid", timestamp: "Timestamp", wantErr: true},
		{name: "timestamp differs", traceID: "TraceId", timestamp: "Ts", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := &chplan.SearchTraceLimit{
				Input:      searchTraceLimitRowSource("TraceId", "Timestamp", "drain"),
				Rank:       searchTraceLimitRowSource(tc.traceID, tc.timestamp, "rank"),
				TraceLimit: 7,
			}
			sql, _, err := Emit(context.Background(), n)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("Emit: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("Emit err = %v, want ErrUnsupported (SQL: %s)", err, sql)
			}
		})
	}
}

// searchTraceLimitOverlap is the overlap question of a search over the
// window [1000, 2000] widened to the trace window [500, 2500].
var searchTraceLimitOverlap = chplan.TraceOverlap{
	SpansTable:      "otel_traces",
	TraceIDColumn:   "TraceId",
	TimestampColumn: "Timestamp",
	DurationColumn:  "Duration",
	WindowStartNano: 1000,
	WindowEndNano:   2000,
	TraceStartNano:  500,
	TraceEndNano:    2500,
}

// TestEmitSearchTraceLimit_ComplementRendersTheChoice pins that a
// SearchTraceLimit with a Rank and a Complement drains the traces its choice
// selects: Rank's newest traces bound once as a scalar, the Complement's
// read only while that scalar leaves places free, after Rank's.
func TestEmitSearchTraceLimit_ComplementRendersTheChoice(t *testing.T) {
	t.Parallel()
	n := &chplan.SearchTraceLimit{
		Input:      searchTraceLimitRowSource("TraceId", "Timestamp", "drain"),
		Rank:       searchTraceLimitRowSource("TraceId", "Timestamp", "rank"),
		Complement: searchTraceLimitRowSource("TraceId", "Timestamp", "complement"),
		TraceLimit: 7,
		Overlap:    searchTraceLimitOverlap,
	}
	sql, args, err := Emit(context.Background(), n)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	for _, want := range []string{
		"AS " + chosenFirstAlias,
		"length(" + chosenFirstAlias + ") < 7",
		"NOT has(" + chosenFirstAlias + ", `TraceId`)",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("SQL missing %q: %s", want, sql)
		}
	}
	if !slices.Contains(args, "rank") || !slices.Contains(args, "complement") {
		t.Fatalf("args = %v, want the rank and complement predicates both bound (SQL: %s)", args, sql)
	}
}

// TestEmitSearchTraceLimit_ComplementWithoutRank pins that a Complement is
// rejected without the Rank it complements.
func TestEmitSearchTraceLimit_ComplementWithoutRank(t *testing.T) {
	t.Parallel()
	n := &chplan.SearchTraceLimit{
		Input:      searchTraceLimitRowSource("TraceId", "Timestamp", "drain"),
		Complement: searchTraceLimitRowSource("TraceId", "Timestamp", "complement"),
		TraceLimit: 7,
		Overlap:    searchTraceLimitOverlap,
	}
	if sql, _, err := Emit(context.Background(), n); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Emit err = %v, want ErrUnsupported (SQL: %s)", err, sql)
	}
}

// TestEmitSearchTraceLimit_ComplementDriverMismatch pins that a Complement
// whose trace-id or timestamp driver is named differently from Input's is
// rejected, as a Rank's is.
func TestEmitSearchTraceLimit_ComplementDriverMismatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		traceID, timestamp string
	}{
		{name: "trace id differs", traceID: "Tid", timestamp: "Timestamp"},
		{name: "timestamp differs", traceID: "TraceId", timestamp: "Ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := &chplan.SearchTraceLimit{
				Input:      searchTraceLimitRowSource("TraceId", "Timestamp", "drain"),
				Rank:       searchTraceLimitRowSource("TraceId", "Timestamp", "rank"),
				Complement: searchTraceLimitRowSource(tc.traceID, tc.timestamp, "complement"),
				TraceLimit: 7,
				Overlap:    searchTraceLimitOverlap,
			}
			sql, _, err := Emit(context.Background(), n)
			if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "Complement drivers") {
				t.Fatalf("Emit err = %v, want ErrUnsupported naming the Complement drivers (SQL: %s)", err, sql)
			}
		})
	}
}

// TestEmitChosenTraces_RejectsIncompleteNodes pins that a ChosenTraces
// missing its trace-id or timestamp column, or with no positive TraceLimit,
// is rejected rather than rendered as a choice of no column or of no trace.
func TestEmitChosenTraces_RejectsIncompleteNodes(t *testing.T) {
	t.Parallel()
	valid := func() *chplan.ChosenTraces {
		return &chplan.ChosenTraces{
			Rank:            searchTraceLimitRowSource("TraceId", "Timestamp", "rank"),
			TraceLimit:      7,
			TraceIDColumn:   "TraceId",
			TimestampColumn: "Timestamp",
		}
	}
	if sql, _, err := Emit(context.Background(), valid()); err != nil {
		t.Fatalf("Emit valid ChosenTraces: %v (SQL: %s)", err, sql)
	}
	for _, tc := range []struct {
		name   string
		damage func(*chplan.ChosenTraces)
	}{
		{"no trace id column", func(n *chplan.ChosenTraces) { n.TraceIDColumn = "" }},
		{"no timestamp column", func(n *chplan.ChosenTraces) { n.TimestampColumn = "" }},
		{"zero trace limit", func(n *chplan.ChosenTraces) { n.TraceLimit = 0 }},
		{"negative trace limit", func(n *chplan.ChosenTraces) { n.TraceLimit = -1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := valid()
			tc.damage(n)
			if sql, _, err := Emit(context.Background(), n); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("Emit err = %v, want ErrUnsupported (SQL: %s)", err, sql)
			}
		})
	}
}

// TestEmitSearchTraceLimit_LargeComplementRendersInOnePass pins that a
// complement past the shared-subplan floor (minSharedSubplanHoistBytes) is
// written, and read, once: into the scalar of its ranked traces, whose
// unrolled ids the overlap test and the final choice both read. The
// statement renders in one pass, never hoisted to the outermost statement
// and wrapped.
func TestEmitSearchTraceLimit_LargeComplementRendersInOnePass(t *testing.T) {
	t.Parallel()
	const names = 1_000
	source := func(window string) chplan.Node {
		var pred chplan.Expr = &chplan.Binary{Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "ServiceName"}, Right: &chplan.LitString{V: window}}
		for i := range names {
			pred = &chplan.Binary{Op: chplan.OpOr, Left: pred, Right: &chplan.Binary{
				Op: chplan.OpEq, Left: &chplan.ColumnRef{Name: "SpanName"}, Right: &chplan.LitString{V: "op" + strconv.Itoa(i)},
			}}
		}
		return &chplan.Filter{
			Input: &chplan.Scan{
				Table:   "otel_traces",
				Columns: []string{"TraceId", "Timestamp", "SpanName", "ServiceName"},
				Roles:   []chplan.Column{{Name: "TraceId", Role: chplan.RoleTraceID}, {Name: "Timestamp", Role: chplan.RoleTimestamp}},
			},
			Predicate: pred,
		}
	}
	n := &chplan.SearchTraceLimit{
		Input:      source("drain"),
		Rank:       source("rank"),
		Complement: source("complement"),
		TraceLimit: 7,
		Overlap:    searchTraceLimitOverlap,
	}
	sql, _, err := Emit(context.Background(), n)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	// The search's filter is written three times: the drain's, the rank's
	// and the complement's.
	if got := strings.Count(sql, "`SpanName` = ?"); got != 3*names {
		t.Fatalf("%d of the filter's comparisons, want %d: the complement written once (SQL bytes %d)", got, 3*names, len(sql))
	}
	if got := strings.Count(sql, "AS "+candidatesAlias); got != 1 {
		t.Fatalf("%d candidate scalars, want 1", got)
	}
	if got := strings.Count(sql, "FROM "+candidateIDsAlias); got != 2 {
		t.Fatalf("%d readings of the candidate ids, want 2", got)
	}
	// Three renderings of a source (the drain, the rank and the gated
	// complement), each past the floor.
	if len(sql) < 3*minSharedSubplanHoistBytes {
		t.Fatalf("statement of %d bytes: the complement does not reach the hoisting floor", len(sql))
	}
	if strings.HasPrefix(sql, "SELECT * FROM (") || strings.Contains(sql, sharedSubplanCTEPrefix) {
		t.Fatalf("statement was re-rendered by the shared-subplan pass: %.200s", sql)
	}
}

// TestEmitChosenTraces_RestChoosesTheFreePlaces pins the choice of the places
// a ranking left free (chplan.ChosenTraces.Rest): with Chosen ids and no Rank,
// the statement binds the ids as the scalar the complement's condition reads,
// reads the complement once, and selects the complement's overlapping traces
// outside the ids, as many as the ids leave free, without the ids.
func TestEmitChosenTraces_RestChoosesTheFreePlaces(t *testing.T) {
	t.Parallel()
	choice := &chplan.ChosenTraces{
		Rank:            searchTraceLimitRowSource("TraceId", "Timestamp", "rank"),
		Complement:      searchTraceLimitRowSource("TraceId", "Timestamp", "complement"),
		TraceLimit:      7,
		Overlap:         searchTraceLimitOverlap,
		TraceIDColumn:   "TraceId",
		TimestampColumn: "Timestamp",
	}
	if rest := choice.Rest([]string{"a", "b", "c", "d", "e", "f", "g"}); rest != nil {
		t.Fatalf("Rest of a choice whose ranking filled every place = %+v, want nil", rest)
	}
	rest := choice.Rest([]string{"a", "b"})
	sql, args, err := Emit(context.Background(), rest)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	for _, want := range []string{
		"AS " + chosenFirstAlias,
		"CAST([?, ?], ?)",
		candidateIDsAlias + " AS (",
		"NOT has(" + chosenFirstAlias + ", `TraceId`)",
		"arrayJoin(arraySlice(",
		"7 - length(" + chosenFirstAlias + ")",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("SQL missing %q: %s", want, sql)
		}
	}
	if strings.Contains(sql, "arrayConcat") {
		t.Errorf("Rest selects the chosen ids again: %s", sql)
	}
	if got := strings.Count(sql, "FROM "+candidateIDsAlias); got != 2 {
		t.Errorf("%d readings of the candidate ids, want 2: %s", got, sql)
	}
	if slices.Contains(args, "rank") || !slices.Contains(args, "complement") || !slices.Contains(args, "a") || !slices.Contains(args, "b") {
		t.Errorf("args = %v, want the complement's predicate and the chosen ids, no ranking", args)
	}
	for _, tc := range []struct {
		name string
		node *chplan.ChosenTraces
	}{
		{"rank and chosen ids", &chplan.ChosenTraces{Rank: choice.Rank, Complement: choice.Complement, Chosen: []string{"a"}, TraceLimit: 7, TraceIDColumn: "TraceId", TimestampColumn: "Timestamp"}},
		{"neither rank nor complement", &chplan.ChosenTraces{Chosen: []string{"a"}, TraceLimit: 7, TraceIDColumn: "TraceId", TimestampColumn: "Timestamp"}},
	} {
		if sql, _, err := Emit(context.Background(), tc.node); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: Emit err = %v, want ErrUnsupported (SQL: %s)", tc.name, err, sql)
		}
	}
}
