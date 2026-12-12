package parseparity

import (
	"math/rand/v2"
	"slices"
	"strings"
)

// corpusSeed fixes the generated corpus: the same queries on every run, so
// a divergence the gate reports reproduces by name.
const corpusSeed = 4269

// corpusSize is how many generated queries Corpus returns besides the
// fixed edge cases.
const corpusSize = 1500

// The generator's building blocks. Every one is chosen for what it does to
// the lexer: quotes of each kind, a `#` inside and outside a string, a
// quote inside a comment, escapes valid and not, unterminated strings, and
// names quoted, dotted and Unicode.
var (
	stringLiterals = []string{
		`"a"`, `'a'`, "`a`", `"a#b"`, `'a#b'`, "`a#b`", `"a\"b"`, `'a\'b'`, `"a'b"`, `'a"b'`,
		"`a\"b`", "`a'b`", `"\x41"`, `"\q"`, `"a\\"`, `""`, `"# not a comment"`, `"line\nbreak"`,
		`"unterminated`, `'unterminated`, "`unterminated", `"ü"`, `"ü"`,
	}
	comments = []string{
		`# c`, `# "quote`, `# 'quote`, "# `quote", `# }`, `# )`, `# ]`, `#`, `# "a" 'b' ` + "`c`", `# sum(`,
	}
	metricNames = []string{
		`foo`, `http_requests_total`, `foo.bar`, `ünïcode`, `foo:bar`, `{"foo.bar"}`, `{"quoted"}`, `{__name__="foo"}`,
	}
	labelNames = []string{`job`, `"job"`, `"service.name"`, `service.name`, `le`, `ünï`}
	matchOps   = []string{`=`, `!=`, `=~`, `!~`}
	durations  = []string{`5m`, `1h`, `0s`, `1x`, `2m-2m`, `(1m+1m)`, `5m:1m`, `5m:`, `5m:step()`, `-1m`, `1.5m`}
	numbers    = []string{`1`, `0.5`, `NaN`, `Inf`, `-Inf`, `1e3`, `0x10`, `.5`, `1_000`}
	// aggregates are each aggregation operator's name and the parameter
	// argument, with its trailing comma, it takes before its expression.
	aggregates = [][2]string{
		{`sum`, ``},
		{`avg`, ``},
		{`count`, ``},
		{`topk`, `3, `},
		{`quantile`, `0.5, `},
		{`count_values`, `"v", `},
		{`limitk`, `2, `},
		{`limit_ratio`, `NaN, `},
	}
	templates = []string{
		`SEL`,
		`SEL # C`,
		`rate(SEL[DUR])`,
		`SEL[DUR]`,
		`AGG(PARAMSEL)`,
		`AGG by (LBL) (PARAMSEL)`,
		`label_replace(SEL, STR, STR, STR, STR)`,
		`label_join(SEL, STR, STR, STR)`,
		`count_values(STR, SEL)`,
		`SEL + on(LBL) group_left(LBL) SEL`,
		`SEL > bool NUM`,
		`STR`,
		`(STR)`,
		`SEL offset DUR`,
		`SEL @ NUM`,
		`SEL @ start()`,
		`absent(SEL)`,
		`histogram_quantile(NUM, sum by (le) (rate(SEL[DUR])))`,
		`SEL[DUR] offset DUR`,
		`-SEL`,
		`NUM`,
		`sort_by_label(SEL, STR)`,
		`info(SEL, {LBL=STR})`,
	}
)

// edgeCases are queries the generator would only reach by chance: nothing
// at all, whitespace and comments alone, and one of each refusal the
// reference raises while it builds a query rather than while it parses.
var edgeCases = []string{
	``, ` `, "\n", `# just a comment`, "# a\n# b", `sum(foo`, `foo{`, `foo}`, `foo[5m]`, `"string"`,
	`foo[2m-2m]`, `foo[5m:step()]`, `foo offset -(1m)`, `foo @ end()`, `rate(foo[0s])`,
	`foo[5m] # "`, "foo{job=\"a\" # c\n}", `sum by (job) (foo) # )`, `{} `, `{job=""}`,
}

