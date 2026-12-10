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

// searchSurface answers a search on one transport: its response, as text
// to compare with another query's, and the SpanIds it answers, sorted.
type searchSurface struct {
	name   string
	answer func(t *testing.T, q string) (string, []string)
}

// searchSurfaces are /api/search over HTTP and the gRPC search head of h,
// served by srv, over the window start..end.
func searchSurfaces(h *tempo.Handler, srv *httptest.Server, start, end time.Time) []searchSurface {
	return []searchSurface{
		{"http search", func(t *testing.T, q string) (string, []string) {
			t.Helper()
			vals := url.Values{}
			vals.Set("q", q)
			vals.Set("start", strconv.FormatInt(start.Unix(), 10))
			vals.Set("end", strconv.FormatInt(end.Unix(), 10))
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
				t.Fatalf("GET /api/search of %d bytes: %d %.300s", len(q), resp.StatusCode, body)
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
			t.Helper()
			ctx := traceql_lower.WithSearchTraceLimit(context.Background(), tempo.DefaultSearchLimit)
			ctx = traceql_lower.WithSearchWindow(ctx, start, end)
			res, err := h.SearchResult(ctx, q, tempo.DefaultSearchLimit)
			if err != nil {
				t.Fatalf("search of %d bytes: %.300v", len(q), err)
			}
			// The spans the run answers, in an order of their own: the run
			// also carries its statement, which differs between queries.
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
}

// distinctComparisonFilter is the filter of the comparisons format writes
// for 0, 1, 2, … (each N its number) joined by op, as many as the default
// size cap admits, and how many it holds.
func distinctComparisonFilter(op, format string) (string, int) {
	var b strings.Builder
	b.WriteString("{ " + strings.ReplaceAll(format, "N", "0"))
	n := 1
	for ; ; n++ {
		next := " " + op + " " + strings.ReplaceAll(format, "N", strconv.Itoa(n))
		if b.Len()+len(next)+len(" }") > schema.DefaultMaxQueryExpressionSizeBytes {
			break
		}
		b.WriteString(next)
	}
	return b.String() + " }", n
}

// The SpanIds of conditionGroupsSeed.
const (
	checkoutRoot = "0000000000000001"
	chargeSpan   = "0000000000000002"
	renderSpan   = "0000000000000003"
	paymentsRoot = "0000000000000004"
	settleSpan   = "0000000000000005"
)

// TestDistinctComparisonFiltersAnswerTempo_ChDB pins #4753 and #4729's
// distinct comparisons: a filter of distinct comparisons filling the
// default size cap, joined by `&&` and by `||`, answers on HTTP and gRPC
// search the spans reference Tempo answers, and exactly what a short query
// reference Tempo answers the same answers, where its search statement
// outgrew max_query_size from about 3,500 comparisons.
//
// Reference Tempo compares strings by their bytes (Static.compare): on
// conditionGroupsSeed `name > "aN"` holds, for every N, of `charge`,
// `render` and `settle`, whose first byte follows `a`, and of no root,
// whose `G` precedes it, as `name > "b"` does; `name < "aN"` holds of the
// two roots alone, as `name < "a"` does. Its regexes match the whole name
// (pkg/regexp): no name is `aN`, so `name !~ "aN"` holds of every span, as
// `name !~ "a"` does, and no name ends in `e` and a digit, so
// `name =~ ".*eN|ch.*"` holds of `charge` alone, as `name =~ "ch.*"` does. A
// span's name is returned where it satisfies one of the query's name
// conditions, which every span answered does.
func TestDistinctComparisonFiltersAnswerTempo_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, materializedSelectDDL)
	c.Seed(t, conditionGroupsSeed)
	h := tempo.New(c, linklessTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	filters := []struct {
		op, format, shallow string
		spans               []string
	}{
		{"&&", `name > "aN"`, `{ name > "b" }`, []string{chargeSpan, renderSpan, settleSpan}},
		{"||", `name < "aN"`, `{ name < "a" }`, []string{checkoutRoot, paymentsRoot}},
		{"&&", `name !~ "aN"`, `{ name !~ "a" }`, []string{checkoutRoot, chargeSpan, renderSpan, paymentsRoot, settleSpan}},
		{"||", `name =~ ".*eN|ch.*"`, `{ name =~ "ch.*" }`, []string{chargeSpan}},
	}
	for _, s := range searchSurfaces(h, srv, logicalChainStart, logicalChainEnd) {
		for _, f := range filters {
			t.Run(s.name+"/"+f.format, func(t *testing.T) {
				q, comparisons := distinctComparisonFilter(f.op, f.format)
				answer, spans := s.answer(t, q)
				if !slices.Equal(spans, f.spans) {
					t.Errorf("a filter of %d distinct comparisons answered spans %v; want %v", comparisons, spans, f.spans)
				}
				if want, _ := s.answer(t, f.shallow); answer != want {
					t.Errorf("a filter of %d distinct comparisons answered %.600s\nwant %.600s, as %q answers", comparisons, answer, want, f.shallow)
				}
			})
		}
	}
}

// distinctFilterSeed is two traces in the cap-chain request window: R over
// A, B and C, and B over B1; and S over S1. Each filter class's field holds
// distinctFilterFirst on R and distinctFilterLast on B1, and no span holds
// any filler literal (distinctFilterFiller and above):
//
//   - the span name;
//   - the unscoped attribute u: R's resource carries it, and B1 itself;
//   - the resource attribute r;
//   - the event attribute e, on one of R's events and one of B1's.
//
// Their nested-set positions are R 1, A 2, B 4, B1 5 and C 8, then S 1 and
// S1 2, the spans of one parent taken in start order.
func distinctFilterSeed() string {
	type span struct {
		trace, id, parent, name string
		offset                  time.Duration
		spanAttrs, resource     string
		events                  string
	}
	const t1, t2 = "e0000000000000000000000000000001", "e0000000000000000000000000000002"
	first, last := strconv.Itoa(distinctFilterFirst), strconv.Itoa(distinctFilterLast)
	spans := []span{
		{t1, distinctFilterR, "", first, 30 * time.Second, "map()", "map('u', '" + first + "', 'r', '" + first + "')", "[map('e', 'x'), map('e', '" + first + "')]"},
		{t1, distinctFilterA, distinctFilterR, "a", 31 * time.Second, "map()", "map()", "[]"},
		{t1, distinctFilterB, distinctFilterR, "b", 32 * time.Second, "map('u', 'b')", "map()", "[map('e', 'b')]"},
		{t1, distinctFilterB1, distinctFilterB, last, 33 * time.Second, "map('u', '" + last + "')", "map('r', '" + last + "')", "[map('e', '" + last + "'), map('e', 'y')]"},
		{t1, distinctFilterC, distinctFilterR, "c", 34 * time.Second, "map()", "map()", "[]"},
		{t2, distinctFilterS, "", "s", 40 * time.Second, "map()", "map()", "[]"},
		{t2, distinctFilterS1, distinctFilterS, "s1", 41 * time.Second, "map()", "map()", "[]"},
	}
	rows := make([]string, len(spans))
	for i, s := range spans {
		rows[i] = fmt.Sprintf("(toDateTime64('%s', 9), '%s', '%s', '%s', '%s', 'Server', 'svc', %s, %s, 1000000, 'Unset', '', '', '', "+
			"arrayMap(x -> toDateTime64('%s', 9), range(length(%s))), arrayMap(x -> 'event', range(length(%s))), CAST(%s, 'Array(Map(LowCardinality(String), String))'), [], [], [], [])",
			capChainStart.Add(s.offset).Format("2006-01-02 15:04:05.000"), s.trace, s.id, s.parent, s.name, s.resource, s.spanAttrs,
			capChainStart.Add(s.offset).Format("2006-01-02 15:04:05.000"), s.events, s.events, s.events)
	}
	return "INSERT INTO otel_traces VALUES " + strings.Join(rows, ", ")
}

// The SpanIds of distinctFilterSeed.
const (
	distinctFilterR  = "7000000000000011"
	distinctFilterA  = "7000000000000012"
	distinctFilterB  = "7000000000000013"
	distinctFilterB1 = "7000000000000014"
	distinctFilterC  = "7000000000000015"
	distinctFilterS  = "7000000000000021"
	distinctFilterS1 = "7000000000000022"
)

// The literals distinctFilterSeed's fields hold, and the least of the
// filler literals no field holds.
const (
	distinctFilterFirst  = 7
	distinctFilterLast   = 8
	distinctFilterFiller = 1_000_000
)

// distinctFilterClass is a class of spanset filters #4759 measured: format
// writes its filter of a literal (each N the literal), and first and last
// are the literals of the first and last operands of its chain
// (distinctFilterChain), which match distinctFilterSeed's spans.
type distinctFilterClass struct {
	format      string
	first, last int
}

// filter is c's filter of the literal k.
func (c distinctFilterClass) filter(k int) string {
	return strings.ReplaceAll(c.format, "N", strconv.Itoa(k))
}

// distinctFilterChain is the tallest chain of c's distinct filters the
// default size cap admits, as many operands as it holds, and a short query
// reference Tempo answers the same: a union of c.first's filter and filler
// filters, which no span holds, under a descendant relation to c.last's
// filter. Reference Tempo (pkg/traceql's SpansetOperation.evaluate over
// vparquet4's DescendantOf) keeps the spans of c.last's filter with an
// ancestor among the union's, which are c.first's, as `{first} >> {last}`
// keeps.
func distinctFilterChain(c distinctFilterClass) (deep string, operands int, shallow string) {
	tail := ") >> " + c.filter(c.last)
	var b strings.Builder
	b.WriteString("(" + c.filter(c.first))
	operands = 2
	for k := distinctFilterFiller; ; k++ {
		next := " || " + c.filter(k)
		if b.Len()+len(next)+len(tail) > schema.DefaultMaxQueryExpressionSizeBytes {
			break
		}
		b.WriteString(next)
		operands++
	}
	return b.String() + tail, operands, c.filter(c.first) + " >> " + c.filter(c.last)
}

// distinctFilterLastSpans are the spans of c.last's filter with an
// ancestor among c.first's on distinctFilterSeed: B1, under R, and for the
// nested-set class, whose first filter holds of every span, B1 and C.
func distinctFilterLastSpans(c distinctFilterClass) []string {
	if c.first == 0 {
		return []string{distinctFilterB1, distinctFilterC}
	}
	return []string{distinctFilterB1}
}

// testDistinctFilterChain pins #4759 and #4721 for the filter class c: the
// tallest chain of its distinct filters the default size cap admits
// (distinctFilterChain) answers, on HTTP and gRPC search, the spans
// reference Tempo answers, and exactly what a short query reference Tempo
// answers the same answers, where its statement rendered past the
// emitted-statement bound. Each class is a test of its own, which the chDB
// lane's fan-out spreads over its processes: chDB folds a chain of
// thousands of distinct filters for tens of seconds.
func testDistinctFilterChain(t *testing.T, c distinctFilterClass) {
	ch := chclienttest.NewChDB(t)
	ch.Seed(t, eventLinkDDL)
	ch.Seed(t, distinctFilterSeed())
	h := tempo.New(ch, schema.DefaultOTelTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	deep, operands, shallow := distinctFilterChain(c)
	for _, s := range searchSurfaces(h, srv, capChainStart, capChainEnd) {
		t.Run(s.name, func(t *testing.T) {
			answer, spans := s.answer(t, deep)
			if want := distinctFilterLastSpans(c); !slices.Equal(spans, want) {
				t.Errorf("a chain of %d distinct filters answered spans %v; want %v", operands, spans, want)
			}
			if want, _ := s.answer(t, shallow); answer != want {
				t.Errorf("a chain of %d distinct filters answered %.600s\nwant %.600s, as %q answers", operands, answer, want, shallow)
			}
		})
	}
}

func TestDistinctUnscopedFilterChainAnswersTempo_ChDB(t *testing.T) {
	testDistinctFilterChain(t, distinctFilterClass{"{ .u = N }", distinctFilterFirst, distinctFilterLast})
}

func TestDistinctResourceFilterChainAnswersTempo_ChDB(t *testing.T) {
	testDistinctFilterChain(t, distinctFilterClass{"{ resource.r = N }", distinctFilterFirst, distinctFilterLast})
}

func TestDistinctNameFilterChainAnswersTempo_ChDB(t *testing.T) {
	testDistinctFilterChain(t, distinctFilterClass{`{ name = "N" }`, distinctFilterFirst, distinctFilterLast})
}

// A nested-set filter compares with `>`: `nestedSetLeft > 0` holds of every
// span, and `nestedSetLeft > 4` of B1 and C.
func TestDistinctNestedSetFilterChainAnswersTempo_ChDB(t *testing.T) {
	testDistinctFilterChain(t, distinctFilterClass{"{ nestedSetLeft > N }", 0, 4})
}

func TestDistinctEventFilterChainAnswersTempo_ChDB(t *testing.T) {
	testDistinctFilterChain(t, distinctFilterClass{"{ event.e = N }", distinctFilterFirst, distinctFilterLast})
}

// nestedSetPathSpans is the length of nestedSetPathSeed's path, and
// nestedSetPathSkipped the position of its span the chain's filters rule
// out.
const (
	nestedSetPathSpans   = 14
	nestedSetPathSkipped = 5
)

// nestedSetPathSeed is one trace in the cap-chain request window: a path of
// nestedSetPathSpans spans q0 → q1 → …, span qi carrying `n` = i.
func nestedSetPathSeed() string {
	rows := make([]string, nestedSetPathSpans)
	for i := range rows {
		parent := ""
		if i > 0 {
			parent = fmt.Sprintf("8%015d", i-1)
		}
		rows[i] = fmt.Sprintf("(toDateTime64('%s', 9), 'e0000000000000000000000000000003', '8%015d', '%s', 'op', 'Server', 'svc', map(), map('n', '%d'), 1000000, 'Unset', '', '', '', [], [], [], [], [], [], [])",
			capChainStart.Add(time.Duration(30+i)*time.Second).Format("2006-01-02 15:04:05.000"), i, parent, i)
	}
	return "INSERT INTO otel_traces VALUES " + strings.Join(rows, ", ")
}

// TestNestedSetChainWalksWholeTrees_ChDB pins that a chain of nested-set
// filters folded over one numbering reads every span of the trees it walks,
// those its filters rule out beneath their numbering included: in
// `({ span.n != 5 } | { nestedSetLeft = 1 }) >> ({ span.n != 5 } |
// { nestedSetLeft > 0 })` and eight more `>>` of the second operand, each
// relation keeps the spans of the right side with an ancestor among the
// left side's, through q5 or not, as reference Tempo's DescendantOf reads
// the nested-set positions of the whole trace. The root q0 starts it, each
// relation drops the shallowest span left, and nine leave q10 to q13, on
// HTTP and gRPC search.
func TestNestedSetChainWalksWholeTrees_ChDB(t *testing.T) {
	ch := chclienttest.NewChDB(t)
	ch.Seed(t, eventLinkDDL)
	ch.Seed(t, nestedSetPathSeed())
	h := tempo.New(ch, schema.DefaultOTelTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	const relations = 9
	skip := "{ span.n != " + strconv.Itoa(nestedSetPathSkipped) + " }"
	q := "(" + skip + " | { nestedSetLeft = 1 })" + strings.Repeat(" >> ("+skip+" | { nestedSetLeft > 0 })", relations)
	var want []string
	for i := relations + 1; i < nestedSetPathSpans; i++ {
		want = append(want, fmt.Sprintf("8%015d", i))
	}
	for _, s := range searchSurfaces(h, srv, capChainStart, capChainEnd) {
		t.Run(s.name, func(t *testing.T) {
			if _, spans := s.answer(t, q); !slices.Equal(spans, want) {
				t.Errorf("answered spans %v; want %v", spans, want)
			}
		})
	}
}
