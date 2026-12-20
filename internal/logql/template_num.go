package logql

import (
	"math"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
)

// Numbers in a reference template: printing a float64 the way fmt does,
// and the conversions sprig's arithmetic applies to its `interface{}`
// operands — spf13/cast's ToInt64 and ToFloat64 — and the arithmetic
// itself.

// goFloatString is fmt's `%v` of a float64: strconv's shortest `%g`
// ([qlcommon.ShortestGExpr]), with `NaN`, `+Inf`, `-Inf` and a signed zero
// spelled as Go spells them.
func goFloatString(f chplan.Expr) chplan.Expr {
	general := qlcommon.ShortestGExpr(cl(f), cl(f), func(g qlcommon.ShortestGParts) chplan.Expr {
		return fnCall(chplan.FnIf, g.UseSci, g.Sci, fnCall(chplan.FnConcat, g.Sign, g.Rendered))
	})
	return fnCall(chplan.FnMultiIf,
		fnCall(chplan.FnIsNaN, cl(f)), lit("NaN"),
		fnCall(chplan.FnIsInfinite, cl(f)), fnCall(chplan.FnIf, bin(chplan.OpGt, cl(f), &chplan.LitFloat{V: 0}), lit("+Inf"), lit("-Inf")),
		// ClickHouse spells a zero with its sign, as Go does.
		bin(chplan.OpEq, cl(f), &chplan.LitFloat{V: 0}), fnCall(chplan.FnToString, cl(f)),
		general)
}

// int64Bound is 2^63, the magnitude past which a float64 has no int64
// value.
const int64Bound = 1 << 63

// goFloatToInt64 is Go's int64(f) as the amd64 instruction computes it:
// f truncated toward zero, and the "integer indefinite" MinInt64 for a NaN
// or a magnitude past the int64 range. (arm64 saturates instead, so the
// reference's own answer for those inputs depends on its build.)
func goFloatToInt64(f chplan.Expr) chplan.Expr {
	inRange := chplan.AllOf(
		notExpr(fnCall(chplan.FnIsNaN, cl(f))),
		bin(chplan.OpGe, cl(f), &chplan.LitFloat{V: -int64Bound}),
		bin(chplan.OpLt, cl(f), &chplan.LitFloat{V: int64Bound}),
	)
	return fnCall(chplan.FnIf, inRange,
		fnCall(chplan.FnToInt64, fnCall(chplan.FnIf, cl(inRange), cl(f), &chplan.LitFloat{V: 0})),
		i64(math.MinInt64))
}

// castInt64 is cast.ToInt64(v): an integer as itself, a float64 converted
// as Go converts it, a bool as 1 or 0, a string parsed by [goCastParseInt],
// and anything else (a time.Time) as 0.
func (c *templateCompiler) castInt64(v tplVal) chplan.Expr {
	switch v.typ {
	case tplInt, tplInt64, tplMonth, tplWeekday:
		return v.use()
	case tplUint8:
		return fnCall(chplan.FnToInt64, v.use())
	case tplBool:
		return fnCall(chplan.FnIf, v.use(), i64(1), i64(0))
	case tplFloat:
		return goFloatToInt64(v.use())
	case tplString:
		return c.goCastParseInt(v.use())
	}
	return i64(0)
}

// castFloat64 is cast.ToFloat64(v): a float64 as itself, an integer
// converted, a bool as 1 or 0, a string parsed by [goCastParseFloat], and
// anything else as 0.
func (c *templateCompiler) castFloat64(v tplVal) chplan.Expr {
	switch v.typ {
	case tplFloat:
		return v.use()
	case tplInt, tplInt64, tplUint8, tplMonth, tplWeekday:
		return fnCall(chplan.FnToFloat64, v.use())
	case tplBool:
		return fnCall(chplan.FnIf, v.use(), &chplan.LitFloat{V: 1}, &chplan.LitFloat{V: 0})
	case tplString:
		return c.goCastParseFloat(v.use())
	}
	return &chplan.LitFloat{V: 0}
}

// castDecimalPattern is the shape spf13/cast reads as a decimal number
// before parsing an integer: an optional sign, digits, and a fraction it
// drops.
const castDecimalPattern = `^([-+]?[0-9]*)(\.[0-9]*)?$`

