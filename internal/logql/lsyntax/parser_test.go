package lsyntax

import (
	"strings"
	"testing"
)

// parseErrorCases pins the error ParseExpr returns for each query, word for
// word: message, line and column. The agpl_oracle build checks every row
// against Loki's own parser (TestAGPLOracle_ParseErrorCases).
var parseErrorCases = []struct{ query, wantErr string }{
	// The rows #4201 reports.
	{`{a="b"`, "parse error at line 1, col 7: syntax error: unexpected $end, expecting } or ,"},
	{`{a="b"} |=`, "parse error at line 1, col 11: syntax error: unexpected $end, expecting STRING or ip"},
	{`{a="b"} | json | x >`, "parse error at line 1, col 21: syntax error: unexpected $end"},
	{`rate({a="b"})`, "parse error at line 1, col 13: syntax error: unexpected )"},
	{`sum(rate({a="b"}[5m])) by`, "parse error at line 1, col 26: syntax error: unexpected $end, expecting ("},
	{`{a="b"} | foo`, "parse error at line 1, col 14: syntax error: unexpected $end"},
	{`count_over_time({a="b"}[5x])`, `parse error at line 0, col 24: unknown unit "x" in duration "5x"`},
	// Expected-token lists: up to four tokens are listed, in the grammar's
	// order, and none past that.
	{`{a="b", c} | regexp "("`, "parse error at line 1, col 10: syntax error: unexpected }, expecting = or =~ or !~ or !="},
	{`quantile_over_time(x, {app="y"}[5m])`, "parse error at line 1, col 20: syntax error: unexpected IDENTIFIER, expecting NUMBER or { or ("},
	{`topk(x, sum(rate({app="y"}[5m])))`, "parse error at line 1, col 6: syntax error: unexpected IDENTIFIER"},
	{`topk(5, 3, rate({a="b"}[5m]))`, "parse error at line 1, col 10: syntax error: unexpected ,"},
	{`count_over_time({a="b"}[5m] offset 5)`, "parse error at line 1, col 36: syntax error: unexpected NUMBER, expecting DURATION"},
	{`count_over_time({a="b"}[5m]`, "parse error at line 1, col 28: syntax error: unexpected $end, expecting )"},
	{`avg_over_time({app="x"} | unwrap bytes | 5 [5m])`, "parse error at line 1, col 42: syntax error: unexpected NUMBER, expecting IDENTIFIER or ("},
	{`{a="b"} | label_format a=b,`, "parse error at line 1, col 28: syntax error: unexpected $end, expecting IDENTIFIER"},
	{`vector(-1)`, "parse error at line 1, col 8: syntax error: unexpected -, expecting NUMBER"},
	{`-rate({a="b"}[5m])`, "parse error at line 1, col 2: syntax error: unexpected RATE, expecting NUMBER"},
	// A token after a complete expression, and a grouping given twice.
	{`{app="x"} )`, "parse error at line 1, col 11: syntax error: unexpected )"},
	{`sum by (a) (rate({app="x"}[5m])) by (b)`, "parse error at line 1, col 34: syntax error: unexpected by"},
	{`{a="b"} | unwrap x`, "parse error at line 1, col 11: syntax error: unexpected unwrap"},
	// A `.` outside a number is the DOT token, which no production takes.
	{`.`, "parse error at line 1, col 1: syntax error: unexpected ."},
	{`{a="b"} | x.y = "z"`, "parse error at line 1, col 12: syntax error: unexpected ."},
	// Positions: lines and columns count characters, and a token the
	// lexer read past its scan reports a zero line.
	{"{a=\"b\"}\n|= \"x\"\n| json\n| x > 1e", "parse error at line 4, col 7: exponent has no digits"},
	{"{a=\"b\"}\r\n| x >", "parse error at line 2, col 6: syntax error: unexpected $end"},
	{"{a=\"b\"}\n\t|= \"x\" }", "parse error at line 2, col 9: syntax error: unexpected }"},
	{`{é="b"} | ü > 1e`, "parse error at line 1, col 15: exponent has no digits"},
	{`{a="b"} | label_format a=b, |= "x"`, "parse error at line 0, col 29: syntax error: unexpected |=, expecting IDENTIFIER"},
	// Error recovery: after a syntax error inside label_format's list a
	// construct that fails as it is built replaces the error, as its panic
	// does in Loki; elsewhere the syntax error stands.
	{`{a="b"} | label_format a=b, | regexp "("`, "parse error : invalid regexp parser: error parsing regexp: missing closing ): `(`"},
	{`{a="b" x | regexp "("`, "parse error at line 1, col 8: syntax error: unexpected IDENTIFIER, expecting } or ,"},
	{`rate({a="b"}[1m] foo | regexp "(")`, "parse error at line 1, col 18: syntax error: unexpected IDENTIFIER, expecting )"},
	// Validation errors carry no position, as Loki's do.
	{`sort by (a) (rate({a="b"}[1m]))`, "parse error : sort and sort_desc doesn't allow grouping by "},
	// Shapes v1.25.0 accepted and Loki refuses, refused as Loki refuses
	// them: two ranges, a stage after an unwrap other than a label filter,
	// a variants query nested or parenthesised, two offsets, and an
	// unreadable character in a comment.
	{`count_over_time({a="b"}[5m] [5m])`, "parse error at line 0, col 29: syntax error: unexpected RANGE, expecting )"},
	{`count_over_time({a="b"} | json [5m] | logfmt)`, "parse error at line 1, col 37: syntax error: unexpected |, expecting )"},
	{`sum_over_time({a="b"} | unwrap x | json [5m])`, "parse error at line 1, col 36: syntax error: unexpected json, expecting IDENTIFIER or ("},
	{`sum_over_time({a="b"} | unwrap x | y > 1 | json [5m])`, "parse error at line 1, col 44: syntax error: unexpected json, expecting IDENTIFIER or ("},
	{`variants(variants(count_over_time({a="b"}[1m])) of ({a="b"}[1m])) of ({a="b"}[1m])`, "parse error at line 1, col 65: syntax error: unexpected )"},
	{`(variants(count_over_time({a="b"}[1m])) of ({a="b"}[1m]))`, "parse error at line 1, col 57: syntax error: unexpected )"},
	{`sum(variants(count_over_time({a="b"}[1m])) of ({a="b"}[1m]))`, "parse error at line 1, col 60: syntax error: unexpected )"},
	{`count_over_time({a="b"}[5m] offset 1h offset 2h)`, "parse error at line 1, col 39: syntax error: unexpected offset, expecting )"},
	{"{a=\"b\"} | x > 1 # \xff", "parse error at line 0, col 17: invalid UTF-8 encoding"},
	// An unreadable character the lexer reads ahead to (a unit, a flag, a
	// call's parenthesis or grouping) is reported at the token it reads
	// from, as Loki's lexer reads it on a copy of its scanner; one it does
	// not read ahead to is reported where the scanner reaches it.
	{"{a=\"b\"} | x > 5m\xff", "parse error at line 1, col 15: invalid UTF-8 encoding"},
	{"{a=\"b\"} | x > 5\xff", "parse error at line 1, col 15: invalid UTF-8 encoding"},
	{"{a=\"b\"} | x > 5KB\xff", "parse error at line 1, col 15: invalid UTF-8 encoding"},
	{"{a=\"b\"} | x > -5m\x00", "parse error at line 1, col 15: invalid character NUL"},
	{"{a=\"b\"} | logfmt --strict\xff", "parse error at line 1, col 18: invalid UTF-8 encoding"},
	{"rate(\xff{a=\"b\"}[1m])", "parse error at line 1, col 1: invalid UTF-8 encoding"},
	{"rate (\xff{a=\"b\"}[1m])", "parse error at line 1, col 1: invalid UTF-8 encoding"},
	{"sum by (\xffa) (rate({a=\"b\"}[1m]))", "parse error at line 1, col 1: invalid UTF-8 encoding"},
	{"sum by\xff(a) (rate({a=\"b\"}[1m]))", "parse error at line 1, col 1: invalid UTF-8 encoding"},
	{"{a=\"b\"} | rate = \"x\" \xff", "parse error at line 1, col 11: invalid UTF-8 encoding"},
	// An unreadable character in a comment before a 0b literal the scanner
	// refuses stays the error: it was raised first.
	{"{a=\"b\"} | x > /* \xff */ 0b1", "parse error at line 1, col 15: invalid UTF-8 encoding"},
	{"{a=\"b\"} | x >\n/* \xff */ 0b1", "parse error at line 2, col 1: invalid UTF-8 encoding"},
	// An ip() operand compares only for equality, and an unwrap after a
	// parenthesised range only a bare selector's.
	{`{a="b"} | x > ip("1.1.1.1")`, "parse error at line 1, col 15: syntax error: unexpected ip"},
	{`sum_over_time(({a="b"} | json)[5m] | unwrap x)`, "parse error at line 1, col 36: syntax error: unexpected |, expecting )"},
	{`sum_over_time(({a="b"} | unwrap y)[5m] | unwrap x)`, "parse error at line 1, col 40: syntax error: unexpected |, expecting )"},
}

