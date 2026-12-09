package ast

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// parser is a hand-written recursive-descent + precedence-climbing parser over
// the tokens of a query, read from the lexer only as far as it parses (at).
// It produces the native TraceQL AST directly, building the same node shapes
// the grammar's actions describe.
//
// The grammar shares one operator-precedence table across its field, spanset
// and scalar expression layers; the parser encodes that table once (see the
// *Prec helpers) and reuses it per layer, dispatching the same operator token
// to the layer-appropriate node (BinaryOperation / SpansetOperation /
// ScalarOperation) by the static role of its operands.
type parser struct {
	// toks holds the tokens read so far; src reads the rest, and is nil
	// when the parser was given all of them or has read them all.
	toks []token
	src  *tokenSource
	// srcErr is the token source's nesting-depth error, if it reported
	// one. It is what reading the whole input before parsing would have
	// reported, so it is the parse's answer whatever the parse reaches.
	srcErr error
	// maxToks is the most tokens the input can hold: one per byte, and the
	// end of the input.
	maxToks int

	// memo holds the outcome of each parenthesised production parsed so
	// far, by production and then by starting position (memoized), so a
	// query is parsed in time linear in its length however deeply its
	// parentheses nest. An outcome is an index into outcomes, plus one, so
	// that zero is a parse not yet made. A parse that fails by replaying
	// the failure of a parse at the next parenthesis shares its outcome, so
	// a failing run of parentheses holds one outcome, not one a level.
	memo     [productionCount][]int32
	outcomes []memoEntry
}

// at returns the token at position i, reading tokens up to it; the parse
// reads no further than the tokEOF or tokError that ends every token slice.
// When the token source reports the nesting-depth error, at records it
// (srcErr) and ends the tokens there, so the parse winds down through its
// ordinary syntax errors rather than unwinding every open production at
// once.
func (p *parser) at(i int) token {
	for i >= len(p.toks) && p.src != nil {
		t, err := p.src.next()
		if err != nil {
			p.srcErr = err
			t = token{kind: tokEOF}
		}
		p.toks = appendDoubling(p.toks, t, p.maxToks)
		if t.kind == tokEOF || t.kind == tokError {
			p.src = nil
		}
	}
	return p.toks[i]
}

// appendDoubling appends v to s, about doubling s's capacity, up to limit,
// when it is full; limit is at least the slice's final length. append grows a large slice by a quarter, so a slice built one
// element at a time allocates about five times its final size on the way;
// doubling allocates about twice, and the limit keeps the last doubling
// from reserving room the slice can never fill.
func appendDoubling[T any](s []T, v T, limit int) []T {
	if len(s) == cap(s) {
		grown := make([]T, len(s), min(2*cap(s)+1, limit))
		copy(grown, s)
		s = grown
	}
	return append(s, v)
}

// production names a parenthesised construct whose parse the parser
// memoises by starting position.
type production int

const (
	// scalarParenProduction is a parenthesised scalar expression,
	// `(count() + 1)` (scalarParen).
	scalarParenProduction production = iota
	// spansetParenProduction is a parenthesised spanset expression,
	// `({ } && { })` (spansetParen).
	spansetParenProduction
	// wrappedParenProduction is a parenthesised pipeline or spanset
	// expression opening a pipeline or a wrapped spanset operand
	// (wrappedParen).
	wrappedParenProduction
	// scalarPipelineOperandProduction is an operand of a comparison between
	// scalar pipelines (scalarPipelineOperand).
	scalarPipelineOperandProduction
	// fieldParenProduction is a parenthesised field expression,
	// `(.a = 1 || .b = 2)` (fieldParen).
	fieldParenProduction

	// productionCount is the number of productions.
	productionCount
)

// parseProduction parses prod from its opening parenthesis at the cursor.
func (c *cursor) parseProduction(prod production) any {
	switch prod {
	case scalarParenProduction:
		return c.scalarParen()
	case spansetParenProduction:
		return c.spansetParen()
	case wrappedParenProduction:
		return c.wrappedParen()
	case scalarPipelineOperandProduction:
		return c.scalarPipelineOperand()
	default:
		return c.fieldParen()
	}
}

// memoEntry is the outcome of parsing a production from one position: the
// node, its height (cursor.height), whether it carries a parenthesised
// pipeline (cursor.wrapped) and the position after it, or the syntax error as
// a *parseErr node. The zero entry is a parse not yet made.
type memoEntry struct {
	node    any
	height  int32
	end     int32
	wrapped bool
}

// parseErr is thrown via panic during parsing and recovered at the top level,
// keeping the climbing routines free of error plumbing.
type parseErr struct {
	msg  string
	line int
	col  int
}

// cursor tracks the parse position. It is a thin value over the token slice so
// the climbing helpers stay allocation-free.
type cursor struct {
	p   *parser
	pos int
	// depth counts the expression productions open around the current
	// token, and height is the height of the expression the last of them
	// built; see MaxNestingDepth.
	depth  int
	height int
	// wrapped reports whether the spanset expression or pipeline stage the
	// cursor parsed last is, or holds as a spanset-operation operand at any
	// depth, a parenthesised pipeline: the only parse that yields a Pipeline
	// inside a stage (parseParenPipeline). The grammar begins a `|`-chained
	// pipeline with a spanset expression (spanset filters and the operators
	// over them, however parenthesised) or with a bare scalar filter,
	// `by(...)` or `select(...)`; a parenthesised pipeline belongs to the
	// separate wrapped form, which no production lets a `|` follow.
	// `({ } | count() > 1) | rate()` and
	// `({ } | count() > 1) && ({ } | count() > 1) | rate()` are therefore
	// syntax errors, while `({ } && { }) | rate()`, whose parentheses hold no
	// pipeline, is not.
	//
	// Each parse sets it from its own operands as it returns, as it sets
	// height: an operation's operands are of the family its first operand
	// decides (spansetOperands), so an operation carries a parenthesised
	// pipeline exactly when its first operand does. Reading it off the
	// finished tree instead walked every operand again at each level of
	// parentheses, time quadratic in the query.
	wrapped bool
}

// MaxNestingDepth bounds how deep a query may nest, three ways.
//
//   - Parentheses. No more than this many may be open at once: the token
//     source refuses the one past it before it reads on (tokenSource). The
//     parser parses a run of parentheses without descending once per
//     parenthesis (memoized), so this bounds the tokens and parse outcomes a
//     run holds, not the stack.
//   - Recursion. The parser may not open more than this many spanset, field
//     or scalar expressions inside one another on its call stack. A unary
//     operator's operand counts as one: the parser reads a run of them in
//     one loop (parseFieldUnary), but each is a node over the next. (A
//     memoised production replays a parse made earlier from another point
//     of the stack, so its levels count where they were parsed; the stack is
//     bounded either way.)
//   - Height. No spanset, field or scalar expression the parser builds may
//     be taller than this: a leaf counts one, a spanset filter or unary
//     operator one more than its operand, and a binary operator one more
//     than the taller of its operands, so a chain of `&&`, `||` or `+` counts
//     one per operator, however it is parenthesised. A parenthesis builds no
//     node. The nodes around those expressions (pipelines, scalar filters,
//     aggregates, by()) are not counted, and add at most a few levels per
//     opened expression.
//
// Every pass over the finished tree (validation, rewrites, condition
// extraction, lowering, emission) recurses over its height, so the bounds
// keep a query from exhausting the goroutine stack, which is fatal and
// cannot be recovered, whatever size cap the request passed. A query past
// any of them is a syntax error at the token where it goes too deep.
//
// The bound is set from the measured stack overflows: it is
// shallowestStackOverflow scaled by stackOverflowMargin, 138,600 levels,
// about 59,000 (30%) below the shallowest overflow. It is above the most
// levels a query within Tempo's default 131,072-byte size cap can reach
// (every level costs at least one byte, and a query's own spanset and field
// expressions open two more), so no query the default cap admits reaches
// it. Only a query past a raised cap can.
//
// Reference Tempo's goyacc parser keeps its state on a heap stack and has
// no such bound.
const MaxNestingDepth = shallowestStackOverflow * stackOverflowMargin / 100

