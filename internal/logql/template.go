package logql

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"text/template/parse"
	"unicode"
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/chplan"
)

// This file lowers the Go text/template a `| line_format` or a
// `| label_format` stage carries into one ClickHouse String expression, so
// the stage runs in the emitted SQL for log and metric queries alike.
//
// The template is parsed by text/template itself, with a function map
// that names exactly the functions the reference engine's templates know
// (see [templateFunctionNames]), so a template the reference rejects at
// parse time is rejected here with the same message. The parse tree is
// then walked: every node and function is translated to the ClickHouse
// expression that renders what the reference renders for it, under the
// reference's data model — a map[string]string of the row's labels read
// with `missingkey=zero`, so an absent label reads as the empty string.
//
// A construct whose output ClickHouse cannot reproduce exactly is refused
// with a [TemplateError] rather than approximated; [templateUnsupported]
// lists them.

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

// tplType is the static type of a template value. The reference's data
// is a map[string]string, so a value's type is fixed by how it was
// produced, never by a row: a label is a string, `count` an int, a
// comparison a bool, `__timestamp__` a time.
type tplType int

const (
	tplString tplType = iota
	tplBool
	tplInt
	tplTime
)

func (t tplType) String() string {
	switch t {
	case tplBool:
		return "bool"
	case tplInt:
		return "int"
	case tplTime:
		return "time.Time"
	}
	return "string"
}

// tplVal is a template value: its static type, the ClickHouse expression
// computing it, and — for a constant written in the template — the Go
// constant, which functions that need a literal argument (a regex, a
// width) read.
type tplVal struct {
	typ      tplType
	expr     chplan.Expr
	constStr *string
	constInt *int64
}

// use returns a fresh copy of the value's expression: a value read twice
// must not alias one plan node into two positions.
func (v tplVal) use() chplan.Expr { return chplan.CloneExpr(v.expr) }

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
}

// tplDot is what `.` refers to: the root label map (scalar == nil), or the
// value a `with` bound.
type tplDot struct {
	scalar *tplVal
}

