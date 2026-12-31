package chplan

import (
	"fmt"
	"slices"
)

// CloneNode returns a deep copy of n: a fresh tree that shares no mutable
// state (no node pointer, no Expr pointer, no slice backing array) with the
// original. Mutating the returned tree — including any windowed bound, any
// GroupBy/Projection slice element, or any embedded ScalarSubquery.Input —
// leaves n and every node/expr reachable from it byte-identical.
//
// CloneNode is exhaustive over every concrete Node type: its switch, then
// cloneRangeNode's, then cloneCompositeNode's, form one chain whose final
// default panics rather than silently aliasing. That exhaustiveness backs
// the solver's slicing path: ReanchorRange CLONES the O(spine-depth) re-
// gridded spine nodes and SHARES the immutable off-spine subtree across the K
// shards (a copy-on-write view, sound under the no-mutate-after-slice
// contract); CloneNode is the fallback the slicer uses to deep-copy a subtree
// when it genuinely must mutate it in isolation (e.g. the GUARDRAIL B
// nested-subquery descend, where an off-spine subtree carries its own window
// that must be zeroed). When a new Node type is added, this switch and
// TestCloneNodeExhaustive in clone_test.go fail in lock-step, forcing the
// author to extend the copy.
//
// Every arm starts from `c := *v` and then deep-copies the mutable fields,
// never from a fresh composite literal enumerating the fields it knows about.
// That shape is load-bearing, not stylistic: a literal silently DROPS any
// field added to the struct later, and the drop is invisible — the clone still
// type-checks, still executes, and merely answers a different question than the
// original. `Aggregate.Having` was lost that way, which disarmed the
// duplicate-labelset and info()-conflicting-label aborts on every sharded
// (route B) plan while the single-shot plan kept them. With `c := *v` a new
// field is carried by default, and the worst a missing deep-copy line can cost
// is aliasing — which the isolation tests in clone_test.go do catch.
//
// CloneNode does NOT re-anchor anything — it is a pure copy. ReanchorRange
// composes the copy with the grid rewrite.
func CloneNode(n Node) Node {
	if n == nil {
		return nil
	}
	switch v := n.(type) {
	case *Scan:
		c := *v
		c.UnionTables = cloneStrings(v.UnionTables)
		c.Columns = cloneStrings(v.Columns)
		c.Roles = append([]Column(nil), v.Roles...)
		return &c
	case *Filter:
		c := *v
		c.Input = CloneNode(v.Input)
		c.Predicate = cloneExpr(v.Predicate)
		return &c
	case *TraceLookupFilter:
		c := *v
		c.Input = CloneNode(v.Input)
		c.Lookups = cloneNodes(v.Lookups)
		c.Predicate = cloneExpr(v.Predicate)
		return &c
	case *SearchTraceLimit:
		c := *v
		c.Input = CloneNode(v.Input)
		c.Rank = CloneNode(v.Rank)
		c.Complement = CloneNode(v.Complement)
		return &c
	case *ChosenTraces:
		c := *v
		c.Rank = CloneNode(v.Rank)
		c.Complement = CloneNode(v.Complement)
		c.Chosen = slices.Clone(v.Chosen)
		c.Overlapping = cloneExpr(v.Overlapping)
		return &c
	case *Project:
		c := *v
		c.Input = CloneNode(v.Input)
		c.Projections = cloneProjections(v.Projections)
		c.Roles = append([]Column(nil), v.Roles...)
		c.Replacements = cloneProjections(v.Replacements)
		return &c
	case *Aggregate:
		c := *v
		c.Input = CloneNode(v.Input)
		c.GroupBy = cloneExprs(v.GroupBy)
		c.GroupByAliases = cloneStrings(v.GroupByAliases)
		c.Roles = append([]Column(nil), v.Roles...)
		c.AggFuncs = cloneAggFuncs(v.AggFuncs)
		c.Having = cloneExpr(v.Having)
		return &c
	case *AbsentOverTime:
		c := *v
		c.Input = CloneNode(v.Input)
		c.SynthLabels = cloneSynthLabels(v.SynthLabels)
		return &c
	case *TopK:
		c := *v
		c.Input = CloneNode(v.Input)
		c.KExpr = CloneNode(v.KExpr)
		c.By = cloneExprs(v.By)
		c.SortExpr = cloneExpr(v.SortExpr)
		c.TieKeys = cloneExprs(v.TieKeys)
		c.Columns = cloneStrings(v.Columns)
		return &c
	case *Limit:
		c := *v
		c.Input = CloneNode(v.Input)
		return &c
	case *OrderBy:
		c := *v
		c.Input = CloneNode(v.Input)
		c.Keys = cloneOrderKeys(v.Keys)
		return &c
	case *OneRow:
		c := *v
		return &c
	case *UnionAll:
		return cloneUnionAll(v)
	default:
		return cloneRangeNode(n)
	}
}

