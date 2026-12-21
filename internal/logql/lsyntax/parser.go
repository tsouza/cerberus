package lsyntax

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"
)

// maxInputSize bounds the accepted query length, mirroring the upstream
// LogQL parser's guard against pathological inputs.
const maxInputSize = 131072

// ParseExpr parses a LogQL expression and applies every post-parse
// validation rule.
func ParseExpr(input string) (Expr, error) {
	return parseChecked(input, &exprValidator{})
}

// ParseExprAllowingEmptyCompatibleMatchers parses a LogQL expression and
// runs the SAME validation walk [ParseExpr] runs, with exactly one rule
// short-circuited: [validateMatchers]'s "at least one non-empty matcher"
// rejection.
//
// This is the entry point cerberus's permissive gateway contract
// (logql.ParseExprPermissive) needs. Retrying through
// [ParseExprWithoutValidation] instead dropped the whole walk, so ONE
// intentionally-relaxed rule silently relaxed every other parse-time
// rejection with it: the `err` stashed on BinOpExpr / LiteralExpr /
// VectorExpr / VectorAggregationExpr / LabelReplaceExpr, the
// sort/sort_desc grouping rule, and every rejection reachable only
// through Selector() ("grouping not allowed for %s", "invalid
// aggregation %s with unwrap", ...). Those fields are unexported and the
// lowering never calls Selector(), so nothing downstream re-raised them
// — the query was simply accepted (cerberus issue #3183).
func ParseExprAllowingEmptyCompatibleMatchers(input string) (Expr, error) {
	return parseChecked(input, &exprValidator{allowEmptyCompatibleMatchers: true})
}

// ParseExprWithoutValidation parses a LogQL expression without running
// ANY of the post-parse validation walk. Parse-time errors stashed on
// AST nodes (e.g. a bad label_replace regex) are populated but NOT
// raised: they live in unexported fields, so a caller that skips the
// walk accepts every shape the walk would have rejected.
//
// Callers wanting only the empty-compatible-matcher rule relaxed want
// [ParseExprAllowingEmptyCompatibleMatchers] instead.
func ParseExprWithoutValidation(input string) (Expr, error) {
	return parseChecked(input, nil)
}

// parseChecked builds the syntax tree for input and, when rules is not
// nil, walks it with those validation rules. A rejection from either step
// returns no tree.
func parseChecked(input string, rules *exprValidator) (Expr, error) {
	tree, err := buildTree(input)
	if err == nil && rules != nil {
		err = rules.expr(tree)
	}
	if err != nil {
		return nil, err
	}
	return tree, nil
}

// buildTree lexes and parses input. The recursive-descent parser reports a
// syntax error by panicking with it, so the panic is turned back into the
// returned error here, at the one place every entry point passes through.
func buildTree(input string) (tree Expr, err error) {
	if len(input) >= maxInputSize {
		return nil, NewParseError(fmt.Sprintf("input size too long (%d > %d)", len(input), maxInputSize), 0, 0)
	}
	p := &parser{toks: lex(input)}
	defer func() {
		if r := recover(); r != nil {
			tree, err = nil, p.failure(r)
		}
	}()
	tree, _ = p.parseExpr(0)
	for !p.at(tkEOF) {
		p.unexpected()
	}
	if p.first != nil {
		return nil, *p.first
	}
	return tree, nil
}

// asParseError converts a value the parser panicked with into the error a
// parse entry point returns.
func asParseError(r any) error {
	switch v := r.(type) {
	case ParseError:
		return v
	case error:
		return NewParseError(v.Error(), 0, 0)
	default:
		return NewParseError(fmt.Sprint(v), 0, 0)
	}
}

// ------------------------------------------------------------------
// validation
// ------------------------------------------------------------------

// errEmptyCompatibleMatcherRejected is returned when a selector has no
// matcher that constrains a non-empty value. The error text is
// deliberately matched to upstream Loki for wire compatibility: it is
// returned verbatim to clients, and cerberus's permissive parse path
// (logql.ParseExprPermissive) keys its retry on the "empty-compatible"
// substring, so the wording must not drift.
const errEmptyCompatibleMatcherRejected = "queries require at least one regexp or equality matcher that does not have an empty-compatible value. For instance, app=~\".*\" does not meet this requirement, but app=~\".+\" will"

// exprValidator runs the post-parse validation walk. It carries exactly
// one knob so that the strict and permissive entry points cannot drift:
// both run the same code, and the difference between them is visible as
// a single field rather than as two parallel walks.
type exprValidator struct {
	// allowEmptyCompatibleMatchers short-circuits [validateMatchers]
	// alone. Every other rule in the walk still applies. See
	// [ParseExprAllowingEmptyCompatibleMatchers] for why this is a
	// field on the shared walk and not a second walk.
	allowEmptyCompatibleMatchers bool
}

func (v exprValidator) expr(expr Expr) error {
	switch e := expr.(type) {
	case SampleExpr:
		return v.sampleExpr(e)
	case LogSelectorExpr:
		return v.logSelectorExpr(e)
	default:
		return NewParseError(fmt.Sprintf("unexpected expression type: %T", e), 0, 0)
	}
}

// sampleExpr validates a sample expression. A node that combines sample
// operands reports, in order, the error stashed at its construction, the
// failure of its own rule, and the first failing operand. A scalar reports
// its stashed error. Any other node is validated through the log selector
// it reads.
func (v exprValidator) sampleExpr(expr SampleExpr) error {
	switch e := expr.(type) {
	case *LiteralExpr:
		return e.err
	case *VectorExpr:
		return e.err
	case *BinOpExpr:
		return v.firstFailure(e.err, nil, e.SampleExpr, e.RHS)
	case *VectorAggregationExpr:
		return v.firstFailure(e.err, sortGroupingError(e), e.Left)
	case *LabelReplaceExpr:
		return v.firstFailure(e.err, nil, e.Left)
	}
	sel, err := expr.Selector()
	if err != nil {
		return err
	}
	return v.logSelectorExpr(sel)
}

