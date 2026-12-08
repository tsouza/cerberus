package ast

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// parser is a hand-written recursive-descent + precedence-climbing parser over
// the token slice produced by the lexer. It produces the native TraceQL AST
// directly, building the same node shapes the grammar's actions describe.
//
// The grammar shares one operator-precedence table across its field, spanset
// and scalar expression layers; the parser encodes that table once (see the
// *Prec helpers) and reuses it per layer, dispatching the same operator token
// to the layer-appropriate node (BinaryOperation / SpansetOperation /
// ScalarOperation) by the static role of its operands.
type parser struct {
	toks []token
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
	// built; see maxNestingDepth.
	depth  int
	height int
}

// maxNestingDepth bounds how deep a query's expressions may go, two ways.
// The parser may not open more than this many spanset, field or scalar
// expressions inside one another: it descends once per opened expression.
// And no spanset, field or scalar expression it builds may be taller than
// this: a leaf counts one, a spanset filter or unary operator one more than
// its operand, and a binary operator one more than the taller of its
// operands, so a chain of `&&`, `||` or `+` counts one per operator, however
// it is parenthesised. A parenthesis builds no node; it opens an expression,
// which the first bound counts. The nodes around those expressions
// (pipelines, scalar filters, aggregates, by()) are not counted, and add at
// most a few levels per opened expression. Every pass over the finished tree
// (validation, rewrites, condition extraction, lowering, emission) recurses
// over its height. The two bounds together keep a query
// from exhausting the goroutine stack, which is fatal and cannot be
// recovered, whatever size cap the request passed. A query past either is a
// syntax error at the token where it goes too deep.
//
// Reference Tempo's goyacc parser keeps its state on a heap stack and has
// no such bound. Ten thousand levels is far more than any query a person or
// Grafana writes, and more than twenty times below the shallowest stack
// overflow measured on the passes it guards, at Go's default stack limit: a
// chain of `>>` overflows the SQL emitter at about 215,000 operators, a
// chain of `||` the lowering at about 250,000, and a run of `(` this parser
// at about 990,000 (each measured under a 16 or 64 MiB stack limit and
// scaled to the 512 MiB a stack can reach under the default).
const maxNestingDepth = 10_000

// enter opens one more expression production, failing past
// maxNestingDepth. Each expression production calls it first and defers
// restoreDepth.
func (c *cursor) enter() {
	if c.depth++; c.depth > maxNestingDepth {
		c.fail("%s", nestingDepthMessage())
	}
}

// restoreDepth returns the depth to what it was when a production began.
func (c *cursor) restoreDepth(depth int) { c.depth = depth }

// built records the height of the expression just built, failing past
// maxNestingDepth.
func (c *cursor) built(height int) {
	if height > maxNestingDepth {
		c.fail("%s", nestingDepthMessage())
	}
	c.height = height
}

// nestingDepthMessage is the syntax error a query past maxNestingDepth
// answers, from the parser or from tokenize's early stop on parentheses.
func nestingDepthMessage() string {
	return fmt.Sprintf("syntax error: expression deeper than %d levels", maxNestingDepth)
}

func (c *cursor) peek() token     { return c.p.toks[c.pos] }
func (c *cursor) kind() tokenKind { return c.p.toks[c.pos].kind }

