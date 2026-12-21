package lsyntax

import (
	"sort"
	"strings"
	"text/scanner"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dustin/go-humanize"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/util/strutil"
)

// tokenKind is one of the LogQL grammar's terminal symbols. The kinds are
// declared in the order Loki's grammar numbers its terminals, because a
// syntax error lists the tokens it expected in that order.
type tokenKind uint8

const (
	tkEOF tokenKind = iota

	tkBytes
	tkIdentifier
	tkString
	tkNumber
	tkFunctionFlag
	tkDuration
	tkRange
	tkEq
	tkRe
	tkNre
	tkNpa
	tkOpenBrace
	tkCloseBrace
	tkCloseBracket
	tkComma
	tkDot
	tkPipeMatch
	tkPipeExact
	tkPipePattern
	tkOpenParen
	tkCloseParen
	tkBy
	tkWithout
	tkCountOverTime
	tkRate
	tkRateCounter
	tkSum
	tkSort
	tkSortDesc
	tkAvg
	tkMax
	tkMin
	tkCount
	tkStddev
	tkStdvar
	tkBottomK
	tkTopK
	tkApproxTopK
	tkBytesOverTime
	tkBytesRate
	tkBool
	tkJSON
	tkRegexp
	tkLogfmt
	tkPipe
	tkLineFmt
	tkLabelFmt
	tkUnwrap
	tkAvgOverTime
	tkSumOverTime
	tkMinOverTime
	tkMaxOverTime
	tkStdvarOverTime
	tkStddevOverTime
	tkQuantileOverTime
	tkBytesConv
	tkDurationConv
	tkDurationSecondsConv
	tkFirstOverTime
	tkLastOverTime
	tkAbsentOverTime
	tkVector
	tkLabelReplace
	tkUnpack
	tkOffset
	tkPattern
	tkIP
	tkOn
	tkIgnoring
	tkGroupLeft
	tkGroupRight
	tkDecolorize
	tkDrop
	tkKeep
	tkVariants
	tkOf
	tkOr
	tkAnd
	tkUnless
	tkCmpEq
	tkNeq
	tkLt
	tkLte
	tkGt
	tkGte
	tkAdd
	tkSub
	tkMul
	tkDiv
	tkMod
	tkPow

	// tkError is not a terminal of the grammar: it ends a token stream the
	// lexer could not finish, and carries the error. No production accepts
	// it, so the parser reports that error once it reaches it.
	tkError
)

