package tempo

import (
	"context"
	"fmt"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/schema"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
)

// externalTraceIDTableName is the fixed name restrictStructural stamps onto
// chplan.StructuralJoin.TraceIDExternalTable and runTwoPhase passes
// to chclient.WithExternalTraceIDs (issue #2783). A single fixed name is safe
// even across concurrent phase-B dispatches (route-B sharding, or two
// unrelated requests in flight at once): ClickHouse scopes a native-protocol
// external table to the ONE query dispatch that declares it and tears the
// backing storage down when that query finishes (see
// chclient.WithExternalTraceIDs's doc), so there is no server-side registry
// for two dispatches sharing this name to collide in.
const externalTraceIDTableName = "cerberus_phase_b_trace_ids"

// traceIDRestrictionSiteCount is the number of independent closure scan
// sites chsql/structural_join.go's traceIDRestrictionFrag call sites splice
// TraceIDRestriction onto (the anchor seed, the recursive step, the R leaf on
// both the anti-join and direct-join arms, and the inverse-closure anchor).
// Not every phase-B shape reaches every site simultaneously, but
// useExternalTraceIDTable sizes its budget for the worst case — assuming
// every site fires — so the byte-size decision never under-shoots and lets a
// too-large literal splice through.
const traceIDRestrictionSiteCount = 5

// traceIDLiteralByteBudget bounds the TOTAL literal bytes
// useExternalTraceIDTable is willing to let restrictStructural splice across
// every closure scan site (traceIDRestrictionSiteCount of them) before
// switching to the external-table form. chsql's own emitted-SQL bound
// (internal/chsql/emit_size_bound.go's maxEmittedSQLBytes) is 262144 bytes —
// ClickHouse's own max_query_size default — and this budget reserves the
// majority of that for the REST of the query text (the recursive CTE
// structure, window predicates, projected columns), rather than letting the
// restriction alone consume it.
const traceIDLiteralByteBudget = 64 * 1024

// estimatedLiteralBytes returns the SQL-text weight of splicing ids as a
// single `IN ('id0','id1',...)` literal list — each id wrapped in one quote
// on either side plus a separator — matching what chsql's
// inStringLiteralsFrag / InlineLit render (a 1-byte overcount for the list's
// final id, which has no trailing separator, is irrelevant at threshold
// scale).
func estimatedLiteralBytes(ids []string) int {
	total := 0
	for _, id := range ids {
		total += len(id) + len(`'',`)
	}
	return total
}

// useExternalTraceIDTable reports whether restrictStructural should push ids
// as a native-protocol external table (chclient.WithExternalTraceIDs) rather
// than splice them as literals: external is only ever worth its round trip
// once the literal form's estimated total bytes — across every closure scan
// site the restriction reaches — crosses traceIDLiteralByteBudget. Below the
// budget the literal splice is cheaper and, per issue #2783's EXPLAIN
// indexes=1 verification against a real ClickHouse server, prunes
// idx_trace_id identically to the external-table form at every size tested —
// so the choice is purely about SQL-text-size risk, never pruning parity.
func useExternalTraceIDTable(ids []string) bool {
	return estimatedLiteralBytes(ids)*traceIDRestrictionSiteCount > traceIDLiteralByteBudget
}

// structuralTwoPhaseTarget reports whether the lowered search plan is the
// positive recursive structural join (`A >> B` / `A << B`) the two-phase
// fetch applies to, returning the join node when so.
//
// The target is the positive OR negated descendant / ancestor closure (both
// route through the WITH RECURSIVE closure), plus a single row-preserving
// `| select(...)` Project wrapped over it (unwrapped here). The negated anti-join
// is admitted because the emitter now restricts its R side to the top-N traces
// (structural_join.go), so phase B stays a faithful subset — without that fix a
// naive gate relax would leak non-top-N traces (a WRONG result). The union
// (`&>>`) two-arm shape is admitted on the same footing: each arm INNER JOINs on
// TraceId to a restricted closure side, so neither the canonical anchor nor the
// inverse closure step leaks. Direct ops (`>` / `<` / `~`) have a far cheaper
// single-join projection and are excluded. Any other wrapped shape (a set
// operation, an aggregate, a NestedSetAnnotate) falls to the single-query path —
// never a wrong result, just no memory win.
func structuralTwoPhaseTarget(plan chplan.Node) (*chplan.StructuralJoin, bool) {
	root := plan
	// Unwrap a single span-row Project (the search envelope's decoration of
	// `… >> …`). It re-projects columns without dropping rows or mutating
	// Timestamp, so phase A still ranks over the inner join and phase B
	// hydrates the wrapped tree (restrictStructural walks into the Project to
	// stamp the closure).
	if p, ok := root.(*chplan.Project); ok && isSpanRowProjection(p) {
		root = p.Input
	}
	sj, ok := root.(*chplan.StructuralJoin)
	if !ok {
		return nil, false
	}
	switch sj.Op.Positive() {
	case chplan.StructuralDescendant, chplan.StructuralAncestor:
		// Positive `>>`/`<<`, negated `!>>`/`!<<`, and union `&>>`/`&<<`
		// (Positive() maps every recursive descendant/ancestor variant back to
		// Descendant/Ancestor). Direct `>`/`<`/`~` (and their negated/union forms)
		// fall through — their positive relation is not Descendant/Ancestor — so
		// the single-level emit path is never reached here. All three recursive
		// variants keep phase B a faithful top-N subset: the canonical closure
		// anchor and the inverse closure step both fold TraceIDRestriction
		// (structuralAnchorWhere / structuralStepWhere), and each union arm INNER
		// JOINs on TraceId to a restricted closure side, so no arm leaks.
		return sj, true
	}
	return nil, false
}