// firstFailure returns stashed, else own, else the first operand that
// fails validation. The operands are not visited when stashed is set: a
// node whose construction failed may leave them unset.
func (v exprValidator) firstFailure(stashed, own error, operands ...SampleExpr) error {
	if stashed != nil {
		return stashed
	}
	if own != nil {
		return own
	}
	for _, operand := range operands {
		if err := v.sampleExpr(operand); err != nil {
			return err
		}
	}
	return nil
}

// sortGroupingError is the sort / sort_desc grouping rule's verdict on e;
// any other aggregation passes it.
func sortGroupingError(e *VectorAggregationExpr) error {
	if e.Operation != OpTypeSort && e.Operation != OpTypeSortDesc {
		return nil
	}
	return validateSortGrouping(e.Grouping)
}

func (v exprValidator) logSelectorExpr(expr LogSelectorExpr) error {
	switch expr.(type) {
	case *VectorExpr:
		return nil
	default:
		if v.allowEmptyCompatibleMatchers {
			return nil
		}
		return validateMatchers(expr.Matchers())
	}
}

func validateSortGrouping(g *Grouping) error {
	if g != nil && len(g.Groups) > 0 {
		return NewParseError("sort and sort_desc doesn't allow grouping by ", 0, 0)
	}
	return nil
}

// validateMatchers rejects a selector whose matchers are all
// empty-compatible (would match every stream).
func validateMatchers(matchers []*labels.Matcher) error {
	for _, m := range matchers {
		if !matcherEmptyCompatible(m) {
			return nil
		}
	}
	return NewParseError(errEmptyCompatibleMatcherRejected, 0, 0)
}

// matcherEmptyCompatible reports whether a matcher also matches the empty
// string — i.e. it does not, on its own, constrain the stream set. This
// mirrors the upstream SplitFiltersAndMatchers heuristic: equality/regexp
// matchers that match "" are treated as line-filter candidates, not
// stream constraints.
func matcherEmptyCompatible(m *labels.Matcher) bool {
	switch m.Type {
	case labels.MatchEqual, labels.MatchRegexp:
		return m.Matches("")
	default:
		// `!=` / `!~` against a value: if it matches "" it doesn't
		// constrain a present label either.
		return m.Matches("")
	}
}

// ------------------------------------------------------------------
// parser core
// ------------------------------------------------------------------

// The parser accepts exactly the language of Loki's LogQL grammar and fails
// where Loki's generated parser does, with the same error.
//
// A syntax error stands at the first token no query starting with the
// tokens before it can continue with. Its message names that token and, as
// Loki's parser words it, the tokens the grammar could take in its place —
// listed only when there are at most maxExpectedTokens of them. Loki's
// parser lists the tokens its state can shift once every reduction the
// unexpected token does not prevent has been made, so a site that follows a
// complete construct (a metric expression, a log range, a stage) lists what
// the enclosing production takes next, not what could have continued the
// construct.
//
// Loki's grammar recovers from a syntax error in three places: within a
// selector after its first matcher, within label_format's list after a
// comma, and after a log range (see recoverable). The first error stays
// the one reported, but the parse goes on, and a construct that fails as it
// is built further on — an invalid regular expression — replaces it, as the
// panic that construct raises does in Loki. Recovering, Loki's parser
// discards tokens it cannot take until one fits, and retries each where it
// stands; every site that raises a syntax error here retries in place the
// same way.

type parser struct {
	toks []token
	pos  int
	// first is the first error the parse raised, which the parse reports
	// unless a construct fails to build after it.
	first *ParseError
	// errflag counts down the tokens to take after a recovery before a
	// syntax error is reported anew, as goyacc's Errflag does. At
	// errRecovering no token was taken yet, and a token that does not fit
	// is discarded.
	errflag int
}

// errRecovering is errflag right after a recovery.
const errRecovering = 3

// syntaxError is raised for a syntax error, once the first error is
// recorded: a recoverable production may resume the parse after it.
type syntaxError struct{}

// parseAbort is raised where Loki's parser gives up: the first error
// recorded is the answer.
type parseAbort struct{}

// failure is the error a parse that raised r answers.
func (p *parser) failure(r any) error {
	switch r.(type) {
	case syntaxError, parseAbort:
		return *p.first
	}
	return asParseError(r)
}

func (p *parser) cur() token          { return p.toks[p.pos] }
func (p *parser) kind() tokenKind     { return p.toks[p.pos].kind }
func (p *parser) at(k tokenKind) bool { return p.kind() == k }

// peek returns the kind of the token after the current one. The stream ends
// with tkEOF or tkError, which no production consumes, so the current token
// is never the last when peek is called.
func (p *parser) peek() tokenKind { return p.toks[p.pos+1].kind }

// advance takes the current token and returns it.
func (p *parser) advance() token {
	t := p.toks[p.pos]
	p.pos++
	if p.errflag > 0 {
		p.errflag--
	}
	return t
}

// accept takes the current token when it is k.
func (p *parser) accept(k tokenKind) bool {
	if p.at(k) {
		p.advance()
		return true
	}
	return false
}

// expect takes the current token when it is k, and otherwise raises the
// syntax error listing k and others, the tokens that may stand in its place.
func (p *parser) expect(k tokenKind, others ...tokenKind) token {
	for !p.at(k) {
		p.unexpected(append(others, k)...)
	}
	return p.advance()
}

// maxExpectedTokens is the most expected tokens a syntax error lists.
const maxExpectedTokens = 4