// tokenNames are the names a syntax error gives the terminals: the
// spelling of a token that has a single spelling, and the grammar's symbol
// name for the others.
var tokenNames = [...]string{
	tkEOF:                 "$end",
	tkBytes:               "BYTES",
	tkIdentifier:          "IDENTIFIER",
	tkString:              "STRING",
	tkNumber:              "NUMBER",
	tkFunctionFlag:        "FUNCTION_FLAG",
	tkDuration:            "DURATION",
	tkRange:               "RANGE",
	tkEq:                  "=",
	tkRe:                  "=~",
	tkNre:                 "!~",
	tkNpa:                 "!>",
	tkOpenBrace:           "{",
	tkCloseBrace:          "}",
	tkCloseBracket:        "]",
	tkComma:               ",",
	tkDot:                 ".",
	tkPipeMatch:           "|~",
	tkPipeExact:           "|=",
	tkPipePattern:         "|>",
	tkOpenParen:           "(",
	tkCloseParen:          ")",
	tkBy:                  "by",
	tkWithout:             "without",
	tkCountOverTime:       "COUNT_OVER_TIME",
	tkRate:                "RATE",
	tkRateCounter:         "RATE_COUNTER",
	tkSum:                 "SUM",
	tkSort:                "SORT",
	tkSortDesc:            "SORT_DESC",
	tkAvg:                 "AVG",
	tkMax:                 "MAX",
	tkMin:                 "MIN",
	tkCount:               "COUNT",
	tkStddev:              "STDDEV",
	tkStdvar:              "STDVAR",
	tkBottomK:             "BOTTOMK",
	tkTopK:                "TOPK",
	tkApproxTopK:          "APPROX_TOPK",
	tkBytesOverTime:       "BYTES_OVER_TIME",
	tkBytesRate:           "BYTES_RATE",
	tkBool:                "bool",
	tkJSON:                "json",
	tkRegexp:              "regexp",
	tkLogfmt:              "logfmt",
	tkPipe:                "|",
	tkLineFmt:             "line_format",
	tkLabelFmt:            "label_format",
	tkUnwrap:              "unwrap",
	tkAvgOverTime:         "AVG_OVER_TIME",
	tkSumOverTime:         "SUM_OVER_TIME",
	tkMinOverTime:         "MIN_OVER_TIME",
	tkMaxOverTime:         "MAX_OVER_TIME",
	tkStdvarOverTime:      "STDVAR_OVER_TIME",
	tkStddevOverTime:      "STDDEV_OVER_TIME",
	tkQuantileOverTime:    "QUANTILE_OVER_TIME",
	tkBytesConv:           "BYTES_CONV",
	tkDurationConv:        "DURATION_CONV",
	tkDurationSecondsConv: "DURATION_SECONDS_CONV",
	tkFirstOverTime:       "FIRST_OVER_TIME",
	tkLastOverTime:        "LAST_OVER_TIME",
	tkAbsentOverTime:      "ABSENT_OVER_TIME",
	tkVector:              "VECTOR",
	tkLabelReplace:        "label_replace",
	tkUnpack:              "unpack",
	tkOffset:              "offset",
	tkPattern:             "pattern",
	tkIP:                  "ip",
	tkOn:                  "on",
	tkIgnoring:            "ignoring",
	tkGroupLeft:           "group_left",
	tkGroupRight:          "group_right",
	tkDecolorize:          "decolorize",
	tkDrop:                "drop",
	tkKeep:                "keep",
	tkVariants:            "variants",
	tkOf:                  "of",
	tkOr:                  "or",
	tkAnd:                 "and",
	tkUnless:              "unless",
	tkCmpEq:               "==",
	tkNeq:                 "!=",
	tkLt:                  "<",
	tkLte:                 "<=",
	tkGt:                  ">",
	tkGte:                 ">=",
	tkAdd:                 "+",
	tkSub:                 "-",
	tkMul:                 "*",
	tkDiv:                 "/",
	tkMod:                 "%",
	tkPow:                 "^",
	tkError:               "error",
}

// String names the kind as a syntax error does.
func (k tokenKind) String() string { return tokenNames[k] }

// keywordKinds maps the words and operator characters that always stand
// for one token, in lower case: a keyword matches whatever its case.
var keywordKinds = map[string]tokenKind{
	",": tkComma, ".": tkDot, "{": tkOpenBrace, "}": tkCloseBrace, "]": tkCloseBracket,
	"(": tkOpenParen, ")": tkCloseParen, "|": tkPipe, "=": tkEq,
	"+": tkAdd, "-": tkSub, "*": tkMul, "/": tkDiv, "%": tkMod, "^": tkPow, ">": tkGt, "<": tkLt,
	"by": tkBy, "without": tkWithout, "bool": tkBool, OpOffset: tkOffset,
	OpOn: tkOn, OpIgnoring: tkIgnoring, OpGroupLeft: tkGroupLeft, OpGroupRight: tkGroupRight,
	OpTypeOr: tkOr, OpTypeAnd: tkAnd, OpTypeUnless: tkUnless,
	OpParserTypeJSON: tkJSON, OpParserTypeRegexp: tkRegexp, OpParserTypeLogfmt: tkLogfmt,
	OpParserTypeUnpack: tkUnpack, OpParserTypePattern: tkPattern,
	OpFmtLabel: tkLabelFmt, OpFmtLine: tkLineFmt, OpUnwrap: tkUnwrap,
	OpDecolorize: tkDecolorize, OpDrop: tkDrop, OpKeep: tkKeep,
	OpVariants: tkVariants, VariantsOf: tkOf,
}

// pairKinds maps the two-character operators. The scanner returns their
// first character alone, and the lexer takes the second when the two make
// one of these.
var pairKinds = map[string]tokenKind{
	"=~": tkRe, "!~": tkNre, "!>": tkNpa, "!=": tkNeq, "==": tkCmpEq,
	">=": tkGte, "<=": tkLte, "|=": tkPipeExact, "|~": tkPipeMatch, "|>": tkPipePattern,
}

