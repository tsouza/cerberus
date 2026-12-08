//go:build agpl_oracle

package agpl_oracle

import (
	"regexp"
	"strings"
	"testing"

	ast "github.com/tsouza/cerberus/internal/traceql/ast"
)

// scalarGrammarCorpus holds queries on the edges of the grammar's scalar
// expressions: the operands a scalar expression admits (a number, a negated
// number, an aggregate, a parenthesised scalar expression), a parenthesised
// scalar expression opening a query or a pipeline, and a query that is a
// comparison between parenthesised scalar pipelines. Each is answered with
// the reference frontend's verdict and, for a rejection, its message.
var scalarGrammarCorpus = []string{
	// Comparisons between scalar pipelines (#4171).
	`({ } | count()) > 1`,
	`({ } | avg(duration)) > 1s`,
	`({ } | count()) > ({ } | count())`,
	`({ } | count())`,
	`(({ } | count())) > 1`,
	`({ } | count() > 1 | count()) > 1`,
	`({ } | by(.a) | select(.b, .c) | count()) > 1`,
	`({ } | coalesce() | count()) > 1`,
	`(by(.a) | count()) > 1`,
	`(({ }) | count()) > 1`,
	`({ } && { } | count()) > 1`,
	`({ } | count()) + ({ } | count()) > 1`,
	`({ } | count()) / ({ } | count()) > 1`,
	`({ } | count()) > (({ } | count()) + ({ } | count())) * ({ } | count())`,
	`({ } | count()) + (1 > count() | count()) > 1`,
	`({ } | count()) > 1 with (sample=true)`,
	`({ .a = 1 } | count()) > ({ } | count()) with (sample=true)`,
	`({ } | count()) > 1.5`,
	`({ } | count()) > maxInt`,
	`({ name > 3 } | count()) > 1`,
	`({ } | max(name)) > 1`,
	`({ } | count()) > "a"`,
	`({ } | count()) > true`,
	`({ } | count()) > ok`,
	`({ } | count()) + ({ } | count()) > "a"`,
	`({ } | count() > 1 | count()) > "a"`,
	`({ .a = 1 } && { } | count()) > "a"`,
	`({ } | by(.a) | select(.b, .c) | count()) > "a"`,
	`({ } | count()) ^ ({ } | count()) ^ ({ } | count()) > "a"`,
	`({ } | count()) - ({ } | count()) - ({ } | count()) > "a"`,
	`({ } | count()) > (1)`,
	`({ } | count()) > count()`,
	`({ } | count()) > { }`,
	`({ } | count()) > -1`,
	`({ } | count()) > -1s`,
	`({ } | count()) > foo`,
	`({ } | count()) > nil`,
	`({ } | count()) >`,
	`({ } | count()) > (`,
	`({ } | count()) +`,
	`({ } | count()) ^ 2 > 1`,
	`({ } | count()) | rate()`,
	`({ } | count()) with (sample=true)`,
	`({ } | count()) + ({ }) > 1`,
	`({ } | count()) + ({ } | by(.a)) > 1`,
	`({ } | count()) + (count()) > 1`,
	`({ } | count()) + ((count())) > 1`,
	`({ } | count()) + ({ } | count() > 1) > 1`,
	`({ } | count()) > ({ } | count() > 1)`,
	`({ } | count()) > ({ })`,
	`({ } | count()) > ((count() > 1) | count())`,
	`({ } | count()) > ((count()) > 1 | count())`,
	`({ } | count()) > (({ }) | count())`,
	`(({ } | count()) > 1)`,
	`((({ } | count()) > 1))`,
	`(((({ } | count()))) > 1)`,
	`(({ } | count()) + 1) > 1`,
	`({ } | count() + 1) > 1`,
	`({ } | count() | count()) > 1`,
	`({ } | count() | rate()) > 1`,
	`({ } | count() > 1) > 1`,
	`{ } && ({ } | count())`,
	`{ } | ({ } | count())`,
	`({ } | count() > 1) && ({ } | count())`,
	`1 + ({ } | count()) > 1`,
	`1 < ({ } | count())`,
	`(coalesce() | count()) > 1`,
	// A parenthesised scalar expression opening a query or a pipeline
	// (#4178).
	`(count()) > 1`,
	`(count()) > (sum(.a))`,
	`{ } | (count()) > (count())`,
	`{ } | (1) = count()`,
	`(1) > count()`,
	`((count())) > 1`,
	`(count() + 1) > 2`,
	`(1 + count()) > 1`,
	`(-1) < count()`,
	`(- 1) < count()`,
	`((1)) > count()`,
	`(count()) > 1s`,
	`(count()) > 1 | rate()`,
	`(count()) > 1 | by(.a) | count() > 1`,
	`((count()) > 1)`,
	`(((count()) > 1))`,
	`({ } | count() > 1) && ((count()) > 1)`,
	`({ } | count() > 1) && (count())`,
	`(count())`,
	`(count()) | rate()`,
	`(count() + 1) | rate()`,
	`(count()`,
	`((count()) > 1) | rate()`,
	`((count()) > 1) && { }`,
	`(((count())) > 1)`,
	`(((count())))`,
	`((count()) + 1 > 2)`,
	// The scalar filter's number-type rule and literal operands (#4172).
	`{ } | avg(name) > 1`,
	`{ } | max(name) > "a"`,
	`{ } | count() > "a"`,
	// A negated operand that is not a number (#4204).
	`{ } | -count() < 1`,
	`{ } | 1 > -count()`,
	`{ } | count() > (-count())`,
	`- count() > 1`,
	`(-count()) < 1`,
	// Literals that are not numbers (#4213).
	`{ } | "a"`,
	`{ } | server`,
	`{ } | true > count()`,
	`{ } | count() = "a"`,
	`{ } | 1 + "a" > 2`,
	`{ } | (count()) = ok`,
	`{ } | ok > count()`,
	`{ } | kind`,
	`{ } | true`,
	`{ } | count() > foo`,
	`{ } | count() > maxInt`,
	`{ } | count() > nil`,
	`{ } | count() > .a`,
	`{ } | count() > (`,
	`{ } | count() >`,
	`{ } | count() > 1 +`,
	`"a" > count()`,
	`true`,
	`ok`,
	`.a`,
	`nil`,
	`)`,
	`{ } | .a`,
	`{ } | nil`,
	`{ } | )`,
	// Parenthesised scalar operations, printed in a validation message or
	// rejected at a literal (#4214).
	`{ } | count() > (1 + 2) * "a"`,
	`{ } | count() > (1 - 2) - "a"`,
	`{ } | count() = (1 + 2) * true`,
	`{ } | count() > (1 + 2) * 1s`,
	`{ } | count() > 2 * (1s + 2)`,
	`{ } | (count() + 1) * 2s > 2`,
}

// literalTokenSpelling matches the reference parser's names for its literal
// tokens, which cerberus's parser spells in lower case until #4173 is fixed.
var literalTokenSpelling = regexp.MustCompile(`\b(INTEGER|FLOAT|DURATION|STRING|IDENTIFIER)\b`)

// sameLiteralSpelling lower-cases the literal token names in a parse error,
// so the comparison below holds whichever way #4173 spells them.
func sameLiteralSpelling(msg string) string {
	return literalTokenSpelling.ReplaceAllStringFunc(msg, strings.ToLower)
}

// TestScalarGrammar_AB pins that cerberus gives every query of
// scalarGrammarCorpus the reference frontend's verdict and, for a rejection,
// its message, line and column.
func TestScalarGrammar_AB(t *testing.T) {
	for _, q := range scalarGrammarCorpus {
		t.Run(q, func(t *testing.T) {
			want := referenceFrontendError(q)
			got := ""
			if _, err := ast.Parse(q); err != nil {
				got = err.Error()
			}
			if sameLiteralSpelling(got) != sameLiteralSpelling(want) {
				t.Fatalf("divergence:\n tempo: %q\n  ours: %q", want, got)
			}
		})
	}
}