// unexpected raises the syntax error at the current token, listing the
// expected tokens in grammar order when there are at most maxExpectedTokens
// of them. A tkError there is the lexer's error, raised as Loki's lexer
// read the token. Recovering from an earlier error, the current token is
// discarded instead, and the caller retries with the next one.
func (p *parser) unexpected(expected ...tokenKind) {
	t := p.cur()
	if t.kind == tkError {
		p.record(NewParseError(t.str, t.line, t.col))
		panic(parseAbort{})
	}
	if p.errflag == errRecovering {
		if t.kind == tkEOF {
			panic(parseAbort{})
		}
		p.pos++
		return
	}
	var msg strings.Builder
	msg.WriteString("syntax error: unexpected " + t.kind.String())
	if len(expected) <= maxExpectedTokens {
		slices.Sort(expected)
		for i, k := range expected {
			if i == 0 {
				msg.WriteString(", expecting ")
			} else {
				msg.WriteString(" or ")
			}
			msg.WriteString(k.String())
		}
	}
	p.record(NewParseError(msg.String(), t.line, t.col))
	panic(syntaxError{})
}

// record keeps e when it is the parse's first error.
func (p *parser) record(e ParseError) {
	if p.first == nil {
		p.first = &e
	}
}

// recoverable runs body, the part of a production after which Loki's
// grammar shifts its `error` token, and reports whether body finished. When
// a syntax error interrupts it, the production ends there, as it does in
// Loki, and the parse resumes at the token in error.
func (p *parser) recoverable(body func()) (finished bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(syntaxError); !ok {
				panic(r)
			}
			p.errflag = errRecovering
			finished = false
		}
	}()
	body()
	return true
}

// ------------------------------------------------------------------
// expressions (Pratt for binary operators)
// ------------------------------------------------------------------

// exprClass is the grammar category an expression parsed as, which decides
// where it may stand: a metric operand position takes only a metric
// expression, and a parenthesised expression may not be a variants query.
type exprClass uint8

const (
	classLog exprClass = iota
	classMetric
	classVariants
)

func binOpInfo(k tokenKind) (op string, prec int, rightAssoc, ok bool) {
	switch k {
	case tkOr:
		return OpTypeOr, 1, false, true
	case tkAnd:
		return OpTypeAnd, 2, false, true
	case tkUnless:
		return OpTypeUnless, 2, false, true
	case tkCmpEq:
		return OpTypeCmpEQ, 3, false, true
	case tkNeq:
		return OpTypeNEQ, 3, false, true
	case tkLt:
		return OpTypeLT, 3, false, true
	case tkLte:
		return OpTypeLTE, 3, false, true
	case tkGt:
		return OpTypeGT, 3, false, true
	case tkGte:
		return OpTypeGTE, 3, false, true
	case tkAdd:
		return OpTypeAdd, 4, false, true
	case tkSub:
		return OpTypeSub, 4, false, true
	case tkMul:
		return OpTypeMul, 5, false, true
	case tkDiv:
		return OpTypeDiv, 5, false, true
	case tkMod:
		return OpTypeMod, 5, false, true
	case tkPow:
		return OpTypePow, 6, true, true
	}
	return "", 0, false, false
}

// parseExpr parses an expression whose binary operators bind at least as
// tightly as minPrec, and reports its class.
func (p *parser) parseExpr(minPrec int) (Expr, exprClass) {
	left, class := p.parseOperand()
	return p.continueExpr(left, class, minPrec)
}

// continueExpr extends left with the binary operations at the cursor that
// bind at least as tightly as minPrec.
func (p *parser) continueExpr(left Expr, class exprClass, minPrec int) (Expr, exprClass) {
	for {
		op, prec, rightAssoc, ok := binOpInfo(p.kind())
		if !ok || prec < minPrec {
			return left, class
		}
		p.advance() // operator
		opts := p.parseBinOpModifier()
		nextMin := prec + 1
		if rightAssoc {
			nextMin = prec
		}
		right, _ := p.parseExpr(nextMin)
		left, class = mustNewBinOpExpr(op, opts, left, right), classMetric
	}
}

// endExpr returns e once it is of a class admits takes and the current
// token is one of closers, which the caller takes. Anything else ends the
// expression where the token could only have continued it as a binary
// operation: the syntax error lists nothing, and Loki's parser, recovering,
// takes nothing but a binary operator there.
func (p *parser) endExpr(e Expr, class exprClass, admits func(exprClass) bool, closers ...tokenKind) (Expr, exprClass) {
	for !admits(class) || !slices.Contains(closers, p.kind()) {
		p.unexpected()
		for !isBinOp(p.kind()) {
			p.unexpected()
		}
		e, class = p.continueExpr(e, class, 0)
	}
	return e, class
}

// isBinOp reports whether k is a binary operator.
func isBinOp(k tokenKind) bool {
	_, _, _, ok := binOpInfo(k)
	return ok
}

func metricOnly(c exprClass) bool  { return c == classMetric }
func notVariants(c exprClass) bool { return c != classVariants }

// parseMetricExpr parses a metric expression that one of closers ends.
func (p *parser) parseMetricExpr(closers ...tokenKind) SampleExpr {
	e, class := p.parseExpr(0)
	e, _ = p.endExpr(e, class, metricOnly, closers...)
	return e.(SampleExpr)
}

