package promql

import (
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// stored_spellings.go keeps one Prometheus series one series when the
// storage holds it under several metric names. The wire spells a stored
// name in the Prometheus grammar ([format.WireMetricName]), so two stored
// spellings of one name (`sp.m` and `sp_m`) carrying one label set are one
// series to every client, as Prometheus holds them. A `__name__` equality
// reads them as one by projecting its value as the name
// ([selectorMetricNameExpr]); an unpinned selector learns its stored names
// only from the rows, so its latest-sample collapse keys each stored name
// apart and [mergeStoredSpellings] then merges the rows whose names the
// wire spells alike.

// selectorSpellings is whether a selector's latest samples can hold one
// series under several stored metric names.
type selectorSpellings int

const (
	// spellingsOne: each series' rows carry one name — a single stored
	// name, or the value a `__name__` equality projects.
	spellingsOne selectorSpellings = iota
	// spellingsVary: an unpinned selector, whose rows carry their stored
	// names, any two of which the wire can spell alike.
	spellingsVary
)

// selectorSpellingsOf is the spellings of a selector whose `__name__`
// equality selects metricName, empty for an unpinned selector.
func selectorSpellingsOf(metricName string) selectorSpellings {
	if metricName == "" {
		return spellingsVary
	}
	return spellingsOne
}

// spellingMergeAliases are the internal aliases of [mergeStoredSpellings]'s
// aggregate, apart from every column it reads so no alias shadows one.
const (
	spellingWireNameAlias = "_spelling_name"
	spellingValueAlias    = "_spelling_value"
	spellingTsAlias       = "_spelling_ts"
)

// spellingMerge describes the latest-sample relation [mergeStoredSpellings]
// merges: its value column and the column holding the time of the sample
// that value is, and the step column the relation is keyed by beside the
// series (empty for one row per series). keepTs publishes the merged
// sample time under tsCol; a relation keyed by a step publishes it after
// the value, one keyed by the series alone in the canonical timestamp
// position before it.
type spellingMerge struct {
	valueCol, tsCol, stepCol string
	keepTs                   bool
}

// mergeStoredSpellings collapses latest — the latest samples of a selector
// keyed by stored metric name, label set and m.stepCol — onto the series
// Prometheus holds: one row per wire name, label set and step, carrying
// the value of the latest sample among the stored spellings. The wire
// name is computed from the stored name as the wire computes it
// ([wireMetricNameExpr]) over a LowCardinality column, over whose
// dictionary of a block's distinct names ClickHouse evaluates the
// expression's regular expressions.
func mergeStoredSpellings(latest chplan.Node, m spellingMerge, s schema.Metrics) chplan.Node {
	stored := &chplan.FuncCall{Fn: chplan.FnToLowCardinality, Args: []chplan.Expr{&chplan.ColumnRef{Name: s.MetricNameColumn}}}
	groupBy := []chplan.Expr{wireMetricNameExpr(stored), &chplan.ColumnRef{Name: s.AttributesColumn}}
	aliases := []string{spellingWireNameAlias, s.AttributesColumn}
	if m.stepCol != "" {
		groupBy = append(groupBy, &chplan.ColumnRef{Name: m.stepCol})
		aliases = append(aliases, m.stepCol)
	}
	aggs := []chplan.AggFunc{{
		Fn:    chplan.FnArgMax,
		Args:  []chplan.Expr{&chplan.ColumnRef{Name: m.valueCol}, &chplan.ColumnRef{Name: m.tsCol}},
		Alias: spellingValueAlias,
	}}
	if m.keepTs {
		aggs = append(aggs, chplan.AggFunc{Fn: chplan.FnMax, Args: []chplan.Expr{&chplan.ColumnRef{Name: m.tsCol}}, Alias: spellingTsAlias})
	}
	merged := &chplan.Aggregate{
		Roles:          metricRoles(s),
		Input:          latest,
		GroupBy:        groupBy,
		GroupByAliases: aliases,
		AggFuncs:       aggs,
	}
	projections := []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: spellingWireNameAlias}, Alias: s.MetricNameColumn},
		{Expr: &chplan.ColumnRef{Name: s.AttributesColumn}, Alias: s.AttributesColumn},
	}
	sampleTs := chplan.Projection{Expr: &chplan.ColumnRef{Name: spellingTsAlias}, Alias: m.tsCol}
	if m.stepCol != "" {
		projections = append(projections, chplan.Projection{Expr: &chplan.ColumnRef{Name: m.stepCol}, Alias: m.stepCol})
	} else if m.keepTs {
		projections = append(projections, sampleTs)
	}
	projections = append(projections, chplan.Projection{Expr: &chplan.ColumnRef{Name: spellingValueAlias}, Alias: m.valueCol})
	if m.stepCol != "" && m.keepTs {
		projections = append(projections, sampleTs)
	}
	return &chplan.Project{Roles: metricRoles(s), Input: merged, Projections: projections}
}