// cloneRangeNode deep-copies the windowed / gridded Node family — the range
// selectors and the step grid they resample onto. Split out of CloneNode so
// each type switch stays within the funlen budget; its default hands the
// remaining kinds to cloneCompositeNode, so the three switches form one
// exhaustive chain with a single panic at its end.
func cloneRangeNode(n Node) Node {
	switch v := n.(type) {
	case *RangeWindow:
		c := *v
		c.Input = CloneNode(v.Input)
		// DeltaPrefixAggregateInput is nil (the common case) for any
		// RangeWindow the DELTA-prefix mechanism hasn't populated; CloneNode
		// returns nil for a nil Node so this stays a no-op then, same as
		// Input would if it were ever nil.
		c.DeltaPrefixAggregateInput = CloneNode(v.DeltaPrefixAggregateInput)
		// DownsampleTierInput mirrors DeltaPrefixAggregateInput's own nil
		// handling immediately above (cerberus issue #2751).
		c.DownsampleTierInput = CloneNode(v.DownsampleTierInput)
		c.GroupBy = cloneExprs(v.GroupBy)
		c.Scalars = cloneFloats(v.Scalars)
		c.ScalarExprs = cloneExprs(v.ScalarExprs)
		c.PredictLinearInterceptShift = CloneExpr(v.PredictLinearInterceptShift)
		// RangeWindowVariant holds only value fields, so a slice copy
		// fully detaches the clone's arms from the original's.
		c.Variants = slices.Clone(v.Variants)
		c.SeriesKey = v.SeriesKey.Clone()
		// InstantScanBounded is a bool — copied by the `c := *v` above.
		return &c
	case *RangeWindowGridNative:
		c := *v
		c.Input = CloneNode(v.Input)
		c.GroupBy = cloneExprs(v.GroupBy)
		c.Recollapse = cloneProjections(v.Recollapse)
		c.Scalars = cloneFloats(v.Scalars)
		c.SeriesKey = v.SeriesKey.Clone()
		return &c
	case *RangeWindowGridNativeVectorAgg:
		c := *v
		c.Input = CloneNode(v.Input)
		c.GroupBy = cloneExprs(v.GroupBy)
		c.GroupByAliases = cloneStrings(v.GroupByAliases)
		return &c
	case *RangeLWR:
		c := *v
		c.Input = CloneNode(v.Input)
		return &c
	case *RangeWindowStaleResample:
		c := *v
		c.Input = CloneNode(v.Input)
		c.MergeName = cloneExpr(v.MergeName)
		c.SeriesKey = v.SeriesKey.Clone()
		return &c
	case *RangeWindowGridNativeInstant:
		c := *v
		c.Input = CloneNode(v.Input)
		c.GroupBy = cloneExprs(v.GroupBy)
		c.Scalars = cloneFloats(v.Scalars)
		return &c
	case *RangeBucketFanout:
		c := *v
		c.Input = CloneNode(v.Input)
		c.GroupBy = cloneExprs(v.GroupBy)
		c.GroupByAliases = cloneStrings(v.GroupByAliases)
		c.AggFuncs = cloneAggFuncs(v.AggFuncs)
		return &c
	case *RangeBucketGridNative:
		c := *v
		c.Input = CloneNode(v.Input)
		c.GroupBy = cloneExprs(v.GroupBy)
		c.GroupByAliases = cloneStrings(v.GroupByAliases)
		return &c
	case *StepGrid:
		c := *v
		return &c
	default:
		return cloneCompositeNode(n)
	}
}

