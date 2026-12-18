package latencygate

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/promql/promparse"

	"github.com/tsouza/cerberus/test/perf/nightly"
	"github.com/tsouza/cerberus/test/perf/smoke"
)

// repoRoot is the repository root: go test runs a package's tests in the
// package's own directory, three levels below it.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// TestCorpus_HoldsEveryHeadAndEverySentinel builds the corpus from the tree:
// every head contributes fixtures, every fixture reads its own seed under its
// own label, and every nightly and smoke sentinel is a shape.
func TestCorpus_HoldsEveryHeadAndEverySentinel(t *testing.T) {
	shapes, err := Corpus(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	heads := map[string]int{}
	labels := map[string]bool{}
	for _, s := range shapes {
		if ids[s.ID] {
			t.Errorf("shape %s appears twice", s.ID)
		}
		ids[s.ID] = true
		if s.Source != SourceFixture {
			continue
		}
		heads[strings.SplitN(s.ID, "/", 2)[0]]++
		if s.Seed == "" || s.Label == "" || labels[s.Label] {
			t.Errorf("fixture %s: seed %d bytes, label %q (unique: %v)", s.ID, len(s.Seed), s.Label, !labels[s.Label])
		}
		labels[s.Label] = true
		if readsData(t, s) && !strings.Contains(s.Params.Encode(), url.Values{"": {FixtureLabel + `="` + s.Label + `"`}}.Encode()[1:]) &&
			!strings.Contains(s.Params.Get("q"), FixtureLabel+` = "`+s.Label+`"`) {
			t.Errorf("fixture %s: its request %s reads data but does not select %s=%q", s.ID, s.Params.Encode(), FixtureLabel, s.Label)
		}
	}
	for _, head := range fixtureHeads {
		if heads[head.dir] == 0 {
			t.Errorf("no %s fixture is in the corpus", head.dir)
		}
	}
	for _, s := range nightly.Sentinels {
		if !ids[SourceNightly+"/"+s.Name] {
			t.Errorf("nightly sentinel %s is not in the corpus", s.Name)
		}
	}
	for _, s := range smoke.Sentinels {
		if !ids[SourceSmoke+"/"+s.Name] {
			t.Errorf("smoke sentinel %s is not in the corpus", s.Name)
		}
	}
	t.Logf("%d shapes: fixtures per head %v", len(shapes), heads)
}

// readsData reports whether a fixture shape's request selects series, lines
// or spans at all: a PromQL query with a vector selector, a LogQL query with a
// stream selector, and every TraceQL query (isolateTraceQL gives one without
// a filter a filter of its own). A constant query such as `vector(1)` has
// nothing to isolate.
func readsData(t *testing.T, s Shape) bool {
	t.Helper()
	switch {
	case strings.HasPrefix(s.ID, "promql/"):
		query := s.Params.Get("query")
		if query == "" {
			query = s.Params.Get("match[]")
		}
		expr, err := promparse.New().ParseExpr(query)
		if err != nil {
			t.Fatalf("%s: %v", s.ID, err)
		}
		selects := false
		parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
			_, ok := node.(*parser.VectorSelector)
			selects = selects || ok
			return nil
		})
		return selects
	case strings.HasPrefix(s.ID, "logql/"):
		return strings.Contains(s.Params.Get("query"), "{")
	}
	return true
}