// parseBinOpModifier parses the optional `[bool] [on(...)|ignoring(...)
// [group_left[(...)]|group_right[(...)]]]` modifier after a binary operator.
func (p *parser) parseBinOpModifier() *BinOpOptions {
	opts := &BinOpOptions{VectorMatching: &VectorMatching{Card: CardOneToOne}}
	opts.ReturnBool = p.accept(tkBool)
	if !p.at(tkOn) && !p.at(tkIgnoring) {
		return opts
	}
	vm := opts.VectorMatching
	vm.On = p.advance().kind == tkOn
	p.expect(tkOpenParen)
	vm.MatchingLabels = p.parseLabelList()
	switch {
	case p.accept(tkGroupLeft):
		vm.Card = CardManyToOne
	case p.accept(tkGroupRight):
		vm.Card = CardOneToMany
	default:
		return opts
	}
	if p.accept(tkOpenParen) {
		vm.Include = p.parseLabelList()
	}
	return opts
}

// parseLabelList parses a possibly empty list of label names and its
// closing `)`; the `(` is taken.
func (p *parser) parseLabelList() []string {
	var out []string
	for !p.at(tkIdentifier) {
		if p.accept(tkCloseParen) {
			return out
		}
		p.unexpected(tkIdentifier, tkCloseParen)
	}
	out = append(out, p.advance().str)
	for !p.accept(tkCloseParen) {
		if !p.accept(tkComma) {
			p.unexpected(tkComma, tkCloseParen)
			continue
		}
		out = append(out, p.expect(tkIdentifier).str)
	}
	return out
}

// parseOperand parses an expression without binary operators.
func (p *parser) parseOperand() (Expr, exprClass) {
	for {
		switch k := p.kind(); {
		case k == tkOpenBrace:
			return p.parseLogExpr(), classLog
		case k == tkOpenParen:
			p.advance()
			inner, class := p.parseExpr(0)
			inner, class = p.endExpr(inner, class, notVariants, tkCloseParen)
			p.advance()
			return inner, class
		case k == tkNumber:
			return mustNewLiteralExpr(p.advance().str, false), classMetric
		case k == tkAdd || k == tkSub:
			p.advance()
			return mustNewLiteralExpr(p.expect(tkNumber).str, k == tkSub), classMetric
		case isRangeOp(k):
			return p.parseRangeAggregation(), classMetric
		case isVectorOp(k):
			return p.parseVectorAggregation(), classMetric
		case k == tkLabelReplace:
			return p.parseLabelReplace(), classMetric
		case k == tkVector:
			return p.parseVectorExpr(), classMetric
		case k == tkVariants:
			return p.parseVariants(), classVariants
		}
		p.unexpected()
	}
}

// parseLogExpr parses a stream selector and its pipeline.
func (p *parser) parseLogExpr() LogSelectorExpr {
	sel := newMatcherExpr(p.parseSelector())
	if stages := p.parseStages(false); len(stages) > 0 {
		return newPipelineExpr(sel, stages)
	}
	return sel
}

// parseSelector parses `{ matchers }`; the current token is the `{`. A
// syntax error after the first matcher ends the selector with the matchers
// before it.
func (p *parser) parseSelector() []*labels.Matcher {
	p.advance()
	for !p.at(tkIdentifier) {
		if p.accept(tkCloseBrace) {
			return nil
		}
		p.unexpected(tkIdentifier, tkCloseBrace)
	}
	matchers := []*labels.Matcher{p.parseMatcher()}
	p.recoverable(func() {
		for !p.accept(tkCloseBrace) {
			if !p.accept(tkComma) {
				p.unexpected(tkCloseBrace, tkComma)
				continue
			}
			for !p.at(tkIdentifier) {
				p.unexpected(tkIdentifier)
			}
			matchers = append(matchers, p.parseMatcher())
		}
	})
	return matchers
}

// parseMatcher parses `name op "value"`; the current token is the name.
func (p *parser) parseMatcher() *labels.Matcher {
	name := p.advance().str
	for {
		if mt, ok := matchType(p.kind()); ok {
			p.advance()
			return mustNewMatcher(mt, name, p.expect(tkString).str)
		}
		p.unexpected(tkEq, tkRe, tkNre, tkNeq)
	}
}

// matchType maps a matcher operator to its match type.
func matchType(k tokenKind) (labels.MatchType, bool) {
	switch k {
	case tkEq:
		return labels.MatchEqual, true
	case tkNeq:
		return labels.MatchNotEqual, true
	case tkRe:
		return labels.MatchRegexp, true
	case tkNre:
		return labels.MatchNotRegexp, true
	}
	return 0, false
}

// ------------------------------------------------------------------
// pipeline stages
// ------------------------------------------------------------------

// isLineFilterOp reports whether k starts a line filter.
func isLineFilterOp(k tokenKind) bool {
	switch k {
	case tkPipeExact, tkPipeMatch, tkPipePattern, tkNeq, tkNre, tkNpa:
		return true
	}
	return false
}

// parseStages parses the pipeline stages at the cursor. Inside a log range
// (inRange) it stops at `| unwrap`, which ends the pipeline there.
func (p *parser) parseStages(inRange bool) MultiStageExpr {
	var stages MultiStageExpr
	for {
		switch {
		case isLineFilterOp(p.kind()):
			stages = append(stages, p.parseLineFilters())
		case p.at(tkPipe) && (!inRange || p.peek() != tkUnwrap):
			p.advance()
			stages = append(stages, p.parsePipeStage())
		default:
			return stages
		}
	}
}

