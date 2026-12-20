package logql

import (
	"fmt"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
)

// String functions of a reference template: Go's strings package, the
// sprig string helpers the reference allows, and its own URL helpers.

func lit(s string) chplan.Expr { return &chplan.LitString{V: s} }

func i64(v int64) chplan.Expr { return fnCall(chplan.FnToInt64, &chplan.LitInt{V: v}) }

func bin(op chplan.BinaryOp, l, r chplan.Expr) chplan.Expr {
	return &chplan.Binary{Op: op, Left: l, Right: r}
}

func cl(e chplan.Expr) chplan.Expr { return chplan.CloneExpr(e) }

// byteLen is a string's length in bytes, as Go's len, typed Int64 so it
// mixes with the template's integers.
func byteLen(s chplan.Expr) chplan.Expr { return fnCall(chplan.FnToInt64, fnCall(chplan.FnLength, s)) }

// decimal is an integer's decimal text.
func decimal(e chplan.Expr) chplan.Expr { return fnCall(chplan.FnToString, e) }

// fresh names a lambda parameter no other binding of the template uses.
func (c *templateCompiler) fresh() string {
	c.lambdas++
	return fmt.Sprintf("tpl%d", c.lambdas)
}

// let binds val for body's use, so a value body reads many times is
// computed once.
func (c *templateCompiler) let(val chplan.Expr, body func(ref chplan.Expr) chplan.Expr) chplan.Expr {
	return qlcommon.Let(c.fresh(), val, body)
}

func unaryString(fn chplan.Fn) templateFunc {
	return func(cc callCtx) (tplVal, error) { return strVal(fnCall(fn, cc.arg(0))), nil }
}

// unicodeSpaceClass is the character class of the runes Go's
// strings.TrimSpace trims: unicode.IsSpace.
const unicodeSpaceClass = `\t\n\v\f\r \x{85}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}`

// trimSpacePattern matches strings.TrimSpace's leading and trailing runs.
const trimSpacePattern = `^[` + unicodeSpaceClass + `]+|[` + unicodeSpaceClass + `]+$`

func tplTrimSpace(cc callCtx) (tplVal, error) {
	return strVal(fnCall(chplan.FnRegexReplaceAll, cc.arg(0), lit(trimSpacePattern), lit(""))), nil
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
	return strVal(fnCall(chplan.FnReplaceAll, s, lit(old), newV)), nil
}

// tplStringsReplace lowers `Replace s old new n`.
func tplStringsReplace(cc callCtx) (tplVal, error) {
	s, newV := cc.arg(0), cc.arg(2)
	n, err := cc.constInt(3)
	if err != nil {
		return tplVal{}, err
	}
	switch {
	case n < 0:
		return replaceAll(cc, s, newV, 1)
	case n == 0:
		return strVal(s), nil
	case n == 1:
		old, err := cc.constStr(1, "search string")
		if err != nil {
			return tplVal{}, err
		}
		if old == "" {
			return tplVal{}, cc.c.unsupported(cc.nodes[1], "an empty search string in "+cc.name)
		}
		return strVal(fnCall(chplan.FnReplaceOne, s, lit(old), newV)), nil
	}
	return tplVal{}, cc.c.unsupported(cc.nodes[3], "a replacement count above 1 in "+cc.name)
}

// tplSprigReplace lowers `replace old new src`.
func tplSprigReplace(cc callCtx) (tplVal, error) {
	return replaceAll(cc, cc.arg(2), cc.arg(1), 0)
}

// tplTrimCutset lowers strings.Trim / TrimLeft / TrimRight for a constant
// ASCII cutset. ClickHouse trims bytes, and an ASCII byte never occurs
// inside a multi-byte UTF-8 sequence, so byte and rune trimming agree.
func tplTrimCutset(cc callCtx, sIdx, cutIdx int, fn chplan.Fn) (tplVal, error) {
	s := cc.arg(sIdx)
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
	return strVal(fnCall(fn, s, lit(cut))), nil
}