// shallowestStackOverflow is the fewest levels at which a pass over a
// query was measured to overflow the goroutine stack, at Go's default
// limit: a stack doubles as it grows and the limit is 10^9 bytes, so it
// reaches 512 MiB. Each recursive stage was driven through the HTTP search,
// metrics and tag-discovery handlers with the depth bound lifted. The
// shallowest overflows, per shape:
//
//	chain of `~`                       SQL emitter     about 198,000
//	chain of field `||` or `&&`        lowering        about 200,000
//	chain of `>>`, `<<`, `!>>`, `&>>`  SQL emitter     about 212,000
//	chain of spanset `&&`, `||`, `>`   lowering        about 272,000
//	chain of `+`, `*` or `=`           lowering        about 280,000
//	run of unary `-` over an attribute lowering        about 304,000
//	chain of `^`                       SQL builder     about 480,000
//	run of `!` over an attribute       condition walk  about 592,000
//	tag-discovery `q` with a `||`      extraction      about 1,600,000
//
// Each was measured under a 16 MiB stack limit and scaled to 512 MiB; the
// `~` chain was confirmed at the default limit, where 190,000 operators
// answer and 206,000 overflow. The parser itself does not overflow at any
// depth the bound admits. Under the race detector,
// which the unit tests run with, the `~` chain overflows at about 156,000,
// still above the bound.
const shallowestStackOverflow = 198_000

// stackOverflowMargin is the percentage of shallowestStackOverflow
// MaxNestingDepth admits. The 30% left over absorbs a deeper call stack
// around the parse than the measuring handler's, and stack frames that
// grow with later changes or another Go toolchain.
const stackOverflowMargin = 70

// enter opens one more expression production, failing past
// MaxNestingDepth. Each expression production calls it first and defers
// restoreDepth.
func (c *cursor) enter() {
	if c.depth++; c.depth > MaxNestingDepth {
		c.fail("%s", nestingDepthMessage())
	}
}

// restoreDepth returns the depth to what it was when a production began.
func (c *cursor) restoreDepth(depth int) { c.depth = depth }

// built records the height of the expression just built, failing past
// MaxNestingDepth.
func (c *cursor) built(height int) {
	if height > MaxNestingDepth {
		c.fail("%s", nestingDepthMessage())
	}
	c.height = height
}

// nestingDepthMessage is the syntax error a query past MaxNestingDepth
// answers, from the parser or from the token source's stop on parentheses.
func nestingDepthMessage() string {
	return fmt.Sprintf("syntax error: expression deeper than %d levels", MaxNestingDepth)
}

func (c *cursor) peek() token     { return c.p.at(c.pos) }
func (c *cursor) kind() tokenKind { return c.p.at(c.pos).kind }

// kindAt returns the kind of the token at position i.
func (c *cursor) kindAt(i int) tokenKind { return c.p.at(i).kind }

func (c *cursor) advance() token {
	t := c.p.at(c.pos)
	if t.kind != tokEOF && t.kind != tokError {
		c.pos++
	}
	return t
}

func (c *cursor) accept(k tokenKind) (token, bool) {
	if c.kind() == k {
		return c.advance(), true
	}
	return token{}, false
}

func (c *cursor) expect(k tokenKind) token {
	if c.kind() != k {
		c.unexpected(k)
	}
	return c.advance()
}

// maxExpectedTokens is the most expected tokens a syntax error lists.
const maxExpectedTokens = 4

// expectOr consumes the current token if it is k, and otherwise raises the
// syntax error that lists k and the others, the tokens that may stand in
// its place, in that order.
func (c *cursor) expectOr(k tokenKind, others ...tokenKind) token {
	if c.kind() != k {
		c.unexpected(append([]tokenKind{k}, others...)...)
	}
	return c.advance()
}

// expectUnlisted consumes the current token if it is k, and otherwise raises
// the syntax error that lists no expected token: too many tokens may stand
// in its place to list (see unexpected), as where a field operator may
// continue the field expression k closes.
func (c *cursor) expectUnlisted(k tokenKind) token {
	if c.kind() != k {
		c.unexpected()
	}
	return c.advance()
}

// unexpected raises the syntax error for the current token, listing the
// tokens expected in its place, as the reference's generated parser words
// it. That parser lists the tokens its state can shift only when there are
// at most maxExpectedTokens of them, and otherwise names the unexpected
// token alone, as a call with no expected tokens does. Its state is the one
// reached once every reduction the unexpected token does not prevent has
// been made, so the list a call site gives depends on how much of the query
// before it is complete.
func (c *cursor) unexpected(expected ...tokenKind) {
	if len(expected) > maxExpectedTokens {
		expected = nil
	}
	var msg strings.Builder
	msg.WriteString("syntax error: unexpected ")
	msg.WriteString(c.kind().String())
	for i, k := range expected {
		if i == 0 {
			msg.WriteString(", expecting ")
		} else {
			msg.WriteString(" or ")
		}
		msg.WriteString(k.String())
	}
	c.fail("%s", msg.String())
}

// fail raises a syntax error at the current token. A tokError there is the
// lexical error the token stream ends with (tokenize), which no production
// accepts: the parser has reached it, so it is the error reported.
func (c *cursor) fail(format string, args ...any) {
	t := c.peek()
	if t.kind == tokError {
		panic(&parseErr{msg: t.str, line: int(t.line), col: int(t.col)})
	}
	panic(&parseErr{msg: fmt.Sprintf(format, args...), line: int(t.line), col: int(t.col)})
}

// memoized parses prod from the cursor, or replays the outcome of an earlier
// parse of prod from the same position: the cursor moves past the
// node, or the same syntax error is raised again.
//
// The outcome of a production depends only on the tokens from its position,
// so a run of opening parentheses after the cursor is parsed from its
// innermost parenthesis outwards first (parseRunInward): each parse there
// replays the one inside it rather than descending into it, and the stack
// stays as shallow for a run of a hundred thousand parentheses as for one.
func (c *cursor) memoized(prod production) any {
	e := c.outcome(prod)
	if pe, failed := e.node.(*parseErr); failed {
		panic(pe)
	}
	c.pos = int(e.end)
	c.height = int(e.height)
	c.wrapped = e.wrapped
	return e.node
}

// outcome returns the outcome of parsing prod from the cursor, parsing it
// first if no parse from there was made yet. The cursor is left where it
// was.
func (c *cursor) outcome(prod production) memoEntry {
	start := c.pos
	e := c.memoEntryAt(prod, start)
	if e.node == nil {
		c.parseRunInward(prod)
		e = c.parseEntry(prod)
		c.setMemoEntry(prod, start, e)
		c.pos = start
	}
	return e
}

func (c *cursor) memoEntryAt(prod production, pos int) memoEntry {
	if m := c.p.memo[prod]; pos < len(m) && m[pos] != 0 {
		return c.p.outcomes[m[pos]-1]
	}
	return memoEntry{}
}

func (c *cursor) setMemoEntry(prod production, pos int, e memoEntry) {
	p := c.p
	m := p.memo[prod]
	if pos >= len(m) {
		grown := make([]int32, max(min(2*len(m), p.maxToks), len(p.toks)))
		copy(grown, m)
		m = grown
		p.memo[prod] = m
	}
	if pe, failed := e.node.(*parseErr); failed {
		for _, inner := range p.memo {
			if pos+1 < len(inner) && inner[pos+1] != 0 && p.outcomes[inner[pos+1]-1].node == pe {
				m[pos] = inner[pos+1]
				return
			}
		}
	}
	p.outcomes = appendDoubling(p.outcomes, e, math.MaxInt)
	m[pos] = toInt32(len(p.outcomes))
}

// fieldRunProductions and queryRunProductions are the productions a parse
// may begin at the parenthesis right after its own (runProductions).
var (
	fieldRunProductions = []production{fieldParenProduction}
	queryRunProductions = []production{scalarParenProduction, spansetParenProduction, wrappedParenProduction, scalarPipelineOperandProduction}
)

// runProductions lists the productions a parse of prod may begin at the
// parenthesis right after its own: a field expression's parentheses hold
// field expressions only, and the other productions hold one another.
func runProductions(prod production) []production {
	if prod == fieldParenProduction {
		return fieldRunProductions
	}
	return queryRunProductions
}

// parseRunInward parses, for the parenthesis at the cursor, the run of
// opening parentheses that follows it, innermost first, for every production
// a parse of prod may begin there (runProductions). A field expression's run
// may hold unary operators between its parentheses, `(!(-(`, which the
// parse of each parenthesis reads before it reaches the next one. The
// cursor is left where it was.
func (c *cursor) parseRunInward(prod production) {
	start := c.pos
	field := prod == fieldParenProduction
	end := start + 1
	for k := c.kindAt(end); k == tokOpenParen || (field && (k == tokNot || k == tokSub)); k = c.kindAt(end) {
		end++
	}
	prods := runProductions(prod)
	for open := end - 1; open != start; open-- {
		if c.kindAt(open) != tokOpenParen {
			continue
		}
		for _, q := range prods {
			if c.memoEntryAt(q, open).node == nil {
				c.pos = open
				c.setMemoEntry(q, open, c.parseEntry(q))
			}
		}
	}
	c.pos = start
}

