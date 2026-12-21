//go:build agpl_oracle

package lsyntax

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	lokisyntax "github.com/grafana/loki/v3/pkg/logql/syntax"
)

// parseErrorSeeds add, to the oracle's corpora, queries that reach the
// grammar's narrower corners: every log-range shape, unwrap conversions and
// post-filters, the label_format, drop and keep forms, every binary-operator
// modifier, the two-argument aggregations and comments.
var parseErrorSeeds = []string{
	`count_over_time({a="b"}[5m] offset 1h)`,
	`count_over_time(({a="b"})[5m] offset 1h)`,
	`count_over_time(({a="b"} |= "x")[5m])`,
	`count_over_time(({a="b"} | unwrap x)[5m])`,
	`sum_over_time({a="b"}[5m] | unwrap x)`,
	`sum_over_time({a="b"}[5m] offset 1h | json | unwrap x)`,
	`sum_over_time({a="b"} | json | unwrap duration_seconds(x) | x > 1 [5m] offset -5m)`,
	`sum_over_time({a="b"} | unwrap bytes(x) [5m]) without (c)`,
	`quantile_over_time(0.5, {a="b"} | unwrap x [5m]) by ()`,
	`{a="b"} | label_format x=y, z="{{.a}}"`,
	`{a="b"} | drop a, b="c", d=~"e" | keep f!="g", h!~"i"`,
	`{a="b"} | logfmt --strict a, b="c"`,
	`{a="b"} | json a, b="c.d"`,
	`{a="b"} | x = ip("1.2.3.4") or y != ip("::1")`,
	`{a="b"} | x == 5KB, y <= -5m and (z >= -1.5 or w < +2)`,
	`{a="b"} |= "x" or "y" |~ ip("1.1.1.1") or "z" !> "w"`,
	`rate({a="b"}[1m]) * on (c, d) group_right (e) rate({a="b"}[1m])`,
	`rate({a="b"}[1m]) - ignoring () group_left () rate({a="b"}[1m])`,
	`rate({a="b"}[1m]) unless on () rate({a="b"}[1m]) or bool rate({a="b"}[1m])`,
	`rate({a="b"}[1m]) % 2 ^ 3 ^ 4 <= 5 == bool 6 != 7 >= 8 < 9`,
	`sum by (a) (rate({a="b"}[1m])) by (c)`,
	`topk by (a) (5, rate({a="b"}[1m]))`,
	`approx_topk(5, rate({a="b"}[1m]))`,
	`sort(rate({a="b"}[1m])) without (c)`,
	`(({a="b"}))`,
	`((rate({a="b"}[1m])))`,
	`vector(5) + -5`,
	"{a=\"b\"} # comment\n|= \"x\"",
	"{a=`b`} |= `x`",
	`variants(count_over_time({a="b"}[1m]), sum_over_time({a="b"} | unwrap x [1m])) of ({a="b"} | json [1m] offset 1h)`,
	`label_replace(rate({a="b"}[1m]), "a", "b", "c", "d") by (x)`,
	`count_over_time({a="b"} | decolorize | line_format "x" | regexp "(?P<a>.)" | pattern "<a>" | unpack [1m])`,
	// Seeds whose last construct Loki refuses as it builds it, so that a
	// syntax error Loki's grammar recovers from before it still reaches it.
	`{a="b", c="d"} | label_format x=y, z="w" | regexp "("`,
	`{a="b", c="d"} |= "x" | pattern "<_><_>"`,
	`count_over_time({a="b", c="d"}[1m]) + count_over_time({e=~"("}[1m])`,
	`sum(count_over_time({a="b"} | json [1m] offset 1h)) by (x) / on (y) count_over_time({e="f"} | g!~"(" [1m])`,
	`variants(count_over_time({a="b"}[1m])) of (({a="b", c="d"})[1m]) + vector(1) * count_over_time({e="f"} | drop g=~"(" [1m])`,
	`sum by (x) (count_over_time({a="b", c="d"} | label_format x=y, z="w" | keep q!~"(" [1m]))`,
	`label_replace(count_over_time(({a="b", c="d"} | json)[1m] offset 1h), "a", "b", "c", "d") or count_over_time({e="f"} |~ "x" | regexp "(" [1m])`,
	`max_over_time({a="b", c="d"}[1m] | unwrap x | y="z") without (w) > bool on (v) group_left (u) max_over_time({e=~"("} | unwrap x [1m])`,
}