// tplTrimAffix lowers TrimPrefix / TrimSuffix and their sprig forms.
func tplTrimAffix(cc callCtx, sIdx, affixIdx int, prefix bool) (tplVal, error) {
	s, affix := cc.arg(sIdx), cc.arg(affixIdx)
	affixLen := fnCall(chplan.FnLength, cl(affix))
	if prefix {
		return strVal(fnCall(chplan.FnIf,
			fnCall(chplan.FnStartsWith, s, affix),
			fnCall(chplan.FnSubstring, cl(s), bin(chplan.OpAdd, affixLen, &chplan.LitInt{V: 1})),
			cl(s))), nil
	}
	return strVal(fnCall(chplan.FnIf,
		fnCall(chplan.FnEndsWith, s, affix),
		fnCall(chplan.FnSubstring, cl(s), &chplan.LitInt{V: 1}, bin(chplan.OpSub, fnCall(chplan.FnLength, cl(s)), affixLen)),
		cl(s))), nil
}

// tplHas lowers contains / hasPrefix / hasSuffix (needle first, haystack
// second, as sprig orders them).
func tplHas(cc callCtx, fn chplan.Fn) (tplVal, error) {
	needle, hay := cc.arg(0), cc.arg(1)
	if fn == chplan.FnStringPosition {
		// strings.Contains(s, "") is true; position(s, '') is 1.
		return boolVal(bin(chplan.OpGt, fnCall(fn, hay, needle), &chplan.LitInt{V: 0})), nil
	}
	return boolVal(fnCall(fn, hay, needle)), nil
}

// goRepeatPanic is the panic strings.Repeat raises for a negative count,
// which text/template reports as the call's error.
const goRepeatPanic = "strings: negative Repeat count"

// goRepeat is strings.Repeat(s, n) for a non-negative n; a negative n
// repeats nothing (the caller marks it as failing).
func goRepeat(s, n chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnRepeat, s, fnCall(chplan.FnToUInt64, fnCall(chplan.FnGreatest, n, i64(0))))
}

// tplIndent lowers sprig's indent / nindent: n spaces before the text and
// after every newline in it; nindent adds a leading newline.
func tplIndent(cc callCtx, leadingNewline bool) (tplVal, error) {
	n, s := cc.args[0], cc.arg(1)
	pad := func() chplan.Expr { return goRepeat(lit(" "), n.use()) }
	parts := []chplan.Expr{pad(), fnCall(chplan.FnReplaceAll, s, lit("\n"), concatParts([]chplan.Expr{lit("\n"), pad()}))}
	if leadingNewline {
		parts = append([]chplan.Expr{lit("\n")}, parts...)
	}
	return cc.failWhen(strVal(concatParts(parts)), bin(chplan.OpLt, n.use(), i64(0)), lit(goRepeatPanic)), nil
}

// tplRepeat lowers `repeat n s`.
func tplRepeat(cc callCtx) (tplVal, error) {
	n := cc.args[0]
	return cc.failWhen(strVal(goRepeat(cc.arg(1), n.use())), bin(chplan.OpLt, n.use(), i64(0)), lit(goRepeatPanic)), nil
}

// tplTrunc lowers sprig's byte-based `trunc c s`: the last -c bytes when
// c is negative and s is longer, the first c bytes when c is not and s is
// longer, else s.
func tplTrunc(cc callCtx) (tplVal, error) {
	c, s := cc.args[0], cc.args[1]
	length := func() chplan.Expr { return byteLen(s.use()) }
	return strVal(fnCall(chplan.FnMultiIf,
		chplan.AllOf(bin(chplan.OpLt, c.use(), i64(0)), bin(chplan.OpGt, bin(chplan.OpAdd, length(), c.use()), i64(0))),
		fnCall(chplan.FnSubstring, s.use(), substringOffset(bin(chplan.OpAdd, length(), c.use()))),
		chplan.AllOf(bin(chplan.OpGe, c.use(), i64(0)), bin(chplan.OpGt, length(), c.use())),
		fnCall(chplan.FnSubstring, s.use(), i64(1), c.use()),
		s.use())), nil
}