func TestParseErrors(t *testing.T) {
	for _, c := range parseErrorCases {
		t.Run(c.query, func(t *testing.T) {
			e, err := ParseExpr(c.query)
			if err == nil || err.Error() != c.wantErr {
				t.Fatalf("ParseExpr(%q) error = %v, want %q", c.query, err, c.wantErr)
			}
			if e != nil {
				t.Errorf("ParseExpr(%q) returned %v alongside its error", c.query, e)
			}
		})
	}
}

// --- the input-size guard ---------------------------------------------------

func TestParseExpr_InputSizeGuard(t *testing.T) {
	// Exactly at the boundary: must be rejected by the explicit
	// "input size too long" guard, not merely fail later in lexing.
	atLimit := strings.Repeat("a", maxInputSize)
	_, err := ParseExpr(atLimit)
	if err == nil {
		t.Fatalf("input of length %d (== maxInputSize) should be rejected", maxInputSize)
	}
	if !strings.Contains(err.Error(), "input size too long") {
		t.Errorf("expected the size-guard error, got: %v", err)
	}

	// One under the boundary: a valid, otherwise-parseable query padded
	// with trailing whitespace out to maxInputSize-1 bytes must NOT be
	// rejected by the size guard.
	padded := `{app="x"}` + strings.Repeat(" ", maxInputSize-1-len(`{app="x"}`))
	if len(padded) != maxInputSize-1 {
		t.Fatalf("test construction bug: len(padded)=%d want %d", len(padded), maxInputSize-1)
	}
	_, err = ParseExpr(padded)
	if err != nil {
		t.Errorf("input of length maxInputSize-1 should parse (bare selector + trailing whitespace), got: %v", err)
	}
}

