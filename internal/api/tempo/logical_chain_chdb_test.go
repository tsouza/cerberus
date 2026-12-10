//go:build chdb

package tempo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/tempo"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	traceql_lower "github.com/tsouza/cerberus/internal/traceql"
	traceql "github.com/tsouza/cerberus/internal/traceql/ast"
)

// logicalChainStart and logicalChainEnd are the request window of
// conditionGroupsWindow.
var (
	logicalChainStart = time.Unix(1777593600, 0).UTC()
	logicalChainEnd   = time.Unix(1777680000, 0).UTC()
)

// distinctChainHeight is the height of the chains of distinct comparisons
// logicalChains builds: past the few hundred `&&` whose nested rendering
// ClickHouse refused at its parse depth, within the statement-size bound.
const distinctChainHeight = 600

// fourthRowBranches is the OR branch count of the issue's fourth
// measurement, ORed beside fourthRowConditions ANDed conditions.
const fourthRowBranches, fourthRowConditions = 100, 3_000

// logicalChain is a filter of one logical operator's chain of comparisons
// and a short query reference Tempo answers the same on conditionGroupsSeed.
// The tag routes refuse a chain whose OR branches expand past the
// condition-group cap, as reference Tempo does.
type logicalChain struct {
	name, deep, shallow string
	pastGroupCap        bool
}

// logicalChains builds the chains #4729 measured and the tallest the
// default size cap admits: `&&` and `||` chains of one comparison on the
// span name, which no lookahead of the lexer reads past a chunk boundary;
// the `&&` chain of the issue's resource comparison, whose lookaheads lose
// input at chunk boundaries as they do in reference Tempo, so it is
// answered as the conjunction of the comparisons it parses into, each once;
// chains of distinct comparisons that fold into no array; and the issue's
// OR of a hundred branches beside thousands of ANDed conditions.
func logicalChains(t *testing.T) []logicalChain {
	t.Helper()
	distinct := func(op, format string) string {
		parts := make([]string, distinctChainHeight)
		for i := range parts {
			parts[i] = strings.ReplaceAll(format, "N", strconv.Itoa(i))
		}
		return "{ " + strings.Join(parts, " "+op+" ") + " }"
	}
	branches := make([]string, fourthRowBranches)
	branches[0] = `name = "charge"`
	for i := 1; i < len(branches); i++ {
		branches[i] = `name = "c` + strconv.Itoa(i) + `"`
	}
	resource := capChainFilling(`{ resource.service.name = "checkout"`, ` && resource.service.name = "checkout"`, ` }`)
	return []logicalChain{
		{"&& cap chain", capChainFilling(`{ name = "charge"`, ` && name = "charge"`, ` }`), `{ name = "charge" }`, false},
		{"|| cap chain", capChainFilling(`{ name = "charge"`, ` || name = "charge"`, ` }`), `{ name = "charge" }`, false},
		{"&& cap chain of a resource comparison", resource, distinctConjunction(t, resource), false},
		// `name > "aN"` holds for every seeded name `name > "b"` holds for.
		{"&& distinct chain", distinct("&&", `name > "aN"`), `{ name > "b" }`, false},
		// `name < "aN"` holds for every seeded name `name < "a"` holds for.
		{"|| distinct chain", distinct("||", `name < "aN"`), `{ name < "a" }`, true},
		{
			"|| beside && chain",
			"{ (" + strings.Join(branches, " || ") + ")" + strings.Repeat(" && kind = client", fourthRowConditions) + " }",
			`{ name = "charge" && kind = client }`,
			false,
		},
	}
}

// distinctConjunction is the filter of the conjunction of the distinct
// comparisons the `&&` chain q parses into.
func distinctConjunction(t *testing.T, q string) string {
	t.Helper()
	root, err := traceql.Parse(q)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	filter, ok := root.Pipeline.Elements[0].(*traceql.SpansetFilter)
	if !ok {
		t.Fatalf("%T, want a spanset filter", root.Pipeline.Elements[0])
	}
	var operands []string
	var walk func(traceql.FieldExpression)
	walk = func(e traceql.FieldExpression) {
		if b, ok := e.(*traceql.BinaryOperation); ok && b.Op == traceql.OpAnd {
			walk(b.LHS)
			walk(b.RHS)
			return
		}
		if s := e.String(); !slices.Contains(operands, s) {
			operands = append(operands, s)
		}
	}
	walk(filter.Expression)
	return "{ " + strings.Join(operands, " && ") + " }"
}