// parseErrorInsertions are the tokens the generator inserts: every
// punctuation mark and operator, literals of every kind, every keyword, a
// function name of each family, an unknown identifier and characters no
// token starts with.
var parseErrorInsertions = []string{
	"{", "}", "(", ")", "[5m]", ",", "|", "|=", "|~", "|>", "!=", "!~", "!>",
	"=", "=~", "==", ">", ">=", "<", "<=", "+", "-", "*", "/", "%", "^",
	`"x"`, "5", "1.5", "5m", "-5m", "1KB", "--strict", "foo",
	"ip", "json", "logfmt", "regexp", "pattern", "unpack", "line_format", "label_format",
	"decolorize", "drop", "keep", "unwrap", "by", "without", "on", "ignoring",
	"group_left", "group_right", "bool", "offset", "and", "or", "unless",
	"rate", "quantile_over_time", "sum", "topk", "vector", "label_replace", "variants", "of",
	"bytes", "duration_seconds", ".", "@", "!", "'a'",
}

// parseErrorLexical are queries the scanner rejects, alone or past a syntax
// error that comes first.
var parseErrorLexical = []string{
	`{a="b`,
	`{a="b\q"}`,
	"{a=`b}",
	`{a="b"} |= "\xff"`,
	"{a=\"b\xff\"}",
	`count_over_time({a="b"}[5x])`,
	`count_over_time({a="b"}[5m`,
	`count_over_time({a="b"}[])`,
	`{a="b"} | x > 0x`,
	`{a="b"} | x > 1e`,
	`{a="b"} | x > 1_`,
	`{a="b"} | x > 0b2`,
	`{a="b"} | x > 'ab'`,
	`{a="b"} | x > '`,
	`{a="b"} } | x > 1e`,
	`} {a="b`,
	"{a=\"b\"}\n|= \"x\"\n| json\n| x > 1e",
	"{a=\"b\"}\n\t|= \"x\" }",
	"{a=\"b\"} |= \"é\" }",
	"{a=\"b\"} /* c */ |= \"x\" }",
	"{a=\"b\"} // c",
	`{a="b"} /* c`,
	"{a=\"b\"} /* \xff */ | x > 0b1",
	"{a=\"b\"} | x > 5m\xff",
	"{a=\"b\"} | x > 5\xff",
	"{a=\"b\"} | x > -5m\x00",
	"{a=\"b\"} | logfmt --strict\xff",
	"{a=\"b\"} | x =\xff \"y\"",
	"{a=\"b\"} |=\xff \"y\"",
	"{a=\"b\"} \xff",
	"rate\xff({a=\"b\"}[1m])",
	"rate(\xff{a=\"b\"}[1m])",
	"sum by\xff(a) (rate({a=\"b\"}[1m]))",
	"sum by (a)\xff(rate({a=\"b\"}[1m]))",
	"{a=\"b\"} | rate = \"x\" \xff",
	"{a=\"b\"} | rate = \"x\" \x00",
	"{a=\"b\"}[5m\xff]",
	"{a=\"b\"} # \xff",
	"{a=\"b\"} | x > 1 \x00",
	"{é=\"b\"} | ü > 1e",
	"{a=\"é\"}\n\t| x > 1e",
	"{a=\"b\"}\r\n| x >",
	"{a=\"b\"}\n",
	"{a=\"b\"}\n\n",
	"sum\v(rate({a=\"b\"}[1m]))",
	"sum\u00a0by (a) (rate({a=\"b\"}[1m]))",
	"{a=\"b\"} | x > 1٣",
	"{a=\"b\"} | x > 1٣m",
	"{a=\"b\"} | x > -٣m",
	`{a="b"} | x > '\''`,
	`{a="b"} |= "\uD800"`,
	`{a="b"} |= "\777"`,
	`{a="b"} |= "\x4"`,
	"{a=`b\nc`} |= `",
	`{a="b"} |= "x" // c`,
	`{a="b"} |= "x" /`,
	`sort by (a) (rate({a="b"}[1m]))`,
	`{a=~".*"}`,
	`{a="b"} | regexp "("`,
	`{a="b"} | regexp "(" |= "\q"`,
	`{a="b"} | regexp "(" "\q"`,
	`{a=~"("} |= "\q"`,
	`{a="b" x | regexp "("`,
	`{a="b"} | label_format a=b, | regexp "("`,
	`rate({a="b"}[1m] foo | regexp "(")`,
}

// parseErrorIssueRows are the queries #4201 and #4556 report, pinned as
// written so their columns are the ones the issues give.
var parseErrorIssueRows = []string{
	`{a="b"`,
	`{a="b"} |=`,
	`{a="b"} | json | x >`,
	`rate({a="b"})`,
	`sum(rate({a="b"}[5m])) by`,
	`{a="b"} | foo`,
	`count_over_time({a="b"}[5x])`,
	`{a="b"} | x > -.5ms`,
	`{a="b"} | x > -.5µs`,
	`count_over_time({a="b"}[5m] offset -.5ms)`,
	`count_over_time({a="b"}[5m] offset -.5h30m)`,
	`{a="b"} | x > -0`,
	`{a="b"} | x > -0e3`,
	`{a="b"} | x > -0_1`,
}

