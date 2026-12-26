package logql

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/chplan"
)

// UTF-8 encoding constants the rune decoder below reads bytes by.
const (
	utf8ContinuationMask    = 0xC0
	utf8ContinuationTag     = 0x80
	utf8TwoByteLead         = 0xE0
	utf8ThreeByteLead       = 0xF0
	utf8TwoBytePayload      = 0x1F
	utf8ThreeBytePayload    = 0x0F
	utf8FourBytePayload     = 0x07
	utf8ContinuationPayload = 0x3F
	utf8ContinuationBits    = 6
	asciiDel                = 0x7F
	goQuoteShortEscapeMax   = 0xFFFF
	goQuoteShortHexDigits   = 4
	goQuoteLongHexDigits    = 8
)

// goRuneChunks is s as Go's UTF-8 decoder splits it: an array holding each
// valid rune's bytes, and each byte the decoder reads as invalid on its
// own. s is split into its bytes, the bytes grouped before every byte that
// is not a continuation byte, and each group kept whole when the sequence
// its lead byte announces is valid UTF-8, with the bytes after that
// sequence — or all of them, when it is not valid — as single invalid
// bytes.
func (c *templateCompiler) goRuneChunks(s chplan.Expr) chplan.Expr {
	b, chunk := c.fresh(), c.fresh()
	bRef := &chplan.BareIdent{Name: b}
	ch := func() chplan.Expr { return &chplan.BareIdent{Name: chunk} }
	byteOf := func(e chplan.Expr) chplan.Expr { return fnCall(chplan.FnReinterpretAsUInt8, e) }
	groups := fnCall(chplan.FnArraySplit,
		&chplan.Lambda{Params: []string{b}, Body: bin(chplan.OpNe,
			fnCall(chplan.FnBitAnd, byteOf(bRef), &chplan.LitInt{V: utf8ContinuationMask}),
			&chplan.LitInt{V: utf8ContinuationTag})},
		fnCall(chplan.FnSplitByString, lit(""), s))
	lead := func() chplan.Expr { return byteOf(fnCall(chplan.FnArrayElement, ch(), &chplan.LitInt{V: 1})) }
	width := func() chplan.Expr {
		return fnCall(chplan.FnMultiIf,
			bin(chplan.OpLt, lead(), &chplan.LitInt{V: utf8.RuneSelf}), &chplan.LitInt{V: 1},
			bin(chplan.OpLt, lead(), &chplan.LitInt{V: utf8TwoByteLead}), &chplan.LitInt{V: 2},
			bin(chplan.OpLt, lead(), &chplan.LitInt{V: utf8ThreeByteLead}), &chplan.LitInt{V: 3},
			&chplan.LitInt{V: utf8.UTFMax})
	}
	head := func() chplan.Expr {
		return fnCall(chplan.FnArrayStringConcat, fnCall(chplan.FnArraySlice, ch(), &chplan.LitInt{V: 1}, width()))
	}
	split := &chplan.Lambda{Params: []string{chunk}, Body: fnCall(chplan.FnIf,
		fnCall(chplan.FnIsValidUTF8, head()),
		fnCall(chplan.FnArrayConcat, fnCall(chplan.FnArray, head()),
			fnCall(chplan.FnArraySlice, ch(), bin(chplan.OpAdd, width(), &chplan.LitInt{V: 1}))),
		ch())}
	return fnCall(chplan.FnArrayFlatten, fnCall(chplan.FnArrayMap, split, groups))
}

// padLeft is s left-padded with pad to n bytes; unlike leftPad it never
// cuts a longer s.
func padLeft(s, n chplan.Expr, pad string) chplan.Expr {
	return fnCall(chplan.FnLeftPad, s, fnCall(chplan.FnToUInt64, fnCall(chplan.FnGreatest, n,
		fnCall(chplan.FnToInt64, fnCall(chplan.FnLength, cl(s))))), lit(pad))
}

// goRuneCodePoint is the code point of a valid UTF-8 rune r.
func goRuneCodePoint(r chplan.Expr) chplan.Expr {
	at := func(i int64) chplan.Expr {
		return fnCall(chplan.FnToUInt32, fnCall(chplan.FnReinterpretAsUInt8,
			fnCall(chplan.FnSubstring, cl(r), &chplan.LitInt{V: i}, &chplan.LitInt{V: 1})))
	}
	cont := func(i int64) chplan.Expr {
		return fnCall(chplan.FnBitAnd, at(i), &chplan.LitInt{V: utf8ContinuationPayload})
	}
	shl := func(e chplan.Expr, n int64) chplan.Expr {
		return fnCall(chplan.FnBitShiftLeft, e, &chplan.LitInt{V: n * utf8ContinuationBits})
	}
	or := func(es ...chplan.Expr) chplan.Expr {
		out := es[0]
		for _, e := range es[1:] {
			out = fnCall(chplan.FnBitOr, out, e)
		}
		return out
	}
	n := fnCall(chplan.FnLength, cl(r))
	return fnCall(chplan.FnMultiIf,
		bin(chplan.OpEq, cl(n), &chplan.LitInt{V: 1}), at(1),
		bin(chplan.OpEq, cl(n), &chplan.LitInt{V: 2}), or(shl(fnCall(chplan.FnBitAnd, at(1), &chplan.LitInt{V: utf8TwoBytePayload}), 1), cont(2)),
		bin(chplan.OpEq, n, &chplan.LitInt{V: 3}), or(shl(fnCall(chplan.FnBitAnd, at(1), &chplan.LitInt{V: utf8ThreeBytePayload}), 2), shl(cont(2), 1), cont(3)),
		or(shl(fnCall(chplan.FnBitAnd, at(1), &chplan.LitInt{V: utf8FourBytePayload}), 3), shl(cont(2), 2), shl(cont(3), 1), cont(4)))
}