// isSpanRowProjection reports whether p is a row-preserving projection
// directly over a structural join: traceql's decorateSpans, which reads the
// search envelope's values off the span rows a search returns, is the only
// lowering that wraps a StructuralJoin in a Project, and a Project is
// row-preserving by construction — it maps one input row to one output row;
// row-collapsing lives in Aggregate nodes, never in a projection — and
// decorateSpans always emits TraceId/SpanId/Timestamp first, so phase A can
// still rank over the inner join. Requiring the input to be the bare
// StructuralJoin (NOT a NestedSetAnnotate / Aggregate / Filter / set-op /
// TraceLookupFilter, which would change the scan or drop rows) is what makes
// the unwrap safe. The projection expressions themselves may be
// map-subscripts or other per-row scalars (an attribute lowers to
// `ResourceAttributes['x']`, not a bare column) — those are fine; only the
// input node kind matters.
func isSpanRowProjection(p *chplan.Project) bool {
	_, ok := p.Input.(*chplan.StructuralJoin)
	return ok
}

// SearchRun is what SearchResult returns: the eager engine.Result both Search
// transports shape into trace summaries, plus the summary lookup's answer the
// search already read for its chosen traces. resolveSummaryTraces reuses that
// answer instead of issuing the lookup again.
type SearchRun struct {
	engine.Result
	// roots is the summary lookup's answer for every chosen trace, keyed by
	// trace id, when rootsLooked is set.
	roots       map[string]rootMetadata
	rootsLooked bool
}

// SearchResult parses, routes, and executes a /api/search query. It is the
// SINGLE place the two-phase split decision lives, so the HTTP and gRPC heads
// physically cannot diverge — the HTTP-only two-phase gap this closes.
// Callers apply toTraceSummaries / TruncateSummaries / spss over the run's
// Samples, then resolveSummaryTraces.
//
// A positive recursive structural search (`A >> B` / `A << B`, plus negated
// `!>>` / union `&>>`) lowers to a WITH RECURSIVE closure INNER JOINed to the
// WIDE R projection; on a dense descendant side that projection materialises
// every matched span only to return the top-N traces — the prod OOM. Split it:
// phase A ranks narrowly to the top-N TraceIds, phase B re-runs the closure
// projecting wide but restricted to just those traces.
//
// A windowed search whose chosen traces are read over the window widened by
// the maximum trace duration (traceql.SearchDrains) returns each chosen
// trace's matching spans outside the request window too, when its plan drains
// (drainsChosenTraces):
//
//   - A direct structural relation (`>`, `<`, `~` and their negated and
//     union forms, alone or under a `| select(...)`) first runs as the single
//     query over the request window. drainIfOutside then asks whether any
//     chosen trace has a span inside the drain window but outside the request
//     window. Only then does it re-read the chosen traces drained
//     (runChosen over drainedPlan) and answer from that read instead.
//     While the window leaves places free, the overlapping traces whose
//     matches all lie outside it fill them (complementShort).
//   - A recursive structural relation (the split's target) reads its phase B
//     drained: its phase B is a read of its own whichever window it reads, so
//     reading the drain window in it costs no extra statement.
//   - A search ending in a spanset aggregate reads each trace whole in its
//     own statement, and complements it as a direct relation does.
//   - Any other draining shape (a spanset operation, a pipeline, a
//     nested-set annotation, a by() or coalesce() over one) chooses its
//     traces in phase A (searchChoice, complemented by the overlapping
//     traces outside the window) and reads them drained in phase B.
//
// The plain shape, and a by() or coalesce() stage over it, drain inside their
// own plan (chplan.SearchTraceLimit's Rank) and run as one query choosing the
// traces with a matching span inside the request window; while those leave
// places free, the overlapping traces whose matches all lie outside it fill
// them in statements of their own (runTraceLimitComplemented). The structure
// tab's bounded nested-set numbering (its BoundedTraceScope gate chooses the
// traces, complement included) stays on the single-query path, as does every
// other shape.
//
// The structural split is default-on, switchable off
// (CERBERUS_TEMPO_STRUCTURAL_TWO_PHASE=false); switched off, the split's
// target (structuralTwoPhaseTarget: a recursive relation at the plan's root,
// alone or under a span-row projection) runs as the single query over the request
// window, so it returns only its matching spans inside that window. Every
// other shape keeps its drain.
// Deliberately UNCONDITIONAL for every eligible shape — no density cost-gate:
// the OOM variable is BYTES (matched-span-count × per-span map width), and every
// cheap pre-fetch signal measures ROWS, blind to fat maps, so a selective-but-
// fat-map search would slip a gate and reintroduce the crash. The Go-heap bytes
// are instead bounded at the drain by the wide-projection byte budget
// (withSpanDrainBudget); a future upfront gate would need a byte-cost signal, not
// row counts — see TestPhaseAStaysNarrow.
func (h *Handler) SearchResult(ctx context.Context, query string, limit int) (SearchRun, error) {
	run, err := h.searchResult(ctx, query, limit)
	return run, tempoSearchError(err)
}