// parseEntry parses prod from the cursor and records its outcome. The parse
// starts from a leaf's height, whatever the cursor held before it.
func (c *cursor) parseEntry(prod production) (e memoEntry) {
	defer c.restoreDepth(c.depth)
	defer func() {
		if r := recover(); r != nil {
			pe, ok := r.(*parseErr)
			if !ok {
				panic(r)
			}
			e = memoEntry{node: pe}
		}
	}()
	c.height = 1
	node := c.parseProduction(prod)
	return memoEntry{node: node, height: toInt32(c.height), end: toInt32(c.pos), wrapped: c.wrapped}
}

// speculate reports whether prod parses from the cursor without a syntax
// error, and leaves the cursor where it was.
//
// The reference grammar is LALR(1): it shifts a run of opening parentheses
// without deciding what each one opens and reduces them once the tokens
// inside tell. Recursive descent has to choose on the way in, so where a
// parenthesis may open more than one construct the parser asks whether the
// tokens from it on parse as one of them, and otherwise parses another.
// memoized keeps each such question to one parse per position.
func (c *cursor) speculate(prod production) bool {
	e := c.outcome(prod)
	if _, failed := e.node.(*parseErr); failed {
		return false
	}
	c.height = int(e.height)
	return true
}

// =====================================================================
// Precedence table (shared across expression layers).
//
// Mirrors the grammar's %left ordering, lowest binding first:
//   1 PIPE
//   2 AND OR
//   3 EQ NEQ LT LTE GT GTE NRE structural/union operators
//   4 ADD SUB
//   5 NOT
//   6 MUL DIV MOD
//   7 POW (right associative)
// PIPE is handled structurally (pipeline chaining), not as a climbing level.
// =====================================================================

const (
	precCmp = 3
	precAdd = 4
	precMul = 6
	precPow = 7
)

// fieldBinPrec returns the binding precedence of a field-expression binary
// operator, or 0 if the token is not one.
func fieldBinPrec(k tokenKind) int {
	switch k {
	case tokAnd, tokOr:
		return 2
	case tokEq, tokNeq, tokLt, tokLte, tokGt, tokGte, tokRe, tokNre:
		return precCmp
	case tokAdd, tokSub:
		return precAdd
	case tokMul, tokDiv, tokMod:
		return precMul
	case tokPow:
		return precPow
	default:
		return 0
	}
}

func fieldBinOp(k tokenKind) Operator {
	switch k {
	case tokAnd:
		return OpAnd
	case tokOr:
		return OpOr
	case tokEq:
		return OpEqual
	case tokNeq:
		return OpNotEqual
	case tokLt:
		return OpLess
	case tokLte:
		return OpLessEqual
	case tokGt:
		return OpGreater
	case tokGte:
		return OpGreaterEqual
	case tokRe:
		return OpRegex
	case tokNre:
		return OpNotRegex
	case tokAdd:
		return OpAdd
	case tokSub:
		return OpSub
	case tokMul:
		return OpMult
	case tokDiv:
		return OpDiv
	case tokMod:
		return OpMod
	case tokPow:
		return OpPower
	default:
		return OpNone
	}
}

func spansetBinPrec(k tokenKind) int {
	switch k {
	case tokAnd, tokOr:
		return 2
	case tokGt, tokLt, tokDesc, tokAnce, tokSibl,
		tokNotChild, tokNotParent, tokNre, tokNotAnce, tokNotDesc,
		tokUnionChild, tokUnionPar, tokUnionSibl, tokUnionAnce, tokUnionDesc:
		return precCmp
	default:
		return 0
	}
}

func spansetBinOp(k tokenKind) Operator {
	switch k {
	case tokAnd:
		return OpSpansetAnd
	case tokOr:
		return OpSpansetUnion
	case tokGt:
		return OpSpansetChild
	case tokLt:
		return OpSpansetParent
	case tokDesc:
		return OpSpansetDescendant
	case tokAnce:
		return OpSpansetAncestor
	case tokSibl:
		return OpSpansetSibling
	case tokNotChild:
		return OpSpansetNotChild
	case tokNotParent:
		return OpSpansetNotParent
	case tokNre:
		return OpSpansetNotSibling
	case tokNotAnce:
		return OpSpansetNotAncestor
	case tokNotDesc:
		return OpSpansetNotDescendant
	case tokUnionChild:
		return OpSpansetUnionChild
	case tokUnionPar:
		return OpSpansetUnionParent
	case tokUnionSibl:
		return OpSpansetUnionSibling
	case tokUnionAnce:
		return OpSpansetUnionAncestor
	case tokUnionDesc:
		return OpSpansetUnionDescendant
	default:
		return OpNone
	}
}

func scalarArithPrec(k tokenKind) int {
	switch k {
	case tokAdd, tokSub:
		return precAdd
	case tokMul, tokDiv, tokMod:
		return precMul
	case tokPow:
		return precPow
	default:
		return 0
	}
}

func isScalarFilterOp(k tokenKind) bool {
	switch k {
	case tokEq, tokNeq, tokLt, tokLte, tokGt, tokGte:
		return true
	default:
		return false
	}
}

func scalarFilterOp(k tokenKind) Operator {
	switch k {
	case tokEq:
		return OpEqual
	case tokNeq:
		return OpNotEqual
	case tokLt:
		return OpLess
	case tokLte:
		return OpLessEqual
	case tokGt:
		return OpGreater
	case tokGte:
		return OpGreaterEqual
	default:
		return OpNone
	}
}

// =====================================================================
// Root
// =====================================================================

func (c *cursor) parseRoot() *RootExpr {
	if c.runHoldsScalarPipelineOperand() {
		return c.parseScalarPipelineComparison()
	}
	first := c.parsePipelineStage(leadingStage)
	if c.kind() == tokPipe && c.wrapped {
		c.unexpected(tokWith)
	}
	elems := []PipelineElement{first}

	var m1 FirstStageElement
	var m2 SecondStageElement

	// A metrics first stage ends the spanset pipeline: its second-stage
	// pipeline consumes every `|` that follows it.
	for c.kind() == tokPipe {
		c.advance() // consume PIPE
		if isMetricsFirstStage(c.kind()) {
			m1 = c.parseMetricsFirstStage()
			m2 = c.parseSecondStagePipeline()
		} else {
			elems = append(elems, c.parsePipelineStage(laterStage))
		}
	}

	var lead PipelineElement
	if len(elems) == 1 {
		lead = elems[0]
	} else {
		lead = Pipeline{Elements: elems}
	}

	var root *RootExpr
	switch {
	case m1 == nil:
		root = newRootExpr(lead)
	case m2 == nil:
		root = newRootExprWithMetrics(lead, m1)
	default:
		root = newRootExprWithMetricsTwoStage(lead, m1, m2)
	}
	return c.finishRoot(root)
}

// finishRoot parses the hints that may end a query and the end of the input.
func (c *cursor) finishRoot(root *RootExpr) *RootExpr {
	// A query may carry several hint clauses; the last one is the query's
	// hints, as the reference's root production keeps it.
	for c.kind() == tokWith {
		root.Hints = c.parseHints()
	}

	// A token that cannot continue the query ends it, and the reference
	// reports it where only `with` may follow a complete query.
	if c.kind() != tokEOF {
		c.unexpected(tokWith)
	}
	return root
}

// parseScalarPipelineComparison parses a query that is one comparison whose
// left side is a scalar pipeline expression: `({ } | count()) > 1`,
// `({ } | count()) + ({ } | count()) > ({ } | avg(duration))`. Its right
// side is a scalar pipeline expression or a literal, which is never negated
// here, and only hints may follow it.
func (c *cursor) parseScalarPipelineComparison() *RootExpr {
	lhs := c.parseScalarPipelineExpr(0)
	if !isScalarFilterOp(c.kind()) {
		c.unexpected()
	}
	op := scalarFilterOp(c.advance().kind)
	var rhs ScalarExpression
	if c.kind() == tokOpenParen {
		rhs = c.parseScalarPipelineExpr(0)
	} else {
		if c.kind() == tokSub {
			c.unexpected()
		}
		s, ok := c.tryParseStatic()
		if !ok {
			c.unexpected()
		}
		rhs = s
	}
	return c.finishRoot(newRootExpr(ScalarFilter{Op: op, LHS: lhs, RHS: rhs}))
}

// parseScalarPipelineExpr parses arithmetic over scalar pipeline operands.
func (c *cursor) parseScalarPipelineExpr(minPrec int) ScalarExpression {
	return c.parseScalarWith(minPrec, c.parseScalarPipelineOperand)
}