// parsePipeStage parses one `| ...` stage that is not a line filter; the
// `|` is taken.
func (p *parser) parsePipeStage() StageExpr {
	for {
		switch p.kind() {
		case tkLogfmt:
			p.advance()
			var flags []string
			for p.at(tkFunctionFlag) {
				flags = append(flags, p.advance().str)
			}
			if p.at(tkIdentifier) {
				return newLogfmtExpressionParser(p.parseExtractionList(), flags)
			}
			return newLogfmtParserExpr(flags)
		case tkJSON:
			p.advance()
			if p.at(tkIdentifier) {
				return newJSONExpressionParser(p.parseExtractionList())
			}
			return newLabelParserExpr(OpParserTypeJSON, "")
		case tkRegexp:
			p.advance()
			return newLabelParserExpr(OpParserTypeRegexp, p.expect(tkString).str)
		case tkUnpack:
			p.advance()
			return newLabelParserExpr(OpParserTypeUnpack, "")
		case tkPattern:
			p.advance()
			return newLabelParserExpr(OpParserTypePattern, p.expect(tkString).str)
		case tkLineFmt:
			p.advance()
			return newLineFmtExpr(p.expect(tkString).str)
		case tkLabelFmt:
			p.advance()
			return newLabelFmtExpr(p.parseLabelsFormat())
		case tkDecolorize:
			p.advance()
			return newDecolorizeExpr()
		case tkDrop:
			p.advance()
			return newDropLabelsExpr(p.parseNamedMatchers())
		case tkKeep:
			p.advance()
			return newKeepLabelsExpr(p.parseNamedMatchers())
		case tkIdentifier, tkOpenParen:
			return newLabelFilterExpr(p.parseLabelFilter())
		}
		p.unexpected()
	}
}

// parseExtractionList parses `name[="expression"], ...`; the current token
// is the first name.
func (p *parser) parseExtractionList() []LabelExtractionExpr {
	var exprs []LabelExtractionExpr
	for {
		id := p.advance().str
		expr := id
		if p.accept(tkEq) {
			expr = p.expect(tkString).str
		}
		exprs = append(exprs, NewLabelExtractionExpr(id, expr))
		if !p.accept(tkComma) {
			return exprs
		}
		for !p.at(tkIdentifier) {
			p.unexpected(tkIdentifier)
		}
	}
}

// parseLabelsFormat parses label_format's `dst=src` / `dst="template"`
// list. A syntax error after a comma ends the list with the formats before
// the comma.
func (p *parser) parseLabelsFormat() []LabelFmt {
	fmts := []LabelFmt{p.parseLabelFormat()}
	for p.accept(tkComma) {
		p.recoverable(func() { fmts = append(fmts, p.parseLabelFormat()) })
	}
	return fmts
}

// parseLabelFormat parses one `dst=src` / `dst="template"`.
func (p *parser) parseLabelFormat() LabelFmt {
	dst := p.expect(tkIdentifier).str
	p.expect(tkEq)
	for {
		switch p.kind() {
		case tkIdentifier:
			return NewRenameLabelFmt(dst, p.advance().str)
		case tkString:
			return NewTemplateLabelFmt(dst, p.advance().str)
		}
		p.unexpected(tkIdentifier, tkString)
	}
}

// parseNamedMatchers parses drop's and keep's `name[ op "value"], ...` list.
func (p *parser) parseNamedMatchers() []NamedLabelMatcher {
	var out []NamedLabelMatcher
	for {
		name := p.expect(tkIdentifier).str
		if mt, ok := matchType(p.kind()); ok {
			p.advance()
			m := mustNewMatcher(mt, name, p.expect(tkString).str)
			out = append(out, NewNamedLabelMatcher(m, ""))
		} else {
			out = append(out, NewNamedLabelMatcher(nil, name))
		}
		if !p.accept(tkComma) {
			return out
		}
	}
}

// ------------------------------------------------------------------
// line filters
// ------------------------------------------------------------------

func lineMatchType(k tokenKind) LineMatchType {
	switch k {
	case tkNeq:
		return LineMatchNotEqual
	case tkPipeMatch:
		return LineMatchRegexp
	case tkNre:
		return LineMatchNotRegexp
	case tkPipePattern:
		return LineMatchPattern
	case tkNpa:
		return LineMatchNotPattern
	}
	return LineMatchEqual
}

// parseLineFilters parses a run of line-filter clauses into one stage.
// The caller has checked isLineFilterOp.
func (p *parser) parseLineFilters() *LineFilterExpr {
	last := p.parseLineFilterClause().attach(nil)
	for isLineFilterOp(p.kind()) {
		last = p.parseLineFilterClause().attach(last)
	}
	return last
}

// parseLineFilterClause parses `<op> operand (or operand)*`.
func (p *parser) parseLineFilterClause() lineFilterClause {
	clause := lineFilterClause{ty: lineMatchType(p.advance().kind)}
	for {
		clause.operands = append(clause.operands, p.parseLineFilterOperand(clause.ty))
		if !p.accept(tkOr) {
			return clause
		}
	}
}

// parseLineFilterOperand parses a quoted string or an `ip("...")` call.
func (p *parser) parseLineFilterOperand(ty LineMatchType) LineFilter {
	for {
		switch p.kind() {
		case tkString:
			return LineFilter{Ty: ty, Match: p.advance().str}
		case tkIP:
			return LineFilter{Ty: ty, Op: OpFilterIP, Match: p.parseIPArgument()}
		}
		p.unexpected(tkString, tkIP)
	}
}

// parseIPArgument parses `ip("...")`'s parentheses and string; the current
// token is the `ip`.
func (p *parser) parseIPArgument() string {
	p.advance()
	p.expect(tkOpenParen)
	s := p.expect(tkString).str
	p.expect(tkCloseParen)
	return s
}

// ------------------------------------------------------------------
// label filters
// ------------------------------------------------------------------

