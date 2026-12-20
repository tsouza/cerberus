package logql

import (
	"fmt"
	"text/template"
	"text/template/parse"

	"github.com/tsouza/cerberus/internal/chplan"
)

// This file lowers the Go text/template a `| line_format` or a
// `| label_format` stage carries into ClickHouse expressions, so the stage
// runs in the emitted SQL for log and metric queries alike.
//
// The template is parsed by text/template itself, with a function map
// that names exactly the functions the reference engine's templates know
// (see [templateFunctionNames]), so a template the reference rejects at
// parse time is rejected here with the same message. The parse tree is
// then walked in the order text/template executes it: every node and
// function is translated to the ClickHouse expression that renders what
// the reference renders for it, under the reference's data model — a
// map[string]string of the row's labels read with `missingkey=zero`, so an
// absent label reads as the empty string.
//
// Execution can fail for a row: a function returns an error or panics, an
// argument has the wrong type, a comparison mixes types. The reference
// then stops executing, keeps the row and sets `__error__` to
// `TemplateFormatErr` and `__error_details__` to the execution error's
// text. The walk records every such failure as a [tplMark] — the
// condition under which execution reaches and raises it, and the error
// text — in execution order, so the row's error is the text of the first
// mark whose condition holds.
//
// A construct whose output ClickHouse cannot reproduce exactly is refused
// with a [TemplateError] rather than approximated.

// TemplateError reports a `| line_format` / `| label_format` template the
// lowering cannot run: one text/template rejects, or one using a
// construct the SQL translation does not reproduce. Its text follows the
// reference engine's wording for a template it cannot build — `invalid
// line template: <cause>` or `invalid template for label '<name>':
// <cause>` — and the Loki handler answers it as a bad request.
type TemplateError struct {
	msg string
}

func (e *TemplateError) Error() string { return e.msg }

// templateKind names which stage owns a template, which decides both the
// template name text/template reports positions under and the envelope
// of a [TemplateError].
type templateKind struct {
	name  string // the text/template name: "line" or "label"
	label string // the label_format target; empty for line_format
}

func (k templateKind) wrap(cause string) error {
	if k.label == "" {
		return &TemplateError{msg: "invalid line template: " + cause}
	}
	return &TemplateError{msg: fmt.Sprintf("invalid template for label '%s': %s", k.label, cause)}
}

// Names of the two row functions every template can call.
const (
	templateLineFunc      = "__line__"
	templateTimestampFunc = "__timestamp__"
)

// templateFunctionNames is the function vocabulary of a reference
// template: the reference's own helpers, the sprig functions it allows,
// and the two row functions. Parsing against it makes an unknown function
// fail exactly as it fails in the reference (`function "x" not defined`).
var templateFunctionNames = []string{
	"ToLower", "ToUpper", "Replace", "Trim", "TrimLeft", "TrimRight",
	"TrimPrefix", "TrimSuffix", "TrimSpace",
	"regexReplaceAll", "regexReplaceAllLiteral", "count",
	"urldecode", "urlencode",
	"bytes", "duration", "duration_seconds",
	"unixEpochMillis", "unixEpochNanos", "toDateInZone", "unixToTime",
	"alignLeft", "alignRight",
	"b64enc", "b64dec", "lower", "upper", "title", "trunc", "substr",
	"contains", "hasPrefix", "hasSuffix", "indent", "nindent", "replace",
	"repeat", "trim", "trimAll", "trimSuffix", "trimPrefix",
	"int", "float64", "add", "sub", "mul", "div", "mod",
	"addf", "subf", "mulf", "divf", "max", "min", "maxf", "minf",
	"ceil", "floor", "round", "fromJson", "date", "toDate", "now",
	"unixEpoch", "default",
	templateLineFunc, templateTimestampFunc,
}

// templateParseFuncs is [templateFunctionNames] as a text/template
// FuncMap. Parsing only checks that a called name exists, so every entry
// is the same placeholder: no template is ever executed in Go.
var templateParseFuncs = func() template.FuncMap {
	fm := make(template.FuncMap, len(templateFunctionNames))
	for _, n := range templateFunctionNames {
		fm[n] = func(...any) any { return nil }
	}
	return fm
}()

// tplType is the static Go type of a template value. The reference's data
// is a map[string]string, so a value's type is fixed by how it was
// produced, never by a row: a label is a string, `count` an int, sprig's
// integer arithmetic an int64, a comparison a bool, `__timestamp__` a
// time.Time.
type tplType int