// goPrintClass is the character class of the runes strconv.IsPrint holds
// for, built from Go's own tables.
var goPrintClass = sync.OnceValue(func() string {
	return runeClass(func(r rune) bool { return unicode.IsPrint(r) })
})

// runeClass is a regex character class of every valid rune keep holds
// for, as ranges of `\x{…}` escapes.
func runeClass(keep func(rune) bool) string {
	var b strings.Builder
	b.WriteByte('[')
	start := rune(-1)
	flush := func(end rune) {
		if start < 0 {
			return
		}
		if start == end {
			fmt.Fprintf(&b, `\x{%X}`, start)
		} else {
			fmt.Fprintf(&b, `\x{%X}-\x{%X}`, start, end)
		}
		start = -1
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if utf8.ValidRune(r) && keep(r) {
			if start < 0 {
				start = r
			}
			continue
		}
		flush(r - 1)
	}
	flush(unicode.MaxRune)
	b.WriteByte(']')
	return b.String()
}

// goQuoteEscapes are the runes strconv.Quote writes as a backslash
// escape of one letter, and the backslash it escapes; the quote character
// itself is escaped too.
var goQuoteEscapes = []struct{ r, esc string }{
	{"\a", `\a`},
	{"\b", `\b`},
	{"\f", `\f`},
	{"\n", `\n`},
	{"\r", `\r`},
	{"\t", `\t`},
	{"\v", `\v`},
	{`\`, `\\`},
}

// goQuote is strconv.Quote(s).
func (c *templateCompiler) goQuote(s chplan.Expr) chplan.Expr { return c.goQuoteWith(s, '"', false) }

// goQuoteWith is strconv.Quote (quote `"`), QuoteRune's body (quote `'`)
// or, with asciiOnly, QuoteToASCII: s between quotes, each byte the
// decoder reads as invalid as `\xNN`, the quote and backslash escaped, a
// printable rune (an ASCII one, with asciiOnly) as itself, and any other
// rune as a one-letter escape, `\xNN` (a control byte), `\uNNNN` or
// `\UNNNNNNNN`.
func (c *templateCompiler) goQuoteWith(s chplan.Expr, quote byte, asciiOnly bool) chplan.Expr {
	if l, ok := s.(*chplan.LitString); ok {
		// A text the template fixes is quoted as it is lowered.
		return lit(goQuoteConst(l.V, quote, asciiOnly))
	}
	r := c.fresh()
	ref := func() chplan.Expr { return &chplan.BareIdent{Name: r} }
	lowerHex := func(e chplan.Expr, digits int64) chplan.Expr {
		return padLeft(fnCall(chplan.FnRegexReplaceFirst, fnCall(chplan.FnLower, fnCall(chplan.FnHex, e)), lit("^0+"), lit("")), i64(digits), "0")
	}
	cp := func() chplan.Expr { return goRuneCodePoint(ref()) }
	args := []chplan.Expr{
		chplan.AllOf(
			bin(chplan.OpEq, fnCall(chplan.FnLength, ref()), &chplan.LitInt{V: 1}),
			bin(chplan.OpGe, fnCall(chplan.FnReinterpretAsUInt8, ref()), &chplan.LitInt{V: utf8.RuneSelf}),
		),
		concatParts([]chplan.Expr{lit(`\x`), lowerHex(fnCall(chplan.FnReinterpretAsUInt8, ref()), 2)}),
		bin(chplan.OpEq, ref(), lit(string(quote))), lit(`\` + string(quote)),
	}
	for _, e := range goQuoteEscapes {
		args = append(args, bin(chplan.OpEq, ref(), lit(e.r)), lit(e.esc))
	}
	printable := fnCall(chplan.FnRegexMatch, ref(), lit(`^`+goPrintClass()+`$`))
	if asciiOnly {
		printable = chplan.AllOf(bin(chplan.OpEq, fnCall(chplan.FnLength, ref()), &chplan.LitInt{V: 1}), printable)
	}
	args = append(args,
		printable, ref(),
		bin(chplan.OpOr, bin(chplan.OpLt, cp(), &chplan.LitInt{V: ' '}), bin(chplan.OpEq, cp(), &chplan.LitInt{V: asciiDel})),
		concatParts([]chplan.Expr{lit(`\x`), lowerHex(fnCall(chplan.FnReinterpretAsUInt8, ref()), 2)}),
		bin(chplan.OpLe, cp(), &chplan.LitInt{V: goQuoteShortEscapeMax}),
		concatParts([]chplan.Expr{lit(`\u`), lowerHex(cp(), goQuoteShortHexDigits)}),
		concatParts([]chplan.Expr{lit(`\U`), lowerHex(cp(), goQuoteLongHexDigits)}))
	quoteRune := &chplan.Lambda{Params: []string{r}, Body: fnCall(chplan.FnMultiIf, args...)}
	return concatParts([]chplan.Expr{
		lit(string(quote)),
		fnCall(chplan.FnArrayStringConcat, fnCall(chplan.FnArrayMap, quoteRune, c.goRuneChunks(s))),
		lit(string(quote)),
	})
}

// goQuoteConst is [templateCompiler.goQuoteWith] of a fixed text.
func goQuoteConst(s string, quote byte, asciiOnly bool) string {
	if quote == '\'' {
		r, _ := utf8.DecodeRuneInString(s)
		if asciiOnly {
			return strconv.QuoteRuneToASCII(r)
		}
		return strconv.QuoteRune(r)
	}
	if asciiOnly {
		return strconv.QuoteToASCII(s)
	}
	return strconv.Quote(s)
}