// compileTemplate parses src as a reference template and returns the
// ClickHouse String expression rendering it for row.
func compileTemplate(kind templateKind, src string, row templateRow) (chplan.Expr, error) {
	t, err := template.New(kind.name).Option("missingkey=zero").Funcs(templateParseFuncs).Parse(src)
	if err != nil {
		return nil, kind.wrap(err.Error())
	}
	c := &templateCompiler{kind: kind, tree: t.Tree, row: row, vars: []map[string]tplVal{{}}}
	if t.Tree == nil || t.Root == nil {
		return &chplan.LitString{V: ""}, nil
	}
	out, err := c.list(t.Root, tplDot{})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// unsupported reports a construct the translation refuses, positioned
// the way text/template positions its own errors.
func (c *templateCompiler) unsupported(n parse.Node, what string) error {
	loc, _ := c.tree.ErrorContext(n)
	return c.kind.wrap(fmt.Sprintf("template: %s: %s is not supported", loc, what))
}

// mistyped reports a call whose argument the reference would reject at
// execution on every row.
func (c *templateCompiler) mistyped(n parse.Node, fn string, want, got tplType) error {
	loc, _ := c.tree.ErrorContext(n)
	return c.kind.wrap(fmt.Sprintf("template: %s: wrong type for value in call to %s; expected %s; got %s", loc, fn, want, got))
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
func (c *templateCompiler) list(l *parse.ListNode, dot tplDot) (chplan.Expr, error) {
	var parts []chplan.Expr
	if l != nil {
		for _, n := range l.Nodes {
			p, err := c.node(n, dot)
			if err != nil {
				return nil, err
			}
			if p != nil {
				parts = append(parts, p)
			}
		}
	}
	return concatParts(parts), nil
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

// node renders one node; a nil result produces no output.
func (c *templateCompiler) node(n parse.Node, dot tplDot) (chplan.Expr, error) {
	switch n := n.(type) {
	case *parse.TextNode:
		return &chplan.LitString{V: string(n.Text)}, nil
	case *parse.CommentNode:
		return nil, nil
	case *parse.ActionNode:
		v, err := c.pipe(n.Pipe, dot)
		if err != nil {
			return nil, err
		}
		if len(n.Pipe.Decl) > 0 {
			// An action that declares a variable prints nothing.
			return nil, nil
		}
		return c.print(n, v)
	case *parse.IfNode:
		return c.branch(n, &n.BranchNode, dot, false)
	case *parse.WithNode:
		return c.branch(n, &n.BranchNode, dot, true)
	case *parse.RangeNode:
		return nil, c.unsupported(n, "range")
	case *parse.TemplateNode:
		return nil, c.unsupported(n, "template invocation")
	case *parse.BreakNode, *parse.ContinueNode:
		return nil, c.unsupported(n, "break/continue")
	}
	return nil, c.unsupported(n, fmt.Sprintf("node %s", n))
}

// branch renders `if` (bindDot false) and `with` (bindDot true): the list
// when the pipeline's value is true, the else list otherwise. The
// pipeline's variables are scoped to the whole construct.
func (c *templateCompiler) branch(n parse.Node, b *parse.BranchNode, dot tplDot, bindDot bool) (chplan.Expr, error) {
	c.pushScope()
	defer c.popScope()
	cond, err := c.pipe(b.Pipe, dot)
	if err != nil {
		return nil, err
	}
	if cond.typ == tplTime {
		return nil, c.unsupported(n, "a time value as a condition")
	}
	inner := dot
	if bindDot {
		v := cond
		inner = tplDot{scalar: &v}
	}
	then, err := c.scopedList(b.List, inner)
	if err != nil {
		return nil, err
	}
	els, err := c.scopedList(b.ElseList, dot)
	if err != nil {
		return nil, err
	}
	return fnCall(chplan.FnIf, truth(cond), then, els), nil
}

func (c *templateCompiler) scopedList(l *parse.ListNode, dot tplDot) (chplan.Expr, error) {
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
	if p.IsAssign {
		return tplVal{}, c.unsupported(p, "variable assignment")
	}
	if len(p.Decl) > 1 {
		return tplVal{}, c.unsupported(p, "declaring two variables")
	}
	var final *tplVal
	for _, cmd := range p.Cmds {
		v, err := c.command(cmd, dot, final)
		if err != nil {
			return tplVal{}, err
		}
		final = &v
	}
	if len(p.Decl) == 1 {
		c.vars[len(c.vars)-1][p.Decl[0].Ident[0]] = *final
	}
	return *final, nil
}

// command evaluates one pipeline command. final is the previous
// command's value, passed as this command's last argument.
func (c *templateCompiler) command(cmd *parse.CommandNode, dot tplDot, final *tplVal) (tplVal, error) {
	first := cmd.Args[0]
	if id, ok := first.(*parse.IdentifierNode); ok {
		args := make([]tplVal, 0, len(cmd.Args))
		nodes := make([]parse.Node, 0, len(cmd.Args))
		for _, a := range cmd.Args[1:] {
			v, err := c.arg(a, dot)
			if err != nil {
				return tplVal{}, err
			}
			args = append(args, v)
			nodes = append(nodes, a)
		}
		if final != nil {
			args = append(args, *final)
			nodes = append(nodes, cmd)
		}
		return c.call(cmd, id.Ident, args, nodes)
	}
	if len(cmd.Args) > 1 || final != nil {
		return tplVal{}, c.unsupported(cmd, "giving arguments to a non-function")
	}
	return c.arg(first, dot)
}

// arg evaluates an operand.
func (c *templateCompiler) arg(n parse.Node, dot tplDot) (tplVal, error) {
	switch n := n.(type) {
	case *parse.FieldNode:
		return c.field(n, dot, n.Ident)
	case *parse.VariableNode:
		if n.Ident[0] == "$" {
			// `$` is the root data, whatever dot is.
			if len(n.Ident) == 1 {
				return tplVal{}, c.unsupported(n, "printing the label map")
			}
			return c.field(n, tplDot{}, n.Ident[1:])
		}
		v, ok := c.lookupVar(n.Ident[0])
		if !ok {
			return tplVal{}, c.unsupported(n, "an undefined variable")
		}
		if len(n.Ident) > 1 {
			return tplVal{}, c.unsupported(n, "a field of a "+v.typ.String())
		}
		return tplVal{typ: v.typ, expr: v.use(), constStr: v.constStr, constInt: v.constInt}, nil
	case *parse.DotNode:
		if dot.scalar == nil {
			return tplVal{}, c.unsupported(n, "printing the label map")
		}
		return tplVal{typ: dot.scalar.typ, expr: dot.scalar.use()}, nil
	case *parse.PipeNode:
		c.pushScope()
		defer c.popScope()
		return c.pipe(n, dot)
	case *parse.StringNode:
		s := n.Text
		return tplVal{typ: tplString, expr: &chplan.LitString{V: s}, constStr: &s}, nil
	case *parse.BoolNode:
		return tplVal{typ: tplBool, expr: &chplan.LitBool{V: n.True}}, nil
	case *parse.NumberNode:
		if !n.IsInt {
			return tplVal{}, c.unsupported(n, "a non-integer number")
		}
		i := n.Int64
		return tplVal{typ: tplInt, expr: &chplan.LitInt{V: i}, constInt: &i}, nil
	case *parse.IdentifierNode:
		// A bare function name used as an argument is a call with no
		// arguments: `{{ printf "%s" __line__ }}`.
		return c.call(n, n.Ident, nil, nil)
	}
	return tplVal{}, c.unsupported(n, fmt.Sprintf("operand %s", n))
}

// field resolves `.name` against dot.
func (c *templateCompiler) field(n parse.Node, dot tplDot, ident []string) (tplVal, error) {
	if dot.scalar != nil {
		return tplVal{}, c.unsupported(n, "a field of a "+dot.scalar.typ.String())
	}
	if len(ident) > 1 {
		return tplVal{}, c.unsupported(n, "a field of a string")
	}
	return tplVal{typ: tplString, expr: c.row.field(ident[0])}, nil
}

// print renders a value the way fmt.Fprint does, which is how
// text/template writes an action's value.
func (c *templateCompiler) print(n parse.Node, v tplVal) (chplan.Expr, error) {
	switch v.typ {
	case tplString:
		return v.use(), nil
	case tplBool:
		return fnCall(chplan.FnIf, v.use(), &chplan.LitString{V: "true"}, &chplan.LitString{V: "false"}), nil
	case tplInt:
		return fnCall(chplan.FnToString, v.use()), nil
	case tplTime:
		return goTimeLayout(goTimeStringLayout, v.use())
	}
	return nil, c.unsupported(n, "printing a "+v.typ.String())
}

// truth is text/template's notion of a true value for the condition of an
// `if` / `with` and for `and` / `or` / `not`.
func truth(v tplVal) chplan.Expr {
	switch v.typ {
	case tplBool:
		return v.use()
	case tplInt:
		return &chplan.Binary{Op: chplan.OpNe, Left: v.use(), Right: &chplan.LitInt{V: 0}}
	case tplTime:
		return &chplan.LitBool{V: true}
	}
	return &chplan.Binary{Op: chplan.OpNe, Left: v.use(), Right: &chplan.LitString{V: ""}}
}

func fnCall(fn chplan.Fn, args ...chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: fn, Args: args}
}

func strVal(e chplan.Expr) tplVal  { return tplVal{typ: tplString, expr: e} }
func boolVal(e chplan.Expr) tplVal { return tplVal{typ: tplBool, expr: e} }
func intVal(e chplan.Expr) tplVal  { return tplVal{typ: tplInt, expr: e} }

// callCtx carries one call's arguments with their source nodes, so a
// type error names the right position.
type callCtx struct {
	c     *templateCompiler
	n     parse.Node
	name  string
	args  []tplVal
	nodes []parse.Node
}

func (cc callCtx) arity(want int) error {
	if len(cc.args) != want {
		loc, _ := cc.c.tree.ErrorContext(cc.n)
		return cc.c.kind.wrap(fmt.Sprintf("template: %s: wrong number of args for %s: want %d got %d", loc, cc.name, want, len(cc.args)))
	}
	return nil
}

// str checks argument i is a string and returns its expression.
func (cc callCtx) str(i int) (chplan.Expr, error) {
	if cc.args[i].typ != tplString {
		return nil, cc.c.mistyped(cc.nodes[i], cc.name, tplString, cc.args[i].typ)
	}
	return cc.args[i].use(), nil
}

// constStr checks argument i is a string written in the template.
func (cc callCtx) constStr(i int, what string) (string, error) {
	if cc.args[i].typ != tplString {
		return "", cc.c.mistyped(cc.nodes[i], cc.name, tplString, cc.args[i].typ)
	}
	if cc.args[i].constStr == nil {
		return "", cc.c.unsupported(cc.nodes[i], fmt.Sprintf("a %s computed per row in %s", what, cc.name))
	}
	return *cc.args[i].constStr, nil
}

// constInt checks argument i is an integer written in the template.
func (cc callCtx) constInt(i int) (int64, error) {
	if cc.args[i].typ != tplInt {
		return 0, cc.c.mistyped(cc.nodes[i], cc.name, tplInt, cc.args[i].typ)
	}
	if cc.args[i].constInt == nil {
		return 0, cc.c.unsupported(cc.nodes[i], "an integer computed per row in "+cc.name)
	}
	return *cc.args[i].constInt, nil
}

// call lowers a function call.
func (c *templateCompiler) call(n parse.Node, name string, args []tplVal, nodes []parse.Node) (tplVal, error) {
	cc := callCtx{c: c, n: n, name: name, args: args, nodes: nodes}
	if h, ok := templateBuiltins[name]; ok {
		return h(cc)
	}
	if h, ok := templateFuncs[name]; ok {
		return h(cc)
	}
	return tplVal{}, c.unsupported(n, fmt.Sprintf("function %q", name))
}

type templateFunc func(cc callCtx) (tplVal, error)

// templateBuiltins are text/template's predefined functions.
var templateBuiltins map[string]templateFunc

// templateFuncs are the reference's own and its allowed sprig functions.
var templateFuncs map[string]templateFunc

func init() {
	templateBuiltins = map[string]templateFunc{
		"and":     func(cc callCtx) (tplVal, error) { return andOr(cc, true) },
		"or":      func(cc callCtx) (tplVal, error) { return andOr(cc, false) },
		"not":     tplNot,
		"len":     tplLen,
		"eq":      tplEq,
		"ne":      func(cc callCtx) (tplVal, error) { return tplCompare(cc, chplan.OpNe) },
		"lt":      func(cc callCtx) (tplVal, error) { return tplCompare(cc, chplan.OpLt) },
		"le":      func(cc callCtx) (tplVal, error) { return tplCompare(cc, chplan.OpLe) },
		"gt":      func(cc callCtx) (tplVal, error) { return tplCompare(cc, chplan.OpGt) },
		"ge":      func(cc callCtx) (tplVal, error) { return tplCompare(cc, chplan.OpGe) },
		"print":   func(cc callCtx) (tplVal, error) { return tplPrint(cc, false) },
		"println": func(cc callCtx) (tplVal, error) { return tplPrint(cc, true) },
		"printf":  tplPrintf,
	}
	templateFuncs = map[string]templateFunc{
		templateLineFunc: func(cc callCtx) (tplVal, error) {
			if err := cc.arity(0); err != nil {
				return tplVal{}, err
			}
			return strVal(chplan.CloneExpr(cc.c.row.line)), nil
		},
		templateTimestampFunc: func(cc callCtx) (tplVal, error) {
			if err := cc.arity(0); err != nil {
				return tplVal{}, err
			}
			return tplVal{typ: tplTime, expr: chplan.CloneExpr(cc.c.row.ts)}, nil
		},
		"ToLower":    func(cc callCtx) (tplVal, error) { return tplCase(cc, goLowerTable) },
		"lower":      func(cc callCtx) (tplVal, error) { return tplCase(cc, goLowerTable) },
		"ToUpper":    func(cc callCtx) (tplVal, error) { return tplCase(cc, goUpperTable) },
		"upper":      func(cc callCtx) (tplVal, error) { return tplCase(cc, goUpperTable) },
		"TrimSpace":  tplTrimSpace,
		"trim":       tplTrimSpace,
		"Replace":    tplStringsReplace,
		"replace":    tplSprigReplace,
		"Trim":       func(cc callCtx) (tplVal, error) { return tplTrimCutset(cc, 0, 1, chplan.FnTrimBoth) },
		"TrimLeft":   func(cc callCtx) (tplVal, error) { return tplTrimCutset(cc, 0, 1, chplan.FnTrimLeft) },
		"TrimRight":  func(cc callCtx) (tplVal, error) { return tplTrimCutset(cc, 0, 1, chplan.FnTrimRight) },
		"trimAll":    func(cc callCtx) (tplVal, error) { return tplTrimCutset(cc, 1, 0, chplan.FnTrimBoth) },
		"TrimPrefix": func(cc callCtx) (tplVal, error) { return tplTrimAffix(cc, 0, 1, true) },
		"TrimSuffix": func(cc callCtx) (tplVal, error) { return tplTrimAffix(cc, 0, 1, false) },
		"trimPrefix": func(cc callCtx) (tplVal, error) { return tplTrimAffix(cc, 1, 0, true) },
		"trimSuffix": func(cc callCtx) (tplVal, error) { return tplTrimAffix(cc, 1, 0, false) },
		"contains":   func(cc callCtx) (tplVal, error) { return tplHas(cc, chplan.FnStringPosition) },
		"hasPrefix":  func(cc callCtx) (tplVal, error) { return tplHas(cc, chplan.FnStartsWith) },
		"hasSuffix":  func(cc callCtx) (tplVal, error) { return tplHas(cc, chplan.FnEndsWith) },
		"b64enc":     unaryString(chplan.FnBase64Encode),
		"indent":     func(cc callCtx) (tplVal, error) { return tplIndent(cc, false) },
		"nindent":    func(cc callCtx) (tplVal, error) { return tplIndent(cc, true) },
		"repeat":     tplRepeat,
		"trunc":      tplTrunc,
		"alignLeft":  func(cc callCtx) (tplVal, error) { return tplAlign(cc, false) },
		"alignRight": func(cc callCtx) (tplVal, error) { return tplAlign(cc, true) },
		"default":    tplDefault,
		"regexReplaceAll": func(cc callCtx) (tplVal, error) {
			return tplRegexReplace(cc, false)
		},
		"regexReplaceAllLiteral": func(cc callCtx) (tplVal, error) {
			return tplRegexReplace(cc, true)
		},
		"count":           tplCount,
		"add":             func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpAdd) },
		"sub":             func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpSub) },
		"mul":             func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpMul) },
		"div":             func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpDiv) },
		"mod":             func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpMod) },
		"max":             func(cc callCtx) (tplVal, error) { return tplIntExtreme(cc, chplan.FnGreatest) },
		"min":             func(cc callCtx) (tplVal, error) { return tplIntExtreme(cc, chplan.FnLeast) },
		"unixEpoch":       func(cc callCtx) (tplVal, error) { return tplEpoch(cc, nanosPerSecond) },
		"unixEpochMillis": func(cc callCtx) (tplVal, error) { return tplEpoch(cc, nanosPerMillisecond) },
		"unixEpochNanos":  func(cc callCtx) (tplVal, error) { return tplEpoch(cc, 1) },
		"date":            tplDate,
	}
}