// Label-filter operator binding powers.
//
// Upstream's grammar (pkg/logql/syntax/syntax.y) declares precedence for
// `or` and `and` — `%left OR` below `%left AND UNLESS` — but declares
// NONE for the two conjunction spellings `labelFilter COMMA labelFilter`
// and `labelFilter labelFilter` (juxtaposition). goyacc cannot compare a
// rule with no precedence against the lookahead, so it resolves every
// such conflict by its default: SHIFT.
//
// That default is not expressible as one precedence number, because it
// fires in BOTH directions — the parser shifts a comma arriving after an
// `or`, and shifts an `or` arriving after a comma. What it IS expressible
// as is an asymmetric pair of binding powers: comma and juxtaposition
// bind tighter than anything on their LEFT (so a pending `a or …`
// reduction is always deferred) and looser than anything on their RIGHT
// (so the right operand swallows the rest of the filter). Hence
// [labelFilterLbp] / [labelFilterRbp] rather than a single precedence.
//
// The two spellings therefore come out RIGHT-associative and, from the
// left, LOOSEST — the opposite of the tighter-than-`or`,
// left-associative reading cerberus used to give them. The user-visible
// difference: `| a="1", b="2" or c="3"` is `And(a, Or(b, c))` upstream
// and was `Or(And(a, b), c)` here, which selects a different row set
// (cerberus issue #3183). Upstream pins the shape in
// pkg/logql/syntax/parser_test.go's
// `| foo="bar" buzz!="blip", blop=~"boop" or fuzz==5` case:
// `And(foo, And(buzz, Or(blop, fuzz)))`.
const (
	// labelFilterOrLbp / labelFilterOrRbp: `%left OR`. Left
	// associativity is rbp = lbp + 1.
	labelFilterOrLbp = 1
	labelFilterOrRbp = 2

	// labelFilterAndLbp / labelFilterAndRbp: `%left AND`, one level
	// above OR.
	labelFilterAndLbp = 3
	labelFilterAndRbp = 4

	// labelFilterConjLbp / labelFilterConjRbp: `,` and juxtaposition.
	// The lbp is above every declared operator so the conflict always
	// resolves as a shift; the rbp is below every one of them so the
	// right operand extends maximally.
	labelFilterConjLbp = 5
	labelFilterConjRbp = 0
)

func (p *parser) parseLabelFilter() LabelFilterer {
	return p.parseLabelFilterAt(0)
}

// parseLabelFilterAt is the precedence-climbing loop. minBp is the
// binding power an operator must reach to be consumed here rather than
// returned to the caller.
func (p *parser) parseLabelFilterAt(minBp int) LabelFilterer {
	return p.continueLabelFilter(p.parseLabelFilterAtom(), minBp)
}

// continueLabelFilter extends left with the label-filter operations at the
// cursor whose operator binds at least as tightly as minBp.
func (p *parser) continueLabelFilter(left LabelFilterer, minBp int) LabelFilterer {
	for {
		lbp, rbp, isOr, ok := p.labelFilterOp()
		if !ok || lbp < minBp {
			return left
		}
		// `,`, `and` and `or` are spelled tokens and are consumed;
		// juxtaposition is not a token at all, so there is nothing to
		// advance past — the next atom starts immediately.
		if p.at(tkOr) || p.at(tkAnd) || p.at(tkComma) {
			p.advance()
		}
		right := p.parseLabelFilterAt(rbp)
		if isOr {
			left = NewOrLabelFilter(left, right)
		} else {
			left = NewAndLabelFilter(left, right)
		}
	}
}

// labelFilterOp classifies the token at the cursor as a label-filter
// infix operator and reports its binding powers. The final bool reports
// whether the filter continues at all.
func (p *parser) labelFilterOp() (lbp, rbp int, isOr, ok bool) {
	switch {
	case p.at(tkOr):
		return labelFilterOrLbp, labelFilterOrRbp, true, true
	case p.at(tkAnd):
		return labelFilterAndLbp, labelFilterAndRbp, false, true
	case p.at(tkComma):
		return labelFilterConjLbp, labelFilterConjRbp, false, true
	case p.at(tkIdentifier) || p.at(tkOpenParen):
		// Juxtaposition: two filters side by side are an implicit `and`,
		// with the same binding powers as the comma spelling.
		return labelFilterConjLbp, labelFilterConjRbp, false, true
	default:
		return 0, 0, false, false
	}
}

// parseLabelFilterAtom parses one comparison or a parenthesised filter.
func (p *parser) parseLabelFilterAtom() LabelFilterer {
	for !p.at(tkIdentifier) {
		if p.accept(tkOpenParen) {
			f := p.parseLabelFilter()
			for !p.at(tkCloseParen) {
				p.unexpected()
				f = p.continueLabelFilter(f, 0)
			}
			p.advance()
			return f
		}
		p.unexpected(tkIdentifier, tkOpenParen)
	}
	id := p.advance().str
	for {
		switch op := p.kind(); op {
		case tkEq, tkNeq:
			p.advance()
			return p.parseFilterValue(op, id, true)
		case tkRe, tkNre:
			p.advance()
			mt, _ := matchType(op)
			return NewStringLabelFilter(mustNewMatcher(mt, id, p.expect(tkString).str))
		case tkGt, tkGte, tkLt, tkLte, tkCmpEq:
			p.advance()
			return p.parseFilterValue(op, id, false)
		}
		p.unexpected()
	}
}

// parseFilterValue parses what the comparison op compares the label id
// with: a duration, a byte size or a number, and, where op is `=` or `!=`
// (equality), a string or an `ip("...")`.
func (p *parser) parseFilterValue(op tokenKind, id string, equality bool) LabelFilterer {
	ty := labelFilterType(op)
	for {
		switch k := p.kind(); {
		case equality && k == tkString:
			mt, _ := matchType(op)
			return NewStringLabelFilter(mustNewMatcher(mt, id, p.advance().str))
		case equality && k == tkIP:
			return NewIPLabelFilter(p.parseIPArgument(), id, ty)
		case k == tkDuration:
			return NewDurationLabelFilter(ty, id, p.advance().dur)
		case k == tkBytes:
			return NewBytesLabelFilter(ty, id, p.advance().bytes)
		case k == tkNumber || k == tkAdd || k == tkSub:
			return NewNumericLabelFilter(ty, id, p.parseSignedFloat())
		}
		p.unexpected()
	}
}

