package ast

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"text/scanner"
	"time"
	"unicode"

	"github.com/prometheus/common/model"
)

// tokenKind enumerates the lexical token classes produced by the
// hand-written TraceQL tokenizer. The set mirrors the surface grammar's
// terminal alphabet (one kind per keyword / operator / literal class); the
// concrete integer values are private to this package.
type tokenKind int

const (
	tokEOF tokenKind = iota
	tokError

	// punctuation / grouping
	tokComma
	tokOpenBrace
	tokCloseBrace
	tokOpenParen
	tokCloseParen
	tokPipe

	// comparison / arithmetic / logical operators
	tokEq
	tokNeq
	tokRe
	tokNre
	tokGt
	tokGte
	tokLt
	tokLte
	tokAdd
	tokSub
	tokDiv
	tokMod
	tokMul
	tokPow
	tokAnd
	tokOr
	tokNot

	// structural span operators
	tokDesc       // >>
	tokAnce       // <<
	tokSibl       // ~
	tokNotChild   // !>
	tokNotParent  // !<
	tokNotDesc    // !>>
	tokNotAnce    // !<<
	tokUnionSibl  // &~
	tokUnionChild // &>
	tokUnionPar   // &<
	tokUnionDesc  // &>>
	tokUnionAnce  // &<<

	// literal value tokens
	tokString
	tokInteger
	tokFloat
	tokDuration
	tokTrue
	tokFalse
	tokNil

	// status / kind keyword literals
	tokStatusOk
	tokStatusError
	tokStatusUnset
	tokKindUnspecified
	tokKindInternal
	tokKindServer
	tokKindClient
	tokKindProducer
	tokKindConsumer

	// intrinsic keywords
	tokIDuration
	tokChildCount
	tokName
	tokStatus
	tokStatusMessage
	tokKind
	tokRootName
	tokRootServiceName
	tokRootService
	tokTraceDuration
	tokNestedSetLeft
	tokNestedSetRight
	tokNestedSetParent
	tokID
	tokTraceID
	tokSpanID
	tokParentID
	tokTimeSinceStart
	tokVersion
	tokParent

	// scope-prefix tokens
	tokParentDot
	tokResourceDot
	tokSpanDot
	tokTraceColon
	tokSpanColon
	tokEventColon
	tokLinkColon
	tokInstrColon
	tokEventDot
	tokLinkDot
	tokInstrDot
	tokDot

	// attribute identifier + its terminator
	tokIdentifier
	tokEndAttribute

	// aggregate / pipeline keywords
	tokCount
	tokAvg
	tokMax
	tokMin
	tokSum
	tokBy
	tokCoalesce
	tokSelect

	// metrics keywords
	tokRate
	tokCountOverTime
	tokMinOverTime
	tokMaxOverTime
	tokAvgOverTime
	tokSumOverTime
	tokQuantileOverTime
	tokHistogramOverTime
	tokCompare
	tokTopK
	tokBottomK
	tokWith
)