func (c *cursor) advance() token {
	t := c.p.toks[c.pos]
	if c.pos < len(c.p.toks)-1 {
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
	t := c.peek()
	if t.kind != k {
		c.fail("syntax error: unexpected %s, expecting %s", t.kind, k)
	}
	return c.advance()
}

func (c *cursor) fail(format string, args ...any) {
	t := c.peek()
	panic(parseErr{msg: fmt.Sprintf(format, args...), line: t.line, col: t.col})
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
	precNot = 5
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
	first := c.parsePipelineStage(leadingStage)
	if c.kind() == tokPipe && carriesWrappedPipeline(first) {
		c.fail("syntax error: unexpected %s, expecting %s", tokPipe, tokWith)
	}
	elems := []PipelineElement{first}

	var m1 FirstStageElement
	var m2 SecondStageElement

	for c.kind() == tokPipe {
		if isMetricsFirstStage(c.p.toks[c.pos+1].kind) {
			c.advance() // consume PIPE
			m1 = c.parseMetricsFirstStage()
			m2 = c.parseSecondStagePipeline()
			break
		}
		c.advance() // consume PIPE
		elems = append(elems, c.parsePipelineStage(laterStage))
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

	if c.kind() == tokWith {
		root.Hints = c.parseHints()
	}

	if c.kind() != tokEOF {
		c.fail("syntax error: unexpected %s, expecting %s", c.kind(), tokEOF)
	}
	return root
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
// pipeline. A later stage that opens with a parenthesis is a parenthesised
// spanset expression or the parenthesised scalar expression a scalar filter
// begins with (parseLaterParenStage); a leading stage does not parse a
// parenthesised scalar expression (#4178).
func (c *cursor) parsePipelineStage(at stagePosition) PipelineElement {
	if c.kind() == tokOpenParen && at == laterStage {
		return c.parseLaterParenStage()
	}
	if isAggregateKeyword(c.kind()) {
		return c.parseScalarStage()
	}
	switch c.kind() {
	case tokBy:
		return c.parseGroupOperation()
	case tokCoalesce:
		if at == leadingStage {
			c.fail("syntax error: unexpected %s", tokCoalesce)
		}
		return c.parseCoalesceOperation()
	case tokSelect:
		return c.parseSelectOperation()
	case tokInteger, tokFloat, tokDuration, tokString, tokTrue, tokFalse,
		tokStatusOk, tokStatusError, tokStatusUnset,
		tokKindUnspecified, tokKindInternal, tokKindServer, tokKindClient,
		tokKindProducer, tokKindConsumer, tokSub:
		// A leading literal can only begin a scalar filter (e.g. `2 > count()`).
		return c.parseScalarStage()
	default:
		if at == leadingStage {
			return c.parseSpansetExpr(2, eitherOperands)
		}
		return c.parseSpansetExpr(2, filterOperands)
	}
}

// parseLaterParenStage parses a later pipeline stage that opens with a
// parenthesis. The first token past the run of opening parentheses decides
// what they open: a spanset filter opens a parenthesised spanset expression,
// and an aggregate or a number opens the parenthesised scalar expression on
// the left of a scalar filter, so `{ } | (count()) > 1` is that filter and
// `{ } | (count() > 1)` is a syntax error at its `>`. Any other token is
// unexpected where it stands.
func (c *cursor) parseLaterParenStage() PipelineElement {
	// The token slice always ends with the end-of-input token, which ends
	// the run of parentheses.
	first := c.pos
	for c.p.toks[first].kind == tokOpenParen {
		first++
	}
	switch k := c.p.toks[first].kind; {
	case k == tokOpenBrace:
		return c.parseSpansetExpr(2, filterOperands)
	case isAggregateKeyword(k), isNumericLiteralStart(k):
		return c.parseScalarStage()
	}
	c.pos = first
	c.fail("syntax error: unexpected %s", c.kind())
	return nil
}

// parseScalarStage parses an aggregate-or-literal-led stage, which is a
// scalar filter: a scalar expression, a comparison operator, and a second
// scalar expression.
func (c *cursor) parseScalarStage() PipelineElement {
	lhs := c.parseScalarExpr(0)
	lhsHeight := c.height
	if !isScalarFilterOp(c.kind()) {
		c.fail("syntax error: unexpected %s", c.kind())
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
	c.expect(tokCloseParen)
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
	c.expect(tokCloseParen)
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
	height := c.height
	if operands == eitherOperands {
		operands = filterOperands
		if carriesWrappedPipeline(left) {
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
	c.height = height
	return left
}

func (c *cursor) parseSpansetPrimary(operands spansetOperands) SpansetExpression {
	switch {
	case c.kind() == tokOpenBrace && operands != wrappedOperands:
		return c.parseSpansetFilter()
	case c.kind() == tokOpenParen && operands == filterOperands:
		c.advance()
		inner := c.parseSpansetExpr(2, filterOperands)
		if c.kind() == tokPipe {
			c.fail("syntax error: unexpected %s", tokPipe)
		}
		c.expect(tokCloseParen)
		return inner
	case c.kind() == tokOpenParen:
		c.advance()
		inner := c.parseParenPipeline()
		c.expect(tokCloseParen)
		return inner
	}
	switch operands {
	case filterOperands:
		c.fail("syntax error: unexpected %s, expecting %s or %s", c.kind(), tokOpenBrace, tokOpenParen)
	case wrappedOperands:
		c.fail("syntax error: unexpected %s, expecting %s", c.kind(), tokOpenParen)
	default:
		c.fail("syntax error: unexpected %s, expecting a spanset", c.kind())
	}
	return nil
}

// parseParenPipeline parses the contents of a parenthesised spanset, which may
// itself be a `|`-chained pipeline or a spanset operator expression.
//
// Only a spanset expression proper — spanset filters and the operators over
// them — comes back unwrapped. Any other single stage (a scalar filter, a
// `by(...)`, a `select(...)`) is a one-stage pipeline in parentheses and comes
// back as a Pipeline, the same as a `|`-chained one, so carriesWrappedPipeline
// sees `(count() > 1) | rate()` exactly as it sees `({ } | count() > 1) |
// rate()`. ScalarFilter has to be named: it is a SpansetExpression too, so the
// type assertion alone would unwrap it.
func (c *cursor) parseParenPipeline() SpansetExpression {
	first := c.parsePipelineStage(leadingStage)
	if c.kind() == tokPipe && carriesWrappedPipeline(first) {
		c.fail("syntax error: unexpected %s", tokPipe)
	}
	if c.kind() != tokPipe {
		if _, scalar := first.(ScalarFilter); !scalar {
			if se, ok := first.(SpansetExpression); ok {
				return se
			}
		}
		return asPipeline(first)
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
	return Pipeline{Elements: elems}
}

// carriesWrappedPipeline reports whether a pipeline's first stage is, or
// holds as a spanset-operation operand at any depth, a parenthesised
// pipeline — the only parse that yields a Pipeline inside a stage
// (parseParenPipeline). The grammar begins a `|`-chained pipeline with a
// spanset expression (spanset filters and the operators over them, however
// parenthesised) or with a bare scalar filter, `by(...)` or `select(...)`; a
// parenthesised pipeline belongs to the separate wrapped form, which no
// production lets a `|` follow. `({ } | count() > 1) | rate()` and
// `({ } | count() > 1) && ({ } | count() > 1) | rate()` are therefore syntax
// errors, while `({ } && { }) | rate()`, whose parentheses hold no pipeline,
// is not.
func carriesWrappedPipeline(e PipelineElement) bool {
	switch v := e.(type) {
	case Pipeline:
		return true
	case SpansetOperation:
		return carriesWrappedPipeline(v.LHS) || carriesWrappedPipeline(v.RHS)
	}
	return false
}

func (c *cursor) parseSpansetFilter() *SpansetFilter {
	c.expect(tokOpenBrace)
	if _, ok := c.accept(tokCloseBrace); ok {
		return &SpansetFilter{Expression: NewStaticBool(true)}
	}
	fe := c.parseFieldExpr(0)
	c.built(c.height + 1)
	c.expect(tokCloseBrace)
	return &SpansetFilter{Expression: fe}
}

// =====================================================================
// Field expressions (inside `{ ... }`, aggregate args, group-by)
// =====================================================================

func (c *cursor) parseFieldExpr(minPrec int) FieldExpression {
	defer c.restoreDepth(c.depth)
	c.enter()
	c.height = 1 // a leaf, unless the primary builds a taller expression
	left := c.parseFieldUnary()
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

func (c *cursor) parseFieldUnary() FieldExpression {
	switch c.kind() {
	case tokSub:
		c.advance()
		operand := c.parseFieldExpr(precNot)
		c.built(c.height + 1)
		return makeFieldUnary(OpSub, operand)
	case tokNot:
		c.advance()
		operand := c.parseFieldExpr(precMul)
		c.built(c.height + 1)
		return makeFieldUnary(OpNot, operand)
	default:
		return c.parseFieldPrimary()
	}
}

func (c *cursor) parseFieldPrimary() FieldExpression {
	switch c.kind() {
	case tokOpenParen:
		c.advance()
		inner := c.parseFieldExpr(0)
		c.expect(tokCloseParen)
		return inner
	case tokNil:
		c.advance()
		return NewStaticNil()
	}
	if s, ok := c.tryParseStatic(); ok {
		return s
	}
	return c.parseAttributeNode()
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
	defer c.restoreDepth(c.depth)
	c.enter()
	c.height = 1 // a leaf, unless the primary builds a taller expression
	left := c.parseScalarPrimary()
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
		right := c.parseScalarExpr(nextMin)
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

func (c *cursor) parseScalarPrimary() ScalarExpression {
	if isAggregateKeyword(c.kind()) {
		return c.parseAggregate()
	}
	switch c.kind() {
	case tokOpenParen:
		c.advance()
		inner := c.parseScalarExpr(0)
		// The reference parser reports a token that neither closes the
		// parenthesis nor continues the expression inside it with no
		// expected alternatives: more tokens are valid here than it lists.
		if _, ok := c.accept(tokCloseParen); !ok {
			c.fail("syntax error: unexpected %s", c.kind())
		}
		return inner
	}
	if s, ok := c.tryParseStatic(); ok {
		return s
	}
	c.fail("syntax error: unexpected %s in scalar expression", c.kind())
	return nil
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
	c.expect(tokCloseParen)
	return fe
}

// =====================================================================
// Statics
// =====================================================================

// tryParseStatic parses a literal value if the current token begins one. It
// also handles the `- <number>` literal form used in scalar contexts.
func (c *cursor) tryParseStatic() (Static, bool) {
	switch c.kind() {
	case tokString:
		return NewStaticString(c.advance().str), true
	case tokInteger:
		return NewStaticInt(c.advance().i), true
	case tokFloat:
		return NewStaticFloat(c.advance().f), true
	case tokDuration:
		return NewStaticDuration(c.advance().d), true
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
		switch c.p.toks[c.pos+1].kind {
		case tokInteger:
			c.advance()
			return NewStaticInt(-c.advance().i), true
		case tokFloat:
			c.advance()
			return NewStaticFloat(-c.advance().f), true
		case tokDuration:
			c.advance()
			return NewStaticDuration(-c.advance().d), true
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
		c.fail("syntax error: unexpected %s, expecting an attribute", k)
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
	field := c.advance().kind
	in, spelling, ok := scopedIntrinsic(scope, field)
	if !ok {
		c.fail("syntax error: %s is not a valid scoped intrinsic", field)
	}
	attr := NewIntrinsic(in)
	attr.Spelling = spelling
	return attr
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
			name := c.expect(tokIdentifier).str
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
		c.fail("syntax error: unexpected %s, expecting an attribute scope", scope)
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
		c.expect(tokCloseParen)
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
	c.expect(tokCloseParen)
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
		return float64(c.advance().i)
	case tokFloat:
		return c.advance().f
	default:
		c.fail("syntax error: unexpected %s, expecting a number", c.kind())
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
		}
	}
	c.expect(tokCloseParen)
	return newMetricsCompare(filter, topN, start, end)
}

func (c *cursor) expectInteger() int {
	return c.expect(tokInteger).i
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
		case c.kind() == tokPipe && isSecondStageKeyword(c.p.toks[c.pos+1].kind):
			c.advance() // PIPE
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
		v = float64(c.advance().i)
	case tokFloat:
		v = c.advance().f
	case tokDuration:
		v = float64(c.advance().d) / float64(time.Second)
	default:
		c.fail("syntax error: unexpected %s, expecting a metrics filter value", c.kind())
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
	c.expect(tokCloseParen)
	return &Hints{Hints: hints}
}

func (c *cursor) parseHint() *Hint {
	name := c.expect(tokIdentifier).str
	c.expect(tokEq)
	val, ok := c.tryParseStatic()
	if !ok {
		c.fail("syntax error: expected a static hint value")
	}
	return &Hint{Name: name, Value: val}
}
