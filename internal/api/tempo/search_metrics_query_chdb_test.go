//go:build chdb

// chDB-backed pin for a TraceQL metrics query on /api/search. Reference
// Tempo's Engine.ExecuteSearch (pkg/traceql/engine.go) evaluates only the
// query's spanset pipeline, so search answers the spansets of the first
// stage whatever metrics function follows it.
package tempo_test

import "testing"

// searchMetricsQueryCases are metrics queries and the spansets reference
// Tempo's search answers for each over evaluationSeed: those of the query's
// spanset pipeline alone.
var searchMetricsQueryCases = []struct{ query, want string }{
	// The root spans: their name is their trace's root name.
	{`{ rootName = name } | count_over_time()`, "e01: [] 001\ne02: [] 004"},
	// Every span.
	{`{ } | count_over_time()`, "e01: [] 001 002 003\ne02: [] 004"},
	{`{ } | rate() by (name)`, "e01: [] 001 002 003\ne02: [] 004"},
	{`{ } | compare({ rootName = name })`, "e01: [] 001 002 003\ne02: [] 004"},
	// The spans shorter than their trace: `e01`'s children. `e02`'s one
	// span lasts as long as its trace.
	{`{ traceDuration > duration } | count_over_time()`, "e01: [] 002 003"},
	{`{ name = "b" || name = "c" } | count_over_time()`, "e01: [] 002 003"},
	// No span is named "q", so no spanset reaches the aggregate.
	{`{ name = "q" } | count() > 1 | count_over_time()`, ""},
}

func TestSearchMetricsQueryAnswersTheSpansetPipeline_ChDB(t *testing.T) {
	srv := newMaterializedServer(t, false, evaluationSeed)
	for _, tc := range searchMetricsQueryCases {
		t.Run(tc.query, func(t *testing.T) {
			if got := renderSpansets(t, srv, tc.query); got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