func (h *Handler) searchResult(ctx context.Context, query string, limit int) (SearchRun, error) {
	plan, meta, err := h.lang.Parse(ctx, query)
	if err != nil {
		return SearchRun{}, err
	}
	drain := traceql_lower.SearchDrains(ctx, h.Schema) && drainsChosenTraces(plan)
	if sj, ok := structuralTwoPhaseTarget(plan); ok {
		if !h.StructuralTwoPhase {
			res, err := h.Engine.QueryPlan(ctx, h.lang, plan, meta)
			return SearchRun{Result: res}, err
		}
		if !drain {
			res, err := h.runTwoPhase(ctx, buildStructuralPhaseAPlan(sj, h.Schema, limit), plan, nil, meta)
			return SearchRun{Result: res}, err
		}
		drained, err := h.drainedPlan(ctx, query)
		if err != nil {
			return SearchRun{}, err
		}
		phaseA := chosenTracesPlan(narrowStructural(sj, h.Schema), narrowedStructuralTarget(drained, h.Schema), spanRowsRank(h.Schema), limit, traceql_lower.SearchOverlap(ctx, h.Schema))
		res, err := h.runTwoPhase(ctx, phaseA, plan, drained, meta)
		return SearchRun{Result: res}, err
	}
	if drain && isStructuralSearch(plan) {
		res, err := h.Engine.QueryPlan(ctx, h.lang, plan, meta)
		if err != nil {
			return SearchRun{}, err
		}
		run, err := h.drainIfOutside(ctx, query, res, limit)
		if err != nil {
			return SearchRun{}, err
		}
		return h.complementShort(ctx, query, plan, run, limit)
	}
	if drain && spansetAggregateRoot(plan) != nil {
		if _, regroups := regroupRowsPerTrace(plan, h.Schema); !regroups {
			// A search ending in a spanset aggregate reads each trace's
			// value over the whole trace and keeps the traces whose
			// aggregated spans reach into the window (traceql.LowerSearch):
			// its own rows are already the chosen traces' answer.
			res, err := h.Engine.QueryPlan(ctx, h.lang, plan, meta)
			if err != nil {
				return SearchRun{}, err
			}
			return h.complementShort(ctx, query, plan, SearchRun{Result: res}, limit)
		}
	}
	if drain {
		return h.runComplemented(ctx, query, plan, meta, limit)
	}
	if complementedTraceLimit(plan) != nil {
		return h.runTraceLimitComplemented(ctx, plan, meta, limit)
	}
	res, err := h.Engine.QueryPlan(ctx, h.lang, plan, meta)
	return SearchRun{Result: res}, err
}

// complementedTraceLimit is the chplan.SearchTraceLimit bounding plan's rows
// whose choice is complemented by the overlapping traces outside the request
// window (the plain shape, and a by() or coalesce() stage over it), nil when
// plan has none.
func complementedTraceLimit(plan chplan.Node) *chplan.SearchTraceLimit {
	var found *chplan.SearchTraceLimit
	chplan.Walk(plan, func(n chplan.Node) bool {
		if stl, ok := n.(*chplan.SearchTraceLimit); ok && stl.Complement != nil {
			found = stl
		}
		return found == nil
	})
	return found
}

// runTraceLimitComplemented runs a search whose rows a complemented
// chplan.SearchTraceLimit bounds as complementShort completes a single
// statement: first without its complement — the statement choosing the
// newest traces with a matching span inside the request window, all a window
// that fills the limit needs — then, only while those leave places free, the
// complement's choice (chplan.ChosenTraces.Rest) and the read of the traces it
// adds (plan with the SearchTraceLimit replaced by its drain, withoutTraceLimit).
// Sent apart, neither statement repeats the search's filter more often than
// a search with no complement does, however long the query.
func (h *Handler) runTraceLimitComplemented(ctx context.Context, plan chplan.Node, meta engine.Meta, limit int) (SearchRun, error) {
	ranked := chplan.CloneNode(plan)
	stl := complementedTraceLimit(ranked)
	choice := stl.Choice(h.Schema.TraceIDColumn, h.Schema.TimestampColumn)
	stl.Complement, stl.Overlap = nil, chplan.TraceOverlap{}
	res, err := h.Engine.QueryPlan(ctx, h.lang, ranked, meta)
	if err != nil {
		return SearchRun{}, err
	}
	run := SearchRun{Result: res}
	first := summaryTraceIDs(toTraceSummaries(run.Samples, DefaultSpansPerSpanSet))
	if len(first) >= limit {
		return run, nil
	}
	return h.appendRest(ctx, run, choice.Rest(first), withoutTraceLimit(chplan.CloneNode(plan)))
}

// withoutTraceLimit is plan with its SearchTraceLimit replaced by the drain
// it bounds (its Input): the read of whichever traces a caller restricts it
// to.
func withoutTraceLimit(plan chplan.Node) chplan.Node {
	if stl, ok := plan.(*chplan.SearchTraceLimit); ok {
		return stl.Input
	}
	out, _ := chplan.RewriteChildren(plan, func(child chplan.Node) (chplan.Node, bool) {
		rewritten := withoutTraceLimit(child)
		return rewritten, rewritten != child
	})
	return out
}

// runComplemented runs a draining search in two phases: phase A chooses the
// limit traces chosenTracesPlan chooses — the newest with a matching span
// inside the request window, complemented by the newest overlapping traces
// whose matching spans all lie outside it — and phase B reads them drained.
func (h *Handler) runComplemented(ctx context.Context, query string, plan chplan.Node, meta engine.Meta, limit int) (SearchRun, error) {
	drained, err := h.drainedPlan(ctx, query)
	if err != nil {
		return SearchRun{}, err
	}
	res, err := h.runTwoPhase(ctx, searchChoice(ctx, plan, chplan.CloneNode(drained), h.Schema, limit), plan, drained, meta)
	return SearchRun{Result: res}, err
}

