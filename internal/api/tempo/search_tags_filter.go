package tempo

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// This file implements the optional `q=<TraceQL>` narrowing filter on the
// tag discovery routes — both the tag-NAME pair (`/api/search/tags`,
// `/api/v2/search/tags`) and the tag-VALUE pair
// (`/api/search/tag/{name}/values`, `/api/v2/search/tag/{name}/values`) —
// and owns the one respect in which each pair's two halves differ: `q`
// belongs to V2 and not to V1.
//
// Grafana's tag autocomplete sends `q` as soon as the user has typed any
// part of a query: the point is to offer the keys that exist on the spans
// the query already selects rather than every key in the window. Without
// it cerberus answered the same unfiltered key set for every `q`, so the
// autocomplete list was wider than the data it was completing against
// (#1820).
//
// The value routes are where that gap bites hardest, and they were left
// out of #1820's fix (#1932). They back the VALUE half of the same
// dropdown — the completion the user is mid-way through typing — so the
// unfiltered answer there is both the largest set and the least relevant
// one: every value the key takes anywhere in the window, rather than the
// values it takes on the spans the query already selects.
//
// That is a V2 parameter on both pairs. On the name side, upstream
// Tempo's API reference lists `q` under "Search tags V2" only, and the V1
// name route drops it on the floor rather than
// rejecting it: modules/livestore/live_store.go's SearchTags forwards
// nothing but req.Scope into instance.SearchTagsV2, so the empty query
// yields no condition groups and every block answers with the unfiltered
// b.SearchTags. The same call also zeroes Start/End, and includeBlock
// treats a zero window as "every block". A V1 request therefore gets the
// whole window's key set back, with a 200, however narrow — or however
// malformed — its `q` was. Matching that is why V1 here neither parses nor
// validates the parameter.
//
// The narrowing is a predicate over the SPAN ROW, which is what makes one
// filter serve every discovery lookup. Each tag-name scope bucket already
// runs `SELECT DISTINCT <keys-of-column> FROM <spans> WHERE <window>`, and
// each tag-value lookup runs the same shape over one key's values, so `q`
// contributes one more conjunct to that WHERE in both cases. On the
// dynamic-attribute value lookup — whose outer SELECT sees only the
// exploded value column — the conjunct joins the INNER query, the one
// that still has the span row in scope. Nothing else about any lookup
// changes, so a request without `q` renders byte-identical SQL.

// TagsRoute names which of the four tag-discovery routes a lookup
// answers. The routes differ in exactly one respect — whether `q` is
// part of their contract — and TagsRoute.narrowingQuery is the single
// place that difference is expressed, so the HTTP and gRPC surfaces
// cannot drift on it, and neither can the name and value halves.
// Exported because the gRPC tag services select the route too.
type TagsRoute uint8

const (
	// TagsRouteV1 is `/api/search/tags` and its gRPC twin SearchTags,
	// whose contract carries no narrowing query.
	TagsRouteV1 TagsRoute = iota
	// TagsRouteV2 is `/api/v2/search/tags` and its gRPC twin
	// SearchTagsV2, the route that documents and honours `q`.
	TagsRouteV2
	// TagValuesRouteV1 is `/api/search/tag/{name}/values` and its gRPC
	// twin SearchTagValues. Like TagsRouteV1 it carries no narrowing
	// query.
	TagValuesRouteV1
	// TagValuesRouteV2 is `/api/v2/search/tag/{name}/values` and its
	// gRPC twin SearchTagValuesV2 — the value-side route that documents
	// and honours `q`.
	TagValuesRouteV2
)

