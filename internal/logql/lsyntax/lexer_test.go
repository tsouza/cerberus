package lsyntax

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// See parser_test.go's file comment: internal/logql/lsyntax has no
// default-tag unit tests of its own lexer, so these boundary-exact tests
// close the mutation-coverage gap gremlins' phase4-logql-lsyntax leg
// surfaced (65.4% efficacy, below the repo's 95% bar).

// --- byte/rune classification boundaries -----------------------------------

func TestIsDigit(t *testing.T) {
	for _, b := range []byte{'0', '9'} {
		if !isDigit(b) {
			t.Errorf("isDigit(%q) = false, want true", b)
		}
	}
	for _, b := range []byte{'/', ':'} { // one below '0', one above '9'
		if isDigit(b) {
			t.Errorf("isDigit(%q) = true, want false", b)
		}
	}
}

func TestIsHexDigit(t *testing.T) {
	for _, b := range []byte{'0', '9', 'a', 'f', 'A', 'F'} {
		if !isHexDigit(b) {
			t.Errorf("isHexDigit(%q) = false, want true", b)
		}
	}
	// One below/above each range: '`'/'g' bracket 'a'-'f' extended to
	// 'a'-'z' isn't accepted; '@'/'G' bracket 'A'-'F'.
	for _, b := range []byte{'`', 'g', '@', 'G'} {
		if isHexDigit(b) {
			t.Errorf("isHexDigit(%q) = true, want false", b)
		}
	}
}

func TestIsLetter(t *testing.T) {
	for _, b := range []byte{'a', 'z', 'A', 'Z', 'm', 'M'} {
		if !isLetter(b) {
			t.Errorf("isLetter(%q) = false, want true", b)
		}
	}
	// One below 'a', one above 'z', one below 'A', one above 'Z'.
	for _, b := range []byte{'`', '{', '@', '['} {
		if isLetter(b) {
			t.Errorf("isLetter(%q) = true, want false", b)
		}
	}
}

func TestIsIdentStart(t *testing.T) {
	if !isIdentStart('_') {
		t.Error("isIdentStart('_') = false, want true")
	}
	if !isIdentStart('a') {
		t.Error("isIdentStart('a') = false, want true")
	}
	if isIdentStart('0') {
		t.Error("isIdentStart('0') = true, want false (digits can't start an identifier)")
	}
	if isIdentStart('-') {
		t.Error("isIdentStart('-') = true, want false")
	}
}

// --- isFunction: whitespace-skipping + by/without keyword detection -------

func TestLexerIsFunction(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"direct paren", "(", true},
		{"whitespace then paren", "  (", true},
		{"bare identifier", "x", false},
		{"all whitespace, no paren", "   ", false},
		{"by immediately followed by paren", "by(x)", true},
		{"by, single space, paren", "by (x)", true},
		{"by, multiple spaces, paren", "by  (x)", true},
		{"by is a prefix of a longer identifier", "bytes", false},
		{"by is a prefix, followed directly by paren", "byte(", false},
		{"by at the exact end of input", "by", false},
		{"without immediately followed by paren", "without(x)", true},
		{"without, multiple spaces, paren", "without  (x)", true},
		{"without followed by another identifier", "without foo", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &lexer{src: tc.src, pos: 0}
			if got := l.isFunction(); got != tc.want {
				t.Errorf("isFunction(%q) = %v, want %v", tc.src, got, tc.want)
			}
		})
	}
}

// --- scanRange / scanString: unterminated-input error paths ---------------

func TestLexScanRangeUnterminated(t *testing.T) {
	_, err := lex("[5m")
	if err == nil {
		t.Fatal("expected an error for an unterminated range")
	}
	if !strings.Contains(err.Error(), "missing closing ']'") {
		t.Errorf("expected a missing-closing-bracket error, got: %v", err)
	}
}

func TestLexScanRangeTerminated(t *testing.T) {
	toks, err := lex("[5m]")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(toks) != 2 || toks[0].kind != tkRange {
		t.Fatalf("lex(\"[5m]\") = %+v, want a single tkRange token + EOF", toks)
	}
}

