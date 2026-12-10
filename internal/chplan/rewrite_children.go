package chplan

// This file hosts the single generic "recurse into a node's children and
// rebuild on change" tree operation. It lives in chplan (not optimizer) because
// it is a pure plan-tree rewrite that more than one layer needs: the optimizer's
// applyToTree drives every rule through it, and the TraceQL leaf-predicate push
// (PushLeafPredicate) delegates to it so NO node type can silently swallow the
// window. TestRewriteChildren_Exhaustive is the lock-step guard.

// rewriteSingleInput is the shared clone-on-change shape for nodes
// with exactly one Input child: apply fn to input; when unchanged,
// hand back the original node, otherwise clone via `clone(newInput)`.
func rewriteSingleInput(
	orig Node,
	input Node,
	fn func(Node) (Node, bool),
	clone func(Node) Node,
) (Node, bool) {
	newInput, ch := fn(input)
	if !ch {
		return orig, false
	}
	return clone(newInput), true
}

// rewriteEach applies fn to every node of nodes, in order, and returns the
// rewritten slice (always freshly allocated, never aliasing nodes) plus
// whether any element changed.
func rewriteEach(fn func(Node) (Node, bool), nodes []Node) ([]Node, bool) {
	out := make([]Node, len(nodes))
	changed := false
	for i, n := range nodes {
		var c bool
		out[i], c = fn(n)
		changed = changed || c
	}
	return out, changed
}

// rewriteOptionalPair is the shared clone-on-change shape for nodes with one
// always-present child (primary) and one optional child (optional, nilable):
// TopK's Input/KExpr, RangeWindow's Input/DeltaPrefixAggregateInput, and
// MetricsCompare's Inner/RootLookup all share this exact shape. fn is
// applied to primary unconditionally and to optional only when non-nil, so
// a nil optional stays nil in the result (newOptional's zero value) rather
// than being handed to fn. changed reports whether either child came back
// different, matching rewriteSingleInput / rewriteLeftRight's own
// changed-flag convention.
func rewriteOptionalPair(fn func(Node) (Node, bool), primary, optional Node) (newPrimary, newOptional Node, changed bool) {
	newPrimary, primaryCh := fn(primary)
	optCh := false
	if optional != nil {
		newOptional, optCh = fn(optional)
	}
	return newPrimary, newOptional, primaryCh || optCh
}

// rewriteLeftRight is the shared clone-on-change shape for binary nodes
// with exactly two children (Left / Right): apply fn to each; when
// neither changed, hand back the original node, otherwise clone via
// `clone(newLeft, newRight)`.
func rewriteLeftRight(
	orig Node,
	left, right Node,
	fn func(Node) (Node, bool),
	clone func(newLeft, newRight Node) Node,
) (Node, bool) {
	newLeft, lch := fn(left)
	newRight, rch := fn(right)
	if !lch && !rch {
		return orig, false
	}
	return clone(newLeft, newRight), true
}

// RewriteChildren clones n with each child replaced by `fn(child)`. Returns
// the new (or same) node and whether any child changed.
//
// EXHAUSTIVENESS CONTRACT: every concrete Node implementation MUST
// be handled by exactly one of the category dispatchers below. A node that
// recurses into its `Children()` lets every optimizer rule (predicate
// pushdown, PREWHERE, projection-pushdown, MV, constant-fold) fire beneath
// it; a node that falls through to the final `return n, false` becomes an
// OPAQUE LEAF that silently DISABLES all rules on its subtree. The only
// legitimate no-recursion arms are genuine leaves whose `Children()` is
// always nil (Scan, OneRow, StepGrid), handled by rewriteLeafNode. The
// compile-time test TestRewriteChildren_Exhaustive enumerates every Node
// type and fails if a node with non-nil children is returned unchanged, so
// a future new node type can't silently reintroduce the gap.
//
// The dispatch is split into per-shape helpers (unary-Input, binary
// Left/Right, leaf, and the irregular shapes) purely to keep each function
// under the cyclomatic-complexity gate; the behaviour is a single flat
// "match the concrete type, recurse into its children" rule.
func RewriteChildren(n Node, fn func(Node) (Node, bool)) (Node, bool) {
	if out, changed, handled := rewriteLeafNode(n); handled {
		return out, changed
	}
	if out, changed, handled := rewriteUnaryNode(n, fn); handled {
		return out, changed
	}
	if out, changed, handled := rewriteBinaryNode(n, fn); handled {
		return out, changed
	}
	if out, changed, handled := rewriteIrregularNode(n, fn); handled {
		return out, changed
	}
	return n, false
}

