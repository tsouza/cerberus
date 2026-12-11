package ast

import (
	"errors"
	"fmt"
)

// ParseError is returned when a query cannot be parsed.
type ParseError struct {
	msg  string
	line int
	col  int
}

func (e *ParseError) Error() string {
	if e.line == 0 && e.col == 0 {
		return fmt.Sprintf("parse error : %s", e.msg)
	}
	return fmt.Sprintf("parse error at line %d, col %d: %s", e.line, e.col, e.msg)
}

func newParseError(msg string, line, col int) *ParseError {
	return &ParseError{msg: msg, line: line, col: col}
}

// Parse parses a TraceQL query string into the native AST. It is the entry
// point the TraceQL head and the Tempo HTTP handlers call.
func Parse(s string) (expr *RootExpr, err error) {
	root, err := parseTree(s)
	if err != nil {
		return nil, err
	}
	return validateAndRewrite(root)
}

// ParseLenient parses autocomplete-shaped TraceQL as reference Tempo's
// ParseLenient (pkg/traceql/lenient_parser.go) does. A query that parses is
// returned as written, with none of Parse's rewrites and unvalidated
// (ParseNoOptimizations). Otherwise the query is cleaned and written back as
// text (lenientQuery): the comparison operator of each matcher with no value
// is removed, connectors and parentheses left with nothing to join are
// removed, and unclosed braces are closed. That text is parsed and
// rewritten as Parse rewrites it, unvalidated, and a spanset filter that is
// a bare attribute alone becomes `true` (removeBareAttributes). When the
// text does not parse either, the original error is returned, as it is,
// uncleaned, for a query past the nesting-depth bound (MaxNestingDepth).
//
// The caller validates the tree, as the reference's callers do
// (ExtractConditionGroups).
func ParseLenient(s string) (*RootExpr, error) {
	root, originalErr := parseTree(s)
	if originalErr == nil {
		return root, nil
	}
	if tooDeep(originalErr) {
		// A query past the nesting-depth bound is not cleaned: cleaning
		// reads the whole input into tokens, which the bound spares.
		return nil, originalErr
	}
	cleaned, ok := lenientQuery(s)
	if !ok {
		return nil, originalErr
	}
	root, err := parseTree(cleaned)
	if err != nil {
		return nil, originalErr
	}
	applyRewrites(root)
	removeBareAttributes(root.Pipeline)
	return root, nil
}

// tooDeep reports whether err is the nesting-depth bound's syntax error.
func tooDeep(err error) bool {
	pe := (*ParseError)(nil)
	return errors.As(err, &pe) && pe.msg == nestingDepthMessage()
}

// removeBareAttributes replaces each spanset filter whose whole expression
// is a bare attribute, the leftover of an incomplete matcher, with `true`,
// where the reference replaces it (removeBareAttributes): a filter that is
// an element of p, or an operand at any depth of a spanset operation that
// is, including the filters of the pipelines among those operands. A
// pipeline that is itself an element of p is left as it is.
func removeBareAttributes(p Pipeline) {
	for _, el := range p.Elements {
		switch e := el.(type) {
		case *SpansetFilter:
			removeBareAttribute(e)
		case SpansetOperation:
			removeBareAttributesIn(e.LHS)
			removeBareAttributesIn(e.RHS)
		}
	}
}

// removeBareAttributesIn replaces the bare-attribute filters of an operand
// of a spanset operation, at any depth.
func removeBareAttributesIn(e SpansetExpression) {
	switch e := e.(type) {
	case *SpansetFilter:
		removeBareAttribute(e)
	case SpansetOperation:
		removeBareAttributesIn(e.LHS)
		removeBareAttributesIn(e.RHS)
	case Pipeline:
		removeBareAttributes(e)
	}
}

// removeBareAttribute replaces f's expression with `true` when it is a bare
// attribute.
func removeBareAttribute(f *SpansetFilter) {
	if _, ok := f.Expression.(Attribute); ok {
		f.Expression = NewStaticBool(true)
	}
}