// Corpus returns the generated corpus: the edge cases, then corpusSize
// queries built from the building blocks above, each with comments and
// line breaks spliced between its tokens and, for some, one character
// dropped or one quote added so the lexer meets an unterminated string or a
// stray quote. A 32,739-query corpus with none of these mixes missed the
// comment-quote class of #4199 entirely; the mix is the point.
func Corpus() []string {
	r := rand.New(rand.NewPCG(corpusSeed, corpusSeed)) //nolint:gosec // G404: a fixed corpus, not a secret
	pick := func(xs []string) string { return xs[r.IntN(len(xs))] }
	out := slices.Clone(edgeCases)
	seen := map[string]bool{}
	for _, q := range out {
		seen[q] = true
	}
	for len(out) < len(edgeCases)+corpusSize {
		q := fill(pick(templates), pick, r)
		q = spliceComments(q, pick, r)
		q = mutate(q, r)
		if !seen[q] {
			seen[q] = true
			out = append(out, q)
		}
	}
	return out
}

// fill replaces each placeholder of tmpl with a random building block.
// AGG and PARAM are one aggregation's name and parameter.
func fill(tmpl string, pick func([]string) string, r *rand.Rand) string {
	agg := aggregates[r.IntN(len(aggregates))]
	var b strings.Builder
	for i := 0; i < len(tmpl); {
		switch {
		case strings.HasPrefix(tmpl[i:], "SEL"):
			b.WriteString(selector(pick, r))
			i += len("SEL")
		case strings.HasPrefix(tmpl[i:], "STR"):
			b.WriteString(pick(stringLiterals))
			i += len("STR")
		case strings.HasPrefix(tmpl[i:], "DUR"):
			b.WriteString(pick(durations))
			i += len("DUR")
		case strings.HasPrefix(tmpl[i:], "NUM"):
			b.WriteString(pick(numbers))
			i += len("NUM")
		case strings.HasPrefix(tmpl[i:], "LBL"):
			b.WriteString(pick(labelNames))
			i += len("LBL")
		case strings.HasPrefix(tmpl[i:], "AGG"):
			b.WriteString(agg[0])
			i += len("AGG")
		case strings.HasPrefix(tmpl[i:], "PARAM"):
			b.WriteString(agg[1])
			i += len("PARAM")
		case strings.HasPrefix(tmpl[i:], "C") && i == len(tmpl)-1:
			b.WriteString(pick(comments))
			i++
		default:
			b.WriteByte(tmpl[i])
			i++
		}
	}
	return b.String()
}

// selectorMatchers bounds how many matchers a generated selector carries.
const selectorMatchers = 3

// selector builds a vector selector: a metric name, and sometimes braces
// holding matchers whose values are any string literal.
func selector(pick func([]string) string, r *rand.Rand) string {
	name := pick(metricNames)
	if strings.HasPrefix(name, "{") || r.IntN(2) == 0 {
		return name
	}
	n := r.IntN(selectorMatchers + 1)
	parts := make([]string, n)
	for i := range parts {
		parts[i] = pick(labelNames) + pick(matchOps) + pick(stringLiterals)
	}
	return name + "{" + strings.Join(parts, ", ") + "}"
}

// maxSplicedComments bounds how many comments spliceComments inserts.
const maxSplicedComments = 2

// spliceComments inserts, at up to maxSplicedComments token boundaries (a
// space), a comment and the line break that ends it.
func spliceComments(q string, pick func([]string) string, r *rand.Rand) string {
	for range r.IntN(maxSplicedComments + 1) {
		spaces := []int{}
		for i, c := range q {
			if c == ' ' {
				spaces = append(spaces, i)
			}
		}
		if len(spaces) == 0 {
			return q
		}
		at := spaces[r.IntN(len(spaces))]
		q = q[:at] + " " + pick(comments) + "\n" + q[at+1:]
	}
	return q
}

// mutateOneIn is the share of generated queries mutate breaks: one in this
// many.
const mutateOneIn = 4

// mutate drops one byte of q or inserts a quote into it, for one query in
// mutateOneIn.
func mutate(q string, r *rand.Rand) string {
	if len(q) == 0 || r.IntN(mutateOneIn) != 0 {
		return q
	}
	at := r.IntN(len(q))
	if r.IntN(2) == 0 {
		return q[:at] + q[at+1:]
	}
	quotes := []string{`"`, `'`, "`"}
	return q[:at] + quotes[r.IntN(len(quotes))] + q[at:]
}
