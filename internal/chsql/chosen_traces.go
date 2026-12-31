package chsql

import (
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
)

// chosenFirstAlias names the scalar a complemented ChosenTraces binds the
// traces it chooses from its Rank to.
const chosenFirstAlias = "_cerberus_chosen_first"

// arraySliceFirstIndex is the 1-based index arraySlice starts a slice from
// at the first element.
const arraySliceFirstIndex = 1

// candidatesAlias names the scalar a complemented ChosenTraces binds its
// Complement's traces outside the first chosen to, newest first.
const candidatesAlias = "_cerberus_candidates"

// candidateIDsAlias names the relation of the candidates' trace ids, one per
// row in their order, that the overlap test and the final choice read.
const candidateIDsAlias = "_cerberus_candidate_ids"

// chosenIDsType is the type a ChosenTraces' literal Chosen ids are cast to,
// so an empty list compares with the trace id column.
const chosenIDsType = "Array(String)"

// emitChosenTraces renders a chplan.ChosenTraces (chosenTracesQuery).
func (e *emitter) emitChosenTraces(n *chplan.ChosenTraces) error {
	q, err := e.chosenTracesQuery(n)
	if err != nil {
		return err
	}
	return e.emitSelect(q)
}

// chosenTracesQuery is the statement selecting the trace ids n chooses, one
// per row. Without a Complement it is the ranking subquery topNTraces over
// Rank. With one, the traces chosen first — Rank's, or Chosen when there is
// no Rank — are bound once as a scalar, the Complement's traces outside them
// are bound once as a second, ranked, and the ones whose extent overlaps W
// fill the places the first leave:
//
//	WITH (SELECT groupArray(tid) FROM (<top-N of Rank>)) AS _cerberus_chosen_first,
//	     (SELECT groupArray(tid) FROM (
//	        SELECT tid FROM (<Complement>)
//	        WHERE length(_cerberus_chosen_first) < N
//	          AND NOT has(_cerberus_chosen_first, tid)
//	        GROUP BY tid ORDER BY min(ts) DESC, tid ASC)) AS _cerberus_candidates,
//	     _cerberus_candidate_ids AS (SELECT arrayJoin(_cerberus_candidates) AS tid)
//	SELECT arrayJoin(arrayConcat(_cerberus_chosen_first, arraySlice(
//	  (SELECT groupArray(tid) FROM _cerberus_candidate_ids
//	   WHERE tid IN (<Overlap of the traces of _cerberus_candidate_ids>)),
//	  1, N - length(_cerberus_chosen_first)))) AS tid
//
// With Chosen, the first scalar is the literal array of its ids and the
// statement selects the complement's traces alone, not concatenated to them.
//
// ClickHouse substitutes the first scalar before it plans the rest, so when
// Rank fills every place the complement's condition is the constant false and
// the server reads neither the Complement nor the spans its overlap test
// reads: the complement costs nothing unless the window leaves places free.
// The Complement is read once, into its scalar, however many of its traces
// the overlap test then reads the extents of.
//
// ClickHouse evaluates a scalar holding a recursive CTE again at every
// reference, so a Complement that walks traces carries Overlapping
// instead, and its candidates take the test where they are read, the one
// place that refers to the Complement:
//
//	SELECT arrayJoin(arrayConcat(_cerberus_chosen_first, arraySlice(
//	  (SELECT groupArray(tid) FROM (
//	     SELECT tid FROM (<Complement>)
//	     WHERE <gate> AND NOT has(_cerberus_chosen_first, tid) AND tid IN (<Overlapping>)
//	     GROUP BY tid ORDER BY min(ts) DESC, tid ASC LIMIT N)),
//	  1, N - length(_cerberus_chosen_first)))) AS tid
func (e *emitter) chosenTracesQuery(n *chplan.ChosenTraces) (*QueryBuilder, error) {
	const owner = "ChosenTraces"
	traceID, timestamp := n.TraceIDColumn, n.TimestampColumn
	if traceID == "" || timestamp == "" {
		return nil, fmt.Errorf("%w: %s without a trace id or timestamp column", ErrUnsupported, owner)
	}
	if n.TraceLimit <= 0 {
		// The lowering builds a choice only under a positive limit
		// (internal/traceql/search_limit.go::stampSearchTraceLimit), so the
		// only path here is a programmer error in a lowering or rewrite.
		// Reject it: a SearchTraceLimit emitted without its choice would
		// drain every matching trace in the window.
		return nil, fmt.Errorf("%w: %s with non-positive TraceLimit=%d", ErrUnsupported, owner, n.TraceLimit)
	}
	switch {
	case n.Rank != nil && len(n.Chosen) > 0:
		return nil, fmt.Errorf("%w: %s with both a Rank and Chosen ids", ErrUnsupported, owner)
	case n.Rank == nil && n.Complement == nil:
		return nil, fmt.Errorf("%w: %s with neither a Rank nor a Complement", ErrUnsupported, owner)
	}
	var firstQuery *QueryBuilder
	if n.Rank != nil {
		rank, err := e.subqueryFrag(n.Rank)
		if err != nil {
			return nil, err
		}
		first := topNTraces(rank, n.TraceLimit, traceID, timestamp)
		if n.Complement == nil {
			return first, nil
		}
		firstQuery = NewQuery().Select(Call("groupArray", Col(traceID))).From(first.Frag())
	} else {
		ids := make([]Frag, len(n.Chosen))
		for i, id := range n.Chosen {
			ids[i] = Lit(id)
		}
		firstQuery = NewQuery().Select(Call("CAST", Array(ids...), Lit(chosenIDsType)))
	}
	gate := &chplan.Binary{
		Op:    chplan.OpLt,
		Left:  &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{&chplan.ColumnRef{Name: chosenFirstAlias}}},
		Right: &chplan.LitInt{V: n.TraceLimit},
	}
	gated := n.Complement
	if n.Rank != nil && !readsRecursively(n.Complement) {
		// Every leaf of a complement with no recursive scan reads nothing
		// when Rank fills every place: a join's right side is evaluated
		// whatever condition discards its rows afterwards. A recursive
		// closure or numbering walk would test the scalar in every step
		// instead, which costs far more than the condition saves, so its
		// complement is gated by the condition alone.
		gated = chplan.PushLeafPredicate(chplan.CloneNode(n.Complement), gate)
	}
	complement, err := e.subqueryFrag(gated)
	if err != nil {
		return nil, err
	}
	firstIDs := BareIdent(chosenFirstAlias)
	limit := InlineLit(n.TraceLimit)
	candidates := NewQuery().
		Select(Col(traceID)).
		From(complement).
		Where(Lt(Call("length", firstIDs), limit), Not(Call("has", firstIDs, Col(traceID)))).
		GroupBy(Col(traceID)).
		OrderBy(Call("min", Col(timestamp)), true).
		OrderBy(Col(traceID), false)
	fillFree := func(restIDs Frag) Frag {
		chosen := Call("arraySlice", restIDs, InlineLit(arraySliceFirstIndex), Sub(limit, Call("length", firstIDs)))
		if n.Rank != nil {
			chosen = Call("arrayConcat", firstIDs, chosen)
		}
		return Call("arrayJoin", chosen)
	}
	if n.Overlapping != nil {
		candidates.Where(e.strategyExprFrag(n.Overlapping)).Limit(n.TraceLimit)
		restIDs := Subquery(NewQuery().Select(Call("groupArray", Col(traceID))).From(candidates.Frag()))
		return NewQuery().
			WithScalar(chosenFirstAlias, firstQuery).
			SelectAs(fillFree(restIDs), traceID), nil
	}
	// The overlap test reads the extents of the candidates' traces, named by
	// the relation that unrolls their scalar; a stand-in node renders as a
	// reference to it (localRefs).
	candidateIDs := &chplan.Scan{
		Table:   candidateIDsAlias,
		Columns: []string{traceID},
		Roles:   []chplan.Column{{Name: traceID, Role: chplan.RoleTraceID}},
	}
	refs := e.sub()
	refs.localRefs = map[chplan.Node]sharedSubplanRef{candidateIDs: {name: candidateIDsAlias}}
	var alsoRead []chplan.Expr
	if n.Rank != nil {
		// The extents read too reads nothing when Rank fills every place.
		alsoRead = append(alsoRead, gate)
	}
	overlapping, err := refs.subqueryFrag(n.Overlap.Of(candidateIDs, traceID, alsoRead...).Subquery)
	if err != nil {
		return nil, err
	}
	restIDs := Subquery(NewQuery().
		Select(Call("groupArray", Col(traceID))).
		From(BareIdent(candidateIDsAlias)).
		Where(InSubquery(Col(traceID), overlapping)))
	return NewQuery().
		WithScalar(chosenFirstAlias, firstQuery).
		WithScalar(candidatesAlias, NewQuery().Select(Call("groupArray", Col(traceID))).From(candidates.Frag())).
		With(candidateIDsAlias, Subquery(NewQuery().SelectAs(Call("arrayJoin", BareIdent(candidatesAlias)), traceID))).
		SelectAs(fillFree(restIDs), traceID), nil
}

// readsRecursively reports whether n, or a subquery behind one of its
// expressions, reads the spans table through a recursive closure or a
// nested-set numbering walk.
func readsRecursively(n chplan.Node) bool {
	found := false
	chplan.WalkDeep(n, func(x chplan.Node) bool {
		switch x.(type) {
		case *chplan.StructuralJoin, *chplan.NestedSetAnnotate:
			found = true
		}
		return !found
	})
	return found
}