// --- validation errors raised through the tree ------------------------------

func TestParseExpr_VectorAggregationErrorPropagates(t *testing.T) {
	// mustNewVectorAggregationExpr stashes a construction error (invalid
	// topk parameter) on the node itself; the validation walk must
	// surface it, not recurse into e.Left (which is nil for an errored
	// node, and would panic).
	_, err := ParseExpr(`topk(0, sum(rate({app="x"}[5m])))`)
	if err == nil {
		t.Fatal("expected an error for topk with a non-positive parameter")
	}
	if !strings.Contains(err.Error(), "invalid parameter") {
		t.Errorf("expected an invalid-parameter error, got: %v", err)
	}
}

func TestParseExpr_RangeAggregationValidateErrorPropagates(t *testing.T) {
	// newRangeAggregationExpr's validate() rejects grouping on operations
	// that don't support it (count_over_time); that error must surface
	// all the way through the walk's Selector() path, not be dropped.
	_, err := ParseExpr(`count_over_time({app="x"}[5m]) by (host)`)
	if err == nil {
		t.Fatal("expected an error: grouping is not allowed on count_over_time")
	}
	if !strings.Contains(err.Error(), "grouping not allowed") {
		t.Errorf("expected a grouping-not-allowed error, got: %v", err)
	}
}