// tplAlign lowers alignLeft / alignRight: s fitted to count runes, padded
// with spaces (after it for alignLeft, before it for alignRight) or cut to
// its first (alignLeft) or last (alignRight) count runes. Runes are Go's:
// an invalid UTF-8 byte is one rune, and a cut re-encodes it as U+FFFD,
// while a padded or untouched s keeps its bytes.
func tplAlign(cc callCtx, right bool) (tplVal, error) {
	n, err := cc.constInt(0)
	if err != nil {
		return tplVal{}, err
	}
	s := cc.arg(1)
	if n < 0 {
		return strVal(s), nil
	}
	runes := fnCall(chplan.FnLengthUTF8, goRuneText(cl(s)))
	pad := fnCall(chplan.FnRepeat, lit(" "),
		fnCall(chplan.FnToUInt64, bin(chplan.OpSub, &chplan.LitInt{V: n}, cl(runes))))
	padded := concatParts([]chplan.Expr{cl(s), pad})
	cut := fnCall(chplan.FnSubstringUTF8, goRuneText(cl(s)), &chplan.LitInt{V: 1}, &chplan.LitInt{V: n})
	if right {
		padded = concatParts([]chplan.Expr{cl(pad), cl(s)})
		// The last n runes; for n == 0 the empty string.
		cut = lit("")
		if n > 0 {
			cut = fnCall(chplan.FnSubstringUTF8, goRuneText(cl(s)), &chplan.LitInt{V: -n})
		}
	}
	return strVal(fnCall(chplan.FnMultiIf,
		bin(chplan.OpEq, cl(runes), &chplan.LitInt{V: n}), s,
		bin(chplan.OpLt, runes, &chplan.LitInt{V: n}), padded,
		cut)), nil
}

// goRuneText is s as Go's []rune conversion re-encodes it: unchanged when
// valid UTF-8, otherwise with each invalid byte as U+FFFD.
func goRuneText(s chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnIf, fnCall(chplan.FnIsValidUTF8, s), cl(s), fnCall(chplan.FnGoRunes, cl(s)))
}

// goCaseTable is a per-rune case mapping as two equal-length strings for
// translateUTF8: every rune Go's unicode package maps to a different rune,
// and that rune.
type goCaseTable struct{ from, to string }

// goLowerTable / goUpperTable / goTitleTable are Go's simple case
// mappings, unicode.ToLower, unicode.ToUpper and unicode.ToTitle. They are
// spelled out rather than delegated to ClickHouse's lowerUTF8 /
// upperUTF8, which apply Unicode's full and context-sensitive mappings
// (ß uppercases to SS, a final Σ lowercases to ς) from whichever Unicode
// version the server was built with.
var (
	goLowerTable = sync.OnceValue(func() goCaseTable { return buildGoCaseTable(unicode.ToLower) })
	goUpperTable = sync.OnceValue(func() goCaseTable { return buildGoCaseTable(unicode.ToUpper) })
	goTitleTable = sync.OnceValue(func() goCaseTable { return buildGoCaseTable(unicode.ToTitle) })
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

func (t goCaseTable) apply(validUTF8 chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnTranslateUTF8, validUTF8, lit(t.from), lit(t.to))
}

// tplCase lowers ToLower / ToUpper / lower / upper: strings.ToLower and
// strings.ToUpper map each rune through Go's simple case mapping, and
// re-encode an invalid UTF-8 byte as U+FFFD.
func tplCase(cc callCtx, table func() goCaseTable) (tplVal, error) {
	return strVal(table().apply(goRuneText(cc.arg(0)))), nil
}

// goTitleSeparatorClass is the character class of the runes after which
// strings.Title title-cases a rune: an ASCII byte other than a letter, a
// digit or `_`, or a non-ASCII rune unicode.IsSpace holds for (no other
// non-ASCII rune separates words). It names code points only, so no
// Unicode table version enters it.
const goTitleSeparatorClass = `[\x00-\x2F\x3A-\x40\x5B-\x5E\x60\x7B-\x7F\x{85}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}]`

// goRunePattern matches one rune of valid UTF-8 text.
const goRunePattern = `(?s).`

