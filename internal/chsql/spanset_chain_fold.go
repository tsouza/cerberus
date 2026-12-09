package chsql

import (
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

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
// operand's filter and each run in a few bytes. A run applies its step up to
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
	// operands are the distinct predicates of the chain's operands, nil for
	// an operand that is the whole Scan; first is the index of the chain's
	// first operand among them.
	operands []chplan.Expr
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
	if chain.operations() > maxRelationalSpansetChain && !chain.intersectsOnly() {
		return e.emitSpansetChainFold(chain)
	}
	var restore func()
	if e.shared != nil {
		restore = e.shared.checkpoint()
	}
	written, args, scans := e.b.String(), len(e.args), e.physicalScans
	e.renderingSpansetChain = true
	err := relational()
	e.renderingSpansetChain = false
	// The head's own statement is past the bound when the relational
	// rendering wrote more than the bound admits once its arguments are
	// written in, as the client writes them, and a relation beneath it is
	// when the rendering failed so.
	if err == nil && inlinedLength(e.b.Len()-len(written), e.args[args:]) <= e.emittedSQLByteBound() {
		return nil
	}
	if err != nil && !errors.Is(err, ErrEmittedSQLTooLarge) {
		return err
	}
	// Discard what the relational rendering wrote, and the sub-statements
	// it recorded for the shared-subplan hoisting, which the fold never
	// reads.
	e.b.Reset()
	e.b.WriteString(written)
	e.args, e.physicalScans = e.args[:args], scans
	if restore != nil {
		restore()
	}
	return e.emitSpansetChainFold(chain)
}

