package lsyntax

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dustin/go-humanize"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/util/strutil"
)

// tokenKind enumerates the LogQL lexical tokens. The set mirrors the
// terminals of the LogQL grammar.
type tokenKind int

const (
	tkEOF tokenKind = iota
	tkError

	// literals / names
	tkIdentifier
	tkString
	tkNumber       // numeric literal (str holds the text)
	tkDuration     // duration literal (dur)
	tkBytes        // byte-size literal (bytes)
	tkRange        // `[5m]` range (dur)
	tkFunctionFlag // `--strict` / `--keep-empty` (str)

	// punctuation
	tkComma
	tkOpenBrace
	tkCloseBrace
	tkOpenParen
	tkCloseParen
	tkOpenBracket
	tkCloseBracket
	tkPipe

	// match / comparison operators
	tkEq          // =
	tkNeq         // !=
	tkRe          // =~
	tkNre         // !~
	tkNpa         // !>
	tkCmpEq       // ==
	tkGt          // >
	tkGte         // >=
	tkLt          // <
	tkLte         // <=
	tkPipeExact   // |=
	tkPipeMatch   // |~
	tkPipePattern // |>

	// arithmetic / logical operators
	tkAdd
	tkSub
	tkMul
	tkDiv
	tkMod
	tkPow
	tkOr
	tkAnd
	tkUnless

	// modifier keywords
	tkBy
	tkWithout
	tkBool
	tkOffset
	tkOn
	tkIgnoring
	tkGroupLeft
	tkGroupRight

	// pipeline keywords
	tkJSON
	tkRegexp
	tkLogfmt
	tkUnpack
	tkPattern
	tkLabelFmt
	tkLineFmt
	tkDecolorize
	tkDrop
	tkKeep
	tkUnwrap

	// variants
	tkVariants
	tkOf

	// function-call tokens (str holds the canonical op string)
	tkRangeOp
	tkVectorOp
	tkConvOp
	tkVector
	tkLabelReplace
	tkIP
)

type token struct {
	kind  tokenKind
	str   string
	dur   time.Duration
	bytes uint64
	pos   int // byte offset, for error reporting
}

// keywordKinds maps the unconditional keyword identifiers to their
// token kinds. These words are always keywords and never label names.
var keywordKinds = map[string]tokenKind{
	"by":                tkBy,
	"without":           tkWithout,
	"bool":              tkBool,
	OpOffset:            tkOffset,
	OpOn:                tkOn,
	OpIgnoring:          tkIgnoring,
	OpGroupLeft:         tkGroupLeft,
	OpGroupRight:        tkGroupRight,
	OpTypeOr:            tkOr,
	OpTypeAnd:           tkAnd,
	OpTypeUnless:        tkUnless,
	OpParserTypeJSON:    tkJSON,
	OpParserTypeRegexp:  tkRegexp,
	OpParserTypeLogfmt:  tkLogfmt,
	OpParserTypeUnpack:  tkUnpack,
	OpParserTypePattern: tkPattern,
	OpFmtLabel:          tkLabelFmt,
	OpFmtLine:           tkLineFmt,
	OpDecolorize:        tkDecolorize,
	OpDrop:              tkDrop,
	OpKeep:              tkKeep,
	OpUnwrap:            tkUnwrap,
	OpVariants:          tkVariants,
	VariantsOf:          tkOf,
}

// rangeOps / vectorOps / convOps classify the function-call identifiers
// that are only treated as functions when followed by `(` (or
// `by/without (`). Otherwise they are ordinary label identifiers.
var rangeOps = map[string]struct{}{
	OpRangeTypeCount: {}, OpRangeTypeRate: {}, OpRangeTypeRateCounter: {},
	OpRangeTypeBytes: {}, OpRangeTypeBytesRate: {}, OpRangeTypeAvg: {},
	OpRangeTypeSum: {}, OpRangeTypeMin: {}, OpRangeTypeMax: {},
	OpRangeTypeStdvar: {}, OpRangeTypeStddev: {}, OpRangeTypeQuantile: {},
	OpRangeTypeFirst: {}, OpRangeTypeLast: {}, OpRangeTypeAbsent: {},
}