// narrowingQuery returns the TraceQL query this route filters its
// lookups by, given whatever the client sent. On the two V2 routes that
// is the client's query verbatim; on the two V1 routes it is always
// empty, because `q` is not part of the V1 contract and upstream ignores
// it there.
//
// The value side is asymmetric for the same reason the name side is, and
// upstream's own code is where that shows: `q` is parsed for both value
// routes by one shared parser (pkg/api/search_tags.go's
// parseSearchTagValuesRequest — its enforceTraceQL flag validates the
// TAG NAME, not the query) and even re-emitted onto the sub-requests, so
// it physically reaches the queriers on V1. It then dies at every leaf.
// The V1 executors take a bare tag name and have nowhere to put a
// filter — modules/livestore/instance_search.go's SearchTagValues calls
// block.SearchTagValues(ctx, tagName, …), and the backend-block leg in
// modules/querier/querier.go reaches tempodb's block.SearchTagValues the
// same way — while only the V2 executors run
// traceql.ExtractConditionGroups(req.Query, …) and take the filtered
// ExecuteTagValues path. Upstream's API reference documents `q` under
// "Search tag values V2" only, and matching that is why V1 here never
// reaches the parser.
func (rt TagsRoute) narrowingQuery(raw string) string {
	if rt == TagsRouteV2 || rt == TagValuesRouteV2 {
		return raw
	}
	return ""
}

// tagQueryFilter turns the raw `q` query parameter into the extra WHERE
// conjunct a tag-NAME lookup runs under (tagNarrowingOf, with no tag). An
// empty `q`, and any `q` at all on a V1 route, which does not take one,
// yields a nil Frag, and a nil Frag adds no clause, so those requests are
// unchanged down to the rendered SQL. Routing the parameter through
// TagsRoute here rather than at the call sites is what keeps a V1 caller
// from ever reaching the parser: upstream answers a malformed V1 `q` with a
// 200 and the unfiltered key set, and a route that parsed it would answer
// 400 instead.
func (h *Handler) tagQueryFilter(ctx context.Context, route TagsRoute, raw string, start, end time.Time) (chsql.Frag, error) {
	n, err := h.tagNarrowingOf(ctx, route, raw, nil, start, end)
	return n.filter, err
}

// tagNarrowing is what a tag-discovery request's `q` narrows its lookup to.
type tagNarrowing struct {
	// filter is the span-row predicate the lookup reads under; nil narrows
	// nothing.
	filter chsql.Frag
	// literals are the values a tag-VALUE request answers without reading
	// them: the literal of each condition group that compares the requested
	// tag for equality.
	literals []string
	// skipLookup is set when every condition group is such a group, so the
	// values are the literals alone, or when the window overlaps no trace,
	// so the values are none.
	skipLookup bool
}