// keywordTokens maps the fixed surface spellings to their token kinds. It is
// the single source of truth for both the tokenizer (forward lookup) and the
// error renderer (reverse lookup). The spellings are dictated by the TraceQL
// language and carry no implementation expression of their own.
var keywordTokens = map[string]tokenKind{
	",":   tokComma,
	".":   tokDot,
	"{":   tokOpenBrace,
	"}":   tokCloseBrace,
	"(":   tokOpenParen,
	")":   tokCloseParen,
	"=":   tokEq,
	"!=":  tokNeq,
	"=~":  tokRe,
	"!~":  tokNre,
	">":   tokGt,
	">=":  tokGte,
	"<":   tokLt,
	"<=":  tokLte,
	"+":   tokAdd,
	"-":   tokSub,
	"/":   tokDiv,
	"%":   tokMod,
	"*":   tokMul,
	"^":   tokPow,
	"&&":  tokAnd,
	"||":  tokOr,
	"!":   tokNot,
	"|":   tokPipe,
	">>":  tokDesc,
	"<<":  tokAnce,
	"~":   tokSibl,
	"!>":  tokNotChild,
	"!<":  tokNotParent,
	"!>>": tokNotDesc,
	"!<<": tokNotAnce,
	"&~":  tokUnionSibl,
	"&>":  tokUnionChild,
	"&<":  tokUnionPar,
	"&>>": tokUnionDesc,
	"&<<": tokUnionAnce,

	"true":  tokTrue,
	"false": tokFalse,
	"nil":   tokNil,

	"ok":          tokStatusOk,
	"error":       tokStatusError,
	"unset":       tokStatusUnset,
	"unspecified": tokKindUnspecified,
	"internal":    tokKindInternal,
	"server":      tokKindServer,
	"client":      tokKindClient,
	"producer":    tokKindProducer,
	"consumer":    tokKindConsumer,

	"duration":        tokIDuration,
	"childCount":      tokChildCount,
	"name":            tokName,
	"status":          tokStatus,
	"statusMessage":   tokStatusMessage,
	"kind":            tokKind,
	"rootName":        tokRootName,
	"rootServiceName": tokRootServiceName,
	"rootService":     tokRootService,
	"traceDuration":   tokTraceDuration,
	"nestedSetLeft":   tokNestedSetLeft,
	"nestedSetRight":  tokNestedSetRight,
	"nestedSetParent": tokNestedSetParent,
	"id":              tokID,
	"traceID":         tokTraceID,
	"spanID":          tokSpanID,
	"parentID":        tokParentID,
	"timeSinceStart":  tokTimeSinceStart,
	"version":         tokVersion,
	"parent":          tokParent,

	"parent.":          tokParentDot,
	"resource.":        tokResourceDot,
	"span.":            tokSpanDot,
	"trace:":           tokTraceColon,
	"span:":            tokSpanColon,
	"event:":           tokEventColon,
	"link:":            tokLinkColon,
	"instrumentation:": tokInstrColon,
	"event.":           tokEventDot,
	"link.":            tokLinkDot,
	"instrumentation.": tokInstrDot,

	"count":               tokCount,
	"avg":                 tokAvg,
	"max":                 tokMax,
	"min":                 tokMin,
	"sum":                 tokSum,
	"by":                  tokBy,
	"coalesce":            tokCoalesce,
	"select":              tokSelect,
	"rate":                tokRate,
	"count_over_time":     tokCountOverTime,
	"min_over_time":       tokMinOverTime,
	"max_over_time":       tokMaxOverTime,
	"avg_over_time":       tokAvgOverTime,
	"sum_over_time":       tokSumOverTime,
	"quantile_over_time":  tokQuantileOverTime,
	"histogram_over_time": tokHistogramOverTime,
	"compare":             tokCompare,
	"topk":                tokTopK,
	"bottomk":             tokBottomK,
	"with":                tokWith,
}

// tokenSpelling is the reverse of keywordTokens, used to render expected-token
// names in parse errors ("expected }" rather than "expected token 4").
var tokenSpelling = func() map[tokenKind]string {
	m := make(map[tokenKind]string, len(keywordTokens))
	for s, k := range keywordTokens {
		// keep the first spelling we see; aliases (e.g. operators) are unique
		if _, ok := m[k]; !ok {
			m[k] = s
		}
	}
	m[tokEOF] = "$end"
	m[tokString] = "string"
	m[tokInteger] = "integer"
	m[tokFloat] = "float"
	m[tokDuration] = "duration"
	m[tokIdentifier] = "identifier"
	m[tokEndAttribute] = "end of attribute"
	return m
}()

func (k tokenKind) String() string {
	if s, ok := tokenSpelling[k]; ok {
		return s
	}
	return fmt.Sprintf("token(%d)", int(k))
}

// token is one lexical unit. Its value is str for a string literal, an
// identifier or raw text, and num for a number: an integer literal as is, a
// duration literal's nanoseconds, and a float literal's IEEE 754 bits. A
// parse holds a token per token of the query read so far, so the token is
// kept small: the three numbers share one field, and positions are 32-bit.
type token struct {
	kind tokenKind
	str  string
	num  int64
	line int32
	col  int32
}

// integer returns an integer literal's value.
func (t token) integer() int { return int(t.num) }

// float returns a float literal's value.
func (t token) float() float64 {
	return math.Float64frombits(uint64(t.num)) //nolint:gosec // G115: num holds the float's bits; the conversion reinterprets them.
}

// duration returns a duration literal's value.
func (t token) duration() time.Duration { return time.Duration(t.num) }

// floatToken builds a float literal's token.
func floatToken(f float64, line, col int32) token {
	return token{kind: tokFloat, num: int64(math.Float64bits(f)), line: line, col: col} //nolint:gosec // G115: num holds the float's bits; the conversion reinterprets them.
}

const escapeRunes = `\"`

