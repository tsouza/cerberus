package lsyntax

import (
	"slices"
	"testing"
	"time"
)

// These tests pin the lexer token by token: the kind and value of each
// token, where a syntax error at it stands, and the error that ends a
// stream the lexer cannot finish. The agpl_oracle build checks the same
// behaviour end to end against Loki's own parser (parse_error_agpl_test.go,
// oracle_agpl_test.go); these run without it.

// lexOK lexes src and fails the test when the stream ends in an error.
func lexOK(t *testing.T, src string) []token {
	t.Helper()
	toks := lex(src)
	if last := toks[len(toks)-1]; last.kind != tkEOF {
		t.Fatalf("lex(%q) ended with %v %q, want $end", src, last.kind, last.str)
	}
	return toks
}

// lexFailure lexes src and returns the error token its stream ends with,
// failing the test when the stream ends without one.
func lexFailure(t *testing.T, src string) token {
	t.Helper()
	toks := lex(src)
	last := toks[len(toks)-1]
	if last.kind != tkError {
		t.Fatalf("lex(%q) = %v, want it to end in an error", src, kinds(toks))
	}
	return last
}

// kinds returns the kinds of toks.
func kinds(toks []token) []tokenKind {
	out := make([]tokenKind, len(toks))
	for i, tok := range toks {
		out[i] = tok.kind
	}
	return out
}

// lexOne lexes src, which must be a single token, and returns it.
func lexOne(t *testing.T, src string) token {
	t.Helper()
	toks := lexOK(t, src)
	if len(toks) != 2 {
		t.Fatalf("lex(%q) = %v, want a single token and $end", src, kinds(toks))
	}
	return toks[0]
}

// TestTokenNames pins that every kind has the name a syntax error gives it,
// so a kind added without one cannot reach a message as an empty word.
func TestTokenNames(t *testing.T) {
	for k := tkEOF; k <= tkError; k++ {
		if k.String() == "" {
			t.Errorf("token kind %d has no name", k)
		}
	}
	for k, want := range map[tokenKind]string{
		tkEOF: "$end", tkIdentifier: "IDENTIFIER", tkRange: "RANGE", tkCloseParen: ")",
		tkRate: "RATE", tkBy: "by", tkPipeExact: "|=", tkPow: "^",
	} {
		if got := k.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", k, got, want)
		}
	}
}

// TestLexCallFollows pins when a function name is that function's token:
// where a `(` follows it, or a `by` / `without` grouping and its `(`,
// across white space and in any letter case. Anywhere else it is an
// identifier that keeps its spelling.
func TestLexCallFollows(t *testing.T) {
	cases := []struct {
		src      string
		want     tokenKind
		wantText string
	}{
		{"rate(", tkRate, "rate"},
		{"rate  (", tkRate, "rate"},
		{"rate\n\t(", tkRate, "rate"},
		{"RaTe(", tkRate, "rate"},
		{"rate x", tkIdentifier, "rate"},
		{"Rate x", tkIdentifier, "Rate"},
		{"rate   ", tkIdentifier, "rate"},
		{"rate", tkIdentifier, "rate"},
		{"sum by(x)", tkSum, "sum"},
		{"sum by (x)", tkSum, "sum"},
		{"sum by  (x)", tkSum, "sum"},
		{"sum BY (x)", tkSum, "sum"},
		{"sum bytes", tkIdentifier, "sum"},
		{"sum byte(", tkIdentifier, "sum"},
		{"sum by", tkIdentifier, "sum"},
		{"sum by x", tkIdentifier, "sum"},
		{"sum without(x)", tkSum, "sum"},
		{"sum without  (x)", tkSum, "sum"},
		{"sum WITHOUT (x)", tkSum, "sum"},
		{"sum without foo", tkIdentifier, "sum"},
		{"sum withou(", tkIdentifier, "sum"},
		{"bytes(", tkBytesConv, "bytes"},
		{"ip(", tkIP, "ip"},
		{"vector(", tkVector, "vector"},
	}
	for _, tc := range cases {
		t.Run(tc.src, func(t *testing.T) {
			got := lexOK(t, tc.src)[0]
			if got.kind != tc.want || got.str != tc.wantText {
				t.Errorf("first token of %q = %v %q, want %v %q", tc.src, got.kind, got.str, tc.want, tc.wantText)
			}
		})
	}
}

