//go:build chdb

package tempo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
)

// distinctChainSeed is two traces in the cap-chain request window. The first
// is a root R over A, B and C, and B over B1; A lasts 2ns and every other
// span 1ms, so `duration > 0` and `duration > 1` match all five spans and
// every `duration > k` from 2 up to past the cap's tallest chain matches all
// but A. The second is a root S over S1, each lasting 1ns, which only
// `duration > 0` matches.
func distinctChainSeed() string {
	row := func(trace, span, parent string, offset time.Duration, duration int) string {
		return fmt.Sprintf("('%s', '%s', '%s', 'op', 'Server', %d, toDateTime64('%s', 9), 'Unset', '', '', '', map(), map('service.name', 'svc'), 'svc')",
			trace, span, parent, duration, capChainStart.Add(offset).Format("2006-01-02 15:04:05.000"))
	}
	const t1, t2, long = "d0000000000000000000000000000001", "d0000000000000000000000000000002", 1_000_000
	return "INSERT INTO otel_traces VALUES " + strings.Join([]string{
		row(t1, distinctChainR, "", 30*time.Second, long),
		row(t1, distinctChainA, distinctChainR, 31*time.Second, 2),
		row(t1, distinctChainB, distinctChainR, 32*time.Second, long),
		row(t1, distinctChainB1, distinctChainB, 33*time.Second, long),
		row(t1, distinctChainC, distinctChainR, 34*time.Second, long),
		row(t2, distinctChainS, "", 40*time.Second, 1),
		row(t2, distinctChainS1, distinctChainS, 41*time.Second, 1),
	}, ", ")
}

// The SpanIds of distinctChainSeed.
const (
	distinctChainR  = "6000000000000011"
	distinctChainA  = "6000000000000012"
	distinctChainB  = "6000000000000013"
	distinctChainB1 = "6000000000000014"
	distinctChainC  = "6000000000000015"
	distinctChainS  = "6000000000000021"
	distinctChainS1 = "6000000000000022"
)

// distinctChainHeight is the height of the chains
// TestDistinctCapChainsAnswerTempo_ChDB answers for every operator: past the
// tallest chain of distinct filters whose statement ClickHouse parses on
// origin/main, 171 operands, where the disjunction of the operands' filters
// nests past max_parser_depth.
const distinctChainHeight = 200

// distinctChain is the chain of op whose operands are the distinct filters
// `{ duration > 0 }`, `{ duration > 1 }`, and so on: operands of them, or,
// for 0, as many as the default size cap admits.
func distinctChain(op string, operands int) (query string, height int) {
	var b strings.Builder
	b.WriteString("{ duration > 0 }")
	for i := 1; operands == 0 || i < operands; i++ {
		next := " " + op + " { duration > " + strconv.Itoa(i) + " }"
		if b.Len()+len(next) > schema.DefaultMaxQueryExpressionSizeBytes {
			return b.String(), i
		}
		b.WriteString(next)
	}
	return b.String(), operands
}

// distinctChainAnswer is, for a tall chain of distinct filters over
// distinctChainSeed, a short query reference Tempo answers the same, and the
// spans both answer.
type distinctChainAnswer struct {
	shallow string
	spans   []string
}

// distinctChainAnswers derives, from reference Tempo's spanset operations
// (pkg/traceql's SpansetOperation.evaluate over vparquet4's DescendantOf and
// SiblingOf), each chain's answer on distinctChainSeed. A chain is left-deep:
// its k-th operation reads the spans the operations before it keep and the
// spans `duration > k` matches. In the first trace those are all five spans
// for k up to 1 and all but A from 2 on; in the second, S and S1 for k = 0
// and none after.
//
//   - `>>` keeps the right side's spans with an ancestor among the left
//     side's: A, B, B1, C after one operation, B1 after two, none after
//     three. So does `{ duration > 0 } >> … >> { duration > 3 }`.
//   - `~` keeps the right side's spans with a sibling among the left side's
//     (a span is not its own sibling): A, B, C after one, then B and C, each
//     the other's sibling, from then on.
//   - `!>>` keeps the right side's spans with no ancestor among the left
//     side's: R alone, from the first operation on.
//   - `&>>` keeps the left side's spans with a descendant among the right
//     side's and the right side's spans with an ancestor among the left
//     side's: all five after one operation, then R, B, B1 and C from then on.
//   - `||` keeps both sides' spans.
//
// A chain of `&&` alone renders as one scan, not through the fold, until it
// outgrows the statement bound (fusableIntersect).
func distinctChainAnswers() map[string]distinctChainAnswer {
	first := []string{distinctChainR, distinctChainA, distinctChainB, distinctChainB1, distinctChainC}
	return map[string]distinctChainAnswer{
		">>":  {"{ duration > 0 } >> { duration > 1 } >> { duration > 2 } >> { duration > 3 }", nil},
		"~":   {"{ duration > 0 } ~ { duration > 1 } ~ { duration > 2 }", []string{distinctChainB, distinctChainC}},
		"!>>": {"{ duration > 0 } !>> { duration > 1 }", []string{distinctChainR}},
		"&>>": {"{ duration > 0 } &>> { duration > 1 } &>> { duration > 2 }", []string{distinctChainR, distinctChainB, distinctChainB1, distinctChainC}},
		"||":  {"{ duration > 0 }", append(slices.Clone(first), distinctChainS, distinctChainS1)},
	}
}