// tplTitle lowers sprig's title, strings.Title: each rune that starts the
// text or follows a separator ([goTitleSeparatorClass]) is mapped through
// unicode.ToTitle, and an invalid UTF-8 byte reads as U+FFFD. ToTitle maps
// one rune to one rune, so the title-cased text's runes line up with the
// original's.
func tplTitle(cc callCtx) (tplVal, error) {
	c := cc.c
	s := cc.arg(0)
	return strVal(c.let(goRuneText(s), func(text chplan.Expr) chplan.Expr {
		runes := fnCall(chplan.FnRegexExtractAll, cl(text), lit(goRunePattern))
		return c.let(runes, func(rs chplan.Expr) chplan.Expr {
			titled := fnCall(chplan.FnRegexExtractAll, goTitleTable().apply(cl(text)), lit(goRunePattern))
			r, t, i := c.fresh(), c.fresh(), c.fresh()
			startsWord := bin(chplan.OpOr,
				bin(chplan.OpEq, &chplan.BareIdent{Name: i}, &chplan.LitInt{V: 1}),
				fnCall(chplan.FnRegexMatch,
					fnCall(chplan.FnArrayElement, cl(rs), bin(chplan.OpSub, &chplan.BareIdent{Name: i}, &chplan.LitInt{V: 1})),
					lit(`^`+goTitleSeparatorClass+`$`)))
			pick := &chplan.Lambda{Params: []string{r, t, i}, Body: fnCall(chplan.FnIf, startsWord,
				&chplan.BareIdent{Name: t}, &chplan.BareIdent{Name: r})}
			return fnCall(chplan.FnArrayStringConcat,
				fnCall(chplan.FnArrayMap, pick, cl(rs), titled, fnCall(chplan.FnArrayEnumerate, cl(rs))))
		})
	})), nil
}

// substringOffset is the 1-based substring offset of the 0-based byte
// index i, clamped to 1: ClickHouse raises on offset 0, and a branch
// whose index is out of range is evaluated even when its row is not.
func substringOffset(i chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnGreatest, bin(chplan.OpAdd, i, i64(1)), i64(1))
}

// goSliceBounds is the text of the runtime panic slicing a string out of
// range raises, after its `[`: Go's boundsError for s[:hi] past the
// length, a negative s[:hi], and s[lo:hi] with lo past hi.
const goSliceBoundsPrefix = "runtime error: slice bounds out of range ["

// tplSubstr lowers sprig's byte-based `substr start end s`: s[:end] for a
// negative start, s[start:] for a negative end or one past the length,
// else s[start:end]. An index Go's slicing rejects panics, which fails the
// call with the runtime's own text.
func tplSubstr(cc callCtx) (tplVal, error) {
	start, end, s := cc.args[0], cc.args[1], cc.args[2]
	length := func() chplan.Expr { return byteLen(s.use()) }
	lt0 := func(v tplVal) chplan.Expr { return bin(chplan.OpLt, v.use(), i64(0)) }
	noStart := lt0(start)
	toEnd := bin(chplan.OpOr, lt0(end), bin(chplan.OpGt, end.use(), length()))
	value := fnCall(chplan.FnMultiIf,
		noStart, fnCall(chplan.FnSubstring, s.use(), i64(1), fnCall(chplan.FnGreatest, end.use(), i64(0))),
		cl(toEnd), fnCall(chplan.FnSubstring, s.use(), substringOffset(start.use())),
		fnCall(chplan.FnSubstring, s.use(), substringOffset(start.use()),
			fnCall(chplan.FnGreatest, bin(chplan.OpSub, end.use(), start.use()), i64(0))))
	bounds := func(parts ...chplan.Expr) chplan.Expr {
		return concatParts(append([]chplan.Expr{lit(goSliceBoundsPrefix)}, parts...))
	}
	out := strVal(value)
	out = cc.failWhen(out, chplan.AllOf(cl(noStart), lt0(end)), bounds(lit(":"), decimal(end.use()), lit("]")))
	out = cc.failWhen(out, chplan.AllOf(cl(noStart), bin(chplan.OpGt, end.use(), length())),
		bounds(lit(":"), decimal(end.use()), lit("] with length "), decimal(length())))
	out = cc.failWhen(out, chplan.AllOf(cl(toEnd), bin(chplan.OpGt, start.use(), length())),
		bounds(decimal(start.use()), lit(":"), decimal(length()), lit("]")))
	out = cc.failWhen(out, chplan.AllOf(notExpr(cl(noStart)), notExpr(cl(toEnd)), bin(chplan.OpGt, start.use(), end.use())),
		bounds(decimal(start.use()), lit(":"), decimal(end.use()), lit("]")))
	return out, nil
}

