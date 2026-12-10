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
// assumes them present again. A table created meanwhile goes unread until
// then.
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

// resolvableMetricTables returns the metric tables whose absence the
// handler learns ([Handler.lookUpAbsentTables]): the metadata surface's
// tables ([Handler.metricTables]) and the exponential histogram table.
func (h *Handler) resolvableMetricTables() []string {
	tables := h.metricTables()
	if t := h.Schema.ExpHistogramTable; t != "" && !slices.Contains(tables, t) {
		tables = append(tables, t)
	}
	return tables
}

// runKnowingAbsentTables runs run under ctx carrying the metric tables
// known absent ([Handler.absentTables]), so its lowerings read none of
// them ([promql.WithAbsentTables]): a query or a metadata match[] answers
// from the metric tables that exist.
//
// A table can go missing while it is believed present: ClickHouse then
// rejects run with UNKNOWN_TABLE, or, for a merge() scan whose every table
// is absent, with CANNOT_EXTRACT_TABLE_STRUCTURE. On that rejection, and
// only then,
// runKnowingAbsentTables looks up which metric tables exist
// ([Handler.existingTables], one system.tables lookup reading no data),
// and when the lookup finds a table absent that run was not told of, it
// records the finding and runs run once more under it. Otherwise the
// rejection stands: run reads the absent table even knowing it absent, as
// a query selector reading no other table does.
func runKnowingAbsentTables[T any](ctx context.Context, h *Handler, run func(context.Context) (T, error)) (T, error) {
	known := h.absentTables(time.Now())
	out, err := run(promql.WithAbsentTables(ctx, known))
	if err == nil || (!chclient.IsUnknownTable(err) && !chclient.IsMergeOfNoTable(err)) {
		return out, err
	}
	absent, probeErr := h.lookUpAbsentTables(ctx)
	if probeErr != nil {
		return out, err
	}
	if !slices.ContainsFunc(absent, func(t string) bool { return !slices.Contains(known, t) }) {
		return out, err
	}
	return run(promql.WithAbsentTables(ctx, absent))
}

// lookUpAbsentTables looks up which of the metric tables a lowering reads
// by name ([Handler.resolvableMetricTables]) exist ([Handler.existingTables],
// one system.tables lookup reading no data), records the ones that do not
// as the metric tables known absent ([Handler.absentTables]), and returns
// them.
func (h *Handler) lookUpAbsentTables(ctx context.Context) ([]string, error) {
	candidates := h.resolvableMetricTables()
	existing, err := h.existingTables(ctx, candidates)
	if err != nil {
		return nil, err
	}
	absent := withoutTables(candidates, existing)
	h.knownAbsentTables.Store(&absentTablesSnapshot{tables: absent, learned: time.Now()})
	return absent, nil
}

// withoutTables returns tables less the ones in drop.
func withoutTables(tables, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(tables), func(t string) bool { return slices.Contains(drop, t) })
}
