package ast

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"
)

// MaxConditionGroups is the most condition groups a tag-discovery query may
// expand to: reference Tempo's DefaultMaxConditionGroupsPerTagQuery.
const MaxConditionGroups = 100

// ErrTooManyConditionGroups is returned when a tag-discovery query's OR
// branches expand past MaxConditionGroups, as reference Tempo's
// ErrMaxConditionGroupsPerTagQueryReached is.
var ErrTooManyConditionGroups = errors.New("maximum condition groups reached")

// ConditionGroups are the condition groups reference Tempo narrows tag
// discovery by (pkg/traceql/lenient_extract.go ExtractConditionGroups):
// one group per combination of the OR branches of a query's first spanset
// filter, each the conditions its comparisons hand the fetch layer that
// carry a predicate, in the order the reference holds them.
//
// The groups are held as parts, in order, rather than as copies: a run of
// conditions every group holds, the conditions of AND operations, is held
// once, and an OR holds each of its branches once, of which each group
// holds one (Branch). Group returns a group's conditions.
type ConditionGroups struct {
	parts []ConditionPart
	// positions are the positions, in the order the groups are counted, of
	// the groups held: those that hold a condition.
	positions []int
}

// ConditionPart is a run of the conditions of a filter's condition
// operations as each group holds it: one branch, which every group holds,
// or the branches of an OR, of which each group holds one.
type ConditionPart struct {
	// Branches are the part's branches, each its conditions in order.
	Branches [][]FetchCondition
	// cycle is the number of consecutive groups, in the order they are
	// counted, that hold the same branch of the part: the product of the
	// branch counts of the ORs before it, and one for a part of one branch.
	cycle int
}

// Len is the number of groups.
func (g ConditionGroups) Len() int { return len(g.positions) }

// Parts are the groups' parts, in order.
func (g ConditionGroups) Parts() []ConditionPart { return g.parts }

// Branch is the index, among part's Branches, of the branch group i
// holds.
func (g ConditionGroups) Branch(i int, part ConditionPart) int {
	return g.positions[i] / part.cycle % len(part.Branches)
}

// Group returns the conditions of group i, in order.
func (g ConditionGroups) Group(i int) []FetchCondition {
	var conds []FetchCondition
	for _, p := range g.parts {
		conds = append(conds, p.Branches[g.Branch(i, p)]...)
	}
	return conds
}

// ExtractConditionGroups returns the condition groups reference Tempo
// narrows tag discovery by (ExtractConditionGroups): query, trimmed, is
// parsed leniently (ParseLenient) and validated, the expression of its
// first spanset filter is expanded into one group per combination of OR
// branches, each an AND of the conditions its comparisons hand the fetch
// layer, and the conditions with no predicate are dropped.
//
// It returns no group, which narrows nothing, for an empty query, one that
// does not parse or validate, one whose pipeline does not open with a
// spanset filter (a spanset operation, a scalar filter), and one with a
// group left with no condition. It returns ErrTooManyConditionGroups when
// the OR branches expand past MaxConditionGroups. Either way no group is
// copied: the cost is linear in the query.
func ExtractConditionGroups(query string) (ConditionGroups, error) {
	head := leadingSpansetFilter(query)
	if head == nil {
		return ConditionGroups{}, nil
	}
	w := newConditionWalk()
	return w.groups(w.operations(head.Expression, nil))
}

// TooManyConditionGroupsError is the client error for a tag-discovery query
// past MaxConditionGroups, worded as reference Tempo words it.
func TooManyConditionGroupsError() error {
	return fmt.Errorf("%w (limit: %d). Reduce the number of OR conditions in the query", ErrTooManyConditionGroups, MaxConditionGroups)
}