// cloneCompositeNode deep-copies the join / set-op / histogram / metrics /
// trace Node families. Split out of CloneNode so each type switch stays within
// the funlen budget; together the three functions remain exhaustive over every
// planNode() implementer — the TestCloneNodeExhaustive lock-step guard proves
// no kind is missed, and the default below still panics on an unknown type so a
// new kind cannot silently alias into a re-anchored shard plan.
func cloneCompositeNode(n Node) Node {
	switch v := n.(type) {
	case *CrossJoin:
		c := *v
		c.Left = CloneNode(v.Left)
		c.Right = CloneNode(v.Right)
		return &c
	case *SetOperation:
		c := *v
		c.Left = CloneNode(v.Left)
		c.Right = CloneNode(v.Right)
		return &c
	case *StructuralJoin:
		c := *v
		c.Left = CloneNode(v.Left)
		c.Right = CloneNode(v.Right)
		c.ExtraProjectionColumns = cloneStrings(v.ExtraProjectionColumns)
		c.TraceIDRestriction = cloneStrings(v.TraceIDRestriction)
		c.AnswerTraces = cloneExpr(v.AnswerTraces)
		return &c
	case *VectorJoin:
		c := *v
		c.Left = CloneNode(v.Left)
		c.Right = CloneNode(v.Right)
		c.Match.Labels = cloneStrings(v.Match.Labels)
		c.Match.Names.Wire = cloneExpr(v.Match.Names.Wire)
		c.Include = cloneStrings(v.Include)
		return &c
	case *HistogramVectorJoin:
		c := *v
		c.Left = CloneNode(v.Left)
		c.Right = CloneNode(v.Right)
		c.Match.Labels = cloneStrings(v.Match.Labels)
		c.Match.Names.Wire = cloneExpr(v.Match.Names.Wire)
		c.Include = cloneStrings(v.Include)
		return &c
	case *HistogramFloatVectorJoin:
		c := *v
		c.Left = CloneNode(v.Left)
		c.Right = CloneNode(v.Right)
		c.Match.Labels = cloneStrings(v.Match.Labels)
		c.Match.Names.Wire = cloneExpr(v.Match.Names.Wire)
		c.Include = cloneStrings(v.Include)
		return &c
	case *MixedVectorJoin:
		c := *v
		c.Left = CloneNode(v.Left)
		c.Right = CloneNode(v.Right)
		c.Match.Labels = cloneStrings(v.Match.Labels)
		c.Match.Names.Wire = cloneExpr(v.Match.Names.Wire)
		c.Include = cloneStrings(v.Include)
		return &c
	case *VectorSetOp:
		c := *v
		c.Left = CloneNode(v.Left)
		c.Right = CloneNode(v.Right)
		c.Match.Labels = cloneStrings(v.Match.Labels)
		c.Match.Names.Wire = cloneExpr(v.Match.Names.Wire)
		return &c
	case *InfoJoin:
		return cloneInfoJoin(v)
	case *NaryVectorSetOp:
		return cloneNaryVectorSetOp(v)
	case *MetricsAggregate:
		return cloneMetricsAggregate(v)
	case *MetricsCompare:
		return cloneMetricsCompare(v)
	case *MetricsHistogramOverTime:
		return cloneMetricsHistogramOverTime(v)
	case *MetricsSecondStage:
		c := *v
		c.Input = CloneNode(v.Input)
		c.PartitionBy = cloneStrings(v.PartitionBy)
		return &c
	case *NestedSetAnnotate:
		c := *v
		c.Input = CloneNode(v.Input)
		c.AnswerTraces = cloneExpr(v.AnswerTraces)
		return &c
	default:
		return cloneHistogramNode(n)
	}
}

func cloneHistogramNode(n Node) Node {
	switch v := n.(type) {
	case *HistogramQuantile:
		return cloneHistogramQuantile(v)
	case *HistogramQuantileNative:
		return cloneHistogramQuantileNative(v)
	case *HistogramQuantiles:
		return cloneHistogramQuantiles(v)
	case *HistogramQuantilesNative:
		return cloneHistogramQuantilesNative(v)
	case *HistogramProjection:
		return cloneHistogramProjection(v)
	default:
		panic(fmt.Sprintf("chplan.CloneNode: unhandled Node type %T — extend the switch in clone.go", n))
	}
}