// inlinedLength is the length of a statement of n bytes once each of its
// args is written in place of its `?`, as clickhouse-go writes it: a string
// quoted, with each quote and backslash escaped; a number as Go formats it;
// any other value in at most inlinedValueBytes.
func inlinedLength(n int, args []any) int64 {
	const inlinedValueBytes = 40
	total := int64(n)
	for _, a := range args {
		switch v := a.(type) {
		case string:
			total += int64(len(v) + strings.Count(v, "'") + strings.Count(v, `\`) + len("''"))
		case int64:
			total += int64(len(strconv.FormatInt(v, 10)))
		case int:
			total += int64(len(strconv.Itoa(v)))
		case float64:
			total += int64(len(strconv.FormatFloat(v, 'g', -1, 64)))
		default:
			total += inlinedValueBytes
		}
		total -= int64(len("?"))
	}
	return total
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
	c := &spansetChain{top: spine[0]}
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
// operands, adding it, when n is a spanset filter over the chain's Scan
// whose predicate is a row predicate (gateSafePredicate) that raises no
// error.
func (c *spansetChain) operand(n chplan.Node) (int, bool) {
	pred, scan, _, ok := filterChainOverScan(n)
	if !ok || !gateSafePredicate(pred) || raisesError(pred) {
		return 0, false
	}
	if c.scan == nil {
		c.scan = scan
	} else if !c.scan.Equal(scan) {
		return 0, false
	}
	for i, o := range c.operands {
		if (o == nil && pred == nil) || (o != nil && pred != nil && o.Equal(pred)) {
			return i, true
		}
	}
	c.operands = append(c.operands, pred)
	return len(c.operands) - 1, true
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

// emitSpansetChainFold renders the chain's answer through the fold.
func (e *emitter) emitSpansetChainFold(c *spansetChain) error {
	rows, err := e.subqueryFrag(c.operandRows())
	if err != nil {
		return err
	}
	nodes, err := e.foldNodes(c, rows)
	if err != nil {
		return err
	}
	kept := foldSelect(c.foldSpans(nodes), Col(foldTrace), As(Call("arrayJoin", Call("arrayFilter",
		foldLambda(BareIdent("_sf_k"), "_sf_s", "_sf_k"), Col(foldSpans), Col(foldKept))), foldSpan))
	switch top := c.top.(type) {
	case *chplan.StructuralJoin:
		if top.Op.IsUnion() {
			lo, hi := spansScanWindowFrags(top.TimestampColumn, top.RowsStartNano, top.RowsEndNano)
			return e.emitFoldedRows(c, rows, kept, structuralProjectionFrags(top, "R"), lo, hi)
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
		return e.emitSelect(sb)
	default:
		var cols []Frag
		for _, col := range e.rowType(c.top).Columns {
			cols = append(cols, aliasedSideCol("R", col.Name, col.Name))
		}
		return e.emitFoldedRows(c, rows, kept, cols, nil, nil)
	}
}

// emitFoldedRows renders one row of the chain's operands for each span the
// fold keeps, projected through cols over the rows aliased R, and within
// the window lo..hi when they are not nil.
func (e *emitter) emitFoldedRows(c *spansetChain, rows Frag, kept *QueryBuilder, cols []Frag, lo, hi Frag) error {
	conds := []Frag{InSubquery(Tuple(qualColFrag("R", c.traceIDColumn), qualColFrag("R", c.spanIDColumn)), kept.Frag())}
	sb := NewQuery().
		Select(cols...).
		From(aliasedFrag(rows, "R")).
		Where(appendNonNilFrags(conds, lo, hi)...).
		Limit(unionDedupLimitPerIdentity).
		LimitBy(Col(c.traceIDColumn), Col(c.spanIDColumn))
	return e.emitSelect(sb)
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
			return c.scan
		}
		preds = append(preds, p)
	}
	pred := preds[0]
	for _, p := range preds[1:] {
		pred = &chplan.Binary{Op: chplan.OpOr, Left: pred, Right: p}
	}
	return &chplan.Filter{Input: c.scan, Predicate: pred}
}

// foldNodes renders one row per span of each trace the operands match: its
// trace, its SpanId, its parent's SpanId, and one flag per distinct operand.
// A chain with a structural relation reads every span of those traces in the
// relation's trace window, since the relations walk spans no operand
// matches; a chain of set operations reads the operands' rows alone.
func (e *emitter) foldNodes(c *spansetChain, rows Frag) (*QueryBuilder, error) {
	cols := []Frag{As(Col(c.traceIDColumn), foldTrace), As(Col(c.spanIDColumn), foldSpan)}
	var from Frag
	var conds []Frag
	if c.structural {
		j := c.relation
		cols = append(cols, As(Call("min", Col(j.ParentSpanIDColumn)), foldParent))
		table := c.scan.Table
		e.spansTable = table
		if err := requireSpansScanWindow(e.ctxSpansTable, table, j.TimestampColumn, j.WindowStartNano, j.WindowEndNano); err != nil {
			return nil, err
		}
		traceIn := InSubquery(Col(c.traceIDColumn), NewQuery().Select(Col(c.traceIDColumn)).From(rows).Frag())
		scan, err := e.fromSpansScan(table, traceIDSetBound(traceIn))
		if err != nil {
			return nil, err
		}
		from = scan
		conds = []Frag{traceIn}
		lo, hi := spansScanWindowFrags(j.TimestampColumn, j.WindowStartNano, j.WindowEndNano)
		conds = appendNonNilFrags(conds, lo, hi)
		if f, ok := traceIDRestrictionFrag(j, Col(c.traceIDColumn)); ok {
			conds = append(conds, f)
		}
	} else {
		from = rows
		cols = append(cols, As(InlineLit(""), foldParent))
	}
	for i, p := range c.operands {
		flag := Call("toUInt8", InlineLit(1))
		if p != nil {
			flag = Call("if", func(b *Builder) { _ = b.Expr(p) }, InlineLit(1), InlineLit(0))
		}
		cols = append(cols, As(Call("max", flag), foldFlag+strconv.Itoa(i)))
	}
	if c.rows != nil {
		// The flag after the operands' marks a span in the statement window,
		// every span when the relations name no timestamp column.
		flag := Call("toUInt8", InlineLit(1))
		lo, hi := spansScanWindowFrags(c.relation.TimestampColumn, c.rows[0], c.rows[1])
		if window := appendNonNilFrags(nil, lo, hi); len(window) > 0 {
			flag = Call("if", And(window...), InlineLit(1), InlineLit(0))
		}
		cols = append(cols, As(Call("max", flag), foldFlag+strconv.Itoa(len(c.operands))))
	}
	return NewQuery().
		Select(cols...).
		From(from).
		Where(conds...).
		GroupBy(Col(c.traceIDColumn), Col(c.spanIDColumn)), nil
}

// foldSpans renders, per trace, the spans' SpanIds and the spans the fold
// keeps, from nodes. Each layer reads the columns the one beneath it
// computes: ClickHouse writes an alias out where it is read, so a lambda
// reading an alias of its own SELECT would analyse the alias's whole
// expression again at every read.
func (c *spansetChain) foldSpans(nodes *QueryBuilder) *QueryBuilder {
	flagCols := make([]Frag, c.flagCount())
	for i := range flagCols {
		flagCols[i] = Col(foldFlag + strconv.Itoa(i))
	}
	x := BareIdent("_sf_x")
	byTrace := NewQuery().
		Select(Col(foldTrace), As(Call("arraySort", Call("groupArray", Tuple(Col(foldParent), Col(foldSpan), Array(flagCols...)))), foldNodes)).
		From(nodes.Frag()).
		GroupBy(Col(foldTrace))
	flagIndex := BareIdent("_sf_j")
	split := foldSelect(
		byTrace,
		Col(foldTrace),
		As(Call("arrayMap", foldLambda(TupleIndex(x, nodeParent), "_sf_x"), Col(foldNodes)), foldParents),
		As(Call("arrayMap", foldLambda(TupleIndex(x, nodeSpan), "_sf_x"), Col(foldNodes)), foldSpans),
		As(Call("arrayMap", foldLambda(Call("arrayMap", foldLambda(Subscript(TupleIndex(x, nodeFlags), flagIndex), "_sf_x"), Col(foldNodes)), "_sf_j"),
			Call("range", InlineLit(1), InlineLit(c.flagCount()+1))), foldFlags),
		As(Call("length", Col(foldNodes)), foldCount),
	)
	if !c.structural {
		return foldSelect(split, Col(foldTrace), Col(foldSpans), As(c.fold(), foldKept))
	}
	return foldSelect(c.tree(split), Col(foldTrace), Col(foldSpans), As(c.fold(), foldKept))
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
	keep := []string{foldTrace, foldSpans, foldFlags}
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

// fold renders the spans the chain keeps of each trace: an arrayFold over
// the runs of its steps, from the first operand's spans, each run applied as
// settleRun applies it. Each run is one integer of an array literal, its
// operation, operand, statement-window bit and count packed in mixed radix,
// so a run writes a few bytes however many runs the chain holds.
func (c *spansetChain) fold() Frag {
	// The radix of each packed field: the window bit, the operand's index
	// from 1, the operation's code from 1; the count is the rest.
	const windowRadix = 2
	operandRadix := int64(c.flagCount() + 1)
	opRadix := int64(len(spansetFoldOps) + 1)
	runs := make([]Frag, len(c.steps))
	for i, st := range c.steps {
		packed := ((int64(st.count)*opRadix+int64(st.op))*operandRadix+int64(st.operand+1))*windowRadix + int64(st.rows)
		runs[i] = InlineLit(packed)
	}
	r := BareIdent("_sf_run")
	field := func(below, radix int64) Frag {
		return Mod(Call("intDiv", r, InlineLit(below)), InlineLit(radix))
	}
	rows := Frag(nil)
	if c.rows != nil {
		rows = Mod(r, InlineLit(windowRadix))
	}
	operand := field(windowRadix, operandRadix)
	op := field(windowRadix*operandRadix, opRadix)
	count := Call("intDiv", r, InlineLit(windowRadix*operandRadix*opRadix))
	run := c.settleRun(BareIdent("_sf_x"), op, operand, count, rows)
	return Call("arrayFold", foldLambda(run, "_sf_x", "_sf_run"), Array(runs...),
		Subscript(Col(foldFlags), InlineLit(c.first+1)))
}

// settleRun renders the spans count applications of the step (op over the
// operand at index operand) give the spans x: up to spansetFoldSettleSteps
// applications, then, where the spans have settled into a fixed set or a
// cycle of settleCycle, the spans the rest of the run would reach, and the
// rest of the run applied one step at a time elsewhere.
func (c *spansetChain) settleRun(x, op, operand, count, rows Frag) Frag {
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
// and the spans of the operand at index operand, those in the statement
// window where rows, when not nil, is 1.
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
		inRows := Subscript(Col(foldFlags), InlineLit(len(c.operands)+1))
		body = foldBind("_sf_out", body, If(Eq(rows, InlineLit(1)),
			Call("arrayMap", foldLambda(And(in, BareIdent("_sf_v")), "_sf_u", "_sf_v"), out, inRows), out))
	}
	return Subscript(Call("arrayMap", foldLambda(body, "_sf_lhs", "_sf_rhs"), Array(l), Array(Subscript(Col(foldFlags), operand))), InlineLit(1))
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
