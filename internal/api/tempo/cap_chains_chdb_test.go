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

// capChainStart and capChainEnd bound the request window of the cap-chain
// queries; capChainStep is the metrics step.
var (
	capChainStart = time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	capChainEnd   = capChainStart.Add(3 * time.Minute)
)

const capChainStep = time.Minute

// spanIDLabel is the label a search sample carries its SpanId under.
const spanIDLabel = "__cerberus_spanID"

// capChainArithmeticUnit and the arithmetic cap chain's head and tail:
// `{ .a + 1 + … = 1 }`, as many `+ 1` as the default size cap admits.
const (
	capChainArithmeticHead = "{ .a"
	capChainArithmeticUnit = " + 1"
	capChainArithmeticTail = " = 1 }"
)

// capFillingTerms is how many repeats of unit fit the default size cap
// between head and tail.
func capFillingTerms(head, unit, tail string) int {
	return (schema.DefaultMaxQueryExpressionSizeBytes - len(head) - len(tail)) / len(unit)
}

// capChainFilling is head, as many repeats of unit as the default size cap
// admits, then tail.
func capChainFilling(head, unit, tail string) string {
	return head + strings.Repeat(unit, capFillingTerms(head, unit, tail)) + tail
}

// capChainSeed is three traces in the request window: a rooted one, a root
// over two children over a grandchild; one whose spans hang off a parent
// that is not stored; and a lone root whose `a` is a float, 2.5, which the
// integer arithmetic chains compute in float64. Each other span's `a` is an
// integer, which makes one span of the rooted trace match the arithmetic cap
// chain on search and another on metrics.
func capChainSeed() string {
	searchMatch := 1 - capFillingTerms(capChainArithmeticHead, capChainArithmeticUnit, capChainArithmeticTail)
	metricsMatch := 1 - capFillingTerms(capChainArithmeticHead, capChainArithmeticUnit, capChainArithmeticTail+" | rate()")
	row := func(trace, span, parent string, offset time.Duration, a string) string {
		return fmt.Sprintf("('%s', '%s', '%s', 'op', 'Server', 1000000, toDateTime64('%s', 9), 'Unset', '', '', '', map('a', '%s'), map('service.name', 'svc'), 'svc')",
			trace, span, parent, capChainStart.Add(offset).Format("2006-01-02 15:04:05.000"), a)
	}
	return "INSERT INTO otel_traces VALUES " + strings.Join([]string{
		row("e0000000000000000000000000000001", "5000000000000011", "", 30*time.Second, "0"),
		row("e0000000000000000000000000000001", "5000000000000012", "5000000000000011", 31*time.Second, strconv.Itoa(searchMatch)),
		row("e0000000000000000000000000000001", "5000000000000013", "5000000000000011", 32*time.Second, strconv.Itoa(metricsMatch)),
		row("e0000000000000000000000000000001", "5000000000000014", "5000000000000012", 33*time.Second, "2"),
		row("e0000000000000000000000000000002", "5000000000000021", "5000000000000099", 40*time.Second, "3"),
		row("e0000000000000000000000000000002", "5000000000000022", "5000000000000021", 41*time.Second, "4"),
		row("e0000000000000000000000000000003", "5000000000000031", "", 50*time.Second, "2.5"),
	}, ", ")
}

// capChainsWithShallow are the tallest chains the default size cap admits,
// built for a query tail, each with a short query reference Tempo answers
// the same on the seed: a chain of one structural operator over `{ }`
// settles into its first operation's spans (`&>>`, `!>>`, `~`, `||`, `&&`),
// or into none, as the seed's trees are less than five levels deep (`>>`,
// `<<`, `>`, `<`); and `.a` plus n ones is 1 where `.a` is 1-n.
func capChainsWithShallow(tail string) map[string][2]string {
	out := map[string][2]string{}
	for op, shallow := range map[string]string{
		">>": "{ } >> { } >> { } >> { } >> { }", "<<": "{ } << { } << { } << { } << { }",
		">": "{ } > { } > { } > { } > { }", "<": "{ } < { } < { } < { } < { }",
		"~": "{ } ~ { }", "!>>": "{ } !>> { }", "&>>": "{ } &>> { }", "||": "{ }", "&&": "{ }",
	} {
		out[op+" chain"] = [2]string{capChainFilling("{ }", op+"{ }", tail), shallow + tail}
	}
	terms := capFillingTerms(capChainArithmeticHead, capChainArithmeticUnit, capChainArithmeticTail+tail)
	out["arithmetic chain"] = [2]string{
		capChainFilling(capChainArithmeticHead, capChainArithmeticUnit, capChainArithmeticTail+tail),
		"{ .a = " + strconv.Itoa(1-terms) + " }" + tail,
	}
	// The integer chains of #4716, each a repeated integer operation over
	// `.a`, answered as one operation of it: `.a / 1 / 1 …` is `.a / 1`;
	// `.a % 7 % 7 …` is `.a % 7`; and `.a ^ 1 ^ 1 …`, which `^` groups to
	// the right, is `.a ^ 1`, 1 for an integer `a` (int(math.Pow(1, a))) and
	// 2.5 for the float.
	for name, chain := range map[string][2]string{
		"integer division chain": {" / 1", "{ .a / 1 > 0 }"},
		"integer modulo chain":   {" % 7", "{ .a % 7 > 0 }"},
		"integer power chain":    {" ^ 1", "{ .a ^ 1 > 0 }"},
	} {
		out[name] = [2]string{capChainFilling(capChainArithmeticHead, chain[0], capChainIntegerTail+tail), chain[1] + tail}
	}
	return out
}