// cloneNaryVectorSetOp deep-copies a linearised N-ary vector set-op node,
// cloning every arm and the match-modifier label slice. Split out of
// cloneCompositeNode so that switch stays within the funlen budget.
func cloneNaryVectorSetOp(v *NaryVectorSetOp) Node {
	c := *v
	c.Arms = make([]Node, len(v.Arms))
	for i, arm := range v.Arms {
		c.Arms[i] = CloneNode(arm)
	}
	c.Match.Labels = cloneStrings(v.Match.Labels)
	c.Match.Names.Wire = cloneExpr(v.Match.Names.Wire)
	return &c
}

// cloneUnionAll deep-copies a UnionAll, cloning its arms and its optional
// series key. Split out of CloneNode so that switch stays within the funlen
// budget.
func cloneUnionAll(v *UnionAll) Node {
	c := *v
	c.Inputs = cloneNodes(v.Inputs)
	c.SeriesKey = v.SeriesKey.Clone()
	return &c
}

// cloneInfoJoin deep-copies an info() label-enrichment join, cloning both
// plan inputs and the identity / data label slices. Split out of
// cloneCompositeNode so that switch stays within the funlen budget.
func cloneInfoJoin(v *InfoJoin) Node {
	c := *v
	c.Input = CloneNode(v.Input)
	c.Info = CloneNode(v.Info)
	c.IdentityLabels = cloneStrings(v.IdentityLabels)
	c.DataLabels = cloneStrings(v.DataLabels)
	return &c
}

// cloneHistogramQuantile deep-copies a classic-histogram quantile node.
// Split out of cloneCompositeNode so that switch stays within the funlen
// budget.
func cloneHistogramQuantile(v *HistogramQuantile) Node {
	c := *v
	c.Input = CloneNode(v.Input)
	c.PhiExpr = cloneExpr(v.PhiExpr)
	if v.Fraction != nil {
		c.Fraction = &HistogramFraction{Lower: cloneExpr(v.Fraction.Lower), Upper: cloneExpr(v.Fraction.Upper)}
	}
	c.GroupBy = cloneExprs(v.GroupBy)
	c.GroupByAliases = cloneStrings(v.GroupByAliases)
	return &c
}

// cloneHistogramQuantileNative deep-copies a native-histogram quantile node.
// Split out of cloneCompositeNode so that switch stays within the funlen
// budget.
func cloneHistogramQuantileNative(v *HistogramQuantileNative) Node {
	c := *v
	c.Input = CloneNode(v.Input)
	c.PhiExpr = cloneExpr(v.PhiExpr)
	c.GroupBy = cloneExprs(v.GroupBy)
	c.GroupByAliases = cloneStrings(v.GroupByAliases)
	return &c
}

func cloneHistogramQuantiles(v *HistogramQuantiles) Node {
	c := *v
	if v.Histogram != nil {
		c.Histogram = cloneHistogramQuantile(v.Histogram).(*HistogramQuantile)
	}
	c.Levels = append([]HistogramQuantileLevel(nil), v.Levels...)
	return &c
}

func cloneHistogramQuantilesNative(v *HistogramQuantilesNative) Node {
	c := *v
	if v.Histogram != nil {
		c.Histogram = cloneHistogramQuantileNative(v.Histogram).(*HistogramQuantileNative)
	}
	c.Levels = append([]HistogramQuantileLevel(nil), v.Levels...)
	return &c
}

// cloneHistogramProjection deep-copies a native-histogram bucket-column
// projection node. Split out of cloneCompositeNode so that switch stays
// within the funlen budget.
func cloneHistogramProjection(v *HistogramProjection) Node {
	c := *v
	c.Input = CloneNode(v.Input)
	c.GroupBy = cloneExprs(v.GroupBy)
	c.GroupByAliases = cloneStrings(v.GroupByAliases)
	return &c
}

// cloneMetricsAggregate deep-copies a TraceQL metrics aggregate node, cloning
// its attribute expr, group-by exprs/aliases/display-names, quantile slice,
// and inner plan. Split out of cloneCompositeNode so that switch stays within
// the funlen budget.
func cloneMetricsAggregate(v *MetricsAggregate) Node {
	c := *v
	c.Attr = cloneExpr(v.Attr)
	c.GroupBy = cloneExprs(v.GroupBy)
	c.GroupByAliases = cloneStrings(v.GroupByAliases)
	c.GroupByDisplayNames = cloneStrings(v.GroupByDisplayNames)
	c.Quantiles = cloneFloats(v.Quantiles)
	c.Inner = CloneNode(v.Inner)
	return &c
}