// callKinds maps the function names, in lower case. A function name is that
// function's token only where a call follows it (see callFollows); anywhere
// else it is an identifier, such as a label named rate.
var callKinds = map[string]tokenKind{
	OpRangeTypeCount: tkCountOverTime, OpRangeTypeRate: tkRate, OpRangeTypeRateCounter: tkRateCounter,
	OpRangeTypeBytes: tkBytesOverTime, OpRangeTypeBytesRate: tkBytesRate,
	OpRangeTypeAvg: tkAvgOverTime, OpRangeTypeSum: tkSumOverTime, OpRangeTypeMin: tkMinOverTime,
	OpRangeTypeMax: tkMaxOverTime, OpRangeTypeStdvar: tkStdvarOverTime, OpRangeTypeStddev: tkStddevOverTime,
	OpRangeTypeQuantile: tkQuantileOverTime, OpRangeTypeFirst: tkFirstOverTime,
	OpRangeTypeLast: tkLastOverTime, OpRangeTypeAbsent: tkAbsentOverTime,
	OpTypeSum: tkSum, OpTypeAvg: tkAvg, OpTypeMax: tkMax, OpTypeMin: tkMin, OpTypeCount: tkCount,
	OpTypeStddev: tkStddev, OpTypeStdvar: tkStdvar, OpTypeBottomK: tkBottomK, OpTypeTopK: tkTopK,
	OpTypeSort: tkSort, OpTypeSortDesc: tkSortDesc, OpTypeApproxTopK: tkApproxTopK,
	OpTypeVector: tkVector, OpLabelReplace: tkLabelReplace, OpFilterIP: tkIP,
	OpConvBytes: tkBytesConv, OpConvDuration: tkDurationConv, OpConvDurationSeconds: tkDurationSecondsConv,
}

// parserFlags are the flags a `logfmt` stage takes.
var parserFlags = map[string]bool{OpStrict: true, OpKeepEmpty: true}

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

// durationText and bytesText report whether r can continue the text of a
// duration or a byte size after its leading number; flagText whether it
// can continue a parser flag after its leading `-`.
func durationText(r rune) bool { return unicode.IsNumber(r) || durationRune(r) || r == '.' }
func bytesText(r rune) bool    { return unicode.IsNumber(r) || bytesRune(r) || r == '.' }
func flagText(r rune) bool     { return r == '-' || unicode.IsLetter(r) }

// parseDurationText parses a LogQL duration, accepting both Prometheus
// model durations (e.g. `1d`, `2w`) and Go durations (e.g. `1h30m`, `-5m`).
func parseDurationText(d string) (time.Duration, bool) {
	if pd, err := model.ParseDuration(d); err == nil {
		return time.Duration(pd), true
	}
	if gd, err := time.ParseDuration(d); err == nil {
		return gd, true
	}
	return 0, false
}

// token is one lexed terminal. line and col are where a syntax error at the
// token reports it, as Loki's scanner positions it: at the token's first
// character, with a line that reads 0 when the lexer read on past the
// token's scan (a two-character operator, a unit, a flag, a range).
type token struct {
	kind      tokenKind
	str       string // an identifier's or string's text, a number's digits, a keyword or function name, a flag, or a tkError's message
	dur       time.Duration
	bytes     uint64
	line, col int
}

// lexer turns a query into tokens. text/scanner, configured as Loki's
// scanner is (Go tokens, Go white space, comments skipped), reads the
// literals and positions them; the lexer adds LogQL's rules on top:
// units, flags, negative durations, ranges, keywords and function names.
type lexer struct {
	src string
	sc  scanner.Scanner
	// bad holds the offsets of the characters the scanner raises an error
	// on reading: malformed UTF-8 and NUL.
	bad []int
	err *token // the first error raised, as the tkError that ends the stream
}

// lex tokenizes input. The stream ends with tkEOF, or with a tkError at
// the token where the scan failed.
func lex(input string) []token {
	l := &lexer{src: input, bad: unreadable(input)}
	l.sc.Init(strings.NewReader(input))
	l.sc.Error = func(_ *scanner.Scanner, msg string) { l.fail(msg) }
	var toks []token
	for {
		t := l.next()
		if l.err != nil {
			return append(toks, *l.err)
		}
		toks = append(toks, t)
		if t.kind == tkEOF {
			return toks
		}
	}
}