// searchChoice is the choice of the limit traces a windowed search answers
// with (chosenTracesPlan): plan is the search lowered for its ranking,
// drained its drain lowering. A stage regrouping every matching span (by(),
// coalesce()) chooses the traces its spans choose, so the traces are ranked
// over those span rows (regroupedSpanRows).
func searchChoice(ctx context.Context, plan, drained chplan.Node, s schema.Traces, limit int) *chplan.ChosenTraces {
	rank, complement := regroupedSpanRows(plan, s), regroupedSpanRows(drained, s)
	return chosenTracesPlan(rank, complement, rankOf(rank, s), limit, traceql_lower.SearchOverlap(ctx, s))
}

// regroupedSpanRows is the span rows plan regroups when it ends in by() or
// coalesce() stages over them (regroupRowsPerTrace's stage: one row per
// trace and key, or per span), plan itself otherwise. Each such stage keeps
// every span it reads, so a trace has rows in plan exactly when it has span
// rows below the stages.
func regroupedSpanRows(plan chplan.Node, s schema.Traces) chplan.Node {
	for {
		perTrace, ok := regroupRowsPerTrace(plan, s)
		if !ok {
			return plan
		}
		plan = perTrace.Input
	}
}

// complementShort fills the places run, a windowed search's answer over the
// traces it chose with a matching span (or aggregated spans) inside the
// request window, leaves free: the newest overlapping traces whose matches
// all lie outside the window (chplan.ChosenTraces.Rest over plan and its
// drain lowering), read drained and appended to run. run is returned as it
// is when it fills every place or no other trace qualifies.
func (h *Handler) complementShort(ctx context.Context, query string, plan chplan.Node, run SearchRun, limit int) (SearchRun, error) {
	first := summaryTraceIDs(toTraceSummaries(run.Samples, DefaultSpansPerSpanSet))
	if len(first) >= limit {
		return run, nil
	}
	drained, err := h.drainedPlan(ctx, query)
	if err != nil {
		return SearchRun{}, err
	}
	return h.appendRest(ctx, run, searchChoice(ctx, plan, chplan.CloneNode(drained), h.Schema, limit).Rest(first), drained)
}

// appendRest appends to run the rows drained reads for the traces rest
// chooses, run as it is when rest is nil or chooses none.
func (h *Handler) appendRest(ctx context.Context, run SearchRun, rest *chplan.ChosenTraces, drained chplan.Node) (SearchRun, error) {
	if rest == nil {
		return run, nil
	}
	ids, err := h.queryTraceIDs(ctx, rest, "search complement")
	if err != nil || len(ids) == 0 {
		return run, err
	}
	more, err := h.runChosen(ctx, drained, ids, run.Meta)
	if err != nil {
		return SearchRun{}, err
	}
	run.Samples = append(run.Samples, more.Samples...)
	run.CHMillis += more.CHMillis
	// The summary lookup read for the first traces covers none of these.
	run.roots, run.rootsLooked = nil, false
	return run, nil
}

// drainedPlan is query lowered under traceql.WithSearchDrain: the read of the
// chosen traces' matching spans over the request window widened by the
// maximum trace duration.
func (h *Handler) drainedPlan(ctx context.Context, query string) (chplan.Node, error) {
	plan, _, err := h.lang.Parse(traceql_lower.WithSearchDrain(ctx), query)
	return plan, err
}

// drainsChosenTraces reports whether a lowered search plan reads its chosen
// traces' matching spans in a phase B of its own: a spanset operation (`&&`,
// `||`), a structural relation of any kind, a nested-set annotation or a
// pipeline filter, over span filters with any trace-scoped intrinsic or
// spanset-aggregate operand they carry, under the projection that reads the
// search envelope's values off its span rows (traceql's decorateSpans) or
// not. Every such shape is monotone in the window its span rows read —
// reading more of a chosen trace's spans only adds matching spans, never
// removes one — so each chosen trace keeps the spans it matched inside the
// request window and gains its matching spans outside it. A structural
// relation or a nested-set numbering is so only because everything a trace
// is evaluated against already reads the window widened by the maximum trace
// duration (chplan.WindowTraceEvaluation): the partner side whose span can
// make a negated relation's span stop matching, the root walk, the closure
// and the numbering walk read the same spans in the ranking as in the drain.
//
// Excluded: the plain shape (a chplan.SearchTraceLimit, decorated or not)
// and a nested-set annotation bounded to the response's traces (the
// structure tab, NestedSetAnnotate.TraceLimit), which each drain inside
// their own plan; a top-level spanset aggregate, which returns one row per
// trace; and the spans of the spansets a spanset aggregate passes (a
// TraceLookupFilter whose lookups aggregate its own rows), whose value a
// wider read changes. A search ending in by() or coalesce() returns one row
// per group, and the span rows of its spansets drain
// (traceqlLang.drainedSpanSets).
func drainsChosenTraces(n chplan.Node) bool {
	switch v := n.(type) {
	case *chplan.Scan:
		return true
	case *chplan.Filter:
		return drainsChosenTraces(v.Input)
	case *chplan.Project:
		return drainsChosenTraces(v.Input)
	case *chplan.TraceLookupFilter:
		// Lookups that aggregate the very rows Input reads (a spanset
		// aggregate's value) change as the read widens.
		return !v.LookupsReadRows && drainsChosenTraces(v.Input)
	case *chplan.NestedSetAnnotate:
		return v.TraceLimit == 0 && drainsChosenTraces(v.Input)
	case *chplan.SetOperation:
		switch v.Op {
		case chplan.SetIntersect, chplan.SetUnion:
			return drainsChosenTraces(v.Left) && drainsChosenTraces(v.Right)
		}
	case *chplan.StructuralJoin:
		return drainsChosenTraces(v.Left) && drainsChosenTraces(v.Right)
	case *chplan.Aggregate:
		// A stage collapsing a trace's spans into one row per trace or per
		// group: by() and coalesce() regroup every matching span, and a
		// spanset aggregate reads the whole trace (traceql.LowerSearch), so
		// reading more of a chosen trace's spans keeps its rows.
		return drainsChosenTraces(v.Input)
	}
	return false
}