// longestScopePrefix is the length of "resource.", the longest scope prefix
// that tryScopeAttribute must be willing to look ahead across.
const longestScopePrefix = 9

// lexer wraps a text/scanner with the stateful attribute-parsing mode TraceQL
// needs: once a scope-introducing token (`.`, `span.`, `parent.`, …) is seen,
// the following run of attribute runes is consumed verbatim as a single
// identifier rather than re-tokenised.
type lexer struct {
	scanner scanner.Scanner
	src     *sourceReader
	errs    []error

	parsingAttribute bool
	currentScope     tokenKind
}

func newLexer(input string) *lexer {
	l := &lexer{src: &sourceReader{input: input}}
	l.scanner.Init(l.src)
	l.scanner.Error = func(_ *scanner.Scanner, msg string) {
		l.errs = append(l.errs, errors.New(msg))
	}
	return l
}

// tokenSource reads the input one token at a time, for a parser that reads
// tokens only as far as it parses (parser.at). A source reports the same
// failures, at the same token, as reading the whole input up front would.
type tokenSource struct {
	lexer *lexer
	// open counts the parentheses not yet closed. More than
	// MaxNestingDepth open at once is refused at the one past it, before
	// the rest of the input is read (MaxNestingDepth).
	open int
	done bool
}

func newTokenSource(input string) *tokenSource {
	return &tokenSource{lexer: newLexer(input)}
}

// next returns the next token. The error is the input's first lexical
// failure, or the nesting-depth error at the parenthesis past
// MaxNestingDepth. Past the end of the input, next returns tokEOF.
func (s *tokenSource) next() (token, error) {
	if s.done {
		return token{kind: tokEOF}, nil
	}
	l := s.lexer
	t := l.next()
	if t.kind == tokError {
		s.done = true
		if len(l.errs) > 0 {
			return token{}, l.errs[0]
		}
		return token{}, errors.New("lexer error")
	}
	switch t.kind {
	case tokOpenParen:
		if s.open++; s.open > MaxNestingDepth {
			s.done = true
			return token{}, newParseError(nestingDepthMessage(), int(t.line), int(t.col))
		}
	case tokCloseParen:
		// A `)` with nothing open is a syntax error the parser reports;
		// counting it would let a run of them buy room for more `(`.
		s.open = max(s.open-1, 0)
	case tokEOF:
		s.done = true
		// The scanner reports some malformed input without a token
		// error; that is the input's failure once it is all read.
		if len(l.errs) > 0 {
			return token{}, l.errs[0]
		}
	}
	return t, nil
}

// drain reads the rest of the input without keeping it, and returns the
// failure next would report on the way, if any.
func (s *tokenSource) drain() error {
	for !s.done {
		if _, err := s.next(); err != nil {
			return err
		}
	}
	return nil
}

// tokenize reads the whole input into a token slice terminated by a single
// tokEOF. A non-nil error is the first failure tokenSource reports.
func tokenize(input string) ([]token, error) {
	src := newTokenSource(input)
	var toks []token
	for {
		t, err := src.next()
		if err != nil {
			return nil, err
		}
		toks = appendDoubling(toks, t, len(input)+1)
		if t.kind == tokEOF {
			return toks, nil
		}
	}
}

func (l *lexer) pos() (line, col int32) {
	return toInt32(l.scanner.Line), toInt32(l.scanner.Column)
}

// toInt32 narrows a position, a count or a height the parser keeps, each of
// which the query's length bounds. A query long enough to overflow one is
// gigabytes past what any transport admits, so reaching it is a defect.
func toInt32(v int) int32 {
	if v < math.MinInt32 || v > math.MaxInt32 {
		panic(fmt.Sprintf("traceql parser: %d does not fit the parser's 32-bit positions", v))
	}
	return int32(v)
}

func (l *lexer) errf(format string, args ...any) token {
	line, col := l.pos()
	l.errs = append(l.errs, fmt.Errorf(format, args...))
	return token{kind: tokError, line: line, col: col}
}