const (
	tplString tplType = iota
	tplBool
	tplInt
	tplInt64
	// tplUint8 is a byte `index` reads out of a string.
	tplUint8
	tplFloat
	tplTime
	// tplMonth / tplWeekday are time.Month and time.Weekday, which a
	// time's methods return: integers that print their names.
	tplMonth
	tplWeekday
	// tplNil is the untyped nil a `nil` argument passes to an
	// `interface{}` parameter.
	tplNil
)

// String is the type's Go spelling, as text/template's errors name it.
func (t tplType) String() string {
	switch t {
	case tplBool:
		return "bool"
	case tplInt:
		return "int"
	case tplInt64:
		return "int64"
	case tplUint8:
		return "uint8"
	case tplFloat:
		return "float64"
	case tplTime:
		return "time.Time"
	case tplNil:
		return "<nil>"
	case tplMonth:
		return "time.Month"
	case tplWeekday:
		return "time.Weekday"
	}
	return "string"
}

// isInteger reports whether a value of the type is a Go integer.
func (t tplType) isInteger() bool {
	return t == tplInt || t == tplInt64 || t == tplUint8 || t == tplMonth || t == tplWeekday
}

// tplMark is one execution error a template can raise: the condition
// under which execution reaches the failing step and fails there, and the
// error's text. A mark with no condition is self-conditional: its text is
// the empty string on the rows it does not fail. Marks are kept in
// execution order; the first whose condition holds is the row's error.
type tplMark struct {
	cond chplan.Expr
	msg  chplan.Expr
}

// tplConst is a value the template text fixes: a literal, or a function
// of literals the walk folds.
type tplConst struct {
	s string
	i int64
	f float64
	b bool
}

// tplVal is a template value: its static type, the ClickHouse expression
// computing it, and — when the template fixes it — the Go constant, which
// functions that need a literal argument (a regex, a layout) read. marks
// are the execution errors evaluating the value can raise; dead says
// evaluating it always fails, so nothing after it executes.
//
// A value's expression never raises a ClickHouse error, whatever the row:
// where the reference fails, the expression computes some value the
// row's error then discards.
type tplVal struct {
	typ   tplType
	expr  chplan.Expr
	k     *tplConst
	marks []tplMark
	dead  bool
	// plainZone says a time value's location is time.UTC or time.Local,
	// never a fixed zone a parse made.
	plainZone bool
}

// use returns a fresh copy of the value's expression: a value read twice
// must not alias one plan node into two positions.
func (v tplVal) use() chplan.Expr { return chplan.CloneExpr(v.expr) }

// bare is the value without the errors of its evaluation: what a variable
// it was bound to, or the dot a `with` set, reads.
func (v tplVal) bare() tplVal {
	v.marks, v.dead = nil, false
	return v
}

// templateRow is what a template reads from the row it renders: the
// labels (through field, which resolves one label name the way the
// stage's label set does), the current line and the entry timestamp.
type templateRow struct {
	field func(name string) chplan.Expr
	line  chplan.Expr
	ts    chplan.Expr
}

// templateCompiler walks one parsed template.
type templateCompiler struct {
	kind templateKind
	tree *parse.Tree
	row  templateRow
	// vars is the variable scope stack; vars[0] holds `$`.
	vars []map[string]tplVal
	// cur is the node text/template's execution state points at, which
	// positions an execution error that names no node of its own.
	cur parse.Node
	// lambdas counts the lambda parameters the lowering has named.
	lambdas int
}

// tplDot is what `.` refers to: the root label map (scalar == nil), or the
// value a `with` bound.
type tplDot struct {
	scalar *tplVal
}

// compileTemplate parses src as a reference template and returns the
// ClickHouse String expression rendering it for row, and the String
// expression of the execution error the template raises for the row —
// empty when it executes. failure is nil when no row can fail.
func compileTemplate(kind templateKind, src string, row templateRow) (value, failure chplan.Expr, err error) {
	t, err := template.New(kind.name).Option("missingkey=zero").Funcs(templateParseFuncs).Parse(src)
	if err != nil {
		return nil, nil, kind.wrap(err.Error())
	}
	if t.Tree == nil || t.Root == nil {
		return &chplan.LitString{V: ""}, nil, nil
	}
	c := &templateCompiler{kind: kind, tree: t.Tree, row: row, vars: []map[string]tplVal{{}}}
	out, err := c.list(t.Root, tplDot{})
	if err != nil {
		return nil, nil, err
	}
	return out.expr, c.marksFailure(out.marks), nil
}

