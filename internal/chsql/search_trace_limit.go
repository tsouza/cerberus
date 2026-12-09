package chsql

import (
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
)

// emitSearchTraceLimit renders a chplan.SearchTraceLimit: the input row
// source restricted to the N newest traces, so /api/search drains only those
// traces' spans instead of every matching row.
//
// Rendered shape:
//
//	SELECT s.* FROM (<input>) AS s
//	WHERE `<trace-id role>` GLOBAL IN (
//	  SELECT `<trace-id role>` FROM (<input>)
//	  GROUP BY `<trace-id role>`
//	  ORDER BY min(`<timestamp role>`) DESC, `<trace-id role>` ASC
//	  LIMIT <TraceLimit>)
//
// The physical driver names come from the input's closed row schema. Each role
// must identify exactly one named column, and a physical name cannot also
// identify an output with another role. The outer SELECT s.* deliberately
// preserves the child's complete row shape; the drivers are inputs only.
//
// The top-N subquery ranks each trace by its start time (min span Timestamp),
// newest first, with a TraceId-ascending tie-break — the same order
// toTraceSummaries records as StartTimeUnixNano and sortSummariesStartDesc
// applies — so the SQL-selected set is exactly the set TruncateSummaries
// keeps. The input is rendered on both arms: the request's time window and
// matchers ride inside it, so the inner GROUP BY is bounded to the window
// (never the whole table) and the outer drain returns only matching spans,
// keeping the per-spanset Matched total correct.
//
// GLOBAL IN, not IN (cerberus issue #3128, real multi-data-shard evidence):
// once `otel_traces` is a `Distributed` wrapper (epic #3074), both arms
// read it through a DERIVED table — `(<input>)` — and ClickHouse's
// `distributed_product_mode=global` rewrite (pinned by internal/chclient)
// does not reach an IN whose subquery reads the Distributed table that way;
// it only rewrites a subquery whose FROM is the Distributed table directly.
// Left as a plain IN, every shard the outer drain fans out to re-executed
// the ranking subquery as a distributed query of its own: one dispatch
// produced DataShardCount²-1 per-shard Select statements, up to
// DataShardCount²/2 of them concurrent — 3 children at N=2 and 15 at N=4
// (internal peaks 6-10 against a 4-wide shard set) in e2e runs 34055887965
// / 34055025272 — which no per-dispatch admission weight could bound. An
// explicit GLOBAL is honoured regardless of nesting: the initiator runs the
// ranking subquery once (DataShardCount children), then broadcasts the
// at-most-TraceLimit trace ids as a temporary table with the outer drain
// (DataShardCount more), two sequential phases of DataShardCount each. On a
// single-node deployment GLOBAL IN behaves exactly as IN. The broadcast
// payload is the LIMIT-bounded id set, never the scan. The GLOBAL is not
// spelled here: InSubquery writes it for every subquery that renders a
// physical table scan (its own doc), the rule this shape was the first
// proven instance of and every other self-referencing emitter shares.
//
// With a Rank set, the inner ranking reads Rank instead of Input: the request
// window chooses the traces, and the outer drain returns each chosen trace's
// matching spans over Input's wider window.
//
// When the input is a Filter directly above a Scan whose rendering carries a
// PREWHERE, the drain is that Filter(Scan) statement itself, with the
// chosen-traces test appended to its PREWHERE after the input's own PREWHERE
// conjuncts (prewhereScan):
//
//	SELECT <columns> FROM <table>
//	PREWHERE <input PREWHERE> AND `<trace-id role>` GLOBAL IN (<top-N>)
//	WHERE <input WHERE>
//
// Under SchemaStrategies.SearchDrainScalarTraces (chopt's
// search_drain_scalar_traces) that statement binds the chosen traces once as
// a scalar and tests the scalar instead of the ranking (scalarTracesDrain):
//
//	WITH (SELECT groupArray(`<trace-id role>`) FROM (<top-N>)) AS _cerberus_search_traces
//	SELECT <columns> FROM <table>
//	PREWHERE <input PREWHERE>
//	  AND `<trace-id role>` IN (SELECT arrayJoin(_cerberus_search_traces))
//	  AND indexHint(has(_cerberus_search_traces, `<trace-id role>`))
//	WHERE <input WHERE>
//
// Without a Rank, under SchemaStrategies.SearchDrainTraceBounds (chopt's
// search_drain_trace_bounds, which takes precedence), the scalar also carries
// the earliest and latest timestamp of the chosen traces' rows, and the
// PREWHERE keeps only the rows between them before it tests the trace id
// (traceBoundsDrain):
//
//	WITH (SELECT (groupArray(`<trace-id role>`), min(start), max(end)) FROM (<top-N with each trace's first and last timestamp>)) AS _cerberus_search_traces
//	SELECT <columns> FROM <table>
//	PREWHERE <input PREWHERE> AND `<timestamp role>` >= _cerberus_search_traces.2
//	  AND `<timestamp role>` <= _cerberus_search_traces.3
//	  AND `<trace-id role>` IN (SELECT arrayJoin(_cerberus_search_traces.1))
//	  AND indexHint(has(_cerberus_search_traces.1, `<trace-id role>`))
//	WHERE <input WHERE>
//
// Both test a row's trace id with scalarTraceMembership: a set the server
// builds once from the scalar's ids and looks each row up in, and has() over
// the same ids inside indexHint, which the server reads for skipping granules
// by the trace id skip index and never evaluates per row. has() evaluated per
// row scans every chosen id for every row the span filter keeps, a cost that
// grows with the limit; the set's lookup does not. The set reads the ids from
// the scalar rather than from the ranking, so the ranking runs once.
//
// Without a Rank the ranking reads the drain's own input, so every row the
// drain returns is a row of a chosen trace the ranking read, between that
// trace's first and last timestamp: the bounds drop no row the membership
// test keeps. With a Rank the drain reads a wider window than the ranking,
// and a chosen trace can have rows outside its first and last one in the
// ranking's, so no bound applies.
//
// Without a Rank the input is emitted twice (drain + inner ranking) by
// design. The window predicate keeps each scan cheap, and a `WITH src AS
// (...)` CTE would not remove the second scan: ClickHouse inlines a CTE at
// every reference rather than materialising it, so there is nothing to lift.
func (e *emitter) emitSearchTraceLimit(n *chplan.SearchTraceLimit) error {
	const owner = "SearchTraceLimit"
	inputSchema, err := closedChildSchema(owner, n.Input)
	if err != nil {
		return err
	}
	traceID, err := roleColumnName(owner, inputSchema, chplan.RoleTraceID)
	if err != nil {
		return err
	}
	timestamp, err := roleColumnName(owner, inputSchema, chplan.RoleTimestamp)
	if err != nil {
		return err
	}
	if n.TraceLimit <= 0 {
		// The lowering gates node construction on `limit > 0`
		// (internal/traceql/search_limit.go::stampSearchTraceLimit), so the
		// only path here is a programmer error in a lowering or rewrite.
		// Reject it: emitting the input unchanged would silently drop the
		// top-N restriction and drain every matching trace in the window.
		return fmt.Errorf("%w: SearchTraceLimit with non-positive TraceLimit=%d", ErrUnsupported, n.TraceLimit)
	}

	if err := sameRankDrivers(owner, n, traceID, timestamp); err != nil {
		return err
	}
	if n.Complement != nil && n.Rank == nil {
		return fmt.Errorf("%w: %s with a Complement and no Rank", ErrUnsupported, owner)
	}
	traces, err := e.chosenTracesQuery(n.Choice(traceID, timestamp))
	if err != nil {
		return err
	}

	drain, ok, err := prewhereScan(n.Input, e.strategies)
	if err != nil {
		return err
	}
	if ok && n.Rank == nil && e.strategies.SearchDrainTraceBounds {
		innerSub, err := e.subqueryFrag(n.Input)
		if err != nil {
			return err
		}
		return e.emitSelect(traceBoundsDrain(drain, n.TraceLimit, innerSub, traceID, timestamp))
	}
	if ok && e.strategies.SearchDrainScalarTraces {
		return e.emitSelect(scalarTracesDrain(drain, traces, traceID))
	}
	chosen := InSubquery(Col(traceID), traces.Frag())
	if ok {
		return e.emitSelect(drain.Prewhere(chosen))
	}

	outerSub, err := e.subqueryFrag(n.Input)
	if err != nil {
		return err
	}
	sb := NewQuery().
		Select(verbatim("s.*")).
		From(aliasedFrag(outerSub, "s")).
		Where(chosen)
	return e.emitSelect(sb)
}

