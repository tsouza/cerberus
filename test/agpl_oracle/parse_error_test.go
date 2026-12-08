//go:build agpl_oracle

package agpl_oracle

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	tempo "github.com/grafana/tempo/pkg/traceql"

	ast "github.com/tsouza/cerberus/internal/traceql/ast"
)

// parseErrorSeeds adds, to the oracle's corpora, queries that reach the
// grammar's narrower corners: scoped intrinsics, nil comparisons, hints,
// compare() arguments, metrics filters and second stages, attribute lists
// and every attribute scope.
var parseErrorSeeds = []string{
	`{ span:duration > 1s }`,
	`{ trace:rootService = "a" }`,
	`{ event:name = "x" }`,
	`{ link:traceID = "x" }`,
	`{ instrumentation:version = "1" }`,
	`{ span:childCount > 1 }`,
	`{ .a != nil }`,
	`{ nil = .a }`,
	`{ nil != nil }`,
	`{ } with (sample=true)`,
	`{ } | rate() with (a = 1, b = "x")`,
	`{ } | compare({ .a = 1 }, 5, 1, 2)`,
	`{ } | compare({ .a = 1 }, 5)`,
	`{ } | rate() > -1`,
	`{ } | rate() > 1.5 < 3s`,
	`{ } | rate() | topk(1) > 2`,
	`{ } | select(span.a, resource.b)`,
	`{ resource.x = 1 && span.y = 2 }`,
	`{ event.a = 1 }`,
	`{ link.b = 2 }`,
	`{ instrumentation.c = 3 }`,
	`{ !(.a = 1) }`,
	`{ .a = minInt }`,
	`{ .a = 1 + 2 * 3 ^ 4 }`,
	`{ .a % 2 = 0 }`,
	`{ } | max_over_time(duration) by (.a, .b)`,
	`{ } | count() > 1 | by(.a) | coalesce() | select(.b)`,
	`{ status = error && kind = server }`,
	`{ } &>> { } &<< { } &> { } &< { } &~ { }`,
	`{ } !>> { } !<< { } !> { } !< { }`,
	`{ } | sum_over_time(.a) | bottomk(2)`,
	`{ } | count_over_time() by (.a, resource.b) > 10`,
}

// parseErrorInsertions are the tokens the generator inserts: every
// punctuation mark, a sample of operators, literals, keywords and
// attribute scopes, and an unknown identifier.
var parseErrorInsertions = []string{
	"{", "}", "(", ")", "|", ",", "&&", ">>", "~", "=", "!=", ">", "+", "-", "!",
	"1", "1.5", "1s", `"x"`, "true", "ok", "nil", "minInt", "foo",
	".a", ".", "parent.", "span:", "trace:", "status",
	"count", "rate", "by", "select", "compare", "topk", "with",
}

// parseErrorLexical are queries the lexer rejects, alone or past a syntax
// error that comes first.
var parseErrorLexical = []string{
	`{ .a = "x }`,
	`{ ."a }`,
	`{ .a = "\q" }`,
	`{ .a = 99999999999999999999 }`,
	`{ 'ab' }`,
	`{ } } "x`,
	`{ } "abc`,
	`{ . foo }`,
	`{ parent. }`,
	`{ .a = 1 } | rate() with (a = 'xy')`,
}

// parseErrorIssueRows are queries pinned as written, so their columns are
// the ones the issues that report them give: token spelling and the line a
// post-pipeline token reports (#4173), the expected tokens a syntax error
// lists (#4179), and the hint grammar (#4652), whose first row the
// reference accepts.
var parseErrorIssueRows = []string{
	`({ } | count() > 1) && 1`,
	`{ } | count() > 1 && { }`,
	`by(.a) | ( )`,
	`({ } | rate())`,
	`{ } | >>`,
	`{ } | rate() | foo`,
	`{ } with (a = 1) with (b = 2)`,
	`{ } | rate() with (sample = -0.5)`,
	`{ .a = 1 } with (a = -1)`,
}

