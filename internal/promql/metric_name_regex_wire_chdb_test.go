//go:build chdb

package promql

import (
	"context"
	"encoding/hex"
	"math/rand/v2"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestRegexNamePredicate_ChDB_ReadsStoredAndWireSpellings holds a regex
// `__name__` matcher's predicate ([metricNamePredicate]) to the rule it
// states: it accepts a stored name exactly when the regex matches the
// stored name or the name the wire spells it by
// ([format.WireMetricName]), as Go's regexp reads each. The corpus draws
// stored names below and past the candidate enumeration's cap, with
// separators in and out of zone order, leading separators, digits and
// double underscores, non-ASCII characters and invalid UTF-8 bytes; the
// regexes are each name's Prometheus-grammar spelling — which must not
// select a name the wire spells as stored — and its stored spelling, when
// it is valid UTF-8 and so a regex at all.
func TestRegexNamePredicate_ChDB_ReadsStoredAndWireSpellings(t *testing.T) {
	names := regexWireCorpus()
	values := make([]string, len(names))
	for i, n := range names {
		values[i] = "(unhex('" + hex.EncodeToString([]byte(n)) + "'))"
	}
	c := chclienttest.NewChDB(t)
	c.Seed(t, "CREATE TABLE stored_names (MetricName String) ENGINE = Memory;\n"+
		"INSERT INTO stored_names VALUES "+strings.Join(values, ", ")+";")

	s := schema.DefaultOTelMetrics()
	regexes := map[string]bool{}
	for _, n := range names {
		regexes[regexp.QuoteMeta(format.OTelToPromMetric(n))] = true
		if utf8.ValidString(n) {
			regexes[regexp.QuoteMeta(n)] = true
		}
	}
	sorted := make([]string, 0, len(regexes))
	for re := range regexes {
		sorted = append(sorted, re)
	}
	sort.Strings(sorted)
	var matchers []*labels.Matcher
	for _, re := range sorted {
		for _, typ := range []labels.MatchType{labels.MatchRegexp, labels.MatchNotRegexp} {
			matchers = append(matchers, labels.MustNewMatcher(typ, "__name__", re))
		}
	}
	for chunk := range slices.Chunk(matchers, regexWireChunk) {
		got := acceptedStoredNames(t, c, chunk, s)
		for i, m := range chunk {
			for _, n := range names {
				wire := format.WireMetricName(n)
				positive := labels.MustNewMatcher(labels.MatchRegexp, "__name__", m.Value)
				want := (positive.Matches(n) || positive.Matches(wire)) == (m.Type == labels.MatchRegexp)
				if got[n][i] != want {
					t.Errorf("%s on stored %q (wire %q): accepted=%v, want %v", m, n, wire, got[n][i], want)
				}
			}
		}
	}
}

// regexWireChunk is how many matchers one statement evaluates, which keeps
// its text under ClickHouse's max_query_size.
const regexWireChunk = 16

// acceptedStoredNames evaluates each matcher's predicate over every stored
// name in one statement, and returns, per stored name, whether each
// matcher accepts it.
func acceptedStoredNames(t *testing.T, c *chclienttest.Client, matchers []*labels.Matcher, s schema.Metrics) map[string][]bool {
	t.Helper()
	preds := make([]string, len(matchers))
	var args []any
	for i, m := range matchers {
		b := &chsql.Builder{}
		if err := b.Expr(metricNamePredicate(m, s)); err != nil {
			t.Fatal(err)
		}
		pred, predArgs, err := b.Build()
		if err != nil {
			t.Fatal(err)
		}
		preds[i] = "toString(toUInt8(" + pred + "))"
		args = append(args, predArgs...)
	}
	rows, err := c.QueryStrings(context.Background(),
		"SELECT concat(hex(MetricName), ':', arrayStringConcat(["+strings.Join(preds, ", ")+"], '')) FROM stored_names", args...)
	if err != nil {
		t.Fatalf("%v", err)
	}
	out := make(map[string][]bool, len(rows))
	for _, row := range rows {
		h, bits, _ := strings.Cut(row, ":")
		raw, err := hex.DecodeString(h)
		if err != nil {
			t.Fatal(err)
		}
		accepted := make([]bool, len(bits))
		for i := range bits {
			accepted[i] = bits[i] == '1'
		}
		out[string(raw)] = accepted
	}
	return out
}

// regexWireCorpusSize is how many stored names the corpus holds.
const regexWireCorpusSize = 160

// regexWireCorpus returns distinct stored names: fixed witnesses of each
// rule of the wire spelling, and random names over an alphabet weighted to
// separators.
func regexWireCorpus() []string {
	out := []string{
		"plain_name", "a.b.c", "cloudsql.googleapis.com/database/up", "a/b.c", "a.b/c_d",
		"a.b.c.d.e.f.g.h", "a/b/c/d/e/f/g/h", "a.b.c.d.e.f.g_h", "a.b.c.d.e.f_g",
		"_a.b", "_.a", "__a.b", ".lead", "1st.metric", "foo-lat", "métrica.ção_total", "m\xffx.y", "a:b.c",
	}
	rng := rand.New(rand.NewPCG(4710, 3))
	alphabet := []string{"a", "z", "_", "_", ".", ".", "/", ":", "1", "-", "é", "\xff"}
	seen := map[string]bool{}
	for _, n := range out {
		seen[n] = true
	}
	for len(out) < regexWireCorpusSize {
		var b strings.Builder
		for range 1 + rng.IntN(12) {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		if n := b.String(); !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}