func TestParseExpr_UnwrapRequirement(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		wantErr string // substring; empty means "must succeed"
	}{
		{
			name:  "count_over_time without unwrap succeeds",
			query: `count_over_time({app="x"}[5m])`,
		},
		{
			name:    "count_over_time with unwrap is rejected",
			query:   `count_over_time({app="x"} | unwrap bytes [5m])`,
			wantErr: "invalid aggregation count_over_time with unwrap",
		},
		{
			name:  "avg_over_time with unwrap succeeds",
			query: `avg_over_time({app="x"} | unwrap bytes [5m])`,
		},
		{
			name:    "avg_over_time without unwrap is rejected",
			query:   `avg_over_time({app="x"}[5m])`,
			wantErr: "invalid aggregation avg_over_time without unwrap",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseExpr(tc.query)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected success, got error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got success", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestParseExpr_BinOpErrorPropagates(t *testing.T) {
	// mustNewBinOpExpr rejects a literal leg on a logical/set operator
	// ("and"/"or"/"unless") by stashing the error directly on the
	// resulting BinOpExpr; the walk must surface it rather than recursing
	// into the (nil) legs.
	_, err := ParseExpr(`1 and count_over_time({app="x"}[5m])`)
	if err == nil {
		t.Fatal("expected an error: literal leg on a logical/set binary operator")
	}
	if !strings.Contains(err.Error(), "unexpected literal") {
		t.Errorf("expected an unexpected-literal error, got: %v", err)
	}
}

func TestParseExpr_BinOpLeftLegErrorPropagates(t *testing.T) {
	// When the BinOpExpr node itself constructs cleanly but its LEFT leg
	// carries a validation error, the walk must recurse into e.SampleExpr
	// and surface that error, not return success or validate e.RHS alone.
	_, err := ParseExpr(`count_over_time({app="x"}[5m]) by (host) + count_over_time({app="y"}[5m])`)
	if err == nil {
		t.Fatal("expected an error: grouping is not allowed on count_over_time")
	}
	if !strings.Contains(err.Error(), "grouping not allowed") {
		t.Errorf("expected a grouping-not-allowed error, got: %v", err)
	}
}

func TestParseExpr_VectorAggregationNonIntegerParam(t *testing.T) {
	// "0.5" is a NUMBER, so it parses as the parameter and reaches
	// strconv.Atoi, which rejects it for not being an integer. That must
	// surface as its own "invalid parameter" error, not fall through to
	// the "must be greater than 0" check on Atoi's zero result.
	_, err := ParseExpr(`topk(0.5, sum(rate({app="x"}[5m])))`)
	if err == nil {
		t.Fatal("expected an error for a non-integer topk parameter")
	}
	if !strings.Contains(err.Error(), "invalid parameter topk(0.5") {
		t.Errorf("expected an invalid-parameter error naming the value, got: %v", err)
	}
	if strings.Contains(err.Error(), "must be greater than 0") {
		t.Errorf("got the wrong error variant (should not have reached the >0 check): %v", err)
	}
}

// --- expressions --------------------------------------------------------------

func TestParseExpr_SignedLiteral(t *testing.T) {
	cases := []struct {
		query string
		want  float64
	}{
		{"-5", -5},
		{"+5", 5},
	}
	for _, tc := range cases {
		e, err := ParseExpr(tc.query)
		if err != nil {
			t.Fatalf("ParseExpr(%q): unexpected error: %v", tc.query, err)
		}
		lit, ok := e.(*LiteralExpr)
		if !ok {
			t.Fatalf("ParseExpr(%q): got %T, want *LiteralExpr", tc.query, e)
		}
		got, err := lit.Value()
		if err != nil {
			t.Fatalf("ParseExpr(%q): Value(): %v", tc.query, err)
		}
		if got != tc.want {
			t.Errorf("ParseExpr(%q) = %v, want %v", tc.query, got, tc.want)
		}
	}
}

func TestParseExpr_PrecedenceAndAssociativity(t *testing.T) {
	// All-literal binary expressions constant-fold to a single
	// LiteralExpr (mustNewBinOpExpr reduces two literal legs), so the
	// resulting numeric value pins both precedence and associativity
	// unambiguously: a wrong precedence table or a left/right-assoc bug
	// changes the computed number.
	cases := []struct {
		query string
		want  float64
	}{
		// '*' binds tighter than '+': 2 + (3*4), not (2+3)*4.
		{"2 + 3 * 4", 14},
		// '-' is left-associative: (1-2)-3 = -4, not 1-(2-3) = 2.
		{"1 - 2 - 3", -4},
		// '^' is right-associative: 2^(3^2) = 2^9 = 512, not (2^3)^2 = 64.
		{"2 ^ 3 ^ 2", 512},
		// '^' binds tighter than '*', and '%' as tightly as '*'.
		{"2 * 3 ^ 2 % 5", 3},
	}
	for _, tc := range cases {
		e, err := ParseExpr(tc.query)
		if err != nil {
			t.Fatalf("ParseExpr(%q): unexpected error: %v", tc.query, err)
		}
		lit, ok := e.(*LiteralExpr)
		if !ok {
			t.Fatalf("ParseExpr(%q): got %T, want a constant-folded *LiteralExpr", tc.query, e)
		}
		got, err := lit.Value()
		if err != nil {
			t.Fatalf("ParseExpr(%q): Value(): %v", tc.query, err)
		}
		if got != tc.want {
			t.Errorf("ParseExpr(%q) = %v, want %v", tc.query, got, tc.want)
		}
	}
}

func TestParseExpr_BinOpFoldsOnlyWhenBothLegsAreLiterals(t *testing.T) {
	// The right leg here is a literal (5) but the left is not; the result
	// must stay a *BinOpExpr, never get folded into a *LiteralExpr using
	// the non-literal leg's (zero-value) numeric value.
	e, err := ParseExpr(`count_over_time({app="x"}[5m]) + 5`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := e.(*BinOpExpr); !ok {
		t.Errorf("got %T, want *BinOpExpr (must not constant-fold with a non-literal leg)", e)
	}
}

// --- aggregations ---------------------------------------------------------------

func TestParseExpr_VectorAggregationGrouping(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{`sum by (a) (rate({app="x"}[5m]))`, []string{"a"}},      // before the parentheses
		{`sum(rate({app="x"}[5m])) by (host)`, []string{"host"}}, // after them
		{`sum(rate({app="x"}[5m]))`, nil},                        // none: an empty, non-nil Grouping
	} {
		e, err := ParseExpr(tc.query)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", tc.query, err)
		}
		va, ok := e.(*VectorAggregationExpr)
		if !ok {
			t.Fatalf("ParseExpr(%q): got %T, want *VectorAggregationExpr", tc.query, e)
		}
		if va.Grouping == nil {
			t.Fatalf("ParseExpr(%q): Grouping is nil, want a non-nil default", tc.query)
		}
		if strings.Join(va.Grouping.Groups, ",") != strings.Join(tc.want, ",") {
			t.Errorf("ParseExpr(%q): Groups = %v, want %v", tc.query, va.Grouping.Groups, tc.want)
		}
	}
	// Grouping before and after the parentheses at once is a syntax error
	// at the second one: TestParseErrors' `... by (b)` row.
}