// TestParserIssueRows_AB pins cerberus's verdict on each of
// parseErrorIssueRows to the reference frontend's: accepted by both, or
// rejected by both with the same message, line and column.
func TestParserIssueRows_AB(t *testing.T) {
	for _, q := range parseErrorIssueRows {
		t.Run(q, func(t *testing.T) {
			want := referenceFrontendError(q)
			got := ""
			if _, err := ast.Parse(q); err != nil {
				got = err.Error()
			}
			if got != want {
				t.Fatalf("divergence:\n tempo: %q\n  ours: %q", want, got)
			}
		})
	}
}

// TestParserSyntaxErrors_AB pins cerberus's parse error — message, line and
// column — to the reference parser's over a generated corpus of malformed
// queries: every query the reference parser rejects among each seed's
// truncations, its single-token deletions and its single-token insertions
// of parseErrorInsertions, plus the lexical errors of parseErrorLexical.
func TestParserSyntaxErrors_AB(t *testing.T) {
	corpus := parseErrorCorpus()
	var divergences []string
	compared := 0
	for _, q := range corpus {
		want, rejected := referenceParseError(q)
		if !rejected {
			continue
		}
		compared++
		got := ""
		if _, err := ast.Parse(q); err != nil {
			got = err.Error()
		}
		if got != want {
			divergences = append(divergences, fmt.Sprintf("%q\n tempo: %q\n  ours: %q", q, want, got))
		}
	}
	// The corpus must reach the grammar's states: a generator that stopped
	// producing rejections would pass vacuously.
	const minCompared = 50000
	if compared < minCompared {
		t.Fatalf("compared %d rejected queries of %d generated, want at least %d", compared, len(corpus), minCompared)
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
		t.Fatalf("%d of %d rejected queries diverge from the reference parser", len(divergences), compared)
	}
}

// referenceParseError is the reference parser's error for q and whether it
// rejects q at all. A panic inside the reference parser is not a verdict
// either side could match, so it fails the comparison loudly.
func referenceParseError(q string) (msg string, rejected bool) {
	defer func() {
		if r := recover(); r != nil {
			msg, rejected = fmt.Sprintf("reference parser panicked: %v", r), true
		}
	}()
	if _, err := tempo.ParseNoOptimizations(q); err != nil {
		return err.Error(), true
	}
	return "", false
}

// parseErrorCorpus generates the malformed-query corpus, sorted and free of
// duplicates.
func parseErrorCorpus() []string {
	var seeds []string
	for _, c := range [][]string{structuralCorpus, metricsCorpus, spansetShapeCorpus, validateCorpus, parseErrorSeeds} {
		seeds = append(seeds, c...)
	}
	set := map[string]bool{}
	for _, q := range parseErrorLexical {
		set[q] = true
	}
	for _, seed := range seeds {
		words := queryWords(seed)
		for i := range words {
			set[strings.Join(words[:i], " ")] = true
			set[strings.Join(append(append([]string{}, words[:i]...), words[i+1:]...), " ")] = true
		}
		for i := 0; i <= len(words); i++ {
			for _, w := range parseErrorInsertions {
				inserted := append(append(append([]string{}, words[:i]...), w), words[i:]...)
				set[strings.Join(inserted, " ")] = true
			}
		}
	}
	corpus := make([]string, 0, len(set))
	for q := range set {
		corpus = append(corpus, q)
	}
	sort.Strings(corpus)
	return corpus
}

// queryWords splits a query into the units the generator moves: each
// grouping punctuation mark, each string literal, and each run of other
// characters between spaces.
func queryWords(q string) []string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	inString := false
	for _, r := range q {
		switch {
		case inString:
			cur.WriteRune(r)
			if r == '"' {
				inString = false
				flush()
			}
		case r == '"':
			flush()
			cur.WriteRune(r)
			inString = true
		case r == ' ':
			flush()
		case strings.ContainsRune("{}()|,", r):
			flush()
			words = append(words, string(r))
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return words
}
