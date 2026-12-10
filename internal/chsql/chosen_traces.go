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

// complementAlias names the relation a complemented ChosenTraces declares its
// Complement as, read by its complement and its overlap test.
const complementAlias = "_cerberus_complement"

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
// no Rank — are bound once as a scalar, the Complement is declared once, and
// its overlapping traces fill the places the first leave:
//
//	WITH (SELECT groupArray(tid) FROM (<top-N of Rank>)) AS _cerberus_chosen_first,
//	     _cerberus_complement AS (<Complement>)
//	SELECT arrayJoin(arrayConcat(_cerberus_chosen_first, arraySlice(
//	  (SELECT groupArray(tid) FROM (
//	     SELECT tid FROM (SELECT * FROM _cerberus_complement)
//	     WHERE length(_cerberus_chosen_first) < N
//	       AND NOT has(_cerberus_chosen_first, tid)
//	       AND tid IN (<Overlap of the traces of SELECT * FROM _cerberus_complement>)
//	     GROUP BY tid ORDER BY min(ts) DESC, tid ASC LIMIT N)),
//	  1, N - length(_cerberus_chosen_first)))) AS tid
//
// With Chosen, the scalar is the literal array of its ids and the statement
// selects the complement's traces alone, not concatenated to them.
//
// ClickHouse substitutes the scalar before it plans the complement, so when
// Rank fills every place the complement's condition is the constant false and
// the server reads neither the Complement nor the spans its overlap test
// reads: the complement costs nothing unless the window leaves places free.
// The declaration keeps the statement's text to one copy of the Complement,
// which ClickHouse inlines at both of its readings.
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
	gated := n.Complement
	if n.Rank != nil && !readsRecursively(n.Complement) {
		// Every leaf of a complement with no recursive scan reads nothing
		// when Rank fills every place: a join's right side is evaluated
		// whatever condition discards its rows afterwards. A recursive
		// closure or numbering walk would test the scalar in every step
		// instead, which costs far more than the condition saves, so its
		// complement is gated by the condition alone.
		gated = chplan.PushLeafPredicate(chplan.CloneNode(n.Complement), &chplan.Binary{
			Op:    chplan.OpLt,
			Left:  &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{&chplan.ColumnRef{Name: chosenFirstAlias}}},
			Right: &chplan.LitInt{V: n.TraceLimit},
		})
	}
	// The complement is declared on this statement, beside the scalar it
	// reads, and its two readings below render as references to it. Its
	// rendering is outside the shared-subplan pass (emit_shared_subplan.go):
	// a declaration on the outermost statement could not see that scalar.
	declared := e.sub()
	declared.shared = nil
	sql, args, scans, err := declared.renderNode(gated)
	if err != nil {
		return nil, err
	}
	refs := e.sub()
	refs.shared = nil
	refs.localRefs = map[chplan.Node]sharedSubplanRef{gated: {name: complementAlias, physicalScans: scans}}
	complement, err := refs.subqueryFrag(gated)
	if err != nil {
		return nil, err
	}
	overlapping, err := refs.subqueryFrag(n.Overlap.Of(gated, traceID).Subquery)
	if err != nil {
		return nil, err
	}
	firstIDs := BareIdent(chosenFirstAlias)
	limit := InlineLit(n.TraceLimit)
	rest := topNTraces(complement, n.TraceLimit, traceID, timestamp).Where(
		Lt(Call("length", firstIDs), limit),
		Not(Call("has", firstIDs, Col(traceID))),
		InSubquery(Col(traceID), overlapping),
	)
	restIDs := Subquery(NewQuery().Select(Call("groupArray", Col(traceID))).From(rest.Frag()))
	chosen := Call("arraySlice", restIDs, InlineLit(arraySliceFirstIndex), Sub(limit, Call("length", firstIDs)))
	if n.Rank != nil {
		chosen = Call("arrayConcat", firstIDs, chosen)
	}
	// The declaration executes nothing by itself: each reference carries
	// the body's scans.
	return NewQuery().
		WithScalar(chosenFirstAlias, firstQuery).
		With(complementAlias, Subquery(PreRenderedSQL{SQL: sql, Args: args})).
		SelectAs(Call("arrayJoin", chosen), traceID), nil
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