// leadingSpansetFilter trims query, parses it leniently and returns the
// spanset filter its pipeline opens with, looking into nested pipelines, or
// nil when the query is empty, does not parse or validate, or opens with
// anything else.
func leadingSpansetFilter(query string) *SpansetFilter {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	root, err := ParseLenient(query)
	if err != nil || root.validate() != nil {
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

// conditionRange is the range [start, end) of a conditionWalk's conditions.
type conditionRange struct{ start, end int }

// conditionOperation is one operand of the expanded expression: an AND of
// the conditions of its single branch, or an OR of its branches.
type conditionOperation struct {
	or       bool
	branches []conditionRange
}

// conditionWalk walks a filter into its condition operations as the
// reference does (flattenExprToOperations): an AND distributes its two
// sides as operations of their own, an OR gathers the branches of its chain
// of ORs, each kept once, into one OR operation, and inside an OR branch an
// AND joins all the conditions beneath it into the branch. Any other
// expression is a leaf, whose conditions are the ones it hands the fetch
// layer.
//
// The walk writes every condition into one slice, in the order it meets
// them, so each operation, each branch and each run of operations is a
// range of it, and a branch holding an AND holds the conditions beneath
// without copying them. A branch that repeats an earlier branch of its
// chain condition for condition (the reference's
// deduplicateConditionBranches) is cut off the end of the slice as soon as
// it is written. Each branch is told from the earlier ones by a hash of
// its conditions, read off prefix hashes in constant time, and compared
// condition by condition only with one that hashes alike. So the walk is
// linear in the filter however its ANDs and ORs nest.
type conditionWalk struct {
	conds []FetchCondition
	// ids numbers each condition by its key (conditionKey): two conditions
	// share a number exactly when their keys are equal.
	ids   []uint64
	byKey map[string]uint64
	// prefixes[i] is the hash of ids[:i] (sequenceHashBase), and powers[n]
	// is sequenceHashBase to the n.
	prefixes, powers []uint64
}

func newConditionWalk() *conditionWalk {
	return &conditionWalk{byKey: map[string]uint64{}, prefixes: []uint64{0}, powers: []uint64{1}}
}

// operations appends to ops the condition operations of e, a field
// expression no OR is above.
func (w *conditionWalk) operations(e FieldExpression, ops []conditionOperation) []conditionOperation {
	if b, ok := e.(*BinaryOperation); ok {
		switch b.Op {
		case OpAnd:
			return w.operations(b.RHS, w.operations(b.LHS, ops))
		case OpOr:
			return append(ops, conditionOperation{or: true, branches: w.orBranches(b, nil, map[uint64][]int{})})
		}
	}
	start := len(w.conds)
	w.leaf(e)
	return append(ops, conditionOperation{branches: []conditionRange{{start, len(w.conds)}}})
}

// orBranches writes the branches of the chain of ORs b heads, in order,
// each a side of an OR of the chain that is not itself an OR, and appends
// to branches those it keeps: a branch repeating one kept before it is cut
// off as soon as it is written. seen holds, by hash, the index in branches
// of each branch kept.
func (w *conditionWalk) orBranches(b *BinaryOperation, branches []conditionRange, seen map[uint64][]int) []conditionRange {
	for _, side := range [...]FieldExpression{b.LHS, b.RHS} {
		if or, ok := side.(*BinaryOperation); ok && or.Op == OpOr {
			branches = w.orBranches(or, branches, seen)
			continue
		}
		start := len(w.conds)
		w.write(side)
		branch := conditionRange{start, len(w.conds)}
		h := w.hash(branch)
		if slices.ContainsFunc(seen[h], func(i int) bool { return w.same(branches[i], branch) }) {
			w.cut(start)
			continue
		}
		seen[h] = append(seen[h], len(branches))
		branches = append(branches, branch)
	}
	return branches
}

// write writes the conditions of e as an OR branch holds them: a leaf's,
// those of both sides of an AND, and those of the branches an OR chain
// keeps.
func (w *conditionWalk) write(e FieldExpression) {
	if b, ok := e.(*BinaryOperation); ok {
		switch b.Op {
		case OpAnd:
			w.write(b.LHS)
			w.write(b.RHS)
			return
		case OpOr:
			w.orBranches(b, nil, map[uint64][]int{})
			return
		}
	}
	w.leaf(e)
}

// leaf writes the conditions the leaf e hands the fetch layer.
func (w *conditionWalk) leaf(e FieldExpression) {
	c := fetchConditions{}
	c.field(e)
	for _, cond := range c.conds {
		w.push(cond)
	}
}

// push writes c after the walk's conditions.
func (w *conditionWalk) push(c FetchCondition) {
	key := conditionKey(c)
	id, ok := w.byKey[key]
	if !ok {
		id = uint64(len(w.byKey)) + 1
		w.byKey[key] = id
	}
	w.conds = append(w.conds, c)
	w.ids = append(w.ids, id)
	w.prefixes = append(w.prefixes, reduceSequenceHash(mulSequenceHash(w.prefixes[len(w.prefixes)-1], sequenceHashBase)+id))
	if len(w.powers) <= len(w.conds) {
		w.powers = append(w.powers, mulSequenceHash(w.powers[len(w.powers)-1], sequenceHashBase))
	}
}

// cut drops the walk's conditions from position n on.
func (w *conditionWalk) cut(n int) {
	w.conds, w.ids, w.prefixes = w.conds[:n], w.ids[:n], w.prefixes[:n+1]
}

// hash is the hash of the numbers of the conditions in r.
func (w *conditionWalk) hash(r conditionRange) uint64 {
	return reduceSequenceHash(w.prefixes[r.end] + sequenceHashModulus - mulSequenceHash(w.prefixes[r.start], w.powers[r.end-r.start]))
}

// same reports whether a and b hold the same conditions in the same order.
func (w *conditionWalk) same(a, b conditionRange) bool {
	return slices.Equal(w.ids[a.start:a.end], w.ids[b.start:b.end])
}

// conditionKey is what OR branches are told apart by, condition by
// condition: the attribute as it prints, the operator and the operand, as
// the reference's deduplication keys them. The reference prints an
// intrinsic one way whatever scope spelled it (its parser reads
// `span:name` as the intrinsic `name`), so the attribute prints with its
// spelling dropped.
func conditionKey(c FetchCondition) string {
	a := c.Attribute
	a.Spelling = IntrinsicNone
	return a.String() + "\x00" + c.Op.String() + "\x00" + strconv.Quote(c.Operand.String())
}

// sequenceHashBits is the exponent of the Mersenne prime 2^61-1
// (sequenceHashModulus) the hash of a sequence of condition numbers is taken
// modulo: the sum of the numbers, each times the base to the count of
// numbers after it.
const sequenceHashBits = 61

// sequenceHashModulus is 2^sequenceHashBits-1.
const sequenceHashModulus = 1<<sequenceHashBits - 1

// productWordBits is the width of the two words bits.Mul64 returns a
// product in.
const productWordBits = 64

// sequenceHashBase is the base of the hash, a residue drawn once per process
// from the system's secure source, so that no query can be written to make
// two of its branches hash alike.
var sequenceHashBase = func() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return smallestSequenceHashBase + binary.LittleEndian.Uint64(b[:])%(sequenceHashModulus-smallestSequenceHashBase)
}()

// smallestSequenceHashBase is the least base drawn: 0 and 1 would hash a
// sequence by its last number or by the sum of its numbers.
const smallestSequenceHashBase = 2

// mulSequenceHash is a times b modulo sequenceHashModulus, for a and b below
// it.
func mulSequenceHash(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	// a·b is hi·2^64 + lo, and 2^sequenceHashBits is 1 modulo
	// sequenceHashModulus: the bits from the sequenceHashBits-th up add to
	// the bits below them.
	return reduceSequenceHash(hi<<(productWordBits-sequenceHashBits) | lo>>sequenceHashBits + lo&sequenceHashModulus)
}

// reduceSequenceHash is v modulo sequenceHashModulus, for v below
// 2^(sequenceHashBits+2).
func reduceSequenceHash(v uint64) uint64 {
	v = v&sequenceHashModulus + v>>sequenceHashBits
	if v >= sequenceHashModulus {
		v -= sequenceHashModulus
	}
	return v
}

// conditionChoice is a run of the groups' conditions as the groups are
// counted (splitReqConditions): a run every group holds, when cycle is
// zero, or the branches of an OR, of which the k-th group holds the one at
// (k / cycle) % len(branches).
type conditionChoice struct {
	branches []conditionRange
	cycle    int
}

// groups returns the condition groups ops expand to, as the reference
// expands and filters them (splitReqConditions, then
// ExtractConditionGroups): the groups are counted in mixed radix, the first
// OR varying fastest and every later one advancing once per full cycle of
// the ones before it, the cycle saturating at MaxConditionGroups; past it,
// every counted group holds an OR's first branch. A group holding no
// condition is dropped, a group holding no condition with a predicate
// narrows nothing, and an expansion past MaxConditionGroups is refused.
//
// No group is built to decide that. Every group holds the runs that do not
// vary, so their flags are read once, and a group's own come from the ORs
// that vary, at most one per doubling of the groups. Under the cap, the
// groups are held as those runs and ORs.
func (w *conditionWalk) groups(ops []conditionOperation) (ConditionGroups, error) {
	preds, before := w.predicateConditions()
	nonEmpty := func(r conditionRange) bool { return r.end > r.start }
	predicated := func(r conditionRange) bool { return before[r.end] > before[r.start] }

	product, cycle := 1, 1
	var choices []conditionChoice
	held, heldPredicate := false, false
	for _, op := range ops {
		if op.or {
			product = min(product*len(op.branches), MaxConditionGroups+1)
		}
		if op.or && len(op.branches) > 1 && cycle < MaxConditionGroups {
			choices = append(choices, conditionChoice{branches: op.branches, cycle: cycle})
			cycle = min(cycle*len(op.branches), MaxConditionGroups)
			continue
		}
		every := op.branches[0]
		held = held || nonEmpty(every)
		heldPredicate = heldPredicate || predicated(every)
		if k := len(choices) - 1; k >= 0 && choices[k].cycle == 0 && choices[k].branches[0].end == every.start {
			choices[k].branches[0].end = every.end
			continue
		}
		choices = append(choices, conditionChoice{branches: []conditionRange{every}})
	}

	var positions []int
	for k := range min(product, MaxConditionGroups) {
		holds, holdsPredicate := held, heldPredicate
		for _, c := range choices {
			if c.cycle > 0 {
				r := c.branches[k/c.cycle%len(c.branches)]
				holds = holds || nonEmpty(r)
				holdsPredicate = holdsPredicate || predicated(r)
			}
		}
		if !holds {
			continue
		}
		if !holdsPredicate {
			return ConditionGroups{}, nil
		}
		positions = append(positions, k)
	}
	if product > MaxConditionGroups {
		return ConditionGroups{}, TooManyConditionGroupsError()
	}

	of := func(r conditionRange) []FetchCondition {
		return slices.Clip(preds[before[r.start]:before[r.end]])
	}
	parts := make([]ConditionPart, 0, len(choices))
	for _, c := range choices {
		if c.cycle == 0 {
			if predicated(c.branches[0]) {
				parts = append(parts, ConditionPart{Branches: [][]FetchCondition{of(c.branches[0])}, cycle: 1})
			}
			continue
		}
		branches := make([][]FetchCondition, len(c.branches))
		for i, r := range c.branches {
			branches[i] = of(r)
		}
		parts = append(parts, ConditionPart{Branches: branches, cycle: c.cycle})
	}
	return ConditionGroups{parts: parts, positions: positions}, nil
}

// predicateConditions returns the walk's conditions that carry a predicate,
// in order, and for each position i of the walk's conditions, up to their
// end, the number of them before i.
func (w *conditionWalk) predicateConditions() (preds []FetchCondition, before []int) {
	before = make([]int, len(w.conds)+1)
	for i, c := range w.conds {
		before[i+1] = before[i]
		if c.Op != OpNone {
			preds = append(preds, c)
			before[i+1]++
		}
	}
	return preds, before
}
