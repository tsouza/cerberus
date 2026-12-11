package chsql

import (
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
)

// infoMetricNameLabel is the reserved label carrying a series' metric
// name in the Attributes-keyed label space. The info-enrichment join must
// never copy it from the info series onto the base series — the base
// series keeps its own `__name__` (PromQL's info() preserves the base
// sample's identity and only grows its data labels).
const infoMetricNameLabel = "__name__"

// infoExtrasKeyElement / infoExtrasValueElement are the 1-based tuple
// positions of the key and the value in the (key, value) pairs the extras
// fold carries.
const (
	infoExtrasKeyElement   = int64(1)
	infoExtrasValueElement = int64(2)
)

// emitInfoJoin renders PromQL's `info(v[, {matchers}])` label-enrichment
// join. The output keeps the base side's MetricName / TimeUnix / Value
// verbatim and grows its Attributes with the info series' data labels.
//
// Shape:
//
//	SELECT
//	    L.MetricName AS MetricName,
//	    mapConcat(<info extras>, L.Attributes) AS Attributes,
//	    L.TimeUnix    AS TimeUnix,
//	    L.Value       AS Value
//	FROM (<base>) AS L
//	LEFT JOIN (<info>) AS R
//	  ON L.Attributes['job'] = R.Attributes['job']
//	 AND L.Attributes['instance'] = R.Attributes['instance']
//
// The join is LEFT so base series with no matching info series pass
// through unchanged — matching the reference engine, whose default
// `target_info` case (no data-label matcher) keeps every unmatched base
// series. When InfoJoin.DropUnmatched is set the join is INNER instead:
// a data-label matcher that cannot match the empty string makes an
// unmatched base sample unrepresentable, and the reference engine drops
// it (see combineWithInfoVector's `allMatchersMatchEmpty` branch).
//
// When InfoJoin.MergeInfoMetrics is set the `__name__` matchers may
// select several info metrics at once, so one base sample can join
// several info rows. The reference engine unions their data labels onto
// a single output sample; the emitter reproduces that by grouping on the
// base sample's four columns and folding the per-row extras maps into
// one (see infoMergedExtrasFrag). Two matched info metrics disagreeing on
// a data label fail the query there, as they do upstream — see
// infoConflictGuardFrag.
//
// `<info extras>` is the info Attributes with the identity labels
// + `__name__` stripped (and, when DataLabels is set, narrowed to exactly
// those names), minus the labels the base series already carries and any
// empty-valued ones — see infoExtrasFrag.
//
// CH map subscript of a missing key returns the empty string, so the
// per-identity-label equality matches the reference identity semantics:
// a base series carrying only `job` joins an info series carrying only
// `job` (both sides see `”` for the absent `instance`), and a base
// carrying `instance` does NOT match an info series lacking it.
//
// When InfoJoin.Histogram is set, L is histogram-shaped (see InfoJoin's
// own doc comment): the SELECT list above widens with L's nine
// chplan.Histogram*Column outputs under their plain names, and — when
// MergeInfoMetrics also applies — those nine columns join the GROUP BY
// key too (see infoJoinHistogramCols).
func (e *emitter) emitInfoJoin(j *chplan.InfoJoin) error {
	if err := e.validateInfoJoinCols(j); err != nil {
		return err
	}
	if len(j.IdentityLabels) == 0 {
		return fmt.Errorf("%w: InfoJoin.IdentityLabels empty", ErrUnsupported)
	}

	leftFrag, err := e.infoJoinBaseFrag(j)
	if err != nil {
		return err
	}
	rightFrag, err := e.subqueryFrag(j.Info)
	if err != nil {
		return err
	}

	kind := LeftJoin
	if j.DropUnmatched {
		kind = InnerJoin
	}

	selects := []Frag{
		As(qualColFrag("L", j.MetricNameColumn), j.MetricNameColumn),
		As(infoOutputAttributesFrag(j), j.AttributesColumn),
		As(qualColFrag("L", j.TimestampColumn), j.TimestampColumn),
		As(qualColFrag("L", j.ValueColumn), j.ValueColumn),
	}
	if j.Histogram {
		for _, col := range infoJoinHistogramCols() {
			selects = append(selects, As(qualColFrag("L", col), col))
		}
	}

	sb := NewQuery().
		Select(selects...).
		From(aliasedFrag(leftFrag, "L")).
		Join(
			kind,
			aliasedFrag(rightFrag, "R"),
			infoJoinPredicateFrag(j),
		)
	if j.MergeInfoMetrics {
		groupBy := infoBaseSampleKeyFrags(j)
		if j.Histogram {
			for _, col := range infoJoinHistogramCols() {
				groupBy = append(groupBy, qualColFrag("L", col))
			}
		}
		sb.GroupBy(groupBy...)
		sb.Having(infoConflictGuardFrag(j))
	}
	return e.emitSelect(sb)
}

