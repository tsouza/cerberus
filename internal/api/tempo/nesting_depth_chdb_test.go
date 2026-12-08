//go:build chdb

package tempo_test

import (
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/schema"
)

// TestCapNestingSearch_ChDB runs, against the rootless seed's two traces,
// the queries that fill the default size cap with nesting: a run of
// parentheses around `{ }`, and a chain of `true || true`. Reference Tempo
// answers both as it answers `{ }`, with every trace: parentheses build no
// node, and `true || true` is `true`.
func TestCapNestingSearch_ChDB(t *testing.T) {
	srv := newRootlessChDBServer(t)
	maxBytes := schema.DefaultMaxQueryExpressionSizeBytes
	parens := (maxBytes - len("{ }")) / 2
	const orHead, orUnit, orEnd = "{ true", " || true", " }"
	queries := map[string]string{
		"run of parentheses": strings.Repeat("(", parens) + "{ }" + strings.Repeat(")", parens),
		"or chain":           orHead + strings.Repeat(orUnit, (maxBytes-len(orHead)-len(orEnd))/len(orUnit)) + orEnd,
	}
	want := runRegroupSearch(t, srv, "{ }", 20)
	if len(want) != 2 {
		t.Fatalf("`{ }` answered %d traces; want the seed's 2", len(want))
	}
	for name, q := range queries {
		t.Run(name, func(t *testing.T) {
			if len(q) > maxBytes {
				t.Fatalf("%d bytes, past the default size cap", len(q))
			}
			got := runRegroupSearch(t, srv, q, 20)
			if len(got) != len(want) {
				t.Fatalf("got %d traces; want %d", len(got), len(want))
			}
			for i := range want {
				if got[i].TraceID != want[i].TraceID || got[i].RootTraceName != want[i].RootTraceName ||
					got[i].RootServiceName != want[i].RootServiceName || got[i].DurationMs != want[i].DurationMs {
					t.Errorf("trace %d: got %+v; want %+v", i, got[i], want[i])
				}
			}
		})
	}
}
