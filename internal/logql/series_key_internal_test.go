package logql

import (
	"testing"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
)

// TestEmptyTellsApart pins behind which stages the key of a series holds the
// labels that a line writes empty.
func TestEmptyTellsApart(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]bool{
		`max_over_time({job="a"} | json | unwrap n [5m])`:                                       true,
		`max_over_time({job="a"} | unpack | unwrap n [5m])`:                                     true,
		`max_over_time({job="a"} | logfmt --keep-empty | unwrap n [5m])`:                        true,
		`max_over_time({job="a"} | logfmt --keep-empty | regexp "(?P<r>n)=" | unwrap n [5m])`:   true,
		`max_over_time({job="a"} | logfmt --keep-empty | pattern "<r>=<_>" | unwrap n [5m])`:    true,
		`max_over_time({job="a"} | logfmt n | pattern "<_> p=<p>" | unwrap n [5m])`:             true,
		`max_over_time({job="a"} | json n | pattern "<_> p=<p>" | unwrap n [5m])`:               true,
		`max_over_time({job="a"} | json n | regexp "p=(?P<p>.*)" | unwrap n [5m])`:              true,
		`max_over_time({job="a"} | pattern "n=<n> <_>" | regexp "p=(?P<p>.*)" | unwrap n [5m])`: true,
		`max_over_time({job="a"} | logfmt | unwrap n [5m])`:                                     false,
		`max_over_time({job="a"} | json | logfmt | unwrap n [5m])`:                              false,
		`max_over_time({job="a"} | json n, p | unwrap n [5m])`:                                  false,
		`max_over_time({job="a"} | pattern "n=<n> <_>" | label_format p="" | unwrap n [5m])`:    false,
		`max_over_time({job="a"} | unwrap n [5m])`:                                              false,
		`count_over_time({job="a"} | json [5m])`:                                                false,
	} {
		expr, err := syntax.ParseExpr(query)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if got := emptyTellsApart(expr.(*syntax.RangeAggregationExpr)); got != want {
			t.Errorf("%s: %v, want %v", query, got, want)
		}
	}
}
