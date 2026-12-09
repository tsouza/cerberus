package prom

import (
	"context"
	"slices"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/promql"
)

// absentTablesRecheckInterval is how long the handler lowers with the
// metric tables it last found absent ([Handler.absentTables]) before it
// assumes them present again. A table created meanwhile only goes without
// the name resolution's pruning until then; it is still read.
const absentTablesRecheckInterval = time.Minute

// absentTablesSnapshot is what the last existence lookup found: the metric
// tables it found absent, and when.
type absentTablesSnapshot struct {
	tables  []string
	learned time.Time
}

// absentTables returns the metric tables a lowering should treat as absent
// ([promql.WithAbsentTables]) at now: the ones the last lookup found
// absent, within [absentTablesRecheckInterval] of that lookup; none
// otherwise.
func (h *Handler) absentTables(now time.Time) []string {
	snap := h.knownAbsentTables.Load()
	if snap == nil || now.Sub(snap.learned) > absentTablesRecheckInterval {
		return nil
	}
	return snap.tables
}

// resolvableMetricTables returns every metric table a regex `__name__`
// name resolution can read: the gauge, sum, classic and exponential
// histogram tables the selector scans read.
func (h *Handler) resolvableMetricTables() []string {
	tables := h.Schema.ConfiguredMetricTables()
	if t := h.Schema.ExpHistogramTable; t != "" && !slices.Contains(tables, t) {
		tables = append(tables, t)
	}
	return tables
}

// runKnowingAbsentTables runs run under ctx carrying the metric tables
// known absent ([Handler.absentTables]), so its lowerings build no name
// resolution over one of them.
//
// A table can go missing while it is believed present: ClickHouse then
// rejects run with UNKNOWN_TABLE. On that rejection, and only then,
// runKnowingAbsentTables looks up which metric tables exist
// ([Handler.existingTables], one system.tables lookup reading no data),
// and when the lookup finds a table absent that run was not told of, it
// records the finding and runs run once more under it. Otherwise the
// rejection stands: the query reads the absent table outside any name
// resolution, as it does without one.
func runKnowingAbsentTables[T any](ctx context.Context, h *Handler, run func(context.Context) (T, error)) (T, error) {
	known := h.absentTables(time.Now())
	out, err := run(promql.WithAbsentTables(ctx, known))
	if err == nil || !chclient.IsUnknownTable(err) {
		return out, err
	}
	candidates := h.resolvableMetricTables()
	existing, probeErr := h.existingTables(ctx, candidates)
	if probeErr != nil {
		return out, err
	}
	var absent []string
	for _, t := range candidates {
		if !slices.Contains(existing, t) {
			absent = append(absent, t)
		}
	}
	h.knownAbsentTables.Store(&absentTablesSnapshot{tables: absent, learned: time.Now()})
	if !slices.ContainsFunc(absent, func(t string) bool { return !slices.Contains(known, t) }) {
		return out, err
	}
	return run(promql.WithAbsentTables(ctx, absent))
}