// TestLexKeywords pins that a keyword matches in any letter case and that
// an operator character no token starts with is an identifier, as it is to
// Loki.
func TestLexKeywords(t *testing.T) {
	for src, want := range map[string]tokenKind{
		"by": tkBy, "BY": tkBy, "Json": tkJSON, "OFFSET": tkOffset, "unwrap": tkUnwrap,
		"group_left": tkGroupLeft, "variants": tkVariants, "of": tkOf, "or": tkOr,
		"and": tkAnd, "unless": tkUnless, "bool": tkBool, "decolorize": tkDecolorize,
		"{": tkOpenBrace, "}": tkCloseBrace, "]": tkCloseBracket, "(": tkOpenParen, ")": tkCloseParen,
		",": tkComma, ".": tkDot, "+": tkAdd, "*": tkMul, "/": tkDiv, "%": tkMod, "^": tkPow,
		"!": tkIdentifier, "@": tkIdentifier, "€": tkIdentifier, "'a'": tkIdentifier,
	} {
		if got := lexOne(t, src); got.kind != want {
			t.Errorf("lex(%q) = %v, want %v", src, got.kind, want)
		}
	}
}

// TestLexOperatorPairs pins each two-character operator and the
// one-character token its first character makes alone.
func TestLexOperatorPairs(t *testing.T) {
	for src, want := range map[string]tokenKind{
		">=": tkGte, ">": tkGt, "<=": tkLte, "<": tkLt, "==": tkCmpEq, "=": tkEq,
		"=~": tkRe, "!~": tkNre, "!>": tkNpa, "!=": tkNeq,
		"|=": tkPipeExact, "|~": tkPipeMatch, "|>": tkPipePattern, "|": tkPipe,
	} {
		if got := lexOne(t, src); got.kind != want {
			t.Errorf("lex(%q) = %v, want %v", src, got.kind, want)
		}
	}
	// A pair is two adjacent characters: white space splits it.
	if got, want := kinds(lexOK(t, "> =")), []tokenKind{tkGt, tkEq, tkEOF}; !slices.Equal(got, want) {
		t.Errorf("lex(%q) = %v, want %v", "> =", got, want)
	}
}

// TestLexRange pins the `[duration]` range: its value, and the errors for a
// range that does not close or whose duration does not parse.
func TestLexRange(t *testing.T) {
	if got := lexOne(t, "[5m]"); got.kind != tkRange || got.dur != 5*time.Minute {
		t.Errorf("lex(\"[5m]\") = %v %v, want RANGE 5m", got.kind, got.dur)
	}
	if got := lexOne(t, "[1h30m]"); got.kind != tkRange || got.dur != 90*time.Minute {
		t.Errorf("lex(\"[1h30m]\") = %v %v, want RANGE 1h30m", got.kind, got.dur)
	}
	for src, want := range map[string]string{
		"[5m":  "missing closing ']' in duration",
		"[":    "missing closing ']' in duration",
		"[5x]": `unknown unit "x" in duration "5x"`,
		"[]":   `empty duration string`,
	} {
		if got := lexFailure(t, src); got.str != want {
			t.Errorf("lex(%q) error = %q, want %q", src, got.str, want)
		}
	}
}

// TestLexQuoted pins string literals in both quotings, their escapes, and
// the errors for a malformed one.
func TestLexQuoted(t *testing.T) {
	for src, want := range map[string]string{
		`"abc"`: "abc", "`abc`": "abc", `"a\nb"`: "a\nb", "`a\\nb`": `a\nb`, `"é"`: "é", `"�"`: "�",
	} {
		if got := lexOne(t, src); got.kind != tkString || got.str != want {
			t.Errorf("lex(%q) = %v %q, want STRING %q", src, got.kind, got.str, want)
		}
	}
	for src, want := range map[string]string{
		`"abc`:   "literal not terminated",
		"`abc":   "literal not terminated",
		`"a\qb"`: "invalid char escape",
	} {
		if got := lexFailure(t, src); got.str != want {
			t.Errorf("lex(%q) error = %q, want %q", src, got.str, want)
		}
	}
}

// TestLexMinus pins what a `-` starts: a parser flag, a negative duration,
// or subtraction.
func TestLexMinus(t *testing.T) {
	for _, flag := range []string{"--strict", "--keep-empty"} {
		if got := lexOne(t, flag); got.kind != tkFunctionFlag || got.str != flag {
			t.Errorf("lex(%q) = %v %q, want FUNCTION_FLAG %q", flag, got.kind, got.str, flag)
		}
	}
	for src, want := range map[string]time.Duration{
		"-5m":    -5 * time.Minute,
		"-5.5h":  -5*time.Hour - 30*time.Minute,
		"-.5ms":  -500 * time.Microsecond,
		"-5µs":   -5 * time.Microsecond,
		"-1h30m": -90 * time.Minute,
		"-0":     0, // a bare zero is a duration without a unit
	} {
		if got := lexOne(t, src); got.kind != tkDuration || got.dur != want {
			t.Errorf("lex(%q) = %v %v, want DURATION %v", src, got.kind, got.dur, want)
		}
	}
	for src, want := range map[string][]tokenKind{
		"--bogus": {tkSub, tkSub, tkIdentifier, tkEOF},
		"-5x":     {tkSub, tkNumber, tkIdentifier, tkEOF},
		"-5":      {tkSub, tkNumber, tkEOF},
		"- 5m":    {tkSub, tkDuration, tkEOF},
		"-x":      {tkSub, tkIdentifier, tkEOF},
	} {
		if got := kinds(lexOK(t, src)); !slices.Equal(got, want) {
			t.Errorf("lex(%q) = %v, want %v", src, got, want)
		}
	}
}