func unaryString(fn chplan.Fn) templateFunc {
	return func(cc callCtx) (tplVal, error) {
		if err := cc.arity(1); err != nil {
			return tplVal{}, err
		}
		s, err := cc.str(0)
		if err != nil {
			return tplVal{}, err
		}
		return strVal(fnCall(fn, s)), nil
	}
}

// andOr lowers `and` / `or`: the first argument that decides the result
// (false for and, true for or), else the last. All arguments must share a
// type, so the result has one.
func andOr(cc callCtx, isAnd bool) (tplVal, error) {
	if len(cc.args) == 0 {
		return tplVal{}, cc.arity(1)
	}
	typ := cc.args[0].typ
	for i, a := range cc.args {
		if a.typ != typ {
			return tplVal{}, cc.c.unsupported(cc.nodes[i], cc.name+" over values of different types")
		}
		if a.typ == tplTime {
			return tplVal{}, cc.c.unsupported(cc.nodes[i], cc.name+" over time values")
		}
	}
	args := make([]chplan.Expr, 0, 2*len(cc.args))
	for _, a := range cc.args[:len(cc.args)-1] {
		decides := truth(a)
		if isAnd {
			decides = notExpr(decides)
		}
		args = append(args, decides, a.use())
	}
	last := cc.args[len(cc.args)-1].use()
	if len(args) == 0 {
		return tplVal{typ: typ, expr: last}, nil
	}
	args = append(args, last)
	return tplVal{typ: typ, expr: fnCall(chplan.FnMultiIf, args...)}, nil
}

