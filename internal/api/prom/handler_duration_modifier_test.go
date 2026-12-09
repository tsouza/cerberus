package prom_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/api/prom"
)

// TestQuery_DurationExpressionAndRangeModifierStatuses pins the status and
// errorType cerberus answers for the query forms Prometheus v3.16.0's
// grammar parses unconditionally: duration expressions, and the `anchored`
// and `smoothed` range-selector modifiers.
//
//   - A duration expression Prometheus's engine refuses while it builds the
//     query (a range or step that is not positive, `step()` in an instant
//     query) is 400 errorType=bad_data, as the reference's
//     queryConstructionError answers it.
//   - A duration expression that evaluates is answered.
//   - A query whose answer `anchored` or `smoothed` changes is 422
//     errorType=execution, the status the reference gives a query it cannot
//     evaluate; over a function outside the modifier's safe set the message
//     is the reference's own.
//   - `anchored` on an instant selector, which the reference ignores, is
//     answered.
//
// Each message ends with the reference's own text, after cerberus's stage
// prefix.
func TestQuery_DurationExpressionAndRangeModifierStatuses(t *testing.T) {
	t.Parallel()

	type want struct {
		status    int
		errorType string
		message   string
	}
	cases := []struct {
		path  string
		query string
		want  want
	}{
		{"/api/v1/query", `rate(m[2m-2m])`, want{http.StatusBadRequest, "bad_data", "7:12: duration must be greater than 0"}},
		{"/api/v1/query", `max_over_time(m[5m:step()])`, want{http.StatusBadRequest, "bad_data", "19:25: duration must be greater than 0"}},
		{"/api/v1/query", `m offset (1m / (1m - 1m))`, want{http.StatusBadRequest, "bad_data", "10:23: division by zero"}},
		{"/api/v1/query_range", `max_over_time(m[5m:step()])`, want{status: http.StatusOK}},
		{"/api/v1/query", `rate(m[1m+1m])`, want{status: http.StatusOK}},
		{"/api/v1/query", `m offset (1m*2)`, want{status: http.StatusOK}},
		{"/api/v1/query", `m anchored`, want{status: http.StatusOK}},
		{"/api/v1/query", `rate(m[5m] anchored)`, want{http.StatusUnprocessableEntity, "execution", ""}},
		{"/api/v1/query", `increase(m[5m] smoothed)`, want{http.StatusUnprocessableEntity, "execution", ""}},
		{"/api/v1/query", `m smoothed`, want{http.StatusUnprocessableEntity, "execution", ""}},
		{"/api/v1/query", `m[5m] anchored`, want{http.StatusUnprocessableEntity, "execution", ""}},
		{"/api/v1/query", `max_over_time(m[5m] anchored)`, want{
			http.StatusUnprocessableEntity, "execution",
			"anchored modifier can only be used with: changes, delta, increase, rate, resets - not with max_over_time",
		}},
		{"/api/v1/query", `changes(m[5m] smoothed)`, want{
			http.StatusUnprocessableEntity, "execution",
			"smoothed modifier can only be used with: delta, increase, rate - not with changes",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.path+" "+tc.query, func(t *testing.T) {
			t.Parallel()
			// Each parallel case owns its server: stubQuerier records the
			// last statement unsynchronised, so a shared one races.
			srv := newServer(&stubQuerier{})
			t.Cleanup(srv.Close)
			params := url.Values{"query": {tc.query}}
			if tc.path == "/api/v1/query_range" {
				params.Set("start", "1700000000")
				params.Set("end", "1700003600")
				params.Set("step", "60s")
			} else {
				params.Set("time", "1700000000")
			}
			resp, err := http.Get(srv.URL + tc.path + "?" + params.Encode())
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			body := readBody(t, resp)
			if resp.StatusCode != tc.want.status {
				t.Fatalf("status = %d, want %d; body=%s", resp.StatusCode, tc.want.status, body)
			}
			if tc.want.status == http.StatusOK {
				return
			}
			var env prom.Response
			if err := json.Unmarshal([]byte(body), &env); err != nil {
				t.Fatalf("body not JSON: %v; body=%s", err, body)
			}
			if string(env.ErrorType) != tc.want.errorType {
				t.Errorf("errorType = %q, want %q; body=%s", env.ErrorType, tc.want.errorType, body)
			}
			if !strings.HasSuffix(env.Error, tc.want.message) {
				t.Errorf("error = %q, want it to end with the reference's %q", env.Error, tc.want.message)
			}
		})
	}
}