// TestLexNumber pins the number literals Go's scanner reads, which keep
// their spelling for the parser to convert.
func TestLexNumber(t *testing.T) {
	for _, src := range []string{
		"0x1A", "0X1A", "0", "01", "010", "1e5", "1E-3", "5.25", ".5", "1.", "1_000", "1_0_0_0",
		"0o10", "0O10", "0x1p4", "0x1.0p0",
		// The 0b prefix is taken at the start of the input (see
		// TestRefusesBinaryPrefix).
		"0b101", "0b0",
	} {
		if got := lexOne(t, src); got.kind != tkNumber || got.str != src {
			t.Errorf("lex(%q) = %v %q, want NUMBER %q", src, got.kind, got.str, src)
		}
	}
}

// TestLexNumberRejects pins the errors Go's scanner raises on a malformed
// number literal, word for word as Loki's scanner raises them.
func TestLexNumberRejects(t *testing.T) {
	for src, want := range map[string]string{
		"1e":      "exponent has no digits",
		"1e+":     "exponent has no digits",
		"1e+x":    "exponent has no digits",
		"1_":      "'_' must separate successive digits",
		"1__2":    "'_' must separate successive digits",
		"09":      "invalid digit '9' in octal literal",
		"0x1.":    "hexadecimal mantissa requires a 'p' exponent",
		"1PB":     "'P' exponent requires hexadecimal mantissa",
		"1PiB":    "'P' exponent requires hexadecimal mantissa",
		"1EB":     "exponent has no digits",
		"0x":      "hexadecimal literal has no digits",
		"0b2":     "invalid digit '2' in binary literal",
		"> 0b101": "decimal literal has no digits",
	} {
		if got := lexFailure(t, src); got.str != want {
			t.Errorf("lex(%q) error = %q, want %q", src, got.str, want)
		}
	}
}

// TestRefusesBinaryPrefix pins when Loki's scanner refuses the 0b prefix
// text/scanner took: unless the look-ahead before the scan was the
// literal's leading 0 or a 1.
func TestRefusesBinaryPrefix(t *testing.T) {
	cases := []struct {
		text   string
		before rune
		want   bool
	}{
		{"0b1", '0', false},
		{"0B1", '1', false},
		{"0b1", ' ', true},
		{"0B1", '\n', true},
		{"0b1", '>', true},
		{"0x1", ' ', false},
		{"0", ' ', false},
		{"01", ' ', false},
		{"1b", ' ', false},
	}
	for _, tc := range cases {
		if got := refusesBinaryPrefix(tc.text, tc.before); got != tc.want {
			t.Errorf("refusesBinaryPrefix(%q, %q) = %v, want %v", tc.text, tc.before, got, tc.want)
		}
	}
}

// TestLexUnits pins the duration and byte-size units a number takes,
// multi-component durations, non-ASCII units and fractions included.
func TestLexUnits(t *testing.T) {
	for src, want := range map[string]time.Duration{
		"5m":      5 * time.Minute,
		"5µs":     5 * time.Microsecond,
		"5us":     5 * time.Microsecond,
		"1h30m":   90 * time.Minute,
		"1h30.5m": time.Hour + 30*time.Minute + 30*time.Second,
		"2d":      48 * time.Hour,
		".5h30m":  time.Hour,
	} {
		if got := lexOne(t, src); got.kind != tkDuration || got.dur != want {
			t.Errorf("lex(%q) = %v %v, want DURATION %v", src, got.kind, got.dur, want)
		}
	}
	for src, want := range map[string]uint64{
		"5KB": 5000, "1.5GiB": 1610612736, "10Mi": 10485760, "1.5MB": 1500000, "0KB": 0,
	} {
		if got := lexOne(t, src); got.kind != tkBytes || got.bytes != want {
			t.Errorf("lex(%q) = %v %d, want BYTES %d", src, got.kind, got.bytes, want)
		}
	}
	// A unit that parses as neither leaves the number and an identifier.
	if got, want := kinds(lexOK(t, "5x")), []tokenKind{tkNumber, tkIdentifier, tkEOF}; !slices.Equal(got, want) {
		t.Errorf("lex(%q) = %v, want %v", "5x", got, want)
	}
}

