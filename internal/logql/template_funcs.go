package logql

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"text/template/parse"
	"unicode"
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/chplan"
)

type templateFunc func(cc callCtx) (tplVal, error)

// templateHandlers lowers each template function: the reference's own,
// its allowed sprig functions, and text/template's builtins. A call
// reaches its handler with every argument checked against the function's
// signature ([templateSigs]).
var templateHandlers map[string]templateFunc

func init() {
	templateHandlers = map[string]templateFunc{
		templateLineFunc: func(cc callCtx) (tplVal, error) {
			return strVal(chplan.CloneExpr(cc.c.row.line)), nil
		},
		templateTimestampFunc: func(cc callCtx) (tplVal, error) {
			return timeFromNanos(fnCall(chplan.FnToUnixNanos, chplan.CloneExpr(cc.c.row.ts))), nil
		},
		"not":      func(cc callCtx) (tplVal, error) { return boolVal(notExpr(truth(cc.args[0]))), nil },
		"len":      tplLen,
		"eq":       tplEq,
		"ne":       func(cc callCtx) (tplVal, error) { return tplOrdered(cc, cmpNe) },
		"lt":       func(cc callCtx) (tplVal, error) { return tplOrdered(cc, cmpLt) },
		"le":       func(cc callCtx) (tplVal, error) { return tplOrdered(cc, cmpLe) },
		"gt":       func(cc callCtx) (tplVal, error) { return tplOrdered(cc, cmpGt) },
		"ge":       func(cc callCtx) (tplVal, error) { return tplOrdered(cc, cmpGe) },
		"print":    func(cc callCtx) (tplVal, error) { return tplPrint(cc, false) },
		"println":  func(cc callCtx) (tplVal, error) { return tplPrint(cc, true) },
		"printf":   tplPrintf,
		"html":     tplHTML,
		"js":       tplJS,
		"urlquery": tplURLQuery,
		"index":    tplIndex,
		"slice":    tplSlice,
		"call":     tplCall,

		"ToLower":    func(cc callCtx) (tplVal, error) { return tplCase(cc, goLowerTable) },
		"lower":      func(cc callCtx) (tplVal, error) { return tplCase(cc, goLowerTable) },
		"ToUpper":    func(cc callCtx) (tplVal, error) { return tplCase(cc, goUpperTable) },
		"upper":      func(cc callCtx) (tplVal, error) { return tplCase(cc, goUpperTable) },
		"title":      tplTitle,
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
		"b64dec":     tplB64dec,
		"urlencode":  tplURLEncode,
		"urldecode":  tplURLDecode,
		"substr":     tplSubstr,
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
		"count":            tplCount,
		"int":              tplToInt,
		"float64":          tplToFloat,
		"add":              func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpAdd) },
		"sub":              func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpSub) },
		"mul":              func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpMul) },
		"div":              func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpDiv) },
		"mod":              func(cc callCtx) (tplVal, error) { return tplIntArith(cc, chplan.OpMod) },
		"max":              func(cc callCtx) (tplVal, error) { return tplIntExtreme(cc, chplan.FnGreatest) },
		"min":              func(cc callCtx) (tplVal, error) { return tplIntExtreme(cc, chplan.FnLeast) },
		"maxf":             tplFloatExtreme(true),
		"minf":             tplFloatExtreme(false),
		"ceil":             tplFloatRound(chplan.FnCeil),
		"floor":            tplFloatRound(chplan.FnFloor),
		"round":            tplRound,
		"unixEpoch":        func(cc callCtx) (tplVal, error) { return tplEpoch(cc, nanosPerSecond) },
		"unixEpochMillis":  func(cc callCtx) (tplVal, error) { return tplEpoch(cc, nanosPerMillisecond) },
		"unixEpochNanos":   func(cc callCtx) (tplVal, error) { return tplEpoch(cc, 1) },
		"date":             tplDate,
		"unixToTime":       tplUnixToTime,
		"toDate":           tplToDate,
		"toDateInZone":     tplToDateInZone,
		"bytes":            tplBytes,
		"duration":         tplDuration,
		"duration_seconds": tplDuration,
	}
}

