//go:build integration

package chserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// The seed of the join-chain test: joinChainSeries series of each gauge
// "g0", "g1", … and of the native histogram joinChainHistogram, with one
// sample at each of the joinChainSteps steps ending at
// classicMergeEvalTime. Joined on the step alone, two operands make
// joinChainSeries times the rows they make joined on their labels too.
const (
	joinChainSeries = 200
	joinChainSteps  = 6
	joinChainStep   = time.Minute
	joinChainGauges = 5

	joinChainHistogram = "join_exp_hist"
)

// joinChainSettings leave the planner without the sizes of earlier runs'
// hash tables, as for a query the server has not run before: with them, it
// reorders joins by what the last run made of them.
const joinChainSettings = "collect_hash_table_stats_during_joins = 0, collect_hash_table_stats_during_aggregation = 0"

const profileEventJoinResultRows = "JoinResultRowCount"

// TestVectorJoinChain_JoinsOnLabels serves range sums of several operands on a
// build that flattens and reorders a chain of joins, and requires each join to
// make a row per series and step. A build that flattened the chain could join
// two operands on the step alone, every series of the one with every series of
// the other.
func TestVectorJoinChain_JoinsOnLabels(t *testing.T) {
	ctx := context.Background()
	s := startServer(ctx, t, classicBuild268)
	if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
		t.Fatalf("%s: apply DDL: %v", s.image, err)
	}
	start := classicMergeEvalTime.Add(-(joinChainSteps - 1) * joinChainStep)
	s.exec(ctx, t, `INSERT INTO otel_metrics_gauge (MetricName, Attributes, TimeUnix, Value)
SELECT concat('g', toString(gauge)), map('series', toString(series)), fromUnixTimestamp64Milli(? + step * ?), series + gauge
FROM (SELECT number AS gauge FROM numbers(?)) AS g
CROSS JOIN (SELECT number AS series FROM numbers(?)) AS s
CROSS JOIN (SELECT number AS step FROM numbers(?)) AS t`,
		start.UnixMilli(), joinChainStep.Milliseconds(), joinChainGauges, joinChainSeries, joinChainSteps)
	s.exec(ctx, t, `INSERT INTO otel_metrics_exponential_histogram (MetricName, Attributes, TimeUnix, Count, Sum, PositiveBucketCounts)
SELECT ?, map('series', toString(series)), fromUnixTimestamp64Milli(? + step * ?), 6, 9, [1, 2, 3]
FROM (SELECT number AS series FROM numbers(?)) AS s
CROSS JOIN (SELECT number AS step FROM numbers(?)) AS t`,
		joinChainHistogram, start.UnixMilli(), joinChainStep.Milliseconds(), joinChainSeries, joinChainSteps)

	user := s.constrainedUser(ctx, t, "join_chain", joinChainSettings)
	mux := http.NewServeMux()
	prom.New(s.client(t, user, adminPassword, chclient.Config{}), schema.DefaultOTelMetrics(), nil).Mount(mux)

	for _, format := range []string{"g%d", "rate(g%d[5m])", "sum by (series) (g%d)", `histogram_fraction(0, 1.%d, {__name__=~"join_exp_hist|join_bucket"})`} {
		for _, operands := range []int{joinChainGauges - 1, joinChainGauges} {
			terms := make([]string, operands)
			for i := range terms {
				terms[i] = fmt.Sprintf(format, i)
			}
			query := strings.Join(terms, " + ")
			t.Run(query, func(t *testing.T) {
				qid := fmt.Sprintf("join-chain-%d", time.Now().UnixNano())
				params := url.Values{
					"query": {query},
					"start": {strconv.FormatInt(start.Unix(), 10)},
					"end":   {strconv.FormatInt(classicMergeEvalTime.Unix(), 10)},
					"step":  {strconv.FormatFloat(joinChainStep.Seconds(), 'f', -1, 64)},
				}
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/query_range?"+params.Encode(), nil).WithContext(chclient.WithQueryID(ctx, qid)))
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d: %s", rec.Code, rec.Body)
				}
				var body struct {
					Data struct{ Result []json.RawMessage }
				}
				decodeJSON(t, rec.Body.String(), &body)
				if got := len(body.Data.Result); got != joinChainSeries {
					t.Fatalf("answered %d series, want %d", got, joinChainSeries)
				}
				joined := s.profileEvent(ctx, t, qid, profileEventJoinResultRows)
				if most := uint64((operands - 1) * joinChainSeries * joinChainSteps); joined == 0 || joined > most {
					t.Errorf("%s: the joins made %d rows, want at most %d: one per operand joined, series and step", s.version, joined, most)
				}
			})
		}
	}
}