// tagNarrowingOf derives a discovery lookup's narrowing from `q` the way
// reference Tempo does (traceql.ExtractConditionGroups, then
// Engine.ExecuteTagValues / ExecuteTagNames and vparquet's FetchTagValues /
// FetchTagNames). `q` is reduced to condition groups: one per combination of
// its first spanset filter's OR branches, each the conditions its
// comparisons hand the fetch layer. A span qualifies when it satisfies every
// condition of one group, so the filter is the disjunction of the groups'
// conjunctions. A query that yields no group narrows nothing, and so does a
// group with a condition on an unscoped attribute, which the storage layer
// answers with the unfiltered set, or a group whose only conditions are on
// IDs or start times, which it does not read (unreadTagCondition). A query
// whose OR branches expand past traceql.MaxConditionGroups is a client
// error. One whose groups count past it twice over for an unscoped
// requested tag fails as reference Tempo's querier fails it
// (Engine.ExecuteTagValues), with an error its frontend answers as an
// internal error (querierError).
//
// On a tag-VALUE request, tag is the requested tag. When a literal can stand
// for its stored values (literalAnswersTag), a group holding an equality
// between that tag and a literal answers the literal without a lookup and
// leaves the filter; the lookup runs only for the other groups. Reference
// Tempo answers those literals, and fails the unscoped tag's lookup past
// the cap, only from a block the request searches, so over a window that
// overlaps no trace the narrowing answers nothing (windowHoldsSpans).
func (h *Handler) tagNarrowingOf(ctx context.Context, route TagsRoute, raw string, tag *traceql.Attribute, start, end time.Time) (tagNarrowing, error) {
	raw = route.narrowingQuery(raw)
	if raw == "" {
		return tagNarrowing{}, nil
	}
	groups, err := traceql.ExtractConditionGroups(raw)
	if err != nil {
		return tagNarrowing{}, fmt.Errorf("%w: %w", errParseStage, err)
	}
	if groups.Len() == 0 {
		return tagNarrowing{}, nil
	}
	reads := readsOf(groups, tag)
	var n tagNarrowing
	// looked are the groups the lookup reads under: those no literal answers.
	looked := make([]int, 0, groups.Len())
	for i := range groups.Len() {
		if literal, ok := reads.literal(groups, i); ok {
			n.literals = append(n.literals, literal)
			continue
		}
		looked = append(looked, i)
	}
	// An unscoped requested tag is looked up under both scopes, each group
	// once per scope, so its groups count twice against the cap. Reference
	// Tempo checks this in its querier, past the frontend's check of the
	// query itself, and passes the error up with no status.
	pastCap := tag != nil && tag.Unscoped() && len(looked)*unscopedTagScopes > traceql.MaxConditionGroups
	// Reference Tempo answers the literals, and fails a lookup past the cap,
	// in Engine.ExecuteTagValues, which runs once per block the request
	// searches: over a window that overlaps no trace it does neither, and
	// the answer is empty. Where a lookup runs for other groups, the values it
	// reads settle that instead (withLiterals).
	if pastCap || (len(n.literals) > 0 && len(looked) == 0) {
		holds, err := h.windowHoldsSpans(ctx, start, end)
		if err != nil {
			return tagNarrowing{}, err
		}
		if !holds {
			return tagNarrowing{skipLookup: true}, nil
		}
	}
	if pastCap {
		return tagNarrowing{}, &querierError{traceql.TooManyConditionGroupsError()}
	}
	if len(looked) == 0 {
		n.skipLookup = true
		return n, nil
	}
	// A group left with no condition the storage layer reads matches every
	// span, and one with a condition on an unscoped attribute is answered
	// unfiltered: either narrows nothing.
	for _, i := range looked {
		if !reads.readsAny(groups, i) || reads.readsUnscoped(groups, i) {
			return n, nil
		}
	}
	// The groups already are the conditions the storage layer reads, so the
	// query that joins them lowers without the search path's fetch-layer
	// restriction.
	lowerCtx := traceql_lower.WithTagValuesFilter(traceql_lower.WithSearchWindow(ctx, start, end))
	plan, err := traceql_lower.Lower(lowerCtx, conditionGroupsQuery(reads.shared(groups), reads.own(groups, looked)), h.Schema)
	if err != nil {
		return n, nil
	}
	pred, ok := spanRowPredicate(plan)
	if !ok {
		return n, nil
	}
	// A trace-scoped intrinsic compared with a literal lowers to a membership
	// subquery over the spans table; it reads the request window widened by
	// the maximum trace duration, as the search path's per-trace subqueries do.
	traceql_lower.BoundPerTraceCohorts(pred, start, end, h.Schema)
	n.filter, err = spanPredicateFrag(pred)
	return n, err
}