// isScalarPipelineOperand reports whether the parenthesis at the cursor
// opens a scalar pipeline operand (parseScalarPipelineOperand). At the start
// of a query that parenthesis may also open a parenthesised pipeline, a
// parenthesised spanset expression or a parenthesised scalar expression.
func (c *cursor) isScalarPipelineOperand() bool {
	return c.speculate(scalarPipelineOperandProduction)
}

// runHoldsScalarPipelineOperand reports whether one of the run of opening
// parentheses at the cursor opens a scalar pipeline operand. Every
// parenthesis of the run before that one then opens a parenthesised scalar
// pipeline expression whatever follows it, since nothing else begins with a
// scalar pipeline operand: `(({ } | count()) > 1)` is a syntax error at its
// `>`, where the inner parenthesis has to close first.
func (c *cursor) runHoldsScalarPipelineOperand() bool {
	start := c.pos
	defer func() { c.pos = start }()
	for ; c.kind() == tokOpenParen; c.pos++ {
		if c.isScalarPipelineOperand() {
			return true
		}
	}
	return false
}

// parseScalarPipelineOperand parses an operand of arithmetic or a
// comparison between scalar pipelines: a scalar pipeline,
// `({ } | count())`, or a parenthesised scalar pipeline expression,
// `(({ } | count()) + ({ } | count()))`. A scalar pipeline's own pipeline
// may open with a parenthesised scalar or spanset expression; a parenthesis
// that opens neither opens a scalar pipeline operand, so the outer one opens
// a parenthesised scalar pipeline expression.
func (c *cursor) parseScalarPipelineOperand() ScalarExpression {
	if c.kind() != tokOpenParen {
		c.unexpected(tokOpenParen)
	}
	return c.memoized(scalarPipelineOperandProduction).(ScalarExpression)
}

// scalarPipelineOperand parses a scalar pipeline operand from its opening
// parenthesis (parseScalarPipelineOperand).
func (c *cursor) scalarPipelineOperand() any {
	c.advance()
	if c.kind() == tokOpenParen && !c.isScalarParen() && !c.isSpansetParen() {
		inner := c.parseScalarPipelineExpr(0)
		if _, ok := c.accept(tokCloseParen); !ok {
			c.unexpected()
		}
		return inner
	}
	return c.parseScalarPipeline()
}

// parseScalarPipeline parses the inside of a scalar pipeline, after its
// opening parenthesis: a spanset pipeline, a `|`, an aggregate and the
// closing parenthesis. An aggregate followed by anything but that
// parenthesis begins a scalar filter stage of the pipeline instead. The
// first stage holds no parenthesised pipeline: parseScalarPipelineOperand
// comes here only when the parenthesis after the opening one, if any, holds a
// scalar or a spanset expression.
func (c *cursor) parseScalarPipeline() ScalarPipeline {
	elems := []PipelineElement{c.parsePipelineStage(leadingStage)}
	// The scalar pipeline reports its tallest stage's height.
	height := c.height
	for {
		if c.kind() != tokPipe {
			c.unexpected(tokPipe)
		}
		c.advance()
		if !isAggregateKeyword(c.kind()) {
			elems = append(elems, c.parsePipelineStage(laterStage))
			height = max(height, c.height)
			continue
		}
		c.height = 1 // the aggregate, unless its argument is taller
		agg := c.parseAggregate()
		if _, ok := c.accept(tokCloseParen); ok {
			c.height = max(height, c.height)
			return ScalarPipeline{Stages: Pipeline{Elements: elems}, Aggregate: agg}
		}
		elems = append(elems, c.parseScalarFilter(c.climbScalar(agg, 0, c.parseScalarPrimary)))
		height = max(height, c.height)
	}
}

// newRootExpr wraps a bare pipeline element into a single-element pipeline,
// mirroring the grammar's root reductions.
func newRootExpr(e PipelineElement) *RootExpr {
	return &RootExpr{Pipeline: asPipeline(e)}
}

func newRootExprWithMetrics(e PipelineElement, m FirstStageElement) *RootExpr {
	return &RootExpr{Pipeline: asPipeline(e), MetricsPipeline: m}
}

func newRootExprWithMetricsTwoStage(e PipelineElement, m1 FirstStageElement, m2 SecondStageElement) *RootExpr {
	return &RootExpr{Pipeline: asPipeline(e), MetricsPipeline: m1, MetricsSecondStage: m2}
}

func asPipeline(e PipelineElement) Pipeline {
	if p, ok := e.(Pipeline); ok {
		return p
	}
	return Pipeline{Elements: []PipelineElement{e}}
}

// =====================================================================
// Pipeline stages
// =====================================================================

// stagePosition says where in a pipeline a stage sits.
type stagePosition bool

const (
	// leadingStage is a pipeline's first stage, which may be a
	// parenthesised pipeline or an operation over parenthesised pipelines,
	// and may not be coalesce.
	leadingStage stagePosition = true
	// laterStage follows a `|`; a parenthesis there does not open a
	// pipeline.
	laterStage stagePosition = false
)

// parsePipelineStage parses one stage of a spanset pipeline. Every stage
// permits the same scalar-filter, grouping and selection forms. Only a later
// stage may be coalesce, and only a leading stage may open a parenthesised
// pipeline. A stage that opens with a parenthesis may also open the
// parenthesised scalar expression a scalar filter begins with: a later stage
// tells the two apart by the token after the parentheses
// (parseLaterParenStage), a leading stage by whether the parenthesis holds a
// scalar expression (isScalarParen).
func (c *cursor) parsePipelineStage(at stagePosition) PipelineElement {
	stage := c.parseStage(at)
	switch stage.(type) {
	case *SpansetFilter, SpansetOperation, Pipeline:
		// parseSpansetExpr set wrapped.
	default:
		c.wrapped = false
	}
	return stage
}

// parseStage parses a pipeline stage for parsePipelineStage, which sets the
// cursor's wrapped for a stage parseSpansetExpr did not parse.
func (c *cursor) parseStage(at stagePosition) PipelineElement {
	k := c.kind()
	switch {
	case k == tokOpenParen && at == laterStage:
		return c.parseLaterParenStage()
	case k == tokOpenParen && c.isScalarParen():
		return c.parseScalarStage()
	case isAggregateKeyword(k), isNumericLiteralStart(k):
		return c.parseScalarStage()
	}
	switch k {
	case tokBy:
		return c.parseGroupOperation()
	case tokCoalesce:
		if at == leadingStage {
			c.unexpected()
		}
		return c.parseCoalesceOperation()
	case tokSelect:
		return c.parseSelectOperation()
	case tokOpenBrace, tokOpenParen:
		if at == leadingStage {
			return c.parseSpansetExpr(2, eitherOperands)
		}
		return c.parseSpansetExpr(2, filterOperands)
	}
	c.unexpected()
	return nil
}

// isScalarParen reports whether the parenthesis at the cursor holds a scalar
// expression, `(count())` or `(1 + 2)`. At the start of a pipeline that
// parenthesis may also open a parenthesised pipeline or spanset expression.
func (c *cursor) isScalarParen() bool {
	return c.speculate(scalarParenProduction)
}

// isSpansetParen reports whether the parenthesis at the cursor holds a
// spanset expression, `({ } && { })`.
func (c *cursor) isSpansetParen() bool {
	return c.speculate(spansetParenProduction)
}

// parseLaterParenStage parses a later pipeline stage that opens with a
// parenthesis. The first token past the run of opening parentheses decides
// what they open: a spanset filter opens a parenthesised spanset expression,
// and an aggregate or a number opens the parenthesised scalar expression on
// the left of a scalar filter, so `{ } | (count()) > 1` is that filter and
// `{ } | (count() > 1)` is a syntax error at its `>`. Any other token is
// unexpected where it stands.
func (c *cursor) parseLaterParenStage() PipelineElement {
	// The input always ends with the end-of-input token or a lexical error
	// (tokenSource), either of which ends the run of parentheses.
	first := c.pos
	for c.kindAt(first) == tokOpenParen {
		first++
	}
	switch k := c.kindAt(first); {
	case k == tokOpenBrace:
		return c.parseSpansetExpr(2, filterOperands)
	case isAggregateKeyword(k), isNumericLiteralStart(k):
		return c.parseScalarStage()
	}
	c.pos = first
	c.unexpected()
	return nil
}

// parseScalarStage parses a stage that opens with a scalar expression, which
// is a scalar filter.
func (c *cursor) parseScalarStage() PipelineElement {
	return c.parseScalarFilter(c.parseScalarExpr(0))
}

