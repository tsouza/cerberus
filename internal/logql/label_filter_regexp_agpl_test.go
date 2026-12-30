//go:build agpl_oracle

package logql

import (
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"

	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/prometheus/prometheus/model/labels"
)

// TestLabelFilterMatcherAgreesWithLoki builds regular expressions from the
// parts Loki compares and those it matches, and holds the matcher the lowering
// filters by against Loki's own label filter. A line without the label must be
// kept as Loki keeps it. Over a value, the matcher may differ from Loki only
// where the expression as written does: Loki looks for the literal of `eu.*`
// anywhere in the value, and the lowering anchors it.
func TestLabelFilterMatcherAgreesWithLoki(t *testing.T) {
	t.Parallel()

	const expressions = 20_000
	rng := rand.New(rand.NewPCG(5128, 1))
	atoms := []string{"", "", "eu", "us", "1", "a", "b", ".*", ".+", ".*?", "[0-9]+", "^", "$", "eu.*", ".*us", "(?i)eu", "(?:)", "()", "x?", "(eu)", "e(u|)", "e(u|.*)", "e(u|(s))", "(?s).*", "ab|ac", "a{0}"}
	var build func(depth int) string
	build = func(depth int) string {
		if depth == 0 || rng.IntN(4) == 0 {
			return atoms[rng.IntN(len(atoms))]
		}
		parts := make([]string, 1+rng.IntN(3))
		for i := range parts {
			parts[i] = build(depth - 1)
		}
		switch rng.IntN(6) {
		case 0:
			return strings.Join(parts, "")
		case 1, 2:
			return "(" + strings.Join(parts, "|") + ")"
		}
		return strings.Join(parts, "|")
	}
	values := []string{"", "eu", "neu", "us", "1", "a", "b", "EU", "77", "\n"}
	// A `.*` beside a literal Loki looks for anywhere, an alternative that ignores
	// case after a literal that does not, and a repetition of a letter.
	exprs := []string{`eu.*|.*`, `eu|eu-1|.*`, `a(us|(?i:eu))|`, `a*|.*`}
	for range expressions {
		exprs = append(exprs, build(2))
	}
	changed := 0
	for _, expr := range exprs {
		if _, err := regexp.Compile("^(?s:" + expr + ")$"); err != nil {
			continue
		}
		for _, typ := range []labels.MatchType{labels.MatchRegexp, labels.MatchNotRegexp} {
			written := labels.MustNewMatcher(typ, "zone", expr)
			read := labelFilterMatcher(written)
			if read != written {
				changed++
			}
			loki := log.NewStringLabelFilter(written)
			for _, value := range values {
				want, got := lokiKeeps(loki, value), read.Matches(value)
				if got != want && (value == "" || written.Matches(value) == want) {
					t.Errorf("zone%s%q, read as %q, over %q: got %t, Loki %t", typ, expr, read.Value, value, got, want)
				}
			}
		}
	}
	if changed < expressions/10 {
		t.Fatalf("only %d of the expressions are read otherwise than written", changed)
	}
}

// lokiKeeps reports whether f keeps a line whose label zone is value, or that has
// no such label where value is empty.
func lokiKeeps(f log.LabelFilterer, value string) bool {
	set := labels.EmptyLabels()
	if value != "" {
		set = labels.FromStrings("zone", value)
	}
	b := log.NewBaseLabelsBuilder().ForLabels(set, labels.StableHash(set))
	b.Reset()
	_, ok := f.Process(0, nil, b)
	return ok
}