// windowHoldsSpans reports whether the window a tag-values lookup reads, from
// start and to end (a zero bound leaving that side open), holds a trace: one
// whose extent overlaps it. It stands for whether reference Tempo has a block
// to search, which answers the literals and fails a lookup past the
// condition-group cap: Tempo runs Engine.ExecuteTagValues once per block
// whose time range overlaps the window (modules/livestore/instance_search.go
// includeBlock, and the frontend's block jobs), and only its live store when
// either bound is zero (the frontend's tag sharder). Cerberus stores spans,
// not blocks, so it asks the question a search asks of a trace before it
// evaluates it (chplan.TraceOverlap): a block's time range spans the traces
// it holds, so a window that overlaps a trace held whole by one block lies
// inside that block's range. A window that falls between two traces of one
// block, and overlaps neither, is searched by Tempo and holds no trace here,
// and a window that overlaps a trace split across blocks may miss each of
// their ranges; which blocks a window overlaps depends on how Tempo cut and
// compacted them, which no span records.
//
// A span starting in the window settles it (the first probe). Otherwise a
// trace overlaps the window only through a span starting before it — its
// earliest span starts at or before the window's end and none starts inside
// it — so the second probe reads the extents of the traces with a span
// starting before the window, over the window widened by the maximum trace
// duration (traceql.SearchOverlap).
func (h *Handler) windowHoldsSpans(ctx context.Context, start, end time.Time) (bool, error) {
	sb := chsql.NewQuery().
		Select(chsql.Call("toString", chsql.Col(h.Schema.TimestampColumn))).
		From(chsql.PhysicalTable(h.Schema.SpansTable)).
		WithSchemaStrategies(h.tracesStrategies(ctx)).
		Limit(1)
	if !start.IsZero() {
		sb.Where(tempoTimeGteFrag(h.Schema.TimestampColumn, start))
	}
	if !end.IsZero() {
		sb.Where(tempoTimeLteFrag(h.Schema.TimestampColumn, end))
	}
	sqlStr, args, physicalScans := sb.BuildCounted()
	rows, err := h.Client.QueryStrings(chclient.WithDataShardFanoutMultiplier(ctx, physicalScans), sqlStr, args...)
	if err != nil || len(rows) > 0 || start.IsZero() {
		return len(rows) > 0, err
	}
	overlap := traceql_lower.SearchOverlap(traceql_lower.WithSearchWindow(ctx, start, end), h.Schema)
	before := &chplan.Filter{
		Input: traceql_lower.SpanScan(h.Schema),
		Predicate: &chplan.Binary{
			Op:    chplan.OpAnd,
			Left:  chplan.TimestampBound(chplan.OpGe, time.Unix(0, overlap.TraceStartNano), h.Schema.TimestampColumn),
			Right: chplan.TimestampBound(chplan.OpLt, start, h.Schema.TimestampColumn),
		},
	}
	probe := &chplan.Limit{Input: overlap.Of(before, h.Schema.TraceIDColumn).Subquery, Count: 1}
	ids, err := h.queryTraceIDs(ctx, probe, "tag values window probe")
	return len(ids) > 0, err
}

// withLiterals adds the narrowing's literals to the values a lookup read.
// Reference Tempo answers a literal only from a block the request searches.
// windowed reports whether looked was read from the request window, so that
// a value in it proves a trace overlaps the window; the tag catalog's values are
// read from all of the data and prove nothing about the window. Otherwise
// windowHoldsSpans decides. tagNarrowingOf has already decided for a
// narrowing that skips the lookup.
func (h *Handler) withLiterals(ctx context.Context, n tagNarrowing, looked []string, windowed bool, start, end time.Time) ([]string, error) {
	if len(n.literals) == 0 || n.skipLookup || (windowed && len(looked) > 0) {
		return sortedUnique(append(looked, n.literals...)), nil
	}
	holds, err := h.windowHoldsSpans(ctx, start, end)
	if err != nil {
		return nil, err
	}
	if !holds {
		return sortedUnique(looked), nil
	}
	return sortedUnique(append(looked, n.literals...)), nil
}

// unscopedTagScopes is the number of scopes an unscoped requested tag is
// looked up under: span and resource.
const unscopedTagScopes = 2

// unreadTagCondition reports whether a condition on intrinsic is one the
// storage layer skips when it narrows tag discovery: span and trace IDs and
// start times (vparquet's autocomplete iterators), which it does not fetch.
func unreadTagCondition(intrinsic traceql.Intrinsic) bool {
	return unreadTagIntrinsics[intrinsic]
}

// unreadTagIntrinsics are the intrinsics unreadTagCondition reports.
var unreadTagIntrinsics = map[traceql.Intrinsic]bool{
	traceql.IntrinsicSpanID:         true,
	traceql.IntrinsicSpanStartTime:  true,
	traceql.IntrinsicTraceID:        true,
	traceql.IntrinsicTraceStartTime: true,
}