// TestLogicalChainsAnswerTempo_ChDB pins #4729: a filter of one logical
// operator's chain of comparisons, as tall as the default size cap admits,
// and a chain of a few hundred distinct comparisons, answer on HTTP and gRPC
// search, and narrow both V2 tag routes on both transports, exactly as a
// short query reference Tempo answers the same: their SQL nests no deeper
// however long the chain, where it nested one level per operator and
// ClickHouse refused it at its parse depth.
func TestLogicalChainsAnswerTempo_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, materializedSelectDDL)
	c.Seed(t, conditionGroupsSeed)
	h := tempo.New(c, linklessTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	asJSON := func(t *testing.T, v any, err error) (string, error) {
		t.Helper()
		if err != nil {
			return "", err
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b), nil
	}
	httpGet := func(t *testing.T, path string) (string, error) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body := readBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("status %d: %s", resp.StatusCode, body)
		}
		return body, nil
	}
	surfaces := []struct {
		name   string
		tags   bool
		answer func(t *testing.T, q string) (string, error)
	}{
		{"http search", false, func(t *testing.T, q string) (string, error) {
			return httpGet(t, "/api/search?limit=20&q="+url.QueryEscape(q)+"&"+conditionGroupsWindow)
		}},
		{"grpc search", false, func(t *testing.T, q string) (string, error) {
			ctx := traceql_lower.WithSearchTraceLimit(context.Background(), tempo.DefaultSearchLimit)
			ctx = traceql_lower.WithSearchWindow(ctx, logicalChainStart, logicalChainEnd)
			res, err := h.SearchResult(ctx, q, tempo.DefaultSearchLimit)
			// The spans the run answers, in an order of their own: the run
			// also carries its statement, which differs between queries.
			samples := slices.Clone(res.Samples)
			slices.SortFunc(samples, func(a, b chclient.Sample) int {
				return strings.Compare(a.Labels[spanIDLabel], b.Labels[spanIDLabel])
			})
			return asJSON(t, samples, err)
		}},
		{"http tag values", true, func(t *testing.T, q string) (string, error) {
			return httpGet(t, "/api/v2/search/tag/span.child.index/values?q="+url.QueryEscape(q)+"&"+conditionGroupsWindow)
		}},
		{"grpc tag values", true, func(t *testing.T, q string) (string, error) {
			r, err := h.ResolveTagName("span.child.index")
			if err != nil {
				t.Fatal(err)
			}
			values, _, err := h.FetchTagValues(context.Background(), r, tempo.TagValuesRouteV2, q, logicalChainStart, logicalChainEnd)
			return asJSON(t, values, err)
		}},
		{"http tag names", true, func(t *testing.T, q string) (string, error) {
			return httpGet(t, "/api/v2/search/tags?scope=span&q="+url.QueryEscape(q)+"&"+conditionGroupsWindow)
		}},
		{"grpc tag names", true, func(t *testing.T, q string) (string, error) {
			scopes, err := h.CollectAttributeTagScopes(context.Background(), "span", tempo.TagsRouteV2, q, logicalChainStart, logicalChainEnd)
			return asJSON(t, scopes, err)
		}},
	}
	matched := 0
	for _, chain := range logicalChains(t) {
		if len(chain.deep) > schema.DefaultMaxQueryExpressionSizeBytes {
			t.Fatalf("%s: %d bytes, past the default size cap", chain.name, len(chain.deep))
		}
		for _, s := range surfaces {
			t.Run(chain.name+"/"+s.name, func(t *testing.T) {
				got, err := s.answer(t, chain.deep)
				if s.tags && chain.pastGroupCap {
					// Reference Tempo's frontend refuses the query with the
					// cap's client error.
					if err == nil || !strings.Contains(err.Error(), traceql.TooManyConditionGroupsError().Error()) ||
						(strings.HasPrefix(s.name, "http") && !strings.HasPrefix(err.Error(), "status 400")) {
						t.Errorf("got %.300s, %.300v; want the condition-group cap's client error", got, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("%.600v", err)
				}
				want, err := s.answer(t, chain.shallow)
				if err != nil {
					t.Fatalf("shallow %.300q: %.600v", chain.shallow, err)
				}
				if got != want {
					t.Errorf("got %.600s\nwant %.600s, as %.300q answers", got, want, chain.shallow)
				}
				if strings.Contains(want, "0000000000000002") || strings.Contains(want, `"0"`) || strings.Contains(want, "child.index") {
					matched++
				}
			})
		}
	}
	// The shallow queries must match spans for the comparison to bite.
	if matched == 0 {
		t.Fatal("no shallow query matched a span")
	}
}