// parseSignedFloat parses `[+|-]NUMBER` as a label filter compares with it.
func (p *parser) parseSignedFloat() float64 {
	invert := false
	if !p.at(tkNumber) {
		invert = p.advance().kind == tkSub
	}
	// Loki's numberFilter productions read LiteralExpr.Val and drop the
	// err strconv.ParseFloat may have set (syntax.y). Hex/octal/binary
	// integers like `0x10` / `0o10` therefore compare against 0 rather
	// than rejecting the query — parity means answering the same way.
	return mustNewLiteralExpr(p.expect(tkNumber).str, invert).Val
}

func labelFilterType(k tokenKind) LabelFilterType {
	switch k {
	case tkGt:
		return LabelFilterGreaterThan
	case tkGte:
		return LabelFilterGreaterThanOrEqual
	case tkLt:
		return LabelFilterLesserThan
	case tkLte:
		return LabelFilterLesserThanOrEqual
	case tkNeq:
		return LabelFilterNotEqual
	}
	return LabelFilterEqual
}

// ------------------------------------------------------------------
// metric forms
// ------------------------------------------------------------------

// isRangeOp reports whether k names a range aggregation.
func isRangeOp(k tokenKind) bool {
	switch k {
	case tkCountOverTime, tkRate, tkRateCounter, tkBytesOverTime, tkBytesRate,
		tkAvgOverTime, tkSumOverTime, tkMinOverTime, tkMaxOverTime, tkStdvarOverTime,
		tkStddevOverTime, tkQuantileOverTime, tkFirstOverTime, tkLastOverTime, tkAbsentOverTime:
		return true
	}
	return false
}

// isVectorOp reports whether k names a vector aggregation.
func isVectorOp(k tokenKind) bool {
	switch k {
	case tkSum, tkAvg, tkCount, tkMax, tkMin, tkStddev, tkStdvar, tkBottomK, tkTopK,
		tkSort, tkSortDesc, tkApproxTopK:
		return true
	}
	return false
}

// isConvOp reports whether k names an unwrap conversion.
func isConvOp(k tokenKind) bool {
	return k == tkBytesConv || k == tkDurationConv || k == tkDurationSecondsConv
}

func (p *parser) parseRangeAggregation() Expr {
	op := p.advance().str
	p.expect(tkOpenParen)
	var param *string
	var lr *LogRangeExpr
	for lr == nil {
		switch p.kind() {
		case tkNumber:
			n := p.advance().str
			param = &n
			p.expect(tkComma)
			lr = p.parseLogRange(tkOpenBrace, tkOpenParen)
		case tkOpenBrace, tkOpenParen:
			lr = p.parseLogRange()
		default:
			p.unexpected(tkNumber, tkOpenBrace, tkOpenParen)
		}
	}
	var grouping *Grouping
	p.closeLogRange(func() {
		grouping = nil
		if p.isGroupingStart() {
			grouping = p.parseGrouping()
		}
	})
	return newRangeAggregationExpr(lr, op, grouping, param)
}

func (p *parser) parseVectorAggregation() Expr {
	op := p.advance().str
	var grouping *Grouping
	for !p.accept(tkOpenParen) {
		if p.isGroupingStart() {
			grouping = p.parseGrouping()
			p.expect(tkOpenParen)
			break
		}
		p.unexpected(tkOpenParen, tkBy, tkWithout)
	}
	var param *string
	if p.at(tkNumber) && p.peek() == tkComma {
		n := p.advance().str
		p.advance() // comma
		param = &n
	}
	inner := p.parseMetricExpr(tkCloseParen)
	p.advance()
	if grouping == nil && p.isGroupingStart() {
		grouping = p.parseGrouping()
	}
	return mustNewVectorAggregationExpr(inner, op, grouping, param)
}

func (p *parser) parseLabelReplace() Expr {
	p.advance() // label_replace
	p.expect(tkOpenParen)
	inner := p.parseMetricExpr(tkComma)
	p.advance()
	dst := p.expect(tkString).str
	p.expect(tkComma)
	repl := p.expect(tkString).str
	p.expect(tkComma)
	src := p.expect(tkString).str
	p.expect(tkComma)
	regex := p.expect(tkString).str
	p.expect(tkCloseParen)
	return mustNewLabelReplaceExpr(inner, dst, repl, src, regex)
}

func (p *parser) parseVectorExpr() Expr {
	p.advance() // vector
	p.expect(tkOpenParen)
	n := p.expect(tkNumber).str
	p.expect(tkCloseParen)
	return NewVectorExpr(n)
}

func (p *parser) parseVariants() Expr {
	p.advance() // variants
	p.expect(tkOpenParen)
	var variants []SampleExpr
	for {
		variants = append(variants, p.parseMetricExpr(tkComma, tkCloseParen))
		if p.advance().kind == tkCloseParen {
			break
		}
	}
	p.expect(tkOf)
	p.expect(tkOpenParen)
	lr := p.parseLogRange(tkOpenBrace, tkOpenParen)
	p.closeLogRange()
	return newVariantsExpr(variants, lr)
}

func (p *parser) isGroupingStart() bool { return p.at(tkBy) || p.at(tkWithout) }

func (p *parser) parseGrouping() *Grouping {
	without := p.advance().kind == tkWithout
	p.expect(tkOpenParen)
	return &Grouping{Groups: p.parseLabelList(), Without: without}
}

// ------------------------------------------------------------------
// log range
// ------------------------------------------------------------------

