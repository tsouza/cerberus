package lsyntax

import "testing"

// numberLiteralCases pins how a query parses for each numeric-literal
// spelling: the parse error, or the parsed expression's String(). The
// agpl_oracle build checks every row against Loki's own parser
// (TestAGPLOracle_NumberLiterals): acceptance, the AST, String() except a
// binary operation's parentheses, and the text of every error, its line and
// column included.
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
	{"{a=\"b\"} | x > 0x1p1f", "parse error at line 1, col 21: syntax error: unexpected $end", ""},
	{"{a=\"b\"} | x > 1e309", "", "{a=\"b\"} | x>+Inf"},
	{"{a=\"b\"} | x > -1e309", "", "{a=\"b\"} | x>-Inf"},
	// After a minus sign: a negative duration, from a radix point or with
	// a non-ASCII unit too, a bare zero read as the duration 0s, and the
	// number literals no duration starts.
	{"{a=\"b\"} | x > -.5ms", "", "{a=\"b\"} | x>-500µs"},
	{"{a=\"b\"} | x > -.5µs", "", "{a=\"b\"} | x>-500ns"},
	{"{a=\"b\"} | x > -5µs", "", "{a=\"b\"} | x>-5µs"},
	{"{a=\"b\"} | x > -.5m", "", "{a=\"b\"} | x>-30s"},
	{"{a=\"b\"} | x > -0", "", "{a=\"b\"} | x>0s"},
	{"{a=\"b\"} | x > -5", "", "{a=\"b\"} | x>-5"},
	{"{a=\"b\"} | x > -0e3", "parse error at line 1, col 19: syntax error: unexpected $end", ""},
	{"{a=\"b\"} | x > -0_1", "parse error at line 1, col 19: syntax error: unexpected $end", ""},
	// An equality compares with a number, a duration or a byte size too.
	{"{a=\"b\"} | x = 5", "", "{a=\"b\"} | x==5"},
	{"{a=\"b\"} | x != 5m", "", "{a=\"b\"} | x!=5m0s"},
	{"{a=\"b\"} | x = 1KB", "", "{a=\"b\"} | x==1.0kB"},
	// Offsets, rendered as time.Duration renders them.
	{"count_over_time({a=\"b\"}[5m] offset -.5m)", "", "count_over_time({a=\"b\"}[5m] offset -30s)"},
	{"count_over_time({a=\"b\"}[5m] offset -.5ms)", "", "count_over_time({a=\"b\"}[5m] offset -500µs)"},
	{"count_over_time({a=\"b\"}[5m] offset .5ms)", "", "count_over_time({a=\"b\"}[5m] offset 500µs)"},
	{"count_over_time({a=\"b\"}[5m] offset -1us)", "", "count_over_time({a=\"b\"}[5m] offset -1µs)"},
	{"count_over_time({a=\"b\"}[5m] offset -1h30m)", "", "count_over_time({a=\"b\"}[5m] offset -1h30m0s)"},
	{"count_over_time({a=\"b\"}[5m] offset -.5h30m)", "", "count_over_time({a=\"b\"}[5m] offset -1h0m0s)"},
	{"count_over_time({a=\"b\"}[5m] offset 1h)", "", "count_over_time({a=\"b\"}[5m] offset 1h0m0s)"},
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