// goIntSyntax is one base of strconv.ParseInt(s, 0, 64)'s syntax: the
// pattern of the unsigned text (base prefix, digits and the underscores
// Go allows between them), the prefix length, the radix, and 2^63 in that
// radix, lower-case and without leading zeros — the magnitude a negative
// value may reach and a positive one may not.
type goIntSyntax struct {
	pattern   string
	prefixLen int64
	radix     int64
	limit     string
}

var goIntSyntaxes = []goIntSyntax{
	{pattern: `^[1-9](_?[0-9])*$`, prefixLen: 0, radix: 10, limit: "9223372036854775808"},
	{pattern: `^0(_?[0-7])*$`, prefixLen: 1, radix: 8, limit: "1000000000000000000000"},
	{pattern: `^0[bB](_?[01])+$`, prefixLen: 2, radix: 2, limit: "1" + zeros(63)},
	{pattern: `^0[oO](_?[0-7])+$`, prefixLen: 2, radix: 8, limit: "1000000000000000000000"},
	{pattern: `^0[xX](_?[0-9a-fA-F])+$`, prefixLen: 2, radix: 16, limit: "8000000000000000"},
}

func zeros(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = '0'
	}
	return string(b)
}

// hexDigits orders the digits of every radix up to 16 by value.
const hexDigits = "0123456789abcdef"

// goCastParseInt is cast.ToInt64 of a string: `cast` first reduces a
// decimal-looking string to its integer part ([castDecimalPattern]), then
// parses it with strconv.ParseInt(s, 0, 64) — an optional sign, a `0b`,
// `0o`, `0x` or bare `0` (octal) prefix, digits with single underscores
// between them — and yields 0 for any text ParseInt rejects, an
// out-of-range magnitude included.
func (c *templateCompiler) goCastParseInt(s chplan.Expr) chplan.Expr {
	return c.let(s, func(src chplan.Expr) chplan.Expr {
		intPart := fnCall(chplan.FnRegexExtractFirst, cl(src), lit(`^[-+]?[0-9]*`))
		trimmed := fnCall(chplan.FnIf,
			chplan.AllOf(bin(chplan.OpGt, fnCall(chplan.FnStringPosition, cl(src), lit(".")), &chplan.LitInt{V: 0}),
				fnCall(chplan.FnRegexMatch, cl(src), lit(castDecimalPattern))),
			fnCall(chplan.FnMultiIf,
				bin(chplan.OpOr, bin(chplan.OpEq, cl(intPart), lit("-")), bin(chplan.OpEq, cl(intPart), lit("+"))),
				concatParts([]chplan.Expr{cl(intPart), lit("0")}),
				bin(chplan.OpEq, cl(intPart), lit("")), lit("0"),
				intPart),
			cl(src))
		return c.let(trimmed, func(t chplan.Expr) chplan.Expr {
			neg := fnCall(chplan.FnStartsWith, cl(t), lit("-"))
			unsigned := fnCall(chplan.FnIf,
				bin(chplan.OpOr, cl(neg), fnCall(chplan.FnStartsWith, cl(t), lit("+"))),
				fnCall(chplan.FnSubstring, cl(t), &chplan.LitInt{V: 2}), cl(t))
			return c.let(fnCall(chplan.FnTuple, unsigned, neg), func(un chplan.Expr) chplan.Expr {
				u := func() chplan.Expr { return fnCall(chplan.FnTupleElement, cl(un), &chplan.LitInt{V: 1}) }
				isNeg := func() chplan.Expr { return fnCall(chplan.FnTupleElement, cl(un), &chplan.LitInt{V: 2}) }
				args := make([]chplan.Expr, 0, 2*len(goIntSyntaxes)+1)
				for _, syn := range goIntSyntaxes {
					digits := fnCall(chplan.FnRegexReplaceFirst,
						fnCall(chplan.FnLower, fnCall(chplan.FnReplaceAll,
							fnCall(chplan.FnSubstring, u(), &chplan.LitInt{V: syn.prefixLen + 1}), lit("_"), lit(""))),
						lit("^0+"), lit(""))
					args = append(args, fnCall(chplan.FnRegexMatch, u(), lit(syn.pattern)),
						c.let(digits, func(d chplan.Expr) chplan.Expr { return goParsedInt(d, isNeg(), syn) }))
				}
				args = append(args, i64(0))
				return fnCall(chplan.FnMultiIf, args...)
			})
		})
	})
}

