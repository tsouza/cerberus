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
// Rank. With one, the Rank's traces are bound once as a scalar and the
// Complement's overlapping traces fill the places they leave:
//
//	WITH (SELECT groupArray(tid) FROM (<top-N of Rank>)) AS _cerberus_chosen_first
//	SELECT arrayJoin(arrayConcat(_cerberus_chosen_first, arraySlice(
//	  (SELECT groupArray(tid) FROM (
//	     SELECT tid FROM (<Complement>)
//	     WHERE length(_cerberus_chosen_first) < N
//	       AND NOT has(_cerberus_chosen_first, tid)
//	       AND tid IN (<Overlap of Complement's traces>)
//	     GROUP BY tid ORDER BY min(ts) DESC, tid ASC LIMIT N)),
//	  1, N - length(_cerberus_chosen_first)))) AS tid
//
// ClickHouse substitutes the scalar before it plans the complement, so when
// Rank fills every place the complement's condition is the constant false and
// the server reads neither the Complement nor the spans its overlap test
// reads: the complement costs nothing unless the window leaves places free.
func (e *emitter) chosenTracesQuery(n *chplan.ChosenTraces) (*QueryBuilder, error) {
	const owner = "ChosenTraces"
	traceID, timestamp := n.TraceIDColumn, n.TimestampColumn
	if traceID == "" || timestamp == "" {
		return nil, fmt.Errorf("%w: %s without a trace id or timestamp column", ErrUnsupported, owner)
	}
	if n.TraceLimit <= 0 {
		return nil, fmt.Errorf("%w: %s with non-positive TraceLimit=%d", ErrUnsupported, owner, n.TraceLimit)
	}
	rank, err := e.subqueryFrag(n.Rank)
	if err != nil {
		return nil, err
	}
	first := topNTraces(rank, n.TraceLimit, traceID, timestamp)
	if n.Complement == nil {
		return first, nil
	}
	// Every leaf of the complement reads nothing when Rank fills every
	// place: a join's right side and a recursive closure are evaluated
	// whatever condition discards their rows afterwards.
	gated := chplan.PushLeafPredicate(chplan.CloneNode(n.Complement), &chplan.Binary{
		Op:    chplan.OpLt,
		Left:  &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{&chplan.ColumnRef{Name: chosenFirstAlias}}},
		Right: &chplan.LitInt{V: n.TraceLimit},
	})
	complement, err := e.subqueryFrag(gated)
	if err != nil {
		return nil, err
	}
	overlapping, err := e.subqueryFrag(n.Overlap.Of(gated, traceID).Subquery)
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
	chosen := Call("arrayConcat", firstIDs, Call("arraySlice", restIDs,
		InlineLit(arraySliceFirstIndex), Sub(limit, Call("length", firstIDs))))
	return NewQuery().
		WithScalar(chosenFirstAlias, NewQuery().Select(Call("groupArray", Col(traceID))).From(first.Frag())).
		SelectAs(Call("arrayJoin", chosen), traceID), nil
}