func tplNot(cc callCtx) (tplVal, error) {
	if err := cc.arity(1); err != nil {
		return tplVal{}, err
	}
	return boolVal(notExpr(truth(cc.args[0]))), nil
}

func tplLen(cc callCtx) (tplVal, error) {
	if err := cc.arity(1); err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(0)
	if err != nil {
		return tplVal{}, err
	}
	return intVal(fnCall(chplan.FnToInt64, fnCall(chplan.FnLength, s))), nil
}

// comparable checks the two operands of a comparison share an ordered or
// comparable type.
func checkComparable(cc callCtx, a, b int, ordered bool) error {
	if cc.args[a].typ != cc.args[b].typ {
		loc, _ := cc.c.tree.ErrorContext(cc.n)
		return cc.c.kind.wrap(fmt.Sprintf("template: %s: error calling %s: incompatible types for comparison", loc, cc.name))
	}
	switch cc.args[a].typ {
	case tplTime:
		return cc.c.unsupported(cc.nodes[a], cc.name+" over time values")
	case tplBool:
		if ordered {
			loc, _ := cc.c.tree.ErrorContext(cc.n)
			return cc.c.kind.wrap(fmt.Sprintf("template: %s: error calling %s: invalid type for comparison", loc, cc.name))
		}
	}
	return nil
}

// tplEq lowers `eq a b c…`: a equals any of b, c, ….
func tplEq(cc callCtx) (tplVal, error) {
	if len(cc.args) < 2 {
		return tplVal{}, cc.arity(2)
	}
	var out chplan.Expr
	for i := 1; i < len(cc.args); i++ {
		if err := checkComparable(cc, 0, i, false); err != nil {
			return tplVal{}, err
		}
		eq := &chplan.Binary{Op: chplan.OpEq, Left: cc.args[0].use(), Right: cc.args[i].use()}
		if out == nil {
			out = eq
			continue
		}
		out = &chplan.Binary{Op: chplan.OpOr, Left: out, Right: eq}
	}
	return boolVal(out), nil
}

func tplCompare(cc callCtx, op chplan.BinaryOp) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	if err := checkComparable(cc, 0, 1, op != chplan.OpNe); err != nil {
		return tplVal{}, err
	}
	return boolVal(&chplan.Binary{Op: op, Left: cc.args[0].use(), Right: cc.args[1].use()}), nil
}

// printed renders a value as fmt.Sprint renders one operand.
func printed(cc callCtx, i int) (chplan.Expr, error) {
	return cc.c.print(cc.nodes[i], cc.args[i])
}

// tplPrint lowers `print` (fmt.Sprint: a space between operands when
// neither is a string) and `println` (fmt.Sprintln: a space between every
// operand, and a trailing newline).
func tplPrint(cc callCtx, ln bool) (tplVal, error) {
	parts := make([]chplan.Expr, 0, 2*len(cc.args)+1)
	for i := range cc.args {
		if i > 0 && (ln || (cc.args[i-1].typ != tplString && cc.args[i].typ != tplString)) {
			parts = append(parts, &chplan.LitString{V: " "})
		}
		p, err := printed(cc, i)
		if err != nil {
			return tplVal{}, err
		}
		parts = append(parts, p)
	}
	if ln {
		parts = append(parts, &chplan.LitString{V: "\n"})
	}
	return strVal(concatParts(parts)), nil
}