// ChosenTracesSource returns the rows SearchResult answers a windowed search
// with, as one row source, for a caller that runs one statement where
// SearchResult runs two: plan is the search lowered over the request window,
// drained the same search lowered under traceql_lower.WithSearchDrain. When
// the search drains, that is drained restricted to the limit traces
// searchChoice chooses over plan and drained — the traces phase A chooses —
// and ok
// is true; otherwise SearchResult answers with plan itself, which is
// returned. The spec lanes answer a windowed search fixture with it.
func ChosenTracesSource(ctx context.Context, plan, drained chplan.Node, s schema.Traces, limit int) (source chplan.Node, ok bool) {
	if !traceql_lower.SearchDrains(ctx, s) || !drainsChosenTraces(plan) {
		return plan, false
	}
	chosen := &chplan.InSubquery{
		Left:     &chplan.ColumnRef{Name: s.TraceIDColumn},
		Subquery: searchChoice(ctx, chplan.CloneNode(plan), chplan.CloneNode(drained), s, limit),
	}
	return chplan.PushLeafPredicate(drained, chosen), true
}

// isStructuralSearch reports whether a lowered search plan is a structural
// relation, alone or under the projection that decorates its span rows for
// the /api/search envelope (isSpanRowProjection). SearchResult asks
// it after routing the recursive relations (structuralTwoPhaseTarget), so
// there it answers for the direct ones.
func isStructuralSearch(plan chplan.Node) bool {
	if p, ok := plan.(*chplan.Project); ok && isSpanRowProjection(p) {
		plan = p.Input
	}
	_, ok := plan.(*chplan.StructuralJoin)
	return ok
}

// drainIfOutside finishes a draining structural search from res, its result
// over the request window. It chooses the response traces from res as the
// callers do (toTraceSummaries, TruncateSummaries) and asks ClickHouse whether
// any of them has a span inside the drain window but outside the request
// window (traceql.SearchDrainOutside). When none does, every chosen trace's
// drained answer is its request-window answer, and res answers the search.
// When one does, or the question cannot be answered, the chosen traces are
// read drained (runChosen over drainedPlan) and that read answers the search in place of
// res.
//
// The question rides the summary lookup (resolveTraceRootsWithin), which the
// callers issue for every chosen trace anyway, and the run carries its answer
// for resolveSummaryTraces.
func (h *Handler) drainIfOutside(ctx context.Context, query string, res engine.Result, limit int) (SearchRun, error) {
	run := SearchRun{Result: res}
	outside := traceql_lower.SearchDrainOutside(ctx, h.Schema)
	summaries := TruncateSummaries(toTraceSummaries(res.Samples, DefaultSpansPerSpanSet), limit)
	if outside == nil || len(summaries) == 0 {
		return run, nil
	}
	chosen := summaryTraceIDs(summaries)
	extends := true
	roots, err := h.resolveTraceRootsWithin(ctx, chosen, outside)
	if err != nil {
		h.Logger.Warn("cerberus tempo search summary lookup failed; reading the chosen traces drained",
			"err", err, "traces", len(chosen))
	} else {
		run.roots, run.rootsLooked = roots, true
		extends = anyExtendsOutside(chosen, roots)
	}
	if !extends {
		return run, nil
	}
	drained, err := h.drainedPlan(ctx, query)
	if err != nil {
		return SearchRun{}, err
	}
	run.Result, err = h.runChosen(ctx, drained, chosen, res.Meta)
	if err != nil {
		return SearchRun{}, err
	}
	return run, nil
}

// anyExtendsOutside reports whether any chosen trace has a span inside the
// drain window but outside the request window, by the root lookup's answer. A
// trace the lookup returned no row for counts as one that does.
func anyExtendsOutside(chosen []string, roots map[string]rootMetadata) bool {
	for _, id := range chosen {
		if root, ok := roots[id]; !ok || root.SpansOutsideWindow {
			return true
		}
	}
	return false
}

// runTwoPhase executes a search in two phases and returns the engine.Result
// the response is shaped from: phase A runs the ranking plan phaseA
// (buildStructuralPhaseAPlan, chosenTracesPlan) — traces by min(Timestamp)
// DESC, TraceId ASC LIMIT N, the ranking the single query applies — and phase
// B reads those traces. Without drained phase B is plan restricted to them
// (runPhaseB), the structural split's wide fetch, reading the same rows the
// single query would; with it, drained restricted to them (runChosen).
func (h *Handler) runTwoPhase(
	ctx context.Context, phaseA, plan, drained chplan.Node, meta engine.Meta,
) (engine.Result, error) {
	topN, err := h.chooseTraces(ctx, phaseA)
	if err != nil {
		return engine.Result{}, err
	}
	if len(topN) == 0 {
		// No trace matched: skip phase B (a literal `IN ()` is a CH syntax
		// error) and return an empty result — byte-identical to what the
		// single query would produce (zero matched rows -> zero summaries).
		return engine.Result{Meta: meta}, nil
	}
	if drained == nil {
		// Phase B: restrict a clone of the lowered plan to the top-N traces,
		// then run the normal wide pipeline (wrap-projection + optimizer +
		// emit + execute) so res.Samples arrive in the exact shape
		// toTraceSummaries already consumes.
		return h.runPhaseB(ctx, plan, topN, meta, false)
	}
	// Phase B of a drain reads the chosen traces over the window widened by
	// the maximum trace duration, so each returns its matching spans outside
	// the request window too. Every physical spans scan is confined to the
	// chosen traces, so idx_trace_id granule-prunes the fetch to just the
	// response traces — spliced as literals, or, on the structural closure
	// scans, pushed as a native-protocol external table above
	// useExternalTraceIDTable's threshold when h.ExternalTraceIDPush is set
	// (issue #2783). toTraceSummaries over the rows computes the summaries;
	// TruncateSummaries is then a no-op safety net (≤ N traces already). A
	// drained summary starts at its trace's earliest matching span in the
	// widened window, so the response orders the same N traces by that
	// start.
	return h.runChosen(ctx, drained, topN, meta)
}