// next returns the next token, advancing the underlying scanner. It mirrors
// the TraceQL lexing rules: attribute-mode capture, multi-rune operator
// disambiguation, and duration-aware number scanning.
func (l *lexer) next() token {
	line, col := l.pos()

	// Attribute mode ends as soon as the next rune can't belong to an
	// attribute name; emit the synthetic terminator the grammar expects.
	if l.parsingAttribute && !allowedInBareAttribute(l.scanner.Peek()) {
		l.parsingAttribute = false
		return token{kind: tokEndAttribute, line: line, col: col}
	}

	if l.parsingAttribute {
		if scopeTok, ok := l.tryScopeAttribute(); ok {
			l.currentScope = scopeTok
			return token{kind: scopeTok, line: line, col: col}
		}
		name, err := l.parseAttribute()
		if err != nil {
			return l.errf("%s", err.Error())
		}
		return token{kind: tokIdentifier, str: name, line: line, col: col}
	}

	r := l.scanner.Scan()
	line, col = l.pos()
	switch r {
	case scanner.EOF:
		return token{kind: tokEOF, line: line, col: col}

	case scanner.String, scanner.RawString:
		unquoted, err := strconv.Unquote(l.scanner.TokenText())
		if err != nil {
			return l.errf("%s", err.Error())
		}
		return token{kind: tokString, str: unquoted, line: line, col: col}

	case scanner.Int:
		text := l.scanner.TokenText()
		if d, ok := l.tryScanDuration(text); ok {
			return token{kind: tokDuration, num: int64(d), line: line, col: col}
		}
		n, err := strconv.Atoi(text)
		if err != nil {
			return l.errf("%s", err.Error())
		}
		return token{kind: tokInteger, num: int64(n), line: line, col: col}

	case scanner.Float:
		text := l.scanner.TokenText()
		if d, ok := l.tryScanDuration(text); ok {
			return token{kind: tokDuration, num: int64(d), line: line, col: col}
		}
		f, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return l.errf("%s", err.Error())
		}
		return floatToken(f, line, col)
	}

	// Greedily extend the current text with following runes as long as the
	// accumulated string is a known multi-rune token; this disambiguates
	// prefixes such as `&` < `&>` < `&>>` and `span` < `span.`.
	multi := tokenKind(0)
	haveMulti := false
	var text strings.Builder
	text.WriteString(l.scanner.TokenText())
	for {
		text.WriteString(string(l.scanner.Peek()))
		k, ok := keywordTokens[text.String()]
		if !ok {
			break
		}
		multi, haveMulti = k, true
		l.scanner.Next()
	}

	if haveMulti {
		if isScopeToken(multi) {
			l.currentScope = multi
		}
		l.parsingAttribute = startsAttribute(multi)
		return token{kind: multi, line: line, col: col}
	}

	if k, ok := keywordTokens[l.scanner.TokenText()]; ok {
		l.parsingAttribute = startsAttribute(k)
		return token{kind: k, line: line, col: col}
	}

	// Anything else is a bare identifier (resolved later against the
	// intrinsic table, or rejected as unknown).
	return token{kind: tokIdentifier, str: l.scanner.TokenText(), line: line, col: col}
}

// parseAttribute consumes a run of attribute runes — including quoted
// segments — into a single name string.
func (l *lexer) parseAttribute() (string, error) {
	var sb strings.Builder
	for {
		r := l.scanner.Peek()
		switch {
		case r == '"':
			s, err := l.parseQuotedAttribute()
			if err != nil {
				return "", err
			}
			sb.WriteString(s)
		case allowedInBareAttribute(r):
			sb.WriteRune(l.scanner.Next())
		default:
			return sb.String(), nil
		}
	}
}

func (l *lexer) parseQuotedAttribute() (string, error) {
	var sb strings.Builder
	l.scanner.Next() // opening quote
	for {
		r := l.scanner.Peek()
		if r == scanner.EOF {
			return "", errors.New(`unexpected EOF, expecting "`)
		}
		if r == '"' {
			l.scanner.Next()
			return sb.String(), nil
		}
		if r == '\\' {
			l.scanner.Next()
			if strings.ContainsRune(escapeRunes, l.scanner.Peek()) {
				sb.WriteRune(l.scanner.Next())
				continue
			}
			return "", errors.New("invalid escape sequence")
		}
		sb.WriteRune(l.scanner.Next())
	}
}

// tryScopeAttribute peeks (without consuming on failure) for an inner scope
// prefix — `span.` or `resource.` — that may follow `parent.`. It returns the
// scope token and consumes it only when the lookahead succeeds.
func (l *lexer) tryScopeAttribute() (tokenKind, bool) {
	p := l.probe()
	prefix := scopePrefix(&p)
	if p.fellBack {
		p = l.probeCopy()
		prefix = scopePrefix(&p)
		l.endProbeCopy()
	}

	k := keywordTokens[prefix]
	if (k == tokSpanDot || k == tokResourceDot) && l.currentScope == tokParentDot {
		for i := 0; i < len(prefix); i++ {
			l.scanner.Next()
		}
		return k, true
	}
	return 0, false
}