// goParsedInt is the Int64 value of the digit string d (lower-case, no
// leading zeros) in syn's radix, negated when neg holds, or 0 when its
// magnitude is outside the int64 range.
func goParsedInt(d, neg chplan.Expr, syn goIntSyntax) chplan.Expr {
	limitLen := &chplan.LitInt{V: int64(len(syn.limit))}
	n := fnCall(chplan.FnLength, cl(d))
	sameLen := bin(chplan.OpEq, cl(n), limitLen)
	inRange := bin(chplan.OpOr,
		bin(chplan.OpLt, n, limitLen),
		chplan.AllOf(sameLen, fnCall(chplan.FnIf, cl(neg),
			bin(chplan.OpLe, cl(d), lit(syn.limit)),
			bin(chplan.OpLt, cl(d), lit(syn.limit)))))
	acc, x := "tplacc", "tpldig"
	mag := fnCall(chplan.FnArrayFold,
		&chplan.Lambda{Params: []string{acc, x}, Body: bin(chplan.OpAdd,
			bin(chplan.OpMul, &chplan.BareIdent{Name: acc}, fnCall(chplan.FnToUInt64, &chplan.LitInt{V: syn.radix})),
			fnCall(chplan.FnToUInt64, bin(chplan.OpSub,
				fnCall(chplan.FnStringPosition, lit(hexDigits), &chplan.BareIdent{Name: x}), &chplan.LitInt{V: 1})))},
		fnCall(chplan.FnSplitByString, lit(""), fnCall(chplan.FnIf, cl(inRange), cl(d), lit(""))),
		fnCall(chplan.FnToUInt64, &chplan.LitInt{V: 0}))
	signed := fnCall(chplan.FnToInt64, mag)
	return fnCall(chplan.FnIf, inRange,
		fnCall(chplan.FnIf, neg, bin(chplan.OpSub, i64(0), cl(signed)), signed),
		i64(0))
}

// Syntax of strconv.ParseFloat(s, 64): a decimal mantissa with an optional
// exponent, a hexadecimal one with a required binary exponent, or a
// special value. Underscores may only separate digits (or follow a base
// prefix).
const (
	goFloatDecPattern = `^[+-]?(?:[0-9](?:_?[0-9])*(?:\.(?:[0-9](?:_?[0-9])*)?)?|\.[0-9](?:_?[0-9])*)(?:[eE][+-]?[0-9](?:_?[0-9])*)?$`
	goHexDigitsRun    = `[0-9a-fA-F](?:_?[0-9a-fA-F])*`
	goFloatHexPattern = `^[+-]?0[xX](?:_?` + goHexDigitsRun + `(?:\.(?:` + goHexDigitsRun + `)?)?|\.` + goHexDigitsRun + `)[pP][+-]?[0-9](?:_?[0-9])*$`
	goFloatInfPattern = `^[+-]?(?i:inf|infinity)$`
	goFloatNaNPattern = `^(?i:nan)$`
)

// goHexMantissaDigits is the number of hexadecimal digits a uint64
// mantissa holds, which is how many significant digits strconv reads of a
// hex float before it truncates.
const goHexMantissaDigits = 16

// float64 layout constants of strconv's atofHex.
const (
	float64MantBits = 52
	float64ExpBits  = 11
	float64Bias     = -1023
	// float64RoundedBits is the width atofHex rounds from: a leading 1,
	// the mantissa bits and two rounding bits.
	float64RoundedBits = 1 + float64MantBits + 2
	// float64MinExp is the smallest normal exponent.
	float64MinExp  = float64Bias + 1
	float64MaxExp  = 1<<float64ExpBits + float64Bias - 2
	float64SignBit = 63
	// strconvExpDigits bounds the exponent digits readFloat accumulates:
	// it stops adding digits once the exponent reaches 10000.
	strconvExpDigits = 5
)

