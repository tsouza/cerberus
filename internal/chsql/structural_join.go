package chsql

import (
	"fmt"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// parentlessFrag is `<col> IN (<schema.ParentlessSpanIDs>)`: the test for a
// span that is the ROOT of its trace. Reference Tempo's rootness test is
// `Span.IsRoot()` — `len(ParentSpanID) == 0`
// (tempodb/encoding/vparquet4/schema.go) — over a parent it stores empty
// for both spellings schema.ParentlessSpanIDs lists, and its nested-set
// numbering walk starts from exactly those spans, leaving everything it
// cannot reach at 0/0/0, which every structural operator reads as "missing
// data, never a match".
//
// Any other value NAMES a parent span, whether or not a row carrying
// that SpanId is in the data: an absent parent row makes a span an
// orphan, never a root.
func parentlessFrag(col Frag) Frag {
	return In(col, parentlessLits()...)
}

// parentedFrag is parentlessFrag's negation: col names a parent span, one
// of no schema.ParentlessSpanIDs.
func parentedFrag(col Frag) Frag {
	return NotIn(col, parentlessLits()...)
}

// parentlessLits is schema.ParentlessSpanIDs as string literals.
func parentlessLits() []Frag {
	ids := schema.ParentlessSpanIDs()
	lits := make([]Frag, len(ids))
	for i, id := range ids {
		lits[i] = InlineLit(id)
	}
	return lits
}

// defaultStructuralRecursionDepth caps the WITH RECURSIVE closure walk
// for `>>` / `<<` (and their negated / union variants) when the plan
// leaves StructuralJoin.MaxDepth unset (== 0, "unbounded"). It exists
// to defend against trace data with a span-id cycle — a span whose
// ParentSpanId chain loops back on itself (clock skew, instrumentation
// bug, OTLP span-id reuse). Without a bound such a trace drives CH's
// recursive-CTE evaluator past `max_recursive_cte_evaluation_depth`
// (default 1000) and FAILS the whole query with error 306
// (TOO_DEEP_RECURSION). A single malformed trace must never 500 a
// structural TraceQL query; the cap degrades a cyclic trace to a
// bounded/partial closure with no error.
//
// 128 is deep enough that no real, acyclic trace reaches it — span
// trees that deep are vanishingly rare and themselves a sign of a
// pathological producer — so acyclic closures stay byte-identical to
// the pre-cap output (the cap-depth row is never produced). It is also
// chosen to sit comfortably below ClickHouse's
// max_recursive_cte_evaluation_depth (default 1000): the recursive arm
// re-evaluates the seed-trace-id IN subquery each iteration, so CH's
// internal per-iteration evaluation-step count is a small multiple of
// the logical depth (empirically a cap of ~200 is the point at which a
// pathological self-loop trace crosses the 1000-step limit and errors
// 306). 128 leaves a wide margin so a cyclic trace degrades to a
// bounded, error-free partial closure on every supported CH. A caller
// that needs a different ceiling sets StructuralJoin.MaxDepth
// explicitly; any positive value overrides this default.
const defaultStructuralRecursionDepth = 128

// effectiveRecursionDepth resolves the depth cap actually emitted into
// the recursive CTE: the plan's explicit MaxDepth when positive, else
// the package default. The result is always > 0 — the recursive arm is
// now always bounded, so a cyclic trace can never run the CTE away.
func effectiveRecursionDepth(maxDepth int) int {
	if maxDepth > 0 {
		return maxDepth
	}
	return defaultStructuralRecursionDepth
}

// emitStructuralJoin renders a TraceQL structural relation against
// the otel_traces span table. The result projects the right-hand
// span's columns (TraceQL convention: `A > B` returns the matched B
// spans).
//
// Direct ops (a single join, each R span once, MaxDepth ignored; see
// emitStructuralDirectJoin and emitStructuralSiblingJoin for the shapes):
//
//	StructuralChild  (`>`):  L.SpanID = R.ParentSpanID  (R's parent matches L)
//	StructuralParent (`<`):  L.ParentSpanID = R.SpanID  (R is L's parent)
//	StructuralSibling (`~`): L.ParentSpanID = R.ParentSpanID AND
//	                        L.SpanID != R.SpanID (same parent, distinct
//	                        spans)
//
// Recursive ops (CH `WITH RECURSIVE` CTE, walks the parent chain):
//
//	StructuralDescendant (`>>`): R is anywhere in the subtree rooted at any L
//	StructuralAncestor   (`<<`): R is anywhere in the ancestor chain of any L
//
// For the recursive forms an anchor row is each (TraceId, SpanId) pair
// produced by the L subquery; the recursive step joins otel_traces back
// to the CTE on (TraceId, ParentSpanId/SpanId) and walks one level per
// iteration. MaxDepth (when > 0) caps the iteration count; 0 means
// unbounded. The final SELECT inner-joins R against the closure.
//
// Negated ops (`!>` / `!<` / `!>>` / `!<<`) reuse the relation
// predicate but join R LEFT ANTI JOIN L (R left, L right) on the same
// relation; `!~` keeps the R rows whose per-parent L aggregate holds no
// other span. The result is the set of R rows for which no L
// participates in the relation.
//
// Union ops (`&>` / `&<` / `&~` / `&>>` / `&<<`) emit the positive
// relation twice — once projecting R.*, once projecting L.* — and
// glue the two arms with an identity dedup (see
// emitStructuralSpanUnion). The output is the set of spans on either
// side that participate in the relation.
//
// The direct case uses the QueryBuilder.Join slot; the recursive case
// uses the QueryBuilder.WithRecursive slot for the WITH RECURSIVE …
// UNION ALL CTE shape.
func (e *emitter) emitStructuralJoin(j *chplan.StructuralJoin) error {
	if j.TraceIDColumn == "" || j.SpanIDColumn == "" || j.ParentSpanIDColumn == "" {
		return fmt.Errorf("%w: StructuralJoin column names unset", ErrUnsupported)
	}

	// MaxDepth is deliberately NOT stamped here. This used to write the
	// resolved cap back into j when the plan arrived unbounded, which made
	// emitStructuralJoin the one site in this package that mutates a
	// caller-owned chplan node as a side effect of emitting — so
	// chplan.Equal on a plan changed after its first emit, and anything
	// keyed on the plan saw a different value depending on whether emission
	// had happened yet.
	//
	// It was also redundant: the only read of j.MaxDepth is
	// structuralDepthBoundFrag below, which resolves 0 through
	// effectiveRecursionDepth itself, so the emitted `c._depth < N` literal
	// is identical either way (cerberus issue #3211).

	switch j.Op.Positive() {
	case chplan.StructuralChild, chplan.StructuralParent, chplan.StructuralSibling:
		return e.emitStructuralDirectJoin(j)
	case chplan.StructuralDescendant, chplan.StructuralAncestor:
		return e.emitStructuralRecursive(j)
	default:
		return fmt.Errorf("%w: structural op %q", ErrUnsupported, j.Op)
	}
}

// emitStructuralDirectJoin renders the single-join form used by `>` and
// `<` (`~` goes to emitStructuralSiblingJoin). The positive variants keep
// the R spans whose (TraceId, relation key) is among the admitted L spans'
// (directPairedFrag), which returns each R span with at least one
// matching L span once: Tempo's relation answers the set of matching
// spans, so a parent with several matching children is one span, not one
// row per child. Negated variants (`!>` / `!<`) are R LEFT ANTI JOIN L (R
// rows with no matching L). Union variants (`&>` / `&<`) emit an INNER
// JOIN twice — once projecting R.*, once L.* — glued by
// emitStructuralSpanUnion (UNION ALL plus identity dedup). MaxDepth is
// ignored for all direct flavours.
//
// The projection list re-aliases the join-key columns (TraceId,
// SpanId, ParentSpanId) to their bare names instead of letting `R.*`
// pass through with the `R.` qualifier baked into the output column
// names. CH 25.8's analyzer otherwise refuses `L.TraceId` against a
// subquery whose only matching identifier is `R.TraceId` — see
// https://github.com/tsouza/cerberus/issues/57 for the failing nested-
// structural-join repro and the chDB error trace.
func (e *emitter) emitStructuralDirectJoin(j *chplan.StructuralJoin) error {
	// Sibling relations need a dedicated shape: their distinct-span
	// clause (`L.SpanId != R.SpanId`) is an inequality between the two
	// join sides, which ClickHouse (24.x, and 25.x without
	// allow_experimental_join_condition) rejects inside JOIN ON with
	// "join expression contains column from left and right table". The
	// sibling emitter keeps the ON equality-only and expresses the
	// distinct-span rule WHERE-side.
	if j.Op.Positive() == chplan.StructuralSibling {
		return e.emitStructuralSiblingJoin(j)
	}
	relFrag, err := structuralDirectRelFrag(j)
	if err != nil {
		return err
	}

	leftSub, err := e.subqueryFrag(j.Left)
	if err != nil {
		return err
	}
	climb, err := e.rootedDirectClimb(j)
	if err != nil {
		return err
	}
	rightSub, err := e.subqueryFrag(j.Right)
	if err != nil {
		return err
	}

	rightProj := structuralProjectionFrags(j, "R")
	switch {
	case j.Op.IsNegated():
		// Negated direct: R LEFT ANTI JOIN L on the positive relation.
		// CH's LEFT ANTI JOIN returns rows from the left input that
		// have no match on the right; placing R on the left lets the
		// SELECT R.* projection mirror the positive form.
		sb := NewQuery().
			Select(rightProj...).
			From(aliasedFrag(rightSub, "R")).
			Join(
				LeftAntiJoin,
				aliasedFrag(rootedGate(j, leftSub, climb.rooted), "L"),
				structuralDirectOnFrag(j, relFrag),
			)
		return e.emitSelect(sb)
	case j.Op.IsUnion():
		// Union direct: (SELECT R.* FROM L INNER JOIN R ON <rel>)
		//   UNION ALL
		// (SELECT L.* FROM L INNER JOIN R ON <rel>),
		// identity-deduped by emitStructuralSpanUnion.
		gated := rootedGate(j, leftSub, climb.rooted)
		rightArm := NewQuery().
			Select(rightProj...).
			From(aliasedFrag(gated, "L")).
			Join(
				InnerJoin,
				aliasedFrag(rightSub, "R"),
				structuralDirectOnFrag(j, relFrag),
			)
		leftArm := NewQuery().
			Select(structuralProjectionFrags(j, "L")...).
			From(aliasedFrag(gated, "L")).
			Join(
				InnerJoin,
				aliasedFrag(rightSub, "R"),
				structuralDirectOnFrag(j, relFrag),
			)
		return e.emitStructuralSpanUnion(j, rightArm, leftArm)
	default:
		// Positive direct: each R span once however many L spans it
		// relates to.
		sb := NewQuery().
			Select(rightProj...).
			From(aliasedFrag(rightSub, "R")).
			Where(directPairedFrag(j, leftSub, climb))
		return e.emitSelect(sb)
	}
}

// directPairedFrag is the predicate a positive direct relation keeps its R
// spans by: `(R.TraceId, R.<R key>) IN (<the admitted L spans' (TraceId,
// <L key>)>)`, the relation's join keys (directPairKeys). The admitted L
// spans are L gated by the rooted climb; when the climb starts from L's own
// spans (rootedClimb.exactLeft) and the relation pairs on L's span id (`>`),
// the climb's admitted origins are those spans' (TraceId, SpanId) already,
// and L is not read a second time.
//
// A set membership rather than R LEFT SEMI JOIN L: ClickHouse plans a join
// whose right side carries no row estimate — a subquery, as L always is
// here — as a parallel hash join, which sizes a hash table per thread before
// reading a row, and a set does not. The two keep the same R rows: the join
// keys are equalities over String ids, never Nullable.
func directPairedFrag(j *chplan.StructuralJoin, leftSub Frag, climb rootedClimb) Frag {
	lkey, rkey := directPairKeys(j)
	paired := Subquery(climb.rooted)
	if !climb.exactLeft || lkey != j.SpanIDColumn {
		paired = NewQuery().
			Select(Col(j.TraceIDColumn), Col(lkey)).
			From(rootedGate(j, leftSub, climb.rooted)).
			Frag()
	}
	return InSubquery(Tuple(qualColFrag("R", j.TraceIDColumn), qualColFrag("R", rkey)), paired)
}

// emitStructuralSiblingJoin renders the sibling family (`~` / `!~` /
// `&~`) with an equality-only JOIN ON — ClickHouse rejects the naive
// `... AND L.SpanId != R.SpanId` ON clause with error 403
// INVALID_JOIN_ON_EXPRESSION ("join expression contains column from
// left and right table") on every released CH the compose / k3d / chDB
// stacks run.
//
// Shapes:
//
//   - `~` (positive) and `!~` (negated): the L side collapses to one row
//     per (TraceId, ParentSpanId) carrying the group's distinct span-id
//     set, joined to R on the equality keys. R has a sibling iff the group
//     contains an L span other than R itself:
//     `length(_l_span_ids) - has(_l_span_ids, R.SpanId) > 0`. One L row per group keeps
//     each R span once however many siblings it has, as Tempo's relation
//     answers the set of matching spans. The positive form INNER JOINs and
//     keeps rows where that quantity is above 0; the negated form LEFT
//     JOINs (an anti join cannot express the inequality, since the
//     non-match decision happens inside the join) and keeps rows where it
//     is 0 — including rows with no L group at all (LEFT JOIN default:
//     _l_span_ids = []).
//   - `&~` (union): INNER JOIN on (TraceId, ParentSpanId) equality with
//     the distinct-span rule (`L.SpanId != R.SpanId`) in WHERE, emitted
//     twice (projecting R.* and L.*) and glued by emitStructuralSpanUnion,
//     whose identity dedup collapses a span's repeated rows.
//
// Every flavour reads the L side through rootedStructuralLeftSub. Gating L
// alone is enough: the join keys R to L on ParentSpanId equality, so a
// surviving pair shares one rooted parent, while the negated form's L
// aggregate reads the same gated relation and lets an unrooted R survive.
func (e *emitter) emitStructuralSiblingJoin(j *chplan.StructuralJoin) error {
	leftSub, err := e.subqueryFrag(j.Left)
	if err != nil {
		return err
	}
	leftSub, err = e.rootedDirectLeftSub(j, leftSub)
	if err != nil {
		return err
	}
	rightSub, err := e.subqueryFrag(j.Right)
	if err != nil {
		return err
	}

	rightProj := structuralProjectionFrags(j, "R")
	leftProj := structuralProjectionFrags(j, "L")

	onEq := And(
		spanIDPairFrag("L", j.TraceIDColumn, "R", j.TraceIDColumn),
		spanIDPairFrag("L", j.ParentSpanIDColumn, "R", j.ParentSpanIDColumn),
	)

	switch {
	case j.Op.IsUnion():
		distinctSpan := Neq(qualColFrag("L", j.SpanIDColumn), qualColFrag("R", j.SpanIDColumn))
		rightArm := NewQuery().
			Select(rightProj...).
			From(aliasedFrag(leftSub, "L")).
			Join(InnerJoin, aliasedFrag(rightSub, "R"), onEq).
			Where(distinctSpan)
		leftArm := NewQuery().
			Select(leftProj...).
			From(aliasedFrag(leftSub, "L")).
			Join(InnerJoin, aliasedFrag(rightSub, "R"), onEq).
			Where(distinctSpan)
		return e.emitStructuralSpanUnion(j, rightArm, leftArm)
	}

	// Aggregate L per (TraceId, ParentSpanId): the distinct span ids the
	// group holds. `_l_span_ids` is an emitter-pinned bare alias (no
	// backticks); the AS suffix rides verbatim while groupUniqArray(...)
	// composes as a Frag.
	spanIDsAgg := func(b *Builder) {
		Call("groupUniqArray", Col(j.SpanIDColumn))(b)
		verbatim(" AS _l_span_ids")(b)
	}
	aggL := NewQuery().
		Select(
			Col(j.TraceIDColumn),
			Col(j.ParentSpanIDColumn),
			spanIDsAgg,
		).
		From(aliasedFrag(leftSub, "_l")).
		GroupBy(Col(j.TraceIDColumn), Col(j.ParentSpanIDColumn))
	// `(length(L._l_span_ids) - has(L._l_span_ids, R.<spanID>))`: the
	// number of distinct L siblings other than R itself. Counting distinct
	// ids keeps a span stored as several rows (an at-least-once redelivery)
	// one span, never its own sibling; and an array column is never
	// Nullable, so a LEFT JOIN miss reads [] (length 0) whatever
	// join_use_nulls says. The synthetic aggregate column is referenced
	// bare-qualified (`L._l_span_ids`) — an emitter-pinned token, so
	// verbatim; the calls and arithmetic compose as Frags.
	spanIDs := verbatim("L._l_span_ids")
	otherSiblings := Paren(Sub(
		Call("length", spanIDs),
		Call("has", spanIDs, qualColFrag("R", j.SpanIDColumn)),
	))
	join, where := InnerJoin, Gt(otherSiblings, InlineLit(0))
	if j.Op.IsNegated() {
		join, where = LeftJoin, Eq(otherSiblings, InlineLit(0))
	}
	sb := NewQuery().
		Select(rightProj...).
		From(aliasedFrag(rightSub, "R")).
		Join(join, aliasedFrag(aggL.Frag(), "L"), onEq).
		Where(where)
	return e.emitSelect(sb)
}

// rootedStructuralLeftSub gates a structural relation's L operand to spans
// Tempo's ingest-time nested-set walk can reach from a real root. The OTel-CH
// schema stores only adjacency, so the emitter reconstructs that reachability
// with a bounded downward closure:
//
//	WITH RECURSIVE rooted AS (
//	  SELECT ids FROM spans WHERE ParentSpanId IN ('', '0000000000000000') AND TraceId IN (<L scope>)
//	  UNION ALL
//	  SELECT child.ids FROM spans child JOIN rooted parent ON child.parent = parent.id
//	)
//	SELECT * FROM (<L>) WHERE (TraceId, SpanId) IN (SELECT TraceId, SpanId FROM rooted)
//
// traceScopeFrag derives a cheap superset without rendering L again, so the
// expensive operand remains single-evaluation. Gating L is sufficient for
// every structural flavour: a positive relation edge carries rootedness to
// its partner, while an unrooted L contributes no match to a negated relation.
// The physical root/step scans inherit the structural node's trace window
// (WindowStartNano: the statement window widened by the maximum trace
// duration, so a root preceding the statement window is found) and phase-B
// trace restriction, and recursion shares the package depth cap. A recursive
// relation gates its L operand here; a direct one climbs to the root from
// the L spans it pairs instead (rootedDirectLeftSub).
func (e *emitter) rootedStructuralLeftSub(j *chplan.StructuralJoin, leftSub Frag) (Frag, error) {
	table := e.scanTable(j.Left)
	if table == "" {
		return nil, fmt.Errorf("%w: StructuralJoin needs a Scan in L subtree for rootedness", ErrUnsupported)
	}
	e.spansTable = table
	if err := requireSpansScanWindow(e.ctxSpansTable, table, j.TimestampColumn, j.WindowStartNano, j.WindowEndNano); err != nil {
		return nil, err
	}

	scope, err := e.traceScopeFrag(j.Left, j.TraceIDColumn)
	if err != nil {
		return nil, err
	}
	anchorTraceIn := InSubquery(Col(j.TraceIDColumn), scope)
	anchorFrom, err := e.fromSpansScan(table, traceIDSetBound(anchorTraceIn))
	if err != nil {
		return nil, err
	}
	anchorConds := []Frag{
		parentlessFrag(Col(j.ParentSpanIDColumn)),
		anchorTraceIn,
	}
	winLo, winHi := spansScanWindowFrags(j.TimestampColumn, j.WindowStartNano, j.WindowEndNano)
	anchorConds = appendNonNilFrags(anchorConds, winLo, winHi)
	if f, ok := traceIDRestrictionFrag(j, Col(j.TraceIDColumn)); ok {
		anchorConds = append(anchorConds, f)
	}
	answer := e.answerTracesFrag(j)
	anchorConds = appendNonNilFrags(anchorConds, answer)
	cteName := "_struct_rooted_" + strconv.Itoa(e.nextCTESeq())
	anchor := NewQuery().
		Select(
			Distinct(Col(j.TraceIDColumn)),
			Col(j.SpanIDColumn),
			Col(j.ParentSpanIDColumn),
			verbatim("0 AS _depth"),
		).
		From(anchorFrom).
		Where(anchorConds...)

	stepFrom, err := e.fromSpansScan(table, memoryStreamingBound())
	if err != nil {
		return nil, err
	}
	step := NewQuery().
		Select(
			Distinct(qualColFrag("t", j.TraceIDColumn)),
			qualColFrag("t", j.SpanIDColumn),
			qualColFrag("t", j.ParentSpanIDColumn),
			verbatim("c._depth + 1"),
		).
		From(aliasedFrag(stepFrom, "t")).
		Join(
			InnerJoin,
			aliasedFrag(verbatim(cteName), "c"),
			And(
				spanIDPairFrag("t", j.TraceIDColumn, "c", j.TraceIDColumn),
				spanIDPairFrag("t", j.ParentSpanIDColumn, "c", j.SpanIDColumn),
			),
		).
		Where(structuralStepWhere(j)...)

	rooted := NewQuery().
		WithRecursive(cteName, anchor, step).
		Select(Distinct(Col(j.TraceIDColumn)), Col(j.SpanIDColumn)).
		From(verbatim(cteName))
	return rootedGate(j, leftSub, rooted), nil
}

// rootedGate renders `SELECT * FROM (<L>) AS _rooted_l WHERE (TraceId,
// SpanId) IN (<rooted>)`: L's spans whose (TraceId, SpanId) the rooted walk
// reaches.
func rootedGate(j *chplan.StructuralJoin, leftSub Frag, rooted *QueryBuilder) Frag {
	gate := InSubquery(
		Tuple(Col(j.TraceIDColumn), Col(j.SpanIDColumn)),
		Subquery(rooted),
	)
	return NewQuery().
		Select(Star()).
		From(aliasedFrag(leftSub, "_rooted_l")).
		Where(gate).
		Frag()
}

// The columns of a direct relation's rooted climb (rootedDirectLeftSub): the
// span the climb starts from, and the span id it has reached.
const (
	climbOriginColumn = "_origin"
	climbParentColumn = "_cur"
)

// climbSelfStep is the step the climb takes from the span it starts from to
// the rows that carry that span's id: one more step than the walk down
// takes to reach the span from its root.
const climbSelfStep = 1

// rootedDirectLeftSub gates a direct relation's L operand (`>`, `<`, `~` and
// their negated and union forms) to the spans rootedStructuralLeftSub admits,
// climbing from the L spans the relation pairs with an R span up to their
// root rather than walking every trace down from its roots:
//
//	WITH RECURSIVE rooted AS (
//	  SELECT DISTINCT L.TraceId, L.SpanId AS _origin, L.SpanId AS _cur, 0 AS _depth
//	    FROM (<L spans>) AS L INNER JOIN (<R spans>) AS R ON <relation>
//	  UNION ALL
//	  SELECT DISTINCT t.TraceId, c._origin, t.ParentSpanId, c._depth + 1
//	    FROM spans AS t INNER JOIN rooted AS c ON t.TraceId = c.TraceId AND t.SpanId = c._cur
//	   WHERE (c._depth = 0 OR c._cur NOT IN (<parentless>)) AND c._depth < <cap> + 1 AND <trace window>
//	)
//	SELECT DISTINCT TraceId, _origin FROM rooted WHERE _depth > 0 AND _cur IN (<parentless>)
//
// The walk down admits a (TraceId, SpanId) when a chain of parent edges
// through spans of the trace window leads from a parentless span to a span
// with that id within the depth cap. The climb follows the same edges up from
// the id: its first step reads every span carrying it (a span id can be
// stored on more than one row, each with its parent), each later step the
// spans carrying the parent ids reached, and it admits the id when it reaches
// a parentless parent id within the cap plus that first step. So it admits
// the same ids as the walk down, of the ids it starts from. The relation
// pairs an L span with an R span of its own trace, and an L span the relation
// pairs with none takes part in no relation, so the climb starts from the
// paired L spans alone (spanScopeFrag of each side, a superset of its spans,
// joined on the relation) and the relation reads the same L spans through
// either gate.
//
// The cost is in the reads of the trace window, the statement window widened
// by the maximum trace duration on both sides: the walk down reads it once
// for the roots and once per level of the deepest trace the L side touches,
// while the climb reads it once per level of the deepest paired L span plus
// once, and not at all when the relation pairs none.
func (e *emitter) rootedDirectLeftSub(j *chplan.StructuralJoin, leftSub Frag) (Frag, error) {
	climb, err := e.rootedDirectClimb(j)
	if err != nil {
		return nil, err
	}
	return rootedGate(j, leftSub, climb.rooted), nil
}

// rootedClimb is a direct relation's rooted climb (rootedDirectLeftSub):
// rooted selects the (TraceId, SpanId) of the L spans it admits, and
// exactLeft reports that the climb starts from L's own spans rather than a
// superset of them (spanScopeFrag), so every span it admits is an L span,
// and that L raises no evaluation error (planRaisesError). A raise must
// fire for every span L reads: the climb joins L's spans to R's, and
// ClickHouse may skip reading a join's side whose partner is empty, so a
// raising L is still read whole through the gate.
type rootedClimb struct {
	rooted    *QueryBuilder
	exactLeft bool
}

// rootedDirectClimb builds j's rooted climb (rootedDirectLeftSub).
func (e *emitter) rootedDirectClimb(j *chplan.StructuralJoin) (rootedClimb, error) {
	table := e.scanTable(j.Left)
	if table == "" {
		return rootedClimb{}, fmt.Errorf("%w: StructuralJoin needs a Scan in L subtree for rootedness", ErrUnsupported)
	}
	e.spansTable = table
	if err := requireSpansScanWindow(e.ctxSpansTable, table, j.TimestampColumn, j.WindowStartNano, j.WindowEndNano); err != nil {
		return rootedClimb{}, err
	}
	rel, err := structuralPairRelFrag(j)
	if err != nil {
		return rootedClimb{}, err
	}
	leftSpans, exactLeft, err := e.spanScopeFrag(j.Left, j)
	if err != nil {
		return rootedClimb{}, err
	}
	rightSpans, _, err := e.spanScopeFrag(j.Right, j)
	if err != nil {
		return rootedClimb{}, err
	}
	answer := e.answerTracesFrag(j)
	if answer != nil {
		leftSpans = NewQuery().Select(Star()).From(leftSpans).Where(answer).Frag()
	}
	cteName := "_struct_rooted_" + strconv.Itoa(e.nextCTESeq())
	anchor := NewQuery().
		Select(
			Distinct(As(qualColFrag("L", j.TraceIDColumn), j.TraceIDColumn)),
			As(qualColFrag("L", j.SpanIDColumn), climbOriginColumn),
			As(qualColFrag("L", j.SpanIDColumn), climbParentColumn),
			verbatim("0 AS _depth"),
		).
		From(aliasedFrag(leftSpans, "L")).
		Join(InnerJoin, aliasedFrag(rightSpans, "R"), structuralDirectOnFrag(j, rel))
	if f, ok := traceIDRestrictionFrag(j, qualColFrag("L", j.TraceIDColumn)); ok {
		anchor = anchor.Where(f)
	}

	stepFrom, err := e.fromSpansScan(table, memoryStreamingBound())
	if err != nil {
		return rootedClimb{}, err
	}
	step := NewQuery().
		Select(
			Distinct(qualColFrag("t", j.TraceIDColumn)),
			qualColFrag("c", climbOriginColumn),
			qualColFrag("t", j.ParentSpanIDColumn),
			verbatim("c._depth + 1"),
		).
		From(aliasedFrag(stepFrom, "t")).
		Join(
			InnerJoin,
			aliasedFrag(verbatim(cteName), "c"),
			And(
				spanIDPairFrag("t", j.TraceIDColumn, "c", j.TraceIDColumn),
				spanIDPairFrag("t", j.SpanIDColumn, "c", climbParentColumn),
			),
		).
		Where(append([]Frag{
			Paren(Or(Eq(verbatim("c._depth"), InlineLit(0)), parentedFrag(qualColFrag("c", climbParentColumn)))),
			Lt(verbatim("c._depth"), InlineLit(effectiveRecursionDepth(j.MaxDepth)+climbSelfStep)),
		}, structuralStepScanBounds(j)...)...)

	rooted := NewQuery().
		WithRecursive(cteName, anchor, step).
		Select(Distinct(Col(j.TraceIDColumn)), Col(climbOriginColumn)).
		From(verbatim(cteName)).
		Where(Gt(verbatim("_depth"), InlineLit(0)), parentlessFrag(Col(climbParentColumn)))
	return rootedClimb{rooted: rooted, exactLeft: exactLeft && !planRaisesError(j.Left)}, nil
}

// planRaisesError reports whether any expression n carries, in any node it
// reaches or any subquery behind its expressions, raises an evaluation
// error (raisesError).
func planRaisesError(n chplan.Node) bool {
	raises := false
	chplan.WalkDeep(n, func(x chplan.Node) bool {
		chplan.InspectNodeExprs(x, func(e chplan.Expr) {
			raises = raises || raisesError(e)
		})
		return !raises
	})
	return raises
}

// directPairKeys are the columns a `>` or `<` relation pairs an L span with
// an R span of its trace on, L's key equal to R's: `A > B` pairs L's SpanId
// with R's ParentSpanId, `A < B` L's ParentSpanId with R's SpanId
// (structuralDirectRelFrag).
func directPairKeys(j *chplan.StructuralJoin) (lkey, rkey string) {
	if j.Op.Positive() == chplan.StructuralParent {
		return j.ParentSpanIDColumn, j.SpanIDColumn
	}
	return j.SpanIDColumn, j.ParentSpanIDColumn
}

// structuralPairRelFrag is the relation a direct structural join pairs an L
// span with an R span of its trace on: structuralDirectRelFrag's, and for
// the sibling family the shared parent (its distinct-span rule only narrows
// the pairs).
func structuralPairRelFrag(j *chplan.StructuralJoin) (Frag, error) {
	if j.Op.Positive() == chplan.StructuralSibling {
		return spanIDPairFrag("L", j.ParentSpanIDColumn, "R", j.ParentSpanIDColumn), nil
	}
	return structuralDirectRelFrag(j)
}

// spanScopeFrag renders a superset of n's span rows as (TraceId, SpanId,
// ParentSpanId), the span-level counterpart of traceScopeFrag: the rows of a
// set operation or a structural relation are spans of its operands, so its
// scope is the union of theirs; a Limit, a nested-set numbering, a per-trace
// lookup filter, a Filter over anything but a Scan, or a Project passing the
// three columns through keeps or drops its input's spans, so it has its
// input's scope; any other node, a Filter over a Scan the leaf among them,
// is read as it is. Reading a node's input in place of the node leaves out
// what makes the node costly — a numbering walk, a lookup, a relation —
// which the gated side reads once already. exact reports that n is read as
// it is, so the scope holds n's spans and no others.
func (e *emitter) spanScopeFrag(n chplan.Node, j *chplan.StructuralJoin) (scope Frag, exact bool, err error) {
	var left, right chplan.Node
	switch t := n.(type) {
	case *chplan.SetOperation:
		left, right = t.Left, t.Right
	case *chplan.StructuralJoin:
		left, right = t.Left, t.Right
	case *chplan.Limit:
		return e.inputSpanScopeFrag(t.Input, j)
	case *chplan.NestedSetAnnotate:
		return e.inputSpanScopeFrag(t.Input, j)
	case *chplan.TraceLookupFilter:
		return e.inputSpanScopeFrag(t.Input, j)
	case *chplan.Filter:
		if _, leaf := t.Input.(*chplan.Scan); !leaf {
			return e.inputSpanScopeFrag(t.Input, j)
		}
	case *chplan.Project:
		if projectsBareColumn(t, j.TraceIDColumn) && projectsBareColumn(t, j.SpanIDColumn) && projectsBareColumn(t, j.ParentSpanIDColumn) {
			return e.inputSpanScopeFrag(t.Input, j)
		}
	}
	if left != nil {
		l, _, err := e.spanScopeFrag(left, j)
		if err != nil {
			return nil, false, err
		}
		r, _, err := e.spanScopeFrag(right, j)
		if err != nil {
			return nil, false, err
		}
		return Paren(UnionAll(l, r)), false, nil
	}
	sub, err := e.subqueryFrag(n)
	if err != nil {
		return nil, false, err
	}
	return NewQuery().
		Select(Col(j.TraceIDColumn), Col(j.SpanIDColumn), Col(j.ParentSpanIDColumn)).
		From(sub).
		Frag(), true, nil
}

// inputSpanScopeFrag is spanScopeFrag of the input a node is read through:
// a superset of the node's spans, never exact.
func (e *emitter) inputSpanScopeFrag(input chplan.Node, j *chplan.StructuralJoin) (Frag, bool, error) {
	scope, _, err := e.spanScopeFrag(input, j)
	return scope, false, err
}

// structuralProjectionFrags returns the projection list for a structural
// join's outer SELECT, rendered with bare aliases for every column the
// downstream consumer might reach for so the result can be wrapped in
// a parent subquery without losing column resolvability.
//
// Shape (side = "R", ExtraProjectionColumns = [SpanName, Duration,
// Timestamp, ResourceAttributes]):
//
//	R.`TraceId` AS `TraceId`, R.`SpanId` AS `SpanId`,
//	R.`ParentSpanId` AS `ParentSpanId`, R.`SpanName` AS `SpanName`,
//	R.`Duration` AS `Duration`, R.`Timestamp` AS `Timestamp`,
//	R.`ResourceAttributes` AS `ResourceAttributes`
//
// CH 25.8's analyzer drops `R.*`-introduced columns from outer-scope
// resolution when the JOIN's L and R sides have colliding column names
// (the otel_traces self-join is the canonical case): `R.SpanName` and
// bare `SpanName` both fail to resolve against `R.* EXCEPT (...)` in a
// wrap subquery. Listing each column the consumer will read here
// forces CH to expose them as bare-name aliases that the outer scope
// can resolve.
//
// When `ExtraProjectionColumns` is empty the helper falls back to the
// legacy `R.* EXCEPT (<keys>)` shape — kept for tests that construct
// StructuralJoin directly without populating the schema columns the
// API-layer wrap projection reads.
func structuralProjectionFrags(j *chplan.StructuralJoin, side string) []Frag {
	traceID := j.TraceIDColumn
	spanID := j.SpanIDColumn
	parentSpanID := j.ParentSpanIDColumn
	frags := []Frag{
		aliasedSideCol(side, traceID, traceID),
		aliasedSideCol(side, spanID, spanID),
		aliasedSideCol(side, parentSpanID, parentSpanID),
	}
	if len(j.ExtraProjectionColumns) == 0 {
		frags = append(frags, starExceptKeys(side, traceID, spanID, parentSpanID))
		return frags
	}
	for _, col := range j.ExtraProjectionColumns {
		frags = append(frags, aliasedSideCol(side, col, col))
	}
	return frags
}

// structuralUnionOutputCols returns the bare output column names the
// two arms of a union structural op project, in projection order: the
// three join keys followed by ExtraProjectionColumns — exactly what
// structuralProjectionFrags aliases. Returns nil when the arms fall back
// to the `<side>.* EXCEPT (…)` shape (ExtraProjectionColumns unset, the
// chplan-direct test path), whose column set is known only to
// ClickHouse.
func structuralUnionOutputCols(j *chplan.StructuralJoin) []string {
	if len(j.ExtraProjectionColumns) == 0 {
		return nil
	}
	keys := []string{j.TraceIDColumn, j.SpanIDColumn, j.ParentSpanIDColumn}
	return append(keys, j.ExtraProjectionColumns...)
}

// emitStructuralSpanUnion glues the two projection arms of a `&`-prefixed
// structural op into the operator's output:
//
//	SELECT <cols> FROM ((<R arm>) UNION ALL (<L arm>))
//	LIMIT 1 BY <TraceId>, <SpanId>
//
// The dedup is on SPAN IDENTITY, not on the full row tuple — the same
// shape emitStructuralSpanUnion's sibling, the `||` set-op emitter in
// set_op.go, already uses, and it shares unionDedupLimitPerIdentity with
// it. Both arms read the same spans table, so every row carrying a given
// (TraceId, SpanId) describes the same span; keeping one is precisely the
// union op's contract ("the set of spans on either side that participate
// in the relation").
//
// This replaced a full-row `UNION DISTINCT`, which was wrong in one
// specific, silent way. A ClickHouse Map compares POSITIONALLY over its
// (keys, values) arrays, so map('job','api','dc','eu') and
// map('dc','eu','job','api') are UNEQUAL despite carrying the same
// attribute set. The OTel-CH exporter writes OTLP attributes in wire
// order and never sorts them, and otel_traces is a plain MergeTree, so
// two deliveries of one span (OTLP at-least-once retry, a re-exported
// batch) can land as two rows whose only difference is the key order
// inside ResourceAttributes / SpanAttributes — both of which the arms
// project. UNION DISTINCT then saw two distinct tuples and returned the
// SAME SPAN TWICE, while a byte-identical redelivery of the same span
// collapsed to one row. Identity dedup is immune by construction: it
// never looks at the Map columns.
//
// The outer projection lists the arms' bare aliases rather than `*`
// wherever the arms enumerate them (structuralUnionOutputCols), so the
// union's output column names stay resolvable to a wrapping subquery —
// the same CH 25.8 analyzer constraint structuralProjectionFrags
// documents. It falls back to `*` (an empty select list) only on the
// `<side>.* EXCEPT (…)` arm shape, where the column set is not knowable at
// emit time.
//
// A union relation whose rows the statement answers with keeps the spans of
// its output that lie in the statement window (RowsStartNano): each side
// read the trace window as the other's partner, so a span outside the
// statement window can take part in the relation without being returned.
func (e *emitter) emitStructuralSpanUnion(j *chplan.StructuralJoin, rightArm, leftArm *QueryBuilder) error {
	var proj []Frag
	for _, col := range structuralUnionOutputCols(j) {
		proj = append(proj, Col(col))
	}
	rowsLo, rowsHi := spansScanWindowFrags(j.TimestampColumn, j.RowsStartNano, j.RowsEndNano)
	sb := NewQuery().
		Select(proj...).
		From(Paren(UnionAll(rightArm.Frag(), leftArm.Frag()))).
		Where(appendNonNilFrags(nil, rowsLo, rowsHi)...).
		Limit(unionDedupLimitPerIdentity).
		LimitBy(Col(j.TraceIDColumn), Col(j.SpanIDColumn))
	return e.emitSelect(sb)
}

// aliasedSideCol renders `<side>.<col> AS <alias>` with `col` and
// `alias` both backtick-quoted. The bare side (L / R) rides qualColFrag;
// As applies the alias's backtick quoting.
func aliasedSideCol(side, col, alias string) Frag {
	return As(qualColFrag(side, col), alias)
}

// starExceptKeys renders `<side>.* EXCEPT (<k1>, <k2>, <k3>)` with each
// key backtick-quoted. Used in tandem with the leading aliased-key
// projections to pass through every other column without re-emitting
// the keys twice.
//
// The EXCEPT modifier and its key quoting come from [StarExcept]. Only
// the star itself is local: the join alias is a BARE identifier here
// (`R.*`, not QualStar's backtick-quoted “ `R`.* “), an emitter-chosen
// synthetic token, so it rides verbatim.
func starExceptKeys(side, k1, k2, k3 string) Frag {
	return StarExcept(verbatim(side+".*"), k1, k2, k3)
}

// structuralDirectRelFrag returns the relation predicate that pairs
// with the trace-id equality. The leading `L.<TraceID> = R.<TraceID>
// AND` glue is composed in structuralDirectOnFrag — this helper just
// emits the operator-specific clause. The predicate is keyed off the
// positive form of j.Op so negated / union variants share the same
// shape as their base relation.
func structuralDirectRelFrag(j *chplan.StructuralJoin) (Frag, error) {
	switch j.Op.Positive() {
	case chplan.StructuralChild:
		// `A > B`: L.SpanID = R.ParentSpanID.
		return spanIDPairFrag("L", j.SpanIDColumn, "R", j.ParentSpanIDColumn), nil
	case chplan.StructuralParent:
		// `A < B`: L.ParentSpanID = R.SpanID.
		return spanIDPairFrag("L", j.ParentSpanIDColumn, "R", j.SpanIDColumn), nil
	default:
		// StructuralSibling never reaches here — the sibling family
		// routes through emitStructuralSiblingJoin (its distinct-span
		// inequality cannot live inside JOIN ON).
		return nil, fmt.Errorf("%w: direct structural op %q", ErrUnsupported, j.Op)
	}
}

// spanIDPairFrag returns a Frag for `<lside>.<lcol> = <rside>.<rcol>`.
func spanIDPairFrag(lside, lcol, rside, rcol string) Frag {
	return Eq(qualColFrag(lside, lcol), qualColFrag(rside, rcol))
}

// structuralDirectOnFrag composes the full ON clause:
// `L.<TraceID> = R.<TraceID> AND <rel>`. The trace-id equality is
// always present — direct ops scope every relation to within a trace.
func structuralDirectOnFrag(j *chplan.StructuralJoin, rel Frag) Frag {
	return And(spanIDPairFrag("L", j.TraceIDColumn, "R", j.TraceIDColumn), rel)
}

// emitStructuralRecursive renders `>>` / `<<` as a `WITH RECURSIVE`
// CTE that walks the parent chain inside otel_traces, seeded by the
// L subquery's (TraceId, SpanId) pairs. The closure is then
// inner-joined against the R subquery on the matched span identity:
//
//	`>>`: descendant of L — recursive step joins child spans
//	      (otel_traces.ParentSpanId = closure.SpanId).
//	`<<`: ancestor of L   — recursive step joins parent spans
//	      (otel_traces.SpanId = closure.ParentSpanId).
//
// The closure tracks a depth column. The recursive arm is always
// bounded: MaxDepth caps the walk when positive, otherwise the package
// default (defaultStructuralRecursionDepth) applies — so a span-id
// cycle degrades to a partial closure instead of erroring with CH code
// 306. For the common case (acyclic traces shallower than the cap) the
// walk still terminates at the natural fixpoint (no further rows once
// ParentSpanId hits the trace root), byte-identical to the unbounded
// output, well before the cap.
//
// The recursive step does NOT re-embed a seed-trace-id IN subquery: the step
// JOIN ON `t.TraceId = c.TraceId` already confines `t` to the closure's
// working trace set (every c.TraceId originates in the anchor seed), so the IN
// was redundant with the join. The step scan is instead bounded by the
// stamped trace window (a direct `Timestamp` partition-prune predicate; see
// chplan.WindowTraceEvaluation) and, on the two-phase phase-B path, by the top-N
// trace-id literal set (TraceIDRestriction). The ANCHOR arm takes the same
// stamped window (structuralAnchorWindowFrags) — it is a CTE arm too, so nothing
// outside the closure prunes its seed scan — plus, where the plan sets them, the
// candidate prefilter and the phase-B restriction (see structuralAnchorWhere).
//
// Rendered shape (>> case, default cap, windowed search path):
//
//	SELECT R.* FROM (
//	  WITH RECURSIVE _struct_closure AS (
//	    SELECT `TraceId`, `SpanId`, `ParentSpanId`, 0 AS _depth
//	      FROM (<L>) AS _seed
//	      [WHERE `TraceId` IN (SELECT DISTINCT `TraceId` FROM (<R>) AS _cand)]  -- candidate prefilter
//	      [AND/WHERE `TraceId` IN ('<id1>', … '<idN>')]                        -- phase B
//	      [AND/WHERE `Timestamp` >= … AND `Timestamp` <= …]                    -- window prune
//	    UNION ALL
//	    SELECT t.`TraceId`, t.`SpanId`, t.`ParentSpanId`, c._depth + 1
//	      FROM `otel_traces` AS t
//	      INNER JOIN _struct_closure AS c
//	        ON t.`TraceId` = c.`TraceId`
//	       AND t.`ParentSpanId` = c.`SpanId`
//	      WHERE c._depth < <cap>
//	        AND t.`Timestamp` >= … AND t.`Timestamp` <= …                      -- window prune
//	        [AND t.`TraceId` IN ('<id1>', … '<idN>')]                          -- phase B
//	  )
//	  SELECT DISTINCT `TraceId`, `SpanId` FROM _struct_closure
//	) AS L INNER JOIN (<R>) AS R
//	  ON L.`TraceId` = R.`TraceId` AND L.`SpanId` = R.`SpanId`
//	[WHERE R.`TraceId` IN ('<id1>', … '<idN>')]                               -- phase B
//
// Anchor rows are *not* themselves part of the descendant/ancestor
// closure for the join — TraceQL semantics require R to be strictly
// downstream / upstream of L. We achieve this by excluding the
// anchor depth (0) from the final projection (depth > 0 filter).
//
// Negated recursive variants (`!>>` / `!<<`) reuse the same closure
// and swap the outer INNER JOIN for a LEFT ANTI JOIN with R on the
// left side — the R rows that the L-rooted closure does *not* reach.
// Union recursive variants (`&>>` / `&<<`) emit the closure-keyed
// INNER JOIN twice (projecting R.* and L.* respectively) glued by
// emitStructuralSpanUnion, mirroring the direct-union shape.
func (e *emitter) emitStructuralRecursive(j *chplan.StructuralJoin) error {
	// Recursive step direction depends on the *positive* form of the
	// operator — negated / union variants reuse the same closure.
	var stepRel Frag
	switch j.Op.Positive() {
	case chplan.StructuralDescendant:
		stepRel = spanIDPairFrag("t", j.ParentSpanIDColumn, "c", j.SpanIDColumn)
	case chplan.StructuralAncestor:
		stepRel = spanIDPairFrag("t", j.SpanIDColumn, "c", j.ParentSpanIDColumn)
	default:
		return fmt.Errorf("%w: recursive structural op %q", ErrUnsupported, j.Op)
	}

	// Resolve the source table name from the *first* Scan we encounter
	// inside the L subtree. The recursive step needs an explicit table
	// reference rather than re-running the L subquery (which would
	// duplicate filter work and double-count anchors).
	table := e.scanTable(j.Left)
	if table == "" {
		return fmt.Errorf("%w: recursive StructuralJoin needs a Scan in L subtree", ErrUnsupported)
	}
	// The recursive arm scans the spans table directly. Put it under the
	// resource-bound invariant so the step FROM is gated by fromSpansScan even
	// when the caller did not thread WithSpansTable onto the emit context.
	e.spansTable = table

	// Fail closed: on the production search path (context-threaded spans table)
	// a window-stamped closure that reaches emit with no request window would
	// scan full retention behind the inert TraceId-IN, so reject it.
	if err := requireSpansScanWindow(e.ctxSpansTable, table, j.TimestampColumn, j.WindowStartNano, j.WindowEndNano); err != nil {
		return err
	}

	leftSub, err := e.subqueryFrag(j.Left)
	if err != nil {
		return err
	}
	leftSub, err = e.rootedStructuralLeftSub(j, leftSub)
	if err != nil {
		return err
	}
	rightSub, err := e.subqueryFrag(j.Right)
	if err != nil {
		return err
	}

	// Unique CTE name for this closure. Nested structural joins
	// (`A << B << C`) embed an inner closure inside the outer closure's
	// recursive arm via the seed-trace-id pushdown subquery; a shared
	// `_struct_closure` name makes CH bind the inner CTE in the outer
	// scope and reject the outer as "not recursive" (error 49). The
	// per-emit counter keeps every closure name distinct. The inner
	// (L / R) subqueries are rendered above, so they already consumed
	// their sequence numbers — this outer closure takes the next one.
	cteName := "_struct_closure_" + strconv.Itoa(e.nextCTESeq())

	// Anchor: SELECT DISTINCT TraceId, SpanId, ParentSpanId, 0 AS _depth
	// FROM (<L>) AS _seed. DISTINCT on both CTE arms keeps the closure
	// linear in the number of UNIQUE spans: duplicate span rows (OTLP
	// retries, rolling re-seeds) otherwise multiply at every recursion
	// level — dup^depth rows — and a 4-deep walk over a table with a
	// few hundred copies per span blows straight through the per-query
	// memory cap. Within one iteration every row carries the same
	// _depth, so the DISTINCT collapses exact duplicates only.
	anchor := NewQuery().
		Select(
			Distinct(Col(j.TraceIDColumn)),
			Col(j.SpanIDColumn),
			Col(j.ParentSpanIDColumn),
			verbatim("0 AS _depth"),
		).
		From(aliasedFrag(leftSub, "_seed"))
	// Restrict the anchor seed: the trace window whenever the node was
	// window-stamped (the seed sits INSIDE the CTE, so nothing outside the
	// closure prunes its scan), plus the candidate prefilter when the plan
	// opted in (both sides selective, sparse — the L-intersect-R set) and/or
	// the two-phase trace-id restriction (phase B, the top-N traces). All are
	// pure pruning bounds; a plan that sets none renders the anchor
	// byte-identical to before. rightSub is the closure's OTHER side (R for
	// the canonical closure).
	anchor = anchor.Where(structuralAnchorWhere(j, rightSub)...)

	// Recursive step: SELECT t.<...>, c._depth + 1 FROM `<table>` AS t
	// INNER JOIN _struct_closure AS c ON <stepOn> WHERE c._depth < <cap>
	// [AND <window bounds>] [AND t.TraceId IN (<top-N literals>)].
	//
	// The step scan is classified memory-streaming, not a trace-id-set claim:
	// the step JOIN ON `t.TraceId = c.TraceId` already confines `t` to the
	// closure's working trace set (every c.TraceId originates in the anchor
	// seed), so the redundant seed-trace-id IN subquery is dropped. Width is
	// bounded by the seed's (window- or trace-id-bounded) trace set and depth
	// by structuralDepthBoundFrag; see memoryStreamingBound.
	stepOn := And(spanIDPairFrag("t", j.TraceIDColumn, "c", j.TraceIDColumn), stepRel)
	stepFrom, err := e.fromSpansScan(table, memoryStreamingBound())
	if err != nil {
		return err
	}
	step := NewQuery().
		Select(
			Distinct(qualColFrag("t", j.TraceIDColumn)),
			qualColFrag("t", j.SpanIDColumn),
			qualColFrag("t", j.ParentSpanIDColumn),
			verbatim("c._depth + 1"),
		).
		From(aliasedFrag(stepFrom, "t")).
		Join(
			InnerJoin,
			aliasedFrag(verbatim(cteName), "c"),
			stepOn,
		).
		Where(structuralStepWhere(j)...)

	// Closure subquery: WITH RECURSIVE <cteName> AS (<anchor> UNION ALL <step>) SELECT DISTINCT TraceId, SpanId FROM <cteName> WHERE _depth > 0.
	closure := NewQuery().
		WithRecursive(cteName, anchor, step).
		Select(
			Distinct(Col(j.TraceIDColumn)),
			Col(j.SpanIDColumn),
		).
		From(verbatim(cteName)).
		Where(verbatim("_depth > 0"))

	onClause := And(
		spanIDPairFrag("L", j.TraceIDColumn, "R", j.TraceIDColumn),
		spanIDPairFrag("L", j.SpanIDColumn, "R", j.SpanIDColumn),
	)
	rightProj := structuralProjectionFrags(j, "R")
	leftProj := structuralProjectionFrags(j, "L")
	switch {
	case j.Op.IsNegated():
		// Negated recursive: R LEFT ANTI JOIN closure(L). The closure
		// stays on the right so the SELECT R.* projection holds; the
		// LEFT ANTI returns R rows the L-rooted closure misses.
		sb := NewQuery().
			Select(rightProj...).
			From(aliasedFrag(rightSub, "R")).
			Join(LeftAntiJoin, aliasedFrag(closure.Frag(), "L"), onClause)
		// Phase B: restrict R to the top-N traces too. The closure already
		// restricts L (anchor seed WHERE), but the ANTI JOIN makes R's
		// restriction load-bearing for CORRECTNESS, not just reads: without it,
		// R rows from a NON-top-N trace find no ancestor in the top-N-restricted
		// closure and SURVIVE the anti-join, leaking traces the single query
		// would not return. Restricting both sides keeps phase B a faithful
		// top-N subset of the single-query result (A≡B). Nil off the two-phase
		// path, so every other caller's SQL is byte-identical.
		if f, ok := traceIDRestrictionFrag(j, qualColFrag("R", j.TraceIDColumn)); ok {
			sb = sb.Where(f)
		}
		return e.emitSelect(sb)
	case j.Op.IsUnion():
		// Union recursive: emit two closure-keyed INNER-JOIN arms —
		// one projecting R.*, one L.* — glued by UNION ALL and
		// deduped by identity with LIMIT 1 BY. The L arm pulls back
		// to the L subquery via a second join on the closure so
		// multi-level matches are recovered, mirroring the positive
		// recursive shape.
		rightArm := NewQuery().
			Select(rightProj...).
			From(aliasedFrag(closure.Frag(), "L")).
			Join(InnerJoin, aliasedFrag(rightSub, "R"), onClause)
		// Closure for the L-projection arm walks in the *inverse*
		// direction so an R span finds the L spans related to it.
		// For `&>>` (L ancestor of R) the inverse closure starts at
		// each R span and walks towards ancestors — matching the L
		// subquery on the upward-walked SpanIds. We rebuild the
		// closure with R as the seed and step direction inverted.
		invCTEName := "_struct_closure_inv_" + strconv.Itoa(e.nextCTESeq())
		inverseClosure, err := e.buildStructuralInverseClosure(j, rightSub, table, invCTEName)
		if err != nil {
			return err
		}
		leftArm := NewQuery().
			Select(leftProj...).
			From(aliasedFrag(leftSub, "L")).
			Join(InnerJoin, aliasedFrag(inverseClosure.Frag(), "R"), onClause)
		return e.emitStructuralSpanUnion(j, rightArm, leftArm)
	default:
		// Outer SELECT R.* FROM (<closure>) AS L INNER JOIN (<R>) AS R ON L.TraceId = R.TraceId AND L.SpanId = R.SpanId.
		sb := NewQuery().
			Select(rightProj...).
			From(aliasedFrag(closure.Frag(), "L")).
			Join(InnerJoin, aliasedFrag(rightSub, "R"), onClause)
		// Phase B: granule-prune the wide R scan to the top-N traces. The
		// closure already restricts L to those traces (anchor seed WHERE), so
		// this only shrinks the R side's reads — the result rows are unchanged.
		if f, ok := traceIDRestrictionFrag(j, qualColFrag("R", j.TraceIDColumn)); ok {
			sb = sb.Where(f)
		}
		return e.emitSelect(sb)
	}
}

// buildStructuralInverseClosure constructs the recursive CTE used by
// the L-projection arm of a union recursive structural join. The
// canonical closure (built in the caller of emitStructuralRecursive)
// walks from L spans towards R; this helper walks the *inverse*
// direction so each R span surfaces the L spans connected to it.
//
// For `A &>> B` the canonical closure walks down from each L
// (`t.ParentSpanId = c.SpanId`); the inverse walks up from each R
// (`t.SpanId = c.ParentSpanId`). The two union arms thus cover both
// projection directions, mirroring upstream's `union=true`
// Span.DescendantOf semantics.
func (e *emitter) buildStructuralInverseClosure(j *chplan.StructuralJoin, rightSub Frag, table, cteName string) (*QueryBuilder, error) {
	var stepRel Frag
	switch j.Op.Positive() {
	case chplan.StructuralDescendant:
		// L &>> R means L is ancestor of R. Inverse closure walks up
		// from R: t.SpanId = c.ParentSpanId.
		stepRel = spanIDPairFrag("t", j.SpanIDColumn, "c", j.ParentSpanIDColumn)
	case chplan.StructuralAncestor:
		// L &<< R means L is descendant of R. Inverse closure walks
		// down from R: t.ParentSpanId = c.SpanId.
		stepRel = spanIDPairFrag("t", j.ParentSpanIDColumn, "c", j.SpanIDColumn)
	default:
		return nil, fmt.Errorf("%w: union recursive structural op %q", ErrUnsupported, j.Op)
	}

	// Fail closed on the production search path, mirroring emitStructuralRecursive:
	// a window-stamped closure with no request window would scan full retention.
	if err := requireSpansScanWindow(e.ctxSpansTable, table, j.TimestampColumn, j.WindowStartNano, j.WindowEndNano); err != nil {
		return nil, err
	}

	answer := e.answerTracesFrag(j)

	// DISTINCT on both arms — same duplicate-row containment as the
	// canonical closure (see emitStructuralRecursive).
	//
	// The seed carries the request-window bound for the same reason the
	// canonical closure's does: this anchor is a recursive-CTE arm, so nothing
	// outside the CTE prunes its `(<R>) AS _seed` scan (#1942). It also carries
	// the two-phase trace-id restriction (structuralAnchorNodeBounds), shared
	// with the canonical closure's anchor: #2104 found this seed omitted it,
	// which does not change the RESULT — the inverse closure projects only
	// `_depth > 0` rows, which come from the step arm alone, and the step
	// already restricts them (structuralStepWhere), so phase B stayed a
	// faithful top-N subset either way — but it does mean the seed scan read
	// every windowed trace on the R side instead of granule-pruning to the
	// top-N literals via idx_trace_id, exactly the amplification phase B
	// exists to avoid.
	anchor := NewQuery().
		Select(
			Distinct(Col(j.TraceIDColumn)),
			Col(j.SpanIDColumn),
			Col(j.ParentSpanIDColumn),
			verbatim("0 AS _depth"),
		).
		From(aliasedFrag(rightSub, "_seed")).
		Where(appendNonNilFrags(structuralAnchorNodeBounds(j), answer)...)

	stepOn := And(spanIDPairFrag("t", j.TraceIDColumn, "c", j.TraceIDColumn), stepRel)
	stepFrom, err := e.fromSpansScan(table, memoryStreamingBound())
	if err != nil {
		return nil, err
	}
	step := NewQuery().
		Select(
			Distinct(qualColFrag("t", j.TraceIDColumn)),
			qualColFrag("t", j.SpanIDColumn),
			qualColFrag("t", j.ParentSpanIDColumn),
			verbatim("c._depth + 1"),
		).
		From(aliasedFrag(stepFrom, "t")).
		Join(
			InnerJoin,
			aliasedFrag(verbatim(cteName), "c"),
			stepOn,
		).
		Where(structuralStepWhere(j)...)

	closure := NewQuery().
		WithRecursive(cteName, anchor, step).
		Select(
			Distinct(Col(j.TraceIDColumn)),
			Col(j.SpanIDColumn),
		).
		From(verbatim(cteName)).
		Where(verbatim("_depth > 0"))
	return closure, nil
}

// structuralStepWhere builds the WHERE conjuncts for a recursive closure's
// step arm: the depth bound, the optional request-window partition-prune
// bounds, and — on the two-phase phase-B path only — the top-N trace-id
// restriction on the physical `t` scan.
//
// The step no longer carries a seed-trace-id IN subquery. The step JOIN ON
// `t.TraceId = c.TraceId` already confines `t` to the closure's working trace
// set (every c.TraceId originates in the anchor seed), so the IN membership
// was redundant with the join and only added CH-parser weight — dropping it
// reclassifies the step scan as memory-streaming (bounded by the seed trace
// set width + the depth cap), which is what memoryStreamingBound records at
// the fromSpansScan site.
func structuralStepWhere(j *chplan.StructuralJoin) []Frag {
	return append([]Frag{structuralDepthBoundFrag(j.MaxDepth)}, structuralStepScanBounds(j)...)
}

// structuralStepScanBounds is the bounds a recursive step's physical `t`
// scan of the spans table takes: the trace window and the phase-B trace-id
// restriction.
func structuralStepScanBounds(j *chplan.StructuralJoin) []Frag {
	var conds []Frag
	// Bound the step's physical `t` scan of the spans table to the trace
	// window so ClickHouse prunes partitions. Omitted (no-op) when the node was
	// not window-stamped (TimestampColumn / Window* unset on the spec /
	// direct-join paths), keeping that output byte-identical; armed and
	// fail-closed on the production search path (see requireSpansScanWindow at
	// the emit sites).
	winLo, winHi := spansScanWindowFrags(j.TimestampColumn, j.WindowStartNano, j.WindowEndNano)
	conds = appendNonNilFrags(conds, winLo, winHi)
	// Phase B: granule-prune the step scan to the top-N traces so idx_trace_id
	// prunes each recursion level's read. Empty off the two-phase path.
	if f, ok := traceIDRestrictionFrag(j, qualColFrag("t", j.TraceIDColumn)); ok {
		conds = append(conds, f)
	}
	return conds
}

// structuralAnchorWhere builds the WHERE conjuncts for a recursive closure's
// anchor seed: the candidate prefilter (both sides selective — restrict seeds
// to traces present on the OTHER side too) plus the node-only bounds every
// anchor gets (structuralAnchorNodeBounds — the two-phase trace-id restriction
// and the trace-window partition-prune bound). The prefilter is
// canonical-closure-only: the inverse closure's seed IS the other side
// already, so intersecting it with itself would be a no-op at best. All are
// pure pruning bounds, and a plan that sets none gets an empty slice so the
// anchor stays byte-identical. otherSideSub is the closure's other-side
// subquery Frag (R for the canonical closure).
func structuralAnchorWhere(j *chplan.StructuralJoin, otherSideSub Frag) []Frag {
	var conds []Frag
	if j.CandidatePrefilter {
		conds = append(conds, InSubquery(
			Col(j.TraceIDColumn),
			structuralCandidateTraceSubquery(otherSideSub, j.TraceIDColumn),
		))
	}
	return append(conds, structuralAnchorNodeBounds(j)...)
}

// structuralAnchorNodeBounds builds the WHERE conjuncts every recursive
// closure anchor gets regardless of projection direction: the two-phase
// trace-id restriction (phase B — restrict the seed to the top-N traces via
// idx_trace_id) and the request-window partition-prune bound
// (structuralAnchorWindowFrags). Shared by the canonical closure's anchor
// (through structuralAnchorWhere, which additionally folds the
// CandidatePrefilter) and the inverse closure's anchor
// (buildStructuralInverseClosure) — #2104 found the inverse anchor built its
// own window-only WHERE by hand and never folded the restriction, so its seed
// scan read every windowed trace on the R side instead of granule-pruning to
// the top-N literals, exactly the read amplification phase B exists to avoid.
func structuralAnchorNodeBounds(j *chplan.StructuralJoin) []Frag {
	var conds []Frag
	if f, ok := traceIDRestrictionFrag(j, Col(j.TraceIDColumn)); ok {
		conds = append(conds, f)
	}
	return append(conds, structuralAnchorWindowFrags(j)...)
}

// structuralAnchorWindowFrags returns the trace-window conjuncts for a
// recursive closure's ANCHOR arm — the bound that makes the seed derived table
// (`(<L>) AS _seed`) partition-prunable.
//
// Each arm of a `WITH RECURSIVE` is its own scope and ClickHouse cannot push a
// predicate from OUTSIDE the CTE into one, so an enclosing window — the metrics
// RangeWindow wrap's `Timestamp > parseDateTime64BestEffort(…)`, the outer search filter —
// never reaches the seed. `otel_traces` is `PARTITION BY toDate(Timestamp)`, so
// without a bound in the anchor's OWN scope the seed reads full retention: the
// anchor-arm half of the whole-table read #1109 fixed on the step arm (#1942).
// Inside the anchor the seed is a plain derived table, so this conjunct pushes
// down into it and the partitions prune.
//
// Empty (no-op) when the node was not window-stamped (TimestampColumn / Window*
// unset on the spec / direct-join / windowless paths), keeping that output
// byte-identical. The seed is the relation's partner side, whose leaves
// chplan.WindowTraceEvaluation folds the same trace window into, so the
// conjunct is redundant there and merely idempotent; rendering it
// unconditionally keeps the arm self-bounding rather than dependent on which
// pass windowed the leaves, exactly as the step arm's own bound is.
func structuralAnchorWindowFrags(j *chplan.StructuralJoin) []Frag {
	winLo, winHi := spansScanWindowFrags(j.TimestampColumn, j.WindowStartNano, j.WindowEndNano)
	return appendNonNilFrags(nil, winLo, winHi)
}

// structuralCandidateTraceSubquery renders
// `(SELECT DISTINCT <TraceID> FROM (<otherSide>) AS _cand)` — the set of trace
// ids the closure's other side matches, used to intersect the anchor seed down
// to only traces that can possibly participate in the relation (the candidate
// prefilter). otherSide carries the search's window + resource predicates, so
// the candidate set is window-scoped for free.
func structuralCandidateTraceSubquery(otherSide Frag, traceIDCol string) Frag {
	sub := NewQuery().
		Select(Distinct(Col(traceIDCol))).
		From(aliasedFrag(otherSide, "_cand"))
	return Subquery(sub)
}

// inStringLiteralsFrag renders `<col> IN ('<id0>', '<id1>', …)` with each id
// emitted as a quoted string literal via InlineLit — the typed-Frag form of
// the literal-id membership the two-phase phase-B splices onto the anchor /
// step / R scans. The ids are spliced as literals, NOT bound params: a bound
// `TraceId IN (?)` set is opaque to ClickHouse's granule pruner, so it would
// not granule-prune via idx_trace_id, defeating the whole point of phase B.
// Callers guard len(ids) > 0 (In panics on an empty list).
func inStringLiteralsFrag(col Frag, ids []string) Frag {
	lits := make([]Frag, 0, len(ids))
	for _, id := range ids {
		lits = append(lits, InlineLit(id))
	}
	return In(col, lits...)
}

// inExternalTraceIDsFrag renders `<col> IN (SELECT <traceIDColumn> FROM
// <table>)` — the native-protocol external-table form of
// inStringLiteralsFrag. table is a bare identifier naming a temporary table
// chclient.WithExternalTraceIDs attaches to the query's context (issue
// #2783); it carries no user data itself, so it is rendered as a plain
// identifier via Col — deliberately NOT physicalTableFrag: an external
// temporary table lives on the initiator and is no Distributed wrapper, so
// it must not count as a scan and the IN over it must stay a plain IN.
//
// traceIDColumn names that external table's single column, which the caller
// builds with the SAME name as the physical TraceId column
// (StructuralJoin.TraceIDColumn) so the two sides need no separate naming
// contract.
//
// Unlike inStringLiteralsFrag's literal list, this is a genuine subquery —
// but EXPLAIN indexes=1 against a real ClickHouse server (issue #2783)
// confirmed idx_trace_id prunes an `IN (SELECT … FROM <external table>)`
// exactly as it prunes the literal list at every closure size tested, so the
// swap costs no pruning.
func inExternalTraceIDsFrag(col Frag, table, traceIDColumn string) Frag {
	sub := NewQuery().Select(Col(traceIDColumn)).From(Col(table))
	return InSubquery(col, Subquery(sub))
}

// traceIDRestrictionFrag renders the phase-B closure restriction for col and
// reports whether j carries one at all: the literal IN-list form
// (inStringLiteralsFrag) when TraceIDRestriction is set, or the external-table
// form (inExternalTraceIDsFrag) when TraceIDExternalTable is set. The two
// fields are mutually exclusive by construction (restrictStructural, issue
// #2783, sets exactly one per plan), so at most one branch fires; every other
// caller leaves both unset and gets (nil, false), which every call site below
// reads as "leave this scan unrestricted" — byte-identical to the pre-#2783
// behaviour.
func traceIDRestrictionFrag(j *chplan.StructuralJoin, col Frag) (Frag, bool) {
	switch {
	case len(j.TraceIDRestriction) > 0:
		return inStringLiteralsFrag(col, j.TraceIDRestriction), true
	case j.TraceIDExternalTable != "":
		return inExternalTraceIDsFrag(col, j.TraceIDExternalTable, j.TraceIDColumn), true
	default:
		return nil, false
	}
}

// answerTracesFrag renders j's AnswerTraces, a predicate on the bare
// trace-id column, for the anchor of one of j's walks. Nil when j carries
// none, or carries a phase-B restriction, whose traces are among them.
//
// Only an anchor takes it: every later step is confined to the anchor's
// traces by the step's own join, and would evaluate the subquery again at
// each level. The canonical closure's anchor needs none either, since it
// seeds from L's spans through the rooted walk's gate.
func (e *emitter) answerTracesFrag(j *chplan.StructuralJoin) Frag {
	if j.AnswerTraces == nil || len(j.TraceIDRestriction) > 0 || j.TraceIDExternalTable != "" {
		return nil
	}
	return e.strategyExprFrag(j.AnswerTraces)
}

// structuralDepthBoundFrag renders the recursive-CTE iteration cap
// `c._depth < <cap>`, where <cap> is effectiveRecursionDepth(maxDepth)
// — the plan's explicit MaxDepth when positive, else the package
// default. The bound is rendered as a literal integer: depth caps are
// part of the query shape (CH's recursive-CTE planner needs them
// visible, not parameterised), not user data. Because the cap is
// always positive, every recursive structural query is now bounded —
// a span-id cycle degrades to a partial closure of depth <cap> instead
// of erroring with CH code 306 (TOO_DEEP_RECURSION).
func structuralDepthBoundFrag(maxDepth int) Frag {
	bound := effectiveRecursionDepth(maxDepth)
	return Lt(verbatim("c._depth"), InlineLit(bound))
}

// findScanTable walks a plan subtree looking for the first chplan.Scan
// and returns its Table. Used by the recursive structural emitter to
// resolve the otel_traces table name (which may have been renamed via
// schema config) without re-emitting the entire L subquery for each
// recursion step. Returns "" when no Scan is found.
func findScanTable(n chplan.Node) string { return scanTableIn(n, nil) }

// scanTable is findScanTable(n), remembered for every node of n's subtree
// the walk reads. Each relation of a chain asks for the table of the chain
// beneath it, so walking that chain again each time cost time quadratic in
// the chain's length.
func (e *emitter) scanTable(n chplan.Node) string {
	if e.scanTables == nil {
		e.scanTables = map[chplan.Node]string{}
	}
	return scanTableIn(n, e.scanTables)
}

// scanTableIn is findScanTable, reading and recording the answer for each
// node it walks in memo when memo is not nil.
func scanTableIn(n chplan.Node, memo map[chplan.Node]string) string {
	if n == nil {
		return ""
	}
	if s, ok := n.(*chplan.Scan); ok {
		return s.Table
	}
	if t, ok := memo[n]; ok {
		return t
	}
	t := ""
	for _, c := range n.Children() {
		if t = scanTableIn(c, memo); t != "" {
			break
		}
	}
	if memo != nil {
		memo[n] = t
	}
	return t
}