// base64Alphabet is the character class of the standard base64 alphabet.
const base64Alphabet = `A-Za-z0-9+/`

// base64DataPattern matches the leading run of a base64 text Go's decoder
// reads as data: alphabet bytes and the newlines it skips.
const base64DataPattern = `^[` + base64Alphabet + `\r\n]*`

// base64QuantumLen is the number of base64 characters one quantum of
// three bytes encodes.
const base64QuantumLen = 4

// goBase64ErrPrefix is the text of Go's base64.CorruptInputError before
// the offset.
const goBase64ErrPrefix = "illegal base64 data at input byte "

// tplB64dec lowers sprig's b64dec: base64.StdEncoding.DecodeString,
// which skips `\r` and `\n` anywhere and requires the padding, with the
// decoder's error text as the value when it rejects the input.
//
// The decoder reads the data run ([base64DataPattern]) and stops at the
// byte after it, at offset p. With k data characters read and q = k mod
// 4 of them in the last quantum, Go's rules are:
//   - the run reaches the end: valid when q is 0, else an error at
//     len - q;
//   - the byte at p is not `=`, or q is 0 or 1: an error at p;
//   - q is 3: after the `=` only newlines may follow, else an error at
//     the first other byte;
//   - q is 2: newlines, then a second `=` must follow — the end of input
//     is an error at len, another byte an error at one before it — and
//     after it only newlines, else an error at the first other byte.
func tplB64dec(cc callCtx) (tplVal, error) {
	c := cc.c
	s := cc.arg(0)
	return strVal(c.let(s, func(src chplan.Expr) chplan.Expr {
		run := fnCall(chplan.FnRegexExtractFirst, cl(src), lit(base64DataPattern))
		return c.let(run, func(r chplan.Expr) chplan.Expr {
			n := byteLen(cl(src))
			p := byteLen(cl(r))
			data := fnCall(chplan.FnRegexReplaceAll, cl(r), lit(`[\r\n]`), lit(""))
			k := byteLen(cl(data))
			q := fnCall(chplan.FnModulo, k, i64(base64QuantumLen))
			return c.let(fnCall(chplan.FnTuple, q, p, n), func(qpn chplan.Expr) chplan.Expr {
				q := fnCall(chplan.FnTupleElement, cl(qpn), &chplan.LitInt{V: 1})
				p := func() chplan.Expr { return fnCall(chplan.FnTupleElement, cl(qpn), &chplan.LitInt{V: 2}) }
				n := func() chplan.Expr { return fnCall(chplan.FnTupleElement, cl(qpn), &chplan.LitInt{V: 3}) }
				qIs := func(v int64) chplan.Expr { return bin(chplan.OpEq, cl(q), i64(v)) }
				// after is the text past the first `=`; lead1 its leading
				// newlines; after2 the text past the byte that ends them.
				after := fnCall(chplan.FnSubstring, cl(src), bin(chplan.OpAdd, p(), i64(2)))
				lead := func(e chplan.Expr) chplan.Expr {
					return byteLen(fnCall(chplan.FnRegexExtractFirst, e, lit(`^[\r\n]*`)))
				}
				lead1 := lead(cl(after))
				afterLen := byteLen(cl(after))
				second := fnCall(chplan.FnSubstring, cl(after), bin(chplan.OpAdd, cl(lead1), i64(1)), i64(1))
				after2 := fnCall(chplan.FnSubstring, cl(after), bin(chplan.OpAdd, cl(lead1), i64(2)))
				lead2 := lead(cl(after2))
				errAt := func(off chplan.Expr) chplan.Expr {
					return concatParts([]chplan.Expr{lit(goBase64ErrPrefix), decimal(off)})
				}
				pad := fnCall(chplan.FnMultiIf, qIs(2), lit("=="), qIs(3), lit("="), lit(""))
				decoded := fnCall(chplan.FnTryBase64Decode, concatParts([]chplan.Expr{cl(data), pad}))
				atEnd := bin(chplan.OpEq, p(), n())
				eqAtP := bin(chplan.OpEq, fnCall(chplan.FnSubstring, cl(src), bin(chplan.OpAdd, p(), i64(1)), i64(1)), lit("="))
				return fnCall(chplan.FnMultiIf,
					chplan.AllOf(cl(atEnd), qIs(0)), cl(decoded),
					cl(atEnd), errAt(bin(chplan.OpSub, n(), cl(q))),
					bin(chplan.OpOr, notExpr(eqAtP), bin(chplan.OpLe, cl(q), i64(1))), errAt(p()),
					qIs(3), fnCall(chplan.FnIf, bin(chplan.OpEq, cl(lead1), cl(afterLen)), cl(decoded),
						errAt(bin(chplan.OpAdd, bin(chplan.OpAdd, p(), i64(1)), cl(lead1)))),
					bin(chplan.OpEq, cl(lead1), cl(afterLen)), errAt(n()),
					bin(chplan.OpNe, second, lit("=")), errAt(bin(chplan.OpAdd, p(), cl(lead1))),
					bin(chplan.OpEq, cl(lead2), byteLen(cl(after2))), decoded,
					errAt(bin(chplan.OpAdd, bin(chplan.OpAdd, bin(chplan.OpAdd, p(), i64(2)), cl(lead1)), lead2)))
			})
		})
	})), nil
}