// goCastParseFloat is cast.ToFloat64 of a string: strconv.ParseFloat, with
// 0 for any text it rejects — out-of-range magnitudes included, which
// ParseFloat reports as an error.
//
// A decimal text is parsed by ClickHouse after its underscores are
// dropped; the result is Go's correctly rounded value only where the
// server parses floats precisely (precise_float_parsing, the default from
// ClickHouse 26.7). A hexadecimal text is rounded on its bits
// ([templateCompiler.goHexFloat]).
func (c *templateCompiler) goCastParseFloat(s chplan.Expr) chplan.Expr {
	return c.let(s, func(src chplan.Expr) chplan.Expr {
		dec := fnCall(chplan.FnToFloat64OrZero, fnCall(chplan.FnReplaceAll, cl(src), lit("_"), lit("")))
		hex := c.goHexFloat(cl(src))
		parsed := fnCall(chplan.FnMultiIf,
			fnCall(chplan.FnRegexMatch, cl(src), lit(goFloatDecPattern)), dec,
			fnCall(chplan.FnRegexMatch, cl(src), lit(goFloatHexPattern)), hex,
			&chplan.LitFloat{V: 0})
		return c.let(parsed, func(f chplan.Expr) chplan.Expr {
			return fnCall(chplan.FnMultiIf,
				fnCall(chplan.FnRegexMatch, cl(src), lit(goFloatInfPattern)),
				fnCall(chplan.FnIf, fnCall(chplan.FnStartsWith, cl(src), lit("-")),
					&chplan.LitFloat{V: math.Inf(-1)}, &chplan.LitFloat{V: math.Inf(1)}),
				fnCall(chplan.FnRegexMatch, cl(src), lit(goFloatNaNPattern)), &chplan.LitFloat{V: math.NaN()},
				fnCall(chplan.FnIsInfinite, cl(f)), &chplan.LitFloat{V: 0},
				cl(f))
		})
	})
}

