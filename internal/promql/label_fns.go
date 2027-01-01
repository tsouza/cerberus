package promql

import (
	"fmt"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
	"github.com/tsouza/cerberus/internal/schema"
)

// lowerLabelReplace lowers
//
//	label_replace(v, dst, replacement, src, regex)
//
// into a Project that rewrites the Attributes Map(String, String) via a
// chplan.LabelReplace expression. PromQL's parser already validates the
// arg shape (5 args; arg 0 is an instant-vector; args 1..4 are
// string-typed, a string literal possibly in parentheses), but the
// parser's static check lives behind `parser.Check` which
// `parser.ParseExpr` does not run on lone Calls in every code path — so
// [stringArg] re-asserts the shape here with clear errors instead of
// panicking on a bad cast, and [checkLabelReplaceArgs] applies
// reference's argument checks.
func lowerLabelReplace(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	return lowerLabelCall(c, s, func() (chplan.Node, error) { return lower(c.Args[0], s, ctx) })
}

// labelReplaceAttributes validates label_replace's static arguments and
// returns the Attributes expression shared by the ordinary sample lowering
// and the histogram-valued root lowering.
func labelReplaceAttributes(c *parser.Call, s schema.Metrics) (chplan.Expr, error) {
	build, err := labelReplaceAttributesBuilder(c)
	if err != nil {
		return nil, err
	}
	return build(&chplan.ColumnRef{Name: s.AttributesColumn}), nil
}

func labelReplaceAttributesBuilder(c *parser.Call) (func(chplan.Expr) chplan.Expr, error) {
	if len(c.Args) != 5 {
		return nil, fmt.Errorf("promql: label_replace expects 5 arguments, got %d", len(c.Args))
	}
	dst, err := stringArg(c.Args[1], "label_replace", "dst_label")
	if err != nil {
		return nil, err
	}
	replacement, err := stringArg(c.Args[2], "label_replace", "replacement")
	if err != nil {
		return nil, err
	}
	src, err := stringArg(c.Args[3], "label_replace", "src_label")
	if err != nil {
		return nil, err
	}
	regex, err := stringArg(c.Args[4], "label_replace", "regex")
	if err != nil {
		return nil, err
	}
	if err := checkLabelReplaceArgs(dst, regex); err != nil {
		return nil, err
	}

	chRepl, err := qlcommon.ReplacementToCH(replacement, regex)
	if err != nil {
		return nil, fmt.Errorf("promql: label_replace: %w", err)
	}

	return func(input chplan.Expr) chplan.Expr {
		return &chplan.LabelReplace{
			Map:              input,
			Dst:              dst,
			Replacement:      chRepl.Template,
			Segments:         chRepl.Segments,
			ProbedRegex:      chRepl.ProbedRegex,
			Src:              src,
			Regex:            regex,
			EmptyReplacement: qlcommon.EmptyCapturesReplacement(replacement),
		}
	}, nil
}

// lowerLabelJoin lowers
//
//	label_join(v, dst, separator, src1, src2, ...)
//
// into a Project that rewrites Attributes via a chplan.LabelJoin
// expression. PromQL allows zero src labels (the parser flags this as
// `Variadic: -1` on top of the 4 fixed args); the spec then says the
// joined value is the empty string, which our emit path drops via the
// outer mapFilter — leaving the dst label absent on the wire.
func lowerLabelJoin(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	return lowerLabelCall(c, s, func() (chplan.Node, error) { return lower(c.Args[0], s, ctx) })
}

// lowerLabelCall validates the label expression before requesting its vector,
// then shares the same role projection and collision guard for ordinary and
// admitted mixed operands. Histogram-only roots keep their existing lowering.
func lowerLabelCall(c *parser.Call, s schema.Metrics, load func() (chplan.Node, error)) (chplan.Node, error) {
	var (
		attrs func(chplan.Expr) chplan.Expr
		err   error
	)
	switch c.Func.Name {
	case fnLabelReplace:
		attrs, err = labelReplaceAttributesBuilder(c)
	case fnLabelJoin:
		attrs, err = labelJoinAttributesBuilder(c)
	default:
		return nil, fmt.Errorf("promql: internal invariant violated: %s is not a label-only mixed set-op consumer", c.Func.Name)
	}
	if err != nil {
		return nil, err
	}
	inner, err := load()
	if err != nil {
		return nil, err
	}
	project, err := projectLabelsOverInner(inner, s, mixedLabelFamily, func(refs sampleRoleRefs) sampleRoleRewrite {
		if refs.MetricName == nil {
			return rewriteLabels(c, attrs, &chplan.LitString{V: ""}, refs.Attributes)
		}
		return rewriteLabels(c, attrs, refs.MetricName, refs.Attributes)
	})
	if err != nil {
		return nil, err
	}
	return guardLabelRewriteCollision(project, s), nil
}