var vectorOps = map[string]struct{}{
	OpTypeSum: {}, OpTypeAvg: {}, OpTypeMax: {}, OpTypeMin: {},
	OpTypeCount: {}, OpTypeStddev: {}, OpTypeStdvar: {}, OpTypeBottomK: {},
	OpTypeTopK: {}, OpTypeSort: {}, OpTypeSortDesc: {}, OpTypeApproxTopK: {},
}

var convOps = map[string]tokenKind{
	OpConvBytes: tkConvOp, OpConvDuration: tkConvOp, OpConvDurationSeconds: tkConvOp,
}

// durationRune reports whether r can appear in a duration unit.
func durationRune(r rune) bool {
	switch r {
	case 'n', 'u', 'µ', 'm', 's', 'h', 'd', 'w', 'y':
		return true
	}
	return false
}

// bytesRune reports whether r can appear in a byte-size unit.
func bytesRune(r rune) bool {
	switch r {
	case 'B', 'i', 'k', 'K', 'M', 'G', 'T', 'P':
		return true
	}
	return false
}

// parseDurationText parses a LogQL duration, accepting both Prometheus
// model durations (e.g. `1d`, `2w`) and Go durations (e.g. `1h30m`).
func parseDurationText(d string) (time.Duration, bool) {
	if pd, err := model.ParseDuration(d); err == nil {
		return time.Duration(pd), true
	}
	if gd, err := time.ParseDuration(d); err == nil {
		return gd, true
	}
	return 0, false
}

// lexer tokenizes a LogQL query string into a flat token slice.
type lexer struct {
	src  string
	pos  int
	toks []token
	err  *ParseError
}

func lex(input string) ([]token, error) {
	l := &lexer{src: input}
	l.run()
	if l.err != nil {
		return nil, *l.err
	}
	return l.toks, nil
}

func (l *lexer) fail(msg string) {
	if l.err == nil {
		line, col := l.lineCol()
		pe := NewParseError(msg, line, col)
		l.err = &pe
	}
}