// unreadable returns the offsets of the characters of s the scanner
// raises an error on reading.
func unreadable(s string) []int {
	var bad []int
	for i, r := range s {
		if r == 0 || (r == utf8.RuneError && !strings.HasPrefix(s[i:], "�")) {
			bad = append(bad, i)
		}
	}
	return bad
}

// fail records msg at the scanner's current position, unless an earlier
// error was recorded: the first error is the one reported.
func (l *lexer) fail(msg string) {
	if l.err == nil {
		l.err = &token{kind: tkError, str: msg, line: l.sc.Line, col: l.sc.Column}
	}
}

// at returns a token of kind k, positioned where the scanner stands.
func (l *lexer) at(k tokenKind, str string) token {
	return token{kind: k, str: str, line: l.sc.Line, col: l.sc.Column}
}

// next lexes one token.
func (l *lexer) next() token {
	// The scanner's look-ahead before the scan is the character after the
	// previous token. Loki's scanner reads it to decide whether 0b starts
	// a binary literal.
	before := l.sc.Peek()
	class := l.sc.Scan()
	text := l.sc.TokenText()
	switch class {
	case scanner.EOF:
		return l.at(tkEOF, "")
	case scanner.Int, scanner.Float:
		return l.number(text, before)
	case scanner.String, scanner.RawString:
		return l.quoted(text)
	case '#':
		for r := l.sc.Peek(); r != '\n' && r != scanner.EOF; r = l.sc.Next() {
		}
		return l.next()
	case '[':
		return l.rangeLiteral()
	case '-':
		if t, ok := l.minus(); ok {
			return t
		}
	}
	return l.word(text)
}

// number lexes a numeric literal, with the duration or byte-size unit
// written directly after it.
func (l *lexer) number(text string, before rune) token {
	if refusesBinaryPrefix(text, before) {
		l.refuseBinaryPrefix()
		return token{}
	}
	if unit := l.lookahead(durationText); unit != "" {
		if d, ok := parseDurationText(text + unit); ok {
			return l.take(unit, token{kind: tkDuration, dur: d})
		}
	}
	if unit := l.lookahead(bytesText); unit != "" {
		if b, err := humanize.ParseBytes(text + unit); err == nil {
			return l.take(unit, token{kind: tkBytes, bytes: b})
		}
	}
	return l.at(tkNumber, text)
}

// refusesBinaryPrefix reports whether Loki's scanner refuses the 0b prefix
// text/scanner took. Loki's takes it only when the scanner's look-ahead
// before the scan was the literal's leading 0 — nothing was skipped before
// the literal — or a 1.
func refusesBinaryPrefix(text string, before rune) bool {
	return len(text) > 1 && text[0] == '0' && (text[1] == 'b' || text[1] == 'B') &&
		before != '0' && before != '1'
}

// refuseBinaryPrefix raises the error Loki's scanner raises where it
// refuses the 0b prefix: the 0 is a decimal literal without digits. The
// error replaces any text/scanner raised reading the literal as binary,
// which all stand at the literal, but not one raised before the literal.
func (l *lexer) refuseBinaryPrefix() {
	if l.err != nil && (l.err.line != l.sc.Line || l.err.col != l.sc.Column) {
		return
	}
	l.err = nil
	l.fail("decimal literal has no digits")
}

// lookahead returns the run of characters from the scanner's look-ahead on
// that keep accepts, up to white space or the end of the query. Loki's
// lexer reads the run on a copy of its scanner, which reads one character
// past a run it took any of, so that character may raise an error.
func (l *lexer) lookahead(keep func(rune) bool) string {
	start := l.sc.Pos().Offset
	end := start
	for end < len(l.src) {
		r, w := utf8.DecodeRuneInString(l.src[end:])
		if unicode.IsSpace(r) || !keep(r) {
			break
		}
		end += w
	}
	if end > start {
		l.read(end, end)
	}
	return l.src[start:end]
}