// literalAnswersTag reports whether a literal compared with tag can stand in
// for the values a lookup of tag reads: an attribute, whose map stores the
// literal's text, or the span name or status message, stored as the text
// they compare with. A kind, status or duration is stored in a form of its
// own (`Server`, `Error`, nanoseconds), and the lookup is what renders it
// consistently, so a group naming one narrows the lookup instead.
func literalAnswersTag(tag traceql.Attribute) bool {
	switch tag.Intrinsic {
	case traceql.IntrinsicNone, traceql.IntrinsicName, traceql.IntrinsicStatusMessage:
		return true
	}
	return false
}

// branchReads is what a tag lookup reads of one branch of a part of a
// query's condition groups (traceql.ConditionPart).
type branchReads struct {
	// read are the branch's conditions the storage layer reads: all but
	// those on IDs and start times (unreadTagCondition).
	read []traceql.FetchCondition
	// unscoped reports whether one of read is on an unscoped attribute.
	unscoped bool
	// literal is the index among the branch's conditions of the first that
	// compares the requested tag with a literal for equality, when such a
	// literal answers the tag (literalAnswersTag), and -1 otherwise.
	literal int
}

// groupReads is what a tag lookup reads of each branch of each part of a
// query's condition groups, by part and then by branch. Each branch is read
// once, however many groups hold it.
type groupReads [][]branchReads

// readsOf reads the branches of groups for a lookup of tag, nil for a
// tag-name lookup.
func readsOf(groups traceql.ConditionGroups, tag *traceql.Attribute) groupReads {
	answers := tag != nil && literalAnswersTag(*tag)
	parts := groups.Parts()
	reads := make(groupReads, len(parts))
	for p, part := range parts {
		reads[p] = make([]branchReads, len(part.Branches))
		for b, conds := range part.Branches {
			r := branchReads{literal: -1}
			if answers {
				r.literal = slices.IndexFunc(conds, func(c traceql.FetchCondition) bool {
					return c.Op == traceql.OpEqual && c.Attribute.SameField(*tag)
				})
			}
			r.read = slices.DeleteFunc(slices.Clone(conds), func(c traceql.FetchCondition) bool {
				return unreadTagCondition(c.Attribute.Intrinsic)
			})
			r.unscoped = slices.ContainsFunc(r.read, func(c traceql.FetchCondition) bool { return c.Attribute.Unscoped() })
			reads[p][b] = r
		}
	}
	return reads
}

// literal returns the literal of group i's first condition, in order, that
// compares the requested tag with a literal for equality, which answers the
// group, and whether it holds one.
func (r groupReads) literal(groups traceql.ConditionGroups, i int) (string, bool) {
	for p, part := range groups.Parts() {
		b := groups.Branch(i, part)
		if k := r[p][b].literal; k >= 0 {
			return part.Branches[b][k].Operand.EncodeToString(false), true
		}
	}
	return "", false
}

// readsAny reports whether the lookup reads a condition of group i.
func (r groupReads) readsAny(groups traceql.ConditionGroups, i int) bool {
	for p, part := range groups.Parts() {
		if len(r[p][groups.Branch(i, part)].read) > 0 {
			return true
		}
	}
	return false
}

// readsUnscoped reports whether the lookup reads a condition of group i on
// an unscoped attribute.
func (r groupReads) readsUnscoped(groups traceql.ConditionGroups, i int) bool {
	for p, part := range groups.Parts() {
		if r[p][groups.Branch(i, part)].unscoped {
			return true
		}
	}
	return false
}

// shared returns the conditions read of the parts every group holds, in
// order: those of the query's AND operations.
func (r groupReads) shared(groups traceql.ConditionGroups) []traceql.FetchCondition {
	var conds []traceql.FetchCondition
	for p, part := range groups.Parts() {
		if len(part.Branches) == 1 {
			conds = append(conds, r[p][0].read...)
		}
	}
	return conds
}

