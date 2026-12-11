//go:build agpl_oracle

package agpl_oracle

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	tempo "github.com/grafana/tempo/pkg/traceql"

	ast "github.com/tsouza/cerberus/internal/traceql/ast"
)

// lenientChunk is the size of the chunks text/scanner reads its input in,
// whose boundaries the lexer's lookahead can read past.
const lenientChunk = 1 << 10

// lenientFillerReach is how far either side of a chunk boundary the
// chunk-boundary corpus slides each query's tail: past the longest
// lookahead, a scope prefix and the name after it.
const lenientFillerReach = 40

// lenientTails are the tails the chunk-boundary corpus slides across a
// chunk boundary: complete and incomplete matchers on each kind of token
// whose lookahead reads ahead (an integer, a float, a duration, a scope and
// an attribute name), connectors left dangling, an unclosed brace, a
// pipeline the cleanup keeps, and the lexical errors the lenient lexer
// stops at and the scanner errors it passes over.
var lenientTails = []string{
	`.a = 1 }`,
	`.a = }`,
	`.a = 1 && .b = }`,
	`.a = 1ms && span.b = }`,
	`span.a = 2.5 && resource.b = }`,
	`resource.a = "v" && span.b =`,
	`span.a = 1 && ( .b = || ) }`,
	`.a = 1 } | count() > 2`,
	`.a = } | count() > 2`,
	`trace:id = "x" || .b = }`,
	`event:name = || .a = 10 }`,
	`span:duration > 1s && .b = }`,
	`.a = "\q" && .b = 1 }`,
	`.a = 1 && .b = "x`,
	".a = \"\xff\" && .b = }",
	`.a != nil && && .b = 1`,
	`. = 1 && span. && .b = }`,
}

// lenientParentTails are tails naming a parent-scoped attribute, whose
// lookahead reads `parent.` and the scope after it at once. Reference
// Tempo's validation refuses such an attribute and cerberus's does not
// (#4597), so only their lenient parse is compared.
var lenientParentTails = []string{
	`parent.span.a = 2.5 && .b = }`,
	`parent.resource.a = 1 && parent. && .b = }`,
}

// lenientSpacings write a filler and a tail into a query three ways: as
// the lenient parse writes a query back, one space between tokens, so the
// text it parses has its chunk boundaries where the query has them;
// tightly, and loosely, so they fall elsewhere.
var lenientSpacings = []func(filler, tail string) string{
	func(filler, tail string) string { return `{ name = "` + filler + `" && ` + tail },
	func(filler, tail string) string {
		return `{name="` + filler + `"&&` + strings.NewReplacer(" = ", "=", " && ", "&&", " || ", "||").Replace(tail)
	},
	func(filler, tail string) string {
		return `{   name   =   "` + filler + `"   &&   ` + strings.ReplaceAll(tail, " ", "   ")
	},
}

// lenientChunkCorpus is the chunk-boundary corpus over tails: each tail,
// written each way, after a filler that slides it across the first and
// second chunk boundaries, with whitespace around the query or not, which
// the condition groups trim.
func lenientChunkCorpus(tails []string) []string {
	var corpus []string
	for _, boundary := range []int{lenientChunk, 2 * lenientChunk} {
		for _, tail := range tails {
			for _, spell := range lenientSpacings {
				for shift := -lenientFillerReach; shift <= lenientFillerReach; shift++ {
					filler := strings.Repeat("x", max(0, boundary+shift-len(spell("", ""))))
					q := spell(filler, tail)
					corpus = append(corpus, q)
					if shift%2 == 0 {
						corpus = append(corpus, "  "+q+" ")
					}
				}
			}
		}
	}
	return corpus
}

