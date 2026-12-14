package chsql

import (
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
)

// emitHistogramVectorJoin renders group_left()/group_right() (many-to-one),
// one-to-one on()/ignoring() matching, and default matching of an operand
// whose series can differ in their metric name alone between two
// histogram-valued operands as a real INNER JOIN — see
// chplan.HistogramVectorJoin's doc for why the default one-to-one path's
// UnionAll+Aggregate `count() = 2` shape cannot express them.
//
// Mirrors emitVectorJoin's per-side role split (vector_join.go): the
// "many" role keeps per-series granularity — unlike VectorJoin's
// roleMany, no argMax "latest sample" pick is needed, because a
// HistogramProjection input already carries at most one row per
// (series, anchor) by construction, so the many side is a straight
// passthrough. The "one" role collapses to one row per Match-reduced key
// via `any()` per field, under the same duplicate-series guard
// ([joinGuardRole]) plain VectorJoin's roleOne carries.
//
// Deliberately "dumb": every relevant field from BOTH sides — MetricName,
// Attributes (untouched, full — never reduced to the match key), TimeUnix,
// and each of the nine histogram payload columns — is projected under
// `_hq_L_<field>` / `_hq_R_<field>` aliases (Left/Right, matching the
// operator's syntactic LHS/RHS regardless of which plays the "many"/"one"
// role). The merge value fold, the compare equality check, and the
// Include-label output-Attributes overlay are NOT computed here — see
// chplan.HistogramVectorJoin's doc.
func (e *emitter) emitHistogramVectorJoin(j *chplan.HistogramVectorJoin) error {
	if err := e.validateHistogramVectorJoinCols(j); err != nil {
		return err
	}
	collision := newManyCollision(j.Card, j.Include, manySideVaries(j.Match.Names, j.Card), j.DropsName)
	leftRole, rightRole := collisionRoles(j.Card, collision)(histogramVectorJoinRoles(j))
	leftGuard, rightGuard := joinGuardRoles(leftRole, rightRole, j.Card)

	leftFrag, err := e.histogramVectorJoinSideFrag(j, j.Left, "L", leftRole, leftGuard, sideCollision(j.Card, "L", collision))
	if err != nil {
		return err
	}
	rightFrag, err := e.histogramVectorJoinSideFrag(j, j.Right, "R", rightRole, rightGuard, sideCollision(j.Card, "R", collision))
	if err != nil {
		return err
	}

	cols := histogramVectorJoinFieldCols(j)
	selects := make([]Frag, 0, 2*len(cols))
	for _, col := range cols {
		selects = append(
			selects,
			As(qualColFrag("L", col), histogramVectorJoinAlias("L", col)),
			As(qualColFrag("R", col), histogramVectorJoinAlias("R", col)),
		)
	}

	sb := NewQuery().
		Select(selects...).
		From(aliasedFrag(leftFrag, "L")).
		Join(InnerJoin, aliasedFrag(rightFrag, "R"), guardedMatchPredicateFrag(j.Match, j.AttributesColumn, j.TimestampColumn, j.StepAligned, leftGuard, rightGuard))
	if leftGuard != guardNone {
		sb.Where(duplicateSeriesGuardFrag(leftGuard, rightGuard, j.Card))
	}
	return e.emitSelect(sb)
}

func (e *emitter) validateHistogramVectorJoinCols(j *chplan.HistogramVectorJoin) error {
	switch {
	case j.AttributesColumn == "":
		return fmt.Errorf("%w: HistogramVectorJoin.AttributesColumn unset", ErrUnsupported)
	case j.MetricNameColumn == "":
		return fmt.Errorf("%w: HistogramVectorJoin.MetricNameColumn unset", ErrUnsupported)
	case j.TimestampColumn == "":
		return fmt.Errorf("%w: HistogramVectorJoin.TimestampColumn unset", ErrUnsupported)
	}
	return nil
}

// histogramVectorJoinRoles resolves the per-side aggregation roles —
// CardManyToOne (`group_left`) → Left is many, Right is one.
// CardOneToMany (`group_right`) → Right is many, Left is one.
// CardOneToOne with an on()/ignoring() match collapses both sides to their
// match keys; under default matching a side collapses only where its
// series can differ in their metric name alone ([defaultMatchRole]).
func histogramVectorJoinRoles(j *chplan.HistogramVectorJoin) (sideRole, sideRole) {
	switch j.Card {
	case chplan.CardManyToOne:
		return roleMany, roleOne
	case chplan.CardOneToMany:
		return roleOne, roleMany
	}
	if len(j.Match.Labels) == 0 && !j.Match.On {
		return defaultMatchRole(j.Match.Names.LeftVaries), defaultMatchRole(j.Match.Names.RightVaries)
	}
	return roleOne, roleOne
}

// histogramVectorJoinFieldCols lists every field the join carries through
// from both sides — MetricName, Attributes (untouched, full), TimeUnix,
// then the nine histogram payload columns. Left/Right are each an
// already-lowered *chplan.HistogramProjection, whose own emitter has
// already normalised ZeroThreshold to a real column (a literal `0.`
// placeholder when the physical schema persists none) — so, unlike
// histogramCompareFieldColumns' conditional (which guards against a RAW,
// possibly-ZeroThreshold-less schema), ZeroThreshold is unconditionally
// present here.
func histogramVectorJoinFieldCols(j *chplan.HistogramVectorJoin) []string {
	return []string{
		j.MetricNameColumn, j.AttributesColumn, j.TimestampColumn,
		chplan.HistogramScaleColumn, chplan.HistogramCountColumn, chplan.HistogramSumColumn,
		chplan.HistogramZeroCountColumn, chplan.HistogramZeroThresholdColumn,
		chplan.HistogramPositiveOffsetColumn, chplan.HistogramPositiveBucketCountsColumn,
		chplan.HistogramNegativeOffsetColumn, chplan.HistogramNegativeBucketCountsColumn,
	}
}