// marksFailure is the row's error text: the first mark that holds, or
// the empty string. It is built from the last mark back, so each mark's
// expressions appear once.
func (c *templateCompiler) marksFailure(marks []tplMark) chplan.Expr {
	if len(marks) == 0 {
		return nil
	}
	var out chplan.Expr = &chplan.LitString{V: ""}
	for i := len(marks) - 1; i >= 0; i-- {
		m := marks[i]
		rest := out
		switch b, ok := m.cond.(*chplan.LitBool); {
		case m.cond == nil:
			// A self-conditional mark: its text is empty when it holds
			// no error.
			out = c.let(m.msg, func(msg chplan.Expr) chplan.Expr {
				return fnCall(chplan.FnIf, bin(chplan.OpNe, cl(msg), lit("")), cl(msg), rest)
			})
		case ok && b.V:
			out = m.msg
		default:
			out = fnCall(chplan.FnIf, m.cond, m.msg, rest)
		}
	}
	return out
}

// at moves the execution state to n, as text/template's state.at does.
func (c *templateCompiler) at(n parse.Node) { c.cur = n }

// unsupported reports a construct the translation refuses, positioned
// the way text/template positions its own errors.
func (c *templateCompiler) unsupported(n parse.Node, what string) error {
	loc, _ := c.tree.ErrorContext(n)
	return c.kind.wrap(fmt.Sprintf("template: %s: %s is not supported", loc, what))
}

// execPrefix is the text an execution error positioned at n starts with.
func (c *templateCompiler) execPrefix(n parse.Node) string {
	loc, ctx := c.tree.ErrorContext(n)
	return fmt.Sprintf("template: %s: executing %q at <%s>: ", loc, c.kind.name, ctx)
}

// failAt is a value whose evaluation always fails with msg, positioned
// at n.
func (c *templateCompiler) failAt(n parse.Node, msg string) tplVal {
	return tplVal{
		typ:   tplString,
		expr:  &chplan.LitString{V: ""},
		marks: []tplMark{{cond: &chplan.LitBool{V: true}, msg: &chplan.LitString{V: c.execPrefix(n) + msg}}},
		dead:  true,
	}
}

// fail is [templateCompiler.failAt] at the current node.
func (c *templateCompiler) fail(msg string) tplVal { return c.failAt(c.cur, msg) }

// gateMarks returns marks reached only when gate holds.
func gateMarks(marks []tplMark, gate chplan.Expr) []tplMark {
	out := make([]tplMark, len(marks))
	for i, m := range marks {
		cond := m.cond
		if cond == nil {
			// A self-conditional mark stays one: its text is emptied
			// where the gate does not hold.
			out[i] = tplMark{msg: fnCall(chplan.FnIf, chplan.CloneExpr(gate), m.msg, &chplan.LitString{V: ""})}
			continue
		}
		if b, ok := cond.(*chplan.LitBool); ok && b.V {
			cond = chplan.CloneExpr(gate)
		} else {
			cond = chplan.AllOf(chplan.CloneExpr(gate), cond)
		}
		out[i] = tplMark{cond: cond, msg: m.msg}
	}
	return out
}

func (c *templateCompiler) pushScope() { c.vars = append(c.vars, map[string]tplVal{}) }
func (c *templateCompiler) popScope()  { c.vars = c.vars[:len(c.vars)-1] }

func (c *templateCompiler) lookupVar(name string) (tplVal, bool) {
	for i := len(c.vars) - 1; i >= 0; i-- {
		if v, ok := c.vars[i][name]; ok {
			return v, true
		}
	}
	return tplVal{}, false
}

// list renders a node list as the concatenation of its nodes' output.
// Execution stops at a node that always fails.
func (c *templateCompiler) list(l *parse.ListNode, dot tplDot) (tplVal, error) {
	var parts []chplan.Expr
	var marks []tplMark
	if l != nil {
		c.at(l)
		for _, n := range l.Nodes {
			p, err := c.node(n, dot)
			if err != nil {
				return tplVal{}, err
			}
			marks = append(marks, p.marks...)
			if p.dead {
				return tplVal{typ: tplString, expr: &chplan.LitString{V: ""}, marks: marks, dead: true}, nil
			}
			if p.expr != nil {
				parts = append(parts, p.expr)
			}
		}
	}
	return tplVal{typ: tplString, expr: concatParts(parts), marks: marks}, nil
}