// tplPrintf lowers `printf` for a constant format whose verbs are each
// %s, %v, %d or %t applied to an operand of the type the verb prints
// verbatim, plus %%. Flags, widths, precisions, other verbs and a verb /
// operand mismatch (which fmt renders as `%!d(string=…)`) are refused.
func tplPrintf(cc callCtx) (tplVal, error) {
	if len(cc.args) == 0 {
		return tplVal{}, cc.arity(1)
	}
	format, err := cc.constStr(0, "format")
	if err != nil {
		return tplVal{}, err
	}
	var parts []chplan.Expr
	var text strings.Builder
	next := 1
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			text.WriteByte(format[i])
			continue
		}
		if i+1 >= len(format) {
			return tplVal{}, cc.c.unsupported(cc.n, "a printf format ending in %")
		}
		i++
		verb := format[i]
		if verb == '%' {
			text.WriteByte('%')
			continue
		}
		if next >= len(cc.args) {
			return tplVal{}, cc.c.unsupported(cc.n, "a printf verb with no operand")
		}
		arg := cc.args[next]
		ok := false
		switch verb {
		case 's':
			ok = arg.typ == tplString
		case 'v':
			ok = arg.typ != tplTime
		case 'd':
			ok = arg.typ == tplInt
		case 't':
			ok = arg.typ == tplBool
		}
		if !ok {
			return tplVal{}, cc.c.unsupported(cc.n, fmt.Sprintf("printf verb %%%c on a %s", verb, arg.typ))
		}
		p, err := printed(cc, next)
		if err != nil {
			return tplVal{}, err
		}
		parts = append(parts, &chplan.LitString{V: text.String()}, p)
		text.Reset()
		next++
	}
	if next != len(cc.args) {
		return tplVal{}, cc.c.unsupported(cc.n, "printf operands the format does not use")
	}
	parts = append(parts, &chplan.LitString{V: text.String()})
	return strVal(concatParts(parts)), nil
}

// unicodeSpaceClass is the character class of the runes Go's
// strings.TrimSpace trims: unicode.IsSpace.
const unicodeSpaceClass = `\t\n\v\f\r \x{85}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}`

// trimSpacePattern matches strings.TrimSpace's leading and trailing runs.
const trimSpacePattern = `^[` + unicodeSpaceClass + `]+|[` + unicodeSpaceClass + `]+$`

func tplTrimSpace(cc callCtx) (tplVal, error) {
	if err := cc.arity(1); err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(0)
	if err != nil {
		return tplVal{}, err
	}
	return strVal(fnCall(chplan.FnRegexReplaceAll, s, &chplan.LitString{V: trimSpacePattern}, &chplan.LitString{V: ""})), nil
}

// replaceAll lowers strings.Replace(s, old, new, -1) for a constant,
// non-empty old (an empty old inserts new between every rune).
func replaceAll(cc callCtx, s, newV chplan.Expr, oldIdx int) (tplVal, error) {
	old, err := cc.constStr(oldIdx, "search string")
	if err != nil {
		return tplVal{}, err
	}
	if old == "" {
		return tplVal{}, cc.c.unsupported(cc.nodes[oldIdx], "an empty search string in "+cc.name)
	}
	return strVal(fnCall(chplan.FnReplaceAll, s, &chplan.LitString{V: old}, newV)), nil
}

// tplStringsReplace lowers `Replace s old new n`.
func tplStringsReplace(cc callCtx) (tplVal, error) {
	if err := cc.arity(4); err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(0)
	if err != nil {
		return tplVal{}, err
	}
	newV, err := cc.str(2)
	if err != nil {
		return tplVal{}, err
	}
	n, err := cc.constInt(3)
	if err != nil {
		return tplVal{}, err
	}
	switch {
	case n < 0:
		return replaceAll(cc, s, newV, 1)
	case n == 0:
		if _, err := cc.str(1); err != nil {
			return tplVal{}, err
		}
		return strVal(s), nil
	case n == 1:
		old, err := cc.constStr(1, "search string")
		if err != nil {
			return tplVal{}, err
		}
		if old == "" {
			return tplVal{}, cc.c.unsupported(cc.nodes[1], "an empty search string in "+cc.name)
		}
		return strVal(fnCall(chplan.FnReplaceOne, s, &chplan.LitString{V: old}, newV)), nil
	}
	return tplVal{}, cc.c.unsupported(cc.nodes[3], "a replacement count above 1 in "+cc.name)
}

// tplSprigReplace lowers `replace old new src`.
func tplSprigReplace(cc callCtx) (tplVal, error) {
	if err := cc.arity(3); err != nil {
		return tplVal{}, err
	}
	src, err := cc.str(2)
	if err != nil {
		return tplVal{}, err
	}
	newV, err := cc.str(1)
	if err != nil {
		return tplVal{}, err
	}
	return replaceAll(cc, src, newV, 0)
}

// tplTrimCutset lowers strings.Trim / TrimLeft / TrimRight for a constant
// ASCII cutset. ClickHouse trims bytes, and an ASCII byte never occurs
// inside a multi-byte UTF-8 sequence, so byte and rune trimming agree.
func tplTrimCutset(cc callCtx, sIdx, cutIdx int, fn chplan.Fn) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(sIdx)
	if err != nil {
		return tplVal{}, err
	}
	cut, err := cc.constStr(cutIdx, "cutset")
	if err != nil {
		return tplVal{}, err
	}
	for i := 0; i < len(cut); i++ {
		if cut[i] >= utf8.RuneSelf {
			return tplVal{}, cc.c.unsupported(cc.nodes[cutIdx], "a non-ASCII cutset in "+cc.name)
		}
	}
	if cut == "" {
		return strVal(s), nil
	}
	return strVal(fnCall(fn, s, &chplan.LitString{V: cut})), nil
}

// tplTrimAffix lowers TrimPrefix / TrimSuffix and their sprig forms.
func tplTrimAffix(cc callCtx, sIdx, affixIdx int, prefix bool) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(sIdx)
	if err != nil {
		return tplVal{}, err
	}
	affix, err := cc.str(affixIdx)
	if err != nil {
		return tplVal{}, err
	}
	cl := chplan.CloneExpr
	affixLen := fnCall(chplan.FnLength, cl(affix))
	if prefix {
		return strVal(fnCall(chplan.FnIf,
			fnCall(chplan.FnStartsWith, s, affix),
			fnCall(chplan.FnSubstring, cl(s), &chplan.Binary{Op: chplan.OpAdd, Left: affixLen, Right: &chplan.LitInt{V: 1}}),
			cl(s))), nil
	}
	return strVal(fnCall(chplan.FnIf,
		fnCall(chplan.FnEndsWith, s, affix),
		fnCall(chplan.FnSubstring, cl(s), &chplan.LitInt{V: 1}, &chplan.Binary{Op: chplan.OpSub, Left: fnCall(chplan.FnLength, cl(s)), Right: affixLen}),
		cl(s))), nil
}