func validateAndRewrite(root *RootExpr) (*RootExpr, error) {
	// Static typing runs on the tree the grammar produced, BEFORE the
	// array-fold rewrites — the order the reference validates in, and the
	// reason both report the same sentence for the same query. The
	// reference's Parse applies no validation at all; its query path
	// validates through ParseNoOptimizations, which skips every AST
	// transformation (the OR-to-IN fold among them), so the message names
	// the comparison the client actually wrote rather than a folded form
	// of it.
	//
	// The order also means this validation never meets an array: a chain
	// can only fold into a mismatched array comparison if one of its
	// scalar comparisons was already mismatched, and that comparison is
	// rejected here, before any fold runs. (The lenient parse's tree is
	// validated rewritten, as the reference validates it, which is where
	// comparableWith's array rule applies.)
	if verr := root.validate(); verr != nil {
		return nil, verr
	}
	return applyRewrites(root), nil
}

// parseTree runs the grammar alone, producing the raw tree with none of
// Parse's static-validation pass or rewrites applied. Parse and
// ParseLenient validate its tree themselves. ParseIdentifier wraps a bare
// attribute reference in a synthetic `{ ... }` to reuse the grammar, and that
// wrapper is never a real span filter, so the reference's boolean-result rule
// (a genuine `{ duration }` query is rejected; `ParseIdentifier("duration")`
// must not be) does not apply to it.
//
// The parser reads the tokens only as far as it parses, and reports a
// lexical error when it reaches it. A query that goes too deep is refused
// at the token where it does, and the rest of it is never read. Otherwise
// the rest is read without being kept: the token source's nesting-depth
// error is the answer if it reports it anywhere before a lexical error, as
// it would be had the whole input been read first.
func parseTree(s string) (expr *RootExpr, err error) {
	src := newTokenSource(s)
	expr, err = parse(&parser{src: src, maxToks: len(s) + 1})
	if tooDeep(err) {
		return nil, err
	}
	if stop := src.drain(); stop != nil {
		return nil, stop
	}
	return expr, err
}

func parse(p *parser) (expr *RootExpr, err error) {
	c := &cursor{p: p}

	defer func() {
		if r := recover(); r != nil {
			pe, ok := r.(*parseErr)
			if !ok {
				panic(r)
			}
			expr, err = nil, newParseError(pe.msg, pe.line, pe.col)
		}
		if p.srcErr != nil {
			expr, err = nil, p.srcErr
		}
	}()

	root := c.parseRoot()
	return root, nil
}

// ParseIdentifier parses a single attribute/intrinsic reference (e.g.
// `.service.name`, `span.http.status_code`, `duration`) by wrapping it in a
// spanset filter and extracting the lone attribute. It rejects anything that
// is not a bare attribute reference.
func ParseIdentifier(s string) (Attribute, error) {
	attr, reason, err := loneAttribute(s)
	switch {
	case err != nil:
		return Attribute{}, fmt.Errorf("failed to parse identifier %s: %w", s, err)
	case reason != "":
		return Attribute{}, fmt.Errorf("failed to parse identifier %s: %s", s, reason)
	}
	return attr, nil
}

// loneAttribute reads s as the sole expression of a spanset filter. It
// returns the parse error when s does not parse, and otherwise the reason s
// is not a bare attribute reference, empty when it is one.
func loneAttribute(s string) (attr Attribute, reason string, err error) {
	root, err := parseTree("{" + s + "}")
	if err != nil {
		return Attribute{}, "", err
	}
	// A post-condition check on an internal contract, not a branch:
	// parseTree either fails or returns a non-nil RootExpr whose Pipeline
	// holds at least one element, because parseRoot builds through
	// newRootExpr* and asPipeline wraps a bare element in a one-element
	// Pipeline. Both operands are therefore always false together, which
	// makes an `&&` here indistinguishable. See parse_lenient_test.go's NOT
	// KILLABLE footer.
	if root == nil || len(root.Pipeline.Elements) == 0 {
		return Attribute{}, "no pipeline elements found", nil
	}
	first := root.Pipeline.Elements[0]
	filter, isFilter := first.(*SpansetFilter)
	if !isFilter {
		return Attribute{}, fmt.Sprintf("expected SpansetFilter but got %T", first), nil
	}
	if attr, isAttr := filter.Expression.(Attribute); isAttr {
		return attr, "", nil
	}
	return Attribute{}, fmt.Sprintf("expected Attribute but got %T", filter.Expression), nil
}