// concatParts joins rendered parts, folding adjacent literal text.
func concatParts(parts []chplan.Expr) chplan.Expr {
	var folded []chplan.Expr
	for _, p := range parts {
		if lit, ok := p.(*chplan.LitString); ok && len(folded) > 0 {
			if prev, ok := folded[len(folded)-1].(*chplan.LitString); ok {
				folded[len(folded)-1] = &chplan.LitString{V: prev.V + lit.V}
				continue
			}
		}
		folded = append(folded, p)
	}
	switch len(folded) {
	case 0:
		return &chplan.LitString{V: ""}
	case 1:
		return folded[0]
	}
	return &chplan.FuncCall{Fn: chplan.FnConcat, Args: folded}
}

// node renders one node; a nil expression produces no output.
func (c *templateCompiler) node(n parse.Node, dot tplDot) (tplVal, error) {
	c.at(n)
	switch n := n.(type) {
	case *parse.TextNode:
		return tplVal{typ: tplString, expr: &chplan.LitString{V: string(n.Text)}}, nil
	case *parse.CommentNode:
		return tplVal{}, nil
	case *parse.ActionNode:
		v, err := c.pipe(n.Pipe, dot)
		if err != nil {
			return tplVal{}, err
		}
		if v.dead || len(n.Pipe.Decl) > 0 {
			// An action that declares a variable prints nothing.
			return tplVal{marks: v.marks, dead: v.dead}, nil
		}
		c.at(n)
		out, err := c.print(n, v)
		if err != nil {
			return tplVal{}, err
		}
		return tplVal{typ: tplString, expr: out, marks: v.marks}, nil
	case *parse.IfNode:
		return c.branch(n, &n.BranchNode, dot, false)
	case *parse.WithNode:
		return c.branch(n, &n.BranchNode, dot, true)
	case *parse.RangeNode:
		return tplVal{}, c.unsupported(n, "range")
	case *parse.TemplateNode:
		return tplVal{}, c.unsupported(n, "template invocation")
	case *parse.BreakNode, *parse.ContinueNode:
		return tplVal{}, c.unsupported(n, "break/continue")
	}
	return tplVal{}, c.unsupported(n, fmt.Sprintf("node %s", n))
}

// branch renders `if` (bindDot false) and `with` (bindDot true): the list
// when the pipeline's value is true, the else list otherwise. The
// pipeline's variables are scoped to the whole construct.
func (c *templateCompiler) branch(n parse.Node, b *parse.BranchNode, dot tplDot, bindDot bool) (tplVal, error) {
	c.pushScope()
	defer c.popScope()
	cond, err := c.pipe(b.Pipe, dot)
	if err != nil {
		return tplVal{}, err
	}
	if cond.dead {
		return tplVal{marks: cond.marks, dead: true}, nil
	}
	inner := dot
	if bindDot {
		v := cond.bare()
		inner = tplDot{scalar: &v}
	}
	// A variable either list assigns holds, after the construct, the
	// value the taken list left it.
	before := c.snapshotVars()
	then, err := c.scopedList(b.List, inner)
	if err != nil {
		return tplVal{}, err
	}
	afterThen := c.snapshotVars()
	c.restoreVars(before)
	els, err := c.scopedList(b.ElseList, dot)
	if err != nil {
		return tplVal{}, err
	}
	taken := truth(cond)
	if err := c.mergeVars(n, before, afterThen, taken); err != nil {
		return tplVal{}, err
	}
	marks := append([]tplMark{}, cond.marks...)
	marks = append(marks, gateMarks(then.marks, taken)...)
	marks = append(marks, gateMarks(els.marks, notExpr(chplan.CloneExpr(taken)))...)
	return tplVal{
		typ:   tplString,
		expr:  fnCall(chplan.FnIf, taken, then.expr, els.expr),
		marks: marks,
		dead:  then.dead && els.dead,
	}, nil
}

// snapshotVars copies the variable scopes.
func (c *templateCompiler) snapshotVars() []map[string]tplVal {
	out := make([]map[string]tplVal, len(c.vars))
	for i, m := range c.vars {
		out[i] = make(map[string]tplVal, len(m))
		for k, v := range m {
			out[i][k] = v
		}
	}
	return out
}