// tplDefault lowers sprig's `default d given…`: d when there is no given
// or the first is empty, else the first given. The two must share a type
// so the result has one.
func tplDefault(cc callCtx) (tplVal, error) {
	d := cc.args[0]
	if len(cc.args) == 1 {
		return d, nil
	}
	given := cc.args[1]
	if given.typ == tplNil {
		// sprig's empty holds for nil.
		return d, nil
	}
	if d.typ != given.typ {
		return tplVal{}, cc.c.unsupported(cc.n, "default over values of different types")
	}
	return tplVal{typ: d.typ, expr: fnCall(chplan.FnIf, truth(given), given.use(), d.use())}, nil
}

// tplLen lowers len: a string's length in bytes. Nothing else the walk
// produces has a length.
func tplLen(cc callCtx) (tplVal, error) {
	a := cc.args[0]
	switch a.typ {
	case tplNil:
		// length's own error message reads the type of the invalid value,
		// which panics in reflect.
		return cc.failAlways("reflect: call of reflect.Value.Type on zero Value"), nil
	case tplString:
	default:
		return cc.failAlways("len of type " + a.typ.String()), nil
	}
	return intVal(byteLen(a.use())), nil
}

// comparison kinds, as text/template's basicKind classifies values.
type cmpKind int

const (
	kindInvalid cmpKind = iota
	kindBool
	kindInt
	kindUint
	kindFloat
	kindString
)

func basicKind(t tplType) cmpKind {
	switch t {
	case tplBool:
		return kindBool
	case tplInt, tplInt64, tplMonth, tplWeekday:
		return kindInt
	case tplUint8:
		return kindUint
	case tplFloat:
		return kindFloat
	case tplString:
		return kindString
	}
	return kindInvalid
}

// errBadComparisonType is text/template's error for an unordered kind.
const errBadComparisonType = "invalid type for comparison"

func incompatible(a, b tplType) string {
	return fmt.Sprintf("incompatible types for comparison: %s and %s", a, b)
}

// equalExpr is the equality text/template's eq computes between a and b,
// whose kinds match or are an int and a uint. Two time.Time values the
// walk produces share the local zone and carry no monotonic reading, so
// Go's struct equality is equality of the instant.
func equalExpr(a, b tplVal) chplan.Expr {
	ka, kb := basicKind(a.typ), basicKind(b.typ)
	switch {
	case ka == kindInt && kb == kindUint:
		return chplan.AllOf(bin(chplan.OpGe, a.use(), i64(0)), bin(chplan.OpEq, a.use(), fnCall(chplan.FnToInt64, b.use())))
	case ka == kindUint && kb == kindInt:
		return chplan.AllOf(bin(chplan.OpGe, b.use(), i64(0)), bin(chplan.OpEq, fnCall(chplan.FnToInt64, a.use()), b.use()))
	}
	return bin(chplan.OpEq, a.use(), b.use())
}

// nilEquality is eq's verdict on a and b when either is nil: equal when
// both are, unequal otherwise, never an error.
func nilEquality(a, b tplVal) (chplan.Expr, bool) {
	if a.typ != tplNil && b.typ != tplNil {
		return nil, false
	}
	return &chplan.LitBool{V: a.typ == b.typ}, true
}

