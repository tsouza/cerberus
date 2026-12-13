package prom

import (
	"strings"

	promparser "github.com/prometheus/prometheus/promql/parser"
)

// prettyMaxLineLength is the pinned parser's maxCharactersPerLine
// (promql/parser/prettier.go): a node whose String() is longer is split
// over several lines.
const prettyMaxLineLength = 100

// prettyIndent is the pinned parser's indentString: one nesting level.
const prettyIndent = "  "

// prettyExpr renders expr exactly as the pinned parser's expr.Pretty(0)
// does — the body upstream web/api/v1's formatQuery answers — in time
// linear in its output.
//
// Pretty(0) itself is not: every node asks for its whole subtree's String()
// to decide whether it splits, and every level concatenates its children's
// renderings again, so a 6,001-byte `1+1+…+1` takes tens of seconds of CPU
// to answer. Here a node splits exactly when Pretty(0) splits it, decided
// bottom-up and once per node: a node splits when a child does, because
// every node's String() contains each child's String(), and otherwise when
// its own String() — built from children that are all at most one line —
// is longer than a line. The rendering is written once into one buffer.
// TestPrettyExpr_MatchesPrettyZero pins the bytes to Pretty(0)'s.
func prettyExpr(expr promparser.Expr) string {
	p := &prettyPrinter{split: map[promparser.Node]bool{}}
	p.node(expr, 0)
	return p.b.String()
}

// prettyPrinter is one prettyExpr rendering.
type prettyPrinter struct {
	b     strings.Builder
	split map[promparser.Node]bool
	// trimIndent drops the next indentation written before any text: the
	// pinned parser's UnaryExpr renders its operand at its own level and
	// strips the operand's leading whitespace, which is that indentation.
	trimIndent bool
}

// needsSplit is the pinned parser's needsSplit, len(n.String()) >
// maxCharactersPerLine, memoised per node and short-circuited by a child
// that splits.
func (p *prettyPrinter) needsSplit(n promparser.Node) bool {
	if n == nil {
		return false
	}
	if v, ok := p.split[n]; ok {
		return v
	}
	v := false
	for c := range promparser.ChildrenIter(n) {
		if p.needsSplit(c) {
			v = true
			break
		}
	}
	if !v {
		v = len(n.String()) > prettyMaxLineLength
	}
	p.split[n] = v
	return v
}

func (p *prettyPrinter) indent(level int) {
	if p.trimIndent {
		p.trimIndent = false
		return
	}
	for range level {
		p.b.WriteString(prettyIndent)
	}
}

func (p *prettyPrinter) text(s string) {
	p.trimIndent = false
	p.b.WriteString(s)
}

// node writes n.Pretty(level), one case per prettier.go method.
func (p *prettyPrinter) node(n promparser.Node, level int) {
	switch e := n.(type) {
	case *promparser.AggregateExpr:
		p.indent(level)
		if !p.needsSplit(e) {
			p.text(e.String())
			return
		}
		p.text(e.ShortString() + "(\n")
		if e.Op.IsAggregatorWithParam() {
			p.node(e.Param, level+1)
			p.text(",\n")
		}
		p.node(e.Expr, level+1)
		p.text("\n")
		p.indent(level)
		p.text(")")
	case *promparser.BinaryExpr:
		// A split binary expression writes no indentation of its own: its
		// left operand's opens the rendering.
		if !p.needsSplit(e) {
			p.indent(level)
			p.text(e.String())
			return
		}
		p.node(e.LHS, level+1)
		p.text("\n")
		p.indent(level)
		p.text(e.ShortString() + "\n")
		p.node(e.RHS, level+1)
	case *promparser.Call:
		p.indent(level)
		if !p.needsSplit(e) {
			p.text(e.String())
			return
		}
		p.text(e.Func.Name + "(\n")
		for i, arg := range e.Args {
			if i > 0 {
				p.text(",\n")
			}
			p.node(arg, level+1)
		}
		p.text("\n")
		p.indent(level)
		p.text(")")
	case *promparser.ParenExpr:
		p.indent(level)
		if !p.needsSplit(e) {
			p.text(e.String())
			return
		}
		p.text("(\n")
		p.node(e.Expr, level+1)
		p.text("\n")
		p.indent(level)
		p.text(")")
	case *promparser.StepInvariantExpr:
		p.node(e.Expr, level)
	case *promparser.SubqueryExpr:
		// An unsplit subquery writes no indentation, as prettier.go's does.
		if !p.needsSplit(e) {
			p.text(e.String())
			return
		}
		p.node(e.Expr, level)
		p.text(e.ShortString())
	case *promparser.UnaryExpr:
		p.indent(level)
		p.text(e.Op.String())
		p.trimIndent = true
		p.node(e.Expr, level)
	case *promparser.MatrixSelector, *promparser.VectorSelector,
		*promparser.NumberLiteral, *promparser.StringLiteral:
		p.indent(level)
		p.text(e.String())
	default:
		// A node prettier.go renders without nesting (DurationExpr, whose
		// operands are durations) or one a parser upgrade adds: the parser's
		// own rendering.
		p.text(n.Pretty(level))
	}
}
