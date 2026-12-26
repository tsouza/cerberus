package logql

import (
	"fmt"
	"text/template/parse"

	"github.com/tsouza/cerberus/internal/chplan"
)

// paramKind is the Go type of one parameter of a template function, which
// decides how text/template evaluates the argument passed to it: a
// literal is checked against the parameter's kind, any other value must
// be assignable to it, and an `interface{}` parameter takes either as it
// comes.
type paramKind int

const (
	paramString paramKind = iota
	paramInt
	paramFloat
	paramTime
	paramAny
)

// goType is the parameter type's Go spelling, as text/template's errors
// name it.
func (p paramKind) goType() string {
	switch p {
	case paramInt:
		return "int"
	case paramFloat:
		return "float64"
	case paramTime:
		return "time.Time"
	case paramAny:
		return "interface {}"
	case paramDuration:
		return "time.Duration"
	}
	return "string"
}

// accepts reports whether a value of type t is assignable to the
// parameter.
func (p paramKind) accepts(t tplType) bool {
	switch p {
	case paramString:
		return t == tplString
	case paramInt:
		return t == tplInt
	case paramFloat:
		return t == tplFloat
	case paramTime:
		return t == tplTime
	case paramDuration:
		return false
	}
	return true
}

// tplSig is a template function's parameter list: params, the last of
// which repeats when variadic.
type tplSig struct {
	params   []paramKind
	variadic bool
}

func sig(params ...paramKind) tplSig { return tplSig{params: params} }

func variadicSig(params ...paramKind) tplSig { return tplSig{params: params, variadic: true} }

// templateSigs are the Go signatures of every template function: the
// reference's helpers, the sprig functions it allows, and text/template's
// builtins.
var templateSigs = func() map[string]tplSig {
	s, i, a, t, f := paramString, paramInt, paramAny, paramTime, paramFloat
	sigs := map[string]tplSig{
		templateLineFunc: sig(), templateTimestampFunc: sig(),
		"Replace":         sig(s, s, s, i),
		"regexReplaceAll": sig(s, s, s), "regexReplaceAllLiteral": sig(s, s, s),
		"replace": sig(s, s, s), "toDateInZone": sig(s, s, s),
		"substr":          sig(i, i, s),
		"unixEpochMillis": sig(t), "unixEpochNanos": sig(t), "unixEpoch": sig(t),
		"int": sig(a), "float64": sig(a), "ceil": sig(a), "floor": sig(a),
		"add": variadicSig(a), "addf": variadicSig(a),
		"sub": sig(a, a), "div": sig(a, a), "mod": sig(a, a),
		"round": variadicSig(a, i, f),
		"date":  sig(s, a), "toDate": sig(s, s), "now": sig(),
		// text/template builtins.
		"not": sig(a), "len": sig(a),
		"ne": sig(a, a), "lt": sig(a, a), "le": sig(a, a), "gt": sig(a, a), "ge": sig(a, a),
		"print": variadicSig(a), "println": variadicSig(a), "printf": variadicSig(s, a),
		"html": variadicSig(a), "js": variadicSig(a), "urlquery": variadicSig(a),
	}
	for _, n := range []string{
		"ToLower", "ToUpper", "TrimSpace", "lower", "upper", "title", "trim",
		"urldecode", "urlencode", "b64enc", "b64dec", "bytes", "duration",
		"duration_seconds", "unixToTime", "fromJson",
	} {
		sigs[n] = sig(s)
	}
	for _, n := range []string{
		"Trim", "TrimLeft", "TrimRight", "TrimPrefix", "TrimSuffix", "trimAll",
		"trimSuffix", "trimPrefix", "contains", "hasPrefix", "hasSuffix", "count", "toDate",
	} {
		sigs[n] = sig(s, s)
	}
	for _, n := range []string{"alignLeft", "alignRight", "trunc", "indent", "nindent", "repeat"} {
		sigs[n] = sig(i, s)
	}
	for _, n := range []string{
		"mul", "subf", "mulf", "divf", "max", "min", "maxf", "minf", "default",
		"and", "or", "index", "slice", "eq", "call",
	} {
		sigs[n] = variadicSig(a, a)
	}
	return sigs
}()

// callCtx carries one call's arguments, each already checked against its
// parameter, with their source nodes (the call's node for the piped final
// argument).
type callCtx struct {
	c     *templateCompiler
	n     parse.Node
	name  string
	args  []tplVal
	nodes []parse.Node
}

// errPrefix is the text a failing call's error starts with.
func (cc callCtx) errPrefix() string {
	return cc.c.execPrefix(cc.n) + "error calling " + cc.name + ": "
}

// failWhen returns v with the call failing, with the error text msg
// (after the call's prefix), on the rows where cond holds.
func (cc callCtx) failWhen(v tplVal, cond, msg chplan.Expr) tplVal {
	v.marks = append(v.marks, tplMark{cond: cond, msg: concatParts([]chplan.Expr{&chplan.LitString{V: cc.errPrefix()}, msg})})
	return v
}