// goHexFloat is strconv's hexadecimal float parse: readFloat's mantissa
// — the first 16 significant digits, a sticky bit for any non-zero digit
// after them — and binary exponent, then atofHex's rounding to nearest
// even, done on the bits exactly as atofHex does: normalize to 55 bits
// (two rounding bits) with the sticky bit, shift right into the subnormal
// range, round, and assemble the IEEE bits. An out-of-range magnitude is
// ±Inf, which ParseFloat reports as an error.
func (c *templateCompiler) goHexFloat(s chplan.Expr) chplan.Expr {
	body := fnCall(chplan.FnLower, fnCall(chplan.FnReplaceAll, cl(s), lit("_"), lit("")))
	u64 := func(v int64) chplan.Expr { return fnCall(chplan.FnToUInt64, &chplan.LitInt{V: v}) }
	shr := func(a, k chplan.Expr) chplan.Expr { return fnCall(chplan.FnBitShiftRight, a, k) }
	shl := func(a, k chplan.Expr) chplan.Expr { return fnCall(chplan.FnBitShiftLeft, a, k) }
	and := func(a, b chplan.Expr) chplan.Expr { return fnCall(chplan.FnBitAnd, a, b) }
	or := func(a, b chplan.Expr) chplan.Expr { return fnCall(chplan.FnBitOr, a, b) }
	lowBits := func(k chplan.Expr) chplan.Expr { return bin(chplan.OpSub, shl(u64(1), k), u64(1)) }
	// sticky is m shifted right by k with every bit shifted out ORed
	// into the lowest bit.
	sticky := func(m, k chplan.Expr) chplan.Expr {
		return or(shr(cl(m), cl(k)), fnCall(chplan.FnToUInt64, bin(chplan.OpNe, and(cl(m), lowBits(cl(k))), u64(0))))
	}
	return c.let(body, func(t chplan.Expr) chplan.Expr {
		neg := fnCall(chplan.FnStartsWith, cl(t), lit("-"))
		mantText := fnCall(chplan.FnRegexExtractFirst, cl(t), lit(`0x([0-9a-f.]*)p`))
		expDigits := fnCall(chplan.FnRegexReplaceFirst, fnCall(chplan.FnRegexExtractFirst, cl(t), lit(`p[+-]?([0-9]+)$`)), lit("^0+"), lit(""))
		// readFloat stops accumulating exponent digits at 10000.
		expAbs := fnCall(chplan.FnToInt64OrZero, fnCall(chplan.FnSubstring, expDigits, i64(1), i64(strconvExpDigits)))
		expVal := fnCall(chplan.FnIf, fnCall(chplan.FnRegexMatch, cl(t), lit(`p-`)), bin(chplan.OpSub, i64(0), expAbs), cl(expAbs))
		intDigits := fnCall(chplan.FnRegexExtractFirst, cl(mantText), lit(`^[0-9a-f]*`))
		allDigits := fnCall(chplan.FnReplaceAll, cl(mantText), lit("."), lit(""))
		sig := fnCall(chplan.FnRegexReplaceFirst, cl(allDigits), lit("^0+"), lit(""))
		read := fnCall(chplan.FnSubstring, cl(sig), &chplan.LitInt{V: 1}, &chplan.LitInt{V: goHexMantissaDigits})
		trunc := fnCall(chplan.FnRegexMatch, fnCall(chplan.FnSubstring, cl(sig), &chplan.LitInt{V: goHexMantissaDigits + 1}), lit("[1-9a-f]"))
		// The point sits after intDigits digits of allDigits; the digits
		// read end after (len(allDigits) - len(sig)) + len(read) of them.
		pointShift := bin(chplan.OpSub,
			byteLen(cl(intDigits)),
			bin(chplan.OpAdd, bin(chplan.OpSub, byteLen(cl(allDigits)), byteLen(cl(sig))), byteLen(cl(read))))
		e := bin(chplan.OpAdd, bin(chplan.OpAdd, expVal, bin(chplan.OpMul, pointShift, i64(4))), i64(float64MantBits))
		acc, x := c.fresh(), c.fresh()
		mant := fnCall(chplan.FnArrayFold,
			&chplan.Lambda{Params: []string{acc, x}, Body: bin(chplan.OpAdd,
				bin(chplan.OpMul, &chplan.BareIdent{Name: acc}, u64(16)),
				fnCall(chplan.FnToUInt64, bin(chplan.OpSub,
					fnCall(chplan.FnStringPosition, lit(hexDigits), &chplan.BareIdent{Name: x}), &chplan.LitInt{V: 1})))},
			fnCall(chplan.FnSplitByString, lit(""), read),
			u64(0))
		return c.let(fnCall(chplan.FnTuple, mant, e, trunc, neg), func(st chplan.Expr) chplan.Expr {
			m0 := func() chplan.Expr { return tuple(st, 1) }
			// The mantissa's bit length: floor(log2) of its float64
			// value, one too large where that value rounded up to a
			// power of two.
			l0 := fnCall(chplan.FnLeast, i64(64), bin(chplan.OpAdd, fnCall(chplan.FnToInt64,
				fnCall(chplan.FnFloor, fnCall(chplan.FnLog2, fnCall(chplan.FnToFloat64, fnCall(chplan.FnGreatest, m0(), u64(1)))))), i64(1)))
			bitLen := c.let(l0, func(l chplan.Expr) chplan.Expr {
				return bin(chplan.OpSub, cl(l), fnCall(chplan.FnIf,
					bin(chplan.OpEq, shr(m0(), bin(chplan.OpSub, cl(l), i64(1))), u64(0)), i64(1), i64(0)))
			})
			return c.let(bitLen, func(bl chplan.Expr) chplan.Expr {
				left := fnCall(chplan.FnGreatest, bin(chplan.OpSub, i64(float64RoundedBits), cl(bl)), i64(0))
				right := fnCall(chplan.FnGreatest, bin(chplan.OpSub, cl(bl), i64(float64RoundedBits)), i64(0))
				withTrunc := or(shl(m0(), cl(left)), fnCall(chplan.FnToUInt64, tuple(st, 3)))
				normalized := fnCall(chplan.FnTuple, sticky(withTrunc, cl(right)),
					bin(chplan.OpAdd, bin(chplan.OpSub, tuple(st, 2), cl(left)), cl(right)))
				return c.let(normalized, func(n chplan.Expr) chplan.Expr {
					// Shift into the subnormal range: at most 54 steps,
					// after which the mantissa is 1.
					k := fnCall(chplan.FnLeast, fnCall(chplan.FnGreatest, bin(chplan.OpSub, i64(float64MinExp-2), tuple(n, 2)), i64(0)),
						i64(float64RoundedBits-1))
					return c.let(k, func(kk chplan.Expr) chplan.Expr {
						denorm := fnCall(chplan.FnTuple, sticky(tuple(n, 1), cl(kk)), bin(chplan.OpAdd, tuple(n, 2), cl(kk)))
						return c.let(denorm, func(d chplan.Expr) chplan.Expr {
							m := tuple(d, 1)
							roundBits := or(and(cl(m), u64(3)), and(shr(cl(m), u64(2)), u64(1)))
							up := bin(chplan.OpEq, roundBits, u64(3))
							rounded := bin(chplan.OpAdd, shr(cl(m), u64(2)), fnCall(chplan.FnToUInt64, up))
							return c.let(fnCall(chplan.FnTuple, rounded, bin(chplan.OpAdd, tuple(d, 2), i64(2))), func(r chplan.Expr) chplan.Expr {
								carry := bin(chplan.OpEq, tuple(r, 1), shl(u64(1), u64(float64MantBits+1)))
								mFinal := fnCall(chplan.FnIf, cl(carry), shr(tuple(r, 1), u64(1)), tuple(r, 1))
								expFinal := bin(chplan.OpAdd, tuple(r, 2), fnCall(chplan.FnIf, carry, i64(1), i64(0)))
								return c.let(fnCall(chplan.FnTuple, mFinal, expFinal), func(f chplan.Expr) chplan.Expr {
									mf := func() chplan.Expr { return tuple(f, 1) }
									ef := fnCall(chplan.FnIf, bin(chplan.OpEq, shr(mf(), u64(float64MantBits)), u64(0)), i64(float64Bias), tuple(f, 2))
									return c.let(ef, func(ex chplan.Expr) chplan.Expr {
										overflow := bin(chplan.OpGt, cl(ex), i64(float64MaxExp))
										bits := or(or(
											and(mf(), lowBits(u64(float64MantBits))),
											shl(fnCall(chplan.FnToUInt64, and(bin(chplan.OpSub, cl(ex), i64(float64Bias)), i64(1<<float64ExpBits-1))), u64(float64MantBits)),
										),
											shl(fnCall(chplan.FnToUInt64, tuple(st, 4)), u64(float64SignBit)))
										inf := fnCall(chplan.FnIf, tuple(st, 4), &chplan.LitFloat{V: math.Inf(-1)}, &chplan.LitFloat{V: math.Inf(1)})
										return fnCall(chplan.FnIf, overflow, inf, fnCall(chplan.FnReinterpretAsFloat64, bits))
									})
								})
							})
						})
					})
				})
			})
		})
	})
}