// runChosen runs plan restricted to the traces ids, as runPhaseB does for a
// drain.
//
// A drain's span rows are not all read through a structural closure: a
// spanset operation's arms and a pipeline's span filter are plain span
// scans, so every leaf scan — per-trace subqueries and lookups included —
// takes a literal id list of its own. Each list costs SQL text at every
// site it is spliced into, so the chosen traces are read in batches whose
// lists fit traceIDLiteralByteBudget. Every
// trace's spans depend on that trace's rows alone, so the batches'
// results together are the single phase B's. The merged result's
// statement fields describe the first batch's statement; its ClickHouse
// time sums every batch's.
func (h *Handler) runChosen(ctx context.Context, plan chplan.Node, ids []string, meta engine.Meta) (engine.Result, error) {
	var res engine.Result
	for i, batch := range drainBatches(ids, drainLiteralSites(plan, h.ExternalTraceIDPush)) {
		part, err := h.runPhaseB(ctx, plan, batch, meta, true)
		if err != nil {
			return engine.Result{}, err
		}
		if i == 0 {
			res = part
			continue
		}
		res.Samples = append(res.Samples, part.Samples...)
		res.CHMillis += part.CHMillis
	}
	return res, nil
}

// runPhaseB runs plan restricted to the traces topN: every structural join
// through restrictStructural and, for a drain, every leaf span scan through a
// literal id list (chplan.PushLeafPredicate). Both carry topN as phase A read
// it from the trace-id column, so they match that column's stored values
// whatever form they take.
func (h *Handler) runPhaseB(ctx context.Context, plan chplan.Node, topN []string, meta engine.Meta, drain bool) (engine.Result, error) {
	restricted, ids, external := restrictStructural(plan, topN, h.ExternalTraceIDPush)
	if drain {
		restricted = chplan.PushLeafPredicate(restricted, traceIDsIn(h.Schema.TraceIDColumn, topN))
	}
	if external {
		var err error
		ctx, err = chclient.WithExternalTraceIDs(ctx, externalTraceIDTableName, h.Schema.TraceIDColumn, ids)
		if err != nil {
			return engine.Result{}, fmt.Errorf("engine: execute: search phase B external trace-id table: %w", err)
		}
	}
	return h.Engine.QueryPlan(ctx, h.lang, restricted, meta)
}

// drainLiteralSites is the number of places a drain phase B splices its
// literal trace-id list into: one per leaf scan chplan.PushLeafPredicate
// restricts, plus traceIDRestrictionSiteCount per structural join when the
// joins take the literal form (no external-table push).
func drainLiteralSites(plan chplan.Node, externalPush bool) int {
	marker := &chplan.LitBool{V: true}
	sites := countSplices(chplan.PushLeafPredicate(chplan.CloneNode(plan), marker), marker)
	if !externalPush {
		eachStructuralJoin(plan, func(*chplan.StructuralJoin) { sites += traceIDRestrictionSiteCount })
	}
	return sites
}

// countSplices counts the Filter conjuncts of n that are pred itself, the
// predicate chplan.PushLeafPredicate shares between every leaf it restricts:
// in n's nodes and in every per-trace subquery their predicates carry.
func countSplices(n chplan.Node, pred chplan.Expr) int {
	count := 0
	var predicate chplan.Expr
	switch v := n.(type) {
	case *chplan.Filter:
		predicate = v.Predicate
		for _, c := range flattenAnd(v.Predicate) {
			if c == pred {
				count++
			}
		}
	case *chplan.TraceLookupFilter:
		predicate = v.Predicate
	}
	for _, in := range chplan.CohortSubqueries(predicate) {
		count += countSplices(in.Subquery, pred)
	}
	for _, c := range n.Children() {
		count += countSplices(c, pred)
	}
	return count
}

// flattenAnd splits an AND tree into its conjuncts.
func flattenAnd(e chplan.Expr) []chplan.Expr {
	if b, ok := e.(*chplan.Binary); ok && b.Op == chplan.OpAnd {
		return append(flattenAnd(b.Left), flattenAnd(b.Right)...)
	}
	return []chplan.Expr{e}
}

// drainBatches splits the chosen trace ids, in rank order, into batches whose
// literal list, spliced at sites places, stays within
// traceIDLiteralByteBudget. Every batch holds at least one id; a plan with no
// literal site (a structural relation under an external-table push) reads
// every id in one batch.
func drainBatches(ids []string, sites int) [][]string {
	if sites == 0 {
		return [][]string{ids}
	}
	var batches [][]string
	start, bytes := 0, 0
	for i, id := range ids {
		idBytes := estimatedLiteralBytes([]string{id}) * sites
		if i > start && bytes+idBytes > traceIDLiteralByteBudget {
			batches = append(batches, ids[start:i])
			start, bytes = i, 0
		}
		bytes += idBytes
	}
	return append(batches, ids[start:])
}