func (c *templateCompiler) restoreVars(s []map[string]tplVal) {
	for i := range s {
		c.vars[i] = make(map[string]tplVal, len(s[i]))
		for k, v := range s[i] {
			c.vars[i][k] = v
		}
	}
}

// mergeVars sets each variable the then list (afterThen) or the else list
// (the current scopes) assigned to the value of the list taken. The two
// values must share a type, so the variable keeps one.
func (c *templateCompiler) mergeVars(n parse.Node, before, afterThen []map[string]tplVal, taken chplan.Expr) error {
	for i, m := range before {
		for name, orig := range m {
			tv, ev := afterThen[i][name], c.vars[i][name]
			if tv.expr == orig.expr && ev.expr == orig.expr {
				continue
			}
			if tv.typ != ev.typ {
				return c.unsupported(n, "a variable the branches assign values of different types")
			}
			c.vars[i][name] = tplVal{typ: tv.typ, expr: fnCall(chplan.FnIf, chplan.CloneExpr(taken), tv.use(), ev.use())}
		}
	}
	return nil
}

func (c *templateCompiler) scopedList(l *parse.ListNode, dot tplDot) (tplVal, error) {
	c.pushScope()
	defer c.popScope()
	return c.list(l, dot)
}

// pipe evaluates a pipeline: each command's value is passed as the final
// argument of the next. A declaration binds the result to its variable.
func (c *templateCompiler) pipe(p *parse.PipeNode, dot tplDot) (tplVal, error) {
	if p == nil {
		return tplVal{}, c.unsupported(p, "an empty pipeline")
	}
	if len(p.Decl) > 1 {
		return tplVal{}, c.unsupported(p, "declaring two variables")
	}
	c.at(p)
	var marks []tplMark
	var final *tplVal
	for _, cmd := range p.Cmds {
		v, err := c.command(cmd, dot, final)
		if err != nil {
			return tplVal{}, err
		}
		marks = append(marks, v.marks...)
		if v.dead {
			return tplVal{typ: tplString, expr: &chplan.LitString{V: ""}, marks: marks, dead: true}, nil
		}
		b := v.bare()
		final = &b
	}
	if len(p.Decl) == 1 {
		name := p.Decl[0].Ident[0]
		scope := len(c.vars) - 1
		if p.IsAssign {
			// `$x = …` sets the nearest variable of that name.
			for scope > 0 {
				if _, ok := c.vars[scope][name]; ok {
					break
				}
				scope--
			}
		}
		c.vars[scope][name] = *final
	}
	out := *final
	out.marks = marks
	return out, nil
}

// notAFunction fails a command that gives arguments to a value.
func (c *templateCompiler) notAFunction(args []parse.Node, final *tplVal) (tplVal, bool) {
	if len(args) > 1 || final != nil {
		return c.fail(fmt.Sprintf("can't give argument to non-function %s", args[0])), true
	}
	return tplVal{}, false
}

// command evaluates one pipeline command. final is the previous
// command's value, passed as this command's last argument.
func (c *templateCompiler) command(cmd *parse.CommandNode, dot tplDot, final *tplVal) (tplVal, error) {
	switch first := cmd.Args[0].(type) {
	case *parse.FieldNode:
		return c.fieldNode(first, dot, cmd.Args, final)
	case *parse.ChainNode:
		return c.chainNode(first, dot, cmd.Args, final)
	case *parse.IdentifierNode:
		return c.callFunc(first, cmd, cmd.Args[1:], dot, final)
	case *parse.PipeNode:
		if v, failed := c.notAFunction(cmd.Args, final); failed {
			return v, nil
		}
		return c.subPipe(first, dot)
	case *parse.VariableNode:
		return c.variableNode(first, dot, cmd.Args, final)
	}
	first := cmd.Args[0]
	c.at(first)
	if v, failed := c.notAFunction(cmd.Args, final); failed {
		return v, nil
	}
	switch n := first.(type) {
	case *parse.BoolNode:
		return boolConst(n.True), nil
	case *parse.DotNode:
		return c.dotValue(n, dot)
	case *parse.NumberNode:
		return c.idealConstant(n)
	case *parse.StringNode:
		return strConst(n.Text), nil
	case *parse.NilNode:
		return c.fail("nil is not a command"), nil
	}
	return tplVal{}, c.unsupported(first, fmt.Sprintf("command %s", first))
}