// cloneMetricsCompare deep-copies a TraceQL compare() node, cloning its
// selection / pairs exprs and both plan inputs. Split out of
// cloneCompositeNode so that switch stays within the funlen budget.
func cloneMetricsCompare(v *MetricsCompare) Node {
	c := *v
	c.Selection = cloneExpr(v.Selection)
	c.Pairs = cloneExpr(v.Pairs)
	c.RootLookup = CloneNode(v.RootLookup)
	c.Inner = CloneNode(v.Inner)
	return &c
}

// cloneMetricsHistogramOverTime deep-copies a TraceQL histogram_over_time
// node, cloning its attribute expr, group-by exprs/aliases/display-names, and
// inner plan. Split out of cloneCompositeNode so that switch stays within the
// funlen budget.
func cloneMetricsHistogramOverTime(v *MetricsHistogramOverTime) Node {
	c := *v
	c.Attr = cloneExpr(v.Attr)
	c.GroupBy = cloneExprs(v.GroupBy)
	c.GroupByAliases = cloneStrings(v.GroupByAliases)
	c.GroupByDisplayNames = cloneStrings(v.GroupByDisplayNames)
	c.Inner = CloneNode(v.Inner)
	return &c
}

// cloneExpr returns a deep copy of e. Exhaustive over every concrete Expr
// type; the default panics so a new Expr type can't silently alias into a
// re-anchored shard plan. Mirrors inspectExpr's switch in walk_expr.go.
func cloneExpr(e Expr) Expr {
	if e == nil {
		return nil
	}
	switch v := e.(type) {
	case *ColumnRef:
		c := *v
		return &c
	case *LitString:
		c := *v
		return &c
	case *InlineString:
		c := *v
		return &c
	case *LitInt:
		c := *v
		return &c
	case *LitFloat:
		c := *v
		return &c
	case *LitBool:
		c := *v
		return &c
	case *LitNull:
		return &LitNull{}
	case *BareIdent:
		c := *v
		return &c
	case *Binary:
		return &Binary{Op: v.Op, Left: cloneExpr(v.Left), Right: cloneExpr(v.Right)}
	case *FuncCall:
		return &FuncCall{Fn: v.Fn, Args: cloneExprs(v.Args)}
	case *InList:
		return &InList{Left: cloneExpr(v.Left), List: cloneExprs(v.List), Negated: v.Negated}
	case *FieldAccess:
		return &FieldAccess{
			Source:                    cloneExpr(v.Source),
			Path:                      v.Path,
			MaterializedColumn:        v.MaterializedColumn,
			MaterializedColumnNumeric: v.MaterializedColumnNumeric,
		}
	case *MapAccess:
		return &MapAccess{Map: cloneExpr(v.Map), Key: cloneExpr(v.Key)}
	case *Subscript:
		return &Subscript{Container: cloneExpr(v.Container), Key: cloneExpr(v.Key)}
	case *LineContent:
		c := *v
		c.Source = cloneExpr(v.Source)
		return &c
	case *LabelJoin:
		c := *v
		c.Map = cloneExpr(v.Map)
		c.Srcs = cloneStrings(v.Srcs)
		return &c
	case *LabelReplace:
		c := *v
		c.Map = cloneExpr(v.Map)
		c.Segments = cloneLabelReplaceSegments(v.Segments)
		return &c
	case *Lambda:
		return &Lambda{Params: cloneStrings(v.Params), Body: cloneExpr(v.Body)}
	case *MapWithoutKeys:
		return &MapWithoutKeys{Map: cloneExpr(v.Map), Keys: cloneStrings(v.Keys)}
	case *MapWithoutEmptyValues:
		return &MapWithoutEmptyValues{Map: cloneExpr(v.Map)}
	case *NestedArrayExists:
		c := *v
		c.Value = cloneExpr(v.Value)
		return &c
	case *ScalarSubquery:
		// chplan.Walk does NOT recurse into ScalarSubquery.Input (it is an
		// Expr, not a Node child), so a node-only copy walk would miss the
		// embedded plan subtree entirely. Copy it explicitly here.
		return &ScalarSubquery{Input: CloneNode(v.Input)}
	case *InSubquery:
		// Same rationale as ScalarSubquery above: Subquery is an embedded
		// Node reachable only through this Expr, so it needs an explicit
		// CloneNode rather than a shallow field copy.
		return &InSubquery{Left: cloneExpr(v.Left), Subquery: CloneNode(v.Subquery)}
	case *BoundedTraceScope:
		// Pure leaf (column names + limit, no embedded Node) — a flat value
		// copy, like the literals above.
		c := *v
		return &c
	case *WindowExpr:
		return &WindowExpr{Fn: v.Fn, Args: cloneExprs(v.Args), PartitionBy: cloneExprs(v.PartitionBy)}
	default:
		panic(fmt.Sprintf("chplan.cloneExpr: unhandled Expr type %T — extend the switch in clone.go", e))
	}
}