// histogramVectorJoinAlias names the outer SELECT's output column
// carrying side's own value of col — `_hq_L_<col>` / `_hq_R_<col>`.
func histogramVectorJoinAlias(side, col string) string {
	return chplan.JoinSideAlias("_hq", side, col)
}

// histogramVectorJoinSideFrag renders one side of the join as a Frag
// emitting a parenthesised SELECT subquery — a thin wrapper over
// [emitter.histogramFieldsJoinSideFrag] (shared with
// [emitter.histogramFloatVectorJoinHistSideFrag], internal/chsql/
// histogram_float_vector_join.go's own histogram-side arm) binding j's
// own Match/AttributesColumn/TimestampColumn/StepAligned and field list.
func (e *emitter) histogramVectorJoinSideFrag(j *chplan.HistogramVectorJoin, n chplan.Node, side string, role sideRole, guard joinGuardRole, collision *manyCollision) (Frag, error) {
	cols := chplan.SampleColumns{MetricName: j.MetricNameColumn, Attributes: j.AttributesColumn, Timestamp: j.TimestampColumn}
	return e.histogramFieldsJoinSideFrag(j.Match, j.AttributesColumn, j.TimestampColumn, j.StepAligned, histogramVectorJoinFieldCols(j), n, role, guard, sideNames(j.Match, side, cols, n), collision)
}

// histogramFieldsJoinSideFrag renders one "histogram-valued" side of a
// join — every field a *chplan.HistogramProjection input publishes
// (MetricName, Attributes, TimeUnix, the nine fixed Histogram*Column
// fields) — as a Frag emitting a parenthesised SELECT subquery. roleMany
// passes every field of n straight through (no aggregation: a
// HistogramProjection input is already one row per (series, anchor)).
// roleOne collapses to one row per Match-reduced key via `any()` per
// field, counting the distinct series of the key for the same
// duplicate-series guard plain VectorJoin's roleOne carries; guard picks
// the side's guard columns ([joinGuardColumnsFrags]).
//
// Field columns route through the shared `_join_*`-alias-then-outer-
// rename pattern vectorJoinSideFrag documents (breaks CH's alias-chain
// trace through the aggregation subquery, avoiding a false
// ILLEGAL_AGGREGATION) — joinAlias / joinSeriesCountFrag /
// matchKeyGroupExprFrag are reused verbatim from vector_join.go.
//
// Generalised to plain parameters rather than a *chplan.HistogramVectorJoin
// so [chplan.HistogramFloatVectorJoin]'s histogram-valued Left arm
// (histogram_float_vector_join.go, cerberus issue #2342) can reuse the
// identical collapse-and-guard logic for its own on()/ignoring() and
// group_left()/group_right() widening, mirroring how [joinSideFrag] was
// itself generalised from vectorJoinSideFrag for #2339.
//
// names is how the side reads its metric names ([sideNames]) and collision
// the "many" side's result-label-set check ([manyCollision]), nil for every
// other side.
func (e *emitter) histogramFieldsJoinSideFrag(match chplan.VectorMatch, attrsCol, tsCol string, stepAligned bool, cols []string, n chplan.Node, role sideRole, guard joinGuardRole, names joinSideNames, collision *manyCollision) (Frag, error) {
	sub, err := e.subqueryFrag(n)
	if err != nil {
		return nil, err
	}
	inner := NewQuery().From(sub)

	if role == roleMany {
		projs := make([]Frag, 0, len(cols))
		for _, col := range cols {
			projs = append(projs, As(Col(col), joinAlias(col)))
		}
		inner.Select(projs...)
	} else {
		groupFrags := oneGroupFrags(match, attrsCol, names, collision)
		if stepAligned {
			groupFrags = append(groupFrags, Col(tsCol))
		}
		projs := make([]Frag, 0, len(cols)+1)
		for _, col := range cols {
			pick := Call("any", Col(col))
			if col == attrsCol {
				pick = oneAttrsFrag(attrsCol, names, collision, pick)
			}
			projs = append(projs, As(pick, joinAlias(col)))
		}
		inner.Select(append(projs, oneCountFrag(attrsCol, names, collision))...).GroupBy(groupFrags...)
	}
	if matchesOnName(match) {
		// A row's own wire name: a GROUP BY key of a roleOne side, whose
		// match key holds it, and a plain column of the roleMany
		// passthrough.
		inner.Select(As(names.wire, joinWireAlias))
	}

	// The capacity is a hint on a slice Select copies, so no capacity
	// make accepts changes the SQL (histogram_vector_join_mutation_test.go).
	outerProjs := make([]Frag, 0, len(cols)+1)
	for _, col := range cols {
		outerProjs = append(outerProjs, As(Col(joinAlias(col)), col))
	}
	if matchesOnName(match) {
		outerProjs = append(outerProjs, Col(joinWireAlias))
	}
	outerProjs = append(outerProjs, joinGuardColumnsFrags(guard, joinSideCountFrag(role))...)
	outer := NewQuery().Select(outerProjs...).From(inner.Frag())
	return outer.Frag(), nil
}