func TestParseExpr_RangeAggregationAcceptsNumericParam(t *testing.T) {
	e, err := ParseExpr(`quantile_over_time(0.95, {app="x"} | unwrap bytes [5m])`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ra, ok := e.(*RangeAggregationExpr)
	if !ok {
		t.Fatalf("got %T, want *RangeAggregationExpr", e)
	}
	if ra.Params == nil || *ra.Params != 0.95 {
		t.Errorf("Params = %v, want 0.95", ra.Params)
	}
}

// --- binary-operator modifiers --------------------------------------------------

func TestParseExpr_BinOpModifier(t *testing.T) {
	cases := []struct {
		name       string
		query      string
		wantOn     bool
		wantBool   bool
		wantLabels []string
	}{
		{
			name:       "on",
			query:      `count_over_time({app="x"}[5m]) + on(host) count_over_time({app="y"}[5m])`,
			wantOn:     true,
			wantLabels: []string{"host"},
		},
		{
			name:       "ignoring",
			query:      `count_over_time({app="x"}[5m]) + ignoring(host) count_over_time({app="y"}[5m])`,
			wantOn:     false,
			wantLabels: []string{"host"},
		},
		{
			name:       "bool on",
			query:      `count_over_time({app="x"}[5m]) + bool on(host) count_over_time({app="y"}[5m])`,
			wantOn:     true,
			wantBool:   true,
			wantLabels: []string{"host"},
		},
		{
			name:       "on with several labels",
			query:      `count_over_time({app="x"}[5m]) + on(a, b) count_over_time({app="y"}[5m])`,
			wantOn:     true,
			wantLabels: []string{"a", "b"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			bo, ok := e.(*BinOpExpr)
			if !ok {
				t.Fatalf("got %T, want *BinOpExpr", e)
			}
			if bo.Opts.ReturnBool != tc.wantBool {
				t.Errorf("ReturnBool = %v, want %v", bo.Opts.ReturnBool, tc.wantBool)
			}
			if bo.Opts.VectorMatching.On != tc.wantOn {
				t.Errorf("VectorMatching.On = %v, want %v", bo.Opts.VectorMatching.On, tc.wantOn)
			}
			if strings.Join(bo.Opts.VectorMatching.MatchingLabels, ",") != strings.Join(tc.wantLabels, ",") {
				t.Errorf("MatchingLabels = %v, want %v", bo.Opts.VectorMatching.MatchingLabels, tc.wantLabels)
			}
		})
	}
}

func TestParseExpr_GroupModifier(t *testing.T) {
	cases := []struct {
		name       string
		query      string
		wantCard   VectorMatchCardinality
		wantLabels []string
	}{
		{
			name:       "group_left with include list",
			query:      `count_over_time({app="x"}[5m]) + on(host) group_left(extra) count_over_time({app="y"}[5m])`,
			wantCard:   CardManyToOne,
			wantLabels: []string{"extra"},
		},
		{
			name:       "group_right with include list",
			query:      `count_over_time({app="x"}[5m]) + on(host) group_right(extra) count_over_time({app="y"}[5m])`,
			wantCard:   CardOneToMany,
			wantLabels: []string{"extra"},
		},
		{
			name:     "group_left without include list",
			query:    `count_over_time({app="x"}[5m]) + on(host) group_left count_over_time({app="y"}[5m])`,
			wantCard: CardManyToOne,
		},
		{
			name:     "no group modifier at all",
			query:    `count_over_time({app="x"}[5m]) + on(host) count_over_time({app="y"}[5m])`,
			wantCard: CardOneToOne,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			bo, ok := e.(*BinOpExpr)
			if !ok {
				t.Fatalf("got %T, want *BinOpExpr", e)
			}
			vm := bo.Opts.VectorMatching
			if vm.Card != tc.wantCard {
				t.Errorf("Card = %v, want %v", vm.Card, tc.wantCard)
			}
			if strings.Join(vm.Include, ",") != strings.Join(tc.wantLabels, ",") {
				t.Errorf("Include = %v, want %v", vm.Include, tc.wantLabels)
			}
		})
	}
}

