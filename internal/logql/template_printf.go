package logql

import (
	"strconv"
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/chplan"
)

// printf for a format the template fixes: the format is walked at
// compile time exactly as fmt's doPrintf walks it — flags, argument
// indexes, width and precision, the verb — and each verb's rendering of
// its operand is lowered by the operand's type as fmt's printArg renders
// it, wrong-verb, missing, extra and bad-index operands included.

// fmtMaxNum is fmt's bound on a width, precision or argument index:
// anything larger is "crazy" and reads as absent.
const fmtMaxNum = 1e6

// fmtState is the flags of one verb, as fmt's fmt struct holds them.
type fmtState struct {
	sharp, zero, plus, minus, space bool
	sharpV, plusV                   bool
	wid, prec                       int
	widPresent, precPresent         bool
	// widExpr / precExpr, when set, are a width or precision a `*`
	// reads per row, in place of wid / prec.
	widExpr, precExpr chplan.Expr
}

// printfLowering is one printf call being lowered.
type printfLowering struct {
	cc    callCtx
	args  []tplVal
	parts []chplan.Expr
	f     fmtState
	// refuse is the first construct the lowering cannot reproduce.
	refuse error
}

func (p *printfLowering) write(e chplan.Expr) { p.parts = append(p.parts, e) }
func (p *printfLowering) text(s string)       { p.write(lit(s)) }

func (p *printfLowering) unsupported(what string) {
	if p.refuse == nil {
		p.refuse = p.cc.c.unsupported(p.cc.n, what)
	}
}

func tooLarge(x int) bool { return x > fmtMaxNum || x < -fmtMaxNum }

// parsenum is fmt's parsenum.
func parsenum(s string, start, end int) (num int, isnum bool, newi int) {
	if start >= end {
		return 0, false, end
	}
	for newi = start; newi < end && '0' <= s[newi] && s[newi] <= '9'; newi++ {
		if tooLarge(num) {
			return 0, false, end
		}
		num = num*10 + int(s[newi]-'0')
		isnum = true
	}
	return num, isnum, newi
}

// parseArgNumber is fmt's parseArgNumber.
func parseArgNumber(format string) (index, wid int, ok bool) {
	if len(format) < 3 {
		return 0, 1, false
	}
	for i := 1; i < len(format); i++ {
		if format[i] == ']' {
			width, ok, newi := parsenum(format, 1, i)
			if !ok || newi != i {
				return 0, i + 1, false
			}
			return width - 1, i + 1, true
		}
	}
	return 0, 1, false
}

// tplPrintf lowers printf.
func tplPrintf(cc callCtx) (tplVal, error) {
	format, err := cc.constStr(0, "format")
	if err != nil {
		return tplVal{}, err
	}
	p := &printfLowering{cc: cc, args: cc.args[1:]}
	p.doPrintf(format)
	if p.refuse != nil {
		return tplVal{}, p.refuse
	}
	return strVal(concatParts(p.parts)), nil
}

// printfScan is doPrintf's walk over a fixed format: the position, the
// next operand, and whether the operands were reordered or the current
// verb's index is bad.
type printfScan struct {
	p                     *printfLowering
	format                string
	i, argNum             int
	afterIndex, reordered bool
	goodArgNum            bool
}

// argNumber is fmt's argNumber: an explicit `[n]` index at the current
// position.
func (sc *printfScan) argNumber() {
	sc.afterIndex = false
	if len(sc.format) <= sc.i || sc.format[sc.i] != '[' {
		return
	}
	sc.reordered = true
	index, wid, ok := parseArgNumber(sc.format[sc.i:])
	sc.i += wid
	sc.afterIndex = ok
	if ok && 0 <= index && index < len(sc.p.args) {
		sc.argNum = index
		return
	}
	sc.goodArgNum = false
}

// doPrintf is fmt's doPrintf over a fixed format.
func (p *printfLowering) doPrintf(format string) {
	sc := &printfScan{p: p, format: format}
	for sc.i < len(format) {
		sc.goodArgNum = true
		lasti := sc.i
		for sc.i < len(format) && format[sc.i] != '%' {
			sc.i++
		}
		if sc.i > lasti {
			p.text(format[lasti:sc.i])
		}
		if sc.i >= len(format) {
			break
		}
		sc.i++
		p.f = fmtState{}
		if sc.flags() {
			continue
		}
		if !sc.verb(sc.widthPrec()) {
			break
		}
		if p.refuse != nil {
			return
		}
	}
	p.extraArgs(sc)
}