// tplURLEncode lowers urlencode, url.QueryEscape: every byte but
// `A-Za-z0-9-_.~` percent-encoded in upper-case hex, a space as `+`.
func tplURLEncode(cc callCtx) (tplVal, error) {
	return strVal(fnCall(chplan.FnEncodeURLFormComponent, cc.arg(0))), nil
}

// goURLEscapeErrPrefix is the text of Go's url.EscapeError before the
// quoted escape.
const goURLEscapeErrPrefix = "invalid URL escape "

// urlEscapeLen is the length of a `%XX` escape.
const urlEscapeLen = 3

// tplURLDecode lowers urldecode, url.QueryUnescape: `+` reads as a space
// and `%XX` as the byte XX. The first `%` not followed by two hex digits
// fails the call with `invalid URL escape` and the Go-quoted text from it,
// at most three bytes.
func tplURLDecode(cc callCtx) (tplVal, error) {
	c := cc.c
	s := cc.args[0]
	// bad is the 1-based offset of the first malformed escape, 0 when
	// there is none. Bytes are read by offset, not by regex: ClickHouse's
	// regexes match no invalid UTF-8.
	bad := c.let(s.use(), func(src chplan.Expr) chplan.Expr {
		at := func(off chplan.Expr) chplan.Expr { return fnCall(chplan.FnSubstring, cl(src), off, i64(1)) }
		i := c.fresh()
		iRef := func() chplan.Expr { return &chplan.BareIdent{Name: i} }
		isHex := func(off chplan.Expr) chplan.Expr {
			return fnCall(chplan.FnRegexMatch, at(off), lit(`^[0-9A-Fa-f]$`))
		}
		malformed := &chplan.Lambda{Params: []string{i}, Body: chplan.AllOf(
			bin(chplan.OpEq, at(iRef()), lit("%")),
			notExpr(chplan.AllOf(isHex(bin(chplan.OpAdd, iRef(), i64(1))), isHex(bin(chplan.OpAdd, iRef(), i64(2))))),
		)}
		positions := fnCall(chplan.FnRange, i64(1), bin(chplan.OpAdd, byteLen(cl(src)), i64(1)))
		return fnCall(chplan.FnToInt64, fnCall(chplan.FnArrayFirstIndex, malformed, positions))
	})
	value := fnCall(chplan.FnDecodeURLFormComponent, s.use())
	escape := fnCall(chplan.FnSubstring, s.use(), cl(bad), i64(urlEscapeLen))
	return cc.failWhen(strVal(value), bin(chplan.OpGt, bad, i64(0)),
		concatParts([]chplan.Expr{lit(goURLEscapeErrPrefix), c.goQuote(escape)})), nil
}