// --- log ranges, unwrap and label filters ---------------------------------------

func TestParseExpr_UnwrapPostFilters(t *testing.T) {
	// Both shapes a post-filter opens with, a label name and a
	// parenthesis, are folded into PostFilters.
	cases := []struct {
		name  string
		query string
		want  int
	}{
		{"identifier-led filter", `avg_over_time({app="x"} | unwrap bytes | foo > 5 [5m])`, 1},
		{"paren-led filter", `avg_over_time({app="x"} | unwrap bytes | (foo > 5) [5m])`, 1},
		{"two filters", `avg_over_time({app="x"} | unwrap bytes | foo > 5 | bar < 1 [5m])`, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := ParseExpr(tc.query)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			ra, ok := e.(*RangeAggregationExpr)
			if !ok {
				t.Fatalf("got %T, want *RangeAggregationExpr", e)
			}
			if got := len(ra.Left.Unwrap.PostFilters); got != tc.want {
				t.Errorf("PostFilters = %d, want %d", got, tc.want)
			}
		})
	}
	// Anything else after the `|` is a syntax error there: the
	// TestParseErrors rows `... | unwrap bytes | 5 [5m]` and
	// `... | unwrap x | json [5m]`.
}

func TestParseExpr_SignedLabelFilterValue(t *testing.T) {
	cases := []struct {
		query string
		want  float64
	}{
		{`avg_over_time({app="x"} | unwrap bytes | foo > -5 [5m])`, -5},
		{`avg_over_time({app="x"} | unwrap bytes | foo > +5 [5m])`, 5},
		{`avg_over_time({app="x"} | unwrap bytes | foo > - 5 [5m])`, -5},
	}
	for _, tc := range cases {
		e, err := ParseExpr(tc.query)
		if err != nil {
			t.Fatalf("ParseExpr(%q): unexpected error: %v", tc.query, err)
		}
		ra, ok := e.(*RangeAggregationExpr)
		if !ok {
			t.Fatalf("ParseExpr(%q): got %T, want *RangeAggregationExpr", tc.query, e)
		}
		if len(ra.Left.Unwrap.PostFilters) != 1 {
			t.Fatalf("ParseExpr(%q): PostFilters = %d, want 1", tc.query, len(ra.Left.Unwrap.PostFilters))
		}
		nf, ok := ra.Left.Unwrap.PostFilters[0].(*NumericLabelFilter)
		if !ok {
			t.Fatalf("ParseExpr(%q): PostFilter is %T, want *NumericLabelFilter", tc.query, ra.Left.Unwrap.PostFilters[0])
		}
		if nf.Value != tc.want {
			t.Errorf("ParseExpr(%q): Value = %v, want %v", tc.query, nf.Value, tc.want)
		}
	}
}