// flags reads a verb's flags. It reports whether it printed the verb too:
// a lower-case verb right after the flags takes the next operand as it is.
func (sc *printfScan) flags() bool {
	p := sc.p
	for ; sc.i < len(sc.format); sc.i++ {
		c := sc.format[sc.i]
		switch c {
		case '#':
			p.f.sharp = true
		case '0':
			p.f.zero = true
		case '+':
			p.f.plus = true
		case '-':
			p.f.minus = true
		case ' ':
			p.f.space = true
		default:
			if 'a' <= c && c <= 'z' && sc.argNum < len(p.args) {
				if c == 'v' {
					p.f.sharpV, p.f.sharp = p.f.sharp, false
					p.f.plusV, p.f.plus = p.f.plus, false
				}
				p.printArg(p.args[sc.argNum], rune(c))
				sc.argNum++
				sc.i++
				return true
			}
			return false
		}
	}
	return false
}

// widthPrec reads a verb's argument index, width and precision. The
// cases are the renderings a `*` computed per row splits the verb into;
// with none, there is one.
func (sc *printfScan) widthPrec() []printfCase {
	p, format, end := sc.p, sc.format, len(sc.format)
	sc.argNumber()
	cases := []printfCase{{f: p.f}}
	if sc.i < end && format[sc.i] == '*' {
		sc.i++
		cases, sc.argNum = p.starWidth(cases, sc.argNum)
		sc.afterIndex = false
	} else {
		wid, present, ni := parsenum(format, sc.i, end)
		sc.i = ni
		for k := range cases {
			cases[k].f.wid, cases[k].f.widPresent = wid, present
		}
		if sc.afterIndex && present {
			sc.goodArgNum = false
		}
	}
	if sc.i+1 < end && format[sc.i] == '.' {
		sc.i++
		if sc.afterIndex {
			sc.goodArgNum = false
		}
		sc.argNumber()
		if sc.i < end && format[sc.i] == '*' {
			sc.i++
			cases, sc.argNum = p.starPrec(cases, sc.argNum)
			sc.afterIndex = false
		} else {
			prec, present, ni := parsenum(format, sc.i, end)
			sc.i = ni
			if !present {
				prec = 0
			}
			for k := range cases {
				cases[k].f.prec, cases[k].f.precPresent = prec, true
			}
		}
	}
	if !sc.afterIndex {
		sc.argNumber()
	}
	return cases
}

// verb renders the verb at the current position under each case. It
// reports false when the format ends before a verb.
func (sc *printfScan) verb(cases []printfCase) bool {
	p := sc.p
	if sc.i >= len(sc.format) {
		p.writeCases(cases, func(*printfLowering) {})
		p.text("%!(NOVERB)")
		return false
	}
	verb, size := rune(sc.format[sc.i]), 1
	if verb >= utf8.RuneSelf {
		verb, size = utf8.DecodeRuneInString(sc.format[sc.i:])
	}
	sc.i += size
	takes := verb != '%' && sc.goodArgNum && sc.argNum < len(p.args)
	if verb == 'w' && takes {
		p.unsupported("printf verb %w")
		return true
	}
	an, good := sc.argNum, sc.goodArgNum
	p.writeCases(cases, func(q *printfLowering) {
		switch {
		case verb == '%':
			q.text("%")
		case !good:
			q.text("%!" + string(verb) + "(BADINDEX)")
		case an >= len(q.args):
			q.text("%!" + string(verb) + "(MISSING)")
		case verb == 'v':
			q.f.sharpV, q.f.sharp = q.f.sharp, false
			q.f.plusV, q.f.plus = q.f.plus, false
			fallthrough
		default:
			q.printArg(q.args[an], verb)
		}
	})
	if takes {
		sc.argNum++
	}
	return true
}

// extraArgs is fmt's %!(EXTRA …) of the operands no verb used, unless the
// format reordered them.
func (p *printfLowering) extraArgs(sc *printfScan) {
	if sc.reordered || sc.argNum >= len(p.args) {
		return
	}
	p.f = fmtState{}
	p.text("%!(EXTRA ")
	for i, a := range p.args[sc.argNum:] {
		if i > 0 {
			p.text(", ")
		}
		if a.typ == tplNil {
			p.text("<nil>")
			continue
		}
		p.text(a.typ.String() + "=")
		p.printArg(a, 'v')
	}
	p.text(")")
}

// printfCase is one rendering of a verb: the condition a row takes it
// under (nil for the only one), the text written before the verb, and the
// verb's flags.
type printfCase struct {
	cond chplan.Expr
	pre  string
	f    fmtState
}

// writeCases renders the verb once per case and writes the rendering each
// row takes.
func (p *printfLowering) writeCases(cases []printfCase, render func(q *printfLowering)) {
	outs := make([]chplan.Expr, len(cases))
	for k, cs := range cases {
		q := &printfLowering{cc: p.cc, args: p.args, f: cs.f}
		q.text(cs.pre)
		render(q)
		if q.refuse != nil && p.refuse == nil {
			p.refuse = q.refuse
		}
		outs[k] = concatParts(q.parts)
	}
	if len(cases) == 1 {
		p.write(outs[0])
		return
	}
	args := make([]chplan.Expr, 0, 2*len(cases))
	for k, cs := range cases[:len(cases)-1] {
		args = append(args, cs.cond, outs[k])
	}
	p.write(fnCall(chplan.FnMultiIf, append(args, outs[len(outs)-1])...))
}