// parseScalarFilter parses the rest of a scalar filter whose left scalar
// expression is lhs: a comparison operator and a second scalar expression.
func (c *cursor) parseScalarFilter(lhs ScalarExpression) ScalarFilter {
	lhsHeight := c.height
	if !isScalarFilterOp(c.kind()) {
		c.unexpected()
	}
	op := scalarFilterOp(c.advance().kind)
	rhs := c.parseScalarExpr(0)
	// The filter reports its taller side's height.
	c.height = max(lhsHeight, c.height)
	return ScalarFilter{Op: op, LHS: lhs, RHS: rhs}
}

func (c *cursor) parseGroupOperation() PipelineElement {
	c.expect(tokBy)
	c.expect(tokOpenParen)
	fe := c.parseFieldExpr(0)
	c.expectUnlisted(tokCloseParen)
	return GroupOperation{Expression: fe}
}

func (c *cursor) parseCoalesceOperation() PipelineElement {
	c.expect(tokCoalesce)
	c.expect(tokOpenParen)
	c.expect(tokCloseParen)
	return CoalesceOperation{}
}

func (c *cursor) parseSelectOperation() PipelineElement {
	c.expect(tokSelect)
	c.expect(tokOpenParen)
	attrs := c.parseAttributeList()
	c.closeList()
	return newSelectOperation(attrs)
}

// =====================================================================
// Spanset expressions (structural + set operators over spanset operands)
// =====================================================================

// spansetOperands says which operands a spanset operation may combine. The
// grammar keeps two families apart: spanset expressions (spanset filters, the
// operators over them, and parenthesised spanset expressions) and wrapped
// pipelines (parenthesised pipelines and the operators over them). Both
// operands of an operation belong to the same family, and the first operand
// decides which.
type spansetOperands int

const (
	// eitherOperands is the start of a leading stage, where a parenthesis
	// may open either family.
	eitherOperands spansetOperands = iota
	// filterOperands admits spanset expressions only: a parenthesis opens a
	// spanset expression, and a `|` inside it is a syntax error.
	filterOperands
	// wrappedOperands admits wrapped pipelines only: each operand opens
	// with a parenthesis.
	wrappedOperands
)

func (c *cursor) parseSpansetExpr(minPrec int, operands spansetOperands) SpansetExpression {
	defer c.restoreDepth(c.depth)
	c.enter()
	c.height = 1 // a leaf, unless the primary builds a taller expression
	left := c.parseSpansetPrimary(operands)
	height, wrapped := c.height, c.wrapped
	if operands == eitherOperands {
		operands = filterOperands
		if wrapped {
			operands = wrappedOperands
		}
	}
	for {
		k := c.kind()
		prec := spansetBinPrec(k)
		if prec == 0 || prec < minPrec {
			break
		}
		c.advance()
		right := c.parseSpansetExpr(prec+1, operands)
		height = max(height, c.height) + 1
		c.built(height)
		left = SpansetOperation{Op: spansetBinOp(k), LHS: left, RHS: right}
	}
	c.height, c.wrapped = height, wrapped
	return left
}

func (c *cursor) parseSpansetPrimary(operands spansetOperands) SpansetExpression {
	switch {
	case c.kind() == tokOpenBrace && operands != wrappedOperands:
		return c.parseSpansetFilter()
	case c.kind() == tokOpenParen && operands == filterOperands:
		return c.memoized(spansetParenProduction).(SpansetExpression)
	case c.kind() == tokOpenParen:
		return c.memoized(wrappedParenProduction).(SpansetExpression)
	}
	switch {
	case operands == wrappedOperands:
		c.unexpected(tokOpenParen)
	case operands == filterOperands && c.followsSpansetOperator():
		c.unexpected(tokOpenBrace, tokOpenParen)
	default:
		// The start of a stage, where far more than a spanset may begin.
		c.unexpected()
	}
	return nil
}

// spansetParen parses a parenthesised spanset expression from its opening
// parenthesis: spanset filters and the operators over them, with no `|`.
func (c *cursor) spansetParen() any {
	c.advance()
	inner := c.parseSpansetExpr(2, filterOperands)
	if c.kind() == tokPipe {
		c.unexpected()
	}
	c.wrapped = false
	// A spanset operator may continue the expression instead.
	c.expectUnlisted(tokCloseParen)
	return inner
}

// wrappedParen parses a parenthesised pipeline or spanset expression from its
// opening parenthesis (parseParenPipeline).
func (c *cursor) wrappedParen() any {
	c.advance()
	inner, wrapped := c.parseParenPipeline()
	// A pipeline may continue with a `|` instead; an operation over
	// parenthesised pipelines with a spanset operator, too many tokens to
	// list.
	if wrapped {
		c.expectUnlisted(tokCloseParen)
	} else {
		c.expectOr(tokCloseParen, tokPipe)
	}
	_, pipeline := inner.(Pipeline)
	c.wrapped = wrapped || pipeline
	return inner
}

// followsSpansetOperator reports whether the current token stands where a
// spanset operator's right operand begins, past any parentheses opened
// there: a spanset filter or a parenthesis is all that may begin it.
func (c *cursor) followsSpansetOperator() bool {
	i := c.pos - 1
	for i >= 0 && c.kindAt(i) == tokOpenParen {
		i--
	}
	return i >= 0 && spansetBinPrec(c.kindAt(i)) != 0
}

// parseParenPipeline parses the contents of a parenthesised spanset, which may
// itself be a `|`-chained pipeline or a spanset operator expression.
//
// Only a spanset expression proper — spanset filters and the operators over
// them — comes back unwrapped. Any other single stage (a scalar filter, a
// `by(...)`, a `select(...)`) is a one-stage pipeline in parentheses and comes
// back as a Pipeline, the same as a `|`-chained one, so the cursor's wrapped
// reads `(count() > 1) | rate()` exactly as it reads `({ } | count() > 1) |
// rate()`. ScalarFilter has to be named: it is a SpansetExpression too, so the
// type assertion alone would unwrap it.
//
// wrapped reports whether the contents are themselves parenthesised
// pipelines, alone or under spanset operators, rather than a pipeline.
func (c *cursor) parseParenPipeline() (inner SpansetExpression, wrapped bool) {
	first := c.parsePipelineStage(leadingStage)
	wrapped = c.wrapped
	if c.kind() == tokPipe && wrapped {
		c.unexpected()
	}
	if c.kind() != tokPipe {
		if _, scalar := first.(ScalarFilter); !scalar {
			if se, ok := first.(SpansetExpression); ok {
				return se, wrapped
			}
		}
		return asPipeline(first), wrapped
	}
	// The pipeline reports its tallest stage's height.
	height := c.height
	elems := []PipelineElement{first}
	for c.kind() == tokPipe {
		c.advance()
		elems = append(elems, c.parsePipelineStage(laterStage))
		height = max(height, c.height)
	}
	c.height = height
	return Pipeline{Elements: elems}, wrapped
}

func (c *cursor) parseSpansetFilter() *SpansetFilter {
	c.wrapped = false
	c.expect(tokOpenBrace)
	if _, ok := c.accept(tokCloseBrace); ok {
		return &SpansetFilter{Expression: NewStaticBool(true)}
	}
	fe := c.parseFieldExpr(0)
	c.built(c.height + 1)
	c.expectUnlisted(tokCloseBrace)
	return &SpansetFilter{Expression: fe}
}

// =====================================================================
// Field expressions (inside `{ ... }`, aggregate args, group-by)
// =====================================================================

func (c *cursor) parseFieldExpr(minPrec int) FieldExpression {
	defer c.restoreDepth(c.depth)
	c.enter()
	c.height = 1 // a leaf, unless the primary builds a taller expression
	return c.climbField(c.parseFieldUnary(), minPrec)
}

// climbField continues the field expression whose first operand, left, is
// parsed, with the binary operators that bind at least as tightly as
// minPrec. The cursor's height is left's on entry and the result's on
// return.
func (c *cursor) climbField(left FieldExpression, minPrec int) FieldExpression {
	height := c.height
	for {
		k := c.kind()
		prec := fieldBinPrec(k)
		if prec == 0 || prec < minPrec {
			break
		}
		c.advance()
		nextMin := prec + 1
		if k == tokPow {
			nextMin = prec // right associative
		}
		right := c.parseFieldExpr(nextMin)
		height = max(height, c.height) + 1
		c.built(height)
		left = makeFieldBinary(fieldBinOp(k), left, right)
	}
	c.height = height
	return left
}

