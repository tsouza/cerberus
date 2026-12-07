package ast

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// MaxConditionGroups is the most condition groups a tag-discovery query may
// expand to: reference Tempo's DefaultMaxConditionGroupsPerTagQuery.
const MaxConditionGroups = 100

// ErrTooManyConditionGroups is returned when a tag-discovery query's OR
// branches expand past MaxConditionGroups, as reference Tempo's
// ErrMaxConditionGroupsPerTagQueryReached is.
var ErrTooManyConditionGroups = errors.New("maximum condition groups reached")

// ExtractConditionGroups returns the condition groups reference Tempo
// narrows tag discovery by (pkg/traceql/lenient_extract.go
// ExtractConditionGroups): query is parsed leniently (ParseLenient), the
// expression of its first spanset filter is expanded into one group per
// combination of OR branches, each an AND of the conditions its comparisons
// hand the fetch layer, and the conditions with no predicate are dropped.
//
// It returns nil, which narrows nothing, for an empty query, one that does
// not parse, one whose pipeline does not open with a spanset filter (a
// spanset operation, a scalar filter), and one with a group left with no
// condition. It returns ErrTooManyConditionGroups when the OR branches
// expand past MaxConditionGroups.
func ExtractConditionGroups(query string) ([][]FetchCondition, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	expr, err := ParseLenient(query)
	if err != nil {
		return nil, nil
	}
	filter := firstSpansetFilter(expr.Pipeline)
	if filter == nil {
		return nil, nil
	}
	groups, reachedMax := splitConditions(filter.Expression)
	for i, g := range groups {
		g = slices.DeleteFunc(g, func(c FetchCondition) bool { return c.Op == OpNone })
		if len(g) == 0 {
			return nil, nil
		}
		groups[i] = g
	}
	if reachedMax {
		return nil, fmt.Errorf("%w (limit: %d). Reduce the number of OR conditions in the query", ErrTooManyConditionGroups, MaxConditionGroups)
	}
	return groups, nil
}

// firstSpansetFilter returns the spanset filter p opens with, looking into a
// nested pipeline, or nil when p opens with anything else (findSpansetFilter).
func firstSpansetFilter(p Pipeline) *SpansetFilter {
	if len(p.Elements) == 0 {
		return nil
	}
	switch e := p.Elements[0].(type) {
	case *SpansetFilter:
		return e
	case Pipeline:
		return firstSpansetFilter(e)
	}
	return nil
}

// conditionOperation is one operand of the expanded expression: an AND of
// the conditions of its single branch, or an OR of its branches.
type conditionOperation struct {
	or       bool
	branches [][]FetchCondition
}

// splitConditions expands e into condition groups (splitReqConditions):
// each OR operation multiplies the groups by its branch count, up to
// MaxConditionGroups, and each AND operation adds its conditions to every
// group. Empty groups are dropped. reachedMax reports that the expansion was
// cut at MaxConditionGroups.
func splitConditions(e FieldExpression) (groups [][]FetchCondition, reachedMax bool) {
	ops := flattenConditions(e, OpNone)
	total := 1
	for _, op := range ops {
		if op.or {
			total *= len(op.branches)
			if total > MaxConditionGroups {
				total = MaxConditionGroups
				break
			}
		}
	}
	groups = make([][]FetchCondition, total)
	repeats := 1
	for _, op := range ops {
		branch, repeated := 0, 0
		for i := range total {
			if !op.or {
				for _, conds := range op.branches {
					groups[i] = append(groups[i], conds...)
				}
				continue
			}
			groups[i] = append(groups[i], op.branches[branch]...)
			repeated++
			if repeated == repeats {
				repeated = 0
				branch++
			}
			if branch >= len(op.branches) {
				branch = 0
			}
		}
		if op.or {
			repeats *= len(op.branches)
			if repeats > MaxConditionGroups {
				repeats = MaxConditionGroups
				reachedMax = true
			}
		}
	}
	return slices.DeleteFunc(groups, func(g []FetchCondition) bool { return len(g) == 0 }), reachedMax
}

// flattenConditions walks e into its condition operations
// (flattenExprToOperations): an AND distributes its two sides as operations
// of their own, an OR gathers its branches, deduplicated, into one OR
// operation, and inside an OR branch an AND joins both sides into one branch.
// Any other expression is a leaf, whose conditions are the ones it hands the
// fetch layer.
func flattenConditions(e FieldExpression, parent Operator) []conditionOperation {
	b, ok := e.(*BinaryOperation)
	if !ok || (b.Op != OpAnd && b.Op != OpOr) {
		c := fetchConditions{}
		c.field(e)
		return []conditionOperation{{branches: [][]FetchCondition{c.conds}}}
	}
	lhs, rhs := flattenConditions(b.LHS, b.Op), flattenConditions(b.RHS, b.Op)
	switch {
	case parent == OpOr && b.Op == OpAnd:
		var joined []FetchCondition
		for _, op := range append(lhs, rhs...) {
			for _, conds := range op.branches {
				joined = append(joined, conds...)
			}
		}
		return []conditionOperation{{branches: [][]FetchCondition{joined}}}
	case parent == OpOr && b.Op == OpOr, b.Op == OpAnd:
		return append(lhs, rhs...)
	}
	or := conditionOperation{or: true}
	for _, op := range append(lhs, rhs...) {
		or.branches = append(or.branches, op.branches...)
	}
	or.branches = uniqueBranches(or.branches)
	return []conditionOperation{or}
}

// uniqueBranches drops each branch that repeats an earlier one condition for
// condition (deduplicateConditionBranches).
func uniqueBranches(branches [][]FetchCondition) [][]FetchCondition {
	var seen []string
	out := branches[:0]
	for _, branch := range branches {
		key := conditionsKey(branch)
		if slices.Contains(seen, key) {
			continue
		}
		seen = append(seen, key)
		out = append(out, branch)
	}
	return out
}

func conditionsKey(conds []FetchCondition) string {
	var sb strings.Builder
	for _, c := range conds {
		fmt.Fprintf(&sb, "%s\x00%s\x00%q\x01", c.Attribute.String(), c.Op.String(), c.Operand.String())
	}
	return sb.String()
}