// fmtWidthLimit is fmt's bound on a `*` operand: past ±1e6 it reads as
// absent.
const fmtWidthLimit = int64(fmtMaxNum)

// starArg is fmt's intFromArg: the operand a `*` reads, when it is an
// integer, and the argument index after it.
func (p *printfLowering) starArg(argNum int) (*tplVal, int) {
	if argNum >= len(p.args) {
		return nil, argNum
	}
	a := p.args[argNum]
	if !a.typ.isInteger() {
		return nil, argNum + 1
	}
	return &a, argNum + 1
}

// splitCases crosses every case with the given branches.
func splitCases(cases, branches []printfCase) []printfCase {
	out := make([]printfCase, 0, len(cases)*len(branches))
	for _, cs := range cases {
		for _, b := range branches {
			n := cs
			n.pre += b.pre
			n.f = b.f
			switch {
			case cs.cond == nil:
				n.cond = b.cond
			case b.cond == nil:
				n.cond = cs.cond
			default:
				n.cond = chplan.AllOf(chplan.CloneExpr(cs.cond), chplan.CloneExpr(b.cond))
			}
			out = append(out, n)
		}
	}
	return out
}

// starWidth applies a `*` width: an absent or too large operand writes
// %!(BADWIDTH) and sets no width; a negative one is a width under the -
// flag, with zero padding off.
func (p *printfLowering) starWidth(cases []printfCase, argNum int) ([]printfCase, int) {
	a, next := p.starArg(argNum)
	var out []printfCase
	for _, cs := range cases {
		bad, neg, ok := cs.f, cs.f, cs.f
		bad.wid, bad.widExpr, bad.widPresent = 0, nil, false
		switch {
		case a == nil:
			out = append(out, printfCase{cond: cs.cond, pre: cs.pre + "%!(BADWIDTH)", f: bad})
			continue
		case a.k != nil:
			n := a.k.i
			switch {
			case n > fmtWidthLimit || n < -fmtWidthLimit:
				out = append(out, printfCase{cond: cs.cond, pre: cs.pre + "%!(BADWIDTH)", f: bad})
			case n < 0:
				neg.wid, neg.widPresent, neg.minus, neg.zero = int(-n), true, true, false
				out = append(out, printfCase{cond: cs.cond, pre: cs.pre, f: neg})
			default:
				ok.wid, ok.widPresent = int(n), true
				out = append(out, printfCase{cond: cs.cond, pre: cs.pre, f: ok})
			}
			continue
		}
		v := fnCall(chplan.FnToInt64, a.use())
		neg.widExpr, neg.widPresent, neg.minus, neg.zero = bin(chplan.OpSub, i64(0), cl(v)), true, true, false
		ok.widExpr, ok.widPresent = cl(v), true
		out = append(out, splitCases([]printfCase{cs}, []printfCase{
			{cond: bin(chplan.OpOr, bin(chplan.OpGt, cl(v), i64(fmtWidthLimit)), bin(chplan.OpLt, cl(v), i64(-fmtWidthLimit))), pre: "%!(BADWIDTH)", f: bad},
			{cond: bin(chplan.OpLt, cl(v), i64(0)), f: neg},
			{f: ok},
		})...)
	}
	return out, next
}

// starPrec applies a `*` precision: an absent, too large or negative
// operand writes %!(BADPREC) and sets no precision.
func (p *printfLowering) starPrec(cases []printfCase, argNum int) ([]printfCase, int) {
	a, next := p.starArg(argNum)
	var out []printfCase
	for _, cs := range cases {
		bad, ok := cs.f, cs.f
		bad.prec, bad.precExpr, bad.precPresent = 0, nil, false
		switch {
		case a == nil:
			out = append(out, printfCase{cond: cs.cond, pre: cs.pre + "%!(BADPREC)", f: bad})
			continue
		case a.k != nil:
			if n := a.k.i; n < 0 || n > fmtWidthLimit {
				out = append(out, printfCase{cond: cs.cond, pre: cs.pre + "%!(BADPREC)", f: bad})
			} else {
				ok.prec, ok.precPresent = int(n), true
				out = append(out, printfCase{cond: cs.cond, pre: cs.pre, f: ok})
			}
			continue
		}
		v := fnCall(chplan.FnToInt64, a.use())
		ok.precExpr, ok.precPresent = cl(v), true
		out = append(out, splitCases([]printfCase{cs}, []printfCase{
			{cond: bin(chplan.OpOr, bin(chplan.OpLt, cl(v), i64(0)), bin(chplan.OpGt, cl(v), i64(fmtWidthLimit))), pre: "%!(BADPREC)", f: bad},
			{f: ok},
		})...)
	}
	return out, next
}