// goDivideByZero is the panic integer division by zero raises.
const goDivideByZero = "runtime error: integer divide by zero"

// tplIntArith lowers sprig's add / sub / mul / div / mod: each operand
// converted by cast.ToInt64, int64 arithmetic that wraps on overflow, and
// Go's truncated division. A zero divisor panics; MinInt64 / -1 wraps to
// MinInt64 (remainder 0), where ClickHouse would raise.
func tplIntArith(cc callCtx, op chplan.BinaryOp) (tplVal, error) {
	c := cc.c
	ops := make([]chplan.Expr, len(cc.args))
	for i, a := range cc.args {
		ops[i] = c.castInt64(a)
	}
	if len(ops) == 0 {
		return int64Val(i64(0)), nil
	}
	if op == chplan.OpDiv || op == chplan.OpMod {
		a, b := ops[0], ops[1]
		zero := bin(chplan.OpEq, cl(b), i64(0))
		minusOne := bin(chplan.OpEq, cl(b), i64(-1))
		safe := fnCall(chplan.FnIf, bin(chplan.OpOr, cl(zero), cl(minusOne)), i64(1), cl(b))
		var v chplan.Expr
		if op == chplan.OpDiv {
			v = fnCall(chplan.FnIf, minusOne, bin(chplan.OpSub, i64(0), cl(a)), fnCall(chplan.FnIntDiv, a, safe))
		} else {
			v = fnCall(chplan.FnIf, minusOne, i64(0), fnCall(chplan.FnModulo, a, safe))
		}
		return cc.failWhen(int64Val(v), zero, lit(goDivideByZero)), nil
	}
	out := ops[0]
	for _, o := range ops[1:] {
		out = bin(op, out, o)
	}
	return int64Val(fnCall(chplan.FnToInt64, out)), nil
}