// topNTraces is the ranking subquery: the TraceLimit traces of rank whose
// first row is newest, a tie broken by ascending trace id, selecting each
// trace's id and then extra.
func topNTraces(rank Frag, limit int64, traceID, timestamp string, extra ...Frag) *QueryBuilder {
	return NewQuery().
		Select(append([]Frag{Col(traceID)}, extra...)...).
		From(rank).
		GroupBy(Col(traceID)).
		OrderBy(Call("min", Col(timestamp)), true).
		OrderBy(Col(traceID), false).
		Limit(limit)
}

// searchTracesAlias names the scalar a scalarTracesDrain or traceBoundsDrain
// binds the chosen traces to.
const searchTracesAlias = "_cerberus_search_traces"

// The aliases a traceBoundsDrain's ranking gives each chosen trace's first and
// last timestamp.
const (
	searchTraceStartAlias = "_cerberus_search_trace_start"
	searchTraceEndAlias   = "_cerberus_search_trace_end"
)

// The 1-based positions of the chosen trace ids and of their rows' earliest
// and latest timestamp in a traceBoundsDrain's scalar tuple.
const (
	searchTracesIDsField   = 1
	searchTracesStartField = 2
	searchTracesEndField   = 3
)

// scalarTracesDrain renders the drain of a SearchTraceLimit whose input is
// the Filter(Scan) statement drain (prewhereScan) under
// SchemaStrategies.SearchDrainScalarTraces: drain with the traces the
// statement traces selects (chosenTracesQuery) bound once as the scalar
// searchTracesAlias and tested with scalarTraceMembership in its PREWHERE.
func scalarTracesDrain(drain, traces *QueryBuilder, traceID string) *QueryBuilder {
	chosen := NewQuery().
		Select(Call("groupArray", Col(traceID))).
		From(traces.Frag())
	return drain.
		WithScalar(searchTracesAlias, chosen).
		Prewhere(scalarTraceMembership(BareIdent(searchTracesAlias), traceID)...)
}