// widE / precE are the width and precision as expressions.
func (f fmtState) widE() chplan.Expr {
	if f.widExpr != nil {
		return cl(f.widExpr)
	}
	return i64(int64(f.wid))
}

func (f fmtState) precE() chplan.Expr {
	if f.precExpr != nil {
		return cl(f.precExpr)
	}
	return i64(int64(f.prec))
}

// badVerb is fmt's rendering of a verb its operand's type has no meaning
// for: `%!verb(type=value)`, the value printed with %v under the verb's
// own flags.
func (p *printfLowering) badVerb(a tplVal, verb rune) {
	p.text("%!" + string(verb) + "(" + a.typ.String() + "=")
	p.printArg(a, 'v')
	p.text(")")
}

// printArg is fmt's printArg for the walk's value types.
func (p *printfLowering) printArg(a tplVal, verb rune) {
	if a.typ == tplNil {
		switch verb {
		case 'T', 'v':
			p.padString(lit("<nil>"))
		default:
			p.text("%!" + string(verb) + "(<nil>)")
		}
		return
	}
	switch verb {
	case 'T':
		// The operand's type, formatted as a string.
		p.fmtStringVerb(lit(a.typ.String()), 's', a)
		return
	case 'p':
		// None of the walk's values is a pointer.
		p.badVerb(a, verb)
		return
	}
	switch a.typ {
	case tplBool:
		switch verb {
		case 't', 'v':
			p.padString(fnCall(chplan.FnIf, a.use(), lit("true"), lit("false")))
		default:
			p.badVerb(a, verb)
		}
	case tplInt, tplInt64, tplUint8:
		p.fmtIntegerVerb(a, verb)
	case tplFloat:
		p.fmtFloatVerb(a, verb)
	case tplString:
		p.fmtStringVerb(a.use(), verb, a)
	case tplMonth, tplWeekday:
		// A fmt.Stringer: %v, %s, %q, %x and %X format its name; every
		// other verb, and %#v, the integer.
		if !p.f.sharpV && (verb == 'v' || verb == 's' || verb == 'x' || verb == 'X' || verb == 'q') {
			p.fmtStringVerb(stringerName(a), verb, a)
			return
		}
		p.fmtIntegerVerb(a, verb)
	case tplTime:
		// time.Time is a fmt.Stringer: %v, %s, %q, %x and %X format its
		// String(); %#v reads its GoString, which fmtS truncates and
		// pads as it does a string.
		switch {
		case p.f.sharpV:
			p.padString(p.truncateString(p.cc.c.goTimeGoString(a.use())))
		case verb == 'v' || verb == 's' || verb == 'x' || verb == 'X' || verb == 'q':
			s, err := p.cc.c.printTime(p.cc.n, a)
			if err != nil {
				p.refuse = err
				return
			}
			p.fmtStringVerb(s, verb, a)
		default:
			p.unsupported("printf verb %" + string(verb) + " on a time.Time")
		}
	}
}

// runeCount is utf8.RuneCountInString: an invalid byte counts as a rune.
func runeCount(s chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnToInt64, fnCall(chplan.FnLengthUTF8, goRuneText(s)))
}

// padding is width less n of the pad byte, nothing when n reaches width.
func padding(width, n chplan.Expr, zero bool) chplan.Expr {
	pad := " "
	if zero {
		pad = "0"
	}
	return fnCall(chplan.FnRepeat, lit(pad), fnCall(chplan.FnToUInt64, fnCall(chplan.FnGreatest, bin(chplan.OpSub, width, n), i64(0))))
}

// pad is fmt's pad: b padded to the width by its rune count, on the left
// (with zeros under the 0 flag) or, under -, on the right with spaces.
func (p *printfLowering) pad(b chplan.Expr) {
	if !p.f.widPresent || (p.f.widExpr == nil && p.f.wid == 0) {
		p.write(b)
		return
	}
	n := runeCount(cl(b))
	if !p.f.minus {
		p.write(padding(p.f.widE(), n, p.f.zero))
		p.write(b)
		return
	}
	p.write(b)
	p.write(padding(p.f.widE(), n, false))
}

// padString is fmt's padString.
func (p *printfLowering) padString(s chplan.Expr) { p.pad(s) }

// truncateString is fmt's truncateString: s cut to the precision's number
// of runes.
func (p *printfLowering) truncateString(s chplan.Expr) chplan.Expr {
	if !p.f.precPresent {
		return s
	}
	c := p.cc.c
	return c.let(c.goRuneChunks(s), func(runes chplan.Expr) chplan.Expr {
		return fnCall(chplan.FnArrayStringConcat, fnCall(chplan.FnArraySlice, cl(runes), i64(1), p.f.precE()))
	})
}