// tplHas lowers contains / hasPrefix / hasSuffix (needle first, haystack
// second, as sprig orders them).
func tplHas(cc callCtx, fn chplan.Fn) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	needle, err := cc.str(0)
	if err != nil {
		return tplVal{}, err
	}
	hay, err := cc.str(1)
	if err != nil {
		return tplVal{}, err
	}
	if fn == chplan.FnStringPosition {
		// strings.Contains(s, "") is true; position(s, '') is 1.
		return boolVal(&chplan.Binary{Op: chplan.OpGt, Left: fnCall(fn, hay, needle), Right: &chplan.LitInt{V: 0}}), nil
	}
	return boolVal(fnCall(fn, hay, needle)), nil
}

// tplIndent lowers sprig's indent / nindent: n spaces before the text and
// after every newline in it; nindent adds a leading newline.
func tplIndent(cc callCtx, leadingNewline bool) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	n, err := cc.constInt(0)
	if err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(1)
	if err != nil {
		return tplVal{}, err
	}
	if n < 0 {
		return tplVal{}, cc.c.unsupported(cc.nodes[0], "a negative count in "+cc.name)
	}
	pad := strings.Repeat(" ", int(n))
	lead := pad
	if leadingNewline {
		lead = "\n" + pad
	}
	return strVal(concatParts([]chplan.Expr{
		&chplan.LitString{V: lead},
		fnCall(chplan.FnReplaceAll, s, &chplan.LitString{V: "\n"}, &chplan.LitString{V: "\n" + pad}),
	})), nil
}

// tplRepeat lowers `repeat n s` for a constant, non-negative n (a
// negative count panics in strings.Repeat).
func tplRepeat(cc callCtx) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	n, err := cc.constInt(0)
	if err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(1)
	if err != nil {
		return tplVal{}, err
	}
	if n < 0 {
		return tplVal{}, cc.c.unsupported(cc.nodes[0], "a negative count in "+cc.name)
	}
	return strVal(fnCall(chplan.FnRepeat, s, fnCall(chplan.FnToUInt64, &chplan.LitInt{V: n}))), nil
}

// tplTrunc lowers sprig's byte-based `trunc c s`: the first c bytes, or
// for a negative c the last -c bytes, of a longer s.
func tplTrunc(cc callCtx) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	n, err := cc.constInt(0)
	if err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(1)
	if err != nil {
		return tplVal{}, err
	}
	length := fnCall(chplan.FnLength, chplan.CloneExpr(s))
	if n >= 0 {
		return strVal(fnCall(chplan.FnSubstring, s, &chplan.LitInt{V: 1}, &chplan.LitInt{V: n})), nil
	}
	// len(s)+c > 0 keeps the last -c bytes; otherwise s is unchanged.
	return strVal(fnCall(chplan.FnIf,
		&chplan.Binary{Op: chplan.OpGt, Left: length, Right: &chplan.LitInt{V: -n}},
		fnCall(chplan.FnSubstring, chplan.CloneExpr(s), &chplan.LitInt{V: n}),
		s)), nil
}

// tplAlign lowers alignLeft / alignRight: s fitted to count runes, padded
// with spaces (after it for alignLeft, before it for alignRight) or cut to
// its first (alignLeft) or last (alignRight) count runes. Runes are Go's:
// an invalid UTF-8 byte is one rune, and a cut re-encodes it as U+FFFD,
// while a padded or untouched s keeps its bytes.
func tplAlign(cc callCtx, right bool) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	n, err := cc.constInt(0)
	if err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(1)
	if err != nil {
		return tplVal{}, err
	}
	if n < 0 {
		return strVal(s), nil
	}
	cl := chplan.CloneExpr
	runes := fnCall(chplan.FnLengthUTF8, goRuneText(cl(s)))
	pad := fnCall(chplan.FnRepeat, &chplan.LitString{V: " "},
		fnCall(chplan.FnToUInt64, &chplan.Binary{Op: chplan.OpSub, Left: &chplan.LitInt{V: n}, Right: cl(runes)}))
	padded := concatParts([]chplan.Expr{cl(s), pad})
	cut := fnCall(chplan.FnSubstringUTF8, goRuneText(cl(s)), &chplan.LitInt{V: 1}, &chplan.LitInt{V: n})
	if right {
		padded = concatParts([]chplan.Expr{chplan.CloneExpr(pad), cl(s)})
		// The last n runes; for n == 0 the empty string.
		cut = &chplan.LitString{V: ""}
		if n > 0 {
			cut = fnCall(chplan.FnSubstringUTF8, goRuneText(cl(s)), &chplan.LitInt{V: -n})
		}
	}
	return strVal(fnCall(chplan.FnMultiIf,
		&chplan.Binary{Op: chplan.OpEq, Left: cl(runes), Right: &chplan.LitInt{V: n}}, s,
		&chplan.Binary{Op: chplan.OpLt, Left: runes, Right: &chplan.LitInt{V: n}}, padded,
		cut)), nil
}

// goRuneText is s as Go's []rune conversion re-encodes it: unchanged when
// valid UTF-8, otherwise with each invalid byte as U+FFFD.
func goRuneText(s chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnIf, fnCall(chplan.FnIsValidUTF8, s), chplan.CloneExpr(s), fnCall(chplan.FnGoRunes, chplan.CloneExpr(s)))
}

// goCaseTable is a per-rune case mapping as two equal-length strings for
// translateUTF8: every rune Go's unicode package maps to a different rune,
// and that rune.
type goCaseTable struct{ from, to string }