// rewriteLeafNode handles the genuine leaves — nodes whose `Children()` is
// always nil. They are returned unchanged (recursing would be a no-op).
func rewriteLeafNode(n Node) (out Node, changed, handled bool) {
	switch v := n.(type) {
	case *Scan:
		return v, false, true
	case *OneRow:
		return v, false, true
	case *StepGrid:
		return v, false, true
	}
	return n, false, false
}

func rewriteHistogramQuantiles(v *HistogramQuantiles, fn func(Node) (Node, bool)) (Node, bool, bool) {
	if v.Histogram == nil || v.Histogram.Input == nil {
		return v, false, true
	}
	newInput, changed := fn(v.Histogram.Input)
	if !changed {
		return v, false, true
	}
	cp, histogram := *v, *v.Histogram
	histogram.Input = newInput
	cp.Histogram = &histogram
	return &cp, true, true
}

func rewriteHistogramQuantilesNative(v *HistogramQuantilesNative, fn func(Node) (Node, bool)) (Node, bool, bool) {
	if v.Histogram == nil || v.Histogram.Input == nil {
		return v, false, true
	}
	newInput, changed := fn(v.Histogram.Input)
	if !changed {
		return v, false, true
	}
	cp, histogram := *v, *v.Histogram
	histogram.Input = newInput
	cp.Histogram = &histogram
	return &cp, true, true
}

// rewriteSearchTraceLimit rewrites Input, then Rank and Complement when set,
// in Children() order.
func rewriteSearchTraceLimit(v *SearchTraceLimit, fn func(Node) (Node, bool)) (Node, bool, bool) {
	newChildren, changed := rewriteEach(fn, v.Children())
	if !changed {
		return v, false, true
	}
	cp := *v
	cp.Input = newChildren[0]
	next := 1
	if v.Rank != nil {
		cp.Rank = newChildren[next]
		next++
	}
	if v.Complement != nil {
		cp.Complement = newChildren[next]
	}
	return &cp, true, true
}

// rewriteChosenTraces rewrites Rank and Complement, each when set, in
// Children() order.
func rewriteChosenTraces(v *ChosenTraces, fn func(Node) (Node, bool)) (Node, bool, bool) {
	newChildren, changed := rewriteEach(fn, v.Children())
	if !changed {
		return v, false, true
	}
	cp := *v
	next := 0
	if v.Rank != nil {
		cp.Rank = newChildren[next]
		next++
	}
	if v.Complement != nil {
		cp.Complement = newChildren[next]
	}
	return &cp, true, true
}