// failWith returns v with the call failing on the rows where msg, an
// error text that is empty where the call succeeds, is not empty.
func (cc callCtx) failWith(v tplVal, msg chplan.Expr) tplVal {
	prefix := cc.errPrefix()
	v.marks = append(v.marks, tplMark{msg: cc.c.let(msg, func(m chplan.Expr) chplan.Expr {
		return fnCall(chplan.FnIf, bin(chplan.OpEq, cl(m), lit("")), lit(""), concatParts([]chplan.Expr{lit(prefix), cl(m)}))
	})})
	return v
}

// failAlways is the call failing on every row with msg.
func (cc callCtx) failAlways(msg string) tplVal {
	v := cc.failWhen(strVal(&chplan.LitString{V: ""}), &chplan.LitBool{V: true}, &chplan.LitString{V: msg})
	v.dead = true
	return v
}

// constStr returns argument i when the template fixes it.
func (cc callCtx) constStr(i int, what string) (string, error) {
	if cc.args[i].k == nil || cc.args[i].typ != tplString {
		return "", cc.c.unsupported(cc.nodes[i], fmt.Sprintf("a %s computed per row in %s", what, cc.name))
	}
	return cc.args[i].k.s, nil
}

// constInt returns integer argument i when the template fixes it.
func (cc callCtx) constInt(i int) (int64, error) {
	if cc.args[i].k == nil || !cc.args[i].typ.isInteger() {
		return 0, cc.c.unsupported(cc.nodes[i], "an integer computed per row in "+cc.name)
	}
	return cc.args[i].k.i, nil
}

func (cc callCtx) arg(i int) chplan.Expr { return cc.args[i].use() }

// callFunc evaluates a call of the function id names: the arity check,
// each argument in order, the piped final argument's type check, then
// the call itself.
func (c *templateCompiler) callFunc(id *parse.IdentifierNode, callNode parse.Node, argNodes []parse.Node, dot tplDot, final *tplVal) (tplVal, error) {
	c.at(id)
	name := id.Ident
	s, ok := templateSigs[name]
	if !ok {
		return tplVal{}, c.unsupported(id, fmt.Sprintf("function %q", name))
	}
	numIn := len(argNodes)
	if final != nil {
		numIn++
	}
	if s.variadic {
		numFixed := len(s.params) - 1
		if numIn < numFixed {
			return c.fail(fmt.Sprintf("wrong number of args for %s: want at least %d got %d", name, numFixed, len(argNodes))), nil
		}
	} else if numIn != len(s.params) {
		return c.fail(fmt.Sprintf("wrong number of args for %s: want %d got %d", name, len(s.params), numIn)), nil
	}
	// The last parameter of a variadic function takes every argument past
	// it; the arity check leaves any other function none.
	kindOf := func(i int) paramKind { return s.params[min(i, len(s.params)-1)] }
	if name == "and" || name == "or" {
		return c.andOr(name == "and", argNodes, dot, final)
	}
	var marks []tplMark
	args := make([]tplVal, 0, numIn)
	nodes := make([]parse.Node, 0, numIn)
	for i, n := range argNodes {
		v, err := c.evalArg(n, kindOf(i), dot)
		if err != nil {
			return tplVal{}, err
		}
		marks = append(marks, v.marks...)
		if v.dead {
			return tplVal{typ: tplString, expr: &chplan.LitString{V: ""}, marks: marks, dead: true}, nil
		}
		args = append(args, v.bare())
		nodes = append(nodes, n)
	}
	if final != nil {
		v := c.validateType(*final, kindOf(len(args)))
		marks = append(marks, v.marks...)
		if v.dead {
			return tplVal{typ: tplString, expr: &chplan.LitString{V: ""}, marks: marks, dead: true}, nil
		}
		args = append(args, v.bare())
		nodes = append(nodes, callNode)
	}
	h, ok := templateHandlers[name]
	if !ok {
		return tplVal{}, c.unsupported(id, fmt.Sprintf("function %q", name))
	}
	out, err := h(callCtx{c: c, n: callNode, name: name, args: args, nodes: nodes})
	if err != nil {
		return tplVal{}, err
	}
	out.marks = append(marks, out.marks...)
	return out, nil
}

// validateType checks a computed value against the parameter it is
// passed to, failing as text/template does when it is not assignable.
func (c *templateCompiler) validateType(v tplVal, kind paramKind) tplVal {
	if v.dead || kind.accepts(v.typ) {
		return v
	}
	f := c.fail(fmt.Sprintf("wrong type for value; expected %s; got %s", kind.goType(), v.typ))
	f.marks = append(append([]tplMark{}, v.marks...), f.marks...)
	return f
}

