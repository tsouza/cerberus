//go:build chdb

package prom_test

import (
	"testing"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/test/promqlanswer"
)

// TestInstantSortOrder_MatchesPrometheus_ChDB asks each instant sort query
// through the HTTP handler several times and requires the vector, in order,
// to be the one the Prometheus engine returns: ascending for sort(),
// descending for sort_desc(), NaN last in both, equal values in label order.
func TestInstantSortOrder_MatchesPrometheus_ChDB(t *testing.T) {
	client := chclienttest.NewChDB(t)
	client.Seed(t, promqlanswer.ChDBSeed(promqlanswer.SortOrderSeries))
	server := promqlanswer.Serve(t, prom.New(client, schema.DefaultOTelMetrics(), nil).Mount)
	for _, query := range promqlanswer.SortOrderQueries {
		t.Run(query, func(t *testing.T) {
			want := promqlanswer.ReferenceAnswer(t, promqlanswer.OracleSeries(promqlanswer.SortOrderSeries), query, promqlanswer.SortOrderEval, promqlanswer.SortOrderEval, 0)
			if len(want) < 2 {
				t.Fatalf("%s: the reference engine answers %d samples — an order needs at least two", query, len(want))
			}
			for range promqlanswer.SortOrderRuns {
				promqlanswer.AssertSameAnswer(t, query, promqlanswer.HandlerAnswer(t, server, query, promqlanswer.SortOrderEval, promqlanswer.SortOrderEval, 0), want, true)
			}
		})
	}
}

// TestNaNExtremes_MatchPrometheus_ChDB answers every max / min reduction over
// windows and groups whose NaN sample sits first, last or alone, instant and
// range, and requires the Prometheus engine's answer.
func TestNaNExtremes_MatchPrometheus_ChDB(t *testing.T) {
	client := chclienttest.NewChDB(t)
	client.Seed(t, promqlanswer.ChDBSeed(promqlanswer.NaNExtremeSeries))
	server := promqlanswer.Serve(t, prom.New(client, schema.DefaultOTelMetrics(), nil).Mount)
	promqlanswer.AssertNaNExtremesMatchPrometheus(t, server)
}
