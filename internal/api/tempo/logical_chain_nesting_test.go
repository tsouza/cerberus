package tempo

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/schema"
)

// nestingChainHeights are the chain lengths TestLogicalChainNestingIsConstant
// compares: past the chains ClickHouse refused at its parse depth, up to
// thousands whose search statement stays within the statement-size bound.
var nestingChainHeights = []int{100, 1_000, 2_000}

// sqlParenthesisDepth is the deepest the parentheses of the statements sqls
// nest.
func sqlParenthesisDepth(sqls []string) int {
	deepest := 0
	for _, sql := range sqls {
		depth := 0
		for _, r := range sql {
			switch r {
			case '(':
				depth++
				deepest = max(deepest, depth)
			case ')':
				depth--
			}
		}
	}
	return deepest
}

// TestLogicalChainNestingIsConstant pins #4729's nesting: the statements
// /api/search and the V2 tag routes ask for a filter of one logical
// operator's chain of distinct comparisons nest as deep at every height,
// where they nested one level deeper per operator and ClickHouse refused a
// chain of a few hundred at its parse depth (Code 306). The tag routes
// narrow by `&&` chains: an `||` chain this tall expands past the
// condition-group cap.
func TestLogicalChainNestingIsConstant(t *testing.T) {
	t.Parallel()
	chain := func(op, format string, n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = strings.ReplaceAll(format, "N", strconv.Itoa(i))
		}
		return "{ " + strings.Join(parts, " "+op+" ") + " }"
	}
	surfaces := []struct {
		name  string
		chain func(n int) string
		ask   func(t *testing.T, h *Handler, q string)
	}{
		{"search &&", func(n int) string { return chain("&&", `name > "aN"`, n) }, askSearch},
		{"search ||", func(n int) string { return chain("||", `name < "aN"`, n) }, askSearch},
		{"tag values &&", func(n int) string { return chain("&&", `name > "aN"`, n) }, func(t *testing.T, h *Handler, q string) {
			r, err := h.ResolveTagName("span.child.index")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := h.FetchTagValues(context.Background(), r, TagValuesRouteV2, q, pipelineFixtureStart, pipelineFixtureEnd); err != nil {
				t.Fatalf("FetchTagValues: %.300v", err)
			}
		}},
		{"tag names &&", func(n int) string { return chain("&&", `name > "aN"`, n) }, func(t *testing.T, h *Handler, q string) {
			if _, err := h.CollectAttributeTagScopes(context.Background(), "span", TagsRouteV2, q, pipelineFixtureStart, pipelineFixtureEnd); err != nil {
				t.Fatalf("CollectAttributeTagScopes: %.300v", err)
			}
		}},
	}
	for _, s := range surfaces {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			depths := make([]int, len(nestingChainHeights))
			for i, n := range nestingChainHeights {
				q := &sqlRecordingQuerier{}
				s.ask(t, New(q, schema.DefaultOTelTraces(), "v1.0.0-test", nil), s.chain(n))
				if len(q.sqls) == 0 {
					t.Fatalf("height %d asked ClickHouse nothing", n)
				}
				depths[i] = sqlParenthesisDepth(q.sqls)
			}
			for i := range depths {
				if depths[i] != depths[0] {
					t.Errorf("heights %v nest %v parenthesis levels deep; want as deep at every height", nestingChainHeights, depths)
					break
				}
			}
		})
	}
}

// askSearch asks /api/search for q, which must be answered.
func askSearch(t *testing.T, h *Handler, q string) {
	t.Helper()
	vals := url.Values{}
	vals.Set("q", q)
	if status, msg := httpOutcome(t, h.handleSearch, "/api/search?"+vals.Encode()); status != http.StatusOK {
		t.Fatalf("got %d %.300q; want it answered", status, msg)
	}
}