// tplEq lowers `eq a b c…`: a equals any of b, c, …, compared in order,
// stopping at the first equal one. An operand of a kind a cannot be
// compared with fails the call when execution reaches it.
func tplEq(cc callCtx) (tplVal, error) {
	if len(cc.args) == 1 {
		return cc.failAlways("missing argument for comparison"), nil
	}
	a := cc.args[0]
	var out chplan.Expr
	var marks []tplMark
	for _, b := range cc.args[1:] {
		if eq, ok := nilEquality(a, b); ok {
			out = orExpr(out, eq)
			continue
		}
		ka, kb := basicKind(a.typ), basicKind(b.typ)
		comparable := ka == kb || (ka == kindInt && kb == kindUint) || (ka == kindUint && kb == kindInt)
		if !comparable {
			v := boolVal(&chplan.LitBool{V: false})
			if out != nil {
				v.expr = out
			}
			reached := chplan.Expr(&chplan.LitBool{V: true})
			if out != nil {
				reached = notExpr(cl(out))
			}
			v = cc.failWhen(v, reached, lit(incompatible(a.typ, b.typ)))
			v.marks = append(marks, v.marks...)
			v.dead = out == nil
			return v, nil
		}
		if a.typ == tplTime && (!a.plainZone || !b.plainZone) {
			// A fixed zone a parse made is a fresh *time.Location, which
			// Go's struct equality compares by pointer.
			return tplVal{}, cc.c.unsupported(cc.n, "comparing a time.Time that may carry a parsed zone")
		}
		eq := equalExpr(a, b)
		if out == nil {
			out = eq
			continue
		}
		out = bin(chplan.OpOr, out, eq)
	}
	return tplVal{typ: tplBool, expr: out, marks: marks}, nil
}

// The ordered comparisons text/template defines over lt and eq.
type cmpOp int

const (
	cmpNe cmpOp = iota
	cmpLt
	cmpLe
	cmpGt
	cmpGe
)

// tplOrdered lowers ne / lt / le / gt / ge. ne is not eq; lt fails for a
// time.Time or a bool operand and for kinds it cannot compare; le is lt or
// eq, gt not le, ge not lt.
func tplOrdered(cc callCtx, op cmpOp) (tplVal, error) {
	a, b := cc.args[0], cc.args[1]
	ka, kb := basicKind(a.typ), basicKind(b.typ)
	mixedInts := (ka == kindInt && kb == kindUint) || (ka == kindUint && kb == kindInt)
	if op == cmpNe {
		if eq, ok := nilEquality(a, b); ok {
			return boolVal(notExpr(eq)), nil
		}
		if ka != kb && !mixedInts {
			return cc.failAlways(incompatible(a.typ, b.typ)), nil
		}
		if a.typ == tplTime && (!a.plainZone || !b.plainZone) {
			return tplVal{}, cc.c.unsupported(cc.n, "comparing a time.Time that may carry a parsed zone")
		}
		return boolVal(notExpr(equalExpr(a, b))), nil
	}
	switch {
	case ka == kindInvalid || kb == kindInvalid:
		return cc.failAlways(errBadComparisonType), nil
	case ka != kb && !mixedInts:
		return cc.failAlways(incompatible(a.typ, b.typ)), nil
	case ka == kindBool:
		return cc.failAlways(errBadComparisonType), nil
	}
	l, r := a.use(), b.use()
	if mixedInts {
		l, r = fnCall(chplan.FnToInt64, l), fnCall(chplan.FnToInt64, r)
	}
	less := bin(chplan.OpLt, l, r)
	lessEq := func() chplan.Expr { return bin(chplan.OpOr, cl(less), equalExpr(a, b)) }
	switch op {
	case cmpLt:
		return boolVal(less), nil
	case cmpLe:
		return boolVal(lessEq()), nil
	case cmpGt:
		return boolVal(notExpr(lessEq())), nil
	}
	return boolVal(notExpr(less)), nil
}

// printed renders a value as fmt.Sprint renders one operand: nil as
// "<nil>".
func printed(cc callCtx, i int) (chplan.Expr, error) {
	if cc.args[i].typ == tplNil {
		return lit("<nil>"), nil
	}
	return cc.c.print(cc.nodes[i], cc.args[i])
}

// sprint is fmt.Sprint of the call's arguments: a space between two
// operands when neither is a string; with ln, fmt.Sprintln's space between
// every operand and a trailing newline.
func sprint(cc callCtx, ln bool) (chplan.Expr, error) {
	parts := make([]chplan.Expr, 0, 2*len(cc.args)+1)
	for i := range cc.args {
		if i > 0 && (ln || (cc.args[i-1].typ != tplString && cc.args[i].typ != tplString)) {
			parts = append(parts, lit(" "))
		}
		p, err := printed(cc, i)
		if err != nil {
			return nil, err
		}
		parts = append(parts, p)
	}
	if ln {
		parts = append(parts, lit("\n"))
	}
	return concatParts(parts), nil
}