// scopePrefix reads from p the run of attribute runes up to and including
// the first '.', or what of it precedes a rune that cannot continue it.
func scopePrefix(p *runeProbe) string {
	var sb strings.Builder
	for p.Peek() != scanner.EOF {
		r := p.Peek()
		if r == '.' {
			sb.WriteRune(p.Next())
			break
		}
		if !allowedInBareAttribute(r) {
			break
		}
		// `>=` here would be indistinguishable from `>`: the '.' arm above
		// fires first, so sb holds at most len(prefix)-1 bytes while a
		// dot-terminated prefix is being scanned, and the only two prefixes
		// tryScopeAttribute acts on are 5 and 9 bytes long. Both forms build
		// them, and every longer run ends on a string no keyword matches.
		// See lexer_mutation_test.go's NOT KILLABLE footer.
		if sb.Len() > longestScopePrefix {
			break
		}
		sb.WriteRune(p.Next())
	}
	return sb.String()
}

// tryScanDuration extends an already-scanned number into a duration
// literal (`100` + `ms`) when the runes right after it complete one. It
// consumes those runes only when they do.
func (l *lexer) tryScanDuration(number string) (time.Duration, bool) {
	suffix := l.peekDurationSuffix()
	if len(suffix) == 0 {
		return 0, false
	}
	d, err := parseDuration(number + string(suffix))
	if err != nil {
		return 0, false
	}
	for range suffix {
		l.scanner.Next()
	}
	return d, true
}

// peekDurationSuffix returns, without consuming them, the runes from the
// cursor up to the first one a duration literal cannot hold.
func (l *lexer) peekDurationSuffix() []rune {
	p := l.probe()
	suffix := durationSuffix(&p)
	if p.fellBack {
		p = l.probeCopy()
		suffix = durationSuffix(&p)
		l.endProbeCopy()
	}
	return suffix
}

// durationSuffix reads from p the runes up to the first one a duration
// literal cannot hold.
func durationSuffix(p *runeProbe) []rune {
	var suffix []rune
	for continuesDuration(p.Peek()) {
		suffix = append(suffix, p.Next())
	}
	return suffix
}

// continuesDuration reports whether r may follow the leading digits of a
// duration literal: a digit, a decimal point or a unit letter.
func continuesDuration(r rune) bool {
	return r == '.' || unicode.IsNumber(r) || isDurationRune(r)
}

// parseDuration accepts Prometheus-style durations first (to match the PromQL
// head's unit set) and falls back to Go's time.ParseDuration.
func parseDuration(s string) (time.Duration, error) {
	if pd, err := model.ParseDuration(s); err == nil {
		return time.Duration(pd), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	return d, nil
}

// durationUnitRunes are the letters of the duration units (ns, us / µs,
// ms, s, m, h, d, w, y).
const durationUnitRunes = "nsumhµdwy"

func isDurationRune(r rune) bool { return strings.ContainsRune(durationUnitRunes, r) }

// attributeDelimiters is the structural punctuation the grammar uses to
// delimit expressions; any of it ends an unquoted attribute name.
const attributeDelimiters = "{}()=~!<>&|^,"

// allowedInBareAttribute reports whether r may appear unquoted inside an
// attribute name: anything but whitespace, attributeDelimiters and the end
// of input.
func allowedInBareAttribute(r rune) bool {
	return r != scanner.EOF && !unicode.IsSpace(r) && !strings.ContainsRune(attributeDelimiters, r)
}

// startsAttribute reports whether the token, once emitted, switches the lexer
// into attribute-capture mode.
func startsAttribute(k tokenKind) bool {
	switch k {
	case tokDot, tokResourceDot, tokSpanDot, tokParentDot,
		tokEventDot, tokLinkDot, tokInstrDot:
		return true
	default:
		return false
	}
}

// isScopeToken reports whether the token records the current attribute scope
// (so a following `parent.span.` style chain resolves correctly).
func isScopeToken(k tokenKind) bool {
	switch k {
	case tokParentDot, tokSpanDot, tokResourceDot,
		tokSpanColon, tokTraceColon, tokEventColon, tokLinkColon, tokInstrColon,
		tokEventDot, tokLinkDot, tokInstrDot:
		return true
	default:
		return false
	}
}