// infoJoinBaseFrag renders the join's base side (L). A float base whose
// own SELECT is a derived shape — a name-dropping range function such as
// `rate(m[5m])`, or an aggregation — exposes no MetricName column (and, in
// instant mode, no timestamp), so it is read through the canonical
// quartet projection a VectorSetOp arm takes ([canonicalSampleQuartetFrags]):
// the empty name such a series carries, and its anchor or the synthesised
// instant timestamp. Every other base already exposes the four columns.
func (e *emitter) infoJoinBaseFrag(j *chplan.InfoJoin) (Frag, error) {
	base, err := e.subqueryFrag(j.Input)
	if err != nil {
		return nil, err
	}
	cols := chplan.SampleColumns{
		MetricName: j.MetricNameColumn,
		Attributes: j.AttributesColumn,
		Timestamp:  j.TimestampColumn,
		Value:      j.ValueColumn,
	}
	if j.Histogram || !chplan.IsDerivedShape(j.Input, cols) {
		return base, nil
	}
	quartet, err := canonicalSampleQuartetFrags(cols, j.Input)
	if err != nil {
		return nil, err
	}
	return NewQuery().Select(quartet...).From(base).Frag(), nil
}

// infoJoinHistogramCols lists the nine fixed chplan.Histogram*Column
// names an [chplan.InfoJoin] with Histogram set forwards from its Input
// (L) side alongside the canonical quartet. This list is NOT the same
// slice as [histogramFloatVectorJoinHistCols]'s: that one returns TWELVE
// entries (MetricNameColumn/AttributesColumn/TimestampColumn prepended
// ahead of the nine histogram fields, for its own join-side-column-list
// use) and orders the shared nine differently (Scale/Count/Sum and
// ZeroCount/ZeroThreshold swapped relative to here). Both nodes DO join a
// histogram-shaped side against a plain float-shaped one and forward the
// nine columns under their PLAIN canonical names rather than a
// `_hq_*`-prefixed pair — that convention is shared; the concrete column
// list is not. Info (R) never carries these — an info metric like
// `target_info` is conventionally a plain Gauge — so only L needs
// qualifying.
//
// When [chplan.InfoJoin.MergeInfoMetrics] also folds several
// per-info-metric join rows back into one, these columns join the GROUP
// BY key alongside [infoBaseSampleKeyFrags] rather than riding through an
// `any()` aggregate: they are drawn from the SAME physical L row that
// key already pins to one row per group, so they are already constant
// within the group and a second reference to them is exactly as valid a
// grouping key as the four columns naming that row.
func infoJoinHistogramCols() []string {
	return []string{
		chplan.HistogramCountColumn,
		chplan.HistogramSumColumn,
		chplan.HistogramScaleColumn,
		chplan.HistogramZeroThresholdColumn,
		chplan.HistogramZeroCountColumn,
		chplan.HistogramPositiveOffsetColumn,
		chplan.HistogramPositiveBucketCountsColumn,
		chplan.HistogramNegativeOffsetColumn,
		chplan.HistogramNegativeBucketCountsColumn,
	}
}