// goLowerTable / goUpperTable are Go's simple case mappings,
// unicode.ToLower and unicode.ToUpper. They are spelled out rather than
// delegated to ClickHouse's lowerUTF8 / upperUTF8, which apply Unicode's
// full and context-sensitive mappings (ß uppercases to SS, a final Σ
// lowercases to ς) from whichever Unicode version the server was built
// with.
var (
	goLowerTable = sync.OnceValue(func() goCaseTable { return buildGoCaseTable(unicode.ToLower) })
	goUpperTable = sync.OnceValue(func() goCaseTable { return buildGoCaseTable(unicode.ToUpper) })
)

func buildGoCaseTable(mapRune func(rune) rune) goCaseTable {
	var from, to strings.Builder
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		if m := mapRune(r); m != r {
			from.WriteRune(r)
			to.WriteRune(m)
		}
	}
	return goCaseTable{from: from.String(), to: to.String()}
}

// tplCase lowers ToLower / ToUpper / lower / upper: strings.ToLower and
// strings.ToUpper map each rune through Go's simple case mapping, and
// re-encode an invalid UTF-8 byte as U+FFFD.
func tplCase(cc callCtx, table func() goCaseTable) (tplVal, error) {
	if err := cc.arity(1); err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(0)
	if err != nil {
		return tplVal{}, err
	}
	t := table()
	return strVal(fnCall(chplan.FnTranslateUTF8, goRuneText(s), &chplan.LitString{V: t.from}, &chplan.LitString{V: t.to})), nil
}

// tplDefault lowers sprig's `default d given`: d when given is empty.
func tplDefault(cc callCtx) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	d, given := cc.args[0], cc.args[1]
	if d.typ != given.typ || d.typ == tplTime {
		return tplVal{}, cc.c.unsupported(cc.n, "default over values of different types")
	}
	return tplVal{typ: d.typ, expr: fnCall(chplan.FnIf, truth(given), given.use(), d.use())}, nil
}