// tplIntExtreme lowers sprig's max / min: the extreme of the operands as
// cast.ToInt64 converts them.
func tplIntExtreme(cc callCtx, fn chplan.Fn) (tplVal, error) {
	ops := make([]chplan.Expr, len(cc.args))
	for i, a := range cc.args {
		ops[i] = cc.c.castInt64(a)
	}
	if len(ops) == 1 {
		return int64Val(ops[0]), nil
	}
	return int64Val(fnCall(fn, ops...)), nil
}

// tplToInt lowers sprig's int: cast.ToInt.
func tplToInt(cc callCtx) (tplVal, error) { return intVal(cc.c.castInt64(cc.args[0])), nil }

// tplToFloat lowers sprig's float64: cast.ToFloat64.
func tplToFloat(cc callCtx) (tplVal, error) { return floatVal(cc.c.castFloat64(cc.args[0])), nil }

// tplFloatRound lowers sprig's ceil and floor: math.Ceil / math.Floor of
// cast.ToFloat64.
func tplFloatRound(fn chplan.Fn) templateFunc {
	return func(cc callCtx) (tplVal, error) {
		return floatVal(fnCall(fn, cc.c.castFloat64(cc.args[0]))), nil
	}
}

// goFloatExtreme is math.Max (max true) or math.Min of a and b: NaN when
// either is NaN, the zero of the right sign between two zeros, else the
// larger (smaller) operand.
func goFloatExtreme(a, b chplan.Expr, isMax bool) chplan.Expr {
	op := chplan.OpGt
	if !isMax {
		op = chplan.OpLt
	}
	// Between two zeros the sign decides: math.Max(+0, -0) is +0, and
	// math.Min(+0, -0) is -0. 1/x tells the zeros apart.
	signed := func(x chplan.Expr) chplan.Expr { return bin(chplan.OpDiv, &chplan.LitFloat{V: 1}, x) }
	return fnCall(chplan.FnMultiIf,
		bin(chplan.OpOr, fnCall(chplan.FnIsNaN, cl(a)), fnCall(chplan.FnIsNaN, cl(b))), &chplan.LitFloat{V: math.NaN()},
		chplan.AllOf(bin(chplan.OpEq, cl(a), &chplan.LitFloat{V: 0}), bin(chplan.OpEq, cl(b), &chplan.LitFloat{V: 0})),
		fnCall(chplan.FnIf, bin(op, signed(cl(a)), signed(cl(b))), cl(a), cl(b)),
		fnCall(chplan.FnIf, bin(op, cl(a), cl(b)), cl(a), cl(b)))
}

// tplFloatExtreme lowers sprig's maxf / minf: math.Max / math.Min folded
// over the operands as cast.ToFloat64 converts them.
func tplFloatExtreme(isMax bool) templateFunc {
	return func(cc callCtx) (tplVal, error) {
		c := cc.c
		out := c.castFloat64(cc.args[0])
		for _, a := range cc.args[1:] {
			b := c.castFloat64(a)
			out = c.let(out, func(acc chplan.Expr) chplan.Expr { return goFloatExtreme(acc, b, isMax) })
		}
		return floatVal(out), nil
	}
}

// sprigRoundOn is sprig round's default threshold: a fraction at or past
// it rounds up.
const sprigRoundOn = .5

// maxExactPowerOfTen is the largest n for which 10^n is a float64
// exactly, so math.Pow(10, ±n) is a single correctly rounded operation
// in Go and in ClickHouse alike.
const maxExactPowerOfTen = 22