// traceIDsIn is the `<traceIDColumn> IN (<ids>)` restriction phase B pushes
// onto a drain's leaf span scans.
func traceIDsIn(traceIDColumn string, ids []string) chplan.Expr {
	list := make([]chplan.Expr, len(ids))
	for i, id := range ids {
		list[i] = &chplan.LitString{V: id}
	}
	return &chplan.InList{Left: &chplan.ColumnRef{Name: traceIDColumn}, List: list}
}

// chooseTraces runs phaseA, returning the trace ids it chooses in rank
// order. A complemented choice (chplan.ChosenTraces with a Complement) runs
// as two statements: its Rank's choice, then, only when that leaves places
// free, the choice of the rest (ChosenTraces.Rest). Sent only then, the
// complement needs no gate, and a phase-A plan's recursive closures are read
// only when they answer something.
func (h *Handler) chooseTraces(ctx context.Context, phaseA chplan.Node) ([]string, error) {
	chosen, ok := phaseA.(*chplan.ChosenTraces)
	if !ok || chosen.Complement == nil {
		return h.runPhaseA(ctx, phaseA)
	}
	first, err := h.runPhaseA(ctx, chosen.Ranked())
	if err != nil {
		return nil, err
	}
	rest := chosen.Rest(first)
	if rest == nil {
		return first, nil
	}
	more, err := h.queryTraceIDs(ctx, rest, "search phase A complement")
	if err != nil {
		return nil, err
	}
	return append(first, more...), nil
}

// runPhaseA emits and runs a narrow ranking plan, returning the top-N on-disk
// TraceIds newest-first (min(Timestamp) DESC, TraceId ASC). It
// emits directly through chsql.Emit + Client.QueryStrings (bypassing
// wrap-projection + the optimizer) because the result is a bare list of trace
// ids, not a Sample stream — the same direct-emit pattern resolveTraceRoots
// uses. The spans table is threaded onto the emit context so the resource-
// bound gate verifies the closure's scans stay windowed.
//
// The traces SchemaStrategies are threaded here too (cerberus issue #3062)
// precisely because this bypasses the engine's entry points — the ones
// that duck-type h.lang against schemaStrategier and call
// chsql.WithSchemaStrategies automatically. Every other emit path in this
// package reaches them through h.Engine.QueryPlan and picks the
// strategies up for free; this hand-rolled direct-emit path is the
// exception the #2777 PR body's own risk note anticipated ("structural-
// join/nested-set emitters that may not route through the emitSelect
// chokepoint"), and a real chDB differential
// (TestTraceQL_JSONAttrStrategy_StructuralJoin_ChDB) caught it: the
// closure's own predicate against a JSON-typed span attribute column
// failed with ILLEGAL_TYPE_OF_ARGUMENT until this line was added — the
// narrow ranking query still evaluates every closure predicate (it is
// the SAME closure, just projecting fewer columns), so a JSON-typed
// attribute referenced anywhere in it needs the strategy exactly like
// phase B and the single-query path do.
func (h *Handler) runPhaseA(ctx context.Context, phaseA chplan.Node) ([]string, error) {
	return h.queryTraceIDs(ctx, phaseA, "search phase A")
}

// queryTraceIDs emits and runs plan, a plan that projects one trace-id column,
// and returns the ids it selects, the way runPhaseA documents. stage names the
// statement in a returned error.
func (h *Handler) queryTraceIDs(ctx context.Context, plan chplan.Node, stage string) ([]string, error) {
	ctx = chsql.WithSpansTable(ctx, h.Schema.SpansTable)
	ctx = chsql.WithSchemaStrategies(ctx, h.tracesStrategies(ctx))
	sql, args, physicalScans, err := chsql.EmitCounted(ctx, plan)
	if err != nil {
		// Mirror the engine's `emit:` wrapping so ClassifyErr maps this
		// to HTTP 500 like any other emit failure.
		return nil, fmt.Errorf("engine: emit: %s: %w", stage, err)
	}
	// This dispatch bypasses the engine, so it stamps the data-shard fan-out
	// weight itself: a structural join renders the spans table once per
	// closure arm (five to seven times for the committed shapes), and each
	// render is its own Distributed fan-out on a multi-data-shard deployment
	// (chclient.WithDataShardFanoutMultiplier's doc).
	ctx = chclient.WithDataShardFanoutMultiplier(ctx, physicalScans)
	ids, err := h.Client.QueryStrings(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("engine: execute: %s: %w", stage, err)
	}
	return ids, nil
}

// buildStructuralPhaseAPlan builds the narrow ranking plan over a lowered
// structural join: chosenTracesPlan over its narrowStructural clone, with no
// complement.
func buildStructuralPhaseAPlan(sj *chplan.StructuralJoin, s schema.Traces, limit int) chplan.Node {
	return chosenTracesPlan(narrowStructural(sj, s), nil, spanRowsRank(s), limit, nil)
}

// narrowStructural is a clone of the lowered structural join sj with the
// wide attribute columns dropped from the projection — the closure, R match,
// window, depth cap, and candidate prefilter are all preserved, so the set of
// matched R rows is IDENTICAL to the wide query's; only the projected columns
// differ.
func narrowStructural(sj *chplan.StructuralJoin, s schema.Traces) *chplan.StructuralJoin {
	narrow := chplan.CloneNode(sj).(*chplan.StructuralJoin)
	// Project only the ranking column. The three join keys are always emitted
	// by structuralProjectionFrags; ExtraProjectionColumns adds Timestamp so
	// min(Timestamp) resolves — and drops every wide map column the OOM came
	// from. Applied to EVERY structural join (chains are left-associative, so
	// the inner `A >> B` closure must be narrowed too, else phase A re-projects
	// the wide window on the inner hop).
	eachStructuralJoin(narrow, func(j *chplan.StructuralJoin) {
		j.ExtraProjectionColumns = []string{s.TimestampColumn}
	})
	return narrow
}