// capChainIntegerTail closes the integer arithmetic cap chains.
const capChainIntegerTail = " > 0 }"

// TestCapChainsAnswerTempo_ChDB pins #4684, #4689 and #4716: the tallest
// chains of each spanset operator, the tallest arithmetic chain and the
// tallest integer `/`, `%` and `^` chains the default size cap admits
// answer, on HTTP and gRPC search and metrics, exactly what
// a short query reference Tempo answers the same on the seed answers.
func TestCapChainsAnswerTempo_ChDB(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, regroupDDL)
	c.Seed(t, capChainSeed())
	h := tempo.New(c, linklessTraces(), "v-test", nil)
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	httpGet := func(t *testing.T, path string, vals url.Values) string {
		t.Helper()
		resp, err := http.Get(srv.URL + path + "?" + vals.Encode())
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d %.300s", path, resp.StatusCode, body)
		}
		return string(body)
	}
	asJSON := func(t *testing.T, v any, err error) string {
		t.Helper()
		if err != nil {
			t.Fatalf("%.300v", err)
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	window := func(q string) url.Values {
		vals := url.Values{}
		vals.Set("q", q)
		vals.Set("start", strconv.FormatInt(capChainStart.Unix(), 10))
		vals.Set("end", strconv.FormatInt(capChainEnd.Unix(), 10))
		return vals
	}
	surfaces := []struct {
		name, tail string
		answer     func(t *testing.T, q string) string
	}{
		{"http search", "", func(t *testing.T, q string) string {
			vals := window(q)
			vals.Set("limit", "20")
			return httpGet(t, "/api/search", vals)
		}},
		{"grpc search", "", func(t *testing.T, q string) string {
			ctx := traceql_lower.WithSearchTraceLimit(context.Background(), tempo.DefaultSearchLimit)
			ctx = traceql_lower.WithSearchWindow(ctx, capChainStart, capChainEnd)
			res, err := h.SearchResult(ctx, q, tempo.DefaultSearchLimit)
			// The spans the run answers, in an order of their own: the
			// run also carries its statement, which differs between the
			// two queries.
			samples := slices.Clone(res.Samples)
			slices.SortFunc(samples, func(a, b chclient.Sample) int {
				return strings.Compare(a.Labels[spanIDLabel], b.Labels[spanIDLabel])
			})
			return asJSON(t, samples, err)
		}},
		{"http metrics", " | rate()", func(t *testing.T, q string) string {
			vals := window(q)
			vals.Set("step", capChainStep.String())
			return httpGet(t, "/api/metrics/query_range", vals)
		}},
		{"grpc metrics", " | rate()", func(t *testing.T, q string) string {
			res, err := h.ExecMetricsRange(context.Background(), q, capChainStart, capChainEnd, capChainStep)
			return asJSON(t, res, err)
		}},
	}
	matched := 0
	for _, s := range surfaces {
		for name, qs := range capChainsWithShallow(s.tail) {
			t.Run(s.name+"/"+name, func(t *testing.T) {
				deep, shallow := qs[0], qs[1]
				if len(deep) > schema.DefaultMaxQueryExpressionSizeBytes {
					t.Fatalf("%d bytes, past the default size cap", len(deep))
				}
				want := s.answer(t, shallow)
				if got := s.answer(t, deep); got != want {
					t.Errorf("got %.600s\nwant %.600s, as %q answers", got, want, shallow)
				}
				if strings.Contains(want, "5000000000000") {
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