// logRangeParts are the parts of a log range; any but the selector and the
// range may be absent.
type logRangeParts struct {
	sel      *MatchersExpr
	stages   MultiStageExpr
	unwrap   *UnwrapExpr
	interval time.Duration
	offset   *OffsetExpr
}

func (r logRangeParts) build() *LogRangeExpr {
	var left LogSelectorExpr = r.sel
	if len(r.stages) > 0 {
		left = newPipelineExpr(r.sel, r.stages)
	}
	return newLogRange(left, r.interval, r.unwrap, r.offset)
}

// parseLogRange parses a log range: `selector ... [range] ...`,
// `( selector ... ) [range] ...` or `( logRange )`. start lists the tokens
// that may begin one where the caller stands.
func (p *parser) parseLogRange(start ...tokenKind) *LogRangeExpr {
	for {
		switch p.kind() {
		case tkOpenBrace:
			return p.parseSelectorRange().build()
		case tkOpenParen:
			return p.parseParenRange()
		}
		p.unexpected(start...)
	}
}

// closeLogRange takes the `)` a log range is followed by, and runs rest,
// what remains of the production that encloses the log range. Loki's
// grammar recovers from a syntax error anywhere there: Loki's parser drops
// what it read after the log range, and discards tokens up to a `)` to
// take in place of the one it dropped.
func (p *parser) closeLogRange(rest ...func()) {
	for !p.recoverable(func() {
		p.expect(tkCloseParen)
		for _, f := range rest {
			f()
		}
	}) {
	}
}

// parseSelectorRange parses a log range that starts with its selector.
func (p *parser) parseSelectorRange() logRangeParts {
	r := logRangeParts{sel: newMatcherExpr(p.parseSelector())}
	r.stages = p.parseStages(true)
	r.unwrap = p.parseUnwrap()
	for !p.at(tkRange) {
		p.missingRange(&r)
	}
	p.parseRangeTail(&r)
	return r
}

// missingRange raises the syntax error where a log range's selector,
// pipeline and unwrap are not followed by what may follow them, and, when
// Loki's parser recovering takes the next token, takes what it continues.
func (p *parser) missingRange(r *logRangeParts, others ...tokenKind) {
	if r.unwrap != nil {
		p.unexpected(append(others, tkRange, tkPipe)...)
		p.parsePostFilters(r.unwrap)
		return
	}
	p.unexpected()
	r.stages = append(r.stages, p.parseStages(true)...)
	r.unwrap = p.parseUnwrap()
}

// parseRangeTail parses a log range from its range on: the range follows
// the selector, with an offset, a pipeline and an unwrap after it, or
// follows the selector's pipeline and unwrap, with an offset after it.
func (p *parser) parseRangeTail(r *logRangeParts) {
	bare := len(r.stages) == 0 && r.unwrap == nil
	r.interval = p.advance().dur
	r.offset = p.parseOffset()
	if bare {
		r.stages = p.parseStages(true)
		r.unwrap = p.parseUnwrap()
	}
}

// parseParenRange parses a log range that opens with `(`: a parenthesised
// log range, or a parenthesised selector with its pipeline and unwrap and
// the range after the parenthesis.
func (p *parser) parseParenRange() *LogRangeExpr {
	p.advance() // (
	for !p.at(tkOpenBrace) {
		if p.at(tkOpenParen) {
			inner := p.parseParenRange()
			p.closeLogRange()
			return inner
		}
		p.unexpected(tkOpenBrace, tkOpenParen)
	}
	r := logRangeParts{sel: newMatcherExpr(p.parseSelector())}
	r.stages = p.parseStages(true)
	r.unwrap = p.parseUnwrap()
	for {
		switch p.kind() {
		case tkRange:
			p.parseRangeTail(&r)
			p.closeLogRange()
			return r.build()
		case tkCloseParen:
			p.advance()
			bare := len(r.stages) == 0 && r.unwrap == nil
			r.interval = p.expect(tkRange).dur
			r.offset = p.parseOffset()
			if bare && p.at(tkPipe) {
				r.unwrap = p.parseUnwrapAfterPipe()
			}
			return r.build()
		}
		p.missingRange(&r, tkCloseParen)
	}
}

// parseOffset parses an optional `offset duration`.
func (p *parser) parseOffset() *OffsetExpr {
	if !p.accept(tkOffset) {
		return nil
	}
	return newOffsetExpr(p.expect(tkDuration).dur)
}

// parseUnwrap parses an optional `| unwrap ...` and its post-filters.
func (p *parser) parseUnwrap() *UnwrapExpr {
	if !p.at(tkPipe) || p.peek() != tkUnwrap {
		return nil
	}
	return p.parseUnwrapAfterPipe()
}

// parseUnwrapAfterPipe parses `| unwrap ...` and its post-filters; the
// current token is the `|`.
func (p *parser) parseUnwrapAfterPipe() *UnwrapExpr {
	p.advance() // |
	p.expect(tkUnwrap)
	for {
		switch k := p.kind(); {
		case k == tkIdentifier:
			return p.parsePostFilters(newUnwrapExpr(p.advance().str, ""))
		case isConvOp(k):
			op := p.advance().str
			p.expect(tkOpenParen)
			id := p.expect(tkIdentifier).str
			p.expect(tkCloseParen)
			return p.parsePostFilters(newUnwrapExpr(id, op))
		}
		p.unexpected(tkIdentifier, tkBytesConv, tkDurationConv, tkDurationSecondsConv)
	}
}

// parsePostFilters parses the `| labelFilter` post-filters after an unwrap.
func (p *parser) parsePostFilters(u *UnwrapExpr) *UnwrapExpr {
	for p.accept(tkPipe) {
		u.addPostFilter(p.parseLabelFilter())
	}
	return u
}
