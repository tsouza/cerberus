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

// TestResultOrder_MatchesPrometheus_ChDB asks every query whose series order
// is part of Prometheus's answer — the sort functions over dotted names,
// label-less series, an aggregation with a label-less group and native
// histograms, as instant and as range queries, and plain selectors as range
// and matrix-typed queries — twenty times through the HTTP handler and
// requires the Prometheus engine's answer, in its order, on every run.
func TestResultOrder_MatchesPrometheus_ChDB(t *testing.T) {
	client := chclienttest.NewChDB(t)
	client.Seed(t, promqlanswer.ResultOrderChDBSeed())
	server := promqlanswer.Serve(t, prom.New(client, schema.DefaultOTelMetrics(), nil).Mount)
	promqlanswer.AssertResultOrderMatchesPrometheus(t, server)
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

// TestInstantSortTieOrder_WireLabelNames_ChDB orders equal values by the label
// sets the handler answers rather than the ones stored, under the default
// schema and under one with no resource-attribute arm: dotted attribute
// names, a dotted name colliding with its served form, a name led by a
// digit, and a dotted metric name. The reference engine returns ties in the
// order its series were created, and SortTieSeries creates each metric's
// series in the order of their answered label sets.
func TestInstantSortTieOrder_WireLabelNames_ChDB(t *testing.T) {
	withoutResourceArm := schema.DefaultOTelMetrics()
	withoutResourceArm.ResourceAttributesColumn = ""
	for _, c := range []struct {
		name    string
		metrics schema.Metrics
	}{
		{"default schema", schema.DefaultOTelMetrics()},
		{"no resource-attribute arm", withoutResourceArm},
	} {
		t.Run(c.name, func(t *testing.T) {
			client := chclienttest.NewChDB(t)
			client.Seed(t, promqlanswer.ChDBSeed(promqlanswer.SortTieSeries))
			server := promqlanswer.Serve(t, prom.New(client, c.metrics, nil).Mount)
			for _, query := range promqlanswer.SortTieQueries {
				t.Run(query, func(t *testing.T) {
					want := promqlanswer.ReferenceAnswer(t, promqlanswer.OracleSeries(promqlanswer.SortTieSeries), query, promqlanswer.SortOrderEval, promqlanswer.SortOrderEval, 0)
					if len(want) < 2 {
						t.Fatalf("%s: the reference engine answers %d samples — an order needs at least two", query, len(want))
					}
					promqlanswer.AssertSameAnswer(t, query, promqlanswer.HandlerAnswer(t, server, query, promqlanswer.SortOrderEval, promqlanswer.SortOrderEval, 0), want, true)
				})
			}
		})
	}
}