// read raises the error the scanner raises reading a character at an
// offset from first to last, if any.
func (l *lexer) read(first, last int) {
	i := sort.SearchInts(l.bad, first)
	if i == len(l.bad) || l.bad[i] > last {
		return
	}
	if l.src[l.bad[i]] == 0 {
		l.fail("invalid character NUL")
		return
	}
	l.fail("invalid UTF-8 encoding")
}

// take advances the scanner past run, the text the token t ends with, and
// positions t.
func (l *lexer) take(run string, t token) token {
	for range utf8.RuneCountInString(run) {
		l.sc.Next()
	}
	t.line, t.col = l.sc.Line, l.sc.Column
	return t
}

// quoted lexes a string literal.
func (l *lexer) quoted(text string) token {
	s, err := strutil.Unquote(text)
	if err != nil {
		l.fail(err.Error())
		return token{}
	}
	return l.at(tkString, s)
}

// rangeLiteral lexes a `[duration]` range; the scanner has read the `[`.
func (l *lexer) rangeLiteral() token {
	var inner strings.Builder
	for r := l.sc.Next(); r != scanner.EOF; r = l.sc.Next() {
		if r != ']' {
			inner.WriteRune(r)
			continue
		}
		d, err := model.ParseDuration(inner.String())
		if err != nil {
			l.fail(err.Error())
			return token{}
		}
		t := l.at(tkRange, "")
		t.dur = time.Duration(d)
		return t
	}
	l.fail("missing closing ']' in duration")
	return token{}
}

// minus lexes what a `-` starts besides subtraction: a parser flag
// (`--strict`) or a negative duration (`-5m`, `-.5ms`).
func (l *lexer) minus() (token, bool) {
	if l.sc.Peek() == '-' {
		if run := l.lookahead(flagText); parserFlags["-"+run] {
			return l.take(run, token{kind: tkFunctionFlag, str: "-" + run}), true
		}
	}
	if run := l.lookahead(durationText); run != "" {
		if d, ok := parseDurationText("-" + run); ok {
			return l.take(run, token{kind: tkDuration, dur: d}), true
		}
	}
	return token{}, false
}

// word lexes an identifier, a keyword, a function name or an operator. Any
// other character the scanner returns on its own, and any character
// literal, is an identifier, as it is to Loki.
func (l *lexer) word(text string) token {
	lower := strings.ToLower(text)
	if k, ok := callKinds[lower]; ok {
		if l.callFollows() {
			return l.at(k, lower)
		}
		return l.at(tkIdentifier, text)
	}
	if k, ok := pairKinds[strings.ToLower(text+string(l.sc.Peek()))]; ok {
		l.sc.Next()
		return l.at(k, "")
	}
	if k, ok := keywordKinds[lower]; ok {
		return l.at(k, lower)
	}
	return l.at(tkIdentifier, text)
}

// callFollows reports whether what follows the current token, past white
// space, opens a call: a `(`, or a `by` / `without` grouping and its `(`.
// Loki's lexer decides it on a copy of its scanner that reads up to the
// character after the one deciding, or through the rest of the query when
// nothing opens a call, so a malformed character there raises an error.
func (l *lexer) callFollows() bool {
	i := skipSpace(l.src, l.sc.Pos().Offset)
	rest := l.src[i:]
	if strings.HasPrefix(rest, "(") {
		l.read(i, i+1)
		return true
	}
	for _, grouping := range []string{"by", "without"} {
		if n := runePrefixLen(rest, len(grouping)); n > 0 && strings.ToLower(rest[:n]) == grouping {
			j := skipSpace(l.src, i+n)
			l.read(i, j+1)
			return strings.HasPrefix(l.src[j:], "(")
		}
	}
	l.read(i, len(l.src))
	return false
}

// skipSpace returns the offset of the first character at or after i that
// is not white space.
func skipSpace(s string, i int) int {
	for i < len(s) {
		r, w := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsSpace(r) {
			break
		}
		i += w
	}
	return i
}

// runePrefixLen returns the byte length of the first n characters of s, or
// 0 when s is shorter.
func runePrefixLen(s string, n int) int {
	i := 0
	for range n {
		if i >= len(s) {
			return 0
		}
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	return i
}