// rewriteLabels applies build, the label-map rewrite of the validated
// label_replace or label_join call c, to one series: attrs is its label map
// and name its stored metric name.
//
// A call that writes `__name__` also gives the series that metric name, which
// is where a vector match, a comparison's result and the response read it.
// The name is read back from the rewrite of a label map holding the current
// one's wire spelling, which stays the series' name where label_replace's
// regex does not match. The rewrite reads its label map many times, so it runs
// in a lambda over that map, as [wireNameExpr] does over the name.
func rewriteLabels(c *parser.Call, build func(chplan.Expr) chplan.Expr, name, attrs chplan.Expr) sampleRoleRewrite {
	rewrite := sampleRoleRewrite{attributes: build(attrs)}
	if !callWritesMetricName(c) {
		return rewrite
	}
	nameKey := &chplan.InlineString{V: model.MetricNameLabel}
	named := &chplan.FuncCall{Fn: chplan.FnMapMerge, Args: []chplan.Expr{
		chplan.CloneExpr(attrs),
		&chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{
			nameKey, &chplan.FuncCall{Fn: chplan.FnToString, Args: []chplan.Expr{wireNameExpr(name)}},
		}},
	}}
	written := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{
			Params: []string{namedLabelsParam},
			Body:   &chplan.Subscript{Container: build(&chplan.BareIdent{Name: namedLabelsParam}), Key: nameKey},
		},
		&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{named}},
	}}
	rewrite.name = &chplan.FuncCall{Fn: chplan.FnArrayElement, Args: []chplan.Expr{written, &chplan.LitInt{V: 1}}}
	return rewrite
}

// namedLabelsParam is [rewriteLabels]' lambda parameter, a label map that
// holds the metric name.
const namedLabelsParam = "named_labels"

// labelJoinAttributes validates label_join's string arguments and builds the
// label-map expression shared by ordinary float rows and histogram rows.
func labelJoinAttributes(c *parser.Call, s schema.Metrics) (chplan.Expr, error) {
	build, err := labelJoinAttributesBuilder(c)
	if err != nil {
		return nil, err
	}
	return build(&chplan.ColumnRef{Name: s.AttributesColumn}), nil
}

func labelJoinAttributesBuilder(c *parser.Call) (func(chplan.Expr) chplan.Expr, error) {
	if len(c.Args) < 3 {
		return nil, fmt.Errorf("promql: label_join expects at least 3 arguments (v, dst, separator[, src…]), got %d", len(c.Args))
	}
	dst, err := stringArg(c.Args[1], "label_join", "dst_label")
	if err != nil {
		return nil, err
	}
	separator, err := stringArg(c.Args[2], "label_join", "separator")
	if err != nil {
		return nil, err
	}
	srcs := make([]string, 0, len(c.Args)-3)
	for i := 3; i < len(c.Args); i++ {
		src, err := stringArg(c.Args[i], "label_join", fmt.Sprintf("src_label_%d", i-2))
		if err != nil {
			return nil, err
		}
		srcs = append(srcs, src)
	}
	if err := checkLabelJoinArgs(dst, srcs); err != nil {
		return nil, err
	}

	return func(input chplan.Expr) chplan.Expr {
		return &chplan.LabelJoin{
			Map:       input,
			Dst:       dst,
			Separator: separator,
			Srcs:      srcs,
		}
	}, nil
}

// stringArg extracts a static string literal from a Call argument,
// returning a clear error pointing at the call and parameter when the
// argument isn't one. PromQL's parser only accepts string-typed
// expressions for these positions, and a string-typed expression is a
// string literal, possibly parenthesised: reference evaluation unwraps
// the parentheses around every call argument before it reads the string
// (prometheus/promql/engine.go, preprocessExprHelper), so a parenthesised
// literal is accepted here exactly as a bare one is ([tryStringLiteral]).
func stringArg(e parser.Expr, fnName, paramName string) (string, error) {
	v, ok := tryStringLiteral(e)
	if !ok {
		return "", fmt.Errorf("promql: %s(%s) requires a string literal, got %T", fnName, paramName, e)
	}
	return v, nil
}

// projectAttributesOverInner preserves the wrapper's name and live mixed
// payload policies while replacing only its label map. Pure histogram inputs
// remain on their existing histogram-aware lowering path.
func projectAttributesOverInner(inner chplan.Node, s schema.Metrics, family mixedWrapperFamily, build func(sampleRoleRefs) chplan.Expr) (*chplan.Project, error) {
	return projectLabelsOverInner(inner, s, family, func(refs sampleRoleRefs) sampleRoleRewrite {
		return sampleRoleRewrite{attributes: build(refs)}
	})
}

// projectLabelsOverInner is projectAttributesOverInner for a rewrite that
// may also give the series a new metric name.
func projectLabelsOverInner(inner chplan.Node, s schema.Metrics, family mixedWrapperFamily, rewrite func(sampleRoleRefs) sampleRoleRewrite) (*chplan.Project, error) {
	payload := preserveMixedSamplePayload
	if mixedRowsNeedPreparation(inner) && family == mixedLabelFamily {
		var err error
		payload, err = labelPayloadPolicy(mixedPlanAdmission)
		if err != nil {
			return nil, err
		}
	} else {
		if err := requireMixedPlanPolicy(inner, family, mixedBespoke); err != nil {
			return nil, err
		}
	}
	return projectSampleRoles(inner, s,
		sampleProjectionPolicy{name: preserveSampleName, payload: payload},
		derivedSampleProjectionLayout(inner),
		rewrite), nil
}

// labelPayloadPolicy maps this family's table mode to the forwarder's actual
// payload behavior. No other family is admitted by this resolver.
func labelPayloadPolicy(site mixedAdmissionSite) (samplePayloadPolicy, error) {
	if err := requireMixedOperandPolicy(mixedLabelFamily, site, mixedPreserve); err != nil {
		return floatSamplePayload, err
	}
	return preserveMixedSamplePayload, nil
}