// parseFieldUnary parses a field expression's operand: a primary, or a run
// of unary operators over one. Each operator's operand is the field
// expression climbed to precMul from the operator after it: a product or a
// power binds inside the operator, `-a * b` is `-(a * b)`, and a sum or a
// comparison does not, `-a + b` is `(-a) + b`. (The grammar ranks `!` and
// unary `-` at NOT, between ADD and MUL, where no binary operator sits, so
// climbing to MUL climbs past the same operators.) So a
// run is read in one loop and built from its innermost operator outwards,
// rather than descending once per operator: a run of a hundred thousand `!`
// costs no more stack than one. Each operator still opens one expression
// level, as the field expression it reads is one.
func (c *cursor) parseFieldUnary() FieldExpression {
	base := c.depth
	defer c.restoreDepth(base)
	var ops []tokenKind
	for k := c.kind(); k == tokSub || k == tokNot; k = c.kind() {
		ops = append(ops, c.advance().kind)
		c.enter()
	}
	operand := c.parseFieldPrimary()
	for i := len(ops) - 1; i >= 0; i-- {
		c.depth = base + i + 1
		operand = c.climbField(operand, precMul)
		c.built(c.height + 1)
		op := OpNot
		if ops[i] == tokSub {
			op = OpSub
		}
		operand = makeFieldUnary(op, operand)
	}
	return operand
}

func (c *cursor) parseFieldPrimary() FieldExpression {
	switch c.kind() {
	case tokOpenParen:
		return c.memoized(fieldParenProduction).(FieldExpression)
	case tokNil:
		// nil is an operand of `=` and `!=` alone: past their right side,
		// one of them must follow it.
		rhs := c.pos > 0 && isNilComparison(c.kindAt(c.pos-1))
		c.advance()
		if !rhs && !isNilComparison(c.kind()) {
			c.unexpected(tokEq, tokNeq)
		}
		return NewStaticNil()
	}
	if s, ok := c.tryParseStatic(); ok {
		return s
	}
	return c.parseAttributeNode()
}

// fieldParen parses a parenthesised field expression from its opening
// parenthesis.
func (c *cursor) fieldParen() any {
	c.advance()
	inner := c.parseFieldExpr(0)
	c.expectUnlisted(tokCloseParen)
	return inner
}

// isNilComparison reports whether k is one of the two comparisons that take
// a nil operand, `=` and `!=`.
func isNilComparison(k tokenKind) bool {
	return k == tokEq || k == tokNeq
}

// makeFieldBinary builds a binary field node, applying the grammar's nil
// handling (existence checks) and constant folding for trace-id operands.
func makeFieldBinary(op Operator, l, r FieldExpression) FieldExpression {
	lNil := isNilStatic(l)
	rNil := isNilStatic(r)
	if op == OpEqual || op == OpNotEqual {
		switch {
		case lNil && rNil:
			return NewStaticBool(false)
		case lNil || rNil:
			operand := l
			if lNil {
				operand = r
			}
			if op == OpNotEqual {
				return UnaryOperation{Op: OpExists, Expression: operand}
			}
			return UnaryOperation{Op: OpNotExists, Expression: operand}
		}
	}

	bin := &BinaryOperation{Op: op, LHS: l, RHS: r}
	if a, ok := l.(Attribute); ok && a.Intrinsic == IntrinsicTraceID {
		if s, ok := r.(Static); ok {
			bin.RHS = normalizeTraceIDOperand(s)
		}
	}
	if a, ok := r.(Attribute); ok && a.Intrinsic == IntrinsicTraceID {
		if s, ok := l.(Static); ok {
			bin.LHS = normalizeTraceIDOperand(s)
		}
	}
	return bin
}

// makeFieldUnary builds a unary field node, constant-folding negation and
// logical-not over a literal operand (matching the reference parser, which
// evaluates span-free unary expressions at parse time).
func makeFieldUnary(op Operator, e FieldExpression) FieldExpression {
	if s, ok := e.(Static); ok {
		switch op {
		case OpSub:
			if neg, ok := NegateStatic(s); ok {
				return neg
			}
		case OpNot:
			if b, ok := s.Bool(); ok {
				return NewStaticBool(!b)
			}
		}
	}
	return UnaryOperation{Op: op, Expression: e}
}

// NegateStatic returns the arithmetic negation of an int/float/duration
// literal, mirroring how the parser folds a unary minus over a constant
// operand. Any other Static type cannot be negated. Exported so the
// lowering package (which already imports ast) can reuse it instead of
// reimplementing the same Int/Float/Duration switch.
func NegateStatic(s Static) (Static, bool) {
	switch s.Type {
	case TypeInt:
		if i, ok := s.Int(); ok {
			return NewStaticInt(-i), true
		}
	case TypeFloat:
		return NewStaticFloat(-s.Float()), true
	case TypeDuration:
		if d, ok := s.Duration(); ok {
			return NewStaticDuration(-d), true
		}
	}
	return s, false
}

func normalizeTraceIDOperand(s Static) Static {
	if s.Type != TypeString {
		return s
	}
	id := strings.TrimLeft(s.EncodeToString(false), "0")
	return NewStaticString(id)
}

func isNilStatic(e FieldExpression) bool {
	s, ok := e.(Static)
	return ok && s.Type == TypeNil
}

// =====================================================================
// Scalar expressions (aggregate / static arithmetic)
// =====================================================================

func (c *cursor) parseScalarExpr(minPrec int) ScalarExpression {
	return c.parseScalarWith(minPrec, c.parseScalarPrimary)
}

// parseScalarWith parses scalar arithmetic whose operands operand reads: the
// scalar expression production, for MaxNestingDepth's bounds.
func (c *cursor) parseScalarWith(minPrec int, operand func() ScalarExpression) ScalarExpression {
	defer c.restoreDepth(c.depth)
	c.enter()
	c.height = 1 // a leaf, unless the operand builds a taller expression
	return c.climbScalar(operand(), minPrec, operand)
}

// climbScalar continues the scalar arithmetic whose first operand, left, is
// parsed, reading each further operand with operand: the scalar operands of a
// scalar filter (parseScalarPrimary) or the scalar pipeline operands of a
// comparison between scalar pipelines (parseScalarPipelineOperand). The
// cursor's height is left's on entry and the result's on return.
func (c *cursor) climbScalar(left ScalarExpression, minPrec int, operand func() ScalarExpression) ScalarExpression {
	height := c.height
	for {
		k := c.kind()
		prec := scalarArithPrec(k)
		if prec == 0 || prec < minPrec {
			break
		}
		c.advance()
		nextMin := prec + 1
		if k == tokPow {
			nextMin = prec
		}
		right := c.parseScalarWith(nextMin, operand)
		height = max(height, c.height) + 1
		c.built(height)
		left = ScalarOperation{Op: fieldBinOp(k), LHS: left, RHS: right}
	}
	c.height = height
	return left
}

// isAggregateKeyword reports whether k begins a spanset aggregate, the
// operand a scalar filter's left side is.
func isAggregateKeyword(k tokenKind) bool {
	switch k {
	case tokCount, tokMax, tokMin, tokAvg, tokSum:
		return true
	}
	return false
}

// isNumericLiteralStart reports whether k begins a number: an integer, a
// float, a duration, or the minus sign of a negative one.
func isNumericLiteralStart(k tokenKind) bool {
	switch k {
	case tokInteger, tokFloat, tokDuration, tokSub:
		return true
	}
	return false
}

// parseScalarPrimary parses an operand of a scalar expression: an aggregate,
// a number, a negated number, or a parenthesised scalar expression. The
// grammar admits no other literal here, and negates only a number.
func (c *cursor) parseScalarPrimary() ScalarExpression {
	if isAggregateKeyword(c.kind()) {
		return c.parseAggregate()
	}
	switch c.kind() {
	case tokOpenParen:
		return c.memoized(scalarParenProduction).(ScalarExpression)
	case tokInteger, tokFloat, tokDuration:
		s, _ := c.tryParseStatic()
		return s
	case tokSub:
		if s, ok := c.tryParseStatic(); ok {
			return s
		}
		c.advance()
		c.unexpected(tokInteger, tokFloat, tokDuration)
	}
	c.unexpected()
	return nil
}

// scalarParen parses a parenthesised scalar expression from its opening
// parenthesis.
func (c *cursor) scalarParen() any {
	c.advance()
	inner := c.parseScalarExpr(0)
	if _, ok := c.accept(tokCloseParen); !ok {
		c.unexpected()
	}
	return inner
}

func (c *cursor) parseAggregate() Aggregate {
	switch c.advance().kind {
	case tokCount:
		c.expect(tokOpenParen)
		c.expect(tokCloseParen)
		return newAggregate(AggregateCount, nil)
	case tokMax:
		return newAggregate(AggregateMax, c.parseAggregateArg())
	case tokMin:
		return newAggregate(AggregateMin, c.parseAggregateArg())
	case tokAvg:
		return newAggregate(AggregateAvg, c.parseAggregateArg())
	case tokSum:
		return newAggregate(AggregateSum, c.parseAggregateArg())
	default:
		c.fail("syntax error: expected aggregate")
		return Aggregate{}
	}
}