// subPipe evaluates a parenthesized pipeline in a scope of its own.
func (c *templateCompiler) subPipe(p *parse.PipeNode, dot tplDot) (tplVal, error) {
	c.pushScope()
	defer c.popScope()
	return c.pipe(p, dot)
}

func (c *templateCompiler) dotValue(n parse.Node, dot tplDot) (tplVal, error) {
	if dot.scalar == nil {
		return tplVal{}, c.unsupported(n, "the label map as a value")
	}
	return *dot.scalar, nil
}

// idealConstant is a number literal as text/template types it where no
// parameter type decides: a float when written as one, else an int.
func (c *templateCompiler) idealConstant(n *parse.NumberNode) (tplVal, error) {
	switch {
	case n.IsComplex:
		return tplVal{}, c.unsupported(n, "a complex number")
	case n.IsFloat && !isHexInt(n.Text) && !isRuneInt(n.Text) && containsAny(n.Text, ".eEpP"):
		return floatConst(n.Float64), nil
	case n.IsInt:
		return intConst(n.Int64), nil
	case n.IsUint:
		return c.fail(fmt.Sprintf("%s overflows int", n.Text)), nil
	}
	return tplVal{}, c.unsupported(n, "a number with no integer or float value")
}

func isHexInt(s string) bool {
	return len(s) > 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') && !containsAny(s, "pP")
}

func isRuneInt(s string) bool { return len(s) > 0 && s[0] == '\'' }

func containsAny(s, chars string) bool {
	for i := 0; i < len(s); i++ {
		for j := 0; j < len(chars); j++ {
			if s[i] == chars[j] {
				return true
			}
		}
	}
	return false
}

// fieldNode evaluates `.a.b…` against dot, possibly with arguments (which
// fail: a label is not a method).
func (c *templateCompiler) fieldNode(n *parse.FieldNode, dot tplDot, args []parse.Node, final *tplVal) (tplVal, error) {
	c.at(n)
	if dot.scalar == nil {
		return c.fieldChain(n, dot, nil, n.Ident, args, final)
	}
	return c.fieldChain(n, dot, dot.scalar, n.Ident, args, final)
}

// variableNode evaluates `$x` or `$x.a…`.
func (c *templateCompiler) variableNode(n *parse.VariableNode, dot tplDot, args []parse.Node, final *tplVal) (tplVal, error) {
	c.at(n)
	if n.Ident[0] == "$" {
		if len(n.Ident) == 1 {
			return tplVal{}, c.unsupported(n, "the label map as a value")
		}
		return c.fieldChain(n, dot, nil, n.Ident[1:], args, final)
	}
	v, ok := c.lookupVar(n.Ident[0])
	if !ok {
		return tplVal{}, c.unsupported(n, "an undefined variable")
	}
	if len(n.Ident) == 1 {
		if f, failed := c.notAFunction(args, final); failed {
			return f, nil
		}
		return v, nil
	}
	return c.fieldChain(n, dot, &v, n.Ident[1:], args, final)
}

// chainNode evaluates `(pipe).a…`.
func (c *templateCompiler) chainNode(n *parse.ChainNode, dot tplDot, args []parse.Node, final *tplVal) (tplVal, error) {
	c.at(n)
	recv, err := c.evalArg(n.Node, paramAny, dot)
	if err != nil || recv.dead {
		return recv, err
	}
	out, err := c.fieldChain(n, dot, &recv, n.Field, args, final)
	if err != nil {
		return tplVal{}, err
	}
	out.marks = append(append([]tplMark{}, recv.marks...), out.marks...)
	return out, nil
}