// infoConflictGuardFrag renders the HAVING term that fails the query when
// one base sample's matched info metrics disagree on a data label.
//
// The test is a cardinality comparison over the folded (key, value)
// pairs: every distinct pair against every distinct KEY. They are equal
// exactly when each key carries one value; a key contributed twice with
// different values adds a pair without adding a key, so the pair count
// runs ahead. Two info metrics contributing the same key with the same
// value collapse in both counts and are not a conflict — matching the
// reference engine, which only fails on a differing value.
//
// It rides in HAVING rather than the SELECT list because the emitter's
// output shape is exactly four columns; `throwIf` returns 0 when it does
// not fire, so the `= 0` keeps every surviving group.
func infoConflictGuardFrag(j *chplan.InfoJoin) Frag {
	pairs := infoExtrasPairsFrag(j)
	distinctPairs := Call("length", Call("arrayDistinct", pairs))
	distinctKeys := Call("length", Call("arrayDistinct", infoPairElementFrag(pairs, infoExtrasKeyElement)))
	return Eq(
		Call("throwIf", Neq(distinctPairs, distinctKeys), InlineLit(chplan.InfoConflictingLabelMessage)),
		InlineLit(int64(0)),
	)
}

// infoExtrasPairsFrag folds one base sample's per-info-metric extras maps
// into a single array of (key, value) tuples.
//
// The zip happens BEFORE the aggregation so a key can never be paired
// with another metric's value: folding `mapKeys` and `mapValues` as two
// independent aggregates would leave the pairing resting on both seeing
// the same row order, which ClickHouse does not promise.
//
// An unmatched LEFT JOIN row contributes the default empty map, which
// zips to nothing.
func infoExtrasPairsFrag(j *chplan.InfoJoin) Frag {
	extras := infoExtrasFrag(j)
	return Call("groupArrayArray", Call("arrayZip", Call("mapKeys", extras), Call("mapValues", extras)))
}

// infoPairElementFrag projects one element out of every (key, value)
// tuple in pairs.
func infoPairElementFrag(pairs Frag, element int64) Frag {
	return Call(
		"arrayMap",
		Lambda1("t", Call("tupleElement", BareIdent("t"), InlineLit(element))),
		pairs,
	)
}

// infoBaseSampleKeyFrags returns the four base-side columns that identify
// one output sample. Grouping the join result on them collapses the
// per-info-metric fan-out back to one row per base sample; the base side
// is per-series-latest (or per-step) by construction, so the group is
// exactly the join's own fan-out and never merges distinct base samples.
func infoBaseSampleKeyFrags(j *chplan.InfoJoin) []Frag {
	return []Frag{
		qualColFrag("L", j.MetricNameColumn),
		qualColFrag("L", j.AttributesColumn),
		qualColFrag("L", j.TimestampColumn),
		qualColFrag("L", j.ValueColumn),
	}
}

func (e *emitter) validateInfoJoinCols(j *chplan.InfoJoin) error {
	switch {
	case j.AttributesColumn == "":
		return fmt.Errorf("%w: InfoJoin.AttributesColumn unset", ErrUnsupported)
	case j.MetricNameColumn == "":
		return fmt.Errorf("%w: InfoJoin.MetricNameColumn unset", ErrUnsupported)
	case j.TimestampColumn == "":
		return fmt.Errorf("%w: InfoJoin.TimestampColumn unset", ErrUnsupported)
	case j.ValueColumn == "":
		return fmt.Errorf("%w: InfoJoin.ValueColumn unset", ErrUnsupported)
	}
	return nil
}

// infoJoinPredicateFrag renders the LEFT JOIN ON clause: an AND of
// `L.Attributes[<id>] = R.Attributes[<id>]` over every identity label.
func infoJoinPredicateFrag(j *chplan.InfoJoin) Frag {
	parts := make([]Frag, 0, len(j.IdentityLabels))
	for _, id := range j.IdentityLabels {
		parts = append(parts, Eq(
			Subscript(qualColFrag("L", j.AttributesColumn), Lit(id)),
			Subscript(qualColFrag("R", j.AttributesColumn), Lit(id)),
		))
	}
	return And(parts...)
}