// templateRegex compiles a constant pattern for regexReplaceAll / count,
// refusing one that can match the empty string: Go and ClickHouse place
// empty matches differently.
func templateRegex(cc callCtx, i int) (*regexp.Regexp, string, error) {
	pattern, err := cc.constStr(i, "regular expression")
	if err != nil {
		return nil, "", err
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		loc, _ := cc.c.tree.ErrorContext(cc.n)
		return nil, "", cc.c.kind.wrap(fmt.Sprintf("template: %s: error calling %s: %s", loc, cc.name, err))
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil || minMatchLen(parsed.Simplify()) == 0 {
		return nil, "", cc.c.unsupported(cc.nodes[i], "a regular expression that matches the empty string in "+cc.name)
	}
	if readsAnyCharNotNL(parsed) {
		// Go's `.` stops at a newline; ClickHouse's does not unless told.
		pattern = "(?-s)" + pattern
	}
	return re, pattern, nil
}

// readsAnyCharNotNL reports whether re contains a `.` that, under Go's
// default flags, does not match a newline.
func readsAnyCharNotNL(re *syntax.Regexp) bool {
	if re.Op == syntax.OpAnyCharNotNL {
		return true
	}
	for _, sub := range re.Sub {
		if readsAnyCharNotNL(sub) {
			return true
		}
	}
	return false
}

// minMatchLen is the length of the shortest text re matches.
func minMatchLen(re *syntax.Regexp) int {
	switch re.Op {
	case syntax.OpLiteral:
		n := 0
		for _, r := range re.Rune {
			n += utf8.RuneLen(r)
		}
		return n
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return 1
	case syntax.OpCapture:
		return minMatchLen(re.Sub[0])
	case syntax.OpPlus:
		return minMatchLen(re.Sub[0])
	case syntax.OpRepeat:
		return re.Min * minMatchLen(re.Sub[0])
	case syntax.OpConcat:
		n := 0
		for _, s := range re.Sub {
			n += minMatchLen(s)
		}
		return n
	case syntax.OpAlternate:
		n := -1
		for _, s := range re.Sub {
			if m := minMatchLen(s); n < 0 || m < n {
				n = m
			}
		}
		return max(n, 0)
	}
	return 0
}

// maxReplacementGroup is the highest group ClickHouse's replacement
// syntax (`\0` … `\9`) can reference.
const maxReplacementGroup = 9

// tplRegexReplace lowers regexReplaceAll / regexReplaceAllLiteral. The
// replacement is translated from Go's `$1` / `${name}` expansion to
// ClickHouse's `\1`; a literal replacement has its backslashes escaped.
func tplRegexReplace(cc callCtx, literal bool) (tplVal, error) {
	if err := cc.arity(3); err != nil {
		return tplVal{}, err
	}
	re, pattern, err := templateRegex(cc, 0)
	if err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(1)
	if err != nil {
		return tplVal{}, err
	}
	repl, err := cc.constStr(2, "replacement")
	if err != nil {
		return tplVal{}, err
	}
	chRepl := strings.ReplaceAll(repl, `\`, `\\`)
	if !literal {
		chRepl, err = goExpandToClickHouse(re, repl)
		if err != nil {
			return tplVal{}, cc.c.unsupported(cc.nodes[2], err.Error())
		}
	}
	return strVal(fnCall(chplan.FnRegexReplaceAll, s, &chplan.LitString{V: pattern}, &chplan.LitString{V: chRepl})), nil
}

// goExpandToClickHouse rewrites a Go regexp replacement template into
// ClickHouse's replacement syntax: `$n` / `${n}` / `$name` / `${name}` as
// `\n`, `$$` as `$`, a `$` that starts no reference as itself, and every
// literal backslash doubled. A reference to a group that does not exist
// expands to nothing, as it does in Go.
func goExpandToClickHouse(re *regexp.Regexp, tmpl string) (string, error) {
	var out strings.Builder
	for len(tmpl) > 0 {
		i := strings.IndexAny(tmpl, `$\`)
		if i < 0 {
			out.WriteString(tmpl)
			break
		}
		out.WriteString(tmpl[:i])
		if tmpl[i] == '\\' {
			out.WriteString(`\\`)
			tmpl = tmpl[i+1:]
			continue
		}
		tmpl = tmpl[i:]
		if len(tmpl) > 1 && tmpl[1] == '$' {
			out.WriteByte('$')
			tmpl = tmpl[2:]
			continue
		}
		name, rest, ok := extractGoGroupRef(tmpl)
		if !ok {
			out.WriteByte('$')
			tmpl = tmpl[1:]
			continue
		}
		tmpl = rest
		idx := -1
		if n, err := strconv.Atoi(name); err == nil && n >= 0 && isAllDigits(name) {
			idx = n
		} else {
			idx = re.SubexpIndex(name)
		}
		if idx < 0 || idx > re.NumSubexp() {
			continue
		}
		if idx > maxReplacementGroup {
			return "", fmt.Errorf("a replacement referencing group %d", idx)
		}
		out.WriteString(`\` + strconv.Itoa(idx))
	}
	return out.String(), nil
}

// extractGoGroupRef reads the `$name` or `${name}` at the start of s, by
// Go's rule: a name is the longest run of letters, digits and
// underscores.
func extractGoGroupRef(s string) (name, rest string, ok bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", "", false
	}
	braced := s[1] == '{'
	i := 1
	if braced {
		i = 2
	}
	j := i
	for j < len(s) {
		r, size := utf8.DecodeRuneInString(s[j:])
		if !isGroupNameRune(r) {
			break
		}
		j += size
	}
	if j == i {
		return "", "", false
	}
	name = s[i:j]
	if braced {
		if j >= len(s) || s[j] != '}' {
			return "", "", false
		}
		j++
	}
	return name, s[j:], true
}

func isGroupNameRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// tplCount lowers `count regex s`: the number of non-overlapping matches.
func tplCount(cc callCtx) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	_, pattern, err := templateRegex(cc, 0)
	if err != nil {
		return tplVal{}, err
	}
	s, err := cc.str(1)
	if err != nil {
		return tplVal{}, err
	}
	return intVal(fnCall(chplan.FnToInt64, fnCall(chplan.FnCountMatches, s, &chplan.LitString{V: pattern}))), nil
}

// tplIntArith lowers sprig's add / sub / mul / div / mod over integer
// operands. A divisor must be a non-zero constant: a zero divisor fails
// the reference's execution.
func tplIntArith(cc callCtx, op chplan.BinaryOp) (tplVal, error) {
	switch {
	case op == chplan.OpAdd && len(cc.args) == 0:
		// sprig's add sums any number of operands, none included.
		return intVal(&chplan.LitInt{V: 0}), nil
	case op == chplan.OpAdd:
	case op == chplan.OpMul:
		// sprig's mul takes one or more operands.
		if len(cc.args) == 0 {
			return tplVal{}, cc.arity(1)
		}
	default:
		if err := cc.arity(2); err != nil {
			return tplVal{}, err
		}
	}
	for i, a := range cc.args {
		if a.typ != tplInt {
			return tplVal{}, cc.c.unsupported(cc.nodes[i], fmt.Sprintf("%s over a %s", cc.name, a.typ))
		}
	}
	if op == chplan.OpDiv || op == chplan.OpMod {
		d, err := cc.constInt(1)
		if err != nil {
			return tplVal{}, err
		}
		if d == 0 || d == -1 {
			// A zero divisor fails the reference's execution, and
			// MinInt64 / -1 wraps in Go where ClickHouse raises.
			return tplVal{}, cc.c.unsupported(cc.nodes[1], fmt.Sprintf("a divisor of %d in %s", d, cc.name))
		}
		fn := chplan.FnIntDiv
		if op == chplan.OpMod {
			fn = chplan.FnModulo
		}
		return intVal(fnCall(fn, cc.args[0].use(), cc.args[1].use())), nil
	}
	out := cc.args[0].use()
	for _, a := range cc.args[1:] {
		out = &chplan.Binary{Op: op, Left: out, Right: a.use()}
	}
	return intVal(fnCall(chplan.FnToInt64, out)), nil
}

// tplIntExtreme lowers sprig's max / min over integer operands.
func tplIntExtreme(cc callCtx, fn chplan.Fn) (tplVal, error) {
	if len(cc.args) == 0 {
		return tplVal{}, cc.arity(1)
	}
	args := make([]chplan.Expr, len(cc.args))
	for i, a := range cc.args {
		if a.typ != tplInt {
			return tplVal{}, cc.c.unsupported(cc.nodes[i], fmt.Sprintf("%s over a %s", cc.name, a.typ))
		}
		args[i] = a.use()
	}
	if len(args) == 1 {
		return intVal(args[0]), nil
	}
	return intVal(fnCall(fn, args...)), nil
}

// Nanoseconds per unit of the epoch functions.
const (
	nanosPerMillisecond = int64(1_000_000)
)

// timeArg checks argument i is a time value.
func (cc callCtx) timeArg(i int) (chplan.Expr, error) {
	if cc.args[i].typ != tplTime {
		return nil, cc.c.unsupported(cc.nodes[i], fmt.Sprintf("%s over a %s", cc.name, cc.args[i].typ))
	}
	return cc.args[i].use(), nil
}

// tplEpoch lowers unixEpoch / unixEpochMillis / unixEpochNanos: the
// time's Unix count of the unit, as a decimal string.
func tplEpoch(cc callCtx, unitNanos int64) (tplVal, error) {
	if err := cc.arity(1); err != nil {
		return tplVal{}, err
	}
	t, err := cc.timeArg(0)
	if err != nil {
		return tplVal{}, err
	}
	nanos := fnCall(chplan.FnToUnixNanos, t)
	if unitNanos == 1 {
		return strVal(fnCall(chplan.FnToString, nanos)), nil
	}
	return strVal(fnCall(chplan.FnToString, fnCall(chplan.FnIntDiv, nanos, &chplan.LitInt{V: unitNanos}))), nil
}

// tplDate lowers sprig's `date layout t` for a constant layout over a time.
func tplDate(cc callCtx) (tplVal, error) {
	if err := cc.arity(2); err != nil {
		return tplVal{}, err
	}
	layout, err := cc.constStr(0, "layout")
	if err != nil {
		return tplVal{}, err
	}
	t, err := cc.timeArg(1)
	if err != nil {
		return tplVal{}, err
	}
	out, err := goTimeLayout(layout, t)
	if err != nil {
		return tplVal{}, cc.c.unsupported(cc.nodes[0], err.Error())
	}
	return strVal(out), nil
}