func (c *cursor) parseAggregateArg() FieldExpression {
	c.expect(tokOpenParen)
	fe := c.parseFieldExpr(0)
	c.expectUnlisted(tokCloseParen)
	return fe
}

// closeList consumes the `)` that closes a comma-separated list. A `,` may
// continue the list instead.
func (c *cursor) closeList() {
	c.expectOr(tokCloseParen, tokComma)
}

// =====================================================================
// Statics
// =====================================================================

// tryParseStatic parses a literal value if the current token begins one. It
// also reads `- <number>` as a negative number.
func (c *cursor) tryParseStatic() (Static, bool) {
	switch c.kind() {
	case tokString:
		return NewStaticString(c.advance().str), true
	case tokInteger:
		return NewStaticInt(c.advance().integer()), true
	case tokFloat:
		return NewStaticFloat(c.advance().float()), true
	case tokDuration:
		return NewStaticDuration(c.advance().duration()), true
	case tokTrue:
		c.advance()
		return NewStaticBool(true), true
	case tokFalse:
		c.advance()
		return NewStaticBool(false), true
	case tokStatusOk:
		c.advance()
		return NewStaticStatus(StatusOk), true
	case tokStatusError:
		c.advance()
		return NewStaticStatus(StatusError), true
	case tokStatusUnset:
		c.advance()
		return NewStaticStatus(StatusUnset), true
	case tokKindUnspecified:
		c.advance()
		return NewStaticKind(KindUnspecified), true
	case tokKindInternal:
		c.advance()
		return NewStaticKind(KindInternal), true
	case tokKindServer:
		c.advance()
		return NewStaticKind(KindServer), true
	case tokKindClient:
		c.advance()
		return NewStaticKind(KindClient), true
	case tokKindProducer:
		c.advance()
		return NewStaticKind(KindProducer), true
	case tokKindConsumer:
		c.advance()
		return NewStaticKind(KindConsumer), true
	case tokSub:
		// negative numeric literal
		switch c.kindAt(c.pos + 1) {
		case tokInteger:
			c.advance()
			return NewStaticInt(-c.advance().integer()), true
		case tokFloat:
			c.advance()
			return NewStaticFloat(-c.advance().float()), true
		case tokDuration:
			c.advance()
			return NewStaticDuration(-c.advance().duration()), true
		}
		return Static{}, false
	case tokIdentifier:
		name := c.peek().str
		switch name {
		case "minInt":
			c.advance()
			return NewStaticInt(math.MinInt), true
		case "maxInt":
			c.advance()
			return NewStaticInt(math.MaxInt), true
		default:
			c.fail("unknown identifier: %s", name)
			return Static{}, false
		}
	default:
		return Static{}, false
	}
}

// =====================================================================
// Attributes and intrinsics
// =====================================================================

func (c *cursor) parseAttributeList() []Attribute {
	attrs := []Attribute{c.parseAttributeNode()}
	for c.kind() == tokComma {
		c.advance()
		attrs = append(attrs, c.parseAttributeNode())
	}
	return attrs
}

// parseAttributeNode parses one attribute reference: a bare intrinsic, a
// scope-colon intrinsic, or a scope-dot attribute.
func (c *cursor) parseAttributeNode() Attribute {
	k := c.kind()
	if in, ok := bareIntrinsic(k); ok {
		c.advance()
		return NewIntrinsic(in)
	}
	switch k {
	case tokTraceColon, tokSpanColon, tokEventColon, tokLinkColon, tokInstrColon:
		return c.parseScopedIntrinsic()
	case tokDot, tokResourceDot, tokSpanDot, tokParentDot,
		tokEventDot, tokLinkDot, tokInstrDot:
		return c.parseAttributeField()
	default:
		c.unexpected()
		return Attribute{}
	}
}

func bareIntrinsic(k tokenKind) (Intrinsic, bool) {
	switch k {
	case tokIDuration:
		return IntrinsicDuration, true
	case tokName:
		return IntrinsicName, true
	case tokStatus:
		return IntrinsicStatus, true
	case tokStatusMessage:
		return IntrinsicStatusMessage, true
	case tokKind:
		return IntrinsicKind, true
	case tokParent:
		return IntrinsicParent, true
	case tokRootName:
		return IntrinsicTraceRootSpan, true
	case tokRootServiceName:
		return IntrinsicTraceRootService, true
	case tokTraceDuration:
		return IntrinsicTraceDuration, true
	case tokNestedSetLeft:
		return IntrinsicNestedSetLeft, true
	case tokNestedSetRight:
		return IntrinsicNestedSetRight, true
	case tokNestedSetParent:
		return IntrinsicNestedSetParent, true
	default:
		return IntrinsicNone, false
	}
}

func (c *cursor) parseScopedIntrinsic() Attribute {
	scope := c.advance().kind
	in, spelling, ok := scopedIntrinsic(scope, c.kind())
	if !ok {
		c.unexpected(scopedIntrinsicFields(scope)...)
	}
	c.advance()
	attr := NewIntrinsic(in)
	attr.Spelling = spelling
	return attr
}

// scopedIntrinsicFields lists the intrinsic keywords scope may prefix, in
// the order the reference parser lists expected tokens: the order of the
// intrinsic keyword kinds, tokIDuration through tokVersion.
func scopedIntrinsicFields(scope tokenKind) []tokenKind {
	var fields []tokenKind
	for k := tokIDuration; k <= tokVersion; k++ {
		if _, _, ok := scopedIntrinsic(scope, k); ok {
			fields = append(fields, k)
		}
	}
	return fields
}

// scopedIntrinsic resolves a scope-colon token pair (span:, trace:, …) to
// the intrinsic it names. Lowering and validation dispatch on that bare
// Intrinsic alone, so a scoped spelling that also has a bare form
// (span:status vs status, trace:duration vs duration, …) resolves to the
// SAME Intrinsic constant its bare twin does — behaviour is identical
// either way, only the surface text differs. spelling carries that surface
// text, as the matching ScopedIntrinsic* constant, for Attribute.String()
// to render; it is IntrinsicNone for a field with only one spelling
// (span:id, event:name, …), whose own Intrinsic already renders scoped.
func scopedIntrinsic(scope, field tokenKind) (in, spelling Intrinsic, ok bool) {
	switch scope {
	case tokTraceColon:
		switch field {
		case tokIDuration:
			return IntrinsicTraceDuration, ScopedIntrinsicTraceDuration, true
		case tokRootName:
			return IntrinsicTraceRootSpan, ScopedIntrinsicTraceRootName, true
		case tokRootService:
			return IntrinsicTraceRootService, ScopedIntrinsicTraceRootService, true
		case tokID:
			return IntrinsicTraceID, IntrinsicNone, true
		}
	case tokSpanColon:
		switch field {
		case tokIDuration:
			return IntrinsicDuration, ScopedIntrinsicSpanDuration, true
		case tokName:
			return IntrinsicName, ScopedIntrinsicSpanName, true
		case tokKind:
			return IntrinsicKind, ScopedIntrinsicSpanKind, true
		case tokStatus:
			return IntrinsicStatus, ScopedIntrinsicSpanStatus, true
		case tokStatusMessage:
			return IntrinsicStatusMessage, ScopedIntrinsicSpanStatusMessage, true
		case tokID:
			return IntrinsicSpanID, IntrinsicNone, true
		case tokParentID:
			return IntrinsicParentID, IntrinsicNone, true
		case tokChildCount:
			return IntrinsicChildCount, IntrinsicNone, true
		}
	case tokEventColon:
		switch field {
		case tokName:
			return IntrinsicEventName, IntrinsicNone, true
		case tokTimeSinceStart:
			return IntrinsicEventTimeSinceStart, IntrinsicNone, true
		}
	case tokLinkColon:
		switch field {
		case tokTraceID:
			return IntrinsicLinkTraceID, IntrinsicNone, true
		case tokSpanID:
			return IntrinsicLinkSpanID, IntrinsicNone, true
		}
	case tokInstrColon:
		switch field {
		case tokName:
			return IntrinsicInstrumentationName, IntrinsicNone, true
		case tokVersion:
			return IntrinsicInstrumentationVersion, IntrinsicNone, true
		}
	}
	return IntrinsicNone, IntrinsicNone, false
}