// own returns, for each of the groups looked, the conditions read of the
// branches it holds of the parts that vary between groups, in order.
func (r groupReads) own(groups traceql.ConditionGroups, looked []int) [][]traceql.FetchCondition {
	out := make([][]traceql.FetchCondition, len(looked))
	for k, i := range looked {
		for p, part := range groups.Parts() {
			if len(part.Branches) > 1 {
				out[k] = append(out[k], r[p][groups.Branch(i, part)].read...)
			}
		}
	}
	return out
}

// conditionGroupsQuery is the spanset filter a span satisfies when it
// satisfies every condition of one of the groups: the conditions every group
// holds, shared, each once, joined with the disjunction of the conjunctions
// of the conditions each group holds of its own, own. A group holding none of
// its own makes the disjunction true, and it is left out. A condition is
// its attribute compared with its literal, or its existence test.
func conditionGroupsQuery(shared []traceql.FetchCondition, own [][]traceql.FetchCondition) *traceql.RootExpr {
	var disjunction traceql.FieldExpression
	for _, g := range own {
		conjunction := conditionsConjunction(g)
		if conjunction == nil {
			disjunction = nil
			break
		}
		disjunction = joinWith(traceql.OpOr, disjunction, conjunction)
	}
	filter := conditionsConjunction(shared)
	if disjunction != nil {
		filter = joinWith(traceql.OpAnd, filter, disjunction)
	}
	return &traceql.RootExpr{Pipeline: traceql.Pipeline{Elements: []traceql.PipelineElement{
		&traceql.SpansetFilter{Expression: filter},
	}}}
}

// conditionsConjunction is the conjunction of conds, nil when there are
// none.
func conditionsConjunction(conds []traceql.FetchCondition) traceql.FieldExpression {
	var conjunction traceql.FieldExpression
	for _, c := range conds {
		var e traceql.FieldExpression = &traceql.BinaryOperation{Op: c.Op, LHS: c.Attribute, RHS: c.Operand}
		if c.Op == traceql.OpExists || c.Op == traceql.OpNotExists {
			e = traceql.UnaryOperation{Op: c.Op, Expression: c.Attribute}
		}
		conjunction = joinWith(traceql.OpAnd, conjunction, e)
	}
	return conjunction
}

// joinWith returns e joined onto acc by op, or e when acc is nil.
func joinWith(op traceql.Operator, acc, e traceql.FieldExpression) traceql.FieldExpression {
	if acc == nil {
		return e
	}
	return &traceql.BinaryOperation{Op: op, LHS: acc, RHS: e}
}

// spanRowPredicate extracts the span-row predicate from a lowered plain
// search plan. The plain-search lowering is `Filter(Scan)`, optionally
// under a `Project` when the query carries a `select(...)` clause — the
// projection names which columns come back, which a key lookup does not
// care about, so it is peeled.
//
// Anything else reports false: its matching spans are not describable by
// a predicate over one row.
func spanRowPredicate(plan chplan.Node) (chplan.Expr, bool) {
	for {
		switch n := plan.(type) {
		case *chplan.Project:
			plan = n.Input
		case *chplan.Filter:
			if _, ok := n.Input.(*chplan.Scan); !ok {
				return nil, false
			}
			return n.Predicate, true
		default:
			return nil, false
		}
	}
}

// spanPredicateFrag adapts a lowered chplan.Expr to the typed chsql.Frag a
// QueryBuilder slot takes, so the predicate composes with the window
// conjuncts through the same API rather than being rendered to a string
// and spliced.
//
// The render happens twice on purpose. QueryBuilder.Build drops the
// builder's first-error state (subquerySQL, its error-propagating
// counterpart, is unexported), so a predicate the emitter cannot render
// would otherwise reach ClickHouse as truncated SQL. Rendering it once
// into a throwaway Builder turns that into an error the handler can answer
// with, and guarantees the Frag below cannot be the one that fails.
func spanPredicateFrag(pred chplan.Expr) (chsql.Frag, error) {
	if err := chsql.NewBuilder().Expr(pred); err != nil {
		return nil, fmt.Errorf("%w: %w", errLowerStage, err)
	}
	return func(b *chsql.Builder) { _ = b.Expr(pred) }, nil
}
