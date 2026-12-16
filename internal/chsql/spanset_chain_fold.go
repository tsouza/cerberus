package chsql

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// spanset_chain_fold.go renders a tall chain of spanset operations in SQL
// that grows by a few bytes per run of the chain's steps and a filter per
// distinct operand, not by a subquery per operation.
//
// The relational rendering of a structural relation (structural_join.go)
// writes, for each relation of a chain, a closure over the spans table and a
// rootedness gate whose trace scope names every operand beneath it, and a
// set operation (set_op.go) writes both of its arms, each relation nested in
// the next. A chain of a few dozen structural relations, or a few hundred
// `||`, renders past the emitted-statement bound (emit_size_bound.go), and
// ClickHouse refuses a shorter one, nested past its max_subquery_depth or
// max_parser_depth. A chain renders relationally up to
// maxRelationalSpansetChain operations while that fits the bound, and in the
// form below otherwise.
//
// The chain is a left-deep tree whose operands are spanset filters over one
// Scan: the first operand, then a sequence of steps, each an operation over
// the spans so far and one operand. Each trace's spans are read once, as
// arrays: one entry per span, with its parent's position, the bounds of its
// siblings and of its children, its rootedness, and one flag per distinct
// operand. The steps are an arrayFold over one array literal, one integer
// per run of one step repeated, so the statement writes each distinct
// operand's filter and each run in a few bytes. A step reads its operand's
// flags once (spansetChain.fold), so that no lambda iterating over the
// chain's runs or a trace's spans copies every operand's flags at each
// element. A run applies its step up to
// spansetFoldSettleSteps times and reads whether the spans have settled,
// which a run of one relation over one operand does within a few steps; it
// applies the rest of the run only where they have not.
//
// The fold computes what the relational rendering computes:
//
//   - a span is one SpanId of the trace's spans in the relation's trace
//     window;
//   - a structural relation reads the spans so far through the rootedness
//     gate (rootedStructuralLeftSub): those reachable from a root within the
//     recursion depth cap;
//   - `>>` and `<<` relate spans within that cap of each other, through
//     spans of the trace window, as the closure walks them;
//   - a negated relation keeps the operand's spans no gated span relates
//     to; a union relation keeps the spans of both sides that take part;
//   - `&&` keeps both sides' spans where both sides hold one, and `||` both
//     sides' spans.
//
// The answer is the rows of the chain's last operand whose span the fold
// keeps, for a relation that answers with that operand's spans, and one row
// per kept span otherwise, as the relational rendering's identity dedup
// keeps one.

// spansetFoldOps lists the operations the fold computes; an operation's
// code in the fold is its position in the list, from 1.
var spansetFoldOps = []string{
	string(chplan.StructuralChild), string(chplan.StructuralParent), string(chplan.StructuralSibling),
	string(chplan.StructuralDescendant), string(chplan.StructuralAncestor),
	string(chplan.StructuralNotChild), string(chplan.StructuralNotParent), string(chplan.StructuralNotSibling),
	string(chplan.StructuralNotDescendant), string(chplan.StructuralNotAncestor),
	string(chplan.StructuralUnionChild), string(chplan.StructuralUnionParent), string(chplan.StructuralUnionSibling),
	string(chplan.StructuralUnionDescendant), string(chplan.StructuralUnionAncestor),
	string(chplan.SetIntersect), string(chplan.SetUnion),
}

// spansetFoldSettleSteps is how many times the fold applies a run of one
// step before it reads whether the spans have settled: into a fixed set, or
// a cycle of two, which `~` over two siblings makes. The spans a run of one
// structural relation keeps walk at most the default recursion depth cap
// down or up the tree before they settle, so twice that cap leaves room for
// both directions. Past it, a run whose spans have not settled applies its
// remaining steps one by one: the bound changes the fold's cost, never its
// answer.
const spansetFoldSettleSteps = 2 * defaultStructuralRecursionDepth

// spansetChainStep is one run of a chain's steps: count applications of the
// operation op (its code in spansetFoldOps) over the operand at index
// operand of the chain's distinct operands, keeping only the spans in the
// statement window when rows is 1.
type spansetChainStep struct {
	op, operand, count, rows int
}

// spansetChain is a chain of spanset operations the fold renders.
type spansetChain struct {
	top  chplan.Node
	scan *chplan.Scan
	// annotate is the nested-set numbering the operands read the Scan's
	// spans through, nil for operands over the Scan itself; beneath holds,
	// for each distinct operand, the conjuncts of its filters beneath the
	// numbering, which its predicate holds too. base is what the operands'
	// predicates are read on: the Scan, or the numbering of the spans every
	// operand reads (numberedBase).
	annotate *chplan.NestedSetAnnotate
	beneath  [][]chplan.Expr
	base     chplan.Node
	// operands are the distinct predicates of the chain's operands, nil for
	// an operand that is the whole Scan; first is the index of the chain's
	// first operand among them.
	operands []chplan.Expr
	distinct distinctOperands
	first    int
	steps    []spansetChainStep
	// relation is one of the chain's structural relations, which all carry
	// the same columns, window, phase-B restriction and depth cap; nil for a
	// chain of set operations alone.
	relation                    *chplan.StructuralJoin
	traceIDColumn, spanIDColumn string
	// ops are the codes of the operations the chain's steps apply, and
	// structural whether one of them is a structural relation.
	ops        []int
	structural bool
	// rows is the statement window a union relation answering with its
	// rows keeps its spans in (StructuralJoin.RowsStartNano), the one
	// window every such relation of the chain reads; nil for none.
	rows *[2]int64
	// capturedOperands is the most distinct operands whose flags the fold
	// reads from each span's flags (maxCapturedFoldOperands).
	capturedOperands int
}

// maxRelationalSpansetChain is the most operations a chain the fold can
// render renders relationally. Each relation nests about five subqueries
// in the next: measured on chDB 26.5 through /api/search, a chain of `>>`
// took 1.2 s at 3 relations and 10 s at 8, and ClickHouse refused it at 20
// (max_subquery_depth); a chain of `||` took 33 s at 40 operations and was
// refused at 90 (max_parser_depth). The fold answers in well under a second
// at any height. Every chain of the spec and compatibility corpora is
// shorter.
const maxRelationalSpansetChain = 8

// emitSpansetOperation renders n, a structural relation or a set operation,
// with relational, unless n heads a chain the fold can render that is
// longer than maxRelationalSpansetChain or whose relational rendering is
// past the emitted-statement bound. The relations inside a chain render
// relationally: only the chain's head falls back.
func (e *emitter) emitSpansetOperation(n chplan.Node, relational func() error) error {
	if e.renderingSpansetChain || e.unfoldableSpansetChains[n] {
		return relational()
	}
	chain, ok := e.spansetChainOf(n)
	if !ok {
		return relational()
	}
	fold := func() error { return e.emitSpansetChainFold(chain) }
	if chain.folds(e.literals != nil) {
		return fold()
	}
	return e.renderWithinBound(func() error {
		e.renderingSpansetChain = true
		defer func() { e.renderingSpansetChain = false }()
		return relational()
	}, fold)
}

// renderWithinBound renders with first, unless what first renders is past
// the emitted-statement bound once its arguments are written in, as the
// client writes them, or fails so beneath it; then it discards what first
// wrote, the sub-statements it recorded for the shared-subplan hoisting and
// the lists of literals it named for the compact form (literal_tables.go),
// and renders with fallback.
func (e *emitter) renderWithinBound(first, fallback func() error) error {
	restore := e.checkpoint()
	written, args, scans := e.b.String(), len(e.args), e.physicalScans
	err := first()
	if err == nil && inlinedLength(e.b.Len()-len(written), e.args[args:]) <= e.emittedSQLByteBound() {
		return nil
	}
	if err != nil && !errors.Is(err, ErrEmittedSQLTooLarge) {
		return err
	}
	e.b.Reset()
	e.b.WriteString(written)
	e.args, e.physicalScans = e.args[:args], scans
	restore()
	return fallback()
}

// fragWithinBound is renderWithinBound for a Frag the caller splices: the
// Frag first builds, unless it renders past the emitted-statement bound
// once its arguments are written in, or fails so; then the one fallback
// builds.
func (e *emitter) fragWithinBound(first, fallback func() (Frag, error)) (Frag, error) {
	restore := e.checkpoint()
	f, err := first()
	if err == nil {
		if sql, args := Render(f); inlinedLength(len(sql), args) <= e.emittedSQLByteBound() {
			return f, nil
		}
	} else if !errors.Is(err, ErrEmittedSQLTooLarge) {
		return nil, err
	}
	restore()
	return fallback()
}

// checkpoint returns a function that puts back the sub-statements recorded
// for the shared-subplan hoisting and the lists of literals named for the
// compact form (literal_tables.go) as they are now.
func (e *emitter) checkpoint() func() {
	var shared, literals func()
	if e.shared != nil {
		shared = e.shared.checkpoint()
	}
	if e.literals != nil {
		literals = e.literals.checkpoint()
	}
	return func() {
		if shared != nil {
			shared()
		}
		if literals != nil {
			literals()
		}
	}
}

