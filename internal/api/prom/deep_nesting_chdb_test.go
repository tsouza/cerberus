//go:build chdb

package prom_test

import (
	"fmt"
	"testing"
	"time"
)

// deepNestingIssueLevels is the depth #4670's acceptance names: a query
// nested a million parentheses deep, about two megabytes of form body with its
// parentheses unescaped, which the default CERBERUS_HTTP_MAX_BODY_BYTES
// admits.
const deepNestingIssueLevels = 1_000_000

// TestQuery_DeepParenNesting_ChDB drives a query nested a million parentheses
// deep through /api/v1/query and /api/v1/query_range as a form body, against
// seeded series, and requires the answer of the expression inside the
// parentheses (#4670). It lives in the chdb lane, which runs without the race
// detector: the unit lane sends a shallower depth (TestQuery_DeepParenNesting).
func TestQuery_DeepParenNesting_ChDB(t *testing.T) {
	at := time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)
	ts := at.Add(-2 * time.Minute).Format("2006-01-02 15:04:05.000")
	srv, _ := newChDBServer(t, gaugeDDL+fmt.Sprintf(`
INSERT INTO otel_metrics_gauge VALUES
    ('up', map('job', 'api'), toDateTime64('%[1]s', 9), 1.0),
    ('up', map('job', 'db'),  toDateTime64('%[1]s', 9), 0.0);`, ts))
	capBody(t, srv)
	capStack(t)
	for _, inner := range []string{"up", "sum by (job) (up)"} {
		requireDeepNestingAnswersAsShallow(t, srv, queryEndpoints(at), inner, deepNestingIssueLevels, nil)
	}
}