// TestLexIdentifiers pins the identifier alphabet: `_`, letters and digits
// in any script continue an identifier; anything else ends it.
func TestLexIdentifiers(t *testing.T) {
	for _, src := range []string{"abc", "_a", "a_é9ж٣", "__error__"} {
		if got := lexOne(t, src); got.kind != tkIdentifier || got.str != src {
			t.Errorf("lex(%q) = %v %q, want IDENTIFIER %q", src, got.kind, got.str, src)
		}
	}
	for src, want := range map[string][]tokenKind{
		"a-b": {tkIdentifier, tkSub, tkIdentifier, tkEOF},
		"a€":  {tkIdentifier, tkIdentifier, tkEOF},
		"a.b": {tkIdentifier, tkDot, tkIdentifier, tkEOF},
		"a:b": {tkIdentifier, tkIdentifier, tkIdentifier, tkEOF},
	} {
		if got := kinds(lexOK(t, src)); !slices.Equal(got, want) {
			t.Errorf("lex(%q) = %v, want %v", src, got, want)
		}
	}
}

// TestLexDot pins that a `.` outside a number is the DOT token, and inside
// one a radix point.
func TestLexDot(t *testing.T) {
	if got := lexOne(t, "."); got.kind != tkDot {
		t.Errorf("lex(\".\") = %v, want .", got.kind)
	}
	for _, src := range []string{".5", "1.5", "0.0"} {
		if got := lexOne(t, src); got.kind != tkNumber || got.str != src {
			t.Errorf("lex(%q) = %v %q, want NUMBER %q", src, got.kind, got.str, src)
		}
	}
}

// TestLexComments pins that `#` comments out the rest of its line, ending
// at a newline or the end of the input, and that Go comments are skipped.
func TestLexComments(t *testing.T) {
	want := []tokenKind{tkOpenBrace, tkIdentifier, tkEq, tkString, tkCloseBrace, tkEOF}
	for name, src := range map[string]string{
		"trailing, ends at the end":     `{job="api"} # what this query is for`,
		"leading, ends at a newline":    "# what this query is for\n" + `{job="api"}`,
		"between tokens":                "{job=\n# why this label\n" + `"api"}`,
		"Go line comment":               `{job="api"} // c`,
		"Go block comment":              `{job=/* c */"api"}`,
		"comment holding a multi-byte":  `{job="api"} # é`,
		"comment holding a quote":       `{job="api"} # "`,
		"comment at the very beginning": "#\n" + `{job="api"}`,
	} {
		if got := kinds(lexOK(t, src)); !slices.Equal(got, want) {
			t.Errorf("%s: lex(%q) = %v, want %v", name, src, got, want)
		}
	}
}

// TestLexUnreadable pins the errors raised on characters the scanner cannot
// read, wherever they stand, comments included.
func TestLexUnreadable(t *testing.T) {
	for src, want := range map[string]string{
		"\xff":                "invalid UTF-8 encoding",
		"a\x00":               "invalid character NUL",
		`{a="b"} # ` + "\xff": "invalid UTF-8 encoding",
		"rate\xff(":           "invalid UTF-8 encoding",
		"5m\xff":              "invalid UTF-8 encoding",
	} {
		if got := lexFailure(t, src); got.str != want {
			t.Errorf("lex(%q) error = %q, want %q", src, got.str, want)
		}
	}
}

// TestLexPositions pins where a syntax error at each token stands: at the
// token's first character, counted in characters, with the line reading 0
// when the lexer read past the token's scan, as Loki's scanner positions it.
func TestLexPositions(t *testing.T) {
	type pos struct{ line, col int }
	cases := []struct {
		src  string
		want []pos
	}{
		{"{a=\n\"b\"}", []pos{{1, 1}, {1, 2}, {1, 3}, {2, 1}, {2, 4}, {2, 5}}},
		{"é | x", []pos{{1, 1}, {1, 3}, {1, 5}, {1, 6}}},
		{"a =~ b", []pos{{1, 1}, {0, 3}, {1, 6}, {1, 7}}},
		{"x > 5m", []pos{{1, 1}, {1, 3}, {0, 5}, {1, 7}}},
		{"x [5m]", []pos{{1, 1}, {0, 3}, {1, 7}}},
		{"--strict", []pos{{0, 1}, {1, 9}}},
	}
	for _, tc := range cases {
		toks := lexOK(t, tc.src)
		got := make([]pos, len(toks))
		for i, tok := range toks {
			got[i] = pos{tok.line, tok.col}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("positions of lex(%q) = %v, want %v", tc.src, got, tc.want)
		}
	}
}