func TestLexScanStringUnterminated(t *testing.T) {
	cases := []string{`"abc`, "`abc"}
	for _, src := range cases {
		_, err := lex(src)
		if err == nil {
			t.Fatalf("lex(%q): expected an error for an unterminated string literal", src)
		}
		if !strings.Contains(err.Error(), "literal not terminated") {
			t.Errorf("lex(%q): expected a not-terminated error, got: %v", src, err)
		}
	}
}

func TestLexScanStringTerminated(t *testing.T) {
	cases := []string{`"abc"`, "`abc`"}
	for _, src := range cases {
		toks, err := lex(src)
		if err != nil {
			t.Fatalf("lex(%q): unexpected error: %v", src, err)
		}
		if len(toks) != 2 || toks[0].kind != tkString {
			t.Fatalf("lex(%q) = %+v, want a single tkString token + EOF", src, toks)
		}
	}
}

// --- scanFrom1: two-character operators with a one-character fallback -----

func TestLexScanFrom1(t *testing.T) {
	cases := []struct {
		src      string
		wantKind tokenKind
	}{
		{">=", tkGte},
		{">", tkGt},
		{"<=", tkLte},
		{"<", tkLt},
	}
	for _, tc := range cases {
		toks, err := lex(tc.src)
		if err != nil {
			t.Fatalf("lex(%q): unexpected error: %v", tc.src, err)
		}
		if len(toks) != 2 || toks[0].kind != tc.wantKind {
			t.Errorf("lex(%q) = %+v, want a single token of kind %v + EOF", tc.src, toks, tc.wantKind)
		}
	}
}

// --- scanMinus: `--flag`, negative durations, and plain subtraction -------

func TestLexScanMinus(t *testing.T) {
	t.Run("recognized function flags", func(t *testing.T) {
		for _, src := range []string{"--strict", "--keep-empty"} {
			toks, err := lex(src)
			if err != nil {
				t.Fatalf("lex(%q): unexpected error: %v", src, err)
			}
			if len(toks) != 2 || toks[0].kind != tkFunctionFlag || toks[0].str != src {
				t.Errorf("lex(%q) = %+v, want a single tkFunctionFlag(%q) + EOF", src, toks, src)
			}
		}
	})

	t.Run("unrecognized double-dash falls back to two minus tokens", func(t *testing.T) {
		toks, err := lex("--bogus")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(toks) < 2 || toks[0].kind != tkSub || toks[1].kind != tkSub {
			t.Fatalf("lex(\"--bogus\") = %+v, want two leading tkSub tokens", toks)
		}
	})

	t.Run("negative duration, single unit", func(t *testing.T) {
		toks, err := lex("-5m")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(toks) != 2 || toks[0].kind != tkDuration || toks[0].dur != -5*time.Minute {
			t.Errorf("lex(\"-5m\") = %+v, want a single tkDuration(-5m) + EOF", toks)
		}
	})

	t.Run("negative duration, fractional unit", func(t *testing.T) {
		toks, err := lex("-5.5h")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := -time.Duration(5.5 * float64(time.Hour))
		if len(toks) != 2 || toks[0].kind != tkDuration || toks[0].dur != want {
			t.Errorf("lex(\"-5.5h\") = %+v, want a single tkDuration(%v) + EOF", toks, want)
		}
	})

	t.Run("minus followed by a digit but no valid unit falls back to tkSub", func(t *testing.T) {
		toks, err := lex("-5x")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(toks) < 3 || toks[0].kind != tkSub || toks[1].kind != tkNumber || toks[1].str != "5" {
			t.Fatalf("lex(\"-5x\") = %+v, want tkSub, tkNumber(5), ...", toks)
		}
	})
}

// --- scanNumber: Go/Loki number literals (separators, prefixes, exponents) -

func TestLexScanNumber(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"0x1A", "0x1A"},
		{"0X1A", "0X1A"},
		{"0", "0"},
		{"01", "01"},
		{"010", "010"},
		{"1e5", "1e5"},
		{"1E-3", "1E-3"},
		{"5.25", "5.25"},
		{"1_000", "1_000"},
		{"1_0_0_0", "1_0_0_0"},
		{"0o10", "0o10"},
		{"0O10", "0O10"},
		{"0x1p4", "0x1p4"},
		{"0x1.0p0", "0x1.0p0"},
		// Bare `0b101` (no preceding whitespace): Loki's Peek quirk
		// accepts the binary prefix at the start of input.
		{"0b101", "0b101"},
		{"0b0", "0b0"},
	}
	for _, tc := range cases {
		toks, err := lex(tc.src)
		if err != nil {
			t.Fatalf("lex(%q): unexpected error: %v", tc.src, err)
		}
		if len(toks) != 2 || toks[0].kind != tkNumber || toks[0].str != tc.want {
			t.Errorf("lex(%q) = %+v, want a single tkNumber(%q) + EOF", tc.src, toks, tc.want)
		}
	}
}

