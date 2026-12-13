package promql

import (
	"slices"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/promql/promparse"
)

// spellLabelListsAsProjected rewrites every label name a query reads or
// writes outside a matcher into the spelling a selector's answer gives the
// label: the read-path projection stores each attribute key under its
// sanitised name ([promLabelSanitizePattern], `http.route` as
// `http_route`), and these names address the projected map by the name
// they hold. They are the grouping lists (`by`, `without`) and
// count_values' label, the vector-matching lists (`on`, `ignoring`, the
// `group_left` / `group_right` include labels), and the label arguments of
// label_replace, label_join, sort_by_label and sort_by_label_desc. A
// matcher reaches the stored key through its own candidate chain
// ([attributeLookup]) and needs no rewrite.
//
// Two names of one list that share a projected spelling name one label,
// which the rewritten list holds once.
func spellLabelListsAsProjected(expr parser.Expr) parser.Expr {
	return promparse.MapExpr(expr, func(node parser.Expr) parser.Expr {
		switch n := node.(type) {
		case *parser.AggregateExpr:
			grouping, changed := projectedLabelNames(n.Grouping)
			param := n.Param
			if n.Op == parser.COUNT_VALUES {
				var paramChanged bool
				param, paramChanged = projectedLabelArg(n.Param)
				changed = changed || paramChanged
			}
			if changed {
				cp := *n
				cp.Grouping, cp.Param = grouping, param
				return &cp
			}
		case *parser.Call:
			if args, changed := projectedLabelArgs(n); changed {
				cp := *n
				cp.Args = args
				return &cp
			}
		case *parser.BinaryExpr:
			if n.VectorMatching == nil {
				return node
			}
			matching, matchingChanged := projectedLabelNames(n.VectorMatching.MatchingLabels)
			include, includeChanged := projectedLabelNames(n.VectorMatching.Include)
			if matchingChanged || includeChanged {
				vm := *n.VectorMatching
				vm.MatchingLabels, vm.Include = matching, include
				cp := *n
				cp.VectorMatching = &vm
				return &cp
			}
		}
		return node
	})
}

// projectedLabelNames returns names in their projected spelling, each
// once, and whether that differs from names. A list already so spelled is
// returned as it is.
func projectedLabelNames(names []string) ([]string, bool) {
	var out []string
	for i, name := range names {
		projected := projectedLabelName(name)
		if out == nil && projected == name && !slices.Contains(names[:i], name) {
			continue
		}
		if out == nil {
			out = slices.Clone(names[:i])
		}
		if !slices.Contains(out, projected) {
			out = append(out, projected)
		}
	}
	if out == nil {
		return names, false
	}
	return out, true
}

// labelArgPositions returns which arguments of the label functions name a
// label: label_replace's destination and source, label_join's destination
// and every source, and every label of sort_by_label and
// sort_by_label_desc.
func labelArgPositions(fn string, args int) []int {
	var positions []int
	switch fn {
	case fnLabelReplace:
		positions = []int{labelFunctionDstArg, labelReplaceSrcArg}
	case fnLabelJoin:
		positions = []int{labelFunctionDstArg}
		for i := labelJoinFirstSrcArg; i < args; i++ {
			positions = append(positions, i)
		}
	case fnSortByLabel, fnSortByLabelDesc:
		for i := sortByLabelFirstLabelArg; i < args; i++ {
			positions = append(positions, i)
		}
	}
	return positions
}

const (
	// labelReplaceSrcArg is label_replace's source label argument.
	labelReplaceSrcArg = 3
	// labelJoinFirstSrcArg is label_join's first source label argument.
	labelJoinFirstSrcArg = 3
	// sortByLabelFirstLabelArg is sort_by_label's first label argument.
	sortByLabelFirstLabelArg = 1
)

// projectedLabelArgs returns c's arguments with each label-name argument
// ([labelArgPositions]) in its projected spelling, and whether any changed.
func projectedLabelArgs(c *parser.Call) (parser.Expressions, bool) {
	var out parser.Expressions
	for _, i := range labelArgPositions(c.Func.Name, len(c.Args)) {
		if i >= len(c.Args) {
			continue
		}
		arg, changed := projectedLabelArg(c.Args[i])
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(c.Args)
		}
		out[i] = arg
	}
	return out, out != nil
}

// projectedLabelArg returns a string-literal argument naming a label (a
// parenthesised one included, as [tryStringLiteral] reads it) in the
// label's projected spelling, and whether that differs from arg. Any other
// argument is returned as it is, for the lowering to reject.
func projectedLabelArg(arg parser.Expr) (parser.Expr, bool) {
	name, ok := tryStringLiteral(arg)
	if !ok {
		return arg, false
	}
	projected := projectedLabelName(name)
	if projected == name {
		return arg, false
	}
	return &parser.StringLiteral{Val: projected, PosRange: arg.PositionRange()}, true
}

// projectedLabelName is name in its projected spelling. A name that is not
// a valid label name stays as written, so the lowering rejects it with the
// reference's text.
func projectedLabelName(name string) string {
	if !model.UTF8Validation.IsValidLabelName(name) {
		return name
	}
	return sanitizePromLabelChars(name)
}
