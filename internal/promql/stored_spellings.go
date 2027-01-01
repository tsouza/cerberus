package promql

import (
	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// stored_spellings.go keeps one Prometheus series one series when the
// storage holds it under several metric names. The wire spells a stored
// name in the Prometheus grammar ([format.WireMetricName]), so two stored
// spellings of one name (`sp.m` and `sp_m`) carrying one label set are one
// series to every client, as Prometheus holds them. A selector read as an
// instant vector — the latest sample of each series, at one instant or at
// every step — reads them as one:
//
//   - a `__name__` equality projects its value as the name of every stored
//     spelling it selects ([seriesNameExpr]), which each is spelled as on
//     the wire ([format.MetricNameEqualityCandidates]), so the
//     latest-sample read keys one series;
//   - an unpinned selector learns its stored names from the rows alone. Its
//     latest-sample read keys each stored name apart, and merges the
//     results whose names the wire spells alike ([mergeStoredSpellings],
//     and the native resample's own state merge,
//     [chplan.RangeWindowStaleResample.MergeName]), over one row per stored
//     series (and step), never per sample.
//
// A range read keeps the stored name: it reads each spelling's samples
// apart.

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

// seriesNameExpr is the MetricName a selector pinned to metricName by a
// `__name__` equality projects: for a latest-sample read, the value itself
// when it selects several stored spellings, the stored name otherwise.
//
// The value is a LowCardinality, as cerberus's own tables store the name. The
// read groups by it beside the label set, and ClickHouse 26.8's adaptive
// aggregator takes no LowCardinality key: over a plain String constant, which
// ClickHouse drops from the keys, it stages the rows of every series past the
// first ones a thread meets, labels included, and the read's peak memory can
// double.
func seriesNameExpr(metricName string, ctx lowerCtx, s schema.Metrics) chplan.Expr {
	if metricName == "" || ctx.inRangeVector || ctx.metadataFullRange ||
		len(format.MetricNameEqualityCandidates(metricName)) < 2 {
		return &chplan.ColumnRef{Name: s.MetricNameColumn}
	}
	return &chplan.FuncCall{Fn: chplan.FnToLowCardinality, Args: []chplan.Expr{&chplan.LitString{V: metricName}}}
}

// constantName is the metric name e states for every row: a string literal,
// or a LowCardinality constant ([seriesNameExpr]).
func constantName(e chplan.Expr) (string, bool) {
	if call, ok := e.(*chplan.FuncCall); ok && call.Fn == chplan.FnToLowCardinality && len(call.Args) == 1 {
		e = call.Args[0]
	}
	lit, ok := e.(*chplan.LitString)
	if !ok {
		return "", false
	}
	return lit.V, true
}

// wireNameExpr is the wire spelling of the stored metric name name
// ([wireMetricNameExpr]), computed over it as a LowCardinality column, so
// its regular expressions run over each block's dictionary of distinct
// names. The spelling reads the name many times; it is applied to a
// one-element array of it through a lambda, so the query reads the name
// once, which keeps ClickHouse from resolving it anew through every
// enclosing subquery for each read while it plans the query.
func wireNameExpr(name chplan.Expr) chplan.Expr {
	stored := &chplan.FuncCall{Fn: chplan.FnToLowCardinality, Args: []chplan.Expr{name}}
	spelled := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{wireNameParam}, Body: wireMetricNameExpr(&chplan.BareIdent{Name: wireNameParam})},
		&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{stored}},
	}}
	return &chplan.FuncCall{Fn: chplan.FnArrayElement, Args: []chplan.Expr{spelled, &chplan.LitInt{V: 1}}}
}

// wireNameParam is [wireNameExpr]'s lambda parameter, the stored name.
const wireNameParam = "stored_name"

// spellingMergeAliases are the internal aliases of [mergeStoredSpellings]'s
// aggregate, apart from every column it reads so no alias shadows one.
const (
	spellingWireNameAlias = "_spelling_name"
	spellingValueAlias    = "_spelling_value"
	spellingTsAlias       = "_spelling_ts"
)

// spellingMerge describes the latest-sample relation [mergeStoredSpellings]
// merges: its metric-name, label-set and value columns, the column holding
// the time of the sample each value is, and the step column the relation
// is keyed by beside the series (empty for one row per series). keepTs
// publishes the merged sample time under tsCol: a relation keyed by a step
// publishes it after the value, one keyed by the series alone in the
// canonical timestamp position before it. roles are the canonical sample
// roles of the relation the merge stands in for (metricRoles).
type spellingMerge struct {
	nameCol, attrsCol, valueCol, tsCol, stepCol string
	keepTs                                      bool
	roles                                       []chplan.Column
}

// mergeStoredSpellings collapses latest — the latest samples of a selector
// keyed by stored metric name, label set and m.stepCol — onto the series
// Prometheus holds: one row per wire name ([wireNameExpr]), label set and
// step, carrying the value of the latest sample among the stored
// spellings.
func mergeStoredSpellings(latest chplan.Node, m spellingMerge) chplan.Node {
	groupBy := []chplan.Expr{wireNameExpr(&chplan.ColumnRef{Name: m.nameCol}), &chplan.ColumnRef{Name: m.attrsCol}}
	aliases := []string{spellingWireNameAlias, m.attrsCol}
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
		Roles:          m.roles,
		Input:          latest,
		GroupBy:        groupBy,
		GroupByAliases: aliases,
		AggFuncs:       aggs,
	}
	projections := []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: spellingWireNameAlias}, Alias: m.nameCol},
		{Expr: &chplan.ColumnRef{Name: m.attrsCol}, Alias: m.attrsCol},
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
	return &chplan.Project{Roles: m.roles, Input: merged, Projections: projections}
}

// spellingMergeName is the series name a range latest-sample read of a
// selector with spellings keys its stored names by: the wire spelling of
// the stored name where they vary, nil otherwise.
func spellingMergeName(spellings selectorSpellings, s schema.Metrics) chplan.Expr {
	if spellings != spellingsVary {
		return nil
	}
	return wireNameExpr(&chplan.ColumnRef{Name: s.MetricNameColumn})
}