// scalarTraceMembership is a scalar drain's test that a row's trace is a
// chosen one, given the scalar's array of chosen trace ids: the trace id IN a
// set built from that array, then indexHint(has(ids, trace id)). The set is
// the row test, a hash lookup per row. indexHint hands has() to the index
// analysis alone, which skips the granules the trace id skip index rules out
// for the constant ids; evaluated per row, has() would scan every id for every
// row.
func scalarTraceMembership(ids Frag, traceID string) []Frag {
	return []Frag{
		InSubquery(Col(traceID), NewQuery().Select(Call("arrayJoin", ids)).Frag()),
		Call("indexHint", Call("has", ids, Col(traceID))),
	}
}

// traceBoundsDrain renders the drain of a SearchTraceLimit with no Rank whose
// input is the Filter(Scan) statement drain (prewhereScan) under
// SchemaStrategies.SearchDrainTraceBounds: drain with the limit traces rank
// chooses and the earliest and latest timestamp of their rows bound once as
// the scalar tuple searchTracesAlias, and its PREWHERE keeping the rows
// between those timestamps whose trace is a chosen one (scalarTraceMembership).
func traceBoundsDrain(drain *QueryBuilder, limit int64, rank Frag, traceID, timestamp string) *QueryBuilder {
	ranked := topNTraces(rank, limit, traceID, timestamp,
		As(Call("min", Col(timestamp)), searchTraceStartAlias),
		As(Call("max", Col(timestamp)), searchTraceEndAlias))
	chosen := NewQuery().
		Select(Tuple(Call("groupArray", Col(traceID)), Call("min", Col(searchTraceStartAlias)), Call("max", Col(searchTraceEndAlias)))).
		From(ranked.Frag())
	scalar := BareIdent(searchTracesAlias)
	return drain.
		WithScalar(searchTracesAlias, chosen).
		Prewhere(
			Gte(Col(timestamp), TupleIndex(scalar, searchTracesStartField)),
			Lte(Col(timestamp), TupleIndex(scalar, searchTracesEndField)),
		).
		Prewhere(scalarTraceMembership(TupleIndex(scalar, searchTracesIDsField), traceID)...)
}

// prewhereScan renders a SearchTraceLimit's input as the drain's own
// statement when it is a Filter directly above a Scan that the emitter
// splits into PREWHERE and WHERE itself: the Filter(Scan) statement, to which
// the caller appends the chosen-traces test after the input's own PREWHERE
// conjuncts. ClickHouse then reads the trace-id column only for the rows
// those conjuncts keep, and the rest of the row only for the chosen traces'
// rows. ok is false for any other input, and for a Filter(Scan) rendered
// without a PREWHERE (the server places it, or no conjunct qualifies): the
// drain then filters the input's rows from outside.
func prewhereScan(input chplan.Node, strategies SchemaStrategies) (sb *QueryBuilder, ok bool, err error) {
	f, isFilter := input.(*chplan.Filter)
	if !isFilter {
		return nil, false, nil
	}
	scan, isScan := f.Input.(*chplan.Scan)
	if !isScan {
		return nil, false, nil
	}
	sb, err = filterScanQuery(f, scan, strategies)
	if err != nil {
		return nil, false, err
	}
	if len(sb.prewhere) == 0 {
		return nil, false, nil
	}
	return sb, true, nil
}

// sameRankDrivers checks that a SearchTraceLimit's Rank and Complement, when
// set, name their trace-id and timestamp drivers as Input does: the ranking
// subqueries select and order by Input's driver names.
func sameRankDrivers(owner string, n *chplan.SearchTraceLimit, traceID, timestamp string) error {
	for _, ranked := range []struct {
		name string
		node chplan.Node
	}{{"Rank", n.Rank}, {"Complement", n.Complement}} {
		if ranked.node == nil {
			continue
		}
		schema, err := closedChildSchema(owner, ranked.node)
		if err != nil {
			return err
		}
		rankTraceID, err := roleColumnName(owner, schema, chplan.RoleTraceID)
		if err != nil {
			return err
		}
		rankTimestamp, err := roleColumnName(owner, schema, chplan.RoleTimestamp)
		if err != nil {
			return err
		}
		if rankTraceID != traceID || rankTimestamp != timestamp {
			return fmt.Errorf("%w: %s %s drivers (%s, %s) differ from Input's (%s, %s)",
				ErrUnsupported, owner, ranked.name, rankTraceID, rankTimestamp, traceID, timestamp)
		}
	}
	return nil
}