// fmtStringVerb is fmt's fmtString for a string s (a's own text, or a
// Stringer's).
func (p *printfLowering) fmtStringVerb(s chplan.Expr, verb rune, a tplVal) {
	switch verb {
	case 'v':
		if p.f.sharpV {
			p.fmtQ(s)
			return
		}
		p.padString(p.truncateString(s))
	case 's':
		p.padString(p.truncateString(s))
	case 'x':
		p.fmtSx(s, "0123456789abcdefx")
	case 'X':
		p.fmtSx(s, "0123456789ABCDEFX")
	case 'q':
		p.fmtQ(s)
	default:
		p.badVerb(a, verb)
	}
}

// fmtSx is fmt's fmtSbx for a string: each byte (up to the precision) as
// two hex digits, `0x` before the whole under #, a space between bytes
// under the space flag (each with its own `0x` under # too), padded to
// the width by bytes.
func (p *printfLowering) fmtSx(s chplan.Expr, digits string) {
	c := p.cc.c
	if p.f.precPresent {
		s = fnCall(chplan.FnSubstring, s, i64(1), p.f.precE())
	}
	prefix := "0" + digits[16:]
	b := c.fresh()
	hexByte := func() chplan.Expr {
		h := fnCall(chplan.FnHex, &chplan.BareIdent{Name: b})
		if digits[10] == 'a' {
			h = fnCall(chplan.FnLower, h)
		}
		return h
	}
	var body chplan.Expr
	sep := ""
	if p.f.space {
		sep = " "
		if p.f.sharp {
			sep = " " + prefix
		}
	}
	body = fnCall(chplan.FnArrayStringConcat,
		fnCall(chplan.FnArrayMap, &chplan.Lambda{Params: []string{b}, Body: hexByte()}, fnCall(chplan.FnSplitByString, lit(""), cl(s))),
		lit(sep))
	if p.f.sharp {
		body = fnCall(chplan.FnIf, bin(chplan.OpEq, cl(s), lit("")), lit(""), concatParts([]chplan.Expr{lit(prefix), body}))
	}
	if !p.f.widPresent {
		p.write(body)
		return
	}
	n := fnCall(chplan.FnToInt64, fnCall(chplan.FnLength, cl(body)))
	if p.f.minus {
		p.write(body)
		p.write(padding(p.f.widE(), n, false))
		return
	}
	p.write(padding(p.f.widE(), n, p.f.zero))
	p.write(body)
}

// fmtQ is fmt's fmtQ: the (truncated) string Go-quoted — backquoted under
// # when strconv.CanBackquote holds, ASCII-only escapes under +.
func (p *printfLowering) fmtQ(s chplan.Expr) {
	c := p.cc.c
	s = p.truncateString(s)
	quoted := c.goQuoteWith(cl(s), '"', p.f.plus)
	if p.f.sharp {
		quoted = fnCall(chplan.FnIf, c.goCanBackquote(cl(s)), concatParts([]chplan.Expr{lit("`"), cl(s), lit("`")}), quoted)
	}
	p.pad(quoted)
}

// fmtIntegerVerb is fmt's fmtInteger dispatch for an integer operand.
func (p *printfLowering) fmtIntegerVerb(a tplVal, verb rune) {
	signed := a.typ != tplUint8
	v := fnCall(chplan.FnToInt64, a.use())
	switch verb {
	case 'v':
		if p.f.sharpV && !signed {
			// fmt0x64: hexadecimal with a leading 0x.
			sharp := p.f.sharp
			p.f.sharp = true
			p.fmtInteger(v, 16, signed, verb, "0123456789abcdefx")
			p.f.sharp = sharp
			return
		}
		p.fmtInteger(v, 10, signed, verb, "0123456789abcdefx")
	case 'd':
		p.fmtInteger(v, 10, signed, verb, "0123456789abcdefx")
	case 'b':
		p.fmtInteger(v, 2, signed, verb, "0123456789abcdefx")
	case 'o', 'O':
		p.fmtInteger(v, 8, signed, verb, "0123456789abcdefx")
	case 'x':
		p.fmtInteger(v, 16, signed, verb, "0123456789abcdefx")
	case 'X':
		p.fmtInteger(v, 16, signed, verb, "0123456789ABCDEFX")
	case 'c':
		p.pad(goRuneString(v))
	case 'q':
		c := p.cc.c
		r := goRuneString(v)
		quoted := c.goQuoteWith(cl(r), '\'', p.f.plus)
		if p.f.sharp {
			quoted = fnCall(chplan.FnIf, c.goCanBackquote(cl(r)), concatParts([]chplan.Expr{lit("`"), cl(r), lit("`")}), quoted)
		}
		p.pad(quoted)
	case 'U':
		p.fmtUnicode(v, a.k)
	default:
		p.badVerb(a, verb)
	}
}