// TestAGPLOracle_ParseErrorIssueRows pins cerberus's verdict on each of
// parseErrorIssueRows to Loki's: accepted by both, or rejected by both with
// the same message, line and column.
func TestAGPLOracle_ParseErrorIssueRows(t *testing.T) {
	for _, q := range parseErrorIssueRows {
		t.Run(q, func(t *testing.T) {
			want, _ := referenceParseError(q)
			if got := parseErrorText(q); got != want {
				t.Fatalf("divergence:\n loki: %q\n ours: %q", want, got)
			}
		})
	}
}

// TestAGPLOracle_ParseErrors pins cerberus's parse error — message, line and
// column — and its acceptance to Loki's over a generated corpus of malformed
// queries: each seed's truncations at every byte and every word, its
// single-word deletions, and its single-word insertions and substitutions
// of parseErrorInsertions, plus the scanner errors of parseErrorLexical.
func TestAGPLOracle_ParseErrors(t *testing.T) {
	corpus := parseErrorCorpus()
	var divergences []string
	rejected := 0
	for _, q := range corpus {
		want, refRejected := referenceParseError(q)
		if refRejected {
			rejected++
		}
		if got := parseErrorText(q); got != want {
			divergences = append(divergences, fmt.Sprintf("%q\n loki: %q\n ours: %q", q, want, got))
		}
	}
	if dir := os.Getenv("ORACLE_DUMP_DIR"); dir != "" {
		_ = os.WriteFile(dir+"/parse-error-divergences.txt", []byte(strings.Join(divergences, "\n")), 0o644)
	}
	// The corpus must reach the grammar's error states: a generator that
	// stopped producing rejections would pass vacuously.
	const minRejected = 50000
	if rejected < minRejected {
		t.Fatalf("Loki rejects %d of %d generated queries, want at least %d", rejected, len(corpus), minRejected)
	}
	const shown = 40
	for i, d := range divergences {
		if i == shown {
			t.Errorf("... and %d more", len(divergences)-shown)
			break
		}
		t.Error(d)
	}
	if len(divergences) > 0 {
		t.Fatalf("%d of %d generated queries diverge from Loki", len(divergences), len(corpus))
	}
}

// parseErrorText is cerberus's parse error for q, or "" when it accepts q.
func parseErrorText(q string) string {
	if _, err := ParseExpr(q); err != nil {
		return packageAgnostic(err.Error())
	}
	return ""
}

// referenceParseError is Loki's parse error for q and whether it rejects q
// at all. A panic inside Loki's parser is not a verdict either side could
// match, so it fails the comparison loudly.
func referenceParseError(q string) (msg string, rejected bool) {
	defer func() {
		if r := recover(); r != nil {
			msg, rejected = fmt.Sprintf("reference parser panicked: %v", r), true
		}
	}()
	if _, err := lokisyntax.ParseExpr(q); err != nil {
		return packageAgnostic(err.Error()), true
	}
	return "", false
}

// parseErrorCorpus generates the malformed-query corpus, sorted and free of
// duplicates.
func parseErrorCorpus() []string {
	var seeds []string
	seeds = append(seeds, corpus...)
	seeds = append(seeds, rejectCorpus...)
	seeds = append(seeds, parseErrorSeeds...)
	set := map[string]bool{}
	for _, q := range parseErrorLexical {
		set[q] = true
	}
	for _, q := range parseErrorIssueRows {
		set[q] = true
	}
	for _, seed := range seeds {
		for i := range len(seed) {
			set[seed[:i]] = true
		}
		words := queryWords(seed)
		for i := range words {
			set[strings.Join(words[:i], " ")] = true
			set[strings.Join(append(append([]string{}, words[:i]...), words[i+1:]...), " ")] = true
		}
		for i := 0; i <= len(words); i++ {
			for _, w := range parseErrorInsertions {
				inserted := append(append(append([]string{}, words[:i]...), w), words[i:]...)
				set[strings.Join(inserted, " ")] = true
				if i < len(words) {
					substituted := append(append(append([]string{}, words[:i]...), w), words[i+1:]...)
					set[strings.Join(substituted, " ")] = true
				}
			}
		}
	}
	out := make([]string, 0, len(set))
	for q := range set {
		out = append(out, q)
	}
	sort.Strings(out)
	return out
}

// queryWords splits a query into the units the generator moves: each
// grouping punctuation mark, each string literal, each range and each run
// of other characters between spaces.
func queryWords(q string) []string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	var closer rune
	escaped := false
	for _, r := range q {
		switch {
		case closer != 0:
			cur.WriteRune(r)
			switch {
			case escaped:
				escaped = false
			case r == '\\' && closer == '"':
				escaped = true
			case r == closer:
				closer = 0
				flush()
			}
		case r == '"' || r == '`':
			flush()
			cur.WriteRune(r)
			closer = r
		case r == '[':
			flush()
			cur.WriteRune(r)
			closer = ']'
		case r == ' ' || r == '\n' || r == '\t':
			flush()
		case strings.ContainsRune("{}(),", r):
			flush()
			words = append(words, string(r))
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return words
}