// rewriteUnaryNode handles every node with exactly one Node-typed child.
// Most carry it as `Input`; the Metrics* aggregation nodes carry it as
// `Inner`. Each rebuilds via the shared clone-on-change rewriteSingleInput
// shape.
func rewriteUnaryNode(n Node, fn func(Node) (Node, bool)) (out Node, changed, handled bool) {
	switch v := n.(type) {
	case *Filter:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *Project:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *NestedSetAnnotate:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *Aggregate:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *RangeWindowGridNative:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *RangeWindowGridNativeVectorAgg:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *AbsentOverTime:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *Limit:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *OrderBy:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *RangeLWR:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *RangeWindowStaleResample:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *RangeWindowGridNativeInstant:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *RangeBucketFanout:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *RangeBucketGridNative:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *HistogramQuantile:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *HistogramQuantileNative:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *HistogramProjection:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	case *MetricsAggregate:
		out, changed = rewriteSingleInput(v, v.Inner, fn, func(in Node) Node {
			cp := *v
			cp.Inner = in
			return &cp
		})
	case *MetricsHistogramOverTime:
		out, changed = rewriteSingleInput(v, v.Inner, fn, func(in Node) Node {
			cp := *v
			cp.Inner = in
			return &cp
		})
	case *MetricsSecondStage:
		out, changed = rewriteSingleInput(v, v.Input, fn, func(in Node) Node {
			cp := *v
			cp.Input = in
			return &cp
		})
	default:
		return n, false, false
	}
	return out, changed, true
}

// rewriteBinaryNode handles every node with exactly two Node-typed
// children carried as `Left` / `Right`. Each rebuilds via the shared
// rewriteLeftRight shape.
func rewriteBinaryNode(n Node, fn func(Node) (Node, bool)) (out Node, changed, handled bool) {
	switch v := n.(type) {
	case *CrossJoin:
		out, changed = rewriteLeftRight(v, v.Left, v.Right, fn, func(l, r Node) Node {
			cp := *v
			cp.Left = l
			cp.Right = r
			return &cp
		})
	case *StructuralJoin:
		out, changed = rewriteLeftRight(v, v.Left, v.Right, fn, func(l, r Node) Node {
			cp := *v
			cp.Left = l
			cp.Right = r
			return &cp
		})
	case *VectorJoin:
		out, changed = rewriteLeftRight(v, v.Left, v.Right, fn, func(l, r Node) Node {
			cp := *v
			cp.Left = l
			cp.Right = r
			return &cp
		})
	case *HistogramVectorJoin:
		out, changed = rewriteLeftRight(v, v.Left, v.Right, fn, func(l, r Node) Node {
			cp := *v
			cp.Left = l
			cp.Right = r
			return &cp
		})
	case *HistogramFloatVectorJoin:
		out, changed = rewriteLeftRight(v, v.Left, v.Right, fn, func(l, r Node) Node {
			cp := *v
			cp.Left = l
			cp.Right = r
			return &cp
		})
	case *MixedVectorJoin:
		out, changed = rewriteLeftRight(v, v.Left, v.Right, fn, func(l, r Node) Node {
			cp := *v
			cp.Left = l
			cp.Right = r
			return &cp
		})
	case *VectorSetOp:
		out, changed = rewriteLeftRight(v, v.Left, v.Right, fn, func(l, r Node) Node {
			cp := *v
			cp.Left = l
			cp.Right = r
			return &cp
		})
	case *SetOperation:
		out, changed = rewriteLeftRight(v, v.Left, v.Right, fn, func(l, r Node) Node {
			cp := *v
			cp.Left = l
			cp.Right = r
			return &cp
		})
	default:
		return n, false, false
	}
	return out, changed, true
}