func TestParseExpr_LogRangeLeftShape(t *testing.T) {
	for _, tc := range []struct {
		query        string
		wantPipeline bool
		wantOffset   string
	}{
		// No pipeline stages: Left stays the bare *MatchersExpr.
		{`count_over_time({app="x"}[5m])`, false, ""},
		{`count_over_time(({app="x"})[5m])`, false, ""},
		// A pipeline stage before or after the range wraps it.
		{`count_over_time({app="x"} | json [5m])`, true, ""},
		{`count_over_time({app="x"}[5m] | json)`, true, ""},
		{`count_over_time(({app="x"} | json)[5m])`, true, ""},
		// An offset after the range, whichever form the range takes.
		{`count_over_time({app="x"}[5m] offset 1h | json)`, true, "1h0m0s"},
		{`count_over_time({app="x"} | json [5m] offset -5m)`, true, "-5m0s"},
		{`count_over_time(({app="x"})[5m] offset 1m)`, false, "1m0s"},
	} {
		e, err := ParseExpr(tc.query)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", tc.query, err)
		}
		ra, ok := e.(*RangeAggregationExpr)
		if !ok {
			t.Fatalf("ParseExpr(%q): got %T, want *RangeAggregationExpr", tc.query, e)
		}
		_, isPipeline := ra.Left.Left.(*PipelineExpr)
		_, isMatchers := ra.Left.Left.(*MatchersExpr)
		if isPipeline != tc.wantPipeline || isMatchers == tc.wantPipeline {
			t.Errorf("ParseExpr(%q): Left is %T, want a pipeline: %v", tc.query, ra.Left.Left, tc.wantPipeline)
		}
		gotOffset := ""
		if ra.Left.Offset != 0 {
			gotOffset = ra.Left.Offset.String()
		}
		if gotOffset != tc.wantOffset {
			t.Errorf("ParseExpr(%q): Offset = %q, want %q", tc.query, gotOffset, tc.wantOffset)
		}
	}
}

// TestParseExpr_Unwrap pins the unwrap forms: a label, each conversion of
// a label, and an unwrap after a parenthesised bare selector's range.
func TestParseExpr_Unwrap(t *testing.T) {
	for _, tc := range []struct{ query, wantID, wantOp string }{
		{`sum_over_time({a="b"} | unwrap x [5m])`, "x", ""},
		{`sum_over_time({a="b"} | unwrap bytes(x) [5m])`, "x", OpConvBytes},
		{`sum_over_time({a="b"} | unwrap duration(x) [5m])`, "x", OpConvDuration},
		{`sum_over_time({a="b"} | unwrap duration_seconds(x) [5m])`, "x", OpConvDurationSeconds},
		{`sum_over_time(({a="b"})[5m] | unwrap x)`, "x", ""},
		{`sum_over_time(({a="b"} | unwrap y)[5m])`, "y", ""},
	} {
		e, err := ParseExpr(tc.query)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", tc.query, err)
		}
		u := e.(*RangeAggregationExpr).Left.Unwrap
		if u == nil || u.Identifier != tc.wantID || u.Operation != tc.wantOp {
			t.Errorf("ParseExpr(%q): Unwrap = %+v, want %s(%s)", tc.query, u, tc.wantOp, tc.wantID)
		}
	}
}