func tplPrint(cc callCtx, ln bool) (tplVal, error) {
	s, err := sprint(cc, ln)
	if err != nil {
		return tplVal{}, err
	}
	return strVal(s), nil
}

// evalArgs is text/template's rendering of the escapers' arguments: a
// single string as itself, anything else as fmt.Sprint renders it, a nil
// argument read as the "<no value>" text/template prints for it.
func evalArgs(cc callCtx) (chplan.Expr, error) {
	if len(cc.args) == 1 && cc.args[0].typ == tplString {
		return cc.arg(0), nil
	}
	args := make([]tplVal, len(cc.args))
	for i, a := range cc.args {
		if a.typ == tplNil {
			a = strConst("<no value>")
		}
		args[i] = a
	}
	cc.args = args
	return sprint(cc, false)
}

// htmlEscapes are text/template's HTML escapes, applied in an order no
// escape's output is escaped again.
var htmlEscapes = []struct{ from, to string }{
	{"&", "&amp;"}, {"\x00", "�"}, {`"`, "&#34;"}, {"'", "&#39;"}, {"<", "&lt;"}, {">", "&gt;"},
}

// tplHTML lowers html, template.HTMLEscapeString of the arguments.
func tplHTML(cc callCtx) (tplVal, error) {
	s, err := evalArgs(cc)
	if err != nil {
		return tplVal{}, err
	}
	for _, e := range htmlEscapes {
		s = fnCall(chplan.FnReplaceAll, s, lit(e.from), lit(e.to))
	}
	return strVal(s), nil
}