// TestDistinctCapChainsAnswerTempo_ChDB pins #4721: the tallest `~` chain of
// distinct spanset filters the default size cap admits, and a chain of each
// other spanset operator over distinctChainHeight of them, answer, on HTTP
// and gRPC search, the spans reference Tempo answers, and exactly what a
// short query reference Tempo answers the same answers. A `>>` chain answers
// no span once it is taller than the seed's trees are deep, as Tempo's
// does; the others answer spans at every height.
func TestDistinctCapChainsAnswerTempo_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, regroupDDL)
	c.Seed(t, distinctChainSeed())
	h := tempo.New(c, linklessTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// Each surface answers a query with its response, as text to compare
	// with the short query's, and the spans it answers, sorted.
	surfaces := []struct {
		name   string
		answer func(t *testing.T, q string) (string, []string)
	}{
		{"http search", func(t *testing.T, q string) (string, []string) {
			vals := url.Values{}
			vals.Set("q", q)
			vals.Set("start", strconv.FormatInt(capChainStart.Unix(), 10))
			vals.Set("end", strconv.FormatInt(capChainEnd.Unix(), 10))
			vals.Set("limit", "20")
			vals.Set("spss", "20")
			resp, err := http.Get(srv.URL + "/api/search?" + vals.Encode())
			if err != nil {
				t.Fatalf("GET /api/search: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /api/search: %d %.300s", resp.StatusCode, body)
			}
			var sr tempo.SearchResponse
			if err := json.Unmarshal(body, &sr); err != nil {
				t.Fatalf("decode: %v", err)
			}
			var spans []string
			for _, tr := range sr.Traces {
				for _, ss := range tr.SpanSets {
					for _, sp := range ss.Spans {
						spans = append(spans, sp.SpanID)
					}
				}
			}
			slices.Sort(spans)
			return string(body), spans
		}},
		{"grpc search", func(t *testing.T, q string) (string, []string) {
			ctx := traceql_lower.WithSearchTraceLimit(context.Background(), tempo.DefaultSearchLimit)
			ctx = traceql_lower.WithSearchWindow(ctx, capChainStart, capChainEnd)
			res, err := h.SearchResult(ctx, q, tempo.DefaultSearchLimit)
			if err != nil {
				t.Fatalf("%.300v", err)
			}
			// The spans the run answers, in an order of their own: the run
			// also carries its statement, which differs between the two
			// queries.
			samples := slices.Clone(res.Samples)
			slices.SortFunc(samples, func(a, b chclient.Sample) int {
				return strings.Compare(a.Labels[spanIDLabel], b.Labels[spanIDLabel])
			})
			var spans []string
			for _, s := range samples {
				spans = append(spans, s.Labels[spanIDLabel])
			}
			b, err := json.Marshal(samples)
			if err != nil {
				t.Fatal(err)
			}
			return string(b), spans
		}},
	}
	// A `~` chain, which answers spans at every height, fills the cap;
	// chDB analyses a statement over thousands of distinct filters for
	// about a minute, so the other operators run at distinctChainHeight.
	heights := map[string]int{"~": 0}
	for _, s := range surfaces {
		for op, want := range distinctChainAnswers() {
			t.Run(s.name+"/"+op, func(t *testing.T) {
				height, ok := heights[op]
				if !ok {
					height = distinctChainHeight
				}
				deep, operands := distinctChain(op, height)
				shallowAnswer, _ := s.answer(t, want.shallow)
				answer, spans := s.answer(t, deep)
				if !slices.Equal(spans, want.spans) {
					t.Errorf("a chain of %d distinct filters answered spans %v; want %v", operands, spans, want.spans)
				}
				if answer != shallowAnswer {
					t.Errorf("a chain of %d distinct filters answered %.600s\nwant %.600s, as %q answers", operands, answer, shallowAnswer, want.shallow)
				}
			})
		}
	}
}