// narrowedStructuralTarget is narrowStructural of drained's split target
// (structuralTwoPhaseTarget), the drain lowering of a recursive structural
// search: the same relation over the widened window. Nil when drained has no
// such target.
func narrowedStructuralTarget(drained chplan.Node, s schema.Traces) chplan.Node {
	sj, ok := structuralTwoPhaseTarget(drained)
	if !ok {
		return nil
	}
	return narrowStructural(sj, s)
}

// chosenTracesPlan builds the phase-A plan choosing the limit traces a
// search answers with, over rank, its rows read over the request window: the
// newest of rank's traces, ranked by their earliest row's timestamp column
// (min DESC, TraceId ASC — the per-trace start toTraceSummaries computes,
// and the order sortSummariesStartDesc + TruncateSummaries keep). With
// complement, the same search's rows over the window widened by the maximum
// trace duration, and overlap, the request window's question, the places
// rank leaves are filled by the newest overlapping traces whose rows all lie
// outside the request window (chplan.ChosenTraces). It takes over complement,
// whose walks it confines to those traces.
func chosenTracesPlan(rank, complement chplan.Node, by rankColumns, limit int, overlap *chplan.TraceOverlap) *chplan.ChosenTraces {
	chosen := &chplan.ChosenTraces{
		Rank:            rank,
		TraceLimit:      int64(limit),
		TraceIDColumn:   by.traceID,
		TimestampColumn: by.timestamp,
	}
	if complement != nil && overlap != nil {
		chosen.Complement = complement
		chosen.Overlap = *overlap
		chosen.ConfineToOverlapping()
	}
	return chosen
}

// restrictStructural clones the lowered plan and stamps the phase-A top-N
// TraceIds onto every structural join in it as the closure's restriction, so
// phase B's wide fetch reads only those traces. The ids are the trace-id
// column's values exactly as phase A read them, so the restriction matches
// every stored id, including one shorter than the canonical 32 hex
// characters; a canonicalised spelling of a short stored id matches no row.
//
// externalEligible is h.ExternalTraceIDPush: when false (the pre-#2783
// default) every restriction is the literal splice, byte-identical to
// before. When true, restrictStructural ALSO checks useExternalTraceIDTable —
// only once BOTH hold does it stamp TraceIDExternalTable instead of
// TraceIDRestriction, and reports external=true so the caller
// (runTwoPhase) knows to attach the actual id rows via
// chclient.WithExternalTraceIDs. Returns the ids alongside the clone either
// way, since the caller needs them again for that attach.
func restrictStructural(plan chplan.Node, topN []string, externalEligible bool) (restricted chplan.Node, ids []string, external bool) {
	// Clone as a plain Node (not *StructuralJoin): the plan may be a span-row
	// Project wrapped over the join (decorateSpans over `… >> …`), in which case the
	// root is the Project and the join sits beneath it. eachStructuralJoin walks
	// into it either way, so the restriction is stamped whether the root is the
	// join or a wrapper over it.
	clone := chplan.CloneNode(plan)
	ids = topN
	external = externalEligible && useExternalTraceIDTable(ids)
	// Stamp EVERY structural join in the plan, not just the root: a chain
	// `A >> B >> C` is left-associative, so the root's Left is itself a
	// StructuralJoin (the inner `A >> B` closure). Restricting only the root
	// leaves the inner closure scanning + projecting the full window in both
	// phases (the exact OOM this fix removes). Every result trace is in the
	// top-N set, so confining an inner closure to those trace-ids is loss-free.
	joins := 0
	eachStructuralJoin(clone, func(sj *chplan.StructuralJoin) {
		joins++
		if external {
			sj.TraceIDExternalTable = externalTraceIDTableName
		} else {
			sj.TraceIDRestriction = ids
		}
	})
	// A plan with no structural join (a spanset operation's phase B) reads no
	// external table, so none is attached.
	return clone, ids, external && joins > 0
}

// eachStructuralJoin visits every StructuralJoin in n (root-first), so a
// left-associative chain's inner closures are reached, not just the root.
func eachStructuralJoin(n chplan.Node, fn func(*chplan.StructuralJoin)) {
	if n == nil {
		return
	}
	if sj, ok := n.(*chplan.StructuralJoin); ok {
		fn(sj)
	}
	for _, c := range n.Children() {
		eachStructuralJoin(c, fn)
	}
}

// rankColumns are the columns of a search plan's rows holding a row's trace
// id and the instant its trace is ranked by.
type rankColumns struct{ traceID, timestamp string }

// spanRowsRank is the rankColumns of span rows: the trace id and the span's
// own start.
func spanRowsRank(s schema.Traces) rankColumns {
	return rankColumns{traceID: s.TraceIDColumn, timestamp: s.TimestampColumn}
}

// rankOf is the rankColumns of plan's rows: a stage collapsing its spans
// (spansetAggregateRoot) carries each row's trace in TraceId and its
// earliest span start in TraceStartNs, the columns boundNewestTraces ranks
// it by; a span row is ranked as spanRowsRank.
func rankOf(plan chplan.Node, s schema.Traces) rankColumns {
	if spansetAggregateRoot(plan) != nil {
		return rankColumns{traceID: aggregateTraceIDCol, timestamp: traceStartNsCol}
	}
	return spanRowsRank(s)
}