// lenientLongCorpus is #4735's queries and other long queries whose strict
// parse loses input at a chunk boundary, ORs and ANDs that fold and do
// not, and short queries the lenient parse cleans into a chain the rewrite
// folds into an array.
func lenientLongCorpus() []string {
	branches := func(attr string, n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = attr + " = " + strconv.Itoa(i)
		}
		return "{ " + strings.Join(parts, " || ") + " }"
	}
	return []string{
		"{ " + strings.Repeat(`.a = "x" && `, 85) + ".a = 1 }",
		branches(".a", 1_819),
		branches(".a", 2_001),
		"{ " + strings.Repeat(`span.a = "xxxxxxxxx" && `, 85) + "span.a = 1 }",
		branches("span.a", 1_400),
		"{ " + strings.Repeat(`span.a != "x" && `, 300) + "span.b = }",
		"{ " + strings.Repeat(`(span.a = 1 || span.b = 2) && `, 120) + "span.c = }",
		"{ " + strings.Repeat(`resource.service.name = "checkout" && `, 120) + "name = }",
		`&& { name !~ "a.*" && name !~ "b.*" }`,
		`&& { name =~ "a.*" || name =~ "b.*" }`,
		`&& { .a = 1 || .a = 2 }`,
		`&& { span.a != "x" && span.a != "y" }`,
	}
}

// intrinsicSpellings are the intrinsics a query can spell two ways, bare
// and scoped, each with a comparison of its type.
var intrinsicSpellings = [][3]string{
	{"name", "span:name", `= "x"`},
	{"status", "span:status", `= error`},
	{"kind", "span:kind", `= server`},
	{"statusMessage", "span:statusMessage", `= "x"`},
	{"duration", "span:duration", `> 1s`},
	{"rootName", "trace:rootName", `= "x"`},
	{"rootServiceName", "trace:rootService", `= "x"`},
	{"traceDuration", "trace:duration", `> 1s`},
}

// intrinsicSpellingCorpus is #4755's queries: OR branches that spell one
// intrinsic two ways, alone, beside a branch of their own, and multiplying
// the branches of an OR beside them up to and past the condition-group
// cap.
func intrinsicSpellingCorpus() []string {
	bs := make([]string, ast.MaxConditionGroups/2+1)
	for i := range bs {
		bs[i] = ".b = " + strconv.Itoa(i)
	}
	var corpus []string
	for _, s := range intrinsicSpellings {
		bare, scoped := s[0]+" "+s[2], s[1]+" "+s[2]
		corpus = append(
			corpus,
			"{ "+bare+" || "+scoped+" }",
			"{ "+scoped+" || "+bare+" }",
			"{ "+bare+" || span.a = 1 || "+scoped+" }",
			"{ ("+bare+" || "+scoped+") && ("+strings.Join(bs, " || ")+") }",
			"{ ("+bare+" || "+scoped+" || span.a = 1) && ("+strings.Join(bs, " || ")+") }",
		)
	}
	return corpus
}

// tempoGroups renders reference Tempo's condition groups for q and its
// error, each condition as its attribute, operator and operands, an
// existence test spelled as cerberus spells it.
func tempoGroups(q string) string {
	groups, err := tempo.ExtractConditionGroups(q, tempo.DefaultMaxConditionGroupsPerTagQuery)
	out := make([]string, len(groups))
	for i, g := range groups {
		conds := make([]string, len(g))
		for j, c := range g {
			op := c.Op.String()
			switch c.Op {
			case tempo.OpExists:
				op = ast.OpExists.String()
			case tempo.OpNotExists:
				op = ast.OpNotExists.String()
			}
			operands := make([]string, len(c.Operands))
			for k, o := range c.Operands {
				operands[k] = o.String()
			}
			conds[j] = normStr(c.Attribute.String() + " " + op + " " + strings.Join(operands, ","))
		}
		out[i] = "[" + strings.Join(conds, ", ") + "]"
	}
	return fmt.Sprintf("%s %v", strings.Join(out, " | "), err)
}

// cerberusGroups renders cerberus's condition groups for q as tempoGroups
// renders the reference's, an intrinsic by the name the reference prints,
// whatever scope spelled it.
func cerberusGroups(q string) string {
	groups, err := ast.ExtractConditionGroups(q)
	out := make([]string, groups.Len())
	for i := range out {
		g := groups.Group(i)
		conds := make([]string, len(g))
		for j, c := range g {
			operand := ""
			if c.Op != ast.OpExists && c.Op != ast.OpNotExists && c.Op != ast.OpNone {
				operand = c.Operand.String()
			}
			attr := c.Attribute
			attr.Spelling = ast.IntrinsicNone
			conds[j] = normStr(attr.String() + " " + c.Op.String() + " " + operand)
		}
		out[i] = "[" + strings.Join(conds, ", ") + "]"
	}
	return fmt.Sprintf("%s %v", strings.Join(out, " | "), err)
}