// evalArg evaluates the argument node n passed to a parameter of kind.
func (c *templateCompiler) evalArg(n parse.Node, kind paramKind, dot tplDot) (tplVal, error) {
	c.at(n)
	var v tplVal
	var err error
	switch n := n.(type) {
	case *parse.DotNode:
		v, err = c.dotValue(n, dot)
	case *parse.NilNode:
		// nil is assignable to an interface{} parameter only.
		if kind == paramAny {
			return nilVal(), nil
		}
		return c.fail("cannot assign nil to " + kind.goType()), nil
	case *parse.FieldNode:
		v, err = c.fieldNode(n, dot, []parse.Node{n}, nil)
	case *parse.VariableNode:
		v, err = c.variableNode(n, dot, nil, nil)
	case *parse.PipeNode:
		v, err = c.subPipe(n, dot)
	case *parse.IdentifierNode:
		v, err = c.callFunc(n, n, nil, dot, nil)
	case *parse.ChainNode:
		v, err = c.chainNode(n, dot, nil, nil)
	default:
		return c.literalArg(n, kind)
	}
	if err != nil {
		return tplVal{}, err
	}
	return c.validateType(v, kind), nil
}

// literalArg evaluates a literal passed to a parameter of kind.
func (c *templateCompiler) literalArg(n parse.Node, kind paramKind) (tplVal, error) {
	switch kind {
	case paramString:
		if s, ok := n.(*parse.StringNode); ok {
			return strConst(s.Text), nil
		}
		return c.fail(fmt.Sprintf("expected string; found %s", n)), nil
	case paramInt, paramDuration:
		if num, ok := n.(*parse.NumberNode); ok && num.IsInt {
			return intConst(num.Int64), nil
		}
		return c.fail(fmt.Sprintf("expected integer; found %s", n)), nil
	case paramFloat:
		if num, ok := n.(*parse.NumberNode); ok && num.IsFloat {
			return floatConst(num.Float64), nil
		}
		return c.fail(fmt.Sprintf("expected float; found %s", n)), nil
	case paramTime:
		return c.fail(fmt.Sprintf("can't handle %s for arg of type time.Time", n)), nil
	}
	switch n := n.(type) {
	case *parse.BoolNode:
		return boolConst(n.True), nil
	case *parse.NumberNode:
		return c.idealConstant(n)
	case *parse.StringNode:
		return strConst(n.Text), nil
	}
	return tplVal{}, c.unsupported(n, fmt.Sprintf("operand %s", n))
}

// andOr lowers `and` / `or`, which evaluate their arguments lazily: the
// first argument that decides the result (false for and, true for or) is
// the result, and the arguments after it are never evaluated; otherwise
// the last argument is. All arguments must share a type, so the result
// has one.
func (c *templateCompiler) andOr(isAnd bool, argNodes []parse.Node, dot tplDot, final *tplVal) (tplVal, error) {
	vals := make([]tplVal, 0, len(argNodes)+1)
	for _, n := range argNodes {
		v, err := c.evalArg(n, paramAny, dot)
		if err != nil {
			return tplVal{}, err
		}
		vals = append(vals, v)
		if v.dead {
			break
		}
	}
	if final != nil && !vals[len(vals)-1].dead {
		vals = append(vals, *final)
	}
	typ := vals[0].typ
	for i, v := range vals {
		if v.typ != typ && !v.dead {
			return tplVal{}, c.unsupported(argNodes[min(i, len(argNodes)-1)], "and/or over values of different types")
		}
	}
	// reached is the condition that execution evaluates vals[i]: every
	// argument before it failed to decide.
	var marks []tplMark
	var reached chplan.Expr
	args := make([]chplan.Expr, 0, 2*len(vals))
	for i, v := range vals {
		if reached == nil {
			marks = append(marks, v.marks...)
		} else {
			marks = append(marks, gateMarks(v.marks, reached)...)
		}
		if v.dead {
			if reached == nil {
				return tplVal{typ: typ, expr: &chplan.LitString{V: ""}, marks: marks, dead: true}, nil
			}
			// Execution fails unless an earlier argument decided, so the
			// fallback value is never read.
			args = append(args, chplan.CloneExpr(args[1]))
			return tplVal{typ: typ, expr: fnCall(chplan.FnMultiIf, args...), marks: marks}, nil
		}
		if i == len(vals)-1 {
			break
		}
		undecided := truth(v)
		if !isAnd {
			undecided = notExpr(undecided)
		}
		args = append(args, notExpr(chplan.CloneExpr(undecided)), v.use())
		if reached == nil {
			reached = undecided
		} else {
			reached = chplan.AllOf(reached, undecided)
		}
	}
	last := vals[len(vals)-1].use()
	if len(args) == 0 {
		return tplVal{typ: typ, expr: last, marks: marks}, nil
	}
	args = append(args, last)
	return tplVal{typ: typ, expr: fnCall(chplan.FnMultiIf, args...), marks: marks}, nil
}