// TestLexScanNumberRejects pins the scanner errors text/scanner (and
// Loki's fork) raise for malformed Go number literals. Each message is
// byte-identical to Loki v3.7.1 so ParseExpr error strings stay in lockstep.
func TestLexScanNumberRejects(t *testing.T) {
	cases := []struct {
		src     string
		wantMsg string
	}{
		{"1e", "exponent has no digits"},
		{"1e+", "exponent has no digits"},
		{"1e+x", "exponent has no digits"},
		{"1_", "'_' must separate successive digits"},
		{"1__2", "'_' must separate successive digits"},
		{"09", "invalid digit '9' in octal literal"},
		{"0x1.", "hexadecimal mantissa requires a 'p' exponent"},
		{"1PB", "'P' exponent requires hexadecimal mantissa"},
		{"1PiB", "'P' exponent requires hexadecimal mantissa"},
		{"1EB", "exponent has no digits"},
		// After whitespace, Loki's Peek quirk refuses the binary prefix
		// and reports a digit-less decimal (see numberFollowsWhitespace).
		{"> 0b101", "decimal literal has no digits"},
	}
	for _, tc := range cases {
		_, err := lex(tc.src)
		if err == nil {
			t.Errorf("lex(%q): expected error containing %q, got nil", tc.src, tc.wantMsg)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantMsg) {
			t.Errorf("lex(%q): error = %q, want it to contain %q", tc.src, err, tc.wantMsg)
		}
	}
}