// goRuneString is string(rune(c)) as fmt's %c writes an integer: the
// UTF-8 encoding of c, U+FFFD for a value past utf8.MaxRune, a surrogate,
// or a negative value (which reads as a huge uint64).
func goRuneString(c chplan.Expr) chplan.Expr {
	valid := chplan.AllOf(
		bin(chplan.OpGe, cl(c), i64(0)),
		bin(chplan.OpLe, cl(c), i64(utf8.MaxRune)),
		notExpr(chplan.AllOf(bin(chplan.OpGe, cl(c), i64(surrogateMin)), bin(chplan.OpLe, cl(c), i64(surrogateMax)))),
	)
	cp := fnCall(chplan.FnIf, valid, cl(c), i64(utf8.RuneError))
	return fnCall(chplan.FnConcat, goEncodeRune(cp))
}

// The UTF-16 surrogate range, which no valid rune falls in.
const (
	surrogateMin = 0xD800
	surrogateMax = 0xDFFF
)

// UTF-8 sequence bounds and lead bytes.
const (
	utf8OneByteMax   = 0x7F
	utf8TwoByteMax   = 0x7FF
	utf8ThreeByteMax = 0xFFFF
	utf8TwoLead      = 0xC0
	utf8ThreeLead    = 0xE0
	utf8FourLead     = 0xF0
)

// goEncodeRune returns the bytes encoding a valid code point cp, as
// string arguments for concat.
func goEncodeRune(cp chplan.Expr) chplan.Expr {
	shr := func(n int64) chplan.Expr { return fnCall(chplan.FnBitShiftRight, cl(cp), i64(n*utf8ContinuationBits)) }
	cont := func(n int64) chplan.Expr {
		return fnCall(chplan.FnChar, fnCall(chplan.FnBitOr, i64(utf8ContinuationTag), fnCall(chplan.FnBitAnd, shr(n), i64(utf8ContinuationPayload))))
	}
	lead := func(tag, n int64) chplan.Expr {
		return fnCall(chplan.FnChar, fnCall(chplan.FnBitOr, i64(tag), shr(n)))
	}
	return fnCall(chplan.FnMultiIf,
		bin(chplan.OpLe, cl(cp), i64(utf8OneByteMax)), fnCall(chplan.FnChar, cl(cp)),
		bin(chplan.OpLe, cl(cp), i64(utf8TwoByteMax)), fnCall(chplan.FnConcat, lead(utf8TwoLead, 1), cont(0)),
		bin(chplan.OpLe, cl(cp), i64(utf8ThreeByteMax)), fnCall(chplan.FnConcat, lead(utf8ThreeLead, 2), cont(1), cont(0)),
		fnCall(chplan.FnConcat, lead(utf8FourLead, 3), cont(2), cont(1), cont(0)))
}

// fmtUnicode is fmt's fmtUnicode: `U+` and at least four upper-case hex
// digits (the precision's number, if more), with ` 'c'` after it under #
// when the rune is printable.
func (p *printfLowering) fmtUnicode(v chplan.Expr, k *tplConst) {
	digits := i64(goQuoteShortHexDigits)
	if p.f.precPresent {
		digits = fnCall(chplan.FnGreatest, p.f.precE(), i64(goQuoteShortHexDigits))
	}
	u := fnCall(chplan.FnReinterpretAsUInt64, cl(v))
	hexDigits := fnCall(chplan.FnRegexReplaceFirst, fnCall(chplan.FnHex, u), lit("^0+"), lit(""))
	parts := []chplan.Expr{lit("U+"), padLeft(hexDigits, digits, "0")}
	if p.f.sharp {
		// Under #, a printable rune follows in single quotes.
		valid := chplan.AllOf(
			bin(chplan.OpGe, cl(v), i64(0)),
			bin(chplan.OpLe, cl(v), i64(utf8.MaxRune)),
			notExpr(chplan.AllOf(bin(chplan.OpGe, cl(v), i64(surrogateMin)), bin(chplan.OpLe, cl(v), i64(surrogateMax)))),
		)
		switch {
		case k != nil:
			// A rune the template fixes is classified as it is lowered.
			if k.i >= 0 && k.i <= utf8.MaxRune && strconv.IsPrint(rune(k.i)) {
				parts = append(parts, lit(" '"+string(rune(k.i))+"'"))
			}
		default:
			r := goRuneString(cl(v))
			printable := chplan.AllOf(valid, fnCall(chplan.FnRegexMatch, cl(r), lit(`^`+goPrintClass()+`$`)))
			parts = append(parts, fnCall(chplan.FnIf, printable, concatParts([]chplan.Expr{lit(" '"), r, lit("'")}), lit("")))
		}
	}
	oldZero := p.f.zero
	p.f.zero = false
	p.pad(concatParts(parts))
	p.f.zero = oldZero
}