// jsEscapes are template.JSEscape's escapes of ASCII bytes other than
// control bytes.
var jsEscapes = []struct{ from, to string }{
	{`\`, `\\`}, {"'", `\'`}, {`"`, `\"`}, {"<", "\\u003C"}, {">", "\\u003E"}, {"&", "\\u0026"}, {"=", "\\u003D"},
}

// tplJS lowers js, template.JSEscapeString of the arguments: the ASCII
// escapes of [jsEscapes], a control byte as `\u00NN`, a non-ASCII rune
// strconv.IsPrint rejects as `\uNNNN`, and every other rune — a byte the
// decoder reads as invalid included — as itself.
func tplJS(cc callCtx) (tplVal, error) {
	c := cc.c
	s, err := evalArgs(cc)
	if err != nil {
		return tplVal{}, err
	}
	r := c.fresh()
	ref := func() chplan.Expr { return &chplan.BareIdent{Name: r} }
	args := make([]chplan.Expr, 0, 2*len(jsEscapes)+5)
	for _, e := range jsEscapes {
		args = append(args, bin(chplan.OpEq, ref(), lit(e.from)), lit(e.to))
	}
	isByte := bin(chplan.OpEq, fnCall(chplan.FnLength, ref()), &chplan.LitInt{V: 1})
	upperHex := func(e chplan.Expr, digits int64) chplan.Expr {
		return padLeft(fnCall(chplan.FnRegexReplaceFirst, fnCall(chplan.FnHex, e), lit("^0+"), lit("")), i64(digits), "0")
	}
	args = append(args,
		chplan.AllOf(isByte, bin(chplan.OpLt, fnCall(chplan.FnReinterpretAsUInt8, ref()), &chplan.LitInt{V: ' '})),
		concatParts([]chplan.Expr{lit(`\u00`), upperHex(fnCall(chplan.FnReinterpretAsUInt8, ref()), 2)}),
		bin(chplan.OpOr, cl(isByte), fnCall(chplan.FnRegexMatch, ref(), lit(`^`+goPrintClass()+`$`))), ref(),
		concatParts([]chplan.Expr{lit(`\u`), upperHex(goRuneCodePoint(ref()), goQuoteShortHexDigits)}))
	esc := &chplan.Lambda{Params: []string{r}, Body: fnCall(chplan.FnMultiIf, args...)}
	return strVal(fnCall(chplan.FnArrayStringConcat, fnCall(chplan.FnArrayMap, esc, c.goRuneChunks(s)))), nil
}

// tplURLQuery lowers urlquery, url.QueryEscape of the arguments.
func tplURLQuery(cc callCtx) (tplVal, error) {
	s, err := evalArgs(cc)
	if err != nil {
		return tplVal{}, err
	}
	return strVal(fnCall(chplan.FnEncodeURLFormComponent, s)), nil
}

// indexArg is text/template's check of an index into a string of length
// n: an integer in [0, n], returned as Int64, with the call's error for
// any other value.
func indexArg(cc callCtx, v, out tplVal, n chplan.Expr) (chplan.Expr, tplVal) {
	if v.typ == tplNil {
		return nil, cc.failAlways("cannot index slice/array with nil")
	}
	if !v.typ.isInteger() {
		return nil, cc.failAlways("cannot index slice/array with type " + v.typ.String())
	}
	x := fnCall(chplan.FnToInt64, v.use())
	bad := bin(chplan.OpOr, bin(chplan.OpLt, cl(x), i64(0)), bin(chplan.OpGt, cl(x), n))
	return x, cc.failWhen(out, bad, concatParts([]chplan.Expr{lit("index out of range: "), decimal(cl(x))}))
}

// goStringIndexPanic is the panic reflect raises indexing a string at its
// length, which indexArg lets through.
const goStringIndexPanic = "reflect: string index out of range"

// tplIndex lowers `index s i…` on a string: s itself with no index, the
// byte at i with one. Indexing a byte fails.
func tplIndex(cc callCtx) (tplVal, error) {
	item := cc.args[0]
	if item.typ == tplNil {
		return cc.failAlways("index of untyped nil"), nil
	}
	if len(cc.args) == 1 {
		return item, nil
	}
	if item.typ != tplString {
		return cc.failAlways("can't index item of type " + item.typ.String()), nil
	}
	n := byteLen(item.use())
	out := tplVal{typ: tplUint8}
	x, out := indexArg(cc, cc.args[1], out, cl(n))
	if x == nil {
		return out, nil
	}
	out = cc.failWhen(out, bin(chplan.OpEq, cl(x), n), lit(goStringIndexPanic))
	if len(cc.args) > 2 {
		// The byte the first index reads cannot be indexed again.
		out = cc.failWhen(out, &chplan.LitBool{V: true}, lit("can't index item of type uint8"))
		out.dead = true
	}
	out.expr = fnCall(chplan.FnReinterpretAsUInt8, fnCall(chplan.FnSubstring, item.use(), substringOffset(x), i64(1)))
	return out, nil
}

// maxSliceIndexes is the most indexes text/template's slice takes.
const maxSliceIndexes = 3

// tplSlice lowers `slice s i j` on a string: s[i:j] with i defaulting to
// 0 and j to the length, each in [0, len], and i at most j.
func tplSlice(cc callCtx) (tplVal, error) {
	item, idx := cc.args[0], cc.args[1:]
	switch {
	case item.typ == tplNil:
		return cc.failAlways("slice of untyped nil"), nil
	case len(idx) > maxSliceIndexes:
		return cc.failAlways(fmt.Sprintf("too many slice indexes: %d", len(idx))), nil
	case item.typ != tplString:
		return cc.failAlways("can't slice item of type " + item.typ.String()), nil
	case len(idx) == maxSliceIndexes:
		return cc.failAlways("cannot 3-index slice a string"), nil
	}
	n := byteLen(item.use())
	out := tplVal{typ: tplString}
	bounds := []chplan.Expr{i64(0), cl(n)}
	for i, v := range idx {
		x, next := indexArg(cc, v, out, cl(n))
		if x == nil {
			next.marks = append(out.marks, next.marks...)
			return next, nil
		}
		out, bounds[i] = next, x
	}
	lo, hi := bounds[0], bounds[1]
	out = cc.failWhen(out, bin(chplan.OpGt, cl(lo), cl(hi)),
		concatParts([]chplan.Expr{lit("invalid slice index: "), decimal(cl(lo)), lit(" > "), decimal(cl(hi))}))
	out.expr = fnCall(chplan.FnSubstring, item.use(), substringOffset(cl(lo)),
		fnCall(chplan.FnGreatest, bin(chplan.OpSub, hi, lo), i64(0)))
	return out, nil
}

// tplCall lowers call, which fails on every value the walk produces: none
// is a function. The callee is named by its node, or by the piped value
// itself (reflect.Value's String: the text of a string, `<T Value>` for any
// other type).
func tplCall(cc callCtx) (tplVal, error) {
	fn := cc.args[0]
	if fn.typ == tplNil {
		return cc.failAlways("call of nil"), nil
	}
	if _, piped := cc.nodes[0].(*parse.CommandNode); !piped || len(cc.args) > 1 {
		return cc.failAlways(fmt.Sprintf("non-function %s of type %s", cc.nodes[0], fn.typ)), nil
	}
	name := lit("<" + fn.typ.String() + " Value>")
	if fn.typ == tplString {
		name = fn.use()
	}
	v := cc.failWhen(strVal(lit("")), &chplan.LitBool{V: true},
		concatParts([]chplan.Expr{lit("non-function "), name, lit(" of type " + fn.typ.String())}))
	v.dead = true
	return v, nil
}

// templateRegex compiles a constant pattern for regexReplaceAll / count.
// An invalid pattern fails the call on every row with Go's error; one
// that can match the empty string is refused: Go and ClickHouse place
// empty matches differently.
func templateRegex(cc callCtx, i int) (*regexp.Regexp, string, *tplVal, error) {
	pattern, err := cc.constStr(i, "regular expression")
	if err != nil {
		return nil, "", nil, err
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		f := cc.failAlways(err.Error())
		return nil, "", &f, nil
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil || minMatchLen(parsed.Simplify()) == 0 {
		return nil, "", nil, cc.c.unsupported(cc.nodes[i], "a regular expression that matches the empty string in "+cc.name)
	}
	if readsAnyCharNotNL(parsed) {
		// Go's `.` stops at a newline; ClickHouse's does not unless told.
		pattern = "(?-s)" + pattern
	}
	return re, pattern, nil, nil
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
	re, pattern, failed, err := templateRegex(cc, 0)
	if err != nil || failed != nil {
		if failed != nil {
			return *failed, nil
		}
		return tplVal{}, err
	}
	s := cc.arg(1)
	repl, err := cc.constStr(2, "replacement")
	if err != nil {
		return tplVal{}, err
	}
	chRepl := strings.ReplaceAll(repl, `\`, `\\`)
	if !literal {
		pattern, chRepl, err = goExpandToClickHouse(re, pattern, repl)
		if err != nil {
			return tplVal{}, cc.c.unsupported(cc.nodes[2], err.Error())
		}
	}
	return strVal(fnCall(chplan.FnRegexReplaceAll, s, lit(pattern), lit(chRepl))), nil
}

// goExpandToClickHouse rewrites a Go regexp replacement template into
// ClickHouse's replacement syntax: `$n` / `${n}` / `$name` / `${name}` as
// `\n`, `$$` as `$`, a `$` that starts no reference as itself, and every
// literal backslash doubled. A reference to a group that does not exist
// expands to nothing, as it does in Go.
//
// ClickHouse references groups 0 to 9 only. When the template references
// a higher group, the pattern is rewritten with every group it does not
// reference made non-capturing — which changes no match — so the groups
// it does reference renumber from 1; at most nine distinct groups can be
// referenced that way.
func goExpandToClickHouse(re *regexp.Regexp, pattern, tmpl string) (string, string, error) {
	refs := goReplacementRefs(re, tmpl)
	renumber := map[int]int{}
	for _, r := range refs {
		if r.group > maxReplacementGroup {
			var err error
			pattern, renumber, err = renumberReferencedGroups(pattern, refs)
			if err != nil {
				return "", "", err
			}
			break
		}
	}
	var out strings.Builder
	for _, r := range refs {
		out.WriteString(r.text)
		switch {
		case r.group < 0:
		case r.group == 0 || len(renumber) == 0:
			out.WriteString(`\` + strconv.Itoa(r.group))
		default:
			out.WriteString(`\` + strconv.Itoa(renumber[r.group]))
		}
	}
	return pattern, out.String(), nil
}

// goReplacementRef is one piece of a Go replacement template: literal
// text already in ClickHouse's escaping, then the group it references
// (-1 for none).
type goReplacementRef struct {
	text  string
	group int
}

// goReplacementRefs splits a Go replacement template, by
// regexp.Regexp.Expand's rules, into literal text and group references.
func goReplacementRefs(re *regexp.Regexp, tmpl string) []goReplacementRef {
	var out []goReplacementRef
	var text strings.Builder
	emit := func(group int) {
		out = append(out, goReplacementRef{text: text.String(), group: group})
		text.Reset()
	}
	for len(tmpl) > 0 {
		i := strings.IndexAny(tmpl, `$\`)
		if i < 0 {
			text.WriteString(tmpl)
			break
		}
		text.WriteString(tmpl[:i])
		if tmpl[i] == '\\' {
			text.WriteString(`\\`)
			tmpl = tmpl[i+1:]
			continue
		}
		tmpl = tmpl[i:]
		if len(tmpl) > 1 && tmpl[1] == '$' {
			text.WriteByte('$')
			tmpl = tmpl[2:]
			continue
		}
		name, rest, ok := extractGoGroupRef(tmpl)
		if !ok {
			text.WriteByte('$')
			tmpl = tmpl[1:]
			continue
		}
		tmpl = rest
		var idx int
		if n, err := strconv.Atoi(name); err == nil && n >= 0 && isAllDigits(name) {
			idx = n
		} else {
			idx = re.SubexpIndex(name)
		}
		if idx < 0 || idx > re.NumSubexp() {
			continue
		}
		emit(idx)
	}
	emit(-1)
	return out
}

// renumberReferencedGroups rewrites pattern with every capturing group
// refs does not reference made non-capturing, and returns each referenced
// group's new number.
func renumberReferencedGroups(pattern string, refs []goReplacementRef) (string, map[int]int, error) {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return "", nil, err
	}
	keep := map[int]bool{}
	for _, r := range refs {
		if r.group > 0 {
			keep[r.group] = true
		}
	}
	if len(keep) > maxReplacementGroup {
		return "", nil, fmt.Errorf("a replacement referencing more than %d groups", maxReplacementGroup)
	}
	renumber := map[int]int{}
	var walk func(*syntax.Regexp)
	walk = func(n *syntax.Regexp) {
		if n.Op == syntax.OpCapture {
			if keep[n.Cap] {
				renumber[n.Cap] = len(renumber) + 1
				n.Cap = renumber[n.Cap]
			} else {
				// A group's own text, without the capture.
				n.Op, n.Cap, n.Name = syntax.OpConcat, 0, ""
			}
		}
		for _, sub := range n.Sub {
			walk(sub)
		}
	}
	walk(parsed)
	return parsed.String(), renumber, nil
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
	_, pattern, failed, err := templateRegex(cc, 0)
	if err != nil || failed != nil {
		if failed != nil {
			return *failed, nil
		}
		return tplVal{}, err
	}
	return intVal(fnCall(chplan.FnToInt64, fnCall(chplan.FnCountMatches, cc.arg(1), lit(pattern)))), nil
}

// Nanoseconds per unit of the epoch functions.
const (
	nanosPerMillisecond = int64(1_000_000)
)

// floorDiv is a / b rounded toward negative infinity, as time.Time's
// Unix and UnixMilli count whole units.
func floorDiv(a chplan.Expr, b int64) chplan.Expr {
	return bin(chplan.OpSub, fnCall(chplan.FnIntDiv, a, i64(b)),
		fnCall(chplan.FnIf, bin(chplan.OpLt, fnCall(chplan.FnModulo, cl(a), i64(b)), i64(0)), i64(1), i64(0)))
}