// numberLiteralCases pins how a query parses for each numeric-literal
// spelling: the parse error, or the parsed expression's String(). The
// agpl_oracle build checks every row against Loki's own parser
// (TestAGPLOracle_NumberLiterals): acceptance, the AST, String() except a
// binary operation's parentheses, and the text of every error Loki's
// scanner raises. A grammar error's wording is pinned here as cerberus
// words it; aligning that with Loki is #4201.
var numberLiteralCases = []struct {
	query, wantErr, wantString string
}{
	// Issue #4200 and its neighbours.
	{"{a=\"b\"} | x > 1_000", "", "{a=\"b\"} | x>1000"},
	{"count_over_time({a=\"b\"}[5m]) > 1_000", "", "count_over_time({a=\"b\"}[5m]) > 1000"},
	{"{a=\"b\"} | x > 0x1p4", "", "{a=\"b\"} | x>16"},
	{"{a=\"b\"} | x > 0x10", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 0o10", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 010", "", "{a=\"b\"} | x>10"},
	{"{a=\"b\"} | x > 1e3", "", "{a=\"b\"} | x>1000"},
	{"{a=\"b\"} | x > 1_0_0_0", "", "{a=\"b\"} | x>1000"},
	{"{a=\"b\"} | size > 1TB", "", "{a=\"b\"} | size>1.0TB"},
	{"{a=\"b\"} | size > 1KB", "", "{a=\"b\"} | size>1.0kB"},
	{"{a=\"b\"} | size > 1MB", "", "{a=\"b\"} | size>1.0MB"},
	{"{a=\"b\"} | duration > 5m", "", "{a=\"b\"} | duration>5m0s"},
	{"{a=\"b\"} | x>0b101", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | size > 1PB", "parse error at line 1, col 18: 'P' exponent requires hexadecimal mantissa", ""},
	{"{a=\"b\"} | size > 1PiB", "parse error at line 1, col 18: 'P' exponent requires hexadecimal mantissa", ""},
	{"{a=\"b\"} | size > 1EB", "parse error at line 1, col 18: exponent has no digits", ""},
	{"count_over_time({a=\"b\"}[5m]) > 0x10", "parse error : unable to parse literal as a float: strconv.ParseFloat: parsing \"0x10\": invalid syntax", ""},
	{"{a=\"b\"} | x > 0b101", "parse error at line 1, col 15: decimal literal has no digits", ""},
	{"{a=\"b\"} | x > 09", "parse error at line 1, col 15: invalid digit '9' in octal literal", ""},
	{"{a=\"b\"} | x > 1_", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	// Separator placement, one row per position the check distinguishes.
	{"{a=\"b\"} | x > 0x_1f", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 0o_17", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x>0b_101", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 0_17", "", "{a=\"b\"} | x>17"},
	{"{a=\"b\"} | x > 0x1_f", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 1_000.5_0", "", "{a=\"b\"} | x>1000.5"},
	{"{a=\"b\"} | x > 1e1_0", "", "{a=\"b\"} | x>10000000000"},
	{"{a=\"b\"} | x > 0x1p1_0", "", "{a=\"b\"} | x>1024"},
	{"{a=\"b\"} | x > 0x__1", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	{"{a=\"b\"} | x > 1__0", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	{"{a=\"b\"} | x > 1_.5", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	{"{a=\"b\"} | x > 1._5", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	{"{a=\"b\"} | x > 1e_1", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	{"{a=\"b\"} | x > 1e1__0", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	{"{a=\"b\"} | x > 1e1_", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	{"{a=\"b\"} | x > 0x1_p4", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	{"{a=\"b\"} | x > 0x1p_4", "parse error at line 1, col 15: '_' must separate successive digits", ""},
	{"{a=\"b\"} | x > 0x_", "parse error at line 1, col 15: hexadecimal literal has no digits", ""},
	// Prefixes, radix points, exponents and units.
	{"{a=\"b\"} | x > 0X1F", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 0O17", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x>0B11", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x>0b2", "parse error at line 1, col 13: invalid digit '2' in binary literal", ""},
	{"{a=\"b\"} | size>0B", "parse error at line 1, col 16: binary literal has no digits", ""},
	{"{a=\"b\"} | size > 0B", "parse error at line 1, col 18: decimal literal has no digits", ""},
	{"{a=\"b\"} | size>0b", "parse error at line 1, col 16: binary literal has no digits", ""},
	{"{a=\"b\"} | size>0KB", "", "{a=\"b\"} | size>0B"},
	{"{a=\"b\"} | x>0bx", "parse error at line 1, col 13: binary literal has no digits", ""},
	{"{a=\"b\"} | x > 0", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 0.5", "", "{a=\"b\"} | x>0.5"},
	{"{a=\"b\"} | x > .5", "", "{a=\"b\"} | x>0.5"},
	{"{a=\"b\"} | x > 1.", "", "{a=\"b\"} | x>1"},
	{"{a=\"b\"} | x > 1.5e-3", "", "{a=\"b\"} | x>0.0015"},
	{"{a=\"b\"} | x > 1E+3", "", "{a=\"b\"} | x>1000"},
	{"{a=\"b\"} | x > 09.5", "", "{a=\"b\"} | x>9.5"},
	{"{a=\"b\"} | x > 08e1", "", "{a=\"b\"} | x>80"},
	{"{a=\"b\"} | x > 0o8", "parse error at line 1, col 15: invalid digit '8' in octal literal", ""},
	{"{a=\"b\"} | x > 0o1.5", "parse error at line 1, col 15: invalid radix point in octal literal", ""},
	{"{a=\"b\"} | x>0b1.1", "parse error at line 1, col 13: invalid radix point in binary literal", ""},
	{"{a=\"b\"} | x > 0x1.8p1", "", "{a=\"b\"} | x>3"},
	{"{a=\"b\"} | x > 0x1.8", "parse error at line 1, col 15: hexadecimal mantissa requires a 'p' exponent", ""},
	{"{a=\"b\"} | x > 0x1e3", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 0o1e3", "parse error at line 1, col 15: 'e' exponent requires decimal mantissa", ""},
	{"{a=\"b\"} | x > 1p3", "parse error at line 1, col 15: 'p' exponent requires hexadecimal mantissa", ""},
	{"{a=\"b\"} | x > 1e", "parse error at line 1, col 15: exponent has no digits", ""},
	{"{a=\"b\"} | x > 1e+", "parse error at line 1, col 15: exponent has no digits", ""},
	{"{a=\"b\"} | x > 0x", "parse error at line 1, col 15: hexadecimal literal has no digits", ""},
	{"{a=\"b\"} | x > 0o", "parse error at line 1, col 15: octal literal has no digits", ""},
	{"{a=\"b\"} | x > 1.5KB", "", "{a=\"b\"} | x>1.5kB"},
	{"{a=\"b\"} | duration > 1h30m", "", "{a=\"b\"} | duration>1h30m0s"},
	// First invalid digit, whitespace before 0b, upper-case prefixes,
	// hex fractions, a hex exponent and float overflow.
	{"{a=\"b\"} | x > 0o89", "parse error at line 1, col 15: invalid digit '8' in octal literal", ""},
	{"{a=\"b\"} | x>0b23", "parse error at line 1, col 13: invalid digit '2' in binary literal", ""},
	{"{a=\"b\"} | x > 0789", "parse error at line 1, col 15: invalid digit '8' in octal literal", ""},
	{"{a=\"b\"} | x >\t0B1", "parse error at line 1, col 15: decimal literal has no digits", ""},
	{"{a=\"b\"} | x >\n0B1", "parse error at line 2, col 1: decimal literal has no digits", ""},
	{"{a=\"b\"} | x >\r0b1", "parse error at line 1, col 15: decimal literal has no digits", ""},
	{"{a=\"b\"} | x > 0X_1F", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 0O_17", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x>0B_1", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 0X1_F", "", "{a=\"b\"} | x>0"},
	{"{a=\"b\"} | x > 0x1.ap1", "", "{a=\"b\"} | x>3.25"},
	{"{a=\"b\"} | x > 0xA.Bp-1", "", "{a=\"b\"} | x>5.34375"},
	{"{a=\"b\"} | x > 0x1p1f", "parse error : syntax error: expected a label-filter operator after \"f\"", ""},
	{"{a=\"b\"} | x > 1e309", "", "{a=\"b\"} | x>+Inf"},
	{"{a=\"b\"} | x > -1e309", "", "{a=\"b\"} | x>-Inf"},
}

func TestNumberLiterals(t *testing.T) {
	for _, c := range numberLiteralCases {
		t.Run(c.query, func(t *testing.T) {
			e, err := ParseExpr(c.query)
			if c.wantErr != "" {
				if err == nil || err.Error() != c.wantErr {
					t.Fatalf("ParseExpr(%q) error = %v, want %q", c.query, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseExpr(%q) error = %v, want none", c.query, err)
			}
			if got := e.String(); got != c.wantString {
				t.Fatalf("ParseExpr(%q).String() = %q, want %q", c.query, got, c.wantString)
			}
		})
	}
}

// TestScanDigitsOffset pins that scanDigits advances from an arbitrary
// start index rather than hard-coding an offset of 0 — a mutation that
// discarded `j` would only be visible when the digit run sits past the
// beginning of the source.
func TestScanDigitsOffset(t *testing.T) {
	l := &lexer{src: ".." + "1A" + "z"}
	r := l.scanDigits(2, hexBase)
	const want = 4 // just past "1A", before 'z'
	if r.end != want {
		t.Errorf("scanDigits(2, hexBase).end = %d, want %d", r.end, want)
	}
	if !r.digit {
		t.Errorf("scanDigits(2, hexBase): digit = false, want true")
	}
}

// --- trySuffix: multi-component durations can embed digits/dots in the ----
// --- middle of the unit run (e.g. "1h30m", "1h30.5m") ----------------------

func TestLexDurationSuffixMultiComponent(t *testing.T) {
	cases := []struct {
		src  string
		want time.Duration
	}{
		{"1h30m", time.Hour + 30*time.Minute},
		{"1h30.5m", time.Hour + 30*time.Minute + 30*time.Second},
	}
	for _, tc := range cases {
		toks, err := lex(tc.src)
		if err != nil {
			t.Fatalf("lex(%q): unexpected error: %v", tc.src, err)
		}
		if len(toks) != 2 || toks[0].kind != tkDuration || toks[0].dur != tc.want {
			t.Errorf("lex(%q) = %+v, want a single tkDuration(%v) + EOF", tc.src, toks, tc.want)
		}
	}
}

// --- tryBytesSuffix: an embedded '.' inside the suffix scan (white-box) ---

func TestLexerTryBytesSuffixEmbeddedDot(t *testing.T) {
	l := &lexer{src: "1.5MB"}
	v, consumed, ok := l.tryBytesSuffix("0")
	if !ok {
		t.Fatal("tryBytesSuffix: expected ok=true")
	}
	if consumed != len(l.src) {
		t.Errorf("consumed = %d, want %d (the whole suffix run)", consumed, len(l.src))
	}
	const want = 1500000 // "01.5MB" parsed as decimal megabytes
	if v != want {
		t.Errorf("value = %d, want %d", v, want)
	}
}

// --- trySuffix / tryBytesSuffix: duration and byte-size unit scanning -----

func TestLexDurationSuffix(t *testing.T) {
	cases := []struct {
		src  string
		want time.Duration
	}{
		// ASCII duration unit.
		{"5m", 5 * time.Minute},
		// Multi-byte (UTF-8) duration unit: exercises the >= utf8.RuneSelf
		// branch of trySuffix's scan loop.
		{"5µs", 5 * time.Microsecond},
	}
	for _, tc := range cases {
		toks, err := lex(tc.src)
		if err != nil {
			t.Fatalf("lex(%q): unexpected error: %v", tc.src, err)
		}
		if len(toks) != 2 || toks[0].kind != tkDuration || toks[0].dur != tc.want {
			t.Errorf("lex(%q) = %+v, want a single tkDuration(%v) + EOF", tc.src, toks, tc.want)
		}
	}
}

func TestLexBytesSuffix(t *testing.T) {
	cases := []struct {
		src  string
		want uint64
	}{
		{"5KB", 5000},
		{"1.5GiB", 1610612736},
		{"10Mi", 10485760},
	}
	for _, tc := range cases {
		toks, err := lex(tc.src)
		if err != nil {
			t.Fatalf("lex(%q): unexpected error: %v", tc.src, err)
		}
		if len(toks) != 2 || toks[0].kind != tkBytes || toks[0].bytes != tc.want {
			t.Errorf("lex(%q) = %+v, want a single tkBytes(%d) + EOF", tc.src, toks, tc.want)
		}
	}
}

// --- lineCol: byte-offset-to-line/col conversion for error reporting ------

func TestLexerLineCol(t *testing.T) {
	const src = "ab\ncd"
	cases := []struct {
		name     string
		pos      int
		wantLine int
		wantCol  int
	}{
		// Exactly at the newline: the newline itself is NOT yet counted.
		{"before the newline", 2, 1, 3},
		// One past: the newline IS counted, resetting the column.
		{"just after the newline", 3, 2, 1},
		// Far past the end of the source: must clamp to scanning the
		// whole string exactly once, not read out of bounds.
		{"past end of input", 100, 2, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &lexer{src: src, pos: tc.pos}
			line, col := l.lineCol()
			if line != tc.wantLine || col != tc.wantCol {
				t.Errorf("lineCol() at pos=%d = (%d,%d), want (%d,%d)", tc.pos, line, col, tc.wantLine, tc.wantCol)
			}
		})
	}
}

// --- peekByte / peekByteAt: bounds-safe lookahead --------------------------

func TestLexerPeekByte(t *testing.T) {
	l := &lexer{src: "a", pos: 0}
	if got := l.peekByte(); got != 'a' {
		t.Errorf("peekByte() at pos=0 = %q, want 'a'", got)
	}
	l.pos = 1 // exactly at len(src)
	if got := l.peekByte(); got != 0 {
		t.Errorf("peekByte() at pos=len(src) = %q, want 0", got)
	}
}

func TestLexerPeekByteAt(t *testing.T) {
	l := &lexer{src: "ab", pos: 1}
	if got := l.peekByteAt(0); got != 'b' {
		t.Errorf("peekByteAt(0) at pos=1 = %q, want 'b'", got)
	}
	// pos+off == len(src) exactly: must clamp to 0, not read (and not
	// read l.src[pos-off] either, which an ARITHMETIC_BASE mutant on
	// `pos+off` would wrongly do).
	if got := l.peekByteAt(1); got != 0 {
		t.Errorf("peekByteAt(1) at pos=1 (== len(src)) = %q, want 0", got)
	}
}

// --- scanIdent: identifier running to end of input -------------------------

func TestLexScanIdentToEOF(t *testing.T) {
	toks, err := lex("abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(toks) != 2 || toks[0].kind != tkIdentifier || toks[0].str != "abc" {
		t.Fatalf("lex(\"abc\") = %+v, want a single tkIdentifier(\"abc\") + EOF", toks)
	}
	if toks[1].kind != tkEOF {
		t.Errorf("final token kind = %v, want tkEOF", toks[1].kind)
	}
}

// TestLexComments pins run's `#` arm, which nothing else in the tree reaches:
// no unit test, spec fixture or oracle corpus entry lexes a LogQL comment.
// Both directions the arm's inner loop can end matter — at a newline and at
// the end of input — because they are the two ways it can stop consuming.
func TestLexComments(t *testing.T) {
	want := []tokenKind{tkOpenBrace, tkIdentifier, tkEq, tkString, tkCloseBrace, tkEOF}
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"trailing, ends at EOF", `{job="api"} # what this query is for`},
		{"leading, ends at newline", "# what this query is for\n" + `{job="api"}`},
		{"between tokens", "{job=\n# why this label\n" + `"api"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toks, err := lex(tc.in)
			if err != nil {
				t.Fatalf("lex(%q): %v", tc.in, err)
			}
			var got []tokenKind
			for _, tok := range toks {
				got = append(got, tok.kind)
			}
			if len(got) != len(want) {
				t.Fatalf("lex(%q) produced %d tokens %v, want %d %v", tc.in, len(got), got, len(want), want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("lex(%q) token %d = %v, want %v (all: %v)", tc.in, i, got[i], want[i], got)
				}
			}
		})
	}
}

// NOT KILLABLE — documented, not defended by a test.
//
// Six surviving mutants in lexer.go for which no input distinguishes the
// mutated form from the original. Each was re-applied and the whole package
// suite re-run to confirm it survives rather than merely lacking a test.
//
// lexer.go:`if l.pos <= start` (CONDITIONALS_BOUNDARY, run's progress
// invariant, `<=` -> `<`). The invariant fails the scan when a dispatch arm
// hands l.pos back unmoved; the mutant fails it only when an arm hands it
// back SMALLER. Neither happens. Every arm either advances past the byte it
// dispatched on — the `l.pos++` arms by construction, scanRange, scanString,
// scanMinus, scanNumber and scanIdent by assigning an offset their own scan
// established is past l.pos — or records a diagnostic without moving, in
// which case both forms leave that diagnostic in place, the original because
// fail is first-wins and the mutant because it never fires. So the two forms
// differ only over a state no query produces. This mutant is the price of
// the invariant: it is what a check on POSITIONS costs, where a check on a
// consumed COUNT would have a boundary real input straddles. The lexer's
// arms set l.pos rather than returning a count, and rewriting fourteen
// scanners to return counts in order to move one mutant would be the score
// driving the code.
//
// lexer.go:`b >= utf8.RuneSelf` (CONDITIONALS_BOUNDARY, `>=` -> `>`). The
// two forms differ on exactly one byte value, b == 0x80, which is not a legal
// UTF-8 start byte. The original decodes it to (utf8.RuneError, 1) and asks
// runeOK; the mutant falls through to the ASCII arm and asks
// runeOK(rune(0x80)). trySuffix has ONE call site (scanNumber) and it passes
// durationRune, whose nine accepted runes are 'n', 'u', 'µ', 'm', 's', 'h',
// 'd', 'w' and 'y' — neither U+FFFD nor U+0080 is among them, so both forms
// take their break with j unchanged, and the ASCII arm's other two tests
// (isDigit, `b == '.'`) are false for 0x80 as well.
//
// lexer.go:scanIdent:`for j < len(l.src)` (CONDITIONALS_BOUNDARY, `<` ->
// `<=`). The extra iteration the mutant admits runs at j == len(l.src), where
// `l.src[j:]` is the empty string — a legal slice, not a panic — and
// utf8.DecodeRuneInString("") returns (utf8.RuneError, 0). isIdentPart
// rejects U+FFFD (it is not `_`, and unicode.IsLetter and unicode.IsDigit
// are both false for it), so the mutant breaks at the same j the original's loop condition
// stopped at.
//
// lexer.go:`if end < len(l.src)` (CONDITIONALS_BOUNDARY `<` -> `<=`, and
// CONDITIONALS_NEGATION -> `>=`). `end` is `i + len(kw)` guarded by a
// HasPrefix on `l.src[i:]`, so end > len(l.src) is unreachable and both
// mutants differ from the original only over end <= len(l.src).
//   - At end == len(l.src) the `<=` and `>=` forms enter the whole-word
//     check, which decodes the empty string to (utf8.RuneError, 0) and finds
//     it is not an identPart, so no `continue` fires and control reaches the
//     same trailing scan the original reached by skipping the block.
//   - At end < len(l.src) the `>=` form skips the whole-word check. When
//     l.src[end] does not begin an identPart the original skips it too. When
//     it does, the original `continue`s (see the entry below, which shows
//     that is indistinguishable from returning false) while the mutant runs
//     the trailing scan — but that scan advances only over ' ', '\t', '\n'
//     and '\r', none of which is an identPart, so it stops at end and returns
//     `l.src[end] == '('`. '(' is not an identPart either, so the mutant
//     returns false as well.
//
// lexer.go:isFunction:`if isIdentPart(r)` (INVERT_LOOPCTRL on the whole-word
// `continue` this guard wraps, -> `break`). The guard is what the citation
// names because the mutated statement is a bare `continue`, which no construct
// can single out. The `continue` advances to the next keyword in
// []string{"by", "without"}, and reaching it means HasPrefix already matched
// the current one. "by" and "without" share no prefix, so a source that
// matched one cannot match the other; and a `continue` out of the last
// element ends the loop outright. The `continue` is therefore equivalent to
// `break` for every input, both falling through to the function's trailing
// `return false`.

// TestLexDotOutsideANumberIsALexerRejection pins the LogQL grammar's whole
// use of '.': it is a number's decimal point and nothing else.
//
// Dotted OTel label keys reach the lexer only from PIPELINE position —
// [NormalizeDottedLabels] rewrites them to the underscored form inside the
// stream selector and deliberately stops at the closing '}' — and reference
// Loki rejects a dotted key there too. So no LogQL the grammar accepts puts a
// '.' anywhere but inside a numeric literal, and a stray one is a lexical
// error carrying the offending byte's offset, not a token for the parser to
// puzzle over.
func TestLexDotOutsideANumberIsALexerRejection(t *testing.T) {
	rejected := []struct {
		src     string
		wantCol string
	}{
		{".", "col 1"},
		{".a", "col 1"},
		{"a.b", "col 2"},
		{"a.", "col 2"},
		{`{a="b"} | x.y = "z"`, "col 12"},
	}
	for _, tc := range rejected {
		_, err := lex(tc.src)
		if err == nil {
			t.Errorf("lex(%q): expected a lexical error for a '.' outside a number", tc.src)
			continue
		}
		if !strings.Contains(err.Error(), "unexpected character .") {
			t.Errorf("lex(%q): expected an unexpected-character diagnostic, got: %v", tc.src, err)
		}
		if !strings.Contains(err.Error(), tc.wantCol) {
			t.Errorf("lex(%q): expected the diagnostic to point at %s, got: %v", tc.src, tc.wantCol, err)
		}
	}

	accepted := []struct {
		src  string
		want string
	}{
		{".5", ".5"},
		{"1.5", "1.5"},
		{"0.0", "0.0"},
	}
	for _, tc := range accepted {
		toks, err := lex(tc.src)
		if err != nil {
			t.Errorf("lex(%q): unexpected error: %v", tc.src, err)
			continue
		}
		if len(toks) != 2 || toks[0].kind != tkNumber || toks[0].str != tc.want {
			t.Errorf("lex(%q) = %+v, want a single tkNumber %q + EOF", tc.src, toks, tc.want)
		}
	}
}

// TestIsIdentPart pins the identifier alphabet at every edge of its ASCII
// ranges and past them: `_`, letters and digits in any script continue an
// identifier, and nothing else does.
func TestIsIdentPart(t *testing.T) {
	for _, r := range []rune{'a', 'z', 'A', 'Z', '0', '9', '_', 'é', 'ж', '٣'} {
		if !isIdentPart(r) {
			t.Errorf("isIdentPart(%q) = false, want true", r)
		}
	}
	for _, r := range []rune{'`', '{', '@', '[', '/', ':', '-', '.', ' ', 0x80, utf8.RuneError, '€'} {
		if isIdentPart(r) {
			t.Errorf("isIdentPart(%q) = true, want false", r)
		}
	}
}