// fieldChain walks the field names ident from receiver — the label map
// when nil. On the map, a name reads that label. On any other value a
// name is a method call ([templateCompiler.callMethod]) — the last one
// taking the command's arguments — or fails, as no value the walk
// produces has an exported field.
func (c *templateCompiler) fieldChain(n parse.Node, dot tplDot, receiver *tplVal, ident []string, args []parse.Node, final *tplVal) (tplVal, error) {
	hasArgs := len(args) > 1 || final != nil
	var cur tplVal
	var marks []tplMark
	for i, name := range ident {
		last := i == len(ident)-1
		if receiver == nil && i == 0 {
			if last && hasArgs {
				return c.fail(fmt.Sprintf("%s is not a method but has arguments", name)), nil
			}
			cur = strVal(c.row.field(name))
			continue
		}
		recv := cur
		if i == 0 {
			recv = receiver.bare()
		}
		var mArgs []parse.Node
		var mFinal *tplVal
		if last {
			mArgs, mFinal = args, final
		}
		v, handled, err := c.callMethod(n, recv, name, mArgs, mFinal, dot)
		if err != nil {
			return tplVal{}, err
		}
		if !handled {
			f := c.fail(fmt.Sprintf("can't evaluate field %s in type %s", name, recv.typ))
			if recv.typ == tplTime && isUnexportedTimeField(name) {
				f = c.fail(fmt.Sprintf("%s is an unexported field of struct type time.Time", name))
			}
			f.marks = append(marks, f.marks...)
			return f, nil
		}
		marks = append(marks, v.marks...)
		if v.dead {
			v.marks = marks
			return v, nil
		}
		cur = v.bare()
	}
	cur.marks = marks
	return cur, nil
}

// print renders a value the way fmt.Fprint does, which is how
// text/template writes an action's value.
func (c *templateCompiler) print(n parse.Node, v tplVal) (chplan.Expr, error) {
	switch v.typ {
	case tplString:
		return v.use(), nil
	case tplBool:
		return fnCall(chplan.FnIf, v.use(), &chplan.LitString{V: "true"}, &chplan.LitString{V: "false"}), nil
	case tplInt, tplInt64, tplUint8:
		return fnCall(chplan.FnToString, v.use()), nil
	case tplFloat:
		return c.let(v.use(), goFloatString), nil
	case tplTime:
		return c.printTime(n, v)
	case tplMonth, tplWeekday:
		return stringerName(v), nil
	case tplNil:
		// An action prints an invalid value as "<no value>".
		return lit("<no value>"), nil
	}
	return nil, c.unsupported(n, "printing a "+v.typ.String())
}

// truth is text/template's notion of a true value for the condition of an
// `if` / `with` and for `and` / `or` / `not`.
func truth(v tplVal) chplan.Expr {
	switch v.typ {
	case tplBool:
		return v.use()
	case tplInt, tplInt64, tplUint8, tplMonth, tplWeekday:
		return &chplan.Binary{Op: chplan.OpNe, Left: v.use(), Right: &chplan.LitInt{V: 0}}
	case tplFloat:
		return &chplan.Binary{Op: chplan.OpNe, Left: v.use(), Right: &chplan.LitFloat{V: 0}}
	case tplTime:
		return &chplan.LitBool{V: true}
	case tplNil:
		return &chplan.LitBool{V: false}
	}
	return &chplan.Binary{Op: chplan.OpNe, Left: v.use(), Right: &chplan.LitString{V: ""}}
}

func fnCall(fn chplan.Fn, args ...chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: fn, Args: args}
}

func strVal(e chplan.Expr) tplVal   { return tplVal{typ: tplString, expr: e} }
func boolVal(e chplan.Expr) tplVal  { return tplVal{typ: tplBool, expr: e} }
func intVal(e chplan.Expr) tplVal   { return tplVal{typ: tplInt, expr: e} }
func int64Val(e chplan.Expr) tplVal { return tplVal{typ: tplInt64, expr: e} }
func floatVal(e chplan.Expr) tplVal { return tplVal{typ: tplFloat, expr: e} }

func strConst(s string) tplVal {
	return tplVal{typ: tplString, expr: &chplan.LitString{V: s}, k: &tplConst{s: s}}
}

func boolConst(b bool) tplVal {
	return tplVal{typ: tplBool, expr: &chplan.LitBool{V: b}, k: &tplConst{b: b}}
}

func intConst(i int64) tplVal {
	return tplVal{typ: tplInt, expr: fnCall(chplan.FnToInt64, &chplan.LitInt{V: i}), k: &tplConst{i: i}}
}

// nilVal is the untyped nil.
func nilVal() tplVal { return tplVal{typ: tplNil, expr: &chplan.LitString{V: ""}} }

func floatConst(f float64) tplVal {
	return tplVal{typ: tplFloat, expr: fnCall(chplan.FnToFloat64, &chplan.LitFloat{V: f}), k: &tplConst{f: f}}
}
