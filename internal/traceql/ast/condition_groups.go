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
	head := leadingSpansetFilter(query)
	if head == nil {
		return nil, nil
	}
	groups, overflow := expandGroups(flattenConditions(head.Expression, OpNone))
	for i := range groups {
		if groups[i] = withPredicates(groups[i]); len(groups[i]) == 0 {
			return nil, nil
		}
	}
	if overflow {
		return nil, TooManyConditionGroupsError()
	}
	return groups, nil
}

// TooManyConditionGroupsError is the client error for a tag-discovery query
// past MaxConditionGroups, worded as reference Tempo words it.
func TooManyConditionGroupsError() error {
	return fmt.Errorf("%w (limit: %d). Reduce the number of OR conditions in the query", ErrTooManyConditionGroups, MaxConditionGroups)
}

// leadingSpansetFilter parses query leniently and returns the spanset filter
// its pipeline opens with, looking into nested pipelines, or nil when the
// query is empty, does not parse, or opens with anything else.
func leadingSpansetFilter(query string) *SpansetFilter {
	if strings.TrimSpace(query) == "" {
		return nil
	}
	root, err := ParseLenient(query)
	if err != nil {
		return nil
	}
	for p := root.Pipeline; ; {
		if len(p.Elements) == 0 {
			return nil
		}
		switch head := p.Elements[0].(type) {
		case *SpansetFilter:
			return head
		case Pipeline:
			p = head
		default:
			return nil
		}
	}
}

// withPredicates returns the conditions of group that carry a predicate.
func withPredicates(group []FetchCondition) []FetchCondition {
	kept := make([]FetchCondition, 0, len(group))
	for _, c := range group {
		if c.Op != OpNone {
			kept = append(kept, c)
		}
	}
	return kept
}

// conditionOperation is one operand of the expanded expression: an AND of
// the conditions of its single branch, or an OR of its branches.
type conditionOperation struct {
	or       bool
	branches [][]FetchCondition
}

// expandGroups returns the condition groups ops expand to, the cartesian
// product of their OR branches in Tempo's order (splitReqConditions), each
// group also holding every AND operation's conditions; overflow reports that
// the product exceeds MaxConditionGroups, past which no group is built.
// Group i takes, from each OR operation, the branch its position selects
// when the groups are counted in mixed radix: the first OR operation varies
// fastest, and every later one advances once per full cycle of the ones
// before it, the cycle length saturating at MaxConditionGroups.
func expandGroups(ops []conditionOperation) (groups [][]FetchCondition, overflow bool) {
	product := 1
	for _, op := range ops {
		if op.or {
			product = min(product*len(op.branches), MaxConditionGroups+1)
		}
	}
	groups = make([][]FetchCondition, min(product, MaxConditionGroups))
	for i := range groups {
		cycle := 1
		for _, op := range ops {
			if !op.or {
				groups[i] = append(groups[i], slices.Concat(op.branches...)...)
				continue
			}
			groups[i] = append(groups[i], op.branches[(i/cycle)%len(op.branches)]...)
			cycle = min(cycle*len(op.branches), MaxConditionGroups)
		}
	}
	return slices.DeleteFunc(groups, func(g []FetchCondition) bool { return len(g) == 0 }), product > MaxConditionGroups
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
	if b.Op == OpOr {
		return []conditionOperation{{or: true, branches: uniqueBranches(orBranches(b, nil))}}
	}
	lhs, rhs := flattenConditions(b.LHS, b.Op), flattenConditions(b.RHS, b.Op)
	if parent != OpOr {
		return append(lhs, rhs...)
	}
	var joined []FetchCondition
	for _, op := range append(lhs, rhs...) {
		for _, conds := range op.branches {
			joined = append(joined, conds...)
		}
	}
	return []conditionOperation{{branches: [][]FetchCondition{joined}}}
}

// orBranches appends to branches, in order, the branches of the OR b and of
// the ORs directly under it, which the reference flattens into the one OR
// operation of the outermost. The caller deduplicates them once: dropping
// each branch that repeats an earlier one leaves the same branches whether
// the ORs beneath were deduplicated first or not, and once builds each
// branch's key once, however long the chain of ORs.
func orBranches(b *BinaryOperation, branches [][]FetchCondition) [][]FetchCondition {
	for _, side := range []FieldExpression{b.LHS, b.RHS} {
		if or, ok := side.(*BinaryOperation); ok && or.Op == OpOr {
			branches = orBranches(or, branches)
			continue
		}
		for _, op := range flattenConditions(side, OpOr) {
			branches = append(branches, op.branches...)
		}
	}
	return branches
}

// uniqueBranches drops each branch that repeats an earlier one condition for
// condition (deduplicateConditionBranches).
func uniqueBranches(branches [][]FetchCondition) [][]FetchCondition {
	seen := make(map[string]struct{}, len(branches))
	out := branches[:0]
	for _, branch := range branches {
		key := conditionsKey(branch)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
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