// infoOutputAttributesFrag renders `mapConcat(<info extras>, L.Attributes)`.
// The info-extras map is the info side's Attributes with the identity
// labels + `__name__` stripped (default case) or narrowed to exactly the
// DataLabels names (the second-arg label-matcher case). infoExtrasFrag
// already drops every key the base side carries, so the two operands share
// no key and the concat holds one value per label — matching the
// reference engine's rule of skipping info labels already present on the
// base. ClickHouse's mapConcat keeps duplicate keys rather than letting
// either side win, which is why that exclusion, not the argument order,
// decides the value.
//
// Under MergeInfoMetrics the extras map is first folded across the base
// sample's join rows (one per matched info metric) so the union of every
// matched info metric's data labels lands on one output sample.
func infoOutputAttributesFrag(j *chplan.InfoJoin) Frag {
	extras := infoExtrasFrag(j)
	if j.MergeInfoMetrics {
		extras = infoMergedExtrasFrag(j)
	}
	return ParsedMapType(Call(
		"mapConcat",
		extras,
		qualColFrag("L", j.AttributesColumn),
	))
}

// infoMergedExtrasFrag folds a base sample's per-info-metric extras maps
// into one map carrying the union of their data labels.
//
// The pairs are de-duplicated before the map is rebuilt so two info
// metrics contributing the same label with the same value yield one map
// entry rather than a Map with a repeated key. Whatever pairs survive
// de-duplication have distinct keys, because infoConflictGuardFrag has
// already failed the query otherwise.
func infoMergedExtrasFrag(j *chplan.InfoJoin) Frag {
	pairs := Call("arrayDistinct", infoExtrasPairsFrag(j))
	return Call(
		"mapFromArrays",
		infoPairElementFrag(pairs, infoExtrasKeyElement),
		infoPairElementFrag(pairs, infoExtrasValueElement),
	)
}

// infoExtrasFrag renders the info side's contributing labels as a
// `mapFilter((k, v) -> <keep>, R.Attributes)`.
//
//   - Default (DataLabels empty): keep every key that is NOT an identity
//     label and NOT `__name__` → `NOT (k IN ('instance','job','__name__'))`.
//   - DataLabels set: keep only the listed names → `k IN (<names>)`. The
//     identity labels and `__name__` are excluded from DataLabels by the
//     lowering, so no extra NOT-clause is needed here.
//
// Two further exclusions apply to both cases, and mirror the reference
// engine's per-label loop (promql/info.go::combineWithInfoVector):
//
//   - A label the BASE series already carries is skipped. Upstream skips
//     it before recording it, which is why a base-carried label never
//     takes part in the conflict test either. Dropping it here also makes
//     the base win structurally: mapConcat keeps duplicate keys, so no
//     argument order could make it win.
//   - An empty-valued label is skipped: an empty label value is how a
//     ClickHouse Map spells "absent", and upstream's conflict test
//     likewise treats an empty accumulated value as nothing recorded.
func infoExtrasFrag(j *chplan.InfoJoin) Frag {
	attrs := qualColFrag("R", j.AttributesColumn)
	var selected Frag
	if len(j.DataLabels) == 0 {
		excluded := make([]Frag, 0, len(j.IdentityLabels)+1)
		for _, id := range j.IdentityLabels {
			excluded = append(excluded, Lit(id))
		}
		excluded = append(excluded, Lit(infoMetricNameLabel))
		selected = Not(Paren(In(BareIdent("k"), excluded...)))
	} else {
		wanted := make([]Frag, 0, len(j.DataLabels))
		for _, name := range j.DataLabels {
			wanted = append(wanted, Lit(name))
		}
		selected = In(BareIdent("k"), wanted...)
	}
	keep := And(
		selected,
		Neq(BareIdent("v"), Lit("")),
		Not(Call("mapContains", qualColFrag("L", j.AttributesColumn), BareIdent("k"))),
	)
	return Call("mapFilter", Lambda2("k", "v", keep), attrs)
}