// fmtInteger is fmt's fmtInteger: the magnitude in base, at least the
// precision's digits (or, under 0 with a width and no precision, enough
// to fill the width), the `#` and `O` prefixes, the sign, then padding
// with spaces. A precision of 0 prints nothing for 0.
func (p *printfLowering) fmtInteger(v chplan.Expr, base int, signed bool, verb rune, digits string) {
	f := p.f
	c := p.cc.c
	negative := chplan.Expr(&chplan.LitBool{V: false})
	if signed {
		negative = bin(chplan.OpLt, cl(v), i64(0))
	}
	mag := fnCall(chplan.FnIf, cl(negative), fnCall(chplan.FnToUInt64, bin(chplan.OpSub, i64(0), cl(v))), fnCall(chplan.FnToUInt64, cl(v)))
	text := c.let(mag, func(m chplan.Expr) chplan.Expr { return magnitudeDigits(m, base, digits) })
	prec := i64(0)
	zeroFill := false
	switch {
	case f.precPresent:
		prec = f.precE()
	case f.zero && !f.minus && f.widPresent:
		zeroFill = true
	}
	body := c.let(fnCall(chplan.FnTuple, text, negative), func(t chplan.Expr) chplan.Expr {
		ds := fnCall(chplan.FnTupleElement, cl(t), &chplan.LitInt{V: 1})
		neg := fnCall(chplan.FnTupleElement, cl(t), &chplan.LitInt{V: 2})
		width := cl(prec)
		if zeroFill {
			width = f.widE()
			if f.plus || f.space {
				width = bin(chplan.OpSub, f.widE(), i64(1))
			} else if signed {
				width = bin(chplan.OpSub, f.widE(), fnCall(chplan.FnIf, cl(neg), i64(1), i64(0)))
			}
		}
		zeros := padLeft(cl(ds), width, "0")
		prefix := lit("")
		if f.sharp {
			switch base {
			case 2:
				prefix = lit("0b")
			case 8:
				prefix = fnCall(chplan.FnIf, fnCall(chplan.FnStartsWith, cl(zeros), lit("0")), lit(""), lit("0"))
			case 16:
				prefix = lit("0" + digits[16:])
			}
		}
		if verb == 'O' {
			prefix = concatParts([]chplan.Expr{lit("0o"), prefix})
		}
		sign := ""
		switch {
		case f.plus:
			sign = "+"
		case f.space:
			sign = " "
		}
		return concatParts([]chplan.Expr{fnCall(chplan.FnIf, cl(neg), lit("-"), lit(sign)), prefix, zeros})
	})
	if f.precPresent && (f.precExpr != nil || f.prec == 0) {
		// Precision 0 and the value 0 print only padding.
		isZero := chplan.AllOf(bin(chplan.OpEq, f.precE(), i64(0)), bin(chplan.OpEq, cl(v), i64(0)))
		body = fnCall(chplan.FnIf, isZero, lit(""), body)
	}
	oldZero := p.f.zero
	p.f.zero = false
	p.pad(body)
	p.f.zero = oldZero
}

// magnitudeDigits is the UInt64 m in base, most significant digit first,
// with at least one digit.
func magnitudeDigits(m chplan.Expr, base int, digits string) chplan.Expr {
	switch base {
	case 10:
		return fnCall(chplan.FnToString, m)
	case 16:
		h := fnCall(chplan.FnRegexReplaceFirst, fnCall(chplan.FnHex, m), lit("^0+(.)"), lit(`\1`))
		if digits[10] == 'a' {
			h = fnCall(chplan.FnLower, h)
		}
		return h
	}
	// Bases 2 and 8: one digit per step of the 64 bits, leading zeros
	// dropped.
	bits := 1
	if base == 8 {
		bits = 3
	}
	steps := (64 + bits - 1) / bits
	i := "tplbit"
	digit := &chplan.Lambda{Params: []string{i}, Body: fnCall(chplan.FnToString,
		fnCall(chplan.FnBitAnd, fnCall(chplan.FnBitShiftRight, cl(m), bin(chplan.OpMul, &chplan.BareIdent{Name: i}, i64(int64(bits)))), i64(int64(base-1))))}
	all := fnCall(chplan.FnArrayStringConcat, fnCall(chplan.FnArrayMap, digit,
		fnCall(chplan.FnArrayReverse, fnCall(chplan.FnRange, fnCall(chplan.FnToUInt64, i64(int64(steps)))))))
	return fnCall(chplan.FnRegexReplaceFirst, all, lit("^0+(.)"), lit(`\1`))
}