// TestParseExpr_BareSelector pins that a selector without stages parses to
// the bare *MatchersExpr, not a pipeline of no stages.
func TestParseExpr_BareSelector(t *testing.T) {
	e, err := ParseExpr(`{a="b"}`)
	if err != nil {
		t.Fatalf("ParseExpr: %v", err)
	}
	if _, ok := e.(*MatchersExpr); !ok {
		t.Errorf("ParseExpr(`{a=\"b\"}`) = %T, want *MatchersExpr", e)
	}
}

// TestParseExpr_JuxtaposedLabelFiltersAreAComma pins the implicit `and`:
// a label filter followed directly by another — opening with a label name
// or a parenthesis — parses as the comma spelling does.
func TestParseExpr_JuxtaposedLabelFiltersAreAComma(t *testing.T) {
	for _, tc := range []struct{ juxtaposed, comma string }{
		{`{app="api"} | a="1" b="2"`, `{app="api"} | a="1", b="2"`},
		{`{app="api"} | a="1" (b="2" or c="3")`, `{app="api"} | a="1", (b="2" or c="3")`},
	} {
		got, err := ParseExpr(tc.juxtaposed)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", tc.juxtaposed, err)
		}
		want, err := ParseExpr(tc.comma)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", tc.comma, err)
		}
		if got.String() != want.String() {
			t.Errorf("ParseExpr(%q) = %s; want %s, as %q parses", tc.juxtaposed, got, want, tc.comma)
		}
	}
}

// TestParseExpr_UnderscoreLiteralFilterValue pins that a label filter over
// `1_000` compares against exactly 1000, the value the chDB fixture
// filter_numeric_underscore.txtar evaluates: the separators are dropped,
// not kept in the number.
func TestParseExpr_UnderscoreLiteralFilterValue(t *testing.T) {
	const q = `{a="b"} | x > 1_000`
	e, err := ParseExpr(q)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", q, err)
	}
	pipe, ok := e.(*PipelineExpr)
	if !ok {
		t.Fatalf("ParseExpr(%q): got %T, want *PipelineExpr", q, e)
	}
	if len(pipe.MultiStages) != 1 {
		t.Fatalf("ParseExpr(%q): MultiStages=%d, want 1", q, len(pipe.MultiStages))
	}
	stage, ok := pipe.MultiStages[0].(*LabelFilterExpr)
	if !ok {
		t.Fatalf("ParseExpr(%q): stage is %T, want *LabelFilterExpr", q, pipe.MultiStages[0])
	}
	nf, ok := stage.LabelFilterer.(*NumericLabelFilter)
	if !ok {
		t.Fatalf("ParseExpr(%q): filterer is %T, want *NumericLabelFilter", q, stage.LabelFilterer)
	}
	if nf.Value != 1000 {
		t.Fatalf("ParseExpr(%q): NumericLabelFilter.Value = %v, want 1000", q, nf.Value)
	}
}

// --- the parser's cursor ---------------------------------------------------------

// TestParserCursor pins the cursor: peek reads the kind after the current
// token without taking it, advance takes the current token, and each token
// taken counts down the recovery countdown to zero and no further.
func TestParserCursor(t *testing.T) {
	p := &parser{toks: lexOK(t, "a 5 b c d")}
	if got := p.peek(); got != tkNumber {
		t.Errorf("peek() = %v, want NUMBER", got)
	}
	if got := p.kind(); got != tkIdentifier {
		t.Errorf("peek() moved the cursor: kind() = %v, want IDENTIFIER", got)
	}
	p.errflag = errRecovering
	if got := p.advance(); got.kind != tkIdentifier || got.str != "a" {
		t.Errorf("advance() = %v %q, want IDENTIFIER a", got.kind, got.str)
	}
	if !p.accept(tkNumber) || p.accept(tkNumber) {
		t.Error("accept(NUMBER) must take the 5 once and then refuse the b")
	}
	if p.errflag != errRecovering-2 {
		t.Errorf("errflag after two tokens = %d, want %d", p.errflag, errRecovering-2)
	}
	p.advance()
	p.advance()
	if p.errflag != 0 {
		t.Errorf("errflag after four tokens = %d, want 0", p.errflag)
	}
	if got := p.cur(); got.kind != tkIdentifier || got.str != "d" {
		t.Errorf("cur() = %v %q, want IDENTIFIER d", got.kind, got.str)
	}
}