// TestParseLenient_AB pins #4735: cerberus's lenient parse recovers exactly
// the queries reference Tempo's ParseLenient recovers and returns the same
// error for the others, over the chunk-boundary corpus, whose tokens fall
// on a chunk boundary of the query, of the text the lenient parse writes
// back, or of both, the long queries, and the malformed-query corpus, at
// every length up to its seeds'.
func TestParseLenient_AB(t *testing.T) {
	corpus := append(append(lenientChunkCorpus(append(append([]string{}, lenientTails...), lenientParentTails...)), lenientLongCorpus()...), parseErrorCorpus()...)
	var divergences []string
	recovered, longRecovered, longRefused := 0, 0, 0
	for _, q := range corpus {
		_, refErr := tempo.ParseLenient(q)
		_, gotErr := ast.ParseLenient(q)
		if fmt.Sprint(gotErr) != fmt.Sprint(refErr) {
			divergences = append(divergences, fmt.Sprintf("ParseLenient(%.200q…)\n tempo: %v\n  ours: %v", q, refErr, gotErr))
			continue
		}
		if _, strictErr := tempo.Parse(q); strictErr != nil {
			switch {
			case refErr == nil && len(q) > lenientChunk:
				longRecovered++
				recovered++
			case refErr == nil:
				recovered++
			case len(q) > lenientChunk:
				longRefused++
			}
		}
	}
	// The corpus must reach both outcomes, past the first chunk and before
	// it: one that recovered nothing, or refused nothing, would pass
	// vacuously.
	const minRecovered, minLong = 1_000, 100
	if recovered < minRecovered || longRecovered < minLong || longRefused < minLong {
		t.Errorf("the lenient parse recovered %d queries the strict parse refuses, %d of them past %d bytes, and refused %d past it; want at least %d, %d and %d",
			recovered, longRecovered, lenientChunk, longRefused, minRecovered, minLong, minLong)
	}
	reportLenientDivergences(t, divergences, len(corpus))
}

// TestConditionGroups_AB pins the condition groups the tag routes narrow by
// to reference Tempo's over the chunk-boundary corpus, the long queries and
// OR branches spelling one intrinsic two ways (#4755): the groups of the
// query the lenient parse recovers, or none when it does not, the cap's
// error past MaxConditionGroups.
func TestConditionGroups_AB(t *testing.T) {
	corpus := append(append(lenientChunkCorpus(lenientTails), lenientLongCorpus()...), intrinsicSpellingCorpus()...)
	var divergences []string
	narrowed := 0
	for _, q := range corpus {
		want, have := tempoGroups(q), cerberusGroups(q)
		if have != want {
			divergences = append(divergences, fmt.Sprintf("ExtractConditionGroups(%.200q…)\n tempo: %.300s\n  ours: %.300s", q, want, have))
		}
		if strings.HasPrefix(want, "[") {
			narrowed++
		}
	}
	// The corpus must narrow: one whose queries all narrowed nothing would
	// pass vacuously.
	const minNarrowed = 1_000
	if narrowed < minNarrowed {
		t.Errorf("%d queries narrow; want at least %d", narrowed, minNarrowed)
	}
	reportLenientDivergences(t, divergences, len(corpus))
}

// reportLenientDivergences fails t with the first divergences, and their
// count.
func reportLenientDivergences(t *testing.T, divergences []string, compared int) {
	t.Helper()
	const shown = 40
	for i, d := range divergences {
		if i == shown {
			t.Errorf("... and %d more", len(divergences)-shown)
			break
		}
		t.Error(d)
	}
	if len(divergences) > 0 {
		t.Fatalf("%d of %d queries diverge from the reference", len(divergences), compared)
	}
}