func (c *cursor) parseAttributeField() Attribute {
	scope := c.advance().kind
	switch scope {
	case tokDot:
		name := c.expect(tokIdentifier).str
		c.expect(tokEndAttribute)
		return NewAttribute(name)
	case tokResourceDot:
		name := c.expect(tokIdentifier).str
		c.expect(tokEndAttribute)
		return NewScopedAttribute(AttributeScopeResource, false, name)
	case tokSpanDot:
		name := c.expect(tokIdentifier).str
		c.expect(tokEndAttribute)
		return NewScopedAttribute(AttributeScopeSpan, false, name)
	case tokParentDot:
		switch c.kind() {
		case tokResourceDot:
			c.advance()
			name := c.expect(tokIdentifier).str
			c.expect(tokEndAttribute)
			return NewScopedAttribute(AttributeScopeResource, true, name)
		case tokSpanDot:
			c.advance()
			name := c.expect(tokIdentifier).str
			c.expect(tokEndAttribute)
			return NewScopedAttribute(AttributeScopeSpan, true, name)
		default:
			name := c.expectOr(tokIdentifier, tokResourceDot, tokSpanDot).str
			c.expect(tokEndAttribute)
			return NewScopedAttribute(AttributeScopeNone, true, name)
		}
	case tokEventDot:
		name := c.expect(tokIdentifier).str
		c.expect(tokEndAttribute)
		return NewScopedAttribute(AttributeScopeEvent, false, name)
	case tokLinkDot:
		name := c.expect(tokIdentifier).str
		c.expect(tokEndAttribute)
		return NewScopedAttribute(AttributeScopeLink, false, name)
	case tokInstrDot:
		name := c.expect(tokIdentifier).str
		c.expect(tokEndAttribute)
		return NewScopedAttribute(AttributeScopeInstrumentation, false, name)
	default:
		c.unexpected()
		return Attribute{}
	}
}

// =====================================================================
// Metrics first stage
// =====================================================================

func isMetricsFirstStage(k tokenKind) bool {
	switch k {
	case tokRate, tokCountOverTime, tokMinOverTime, tokMaxOverTime,
		tokAvgOverTime, tokSumOverTime, tokQuantileOverTime,
		tokHistogramOverTime, tokCompare:
		return true
	default:
		return false
	}
}

func (c *cursor) parseMetricsFirstStage() FirstStageElement {
	switch c.advance().kind {
	case tokRate:
		c.expect(tokOpenParen)
		c.expect(tokCloseParen)
		return newMetricsAggregate(MetricsAggregateRate, Attribute{}, c.parseOptionalBy(), nil)
	case tokCountOverTime:
		c.expect(tokOpenParen)
		c.expect(tokCloseParen)
		return newMetricsAggregate(MetricsAggregateCountOverTime, Attribute{}, c.parseOptionalBy(), nil)
	case tokMinOverTime:
		attr := c.parseParenAttribute()
		return newMetricsAggregate(MetricsAggregateMinOverTime, attr, c.parseOptionalBy(), nil)
	case tokMaxOverTime:
		attr := c.parseParenAttribute()
		return newMetricsAggregate(MetricsAggregateMaxOverTime, attr, c.parseOptionalBy(), nil)
	case tokSumOverTime:
		attr := c.parseParenAttribute()
		return newMetricsAggregate(MetricsAggregateSumOverTime, attr, c.parseOptionalBy(), nil)
	case tokAvgOverTime:
		attr := c.parseParenAttribute()
		return newAverageOverTimeAggregator(attr, c.parseOptionalBy())
	case tokHistogramOverTime:
		attr := c.parseParenAttribute()
		return newMetricsAggregate(MetricsAggregateHistogramOverTime, attr, c.parseOptionalBy(), nil)
	case tokQuantileOverTime:
		c.expect(tokOpenParen)
		attr := c.parseAttributeNode()
		c.expect(tokComma)
		qs := c.parseNumericList()
		c.closeList()
		return newMetricsAggregate(MetricsAggregateQuantileOverTime, attr, c.parseOptionalBy(), qs)
	case tokCompare:
		return c.parseCompare()
	default:
		c.fail("syntax error: expected a metrics aggregation")
		return nil
	}
}

func (c *cursor) parseParenAttribute() Attribute {
	c.expect(tokOpenParen)
	attr := c.parseAttributeNode()
	c.expect(tokCloseParen)
	return attr
}

// parseOptionalBy parses a trailing `by(attr, ...)` grouping if present.
func (c *cursor) parseOptionalBy() []Attribute {
	if c.kind() != tokBy {
		return nil
	}
	c.advance()
	c.expect(tokOpenParen)
	attrs := c.parseAttributeList()
	c.closeList()
	return attrs
}

func (c *cursor) parseNumericList() []float64 {
	var out []float64
	out = append(out, c.parseNumeric())
	for c.kind() == tokComma {
		c.advance()
		out = append(out, c.parseNumeric())
	}
	return out
}

func (c *cursor) parseNumeric() float64 {
	switch c.kind() {
	case tokInteger:
		return float64(c.advance().integer())
	case tokFloat:
		return c.advance().float()
	default:
		c.unexpected(tokInteger, tokFloat)
		return 0
	}
}

// compareDefaultTopN is the default number of distinguishing attributes the
// `compare()` first stage reports when no explicit count is given.
const compareDefaultTopN = 10

func (c *cursor) parseCompare() FirstStageElement {
	c.expect(tokOpenParen)
	filter := c.parseSpansetFilter()
	topN := compareDefaultTopN
	start, end := 0, 0
	if c.kind() == tokComma {
		c.advance()
		topN = c.expectInteger()
		if c.kind() == tokComma {
			c.advance()
			start = c.expectInteger()
			c.expect(tokComma)
			end = c.expectInteger()
			c.expect(tokCloseParen)
			return newMetricsCompare(filter, topN, start, end)
		}
	}
	c.closeList()
	return newMetricsCompare(filter, topN, start, end)
}

func (c *cursor) expectInteger() int {
	return c.expect(tokInteger).integer()
}

// =====================================================================
// Metrics second stage
// =====================================================================

// parseSecondStagePipeline parses zero or more second-stage elements (topk /
// bottomk via `| ...`, or a bare metrics filter). Returns nil when none are
// present; otherwise a *ChainedSecondStage recording the textual separators.
func (c *cursor) parseSecondStagePipeline() SecondStageElement {
	var chain *ChainedSecondStage
	for {
		switch {
		case isScalarFilterOp(c.kind()):
			mf := c.parseMetricsFilter()
			if chain == nil {
				chain = newChainedSecondStage()
			}
			chain.Append(mf, " ")
		case c.kind() == tokPipe:
			c.advance() // PIPE
			if !isSecondStageKeyword(c.kind()) {
				c.unexpected(tokTopK, tokBottomK)
			}
			ts := c.parseTopKBottomK()
			if chain == nil {
				chain = newChainedSecondStage()
			}
			chain.Append(ts, " | ")
		default:
			if chain == nil {
				return nil
			}
			return chain
		}
	}
}

func isSecondStageKeyword(k tokenKind) bool {
	return k == tokTopK || k == tokBottomK
}

func (c *cursor) parseTopKBottomK() SecondStageElement {
	op := OpTopK
	if c.advance().kind == tokBottomK {
		op = OpBottomK
	}
	c.expect(tokOpenParen)
	n := c.expectInteger()
	c.expect(tokCloseParen)
	return newTopKBottomK(op, n)
}

func (c *cursor) parseMetricsFilter() SecondStageElement {
	op := scalarFilterOp(c.advance().kind)
	value := c.parseMetricsFilterValue()
	return newMetricsFilter(op, value)
}

func (c *cursor) parseMetricsFilterValue() float64 {
	neg := false
	if c.kind() == tokSub {
		c.advance()
		neg = true
	}
	var v float64
	switch c.kind() {
	case tokInteger:
		v = float64(c.advance().integer())
	case tokFloat:
		v = c.advance().float()
	case tokDuration:
		v = float64(c.advance().duration()) / float64(time.Second)
	default:
		if neg {
			c.unexpected(tokInteger, tokFloat, tokDuration)
		}
		c.unexpected(tokInteger, tokFloat, tokDuration, tokSub)
	}
	if neg {
		return -v
	}
	return v
}

// =====================================================================
// Hints
// =====================================================================

func (c *cursor) parseHints() *Hints {
	c.expect(tokWith)
	c.expect(tokOpenParen)
	hints := []*Hint{c.parseHint()}
	for c.kind() == tokComma {
		c.advance()
		hints = append(hints, c.parseHint())
	}
	c.closeList()
	return &Hints{Hints: hints}
}

func (c *cursor) parseHint() *Hint {
	name := c.expect(tokIdentifier).str
	c.expect(tokEq)
	// A hint's value is a literal as written: tryParseStatic's
	// negative-number form belongs to scalar operands alone.
	if c.kind() == tokSub {
		c.unexpected()
	}
	val, ok := c.tryParseStatic()
	if !ok {
		c.unexpected()
	}
	return &Hint{Name: name, Value: val}
}