// rewriteIrregularNode handles the nodes whose child shape doesn't fit the
// unary / binary helpers: TopK (Input + optional KExpr), UnionAll
// (N inputs), RangeWindow (Input + optional DeltaPrefixAggregateInput),
// MetricsCompare (Inner + optional RootLookup), SearchTraceLimit (Input +
// optional Rank and Complement), and ChosenTraces (Rank + optional
// Complement).
func rewriteIrregularNode(n Node, fn func(Node) (Node, bool)) (out Node, changed, handled bool) {
	switch v := n.(type) {
	case *HistogramQuantiles:
		return rewriteHistogramQuantiles(v, fn)
	case *HistogramQuantilesNative:
		return rewriteHistogramQuantilesNative(v, fn)
	case *SearchTraceLimit:
		return rewriteSearchTraceLimit(v, fn)
	case *ChosenTraces:
		return rewriteChosenTraces(v, fn)
	case *TopK:
		newInput, newKExpr, ch := rewriteOptionalPair(fn, v.Input, v.KExpr)
		if !ch {
			return v, false, true
		}
		cp := *v
		cp.Input = newInput
		cp.KExpr = newKExpr
		return &cp, true, true
	case *RangeWindow:
		// Input is the always-present windowed relation;
		// DeltaPrefixAggregateInput is the optional DELTA-prefix aggregate
		// side-scan (cerberus issue #2389) and DownsampleTierInput is its
		// downsampled-long-range-tier sibling (cerberus issue #2751) — same
		// shape as MetricsCompare's Inner/optional-RootLookup pair below, so
		// recurse into all three when present rather than treating either
		// side-scan as an opaque leaf.
		newInput, inputCh := fn(v.Input)
		var newDeltaPrefixInput Node
		deltaPrefixCh := false
		if v.DeltaPrefixAggregateInput != nil {
			newDeltaPrefixInput, deltaPrefixCh = fn(v.DeltaPrefixAggregateInput)
		}
		var newDownsampleTierInput Node
		downsampleTierCh := false
		if v.DownsampleTierInput != nil {
			newDownsampleTierInput, downsampleTierCh = fn(v.DownsampleTierInput)
		}
		if !inputCh && !deltaPrefixCh && !downsampleTierCh {
			return v, false, true
		}
		cp := *v
		cp.Input = newInput
		if v.DeltaPrefixAggregateInput != nil {
			cp.DeltaPrefixAggregateInput = newDeltaPrefixInput
		}
		if v.DownsampleTierInput != nil {
			cp.DownsampleTierInput = newDownsampleTierInput
		}
		return &cp, true, true
	case *TraceLookupFilter:
		// Input plus N lookup relations, rewritten in Children() order.
		newChildren, ch := rewriteEach(fn, v.Children())
		if !ch {
			return v, false, true
		}
		cp := *v
		cp.Input = newChildren[0]
		cp.Lookups = newChildren[1:]
		return &cp, true, true
	case *UnionAll:
		// Recurse into each arm so existing optimizer rules
		// (constant-fold, PREWHERE promotion, etc.) can rewrite the
		// per-arm Project(Filter(Scan)) subtrees the PromQL
		// classic-histogram companion-suffix lowering emits.
		newInputs, ch := rewriteEach(fn, v.Inputs)
		if !ch {
			return v, false, true
		}
		cp := *v
		cp.Inputs = newInputs
		return &cp, true, true
	case *NaryVectorSetOp:
		// Recurse into each arm so rules already applied to the binary
		// VectorSetOp's Left / Right children keep firing once the
		// flatten rule has linearised the chain into N arms.
		newArms, ch := rewriteEach(fn, v.Arms)
		if !ch {
			return v, false, true
		}
		cp := *v
		cp.Arms = newArms
		return &cp, true, true
	case *InfoJoin:
		// Two always-present children carried as Input (the base vector)
		// + Info (the info-metric scan). Recurse into both so the per-
		// side LWR / PREWHERE-promotable Filter(Scan) subtrees stay
		// reachable to the optimizer. Field names differ from the
		// Left/Right binary shape, so this lands in the irregular arm.
		newInput, inCh := fn(v.Input)
		newInfo, infoCh := fn(v.Info)
		if !inCh && !infoCh {
			return v, false, true
		}
		cp := *v
		if inCh {
			cp.Input = newInput
		}
		if infoCh {
			cp.Info = newInfo
		}
		return &cp, true, true
	case *MetricsCompare:
		// Inner is the always-present child; RootLookup is an optional
		// second child (the service-graph root-name join side). Recurse
		// into both, rebuilding only when one changed.
		newInner, newRootLookup, ch := rewriteOptionalPair(fn, v.Inner, v.RootLookup)
		if !ch {
			return v, false, true
		}
		cp := *v
		cp.Inner = newInner
		cp.RootLookup = newRootLookup
		return &cp, true, true
	}
	return n, false, false
}
