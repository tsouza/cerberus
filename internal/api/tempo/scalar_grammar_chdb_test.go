//go:build chdb

package tempo_test

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

// TestParenthesisedScalarFilterAnswers_ChDB pins the answers of a scalar
// filter whose operand is parenthesised (#4178), over materializedSelectSeed:
// one trace of three spans. Reference Tempo reads a parenthesised scalar
// expression as the bare operand, and hands a scalar filter that opens a
// query or a parenthesised pipeline every span of every trace, as `{ }`
// would. So `(count()) > 1` answers what `{ } | count() > 1` answers: the
// trace's one spanset, its three spans and the aggregate's value; a spanset
// operation returns its spansets with no attribute; and a metrics function
// after such a filter observes every span of each spanset the filter passes.
func TestParenthesisedScalarFilterAnswers_ChDB(t *testing.T) {
	searches := []struct{ query, want string }{
		{`(count()) > 1`, "001: [count()=i:3] 001{} 002{} 003{} m=3"},
		{`((count())) > 2`, "001: [count()=i:3] 001{} 002{} 003{} m=3"},
		{`((count()) > 2)`, "001: [count()=i:3] 001{} 002{} 003{} m=3"},
		{`(count()) > 3`, ""},
		{`(min(duration)) > (0)`, "001: [min(duration)=s:1µs] 001{} 002{} 003{} m=3"},
		{`({ } | count() > 2) && ((count()) > 2)`, "001: [] 001{} 002{} 003{} m=3"},
		{`{ kind = client } | (count()) = 2`, "001: [count()=i:2] 002{kind=s:client} 003{kind=s:client} m=2"},
	}
	const metricsWindow = "&start=1777633200&end=1777636800&step=3600s"
	metrics := []struct{ query, same string }{
		{`(count()) > 1 | rate()`, `{ } | rate()`},
		{`((count())) > 2 | count_over_time()`, `{ } | count_over_time()`},
		{`(count()) > 3 | rate()`, `{ } | count() > 3 | rate()`},
	}
	for _, materialized := range []bool{false, true} {
		srv := newMaterializedSelectServer(t, materialized)
		for _, tc := range searches {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got := renderSearch(t, srv, tc.query); got != tc.want {
					t.Errorf("got\n%s\nwant\n%s", got, tc.want)
				}
			})
		}
		get := func(t *testing.T, query string) string {
			t.Helper()
			resp, err := http.Get(srv.URL + "/api/metrics/query_range?q=" + url.QueryEscape(query) + metricsWindow)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", query, resp.StatusCode, body)
			}
			return body
		}
		for _, tc := range metrics {
			t.Run(fmt.Sprintf("materialized=%t/%s", materialized, tc.query), func(t *testing.T) {
				if got, want := get(t, tc.query), get(t, tc.same); got != want {
					t.Errorf("%s answers\n%s\n%s answers\n%s", tc.query, got, tc.same, want)
				}
			})
		}
	}
}