// fmtFloatVerb is fmt's fmtFloat dispatch for a float64 operand. Only
// the shortest formats are lowered: %v, and %g / %G without a precision.
// Any verb with a precision prints the binary value's exact decimal
// expansion rounded to it, which ClickHouse cannot compute — its
// float-to-decimal conversions round through floating point and its
// widest integer holds 77 digits — so those are refused.
func (p *printfLowering) fmtFloatVerb(a tplVal, verb rune) {
	switch verb {
	case 'v':
		// %#v prints a float64 as %v does: the shortest %g.
		p.fmtFloatShortest(a.use(), false)
	case 'g', 'G':
		if p.f.precPresent || p.f.sharp {
			p.unsupported("printf %" + string(verb) + " with a precision or # on a float64")
			return
		}
		p.fmtFloatShortest(a.use(), verb == 'G')
	case 'b', 'e', 'E', 'f', 'F', 'x', 'X':
		p.unsupported("printf verb %" + string(verb) + " on a float64")
	default:
		p.badVerb(a, verb)
	}
}

// fmtFloatShortest is fmt's fmtFloat for the shortest %g: the digits
// [goFloatString] prints with an explicit sign, the sign shown under + (a
// space under the space flag), NaN and Inf padded with spaces, and zero
// padding after the sign.
func (p *printfLowering) fmtFloatShortest(v chplan.Expr, upper bool) {
	c := p.cc.c
	f := p.f
	num := c.let(cl(v), func(x chplan.Expr) chplan.Expr {
		s := goFloatString(cl(x))
		if upper {
			// %G spells only the exponent marker upper-case.
			s = fnCall(chplan.FnReplaceOne, s, lit("e"), lit("E"))
		}
		// num carries its sign: "+" for a positive value.
		return fnCall(chplan.FnIf, fnCall(chplan.FnIsNaN, cl(x)), lit("+NaN"),
			fnCall(chplan.FnIf, fnCall(chplan.FnStartsWith, cl(s), lit("-")), cl(s),
				fnCall(chplan.FnIf, fnCall(chplan.FnStartsWith, cl(s), lit("+")), cl(s), concatParts([]chplan.Expr{lit("+"), s}))))
	})
	c2 := c
	out := c2.let(num, func(n chplan.Expr) chplan.Expr {
		special := bin(chplan.OpOr, fnCall(chplan.FnEndsWith, cl(n), lit("Inf")), fnCall(chplan.FnEndsWith, cl(n), lit("NaN")))
		signed := cl(n)
		if f.space && !f.plus {
			signed = fnCall(chplan.FnIf, fnCall(chplan.FnStartsWith, cl(n), lit("+")),
				concatParts([]chplan.Expr{lit(" "), fnCall(chplan.FnSubstring, cl(n), i64(2))}), cl(n))
		}
		sub := &printfLowering{cc: p.cc, f: f}
		// NaN loses its sign unless one is asked for; Inf and NaN never
		// pad with zeros.
		specialText := signed
		if !f.space && !f.plus {
			specialText = fnCall(chplan.FnIf, fnCall(chplan.FnEndsWith, cl(n), lit("NaN")), lit("NaN"), cl(signed))
		}
		sub.f.zero = false
		sub.pad(specialText)
		specialOut := concatParts(sub.parts)
		var normalOut chplan.Expr
		if f.plus || f.space {
			normalOut = p.signedPad(cl(signed))
		} else {
			// The sign shows only when negative.
			unsigned := fnCall(chplan.FnIf, fnCall(chplan.FnStartsWith, cl(n), lit("+")), fnCall(chplan.FnSubstring, cl(n), i64(2)), cl(n))
			normalOut = fnCall(chplan.FnIf, fnCall(chplan.FnStartsWith, cl(n), lit("-")), p.signedPad(cl(n)), p.plainPad(unsigned))
		}
		return fnCall(chplan.FnIf, special, specialOut, normalOut)
	})
	p.write(out)
}

// signedPad pads a number whose first byte is its sign: under 0 with a
// width, zeros go between the sign and the digits.
func (p *printfLowering) signedPad(num chplan.Expr) chplan.Expr {
	f := p.f
	if f.zero && !f.minus && f.widPresent {
		n := fnCall(chplan.FnToInt64, fnCall(chplan.FnLength, cl(num)))
		return concatParts([]chplan.Expr{
			fnCall(chplan.FnSubstring, cl(num), i64(1), i64(1)),
			padding(f.widE(), n, true),
			fnCall(chplan.FnSubstring, num, i64(2)),
		})
	}
	return p.plainPad(num)
}

func (p *printfLowering) plainPad(s chplan.Expr) chplan.Expr {
	sub := &printfLowering{cc: p.cc, f: p.f}
	sub.pad(s)
	return concatParts(sub.parts)
}

// goCanBackquote is strconv.CanBackquote: valid UTF-8 with no backquote,
// no control character but tab, no DEL and no U+FEFF.
func (c *templateCompiler) goCanBackquote(s chplan.Expr) chplan.Expr {
	return chplan.AllOf(
		fnCall(chplan.FnIsValidUTF8, cl(s)),
		notExpr(fnCall(chplan.FnRegexMatch, cl(s), lit("[\\x00-\\x08\\x0A-\\x1F\\x7F`\\x{FEFF}]"))),
	)
}