func (l *lexer) lineCol() (int, int) {
	line, col := 1, 1
	for i := 0; i < l.pos && i < len(l.src); i++ {
		if l.src[i] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

func (l *lexer) peekByte() byte {
	if l.pos < len(l.src) {
		return l.src[l.pos]
	}
	return 0
}

func (l *lexer) peekByteAt(off int) byte {
	if l.pos+off < len(l.src) {
		return l.src[l.pos+off]
	}
	return 0
}

// singleCharTokens maps punctuation bytes that always stand alone (no
// multi-byte operator can start with them) to their token kind.
var singleCharTokens = map[byte]tokenKind{
	'{': tkOpenBrace,
	'}': tkCloseBrace,
	'(': tkOpenParen,
	')': tkCloseParen,
	']': tkCloseBracket,
	',': tkComma,
	'+': tkAdd,
	'*': tkMul,
	'/': tkDiv,
	'%': tkMod,
	'^': tkPow,
}

// errLexerStalled is raised by run's progress invariant. It names a lexer
// defect rather than anything about the query: no input can reach it, because
// every arm of the dispatch below either consumes input or records why it
// could not.
const errLexerStalled = "lexer made no progress"

// run scans src into l.toks, terminating on the first error.
//
// PROGRESS INVARIANT. Every iteration must leave l.pos strictly greater than
// it found it. The dispatch below picks an arm by the current byte and each
// arm is individually responsible for consuming what it matched; nothing
// about that structure forces an arm to consume anything. An arm that returns
// without advancing does not produce a wrong token — it produces no answer at
// all: the loop re-reads the same byte and takes the same arm forever, and on
// every arm that emits a token that spin is also an unbounded append to
// l.toks.
//
// That failure mode is reachable from a public HTTP surface. LogQL text
// arrives from Grafana as user input, so a stalled scan is an unbounded
// allocation driven by an untrusted string — the worst shape a scanner bug
// can take, and the one hardest to attribute after the fact, since the
// process dies under the OOM killer with no query attached to it. The
// invariant turns that into a ParseError carrying the offset, which the head
// reports like any other malformed query.
//
// The same reasoning produced the single-advance walker in dotted_labels.go,
// which collapses the advance to one site rather than checking it. The
// lexer's arms compute their own end offsets from scanned runs and cannot
// share one advance, so the advance is checked instead — and the dispatch
// stays inlined here rather than extracted into a step method because the
// extraction measured 1.8-4.0% of the scan's own CPU across the three shapes
// BenchmarkLex covers, against 0.3-2.0% for the check on its own.
//
// The check does not test l.err. fail is first-wins, so an arm that recorded
// its own diagnostic without consuming — scanString on an unterminated literal
// — keeps that diagnostic and this call is a no-op.
func (l *lexer) run() {
	for l.pos < len(l.src) && l.err == nil {
		start := l.pos
		c := l.src[l.pos]
		if k, ok := singleCharTokens[c]; ok {
			l.toks = append(l.toks, token{kind: k, pos: l.pos})
			l.pos++
		} else {
			switch {
			case c == ' ' || c == '\t' || c == '\n' || c == '\r':
				l.pos++
			case c == '#':
				for l.pos < len(l.src) && l.src[l.pos] != '\n' {
					l.pos++
				}
			case c == '[':
				l.scanRange()
			case c == '"' || c == '`':
				l.scanString()
			case c == '=':
				l.scanFrom2('~', tkRe, '=', tkCmpEq, tkEq)
			case c == '!':
				l.scanBang()
			case c == '|':
				l.scanPipe()
			case c == '>':
				l.scanFrom1('=', tkGte, tkGt)
			case c == '<':
				l.scanFrom1('=', tkLte, tkLt)
			case c == '-':
				l.scanMinus()
			case isDigit(c) || (c == '.' && isDigit(l.peekByteAt(1))):
				l.scanNumber()
			case isIdentStart(c):
				l.scanIdent()
			default:
				// Non-ASCII identifier start (e.g. UTF-8 label names).
				r, _ := utf8.DecodeRuneInString(l.src[l.pos:])
				if unicode.IsLetter(r) {
					l.scanIdent()
				} else {
					l.fail("syntax error: unexpected character " + string(rune(c)))
				}
			}
		}
		if l.pos <= start {
			l.fail(errLexerStalled)
		}
	}
	l.toks = append(l.toks, token{kind: tkEOF, pos: l.pos})
}

func (l *lexer) scanFrom2(b1 byte, k1 tokenKind, b2 byte, k2, fallback tokenKind) {
	start := l.pos
	l.pos++
	switch l.peekByte() {
	case b1:
		l.pos++
		l.toks = append(l.toks, token{kind: k1, pos: start})
	case b2:
		l.pos++
		l.toks = append(l.toks, token{kind: k2, pos: start})
	default:
		l.toks = append(l.toks, token{kind: fallback, pos: start})
	}
}

func (l *lexer) scanFrom1(b1 byte, k1, fallback tokenKind) {
	start := l.pos
	l.pos++
	if l.peekByte() == b1 {
		l.pos++
		l.toks = append(l.toks, token{kind: k1, pos: start})
		return
	}
	l.toks = append(l.toks, token{kind: fallback, pos: start})
}

func (l *lexer) scanBang() {
	start := l.pos
	l.pos++
	switch l.peekByte() {
	case '=':
		l.pos++
		l.toks = append(l.toks, token{kind: tkNeq, pos: start})
	case '~':
		l.pos++
		l.toks = append(l.toks, token{kind: tkNre, pos: start})
	case '>':
		l.pos++
		l.toks = append(l.toks, token{kind: tkNpa, pos: start})
	default:
		l.fail("syntax error: unexpected '!'")
	}
}

func (l *lexer) scanPipe() {
	start := l.pos
	l.pos++
	switch l.peekByte() {
	case '=':
		l.pos++
		l.toks = append(l.toks, token{kind: tkPipeExact, pos: start})
	case '~':
		l.pos++
		l.toks = append(l.toks, token{kind: tkPipeMatch, pos: start})
	case '>':
		l.pos++
		l.toks = append(l.toks, token{kind: tkPipePattern, pos: start})
	default:
		l.toks = append(l.toks, token{kind: tkPipe, pos: start})
	}
}

func (l *lexer) scanMinus() {
	start := l.pos
	// Parser flag: `--strict` / `--keep-empty`.
	if l.peekByteAt(1) == '-' {
		j := l.pos
		for j < len(l.src) && (isLetter(l.src[j]) || l.src[j] == '-') {
			j++
		}
		flag := l.src[l.pos:j]
		if flag == OpStrict || flag == OpKeepEmpty {
			l.pos = j
			l.toks = append(l.toks, token{kind: tkFunctionFlag, str: flag, pos: start})
			return
		}
	}
	// Negative duration: `-5m`, `-1h30m`. Try to read a duration run
	// starting with the sign; if it parses, emit a DURATION token.
	if isDigit(l.peekByteAt(1)) {
		j := l.pos + 1
		for j < len(l.src) {
			r := l.src[j]
			if isDigit(r) || durationRune(rune(r)) || r == '.' {
				j++
				continue
			}
			break
		}
		if d, ok := parseDurationText(l.src[l.pos:j]); ok {
			l.pos = j
			l.toks = append(l.toks, token{kind: tkDuration, dur: d, pos: start})
			return
		}
	}
	l.pos++
	l.toks = append(l.toks, token{kind: tkSub, pos: start})
}

func (l *lexer) scanRange() {
	start := l.pos
	l.pos++ // consume '['
	j := l.pos
	for j < len(l.src) && l.src[j] != ']' {
		j++
	}
	if j >= len(l.src) {
		l.fail("missing closing ']' in duration")
		return
	}
	inner := l.src[l.pos:j]
	d, err := model.ParseDuration(inner)
	if err != nil {
		l.pos = j
		l.fail(err.Error())
		return
	}
	l.pos = j + 1 // consume ']'
	l.toks = append(l.toks, token{kind: tkRange, dur: time.Duration(d), pos: start})
}

func (l *lexer) scanString() {
	start := l.pos
	quote := l.src[l.pos]
	j := l.pos + 1
	if quote == '`' {
		for j < len(l.src) && l.src[j] != '`' {
			j++
		}
	} else {
		for j < len(l.src) {
			if l.src[j] == '\\' {
				j += 2
				continue
			}
			if l.src[j] == '"' {
				break
			}
			j++
		}
	}
	if j >= len(l.src) {
		l.fail("literal not terminated")
		return
	}
	raw := l.src[l.pos : j+1]
	l.pos = j + 1
	if !utf8.ValidString(raw) {
		l.fail("invalid UTF-8 rune")
		return
	}
	v, err := strutil.Unquote(raw)
	if err != nil {
		l.fail(err.Error())
		return
	}
	l.toks = append(l.toks, token{kind: tkString, str: v, pos: start})
}

// Radixes a numeric literal can be written in.
const (
	binaryBase  = 2
	octalBase   = 8
	decimalBase = 10
	hexBase     = 16
)

// numberRun is what one run of digits and '_' separators held.
type numberRun struct {
	end      int  // index just past the run
	digit    bool // the run held at least one digit
	under    bool // the run held at least one '_'
	badDigit byte // first decimal digit not valid in an octal or binary run, or 0
}

// numberLiteral accumulates what the scan of one numeric literal has seen.
type numberLiteral struct {
	base     int
	prefix   byte // 0 (decimal), '0' (legacy octal), 'x', 'o' or 'b'
	digits   bool // the mantissa held at least one digit
	under    bool // the literal held at least one '_'
	float    bool // the literal has a radix point or an exponent
	badDigit byte // first digit of the integer part not valid in the base, or 0
}

// take records a mantissa run and returns the index past it.
func (lit *numberLiteral) take(r numberRun) int {
	lit.digits = lit.digits || r.digit
	lit.under = lit.under || r.under
	return r.end
}

// asciiLower folds an ASCII letter to lowercase; non-letters are unchanged.
// Same trick text/scanner uses (`('a' - 'A') | ch`).
func asciiLower(b byte) byte { return ('a' - 'A') | b }

// numberFollowsWhitespace reports whether the byte immediately before start
// is whitespace. Loki's forked text/scanner (query_scanner.go) only treats
// `0b`/`0B` as a binary prefix when Scanner.ch still holds the leading `0` —
// which is true iff Scan started on that digit without skipping whitespace.
// After whitespace, Peek returns the space and the binary arm is skipped,
// producing "decimal literal has no digits". Modelling the preceding byte
// matches that quirk without carrying a shadow ch field.
func numberFollowsWhitespace(src string, start int) bool {
	if start == 0 {
		return false
	}
	switch src[start-1] {
	case ' ', '\t', '\n', '\r':
		return true
	}
	return false
}

// scanDigits reads digits and '_' separators from j. A binary, octal or
// decimal run reads every decimal digit and reports the first one the base
// does not allow, so the caller can reject it with the literal's name; a hex
// run reads hex digits.
func (l *lexer) scanDigits(j, base int) numberRun {
	r := numberRun{end: j}
	for ; r.end < len(l.src); r.end++ {
		b := l.src[r.end]
		switch {
		case b == '_':
			r.under = true
		case base == hexBase && isHexDigit(b), base != hexBase && isDigit(b):
			r.digit = true
			if base != hexBase && int(b-'0') >= base && r.badDigit == 0 {
				r.badDigit = b
			}
		default:
			return r
		}
	}
	return r
}

// litName names a numeric literal by its prefix, matching text/scanner.
func litName(prefix byte) string {
	switch prefix {
	case 'x':
		return "hexadecimal literal"
	case 'o', '0':
		return "octal literal"
	case 'b':
		return "binary literal"
	default:
		return "decimal literal"
	}
}

// separatorsValid reports whether every '_' in the numeric literal lit
// stands between two digits of the literal's base, or directly after a
// 0x / 0o / 0b prefix and before a digit.
func separatorsValid(lit string) bool {
	hex, afterPrefix := false, -1
	if len(lit) >= 2 && lit[0] == '0' {
		switch asciiLower(lit[1]) {
		case 'x':
			hex, afterPrefix = true, 2
		case 'o', 'b':
			afterPrefix = 2
		}
	}
	digit := func(k int) bool {
		if k < 0 || k >= len(lit) {
			return false
		}
		if hex {
			return isHexDigit(lit[k])
		}
		return isDigit(lit[k])
	}
	for k := 0; k < len(lit); k++ {
		if lit[k] != '_' {
			continue
		}
		if (k != afterPrefix && !digit(k-1)) || !digit(k+1) {
			return false
		}
	}
	return true
}

// scanNumber lexes a numeric literal the way Loki's query scanner does,
// then — on success — tries a duration or byte-size unit suffix. A malformed
// literal (bad exponent, misplaced '_', …) becomes a ParseError at the
// literal's start column, with Loki's message.
func (l *lexer) scanNumber() {
	start := l.pos
	end, msg := l.scanNumberLiteral(start)
	if msg != "" {
		l.pos = start
		l.fail(msg)
		return
	}
	numText := l.src[start:end]
	l.pos = end

	// Duration suffix (`5m`, `1h30m`).
	if d, consumed, ok := l.trySuffix(numText, durationRune, func(s string) (time.Duration, bool) {
		return parseDurationText(s)
	}); ok {
		l.pos = consumed
		l.toks = append(l.toks, token{kind: tkDuration, dur: d, pos: start})
		return
	}
	// Byte-size suffix (`1KB`, `1.5GiB`). Units whose first letter is an
	// exponent letter (P, E) never reach here — scanNumber already failed.
	if b, consumed, ok := l.tryBytesSuffix(numText); ok {
		l.pos = consumed
		l.toks = append(l.toks, token{kind: tkBytes, bytes: b, pos: start})
		return
	}
	l.toks = append(l.toks, token{kind: tkNumber, str: numText, pos: start})
}

// scanNumberLiteral reads the numeric literal at start and returns the index
// past it, or the scanner's error message.
func (l *lexer) scanNumberLiteral(start int) (int, string) {
	lit := numberLiteral{base: decimalBase}
	j := start
	if l.src[j] == '.' {
		lit.float = true
		j++
	} else {
		j = l.scanRadixPrefix(start, &lit)
		integer := l.scanDigits(j, lit.base)
		lit.badDigit = integer.badDigit
		j = lit.take(integer)
		if j < len(l.src) && l.src[j] == '.' {
			lit.float = true
			j++
		}
	}
	if lit.float {
		if lit.prefix == 'o' || lit.prefix == 'b' {
			return 0, "invalid radix point in " + litName(lit.prefix)
		}
		j = lit.take(l.scanDigits(j, lit.base))
	}
	if !lit.digits {
		return 0, litName(lit.prefix) + " has no digits"
	}
	j, msg := l.scanExponent(j, &lit)
	if msg != "" {
		return 0, msg
	}
	if !lit.float && lit.badDigit != 0 {
		return 0, fmt.Sprintf("invalid digit %q in %s", rune(lit.badDigit), litName(lit.prefix))
	}
	if lit.under && !separatorsValid(l.src[start:j]) {
		return 0, "'_' must separate successive digits"
	}
	return j, ""
}

// scanRadixPrefix reads a leading 0 and the radix letter after it, sets the
// literal's base and prefix, and returns the index where its digits start.
// A 0 followed by anything but x, o or a taken b is a legacy octal literal
// whose leading 0 counts as a digit. Loki's scanner takes 0b as a binary
// prefix only when the literal does not follow whitespace; after whitespace
// the b ends a digitless decimal literal.
func (l *lexer) scanRadixPrefix(start int, lit *numberLiteral) int {
	if l.src[start] != '0' {
		return start
	}
	j := start + 1
	if j == len(l.src) {
		lit.base, lit.prefix, lit.digits = octalBase, '0', true
		return j
	}
	switch asciiLower(l.src[j]) {
	case 'x':
		lit.base, lit.prefix = hexBase, 'x'
		return j + 1
	case 'o':
		lit.base, lit.prefix = octalBase, 'o'
		return j + 1
	case 'b':
		if numberFollowsWhitespace(l.src, start) {
			return j
		}
		lit.base, lit.prefix = binaryBase, 'b'
		return j + 1
	default:
		lit.base, lit.prefix, lit.digits = octalBase, '0', true
		return j
	}
}

// scanExponent reads an exponent at j, if one is there, and returns the index
// past it or the scanner's error message. An e exponent needs a decimal (or
// legacy octal) mantissa and a p exponent a hex one; the letter is taken even
// when it is wrong, so a byte unit starting with P or E (1PB, 1EB) fails here
// rather than reaching tryBytesSuffix.
func (l *lexer) scanExponent(j int, lit *numberLiteral) (int, string) {
	if j == len(l.src) || (asciiLower(l.src[j]) != 'e' && asciiLower(l.src[j]) != 'p') {
		if lit.prefix == 'x' && lit.float {
			return 0, "hexadecimal mantissa requires a 'p' exponent"
		}
		return j, ""
	}
	e := l.src[j]
	if asciiLower(e) == 'e' && lit.prefix != 0 && lit.prefix != '0' {
		return 0, fmt.Sprintf("%q exponent requires decimal mantissa", rune(e))
	}
	if asciiLower(e) == 'p' && lit.prefix != 'x' {
		return 0, fmt.Sprintf("%q exponent requires hexadecimal mantissa", rune(e))
	}
	j++
	lit.float = true
	if j < len(l.src) && (l.src[j] == '+' || l.src[j] == '-') {
		j++
	}
	run := l.scanDigits(j, decimalBase)
	if !run.digit {
		return 0, "exponent has no digits"
	}
	lit.under = lit.under || run.under
	return run.end, ""
}

// trySuffix attempts to read a unit suffix immediately following a
// number and parse number+suffix via parse. Returns the parsed value,
// the new position, and whether it succeeded (without committing l.pos).
func (l *lexer) trySuffix(num string, runeOK func(rune) bool, parse func(string) (time.Duration, bool)) (time.Duration, int, bool) {
	j := l.pos
	for j < len(l.src) {
		b := l.src[j]
		// `>` here would be indistinguishable from `>=`: the forms differ
		// only at b == 0x80, and durationRune — the only runeOK this
		// function is ever passed — rejects both the U+FFFD that byte
		// decodes to and U+0080 itself. See lexer_test.go's NOT KILLABLE
		// footer.
		if b >= utf8.RuneSelf {
			rr, sz := utf8.DecodeRuneInString(l.src[j:])
			if runeOK(rr) {
				j += sz
				continue
			}
			break
		}
		if isDigit(b) || runeOK(rune(b)) || b == '.' {
			j++
			continue
		}
		break
	}
	if j == l.pos {
		return 0, 0, false
	}
	d, ok := parse(num + l.src[l.pos:j])
	if !ok {
		return 0, 0, false
	}
	return d, j, true
}

func (l *lexer) tryBytesSuffix(num string) (uint64, int, bool) {
	j := l.pos
	for j < len(l.src) {
		b := l.src[j]
		if isDigit(b) || bytesRune(rune(b)) || b == '.' {
			j++
			continue
		}
		break
	}
	if j == l.pos {
		return 0, 0, false
	}
	v, err := humanize.ParseBytes(num + l.src[l.pos:j])
	if err != nil {
		return 0, 0, false
	}
	return v, j, true
}

func (l *lexer) scanIdent() {
	start := l.pos
	j := l.pos
	// `<=` here would be indistinguishable from `<`: the extra iteration
	// decodes the empty string to utf8.RuneError, which isIdentPart
	// rejects. See lexer_test.go's NOT KILLABLE footer.
	for j < len(l.src) {
		r, sz := utf8.DecodeRuneInString(l.src[j:])
		if isIdentPart(r) {
			j += sz
			continue
		}
		break
	}
	id := l.src[start:j]
	l.pos = j
	lower := strings.ToLower(id)

	// Function-call identifiers are only operators when followed by `(`
	// (or `by/without (`); otherwise they are ordinary label names.
	if _, ok := rangeOps[lower]; ok {
		if l.isFunction() {
			l.toks = append(l.toks, token{kind: tkRangeOp, str: lower, pos: start})
			return
		}
		l.toks = append(l.toks, token{kind: tkIdentifier, str: id, pos: start})
		return
	}
	if _, ok := vectorOps[lower]; ok {
		if l.isFunction() {
			l.toks = append(l.toks, token{kind: tkVectorOp, str: lower, pos: start})
			return
		}
		l.toks = append(l.toks, token{kind: tkIdentifier, str: id, pos: start})
		return
	}
	if _, ok := convOps[lower]; ok {
		if l.isFunction() {
			l.toks = append(l.toks, token{kind: tkConvOp, str: lower, pos: start})
			return
		}
		l.toks = append(l.toks, token{kind: tkIdentifier, str: id, pos: start})
		return
	}
	if lower == OpTypeVector {
		if l.isFunction() {
			l.toks = append(l.toks, token{kind: tkVector, pos: start})
			return
		}
		l.toks = append(l.toks, token{kind: tkIdentifier, str: id, pos: start})
		return
	}
	if lower == OpLabelReplace {
		if l.isFunction() {
			l.toks = append(l.toks, token{kind: tkLabelReplace, pos: start})
			return
		}
		l.toks = append(l.toks, token{kind: tkIdentifier, str: id, pos: start})
		return
	}
	if lower == OpFilterIP {
		if l.isFunction() {
			l.toks = append(l.toks, token{kind: tkIP, pos: start})
			return
		}
		l.toks = append(l.toks, token{kind: tkIdentifier, str: id, pos: start})
		return
	}
	if k, ok := keywordKinds[lower]; ok {
		l.toks = append(l.toks, token{kind: k, str: lower, pos: start})
		return
	}
	l.toks = append(l.toks, token{kind: tkIdentifier, str: id, pos: start})
}

// isFunction reports whether the runes after the current position (skipping
// whitespace) begin a function-call: an open parenthesis directly, or a
// `by` / `without` grouping keyword followed by `(`.
func (l *lexer) isFunction() bool {
	i := l.pos
	skip := func() {
		for i < len(l.src) {
			c := l.src[i]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
				i++
				continue
			}
			break
		}
	}
	skip()
	if i < len(l.src) && l.src[i] == '(' {
		return true
	}
	// `by` / `without`
	for _, kw := range []string{"by", "without"} {
		if strings.HasPrefix(strings.ToLower(l.src[i:]), kw) {
			end := i + len(kw)
			// Ensure it's a whole word.
			//
			// Neither `<=` nor `>=` here is distinguishable from `<`, and
			// neither is `break` in place of the `continue` below: "by" and
			// "without" share no prefix, so a source matching one cannot
			// match the other and the `continue` only ever reaches the
			// trailing `return false`. See lexer_test.go's NOT KILLABLE
			// footer.
			if end < len(l.src) {
				r, _ := utf8.DecodeRuneInString(l.src[end:])
				if isIdentPart(r) {
					continue
				}
			}
			j := end
			for j < len(l.src) {
				c := l.src[j]
				if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
					j++
					continue
				}
				break
			}
			return j < len(l.src) && l.src[j] == '('
		}
	}
	return false
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }
func isHexDigit(b byte) bool {
	return isDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
func isIdentStart(b byte) bool { return isLetter(b) || b == '_' }

// isIdentPart reports whether r continues an identifier: `_`, or a Unicode
// letter or digit. Over ASCII that is exactly [A-Za-z0-9_].
func isIdentPart(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