// tplRound lowers sprig's `round a p [roundOn]`: with pow = 10^p and
// digit = pow·a, the fraction of digit at or past roundOn rounds it up,
// otherwise down, and the result is divided back by pow — all in float64,
// as sprig computes it.
func tplRound(cc callCtx) (tplVal, error) {
	c := cc.c
	p, err := cc.constInt(1)
	if err != nil {
		return tplVal{}, err
	}
	if p > maxExactPowerOfTen || p < -maxExactPowerOfTen {
		return tplVal{}, c.unsupported(cc.nodes[1], "a precision whose power of ten math.Pow rounds in round")
	}
	roundOn := chplan.Expr(&chplan.LitFloat{V: sprigRoundOn})
	if len(cc.args) > 2 {
		roundOn = cc.arg(2)
	}
	pow := math.Pow(10, float64(p))
	val := c.castFloat64(cc.args[0])
	v := c.let(bin(chplan.OpMul, &chplan.LitFloat{V: pow}, val), func(digit chplan.Expr) chplan.Expr {
		frac := bin(chplan.OpSub, cl(digit), fnCall(chplan.FnTrunc, cl(digit)))
		return bin(chplan.OpDiv,
			fnCall(chplan.FnIf, bin(chplan.OpGe, frac, roundOn), fnCall(chplan.FnCeil, cl(digit)), fnCall(chplan.FnFloor, cl(digit))),
			&chplan.LitFloat{V: pow})
	})
	return floatVal(v), nil
}

// letScope is a [defineFunc] that names each value it is given as a
// lambda parameter, then binds them all around an expression ([Let]), so
// a parse that reads its intermediate values many times spells each once.
type letScope struct {
	c     *templateCompiler
	names []string
	vals  []chplan.Expr
}

func (l *letScope) define(_ string, e chplan.Expr) chplan.Expr {
	name := l.c.fresh()
	l.names = append(l.names, name)
	l.vals = append(l.vals, e)
	return &chplan.BareIdent{Name: name}
}

// wrap binds the defined values, in definition order, around body.
func (l *letScope) wrap(body chplan.Expr) chplan.Expr {
	for i := len(l.names) - 1; i >= 0; i-- {
		inner := body
		body = qlcommon.Let(l.names[i], l.vals[i], func(chplan.Expr) chplan.Expr { return inner })
	}
	return body
}

// parsedWithError lowers a converter whose parse yields a float64 value
// and, where it rejects the text, an error: the value and the error text
// (empty where the parse succeeds) are computed together under one
// binding of the parse's values, and the call fails with the error.
func parsedWithError(cc callCtx, build func(define defineFunc) (value, valid, details chplan.Expr)) tplVal {
	scope := func() chplan.Expr {
		ls := &letScope{c: cc.c}
		value, valid, details := build(ls.define)
		return ls.wrap(fnCall(chplan.FnTuple, value, fnCall(chplan.FnIf, valid, lit(""), details)))
	}
	return cc.failWith(floatVal(fnCall(chplan.FnTupleElement, scope(), &chplan.LitInt{V: 1})),
		fnCall(chplan.FnTupleElement, scope(), &chplan.LitInt{V: 2}))
}

// tplBytes lowers bytes, the reference's convertBytes: humanize.ParseBytes
// of the string as a float64 ([newBytesParse]), failing the call with
// humanize's error when it rejects the text.
func tplBytes(cc callCtx) (tplVal, error) {
	return parsedWithError(cc, func(define defineFunc) (chplan.Expr, chplan.Expr, chplan.Expr) {
		p := newBytesParse(cc.arg(0), define)
		return fnCall(chplan.FnIf, p.valid, p.value, &chplan.LitFloat{V: 0}), cl(p.valid), p.details
	}), nil
}

// tplDuration lowers duration and duration_seconds, the reference's
// convertDuration: time.ParseDuration of the string in seconds
// ([newDurationParse]), failing the call with the time package's error
// when it rejects the text.
func tplDuration(cc callCtx) (tplVal, error) {
	return parsedWithError(cc, func(define defineFunc) (chplan.Expr, chplan.Expr, chplan.Expr) {
		p := newDurationParse(cc.arg(0), define)
		return p.seconds, p.valid, p.details
	}), nil
}
