package logql

import (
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

// doPrintf is fmt's doPrintf over a fixed format.
func (p *printfLowering) doPrintf(format string) {
	end := len(format)
	argNum := 0
	afterIndex := false
	reordered := false
	goodArgNum := true
	argNumber := func(argNum, i int) (int, int, bool) {
		if len(format) <= i || format[i] != '[' {
			return argNum, i, false
		}
		reordered = true
		index, wid, ok := parseArgNumber(format[i:])
		if ok && 0 <= index && index < len(p.args) {
			return index, i + wid, true
		}
		goodArgNum = false
		return argNum, i + wid, ok
	}
formatLoop:
	for i := 0; i < end; {
		goodArgNum = true
		lasti := i
		for i < end && format[i] != '%' {
			i++
		}
		if i > lasti {
			p.text(format[lasti:i])
		}
		if i >= end {
			break
		}
		i++
		p.f = fmtState{}
	simpleFormat:
		for ; i < end; i++ {
			c := format[i]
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
				if 'a' <= c && c <= 'z' && argNum < len(p.args) {
					if c == 'v' {
						p.f.sharpV, p.f.sharp = p.f.sharp, false
						p.f.plusV, p.f.plus = p.f.plus, false
					}
					p.printArg(p.args[argNum], rune(c))
					argNum++
					i++
					continue formatLoop
				}
				break simpleFormat
			}
		}
		argNum, i, afterIndex = argNumber(argNum, i)
		if i < end && format[i] == '*' {
			i++
			var ok bool
			p.f.wid, ok, argNum = p.intFromArg(argNum)
			p.f.widPresent = ok
			if !ok {
				p.text("%!(BADWIDTH)")
			}
			if p.f.wid < 0 {
				p.f.wid = -p.f.wid
				p.f.minus = true
				p.f.zero = false
			}
			afterIndex = false
		} else {
			p.f.wid, p.f.widPresent, i = parsenum(format, i, end)
			if afterIndex && p.f.widPresent {
				goodArgNum = false
			}
		}
		if i+1 < end && format[i] == '.' {
			i++
			if afterIndex {
				goodArgNum = false
			}
			argNum, i, afterIndex = argNumber(argNum, i)
			if i < end && format[i] == '*' {
				i++
				var ok bool
				p.f.prec, ok, argNum = p.intFromArg(argNum)
				p.f.precPresent = ok
				if p.f.prec < 0 {
					p.f.prec = 0
					p.f.precPresent = false
				}
				if !p.f.precPresent {
					p.text("%!(BADPREC)")
				}
				afterIndex = false
			} else {
				p.f.prec, p.f.precPresent, i = parsenum(format, i, end)
				if !p.f.precPresent {
					p.f.prec = 0
					p.f.precPresent = true
				}
			}
		}
		if !afterIndex {
			argNum, i, afterIndex = argNumber(argNum, i)
		}
		if i >= end {
			p.text("%!(NOVERB)")
			break
		}
		verb, size := rune(format[i]), 1
		if verb >= utf8.RuneSelf {
			verb, size = utf8.DecodeRuneInString(format[i:])
		}
		i += size
		switch {
		case verb == '%':
			p.text("%")
		case !goodArgNum:
			p.text("%!" + string(verb) + "(BADINDEX)")
		case argNum >= len(p.args):
			p.text("%!" + string(verb) + "(MISSING)")
		case verb == 'w':
			p.unsupported("printf verb %w")
			return
		case verb == 'v':
			p.f.sharpV, p.f.sharp = p.f.sharp, false
			p.f.plusV, p.f.plus = p.f.plus, false
			fallthrough
		default:
			p.printArg(p.args[argNum], verb)
			argNum++
		}
	}
	if !reordered && argNum < len(p.args) {
		p.f = fmtState{}
		p.text("%!(EXTRA ")
		for i, a := range p.args[argNum:] {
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
}

// intFromArg is fmt's intFromArg for a `*` width or precision: the
// operand must be an integer the template fixes.
func (p *printfLowering) intFromArg(argNum int) (num int, isInt bool, newArgNum int) {
	newArgNum = argNum
	if argNum < len(p.args) {
		a := p.args[argNum]
		if a.typ.isInteger() {
			if a.k == nil {
				p.unsupported("a printf width or precision computed per row")
				return 0, false, argNum + 1
			}
			num, isInt = int(a.k.i), true
		}
		newArgNum = argNum + 1
		if tooLarge(num) {
			num, isInt = 0, false
		}
	}
	return num, isInt, newArgNum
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
	case tplTime:
		// time.Time is a fmt.Stringer: %v, %s, %q, %x and %X format its
		// String(); %#v reads its GoString.
		switch {
		case p.f.sharpV:
			p.unsupported("printf %#v of a time.Time")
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
func padding(width int, n chplan.Expr, zero bool) chplan.Expr {
	pad := " "
	if zero {
		pad = "0"
	}
	return fnCall(chplan.FnRepeat, lit(pad), fnCall(chplan.FnToUInt64, fnCall(chplan.FnGreatest, bin(chplan.OpSub, i64(int64(width)), n), i64(0))))
}

// pad is fmt's pad: b padded to the width by its rune count, on the left
// (with zeros under the 0 flag) or, under -, on the right with spaces.
func (p *printfLowering) pad(b chplan.Expr) {
	if !p.f.widPresent || p.f.wid == 0 {
		p.write(b)
		return
	}
	n := runeCount(cl(b))
	if !p.f.minus {
		p.write(padding(p.f.wid, n, p.f.zero))
		p.write(b)
		return
	}
	p.write(b)
	p.write(padding(p.f.wid, n, false))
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
		return fnCall(chplan.FnArrayStringConcat, fnCall(chplan.FnArraySlice, cl(runes), i64(1), i64(int64(p.f.prec))))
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
		s = fnCall(chplan.FnSubstring, s, i64(1), i64(int64(p.f.prec)))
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
		p.write(padding(p.f.wid, n, false))
		return
	}
	p.write(padding(p.f.wid, n, p.f.zero))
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
			p.unsupported("printf %#v of a uint8")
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
		p.fmtUnicode(v)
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
func (p *printfLowering) fmtUnicode(v chplan.Expr) {
	if p.f.sharp {
		p.unsupported("printf %#U")
		return
	}
	digits := goQuoteShortHexDigits
	if p.f.precPresent && p.f.prec > digits {
		digits = p.f.prec
	}
	u := fnCall(chplan.FnReinterpretAsUInt64, cl(v))
	hexDigits := fnCall(chplan.FnRegexReplaceFirst, fnCall(chplan.FnHex, u), lit("^0+"), lit(""))
	body := concatParts([]chplan.Expr{lit("U+"), padLeft(hexDigits, i64(int64(digits)), "0")})
	oldZero := p.f.zero
	p.f.zero = false
	p.pad(body)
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
	prec := 0
	zeroFill := false
	switch {
	case f.precPresent:
		prec = f.prec
	case f.zero && !f.minus && f.widPresent:
		zeroFill = true
	}
	body := c.let(fnCall(chplan.FnTuple, text, negative), func(t chplan.Expr) chplan.Expr {
		ds := fnCall(chplan.FnTupleElement, cl(t), &chplan.LitInt{V: 1})
		neg := fnCall(chplan.FnTupleElement, cl(t), &chplan.LitInt{V: 2})
		width := i64(int64(prec))
		if zeroFill {
			width = i64(int64(f.wid))
			if f.plus || f.space {
				width = i64(int64(f.wid - 1))
			} else if signed {
				width = bin(chplan.OpSub, i64(int64(f.wid)), fnCall(chplan.FnIf, cl(neg), i64(1), i64(0)))
			}
		}
		zeros := padLeft(cl(ds), width, "0")
		var prefix chplan.Expr = lit("")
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
	if f.precPresent && prec == 0 {
		// Precision 0 and the value 0 print only padding.
		isZero := bin(chplan.OpEq, cl(v), i64(0))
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
		if p.f.sharpV {
			p.unsupported("printf %#v of a float64")
			return
		}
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
			padding(f.wid, n, true),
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