// inlinedLength is the length of a statement of n bytes once each of its
// args is written in place of its `?`, as clickhouse-go writes it: a string
// quoted, with each quote, backslash and NUL escaped; an integer as Go formats
// it; a float as Go formats it in a cast to Float64; a bool as 1 or 0; any
// other value in at most inlinedValueBytes.
func inlinedLength(n int, args []any) int64 {
	const inlinedValueBytes = 40
	total := int64(n)
	for _, a := range args {
		switch v := a.(type) {
		case string:
			total += int64(len(v) + strings.Count(v, "'") + strings.Count(v, `\`) + strings.Count(v, "\x00") + len("''"))
		case int64:
			total += int64(len(strconv.FormatInt(v, 10)))
		case int:
			total += int64(len(strconv.Itoa(v)))
		case float64:
			total += int64(len("cast(, 'Float64')") + len(strconv.FormatFloat(v, 'g', -1, 64)))
		case bool:
			total += int64(len("1"))
		default:
			total += inlinedValueBytes
		}
		total -= int64(len("?"))
	}
	return total
}

// folds reports whether the fold renders the chain whatever its relational
// rendering's size: a chain of more than maxRelationalSpansetChain
// operations, unless every one is `&&` and the statement renders in full
// (compact unset). A chain of `&&` alone renders relationally as one scan
// (emitter.fusableIntersect), whose window gate writes each operand's filter
// whole, which the compact form (literal_tables.go) does not shorten.
func (c *spansetChain) folds(compact bool) bool {
	return c.operations() > maxRelationalSpansetChain && (compact || !c.intersectsOnly())
}

// intersectsOnly reports whether every operation of the chain is `&&`,
// which renders relationally as one scan whatever the chain's height
// (emitter.fusableIntersect).
func (c *spansetChain) intersectsOnly() bool {
	return len(c.ops) == 1 && spansetFoldOps[c.ops[0]-1] == string(chplan.SetIntersect)
}

// checkpoint returns a function that puts s back as it is now.
func (s *sharedSubplans) checkpoint() func() {
	firstRender, repeated, declared := cloneMap(s.firstRender), cloneMap(s.repeated), cloneMap(s.declared)
	ctes := len(s.ctes)
	return func() {
		s.firstRender, s.repeated, s.declared = firstRender, repeated, declared
		s.ctes = s.ctes[:ctes]
	}
}

// cloneMap is a copy of m, empty rather than nil.
func cloneMap[K comparable, V any](m map[K]V) map[K]V {
	if m == nil {
		return map[K]V{}
	}
	return maps.Clone(m)
}

// spansetChainOf reads n as a chain the fold renders: a left-deep tree of
// structural relations and set operations whose operands are spanset
// filters over one Scan. It records every relation of a chain it cannot
// read, down to the one it stops at, so that each of them falls back to
// the relational rendering without reading the chain again.
func (e *emitter) spansetChainOf(n chplan.Node) (*spansetChain, bool) {
	var spine []chplan.Node
	for {
		switch v := n.(type) {
		case *chplan.StructuralJoin:
			spine = append(spine, v)
			n = v.Left
			continue
		case *chplan.SetOperation:
			spine = append(spine, v)
			n = v.Left
			continue
		}
		break
	}
	chain, stop := readSpansetChain(spine, n)
	if chain != nil {
		// A set operation answers with its rows' columns, which an open
		// row type does not name.
		if _, set := chain.top.(*chplan.SetOperation); !set || !e.rowType(chain.top).Open {
			return chain, true
		}
		stop = 0
	}
	// The relations from the head down to the one the read stopped at hold
	// what stopped it; a chain beneath that one is read as its own.
	if e.unfoldableSpansetChains == nil {
		e.unfoldableSpansetChains = map[chplan.Node]bool{}
	}
	for _, s := range spine[:stop+1] {
		e.unfoldableSpansetChains[s] = true
	}
	return nil, false
}

// readSpansetChain reads the chain whose relations, head first, are spine,
// over the first operand base, or reports the index in spine of the
// relation it stopped at.
func readSpansetChain(spine []chplan.Node, base chplan.Node) (*spansetChain, int) {
	c := &spansetChain{top: spine[0], capturedOperands: maxCapturedFoldOperands}
	var ok bool
	if c.first, ok = c.operand(base); !ok {
		return nil, len(spine) - 1
	}
	for i := len(spine) - 1; i >= 0; i-- {
		var right chplan.Node
		var op string
		rows := 0
		switch v := spine[i].(type) {
		case *chplan.StructuralJoin:
			if !c.admitRelation(v) {
				return nil, i
			}
			right, op = v.Right, string(v.Op)
			if v.RowsStartNano != 0 || v.RowsEndNano != 0 {
				rows = 1
			}
		case *chplan.SetOperation:
			if !c.admitIdentity(v.TraceIDColumn, v.SpanIDColumn) {
				return nil, i
			}
			right, op = v.Right, string(v.Op)
		}
		code := slices.Index(spansetFoldOps, op) + 1
		operand, ok := c.operand(right)
		if code == 0 || !ok {
			return nil, i
		}
		if k := len(c.steps) - 1; k >= 0 && c.steps[k].op == code && c.steps[k].operand == operand && c.steps[k].rows == rows {
			c.steps[k].count++
		} else {
			c.steps = append(c.steps, spansetChainStep{op: code, operand: operand, count: 1, rows: rows})
		}
		if !slices.Contains(c.ops, code) {
			c.ops = append(c.ops, code)
		}
	}
	c.structural = c.relation != nil
	if !c.numberedBase() {
		return nil, len(spine) - 1
	}
	return c, -1
}

// admitIdentity reports whether the chain's identity columns are these,
// fixing them at the first relation or set operation.
func (c *spansetChain) admitIdentity(traceID, spanID string) bool {
	if traceID == "" || spanID == "" {
		return false
	}
	if c.traceIDColumn == "" {
		c.traceIDColumn, c.spanIDColumn = traceID, spanID
	}
	return c.traceIDColumn == traceID && c.spanIDColumn == spanID
}

// admitRelation reports whether j reads the chain's spans as its other
// relations do: the same columns, trace window, statement window,
// phase-B restriction and depth cap.
func (c *spansetChain) admitRelation(j *chplan.StructuralJoin) bool {
	if j.ParentSpanIDColumn == "" || !c.admitIdentity(j.TraceIDColumn, j.SpanIDColumn) {
		return false
	}
	if j.RowsStartNano != 0 || j.RowsEndNano != 0 {
		rows := [2]int64{j.RowsStartNano, j.RowsEndNano}
		if c.rows == nil {
			c.rows = &rows
		} else if *c.rows != rows {
			return false
		}
	}
	r := c.relation
	if r == nil {
		c.relation = j
		return true
	}
	return r.ParentSpanIDColumn == j.ParentSpanIDColumn &&
		effectiveRecursionDepth(r.MaxDepth) == effectiveRecursionDepth(j.MaxDepth) &&
		r.TimestampColumn == j.TimestampColumn &&
		r.WindowStartNano == j.WindowStartNano && r.WindowEndNano == j.WindowEndNano &&
		slices.Equal(r.TraceIDRestriction, j.TraceIDRestriction) &&
		r.TraceIDExternalTable == j.TraceIDExternalTable
}

// operand returns the index of n's predicate among the chain's distinct
// operands, adding it, when n is a spanset filter over the chain's Scan, or
// over the chain's nested-set numbering of it (numberedOperandOf), whose
// predicate is a row predicate (gateSafePredicate) that raises no error.
func (c *spansetChain) operand(n chplan.Node) (int, bool) {
	pred, scan, _, ok := filterChainOverScan(n)
	var annotate *chplan.NestedSetAnnotate
	var beneath []chplan.Expr
	if !ok {
		pred, beneath, scan, annotate, ok = numberedOperandOf(n)
	}
	if !ok || !gateSafePredicate(pred) || raisesError(pred) {
		return 0, false
	}
	if c.scan == nil {
		c.scan, c.annotate = scan, annotate
	} else if !c.scan.Equal(scan) || !sameNumbering(c.annotate, annotate) {
		return 0, false
	}
	if i, ok := c.distinct.find(c.operands, pred); ok {
		return i, true
	}
	c.operands = append(c.operands, pred)
	c.beneath = append(c.beneath, beneath)
	c.distinct.add(pred, len(c.operands)-1)
	return len(c.operands) - 1, true
}

// distinctOperands finds an operand's index among a chain's distinct
// operands by the hash of its predicate (exprKeys), comparing it with Equal
// only to those of the same hash, so reading a chain of thousands of
// distinct operands is linear in them. A predicate the hash does not read
// whole is compared with every such predicate, and a nil one with the nil
// one.
type distinctOperands struct {
	keys    *exprKeys
	byHash  map[uint64][]int
	inexact []int
	whole   int
}

// find returns the index of pred among operands.
func (d *distinctOperands) find(operands []chplan.Expr, pred chplan.Expr) (int, bool) {
	if pred == nil {
		return d.whole - 1, d.whole > 0
	}
	candidates := d.inexact
	if key := d.key(pred); key.exact {
		candidates = d.byHash[key.hash]
	}
	for _, i := range candidates {
		if operands[i].Equal(pred) {
			return i, true
		}
	}
	return 0, false
}

// add records pred as the operand at index i.
func (d *distinctOperands) add(pred chplan.Expr, i int) {
	if pred == nil {
		d.whole = i + 1
		return
	}
	if key := d.key(pred); key.exact {
		d.byHash[key.hash] = append(d.byHash[key.hash], i)
	} else {
		d.inexact = append(d.inexact, i)
	}
}

// key is pred's hash, the hashing set up on first use.
func (d *distinctOperands) key(pred chplan.Expr) exprKey {
	if d.keys == nil {
		d.keys, d.byHash = newExprKeys(), map[uint64][]int{}
	}
	return d.keys.of(pred)
}

// numberedOperandOf reads n as filters, and pure column projections, over
// a nested-set numbering of filters over a Scan: pred is the conjunction of
// every filter's predicate, those beneath the numbering first, and beneath
// the conjuncts of those beneath it.
func numberedOperandOf(n chplan.Node) (pred chplan.Expr, beneath []chplan.Expr, scan *chplan.Scan, annotate *chplan.NestedSetAnnotate, ok bool) {
	var above []chplan.Expr
	for annotate == nil {
		switch v := n.(type) {
		case *chplan.Filter:
			above = appendNonNilExprs(above, v.Predicate)
			n = v.Input
		case *chplan.Project:
			if !isPureColumnProjection(v.Projections) {
				return nil, nil, nil, nil, false
			}
			n = v.Input
		case *chplan.NestedSetAnnotate:
			annotate = v
		default:
			return nil, nil, nil, nil, false
		}
	}
	for n = annotate.Input; scan == nil; {
		switch v := n.(type) {
		case *chplan.Filter:
			if v.Predicate != nil {
				beneath = append(beneath, flattenAnd(v.Predicate)...)
			}
			n = v.Input
		case *chplan.Scan:
			scan = v
		default:
			return nil, nil, nil, nil, false
		}
	}
	slices.Reverse(above)
	return conjoinExprs(append(slices.Clone(beneath), above...)), beneath, scan, annotate, true
}

// readsOnlyColumn reports whether x reads the column named col and no
// other, and no nested plan: a conjunct that holds of every row of a trace
// or of none, for the trace id column.
func readsOnlyColumn(x chplan.Expr, col string) bool {
	reads, only := false, true
	chplan.InspectExprNodes(x, func(e chplan.Expr) bool {
		if ref, ok := e.(*chplan.ColumnRef); ok {
			if ref.Name == col && ref.Qualifier == "" {
				reads = true
			} else {
				only = false
			}
		}
		return only
	}, func(chplan.Node) { only = false })
	return reads && only
}

// sameNumbering reports whether a and b number the spans alike: both nil,
// or numberings that differ in their input alone.
func sameNumbering(a, b *chplan.NestedSetAnnotate) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	y.Input = x.Input
	return x.Equal(&y)
}

// numberedBase sets the base the chain's operands' predicates are read on,
// and reports whether it can: the Scan for operands over it, and for
// operands over a nested-set numbering, a numbering of the Scan's spans.
//
// A span's position is its trace's alone, the same in every numbering
// whose input holds a span of the trace, so an operand's spans are the
// base's spans its predicate admits, the conjuncts beneath its numbering
// included. For a chain with a structural relation, which walks every span
// of a trace's tree, the base holds every span of the relation's trace
// window, which holds every operand's spans, in the traces the conjuncts
// beneath every operand's numbering that read the trace id alone admit; a
// conjunct that reads a span's other columns keeps the spans it rules out
// out of no tree. A chain of set operations reads its operands' rows alone:
// its operands must hold the same conjuncts beneath their numbering, and
// the base holds the spans they admit.
func (c *spansetChain) numberedBase() bool {
	c.base = c.scan
	if c.annotate == nil {
		return true
	}
	common := slices.Clone(c.beneath[0])
	for _, b := range c.beneath[1:] {
		common = slices.DeleteFunc(common, func(x chplan.Expr) bool { return !slices.ContainsFunc(b, x.Equal) })
	}
	input := common
	if c.structural {
		input = slices.DeleteFunc(slices.Clone(common), func(x chplan.Expr) bool { return !readsOnlyColumn(x, c.traceIDColumn) })
		for _, w := range c.traceWindowBounds() {
			if !slices.ContainsFunc(input, w.Equal) {
				input = append(input, w)
			}
		}
	} else if slices.ContainsFunc(c.beneath, func(b []chplan.Expr) bool { return len(b) != len(common) }) {
		return false
	}
	if len(input) == 0 {
		return false
	}
	base := *c.annotate
	base.Input = &chplan.Filter{Input: c.scan, Predicate: conjoinExprs(input)}
	c.base = &base
	return true
}

// raisesError reports whether pred calls throwIf: the fold reads every
// operand's predicate on every span of the trace window, where the
// relational rendering reads it only on the operand's own rows.
func raisesError(pred chplan.Expr) bool {
	raises := false
	if pred != nil {
		chplan.InspectExpr(pred, func(x chplan.Expr) bool {
			if f, ok := x.(*chplan.FuncCall); ok && f.Fn == chplan.FnThrowIf {
				raises = true
			}
			return !raises
		})
	}
	return raises
}

// The columns the fold's statement names, and the prefix of its lambda
// parameters (written where each lambda binds them). Each is an
// emitter-chosen identifier, prefixed so no column of the spans table shares
// it.
const (
	foldTrace   = "_sf_trace"
	foldSpan    = "_sf_span"
	foldParent  = "_sf_parent"
	foldFlag    = "_sf_flag"
	foldNodes   = "_sf_nodes"
	foldParents = "_sf_parents"
	foldSpans   = "_sf_spans"
	foldFlags   = "_sf_flags"
	foldInRows  = "_sf_in_rows"
	foldRuns    = "_sf_runs"
	foldRunOf   = "_sf_run_flags"
	foldCount   = "_sf_count"
	foldBySpan  = "_sf_by_span"
	foldStarts  = "_sf_starts"
	foldSorted  = "_sf_sorted"
	foldGroup   = "_sf_group"
	foldFirsts  = "_sf_firsts"
	foldGroupOf = "_sf_group_of"
	foldPos     = "_sf_pos"
	foldRoots   = "_sf_roots"
	foldSibFrom = "_sf_sib_from"
	foldSibTo   = "_sf_sib_to"
	foldKids    = "_sf_kids"
	foldKidFrom = "_sf_kid_from"
	foldKidTo   = "_sf_kid_to"
	foldDepth   = "_sf_depth"
	foldRooted  = "_sf_rooted"
	foldKept    = "_sf_kept"
	// The WITH relation sharedFoldInputs declares, suffixed by the
	// emitter's CTE counter, the array of marks a row of it carries, the
	// marks of a span, and the gate a row's marks read.
	foldRelation  = "_sf_rows_"
	foldMarks     = "_sf_marks"
	foldSpanMarks = "_sf_span_marks"
	foldGate      = "_sf_gate"
)

// The positions of the parent, the span and the flags in a node tuple, and
// of the two previous and the current spans in a run's settling state.
const (
	nodeParent = iota + 1
	nodeSpan
	nodeFlags
)

const (
	settleBeforeLast = iota + 1
	settleLast
	settleCurrent
)

// settleCycle is the length of the longest cycle a settled run is read as
// (spansetFoldSettleSteps): a run whose spans repeat every settleCycle
// steps takes, after the remaining steps, the spans of the step whose
// distance from the last settled one has the same remainder.
const settleCycle = 2

// foldLambda renders `(<params>) -> <body>`.
func foldLambda(body Frag, params ...string) Frag {
	return func(b *Builder) { b.Lambda(params, body) }
}

// foldBind renders `arrayMap(<param> -> <body>, [<value>])[1]`: body over
// value, bound to param once however often body reads it.
func foldBind(param string, value, body Frag) Frag {
	return Subscript(Call("arrayMap", foldLambda(body, param), Array(value)), InlineLit(1))
}

// foldRange renders `range(1, <n> + 1)`, the positions of an array of n.
func foldRange(n Frag) Frag {
	return Call("range", InlineLit(1), Add(n, InlineLit(1)))
}

// foldSelect renders `SELECT <cols> FROM (<from>)`.
func foldSelect(from *QueryBuilder, cols ...Frag) *QueryBuilder {
	return NewQuery().Select(cols...).From(from.Frag())
}

// keepCols renders each name as a bare column reference.
func keepCols(names ...string) []Frag {
	out := make([]Frag, len(names))
	for i, n := range names {
		out[i] = Col(n)
	}
	return out
}

// maxWrittenFoldOperands is the most distinct operands a fold reads from
// the inputs that write each operand's filter where they read it
// (writtenFoldInputs); a fold over more reads them from the inputs that
// write each distinct filter once (sharedFoldInputs). Both read the same
// rows; the written inputs cost ClickHouse more for each distinct operand,
// and the shared ones a little more for any. Measured on ClickHouse 26.8
// over 108,000 spans, the fold of a `>>` chain over 4 distinct operands took
// 100 ms written and 128 ms shared (best of five), over 15 operands 172 and
// 158, over 21 268 and 213, over 51 527 and 442, and over 100 1,553 and
// 1,284; chDB 26.5 measured the same order within its noise.
const maxWrittenFoldOperands = 16

// emitSpansetChainFold renders the chain's answer through the fold, from
// the inputs that write each operand's filter where they read it
// (writtenFoldInputs) for a chain of at most maxWrittenFoldOperands distinct
// operands whose statement that keeps within the emitted-statement bound,
// and from the inputs that write each distinct filter once
// (sharedFoldInputs) otherwise: with the disjunction of the operands' own
// filters that lets ClickHouse prune what it reads while the statement keeps
// within the bound, and without it past the bound.
func (e *emitter) emitSpansetChainFold(c *spansetChain) error {
	unpruned := func() error { return e.emitSpansetChainFoldFrom(c, e.sharedFoldInputs(false)) }
	shared := func() error {
		if e.literals != nil && e.literals.unprunedFolds {
			return unpruned()
		}
		return e.renderWithinBound(func() error { return e.emitSpansetChainFoldFrom(c, e.sharedFoldInputs(true)) }, unpruned)
	}
	if len(c.operands) > maxWrittenFoldOperands {
		return shared()
	}
	return e.renderWithinBound(func() error { return e.emitSpansetChainFoldFrom(c, e.writtenFoldInputs) }, shared)
}

// foldInputs is what the fold's statement reads of the chain's operands.
type foldInputs struct {
	// rows is the rows of the chain's operands: those of the spans the fold
	// reads that an operand's predicate admits.
	rows Frag
	// nodes is one row per span the fold reads (foldNodesQuery), and marks
	// the array of that span's flags, read in a row of nodes: one per
	// distinct operand, then the statement-window flag.
	nodes *QueryBuilder
	marks Frag
	// with declares on the statement what rows and nodes read, nil for
	// nothing.
	with func(*QueryBuilder) *QueryBuilder
}

// emitSpansetChainFoldFrom renders the chain's answer through the fold over
// the inputs inputs gives.
func (e *emitter) emitSpansetChainFoldFrom(c *spansetChain, inputs func(*spansetChain) (foldInputs, error)) error {
	in, err := inputs(c)
	if err != nil {
		return err
	}
	emit := func(sb *QueryBuilder) error {
		if in.with != nil {
			sb = in.with(sb)
		}
		return e.emitSelect(sb)
	}
	kept := foldSelect(c.foldSpans(in.nodes, in.marks), Col(foldTrace), As(Call("arrayJoin", Call("arrayFilter",
		foldLambda(BareIdent("_sf_k"), "_sf_s", "_sf_k"), Col(foldSpans), Col(foldKept))), foldSpan))
	switch top := c.top.(type) {
	case *chplan.StructuralJoin:
		if top.Op.IsUnion() {
			lo, hi := spansScanWindowFrags(top.TimestampColumn, top.RowsStartNano, top.RowsEndNano)
			return emit(c.foldedRows(in.rows, kept, structuralProjectionFrags(top, "R"), lo, hi))
		}
		answer, err := e.subqueryFrag(top.Right)
		if err != nil {
			return err
		}
		sb := NewQuery().
			Select(structuralProjectionFrags(top, "R")...).
			From(aliasedFrag(answer, "R")).
			Where(InSubquery(Tuple(qualColFrag("R", c.traceIDColumn), qualColFrag("R", c.spanIDColumn)), kept.Frag()))
		if f, ok := traceIDRestrictionFrag(top, qualColFrag("R", c.traceIDColumn)); ok {
			sb = sb.Where(f)
		}
		return emit(sb)
	default:
		var cols []Frag
		for _, col := range e.rowType(c.top).Columns {
			cols = append(cols, aliasedSideCol("R", col.Name, col.Name))
		}
		return emit(c.foldedRows(in.rows, kept, cols, nil, nil))
	}
}

// foldedRows renders one row of the chain's operands for each span the fold
// keeps, projected through cols over the rows aliased R, and within the
// window lo..hi when they are not nil.
func (c *spansetChain) foldedRows(rows Frag, kept *QueryBuilder, cols []Frag, lo, hi Frag) *QueryBuilder {
	conds := []Frag{InSubquery(Tuple(qualColFrag("R", c.traceIDColumn), qualColFrag("R", c.spanIDColumn)), kept.Frag())}
	return NewQuery().
		Select(cols...).
		From(aliasedFrag(rows, "R")).
		Where(appendNonNilFrags(conds, lo, hi)...).
		Limit(unionDedupLimitPerIdentity).
		LimitBy(Col(c.traceIDColumn), Col(c.spanIDColumn))
}

// operations is how many operations the chain applies.
func (c *spansetChain) operations() int {
	n := 0
	for _, st := range c.steps {
		n += st.count
	}
	return n
}

// flagCount is how many flags each span carries: one per distinct operand,
// and one marking the statement window when a relation keeps its spans in
// it.
func (c *spansetChain) flagCount() int {
	if c.rows != nil {
		return len(c.operands) + 1
	}
	return len(c.operands)
}

// operandRows is the rows of the chain's operands: the Scan's rows any
// operand's predicate admits.
func (c *spansetChain) operandRows() chplan.Node {
	var preds []chplan.Expr
	for _, p := range c.operands {
		if p == nil {
			return c.base
		}
		preds = append(preds, p)
	}
	pred := preds[0]
	for _, p := range preds[1:] {
		pred = &chplan.Binary{Op: chplan.OpOr, Left: pred, Right: p}
	}
	return &chplan.Filter{Input: c.base, Predicate: pred}
}

// scopeRows is rows of the chain's base that hold a superset of the traces
// its answer holds, and that ClickHouse reads once: those within the
// relations' trace window that one of the operands' own conjuncts admits
// and, when every operand reads one, one of their gates (operandMarks). Each
// operand's rows hold its own conjuncts and its gate, so the union of its
// rows is among them.
func (c *spansetChain) scopeRows() chplan.Node {
	var window []chplan.Expr
	if c.structural {
		window = c.traceWindowBounds()
	}
	m := c.operandMarks(window)
	conjuncts := slices.Clone(window)
	conjuncts = appendNonNilExprs(conjuncts, disjoinArms(m.own))
	if !slices.Contains(m.gateOf, 0) {
		gates := make([]chplan.Expr, len(m.gates))
		for i, g := range m.gates {
			gates[i] = conjoinExprs(g)
		}
		conjuncts = append(conjuncts, disjoinArms(gates))
	}
	return c.scanWithin(conjoinExprs(conjuncts))
}

// writtenFoldInputs reads the chain's operands with each operand's
// predicate written where it is read: the operands' rows as a filter of the
// Scan by their disjunction, and each span's flags as one column per
// distinct operand.
func (e *emitter) writtenFoldInputs(c *spansetChain) (foldInputs, error) {
	rows, err := e.subqueryFrag(c.operandRows())
	if err != nil {
		return foldInputs{}, err
	}
	var from Frag
	var conds []Frag
	if c.structural {
		traceIn := c.traceIn(rows)
		window, err := e.foldTraceWindow(c)
		if err != nil {
			return foldInputs{}, err
		}
		if from, err = e.spansFrom(c, traceIn); err != nil {
			return foldInputs{}, err
		}
		conds = append([]Frag{traceIn}, window...)
	} else {
		from = rows
	}
	var flags, marks []Frag
	for i, p := range c.operands {
		flag := Call("toUInt8", InlineLit(1))
		if p != nil {
			flag = Call("if", exprFrag(p), InlineLit(1), InlineLit(0))
		}
		flags = append(flags, As(Call("max", flag), foldFlag+strconv.Itoa(i)))
		marks = append(marks, Col(foldFlag+strconv.Itoa(i)))
	}
	if c.rows != nil {
		marks = append(marks, Col(c.rowsFlag()))
	}
	return foldInputs{rows: rows, nodes: c.foldNodesQuery(from, conds, flags), marks: Array(marks...)}, nil
}

// sharedFoldInputs reads the chain's operands with each distinct operand's
// predicate written once. A row of the spans carries an array of marks, one
// per distinct operand (operandMarks), which the operands' rows, the
// trace-id bound and the fold's spans all read: the rows with their marks
// are a WITH relation the statement declares, which ClickHouse inlines at
// each reading. With prune, the operands' rows also hold the disjunction of
// the operands' predicates (operandMarks.pruning), a second writing of each,
// which ClickHouse reads to prune what it scans as it reads
// writtenFoldInputs'; without it, those reads prune by the gates alone, and
// the marks write each run of operands of one comparison template as one
// array expression over their literals (emitter.ownMarks), as the compact
// form writes them: they prune nothing, and ClickHouse analyses the one
// expression in a fraction of the time it analyses a comparison per operand.
func (e *emitter) sharedFoldInputs(prune bool) func(*spansetChain) (foldInputs, error) {
	return func(c *spansetChain) (foldInputs, error) {
		var window []Frag
		var implied []chplan.Expr
		if c.structural {
			var err error
			if window, err = e.foldTraceWindow(c); err != nil {
				return foldInputs{}, err
			}
			implied = c.traceWindowBounds()
		}
		m := c.operandMarks(implied)
		var pruning Frag
		if prune {
			pruning = m.pruning(c.structural)
		}
		// The rows any operand admits hold one of the gates when every
		// operand reads one: ClickHouse reads that disjunction to prune what
		// it scans.
		var bound chplan.Expr
		if !slices.Contains(m.gateOf, 0) {
			gates := make([]chplan.Expr, len(m.gates))
			for i, g := range m.gates {
				gates[i] = conjoinExprs(g)
			}
			bound = disjoinArms(gates)
		}
		name := foldRelation + strconv.Itoa(e.nextCTESeq())
		// Each reading of the relation executes its body, as an inlined copy
		// would: it carries the body's physical scans, and the declaration
		// none.
		bodyScans := 0
		relation := func(b *Builder) { countPhysicalScans(bodyScans, BareIdent(name))(b) }
		marked := Call("has", Col(foldMarks), InlineLit(1))
		spanMarks := []Frag{As(Call("maxForEach", Col(foldMarks)), foldSpanMarks)}
		// The operands' rows are the relation's own columns.
		synthetic := []string{foldMarks}
		if m.gateColumn(c.structural) {
			synthetic = append(synthetic, foldGate)
		}
		var from Frag
		var rows, nodes *QueryBuilder
		var err error
		if c.structural {
			var boundFrag Frag
			if bound != nil {
				boundFrag = exprFrag(bound)
			}
			rows = NewQuery().Select(StarExcept(Star(), synthetic...)).From(relation).Where(appendNonNilFrags(nil, boundFrag, pruning, marked)...)
			traceIn := c.traceIn(rows.Frag())
			// The relation reads the trace window's spans. The reading that
			// keeps every span of a trace, the fold's, keeps the traces the
			// operands' rows hold; the others read the operands' rows, as
			// writtenFoldInputs' do.
			from, err = e.spansFrom(c, traceIn)
			nodes = c.foldNodesQuery(relation, []Frag{traceIn}, spanMarks)
		} else {
			// A chain of set operations reads the operands' rows alone: the
			// Scan's rows within the gates' disjunction and, with prune, the
			// disjunction of the operands' own conjuncts.
			from, err = e.subqueryFrag(c.scanWithin(bound))
			window = appendNonNilFrags(nil, pruning)
			rows = NewQuery().Select(StarExcept(Star(), synthetic...)).From(relation).Where(marked)
			nodes = c.foldNodesQuery(relation, []Frag{marked}, spanMarks)
		}
		if err != nil {
			return foldInputs{}, err
		}
		body, err := e.markedRows(c, m, from, window, !prune)
		if err != nil {
			return foldInputs{}, err
		}
		bodyScans = body.PhysicalScans
		marks := Col(foldSpanMarks)
		if c.rows != nil {
			marks = Call("arrayPushBack", marks, Col(c.rowsFlag()))
		}
		return foldInputs{
			rows:  rows.Frag(),
			nodes: nodes,
			marks: marks,
			with:  func(sb *QueryBuilder) *QueryBuilder { return sb.With(name, Subquery(body)) },
		}, nil
	}
}

// markedRows renders the rows of from within window with their marks: each
// operand's own conjuncts (ownMarks, a run of one comparison template as an
// array expression over its literals where listed is set), gated by the
// gate its operand reads, 1 or 0 whatever the predicate's type, NULL
// reading as 0, as the if of a flag column reads it. A gate is computed
// once for a row, in a column beneath the marks (gateColumn): a lambda
// computes what it reads of its row once for each element. The declaration
// counts no physical scan: each reading of it carries the rendering's.
func (e *emitter) markedRows(c *spansetChain, m operandMarks, from Frag, window []Frag, listed bool) (PreRenderedSQL, error) {
	params, arrays := []string{"_sf_m"}, []Frag{e.ownMarks(m.own, listed)}
	mark := Frag(BareIdent("_sf_m"))
	var gate Frag
	switch {
	case !m.gateColumn(c.structural):
	case m.uniform():
		gate = conjunctionFrag(m.gates[0])
		mark = And(mark, Col(foldGate))
	default:
		gates := []Frag{InlineLit(1)}
		for _, g := range m.gates {
			gates = append(gates, conjunctionFrag(g))
		}
		selectors := make([]Frag, len(m.gateOf))
		for i, k := range m.gateOf {
			selectors[i] = InlineLit(k + 1)
		}
		gate = Array(gates...)
		params, arrays = append(params, "_sf_g"), append(arrays, Array(selectors...))
		mark = And(mark, Subscript(Col(foldGate), BareIdent("_sf_g")))
	}
	body := NewQuery().Select(Star(), As(Call("arrayMap", append([]Frag{foldLambda(If(mark, InlineLit(1), InlineLit(0)), params...)}, arrays...)...), foldMarks))
	if gate == nil {
		body = body.From(from).Where(window...)
	} else {
		body = body.From(NewQuery().Select(Star(), As(gate, foldGate)).From(from).Where(window...).Frag())
	}
	body.WithSchemaStrategies(e.strategies)
	body.env = e
	sql, args, err := body.subquerySQL()
	return PreRenderedSQL{SQL: sql, Args: args, PhysicalScans: body.physicalScans()}, err
}

// operandMarks is how sharedFoldInputs writes the distinct operands'
// predicates: each operand's own conjuncts, nil for none, and its gate, the
// conjuncts it shares with another operand, such as a search window. Each
// distinct gate is written once: gateOf names each operand's, from 1, 0 for
// none. The conjuncts implied, which every row the marks are read on holds,
// are dropped.
type operandMarks struct {
	own    []chplan.Expr
	gates  [][]chplan.Expr
	gateOf []int
}

// operandMarks splits the distinct operands' predicates into their own
// conjuncts and their gates, dropping the conjuncts implied.
func (c *spansetChain) operandMarks(implied []chplan.Expr) operandMarks {
	var classes conjunctClasses
	held := make([][]*conjunctClass, len(c.operands))
	for i, p := range c.operands {
		if p == nil {
			continue
		}
		for _, x := range flattenAnd(p) {
			if slices.ContainsFunc(implied, x.Equal) {
				continue
			}
			if cl := classes.of(x); !slices.Contains(held[i], cl) {
				held[i] = append(held[i], cl)
				cl.holders++
			}
		}
	}
	m := operandMarks{own: make([]chplan.Expr, len(c.operands)), gateOf: make([]int, len(c.operands))}
	gateIndex := map[string]int{}
	for i, cls := range held {
		var own, shared []chplan.Expr
		var ids []int
		for _, cl := range cls {
			if cl.holders > 1 {
				shared, ids = append(shared, cl.expr), append(ids, cl.id)
			} else {
				own = append(own, cl.expr)
			}
		}
		m.own[i] = conjoinExprs(own)
		if len(shared) == 0 {
			continue
		}
		slices.Sort(ids)
		key := fmt.Sprint(ids)
		if _, ok := gateIndex[key]; !ok {
			m.gates = append(m.gates, shared)
			gateIndex[key] = len(m.gates)
		}
		m.gateOf[i] = gateIndex[key]
	}
	return m
}

// conjunctClass is the conjuncts Equal to expr, numbered id, and how many
// operands hold one.
type conjunctClass struct {
	expr        chplan.Expr
	id, holders int
}

// conjunctClasses finds a conjunct's class among those of its rendering,
// which Equal conjuncts share, so that finding it costs one rendering and
// the Equal tests of the few conjuncts that render alike.
type conjunctClasses struct {
	byRendering map[string][]*conjunctClass
	n           int
}

// of returns x's class, adding it.
func (cs *conjunctClasses) of(x chplan.Expr) *conjunctClass {
	key := fmt.Sprint(Render(exprFrag(x)))
	for _, cl := range cs.byRendering[key] {
		if cl.expr.Equal(x) {
			return cl
		}
	}
	if cs.byRendering == nil {
		cs.byRendering = map[string][]*conjunctClass{}
	}
	cs.n++
	cl := &conjunctClass{expr: x, id: cs.n}
	cs.byRendering[key] = append(cs.byRendering[key], cl)
	return cl
}

// pruning is the disjunction of the operands' predicates, less the
// conjuncts every row of the marked rows holds: an operand's own conjuncts
// and its gate, which a chain of set operations whose every operand reads
// the one gate holds in its rows already. ClickHouse reads it to prune what
// it scans, as it reads writtenFoldInputs' disjunction of the predicates.
// It is nil when an operand admits every row.
func (m operandMarks) pruning(structural bool) Frag {
	terms := make([]Frag, len(m.own))
	for i, own := range m.own {
		parts := appendNonNilExprs(nil, own)
		if k := m.gateOf[i]; k > 0 && m.gateColumn(structural) {
			parts = append(parts, m.gates[k-1]...)
		}
		if len(parts) == 0 {
			return nil
		}
		terms[i] = conjunctionFrag(parts)
	}
	return disjunctionCall(terms)
}

// gateColumn reports whether the marked rows carry a gate column: when an
// operand reads a gate, unless every operand of a chain of set operations
// reads the one gate, which its rows hold already.
func (m operandMarks) gateColumn(structural bool) bool {
	return len(m.gates) > 0 && (structural || !m.uniform())
}

// uniform reports whether every operand reads the one gate.
func (m operandMarks) uniform() bool {
	return len(m.gates) == 1 && !slices.ContainsFunc(m.gateOf, func(k int) bool { return k != 1 })
}

// appendNonNilExprs appends the non-nil exprs to out.
func appendNonNilExprs(out []chplan.Expr, exprs ...chplan.Expr) []chplan.Expr {
	for _, x := range exprs {
		if x != nil {
			out = append(out, x)
		}
	}
	return out
}

// disjunctionCall renders the disjunction of parts as one `or(…)` call,
// which ClickHouse parses no deeper for each part, where a chain of `OR`
// nests one parser level for each: a disjunction of a few hundred parts
// passes max_parser_depth.
func disjunctionCall(parts []Frag) Frag {
	if len(parts) == 1 {
		return parts[0]
	}
	return Call("or", parts...)
}

// traceIn is the membership of a span's trace in the traces of rows.
func (c *spansetChain) traceIn(rows Frag) Frag {
	return InSubquery(Col(c.traceIDColumn), NewQuery().Select(Col(c.traceIDColumn)).From(rows).Frag())
}

// scanWithin is the chain's base filtered by pred, the base itself for nil.
func (c *spansetChain) scanWithin(pred chplan.Expr) chplan.Node {
	if pred == nil {
		return c.base
	}
	return &chplan.Filter{Input: c.base, Predicate: pred}
}

// spansFrom is what the relation of a chain with a structural relation
// reads the trace window's spans from: the spans table, under the bound
// that it reads only the traces traceIn holds, or the numbering of the
// spans its operands read through.
func (e *emitter) spansFrom(c *spansetChain, traceIn Frag) (Frag, error) {
	if c.annotate != nil {
		return e.subqueryFrag(c.base)
	}
	return e.fromSpansScan(c.scan.Table, traceIDSetBound(traceIn))
}

// traceWindowBounds are the conjuncts of the trace window a chain's
// structural relations read, as an operand's predicate writes them.
func (c *spansetChain) traceWindowBounds() []chplan.Expr {
	j := c.relation
	if j.TimestampColumn == "" {
		return nil
	}
	var out []chplan.Expr
	if j.WindowStartNano != 0 {
		out = append(out, chplan.TimestampBound(chplan.OpGe, time.Unix(0, j.WindowStartNano), j.TimestampColumn))
	}
	if j.WindowEndNano != 0 {
		out = append(out, chplan.TimestampBound(chplan.OpLe, time.Unix(0, j.WindowEndNano), j.TimestampColumn))
	}
	return out
}

// foldTraceWindow bounds a chain with a structural relation to the spans
// of the relation's trace window, and to its phase-B trace ids, as the
// conjuncts of the scan of the trace window's spans.
func (e *emitter) foldTraceWindow(c *spansetChain) ([]Frag, error) {
	j := c.relation
	e.spansTable = c.scan.Table
	if err := requireSpansScanWindow(e.ctxSpansTable, c.scan.Table, j.TimestampColumn, j.WindowStartNano, j.WindowEndNano); err != nil {
		return nil, err
	}
	lo, hi := spansScanWindowFrags(j.TimestampColumn, j.WindowStartNano, j.WindowEndNano)
	conds := appendNonNilFrags(nil, lo, hi)
	if f, ok := traceIDRestrictionFrag(j, Col(c.traceIDColumn)); ok {
		conds = append(conds, f)
	}
	return conds, nil
}

// rowsFlag is the column of a span's statement-window flag.
func (c *spansetChain) rowsFlag() string {
	return foldFlag + strconv.Itoa(len(c.operands))
}

// foldNodesQuery renders one row per span of from's rows where conds hold:
// its trace, its SpanId, its parent's SpanId, the flags, and its
// statement-window flag when a relation keeps its spans in it. A chain with
// a structural relation reads every span of the traces the operands match in
// the relation's trace window, since the relations walk spans no operand
// matches; a chain of set operations reads the operands' rows alone.
func (c *spansetChain) foldNodesQuery(from Frag, conds, flags []Frag) *QueryBuilder {
	cols := []Frag{As(Col(c.traceIDColumn), foldTrace), As(Col(c.spanIDColumn), foldSpan)}
	if c.structural {
		cols = append(cols, As(Call("min", Col(c.relation.ParentSpanIDColumn)), foldParent))
	} else {
		cols = append(cols, As(InlineLit(""), foldParent))
	}
	cols = append(cols, flags...)
	if c.rows != nil {
		// The statement-window flag marks a span in the statement window,
		// every span when the relations name no timestamp column.
		flag := Call("toUInt8", InlineLit(1))
		lo, hi := spansScanWindowFrags(c.relation.TimestampColumn, c.rows[0], c.rows[1])
		if window := appendNonNilFrags(nil, lo, hi); len(window) > 0 {
			flag = Call("if", And(window...), InlineLit(1), InlineLit(0))
		}
		cols = append(cols, As(Call("max", flag), c.rowsFlag()))
	}
	return NewQuery().
		Select(cols...).
		From(from).
		Where(conds...).
		GroupBy(Col(c.traceIDColumn), Col(c.spanIDColumn))
}

// exprFrag renders x.
func exprFrag(x chplan.Expr) Frag {
	return func(b *Builder) { _ = b.Expr(x) }
}

// foldSpans renders, per trace, the spans' SpanIds and the spans the fold
// keeps, from nodes, whose rows carry each span's flags as marks. Each layer
// reads the columns the one beneath it computes: ClickHouse writes an alias
// out where it is read, so a lambda reading an alias of its own SELECT would
// analyse the alias's whole expression again at every read, and would copy
// what the alias reads for each element it iterates over.
func (c *spansetChain) foldSpans(nodes *QueryBuilder, marks Frag) *QueryBuilder {
	x := BareIdent("_sf_x")
	byTrace := NewQuery().
		Select(Col(foldTrace), As(Call("arraySort", Call("groupArray", Tuple(Col(foldParent), Col(foldSpan), marks))), foldNodes)).
		From(nodes.Frag()).
		GroupBy(Col(foldTrace))
	cols := []Frag{
		Col(foldTrace),
		As(Call("arrayMap", foldLambda(TupleIndex(x, nodeParent), "_sf_x"), Col(foldNodes)), foldParents),
		As(Call("arrayMap", foldLambda(TupleIndex(x, nodeSpan), "_sf_x"), Col(foldNodes)), foldSpans),
		As(Call("arrayMap", foldLambda(TupleIndex(x, nodeFlags), "_sf_x"), Col(foldNodes)), foldFlags),
		As(Call("length", Col(foldNodes)), foldCount),
	}
	if c.rows != nil {
		cols = append(cols, As(Call("arrayMap", foldLambda(Subscript(TupleIndex(x, nodeFlags), InlineLit(len(c.operands)+1)), "_sf_x"), Col(foldNodes)), foldInRows))
	}
	split := foldSelect(byTrace, cols...)
	if c.runFlagsRead() {
		runs := c.packedRuns()
		split = foldSelect(split, append(keepCols(append(c.spanColumns(), foldParents, foldCount)...),
			As(Array(runs...), foldRuns), As(c.runFlags(), foldRunOf))...)
	}
	if !c.structural {
		return foldSelect(split, Col(foldTrace), Col(foldSpans), As(c.fold(), foldKept))
	}
	return foldSelect(c.tree(split), Col(foldTrace), Col(foldSpans), As(c.fold(), foldKept))
}

// maxCapturedFoldOperands is the most distinct operands whose flags the
// fold's step reads from each span's flags, which the fold's lambda copies
// at every step (FunctionArrayFold clones the columns a lambda captures for
// each element): a chain of more distinct operands reads each run's
// operand's flags, laid out run by run beforehand (runFlags), as an array the
// fold iterates over alongside its runs, which it does not copy. The copy
// costs each step a byte per operand and span, so a chain of distinct
// operands past the bound would fold in time quadratic in them; the runs'
// flags cost a byte per run and span, held for the whole fold, so a tall
// chain repeating a few operands would hold far more than the operands'
// flags. Measured on ClickHouse 26.8 over 300,000 spans (10,411 in the trace
// window), the `>>` chain of 129 distinct `duration` filters folded in 282 ms
// and 22 MB reading the spans' flags and in 309 ms and 40 MB reading the
// runs' flags, and the chain of 1,000 `>>` over 17 filters repeated in 949
// ms and 16 MB against 1,187 ms and 123 MB; at 300 distinct filters the two
// took 2.8 and 2.6 s, and at 1,000 11.8 and 4.7 s.
const maxCapturedFoldOperands = 128

// runFlagsRead reports whether the fold reads each run's operand's flags
// from the runs' flags (runFlags) rather than from each span's flags.
func (c *spansetChain) runFlagsRead() bool {
	return len(c.operands) > c.capturedOperands
}

// spanColumns are a trace's spans and their flags, and the spans'
// statement-window flags when a relation keeps its spans in it.
func (c *spansetChain) spanColumns() []string {
	cols := []string{foldTrace, foldSpans, foldFlags}
	if c.rows != nil {
		cols = append(cols, foldInRows)
	}
	return cols
}

// foldColumns are the columns of a trace the layers beneath the fold carry
// to it: spanColumns, and the runs and their flags where the fold reads
// them.
func (c *spansetChain) foldColumns() []string {
	cols := c.spanColumns()
	if c.runFlagsRead() {
		cols = append(cols, foldRuns, foldRunOf)
	}
	return cols
}

// spanFlags renders, from each span's flags, the array of the flag at
// position k (k from 1) of every span: an operand's flags, or the
// statement-window flags.
func spanFlags(k Frag) Frag {
	m := BareIdent("_sf_m")
	return Call("arrayMap", foldLambda(Subscript(m, k), "_sf_m"), Col(foldFlags))
}

// runFlags renders the flags of each run's operand, run by run: each
// span's flags laid out operand by operand, the first operand's of every
// span, then the second's, by sorting them on their position in that order,
// and the operand's range of them for each run. It reads the spans' flags
// and the runs as columns of the layer beneath it, and every lambda it
// writes reads nothing of the trace but its span count.
func (c *spansetChain) runFlags() Frag {
	flags := int64(c.flagCount())
	n := Col(foldCount)
	i, r := BareIdent("_sf_i"), BareIdent("_sf_run")
	position := Call("toUInt32", Add(Mul(Mod(i, InlineLit(flags)), n), Call("intDiv", i, InlineLit(flags))))
	byOperand := Call("arraySort", foldLambda(BareIdent("_sf_o"), "_sf_v", "_sf_o"),
		Call("arrayFlatten", Col(foldFlags)),
		Call("arrayMap", foldLambda(position, "_sf_i"), Call("range", Call("toUInt32", Mul(n, InlineLit(flags))))))
	f := c.runFields(r)
	ranges := Call("arrayMap", foldLambda(Tuple(Add(Mul(Paren(Sub(f.operand, InlineLit(1))), n), InlineLit(1)), n), "_sf_run"), Col(foldRuns))
	return Call("arrayReduceInRanges", InlineLit("groupArray"), ranges, byOperand)
}

// tree renders, over split's per-trace arrays, what the structural
// relations read of the trace's tree. The spans are sorted by parent, then
// SpanId, so the children of one parent, and the siblings of a span, lie in
// one range of positions:
//
//   - _sf_pos, each span's parent's position, 0 for a parent not among the
//     spans;
//   - _sf_sib_from.._sf_sib_to, the range of the span and its siblings;
//   - _sf_kid_from.._sf_kid_to, the range of its children, empty for none;
//   - _sf_depth, the longest walk up the tree any span takes, up to the
//     recursion depth cap;
//   - _sf_rooted, whether a span is reachable from a root within the cap.
func (c *spansetChain) tree(split *QueryBuilder) *QueryBuilder {
	i, p, s, g := BareIdent("_sf_i"), BareIdent("_sf_p"), BareIdent("_sf_s"), BareIdent("_sf_g")
	keep := c.foldColumns()
	positions := foldRange(Col(foldCount))
	// The positions sorted by SpanId, and where each parent's group of
	// children starts.
	sorted := foldSelect(split, append(
		keepCols(append(keep, foldParents, foldCount)...),
		As(Call("arraySort", foldLambda(Subscript(Col(foldSpans), i), "_sf_i"), positions), foldBySpan),
		As(Call("arrayMap", foldLambda(Or(Eq(i, InlineLit(1)), Neq(p, Subscript(Col(foldParents), Sub(i, InlineLit(1))))), "_sf_p", "_sf_i"),
			Col(foldParents), positions), foldStarts),
	)...)
	grouped := foldSelect(sorted, append(
		keepCols(append(keep, foldParents, foldCount, foldBySpan)...),
		As(Call("arrayMap", foldLambda(Subscript(Col(foldSpans), i), "_sf_i"), Col(foldBySpan)), foldSorted),
		As(Call("arrayCumSum", Col(foldStarts)), foldGroup),
		As(Call("arrayFilter", foldLambda(s, "_sf_i", "_sf_s"), positions, Col(foldStarts)), foldFirsts),
	)...)
	// Each group's parent, sorted as the groups are.
	grouped = foldSelect(grouped, append(
		keepCols(append(keep, foldParents, foldCount, foldBySpan, foldSorted, foldGroup, foldFirsts)...),
		As(Call("arrayMap", foldLambda(Subscript(Col(foldParents), i), "_sf_i"), Col(foldFirsts)), foldGroupOf),
	)...)
	groupEnd := func(group Frag) Frag {
		return If(Lt(group, Call("length", Col(foldFirsts))),
			Call("toUInt64", Sub(Subscript(Col(foldFirsts), Add(group, InlineLit(1))), InlineLit(1))),
			Call("toUInt64", Col(foldCount)))
	}
	located := foldSelect(grouped, append(
		keepCols(append(keep, foldGroup, foldFirsts, foldCount)...),
		As(Call("arrayMap", foldLambda(Subscript(Col(foldBySpan), Call("indexOfAssumeSorted", Col(foldSorted), p)), "_sf_p"), Col(foldParents)), foldPos),
		As(Call("arrayMap", foldLambda(Call("toUInt8", parentlessFrag(p)), "_sf_p"), Col(foldParents)), foldRoots),
		As(Call("arrayMap", foldLambda(Call("indexOfAssumeSorted", Col(foldGroupOf), s), "_sf_s"), Col(foldSpans)), foldKids),
	)...)
	zeros := Call("arrayMap", foldLambda(Call("toUInt32", InlineLit(0)), "_sf_p"), Col(foldPos))
	h := BareIdent("_sf_h")
	cap := InlineLit(effectiveRecursionDepth(c.relation.MaxDepth))
	ranged := foldSelect(located, append(
		keepCols(append(keep, foldPos, foldRoots)...),
		As(Call("arrayMap", foldLambda(Call("toUInt64", Subscript(Col(foldFirsts), g)), "_sf_g"), Col(foldGroup)), foldSibFrom),
		As(Call("arrayMap", foldLambda(groupEnd(g), "_sf_g"), Col(foldGroup)), foldSibTo),
		As(Call("arrayMap", foldLambda(If(Eq(g, InlineLit(0)), Call("toUInt64", InlineLit(1)), Call("toUInt64", Subscript(Col(foldFirsts), g))), "_sf_g"), Col(foldKids)), foldKidFrom),
		As(Call("arrayMap", foldLambda(If(Eq(g, InlineLit(0)), Call("toUInt64", InlineLit(0)), groupEnd(g)), "_sf_g"), Col(foldKids)), foldKidTo),
		As(Call("arrayMax", Call("arrayFold",
			foldLambda(Call("arrayMap", foldLambda(If(Eq(p, InlineLit(0)), Call("toUInt32", InlineLit(0)),
				Call("toUInt32", Call("least", Add(Subscript(h, p), InlineLit(1)), cap))), "_sf_p"), Col(foldPos)), "_sf_h", "_sf_k"),
			Call("range", cap), zeros)), foldDepth),
	)...)
	r, r0 := BareIdent("_sf_r"), BareIdent("_sf_r0")
	return foldSelect(ranged, append(
		keepCols(append(keep, foldPos, foldSibFrom, foldSibTo, foldKidFrom, foldKidTo, foldDepth)...),
		As(Call("arrayFold",
			foldLambda(Call("arrayMap", foldLambda(Or(r0, Subscript(r, p)), "_sf_r0", "_sf_p"), Col(foldRoots), Col(foldPos)), "_sf_r", "_sf_k"),
			Call("range", Col(foldDepth)), Col(foldRoots)), foldRooted),
	)...)
}

// The radix of each field of a packed run below its count (packedRuns):
// the window bit; the operand's index from 1 and the operation's code from 1
// take radixes the chain's sizes set.
const windowRadix = 2

// packedRuns renders the runs of the chain's steps, each one integer, its
// operation, operand, statement-window bit and count packed in mixed radix,
// so a run writes a few bytes however many runs the chain holds.
func (c *spansetChain) packedRuns() []Frag {
	operandRadix, opRadix := c.runRadixes()
	runs := make([]Frag, len(c.steps))
	for i, st := range c.steps {
		packed := ((int64(st.count)*opRadix+int64(st.op))*operandRadix+int64(st.operand+1))*windowRadix + int64(st.rows)
		runs[i] = InlineLit(packed)
	}
	return runs
}

// runRadixes are the radixes of a packed run's operand and operation.
func (c *spansetChain) runRadixes() (operandRadix, opRadix int64) {
	return int64(c.flagCount() + 1), int64(len(spansetFoldOps) + 1)
}

// runFields are the fields of a packed run: its operation's code, its
// operand's index from 1, its count, and its statement-window bit, nil when
// no relation keeps its spans in the statement window.
type runFields struct {
	op, operand, count, rows Frag
}

// runFields reads the packed run r.
func (c *spansetChain) runFields(r Frag) runFields {
	operandRadix, opRadix := c.runRadixes()
	field := func(below, radix int64) Frag {
		return Mod(Call("intDiv", r, InlineLit(below)), InlineLit(radix))
	}
	f := runFields{
		operand: field(windowRadix, operandRadix),
		op:      field(windowRadix*operandRadix, opRadix),
		count:   Call("intDiv", r, InlineLit(windowRadix*operandRadix*opRadix)),
	}
	if c.rows != nil {
		f.rows = Mod(r, InlineLit(windowRadix))
	}
	return f
}

// fold renders the spans the chain keeps of each trace: an arrayFold over
// the runs of its steps, from the first operand's spans, each run applied as
// settleRun applies it over its operand's flags. The fold reads those flags
// once for each run, and nothing in it copies every operand's flags at each
// step: up to maxCapturedFoldOperands distinct operands, from each span's
// flags; past it, as the element of the runs' flags (runFlags) the fold
// iterates over alongside the runs.
func (c *spansetChain) fold() Frag {
	r, x, rhs := BareIdent("_sf_run"), BareIdent("_sf_x"), BareIdent("_sf_operand")
	f := c.runFields(r)
	first := spanFlags(InlineLit(c.first + 1))
	run := c.settleRun(x, f, rhs)
	if c.runFlagsRead() {
		return Call("arrayFold", foldLambda(run, "_sf_x", "_sf_run", "_sf_operand"), Col(foldRuns), Col(foldRunOf), first)
	}
	return Call("arrayFold", foldLambda(foldBind("_sf_operand", spanFlags(f.operand), run), "_sf_x", "_sf_run"), Array(c.packedRuns()...), first)
}

// settleRun renders the spans the run f gives the spans x, its operand's
// spans flagged by operand: up to spansetFoldSettleSteps applications of its
// step, then, where the spans have settled into a fixed set or a cycle of
// settleCycle, the spans the rest of the run would reach, and the rest of
// the run applied one step at a time elsewhere.
func (c *spansetChain) settleRun(x Frag, f runFields, operand Frag) Frag {
	op, count, rows := f.op, f.count, f.rows
	settle := Call("least", count, InlineLit(spansetFoldSettleSteps))
	rest := Paren(Sub(count, settle))
	st := BareIdent("_sf_st")
	settled := Call("arrayFold",
		foldLambda(Tuple(TupleIndex(st, settleLast), TupleIndex(st, settleCurrent), c.step(TupleIndex(st, settleCurrent), op, operand, rows)), "_sf_st", "_sf_k"),
		Call("range", settle), Tuple(x, x, x))
	ph := BareIdent("_sf_ph")
	current, last, beforeLast := TupleIndex(ph, settleCurrent), TupleIndex(ph, settleLast), TupleIndex(ph, settleBeforeLast)
	y := BareIdent("_sf_y")
	// ClickHouse evaluates every branch of a multiIf inside a lambda, so the
	// rest of the run is applied over no step where the spans settled.
	unsettled := If(Or(Eq(current, last), Eq(current, beforeLast)), InlineLit(0), rest)
	return foldBind("_sf_ph", settled, Call("multiIf",
		Eq(current, last), current,
		Eq(current, beforeLast), If(Eq(Mod(rest, InlineLit(settleCycle)), InlineLit(0)), current, last),
		Call("arrayFold", foldLambda(c.step(y, op, operand, rows), "_sf_y", "_sf_k"), Call("range", unsettled), current)))
}

// step renders the spans one step gives the spans l: the operation op over l
// and the operand's spans, flagged by operand, those in the statement window
// where rows, when not nil, is 1.
func (c *spansetChain) step(l, op, operand, rows Frag) Frag {
	L, R, XR := BareIdent("_sf_lhs"), BareIdent("_sf_rhs"), BareIdent("_sf_gated")
	branches := make([]Frag, 0, 2*len(c.ops))
	for _, code := range c.ops {
		branches = append(branches, Eq(op, InlineLit(code)), c.operation(code, L, R, XR))
	}
	body := branches[1]
	if len(c.ops) > 1 {
		body = Call("multiIf", append(branches[:len(branches)-2], branches[len(branches)-1])...)
	}
	if c.structural {
		a, r := BareIdent("_sf_a"), BareIdent("_sf_rt")
		body = foldBind("_sf_gated", Call("arrayMap", foldLambda(And(a, r), "_sf_a", "_sf_rt"), L, Col(foldRooted)), body)
	}
	if rows != nil {
		out, in := BareIdent("_sf_out"), BareIdent("_sf_u")
		inRows := Col(foldInRows)
		body = foldBind("_sf_out", body, If(Eq(rows, InlineLit(1)),
			Call("arrayMap", foldLambda(And(in, BareIdent("_sf_v")), "_sf_u", "_sf_v"), out, inRows), out))
	}
	return Subscript(Call("arrayMap", foldLambda(body, "_sf_lhs", "_sf_rhs"), Array(l), Array(operand)), InlineLit(1))
}

// operation renders the spans the operation coded code keeps of l and r,
// where gated is l's spans the rootedness gate admits.
func (c *spansetChain) operation(code int, l, r, gated Frag) Frag {
	u, v := BareIdent("_sf_u"), BareIdent("_sf_v")
	either := eitherSpans(l, r)
	switch op := spansetFoldOps[code-1]; op {
	case string(chplan.SetUnion):
		return either
	case string(chplan.SetIntersect):
		any := func(s Frag) Frag { return Call("arrayExists", foldLambda(u, "_sf_u"), s) }
		return If(And(any(l), any(r)), either, Call("arrayMap", foldLambda(Call("toUInt8", InlineLit(0)), "_sf_u"), l))
	default:
		rel := chplan.StructuralOp(op)
		forward, backward := c.relatedTo(rel.Positive(), gated), c.relatedTo(inverseRelation(rel.Positive()), r)
		w, z := BareIdent("_sf_w"), BareIdent("_sf_z")
		switch {
		case rel.IsNegated():
			return Call("arrayMap", foldLambda(And(u, Not(v)), "_sf_u", "_sf_v"), r, forward)
		case rel.IsUnion():
			return Call("arrayMap", foldLambda(Or(And(u, v), And(w, z)), "_sf_u", "_sf_v", "_sf_w", "_sf_z"), r, forward, gated, backward)
		default:
			return Call("arrayMap", foldLambda(And(u, v), "_sf_u", "_sf_v"), r, forward)
		}
	}
}

// inverseRelation is the relation that holds from b to a where rel holds
// from a to b.
func inverseRelation(rel chplan.StructuralOp) chplan.StructuralOp {
	switch rel {
	case chplan.StructuralChild:
		return chplan.StructuralParent
	case chplan.StructuralParent:
		return chplan.StructuralChild
	case chplan.StructuralDescendant:
		return chplan.StructuralAncestor
	case chplan.StructuralAncestor:
		return chplan.StructuralDescendant
	}
	return rel
}

// relatedTo renders, for each span, whether one of the spans s relates to
// it by rel: s holds its parent (`>`), a child (`<`), a sibling other than
// itself (`~`), an ancestor (`>>`) or a descendant (`<<`) within the
// recursion depth cap.
func (c *spansetChain) relatedTo(rel chplan.StructuralOp, s Frag) Frag {
	p, a, b, x := BareIdent("_sf_p"), BareIdent("_sf_from"), BareIdent("_sf_to"), BareIdent("_sf_in")
	cs := BareIdent("_sf_cs")
	sums := func(s Frag) Frag { return Call("arrayConcat", Array(InlineLit(0)), Call("arrayCumSum", s)) }
	within := func(cs Frag) Frag { return Sub(Subscript(cs, Add(b, InlineLit(1))), Subscript(cs, a)) }
	parentIn := func(s Frag) Frag {
		return Call("arrayMap", foldLambda(Subscript(s, p), "_sf_p"), Col(foldPos))
	}
	childIn := func(s Frag) Frag {
		return foldBind("_sf_cs", sums(s), Call("arrayMap", foldLambda(Gt(within(cs), InlineLit(0)), "_sf_from", "_sf_to"), Col(foldKidFrom), Col(foldKidTo)))
	}
	walk := Call("range", Sub(Call("greatest", Col(foldDepth), InlineLit(1)), InlineLit(1)))
	acc, first := BareIdent("_sf_acc"), BareIdent("_sf_first")
	switch rel {
	case chplan.StructuralChild:
		return parentIn(s)
	case chplan.StructuralParent:
		return childIn(s)
	case chplan.StructuralSibling:
		return foldBind("_sf_cs", sums(s), Call("arrayMap",
			foldLambda(Gt(Sub(within(cs), x), InlineLit(0)), "_sf_from", "_sf_to", "_sf_in"), Col(foldSibFrom), Col(foldSibTo), s))
	case chplan.StructuralDescendant:
		return foldBind("_sf_first", parentIn(s), Call("arrayFold",
			foldLambda(Call("arrayMap", foldLambda(Or(x, Subscript(acc, p)), "_sf_in", "_sf_p"), first, Col(foldPos)), "_sf_acc", "_sf_k"),
			walk, first))
	default:
		return foldBind("_sf_first", childIn(s), Call("arrayFold",
			foldLambda(eitherSpans(first, childIn(acc)), "_sf_acc", "_sf_k"),
			walk, first))
	}
}

// eitherSpans renders the spans in either of two span arrays.
func eitherSpans(a, b Frag) Frag {
	u, v := BareIdent("_sf_u"), BareIdent("_sf_v")
	return Call("arrayMap", foldLambda(Or(u, v), "_sf_u", "_sf_v"), a, b)
}