func cloneNodes(in []Node) []Node {
	if in == nil {
		return nil
	}
	out := make([]Node, len(in))
	for i := range in {
		out[i] = CloneNode(in[i])
	}
	return out
}

func cloneExprs(in []Expr) []Expr {
	if in == nil {
		return nil
	}
	out := make([]Expr, len(in))
	for i := range in {
		out[i] = cloneExpr(in[i])
	}
	return out
}

// CloneProjections returns a deep copy of a projection list: every
// Projection's Expr tree is cloned, so the copy can be rewritten without
// touching the plan the original belongs to.
func CloneProjections(in []Projection) []Projection {
	return cloneProjections(in)
}

func cloneProjections(in []Projection) []Projection {
	if in == nil {
		return nil
	}
	out := make([]Projection, len(in))
	for i := range in {
		out[i] = Projection{Expr: cloneExpr(in[i].Expr), Alias: in[i].Alias}
	}
	return out
}

func cloneAggFuncs(in []AggFunc) []AggFunc {
	if in == nil {
		return nil
	}
	out := make([]AggFunc, len(in))
	for i := range in {
		out[i] = AggFunc{
			Fn:          in[i].Fn,
			Combinators: cloneAggCombinators(in[i].Combinators),
			Params:      cloneExprs(in[i].Params),
			Args:        cloneExprs(in[i].Args),
			Alias:       in[i].Alias,
		}
	}
	return out
}

func cloneAggCombinators(in []AggCombinator) []AggCombinator {
	if in == nil {
		return nil
	}
	out := make([]AggCombinator, len(in))
	copy(out, in)
	return out
}

func cloneOrderKeys(in []OrderKey) []OrderKey {
	if in == nil {
		return nil
	}
	out := make([]OrderKey, len(in))
	for i := range in {
		out[i] = OrderKey{Expr: cloneExpr(in[i].Expr), Desc: in[i].Desc}
	}
	return out
}

func cloneSynthLabels(in []SynthLabel) []SynthLabel {
	if in == nil {
		return nil
	}
	out := make([]SynthLabel, len(in))
	copy(out, in)
	return out
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// cloneLabelReplaceSegments copies a replacement decomposition. Each
// element carries its own Fallbacks and Probes slices, so the backing
// arrays are copied too — a shallow copy would leave the clone aliasing
// the original's index lists.
func cloneLabelReplaceSegments(in []LabelReplaceSegment) []LabelReplaceSegment {
	if in == nil {
		return nil
	}
	out := make([]LabelReplaceSegment, len(in))
	copy(out, in)
	for i := range out {
		out[i].Fallbacks = cloneInts(in[i].Fallbacks)
		out[i].Probes = cloneInts(in[i].Probes)
	}
	return out
}

// cloneInts copies a slice of capture-group indices.
func cloneInts(in []int) []int {
	if in == nil {
		return nil
	}
	out := make([]int, len(in))
	copy(out, in)
	return out
}

func cloneFloats(in []float64) []float64 {
	if in == nil {
		return nil
	}
	out := make([]float64, len(in))
	copy(out, in)
	return out
}

// CloneExpr returns a deep copy of e, so the copy can sit in a second place
// in a plan, or be rewritten, without touching the original.
func CloneExpr(e Expr) Expr {
	return cloneExpr(e)
}
