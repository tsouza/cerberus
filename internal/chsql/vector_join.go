package chsql

import (
	"fmt"
	"math"
	"slices"

	"github.com/tsouza/cerberus/internal/chplan"
)

// emitVectorJoin renders a PromQL vector-vector binary expression as an
// INNER JOIN of per-series latest samples. The shape depends on the
// `Card` modifier:
//
//   - CardOneToOne (default): both sides aggregate to one row per
//     matching key, each counting the distinct series its key collapses
//     for the duplicate-series guard (see joinGuardRoles). Output
//     Attributes is the left side's label set reduced to
//     the matching labels (on()/ignoring()) per Prometheus resultMetric
//     — see outputMatchSetFrag. With default matching (no on/ignoring)
//     that reduction is a no-op so the full LHS label set survives.
//
//   - CardManyToOne (`group_left(<labels>)`): left side keeps
//     per-series granularity (the "many"); right side aggregates per
//     matching key under the same duplicate-series guard (the "one").
//     Output Attributes = left.Attributes with each Include label
//     replaced by right's value, or deleted where right lacks it — see
//     includeOverlayAttributesFrag.
//
//   - CardOneToMany (`group_right(<labels>)`): mirror of CardManyToOne.
//
// The outer SELECT, each per-side aggregation subquery, and the INNER
// JOIN slot all flow through typed QueryBuilder slots. The bare-alias
// glue (`AS L` / `AS R`) is an emitter-chosen synthetic token spliced
// via verbatim inside aliasedFrag — CH accepts unquoted single-letter
// aliases and the existing fixtures pin that shape.
func (e *emitter) emitVectorJoin(j *chplan.VectorJoin) error {
	if err := e.validateVectorJoinCols(j); err != nil {
		return err
	}

	collision := vectorJoinCollision(j)
	leftRole, rightRole := collisionRoles(j.Card, collision)(vectorJoinRoles(j))
	// group_right — the "many" side is R; the output's representative
	// MetricName + TimeUnix come from there.
	outerSide := vectorJoinOuterSide(j)

	leftGuard, rightGuard := joinGuardRoles(leftRole, rightRole, j.Card)
	if j.RefuseUnpairedDuplicates {
		leftGuard, rightGuard = unpairedGuardRole(leftGuard), unpairedGuardRole(rightGuard)
	}
	leftFrag, err := e.vectorJoinSideFrag(j, j.Left, "L", leftRole, leftGuard, sideCollision(j.Card, "L", collision))
	if err != nil {
		return err
	}
	rightFrag, err := e.rightOperand().vectorJoinSideFrag(j, j.Right, "R", rightRole, rightGuard, sideCollision(j.Card, "R", collision))
	if err != nil {
		return err
	}

	sb := NewQuery().
		Select(
			outputMetricNameFrag(j, outerSide),
			outputAttributesFrag(j),
			// Aliased for the same reason as the Attributes slot in
			// writeOutputAttributes: an unaliased `R.TimeUnix`
			// projection keeps the `R.` qualifier in its output
			// column name, breaking every wrapping SELECT for
			// group_right (outerSide == "R").
			As(qualColFrag(outerSide, j.TimestampColumn), j.TimestampColumn),
			vectorJoinValueExprFrag(j),
		).
		From(aliasedFrag(leftFrag, "L")).
		Join(
			guardedJoinKind(leftGuard, rightGuard),
			aliasedFrag(rightFrag, "R"),
			guardedMatchPredicateFrag(j.Match, j.AttributesColumn, j.TimestampColumn, j.StepAligned, leftGuard, rightGuard),
		)
	// Bare V-V comparison (no `bool` modifier): PromQL's
	// "preserve LHS where comparison holds" rule applies. The Value
	// expression (set by vectorJoinValueExprFrag) already projects
	// `L.Value` for this case, so the pairs the comparison is false for
	// are dropped by the join's WHERE clause. Without the filter the join
	// keeps every matched pair, producing rows whose Value is the LHS even
	// when the comparison would have dropped them in Prometheus.
	//
	// Without `bool` the emit would otherwise project a UInt8 column
	// (CH's `Float64 <cmp> Float64` return type) into Value, which
	// clickhouse-go cannot scan into `*float64` — surfacing as a 502
	// at the compat lane for every plain V-V comparison with `on(...)`.
	var keep Frag
	if isComparisonOp(j.Op) && !j.ReturnBool {
		keep = vectorJoinCompareFilterFrag(j)
	}
	e.filterJoinedPairs(sb, leftGuard, rightGuard, j.Card, keep)
	return e.emitSelect(sb)
}

func (e *emitter) validateVectorJoinCols(j *chplan.VectorJoin) error {
	switch {
	case j.AttributesColumn == "":
		return fmt.Errorf("%w: VectorJoin.AttributesColumn unset", ErrUnsupported)
	case j.MetricNameColumn == "":
		return fmt.Errorf("%w: VectorJoin.MetricNameColumn unset", ErrUnsupported)
	case j.TimestampColumn == "":
		return fmt.Errorf("%w: VectorJoin.TimestampColumn unset", ErrUnsupported)
	case j.ValueColumn == "":
		return fmt.Errorf("%w: VectorJoin.ValueColumn unset", ErrUnsupported)
	}
	return nil
}

// sideRole describes the per-side aggregation shape: "many" keeps
// per-series granularity, "one" collapses to one row per matching key
// with a runtime uniqueness guard.
type sideRole int

const (
	// roleMany keeps per-series granularity: one row per canonical
	// label set, and per metric name where a side's series can differ
	// in it alone (joinSideNames.varies). Used for the "many" side of
	// group_left/right, and for both sides of one-to-one when the
	// matching key is the full Attributes map (uniqueness is then
	// guaranteed by construction).
	roleMany sideRole = iota
	// roleOne collapses to one row per matching key, counting the
	// distinct series it collapses for the duplicate-series guard
	// (joinGuardRole). Used for the
	// "one" side of group_left/right and for both sides of
	// one-to-one when matching is on a subset of labels
	// (on(...) / ignoring(...)) where many-to-many ambiguity is
	// possible. A "many" side whose series can produce one result
	// label set collapses the same way onto that result identity
	// (manyCollision).
	roleOne
)

// vectorJoinRoles resolves the per-side aggregation roles for the join.
//
//   - CardManyToOne (`group_left`)   → L is many, R is one.
//   - CardOneToMany (`group_right`)  → R is many, L is one.
//   - CardOneToOne with subset match → both sides are "one"
//     (uniqueness must be enforced at runtime).
//   - CardOneToOne with full-Attributes match → each side is "many";
//     the per-series aggregation already guarantees one row per
//     matching key, unless the side's series can differ in their metric
//     name alone (defaultMatchRole).
func vectorJoinRoles(j *chplan.VectorJoin) (sideRole, sideRole) {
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

// defaultMatchRole is a side's role under default one-to-one matching:
// roleMany, whose per-series rows are unique on the label set, unless two
// of its series can differ in their metric name alone. Such a side groups
// by the label set, the match key, and counts the series each group holds,
// as roleOne does, so the guard sees the duplicates the name tells apart
// (#4793).
func defaultMatchRole(nameVaries bool) sideRole {
	if nameVaries {
		return roleOne
	}
	return roleMany
}

// vectorJoinSideFrag renders one side of the join as a Frag that emits
// a parenthesised SELECT subquery. roleMany keeps per-series
// granularity (one row per `(MetricName, Attributes)` group). roleOne
// collapses to one row per matching key and counts the distinct series
// it collapses, so the join's duplicate-series guard (joinGuardRole)
// raises Prometheus's "many-to-many matching not allowed" error at CH
// query-execution time rather than returning a silent cross-product.
// guard selects the side's guard columns (joinGuardColumnsFrags).
//
// The per-side aggregation projects its outputs through `_join_*`
// aliases (`_join_MetricName`, `_join_Attributes`, `_join_TimeUnix`,
// `_join_Value`) then an outer subquery renames them back to the
// canonical names. Reason: when the input is already an LWR'd Sample-
// shaped subquery (the post-PR #275 default for instant
// VectorSelectors), CH's analyzer otherwise traces the alias chain
// `TimeUnix → lwr_ts → max(TimeUnix)` through the subquery boundary
// and rejects the per-side aggregation with ILLEGAL_AGGREGATION
// ("max(TimeUnix) AS TimeUnix is found inside another aggregate
// function"). Renaming the per-side aggregates breaks the chain — CH
// sees the inner subquery as having columns named `_join_*` not
// `TimeUnix` / `Value`, so the agg-inside-agg detector doesn't
// misfire. The outer Project renames back so the JOIN's ON clause
// and outer SELECT continue to reference `L.Attributes` / `R.Value`
// naturally.
func (e *emitter) vectorJoinSideFrag(j *chplan.VectorJoin, n chplan.Node, side string, role sideRole, guard joinGuardRole, collision *manyCollision) (Frag, error) {
	return e.joinSideFrag(j.Match, j.MetricNameColumn, j.AttributesColumn, j.TimestampColumn, j.ValueColumn, j.StepAligned, j.ArgAndMaxFusion, vectorJoinSideNeedsName(j, side), n, role, guard, sideNames(j.Match, side, vectorJoinSampleColumns(j), n), collision)
}

// joinSideFrag is vectorJoinSideFrag's body, generalised to plain
// parameters rather than a *chplan.VectorJoin so
// [chplan.HistogramFloatVectorJoin]'s float-valued side (histogram_
// float_vector_join.go, cerberus issue #2339) can reuse the identical,
// already-exercised per-side join logic — the "latest sample" argMax
// pick, the derived-shape / step-aligned branches, and the roleOne
// uniqueness guard — rather than re-deriving a second copy that could
// silently drift from this one. See vectorJoinSideFrag's own former
// doc (now here) for why the `_join_*`-alias-then-outer-rename dance
// exists.
//
// readName makes the side carry its operand's metric name in its
// MetricName column (see [joinMetricNameFrag]); a side whose name the
// join's output never reads leaves it empty.
//
// argAndMaxFusion is [chplan.VectorJoin.ArgAndMaxFusion] (cerberus issue
// #2764); histogram_float_vector_join.go's caller always passes false —
// [chplan.HistogramFloatVectorJoin] carries no such field, so its
// float-valued side stays on the pre-fusion shape, unchanged by this
// feature.
//
// names is how the side reads its series' metric names ([sideNames]) and
// collision the "many" side's result-label-set check ([manyCollision]),
// nil for every other side.
func (e *emitter) joinSideFrag(match chplan.VectorMatch, metricNameCol, attrsCol, tsCol, valCol string, stepAligned, argAndMaxFusion, readName bool, n chplan.Node, role sideRole, guard joinGuardRole, names joinSideNames, collision *manyCollision) (Frag, error) {
	j := &chplan.VectorJoin{
		Match:            match,
		StepAligned:      stepAligned,
		ArgAndMaxFusion:  argAndMaxFusion,
		MetricNameColumn: metricNameCol,
		AttributesColumn: attrsCol,
		TimestampColumn:  tsCol,
		ValueColumn:      valCol,
	}
	sub, err := e.subqueryFrag(n)
	if err != nil {
		return nil, err
	}
	// Range-vector operands (instant rate/irate/increase/delta and
	// aggregations over them) emit a "derived" shape — [group-keys...,
	// Value] — that carries no TimeUnix column, exactly as it carries no
	// MetricName (see joinMetricNameFrag). When such an operand feeds an
	// instant-mode join, the per-side aggregation must NOT read the
	// operand's TimeUnix: max(TimeUnix) / argMax(Value, TimeUnix) would
	// reference a column that does not materialise and ClickHouse fails
	// with code 47 "Unknown expression identifier 'TimeUnix'". Synthesize
	// the join-side timestamp the same way the top-level instant-sample
	// projection does (handler.go wrapWithSampleProjection ->
	// synthesizedAnchor), and collapse the already-unique per-series row
	// with any(Value). StepAligned (range) joins always run over a
	// matrix-shape operand that surfaces anchor_ts AS TimeUnix, so they
	// keep the real-timestamp path.
	derived := !j.StepAligned && !vectorJoinOperandCarriesTimestamp(n, j.TimestampColumn)
	// fuseValueTimestamp gates the argMax(Value, TimeUnix) + max(TimeUnix)
	// -> argAndMax(Value, TimeUnix) collapse (chopt.FeatureArgAndMaxFusion,
	// cerberus issue #2764) onto exactly the non-derived, non-StepAligned
	// "latest sample" shape: roleMany's default switch arm below and
	// roleOne's non-StepAligned else arm are the only two that pair the two
	// aggregates over identical (Value, TimeUnix) arguments today.
	//
	// roleOne's StepAligned arm is EXCLUDED here for a different reason than
	// "out of scope": it has nothing to fuse in the first place. Cerberus
	// issue #2818 originally proposed widening this gate to also fuse
	// roleOne's StepAligned arm, on the premise that its max(TimeUnix) +
	// argMax(Value, TimeUnix) pairing was a fusable duplicate of the
	// instant-mode shape. Investigating that proposal found the opposite: `derived`
	// is false whenever j.StepAligned is true (the `!j.StepAligned &&` guard
	// above), and roleOne's StepAligned GROUP BY already includes
	// TimestampColumn as a key (see groupFrags below) — so every row in a
	// StepAligned roleOne group shares one identical TimeUnix by
	// construction, and max(TimeUnix) over that group is just the group key
	// restated. There is no second aggregate for argAndMax to fuse with; the
	// honest fix is to delete the redundant max(TimeUnix) aggregate and
	// project the GROUP BY key column directly (see the switch below), which
	// this change does. argMaxAs(Value, TimeUnix) stays a real aggregate:
	// it is still picking which Value goes with the (possibly tied)
	// TimeUnix, and the duplicate-series guard judges only Attributes
	// uniqueness — it rejects AFTER aggregation and does not make a
	// genuine TimeUnix tie within one (match-key, anchor) group
	// well-defined beforehand, so argMax's own (CH-documented,
	// non-deterministic-among-ties) tie-break still governs which Value
	// survives a tie.
	fuseValueTimestamp := j.ArgAndMaxFusion && !derived && !j.StepAligned
	nameFrag := joinMetricNameFrag(j, n, readName)
	inner := NewQuery().From(sub)
	if role == roleMany {
		// Step-aligned ("range mode") joins keep TimeUnix in the
		// per-side group key so the per-(series, anchor) row survives
		// instead of being collapsed to one row per series. The
		// selector projects TimeUnix directly (it's a group key,
		// already unique within the group). Instant mode leaves
		// TimeUnix off the GROUP BY and uses max(TimeUnix) to pick
		// the latest LWR sample — byte-stable for the existing
		// fixtures.
		// The arm's series-identity key is Map-valued, so it is
		// canonicalised for the same reason the match key is: an arm
		// whose row stream carries two physical key orders for one
		// logical label set (a merge() scan spanning two tables, a
		// mapUpdate/mapConcat rewrite upstream) would otherwise emit two
		// rows, and the canonicalised ON below then pairs BOTH of them
		// with the other side — a silently duplicated cross-product.
		//
		// A side whose series can differ in their metric name alone keys
		// each row by the name too (names.varies), so two such series stay
		// two rows.
		armKey := canonicalMatchKeyFrag(Col(j.AttributesColumn))
		armAttrs := As(armKey, joinAlias(j.AttributesColumn))
		armKeys := manyArmKeys(armKey, names)
		switch {
		case j.StepAligned:
			inner.Select(
				nameFrag,
				armAttrs,
				As(Col(j.TimestampColumn), joinAlias(j.TimestampColumn)),
				argMaxAs(j.ValueColumn, j.TimestampColumn, joinAlias(j.ValueColumn)),
			).GroupBy(append(armKeys, Col(j.TimestampColumn))...)
		case derived:
			inner.Select(
				nameFrag,
				armAttrs,
				joinTimestampFrag(j),
				aggAnyAs(j.ValueColumn, joinAlias(j.ValueColumn)),
			).GroupBy(armKeys...)
		case fuseValueTimestamp:
			inner.Select(
				nameFrag,
				armAttrs,
				argAndMaxAs(j.ValueColumn, j.TimestampColumn, joinArgAndMaxAlias),
			).GroupBy(armKeys...)
		default:
			inner.Select(
				nameFrag,
				armAttrs,
				aggMaxAs(j.TimestampColumn, joinAlias(j.TimestampColumn)),
				argMaxAs(j.ValueColumn, j.TimestampColumn, joinAlias(j.ValueColumn)),
			).GroupBy(armKeys...)
		}
	} else {
		// "one" side — aggregate by matching key, counting the distinct
		// series the key collapses for the duplicate-series guard. A
		// "many" side under manyCollision aggregates by its result label
		// set instead (oneGroupFrags).
		// argMax(Attributes, TimeUnix) picks one representative series
		// per match key; the guard rejects the group when it holds more
		// than one and the join has an operand to match it against.
		//
		// Step-aligned joins extend the match key with TimeUnix so
		// each (match-key, anchor) gets its own row and the guard
		// judges each anchor on its own rather than the full per-step
		// matrix.
		groupFrags := oneGroupFrags(j.Match, j.AttributesColumn, names, collision)
		if j.StepAligned {
			groupFrags = append(groupFrags, Col(j.TimestampColumn))
		}
		seriesCount := joinSeriesCountFrag(j.AttributesColumn, names)
		// argMax picks the representative label set of a match group by
		// its latest sample (oneAttrsFrag).
		groupAttrs := func(pick Frag) Frag {
			return As(oneAttrsFrag(j.AttributesColumn, collision, pick), joinAlias(j.AttributesColumn))
		}
		switch {
		case j.StepAligned:
			// TimeUnix is already a GROUP BY key here (groupFrags above),
			// so every row in a (match-key, anchor) group shares one
			// identical TimeUnix by construction — max(TimeUnix) over
			// that group would just restate the group key. Select it
			// directly instead of aggregating, matching roleMany's
			// identical StepAligned arm above. argMax(Value, TimeUnix)
			// stays a real aggregate: it still picks which Value goes
			// with that TimeUnix when two rows of the same series are
			// tied on it (see
			// TestVectorJoinRoleOneStepAligned_TiedTimestamp_ChDB).
			inner.Select(
				nameFrag,
				groupAttrs(Call("argMax", canonicalMatchKeyFrag(Col(j.AttributesColumn)), Col(j.TimestampColumn))),
				As(Col(j.TimestampColumn), joinAlias(j.TimestampColumn)),
				argMaxAs(j.ValueColumn, j.TimestampColumn, joinAlias(j.ValueColumn)),
				seriesCount,
			).GroupBy(groupFrags...)
		case derived:
			// Range-vector operand: no TimeUnix to argMax by. The
			// instant operand is already one row per series, so any()
			// picks the representative Attributes/Value and the
			// timestamp is synthesized (see the roleMany note above).
			inner.Select(
				nameFrag,
				groupAttrs(Call("any", canonicalMatchKeyFrag(Col(j.AttributesColumn)))),
				joinTimestampFrag(j),
				aggAnyAs(j.ValueColumn, joinAlias(j.ValueColumn)),
				seriesCount,
			).GroupBy(groupFrags...)
		case fuseValueTimestamp:
			inner.Select(
				nameFrag,
				groupAttrs(Call("argMax", canonicalMatchKeyFrag(Col(j.AttributesColumn)), Col(j.TimestampColumn))),
				argAndMaxAs(j.ValueColumn, j.TimestampColumn, joinArgAndMaxAlias),
				seriesCount,
			).GroupBy(groupFrags...)
		default:
			inner.Select(
				nameFrag,
				groupAttrs(Call("argMax", canonicalMatchKeyFrag(Col(j.AttributesColumn)), Col(j.TimestampColumn))),
				aggMaxAs(j.TimestampColumn, joinAlias(j.TimestampColumn)),
				argMaxAs(j.ValueColumn, j.TimestampColumn, joinAlias(j.ValueColumn)),
				seriesCount,
			).GroupBy(groupFrags...)
		}
	}
	if matchesOnName(match) {
		inner.Select(sideWireColumn(role, names))
	}

	// Outer Project: rename `_join_*` back to canonical column names
	// so the JOIN's ON clause and the outer SELECT reference
	// `L.Attributes` / `R.Value` / etc. directly, and publish the
	// side's duplicate-series guard columns (joinGuardColumnsFrags).
	//
	// When fuseValueTimestamp fused the per-side TimeUnix/Value pair into
	// one argAndMax tuple (joinArgAndMaxAlias), TimestampColumn/ValueColumn
	// are destructured back out via tupleElement instead of renamed
	// directly — argAndMax(arg, val) returns Tuple(arg, val), so element 1
	// is the picked Value and element 2 is the max(TimeUnix) that selected
	// it (see rangeLWRArgAndMaxAlias's identical destructuring in
	// range_lwr.go).
	timestampCol := As(Col(joinAlias(j.TimestampColumn)), j.TimestampColumn)
	valueCol := As(Col(joinAlias(j.ValueColumn)), j.ValueColumn)
	if fuseValueTimestamp {
		valueCol = As(tupleElemFrag(Col(joinArgAndMaxAlias), 1), j.ValueColumn)
		timestampCol = As(tupleElemFrag(Col(joinArgAndMaxAlias), 2), j.TimestampColumn)
	}
	outerCols := []Frag{
		As(Col(joinAlias(j.MetricNameColumn)), j.MetricNameColumn),
		As(Col(joinAlias(j.AttributesColumn)), j.AttributesColumn),
		timestampCol,
		valueCol,
	}
	if matchesOnName(match) {
		outerCols = append(outerCols, Col(joinWireAlias))
	}
	outerCols = append(outerCols, joinGuardColumnsFrags(guard, joinSideCountFrag(role))...)
	outer := NewQuery().Select(outerCols...).From(inner.Frag())
	return outer.Frag(), nil
}

// joinAlias returns the per-side aggregation's internal alias for a
// canonical Sample column. Using a `_join_` prefix keeps the alias
// distinct from any input column name, which is what breaks CH's
// alias-chain trace through the inner aggregation subquery (see the
// vectorJoinSideFrag docstring).
func joinAlias(col string) string {
	return "_join_" + col
}

// joinMetricNameFrag projects the per-side `_join_MetricName` slot. A
// side whose metric name the join's output reads (readName, see
// [vectorJoinSideNeedsName]) carries `any(MetricName)` — the side's group
// holds one series (a side whose series can differ in their name alone
// keys its groups by the name too, joinSideNames), so any() is that
// series' stored name, which the wire spells in the Prometheus grammar.
// Every other side, and an operand of derived shape
// ([chplan.IsDerivedShape]: instant rate/irate/increase/delta, an
// aggregation), projects a constant empty string: the output reads no name
// from it, and a derived operand has no MetricName column to read —
// referencing one is ClickHouse code 47 "Unknown expression identifier".
func joinMetricNameFrag(j *chplan.VectorJoin, n chplan.Node, readName bool) Frag {
	if !readName || chplan.IsDerivedShape(n, vectorJoinSampleColumns(j)) {
		return As(Lit(""), joinAlias(j.MetricNameColumn))
	}
	return As(Call("any", Col(j.MetricNameColumn)), joinAlias(j.MetricNameColumn))
}

// vectorJoinSampleColumns is j's canonical Sample column set.
func vectorJoinSampleColumns(j *chplan.VectorJoin) chplan.SampleColumns {
	return chplan.SampleColumns{
		MetricName: j.MetricNameColumn,
		Attributes: j.AttributesColumn,
		Timestamp:  j.TimestampColumn,
		Value:      j.ValueColumn,
	}
}

// joinTimestampFrag projects a synthesized instant anchor into the
// per-side `_join_TimeUnix` slot for range-vector operands that carry no
// real timestamp column (instant rate/irate/increase/delta and
// aggregations over them). The byte shape `now64(9) -
// toIntervalNanosecond(5000000000)` matches chplan.NowNanoMinusStaleness
// — the same anchor the top-level instant-sample projection
// (api/prom/handler.go synthesizedAnchor) stamps on these derived-shape
// rows — so a V-V binop over rate() carries the identical timestamp it
// would have carried unjoined. It is a scalar constant, so it is
// projected directly rather than wrapped in an aggregate (the per-side
// GROUP BY is Attributes-only and a constant needs no aggregation).
func joinTimestampFrag(j *chplan.VectorJoin) Frag {
	return As(
		Sub(Call("now64", InlineLit(int64(chplan.NanoScale))),
			Call("toIntervalNanosecond", InlineLit(stalenessLookbackNanos))),
		joinAlias(j.TimestampColumn),
	)
}

// stalenessLookbackNanos mirrors chplan's instant-anchor staleness
// lookback (5s in nanoseconds): the synthesized join-side timestamp
// lands 5 seconds before the server clock, matching the top-level
// synthesizedAnchor so a joined rate() row stamps the same instant it
// would unjoined.
const stalenessLookbackNanos = int64(5_000_000_000)

// aggMaxAs returns a Frag for `max(<col>) AS <alias>`.
func aggMaxAs(col, alias string) Frag {
	return As(Call("max", Col(col)), alias)
}

// aggAnyAs returns a Frag for `any(<col>) AS <alias>`. Used on the
// derived-shape (range-vector) join side where the operand is already
// one row per series, so any() picks that single representative without
// needing a TimeUnix to argMax by.
func aggAnyAs(col, alias string) Frag {
	return As(Call("any", Col(col)), alias)
}

// vectorJoinOperandCarriesTimestamp reports whether the join operand n
// projects a real per-row timestamp column named tsCol. It is the
// timestamp-axis counterpart to chplan.IsDerivedShape: RangeWindow /
// RangeWindowGridNative / Aggregate roots emit a [group-keys..., Value]
// derived shape that carries no TimeUnix, while an LWR-style Project
// that names the canonical timestamp output (or any other node) does.
// A Project is canonical-carrying only when one of its projections
// outputs tsCol; otherwise the value-rewrite Project shape (e.g. abs /
// clamp over a RangeWindow) stays derived. Filter / canonical Project
// are transparent and recurse into their input.
func vectorJoinOperandCarriesTimestamp(n chplan.Node, tsCol string) bool {
	switch v := n.(type) {
	case *chplan.RangeWindow:
		// Matrix-shape (OuterRange > 0) surfaces anchor_ts AS TimeUnix;
		// instant-shape carries only [group-keys..., Value].
		return v.OuterRange > 0
	case *chplan.RangeWindowGridNative:
		// Always matrix-shape: explodes the grid and surfaces a per-row
		// anchor_ts under the timestamp column.
		return true
	case *chplan.Aggregate:
		// sum/avg/... by(...) over a range vector projects only the
		// group keys + aggregated Value; no per-row timestamp survives.
		return false
	case *chplan.Filter:
		return vectorJoinOperandCarriesTimestamp(v.Input, tsCol)
	case *chplan.Project:
		for _, p := range v.Projections {
			if chplan.ProjectionOutputsColumn(p, tsCol) {
				return true
			}
		}
		return vectorJoinOperandCarriesTimestamp(v.Input, tsCol)
	}
	// Scan, LWR, and every other canonical-shape node carry TimeUnix.
	return true
}

// argMaxAs returns a Frag for `argMax(<valCol>, <byCol>) AS <alias>`.
func argMaxAs(valCol, byCol, alias string) Frag {
	return As(Call("argMax", Col(valCol), Col(byCol)), alias)
}

// joinArgAndMaxAlias is the per-side aggregation's internal alias for the
// fused argAndMax(Value, TimeUnix) tuple column, emitted in place of the
// separate joinAlias(TimestampColumn) / joinAlias(ValueColumn) columns when
// fuseValueTimestamp is set (chopt.FeatureArgAndMaxFusion, cerberus issue
// #2764). A single package-level constant is sufficient — unlike joinAlias,
// which is per-column, only one side ever needs at most one fused tuple.
const joinArgAndMaxAlias = "_join_argandmax"

// argAndMaxAs returns a Frag for `argAndMax(<valCol>, <byCol>) AS <alias>` —
// the fused form of argMaxAs(valCol, byCol, ...) paired with
// aggMaxAs(byCol, ...), collapsing one aggregate state into two fewer
// per-row comparisons (cerberus issue #2764). argAndMax(arg, val) returns
// Tuple(arg, val); the caller destructures it via tupleElemFrag.
func argAndMaxAs(valCol, byCol, alias string) Frag {
	return As(Call("argAndMax", Col(valCol), Col(byCol)), alias)
}

// joinGuardRole is a join side's part in the duplicate-series guard.
//
// Prometheus's VectorBinop (promql/engine.go) rejects a match group that
// holds two series only where the duplicate could produce output:
//
//   - the "one" side (the right operand for one-to-one and group_left,
//     the left for group_right) is rejected whenever the other operand
//     is non-empty at that step, matched or not; it short-circuits when
//     either operand is empty;
//   - one-to-one's left side is rejected only for a group that matches
//     the right side ("multiple matches for labels");
//   - group_x's "many" side is rejected only for a matched group in which
//     two of its series produce one result label set ("grouping labels
//     must ensure unique matches", manyCollision).
//
// Each counting side therefore counts the series of its group
// (joinSeriesCountAlias) instead of failing on its own. A join whose "one"
// side can hold a duplicate also pairs every other-side row at a step with
// each duplicated one-side group at that step, matched or not, and rejects
// any joined row whose side counts exceed one (duplicateSeriesGuardFrag): a
// duplicate fails the query exactly when the other operand has a row to
// pair it with.
//
// Loki's vectorBinop (pkg/logql/evaluator.go) has the same three checks but
// no short-circuit: it rejects a duplicated "one" side at every step,
// whether or not the other operand is empty there
// ([chplan.VectorJoin.RefuseUnpairedDuplicates], guardOneUnpaired). Such a
// join keeps every row of its "one" side instead of pairing the duplicated
// ones (guardedJoinKind).
type joinGuardRole int

const (
	// guardNone marks both sides of a join no side of which counts: default
	// one-to-one matching of two sides each reading one metric is unique on
	// the full label set by construction, so the join carries no guard
	// columns at all.
	guardNone joinGuardRole = iota
	// guardOne marks the "one" side when it can hold a duplicate: each row
	// flags whether its group is duplicated (joinDuplicateAlias).
	guardOne
	// guardOneUnpaired marks the "one" side in place of guardOne where a
	// duplicate is refused with no other-side row to pair it with. The join
	// is an outer join that keeps every row of this side, so each of its
	// groups reaches the guard.
	guardOneUnpaired
	// guardOther marks the side opposite the "one" side: every row carries
	// the mark (joinMarkAlias) the ON clause pairs with a duplicated group.
	guardOther
	// guardCount marks both sides of a guarded join whose "one" side cannot
	// hold a duplicate: each publishes its series count alone, and the ON
	// clause pairs matching rows only.
	guardCount
)

const (
	// joinSeriesCountAlias is a side's count of distinct series in its
	// row's group, up to two: over its match key for a "one" side, over
	// its result label set for a "many" side under manyCollision, and the
	// literal 1 for every other roleMany side, which keeps one row per
	// series.
	joinSeriesCountAlias = "_join_n"
	// joinDuplicateAlias is the "one" side's duplicate flag: 1 when the
	// row's group holds more than one series, 0 otherwise.
	joinDuplicateAlias = "_join_dup"
	// joinOneAlias is the "one" side's constant 1, the equality `on()`
	// (an empty label match) pairs every row through.
	joinOneAlias = "_join_one"
	// joinMarkAlias is the other side's constant 1; the ON clause pairs
	// it with the one side's duplicate flag, and with joinOneAlias under
	// `on()`.
	joinMarkAlias = "_join_mark"
	// joinWireAlias is a side's Prometheus metric name, published where
	// the ON clause matches `on(__name__)` or a "many" side's result label
	// set holds the name (publishesWire).
	joinWireAlias = "_join_wire"
)

// joinSingleSeries is a roleMany side's series count and the duplicate
// threshold: a group holding more than one series is a duplicate.
var joinSingleSeries = InlineLit(int64(1))

// joinGuardRoles assigns the guard roles from the per-side aggregation
// roles. The "one" side is the left operand for group_right and the right
// operand otherwise. When it is roleOne the join pairs duplicated groups
// through the ON clause (guardOne / guardOther); when only the other side
// counts — one-to-one's left operand whose names vary — both sides publish
// their counts alone (guardCount); with no counting side there is no
// guard.
func joinGuardRoles(leftRole, rightRole sideRole, card chplan.VectorCard) (joinGuardRole, joinGuardRole) {
	oneIsLeft := card == chplan.CardOneToMany
	oneRole := rightRole
	if oneIsLeft {
		oneRole = leftRole
	}
	switch {
	case oneRole == roleOne && oneIsLeft:
		return guardOne, guardOther
	case oneRole == roleOne:
		return guardOther, guardOne
	case leftRole == roleOne || rightRole == roleOne:
		return guardCount, guardCount
	}
	return guardNone, guardNone
}

// unpairedGuardRole is guard for a join that refuses a duplicate no
// other-side row pairs with: guardOneUnpaired in place of guardOne, any
// other role unchanged.
func unpairedGuardRole(guard joinGuardRole) joinGuardRole {
	if guard == guardOne {
		return guardOneUnpaired
	}
	return guard
}

// keepsOneSide reports whether a join with these guard roles keeps every
// row of its "one" side (guardOneUnpaired on a side).
func keepsOneSide(leftGuard, rightGuard joinGuardRole) bool {
	return leftGuard == guardOneUnpaired || rightGuard == guardOneUnpaired
}

// guardedJoinKind is the kind of a join with these guard roles: the outer
// join that keeps the guardOneUnpaired side's rows, and an INNER JOIN
// otherwise.
//
// Keeping the side is what makes its check certain. ClickHouse ends an
// INNER JOIN without reading one input when the other is empty, so a check
// on that input's rows would not run.
func guardedJoinKind(leftGuard, rightGuard joinGuardRole) JoinKind {
	if !keepsOneSide(leftGuard, rightGuard) {
		return InnerJoin
	}
	if one, _ := oneSide(leftGuard); one == "L" {
		return LeftJoin
	}
	return RightJoin
}

// oneSide returns the aliases of a join's "one" side and of the side
// opposite it, given that a side is guardOne or guardOneUnpaired.
func oneSide(leftGuard joinGuardRole) (one, other string) {
	if leftGuard == guardOne || leftGuard == guardOneUnpaired {
		return "L", "R"
	}
	return "R", "L"
}

// pairsDuplicates reports whether a join with these guard roles pairs a
// duplicated "one" group with every other-side row (guardOne on a side).
func pairsDuplicates(leftGuard, rightGuard joinGuardRole) bool {
	return leftGuard == guardOne || rightGuard == guardOne
}

// joinSeriesCountFrag is roleOne's inner aggregate counting the distinct
// series its group collapses, up to the one past a single series the guard
// reads: uniqUpTo(1) answers 0, 1 or 2, in a state of two hashes where
// uniqExact would keep a hash set per group. The label set is
// canonicalised (canonicalMatchKeyFrag): two deliveries of one series
// under different physical key orders are one series, not a duplicate. A
// side whose series can differ in their metric name alone counts the name
// too: two series that differ only in it are two members of the group
// (#4793).
//
// A "many" side under manyCollision counts its result-identity groups the
// same way. Under the collision shortcut the rows of such a group that
// carry no include label all hold the group key as their label set, one
// series, and every row carrying one differs from the key in that label,
// so the distinct label sets are the group's distinct series.
func joinSeriesCountFrag(attrsCol string, names joinSideNames) Frag {
	identity := canonicalMatchKeyFrag(Col(attrsCol))
	if names.varies {
		identity = Tuple(names.wire, identity)
	}
	return As(Parametric("uniqUpTo", []Frag{joinSingleSeries}, identity), joinSeriesCountAlias)
}

// joinSideCountFrag is the series count a side publishes
// (joinSeriesCountAlias) from its inner query: roleOne's own count, or the
// literal 1 of a roleMany side, which keeps one row per series.
func joinSideCountFrag(role sideRole) Frag {
	if role == roleOne {
		return Col(joinSeriesCountAlias)
	}
	return joinSingleSeries
}

// joinGuardColumnsFrags returns the guard columns a side's outer
// projection publishes: its series count (count), then the "one" side's
// duplicate flag and constant, or the other side's mark.
func joinGuardColumnsFrags(guard joinGuardRole, count Frag) []Frag {
	if guard == guardNone {
		return nil
	}
	cols := []Frag{As(count, joinSeriesCountAlias)}
	switch guard {
	case guardOne:
		cols = append(
			cols,
			As(Gt(Col(joinSeriesCountAlias), joinSingleSeries), joinDuplicateAlias),
			As(joinSingleSeries, joinOneAlias),
		)
	case guardOneUnpaired:
		cols = append(cols, As(joinSingleSeries, joinOneAlias))
	case guardOther:
		cols = append(cols, As(joinSingleSeries, joinMarkAlias))
	}
	return cols
}

// guardedMatchPredicateFrag returns a join's ON clause. Unless a side
// is guardOne or guardOneUnpaired it is vectorMatchPredicateFrag unchanged.
// A join that pairs duplicates (pairsDuplicates) ORs two disjuncts:
//
//	(<match> [AND L.ts = R.ts])
//	OR (<other>._join_mark = <one>._join_dup [AND L.ts = R.ts])
//
// The first pairs matching rows. The second pairs every other-side row
// with each duplicated one-side group at the same step, so a duplicated
// group reaches the guard whenever the other operand is non-empty there; a
// group holding one series (flag 0) never satisfies it. ClickHouse
// requires an equality between the two tables in every disjunct, so
// `on()`, whose label match is empty, matches through
// `<other>._join_mark = <one>._join_one` instead.
//
// A guardOneUnpaired side's duplicated groups reach the guard unpaired
// (guardedJoinKind), so its join's ON clause is the first disjunct alone.
func guardedMatchPredicateFrag(m chplan.VectorMatch, attrsCol, tsCol string, stepAligned bool, leftGuard, rightGuard joinGuardRole) Frag {
	pairs := pairsDuplicates(leftGuard, rightGuard)
	if !pairs && !keepsOneSide(leftGuard, rightGuard) {
		return vectorMatchPredicateFrag(m, attrsCol, tsCol, stepAligned)
	}
	one, other := oneSide(leftGuard)
	mark := qualColFrag(other, joinMarkAlias)
	matched := []Frag{Eq(mark, qualColFrag(one, joinOneAlias))}
	if len(m.Labels) > 0 || !m.On {
		matched = []Frag{matchKeyPredicateFrag(m, attrsCol)}
	}
	duplicated := []Frag{Eq(mark, qualColFrag(one, joinDuplicateAlias))}
	if stepAligned {
		sameStep := Eq(qualColFrag("L", tsCol), qualColFrag("R", tsCol))
		matched = append(matched, sameStep)
		duplicated = append(duplicated, sameStep)
	}
	if !pairs {
		return And(matched...)
	}
	return Or(Paren(And(matched...)), Paren(And(duplicated...)))
}

// duplicateSeriesGuardFrag returns the guarded join's WHERE clause, one
// conjunct. When the "one" side pairs duplicates (guardOne) it checks that
// side first, as Prometheus checks the "one" operand before it matches the
// other:
//
//	throwIf(<other>._join_n + throwIf(<one>._join_n > 1, '<ManyToManyMatchMessage>') > 1, '<other side's message>') = 0
//
// naming ManyToManyMatchLeftMessage instead when the "one" side is the left
// operand. Where no side pairs duplicates, only the counting side can exceed
// one:
//
//	throwIf(greatest(L._join_n, R._join_n) > 1, '<other side's message>') = 0
//
// A join that keeps every row of its "one" side (guardOneUnpaired) also
// holds the rows no other-side row pairs with, whose other-side count is
// ClickHouse's default, 0. The clause checks them and then drops them, in
// the same single conjunct:
//
//	throwIf(<paired> + throwIf(<one>._join_n > 1, '<…>') > 1, '<…>') < <paired>
//
// where <paired> is ifNull(<other>._join_n, 0). A deployment's
// join_use_nulls=1 fills the count with NULL instead of 0, and ClickHouse
// turns an outer join into an INNER JOIN when the WHERE clause cannot hold
// over the fill values: arithmetic on NULL never does. Over 0 the clause
// still depends on the "one" side's throwIf, so the join keeps its kind.
//
// keep, when not nil, is a filtering comparison's condition on the pair,
// and joins the same single conjunct (keptPairFrag): `= 0` becomes
// `< <keep>`, and <paired> becomes <paired> times keep.
//
// The other side's message is MultipleMatchesMessage for one-to-one
// matching and GroupingLabelsMessage for group_x (otherSideMessage). A
// joined row whose side count exceeds one is a duplicated group with a row
// to pair it with — a matching pair, or a duplicated one-side group paired
// with any other-side row at its step — so the query fails exactly where
// Prometheus's does (see joinGuardRole).
//
// The "one" side's check is an operand of the other side's: the outer
// throwIf reads the inner one's result (0 whenever it does not raise), so
// ClickHouse evaluates the inner check, and raises its message, before the
// outer one can. The clause reads both sides' counts in its single
// conjunct, so ClickHouse cannot push it below the JOIN onto one side,
// where it would see every duplicated group whether or not the other side
// has rows. It is one comparison rather than an AND of two: the analyzer
// hashes each comparison that reads a joined column, a hash that covers the
// column's whole operand subquery (chopt's
// vector_join_analyzer_rewrites_off), and the nesting reads both sides
// without the greatest/least wrappers an AND of two needs to keep each of
// its conjuncts above the JOIN. It is a WHERE clause, not a SELECT column,
// because ClickHouse prunes a SELECT-list expression nothing reads, throwIf
// side effect included.
//
// The messages are inlined rather than bound as a positional `?` because
// ClickHouse requires `throwIf`'s message to be a compile-time constant.
func duplicateSeriesGuardFrag(leftGuard, rightGuard joinGuardRole, card chplan.VectorCard, keep Frag) Frag {
	other := otherSideMessage(card)
	keeps := keepsOneSide(leftGuard, rightGuard)
	if !keeps && !pairsDuplicates(leftGuard, rightGuard) {
		counts := Call("greatest", qualColFrag("L", joinSeriesCountAlias), qualColFrag("R", joinSeriesCountAlias))
		return keptPairFrag(seriesCountCheckFrag(counts, other), keep)
	}
	oneAlias, otherAlias := oneSide(leftGuard)
	oneMessage := chplan.ManyToManyMatchMessage
	if oneAlias == "L" {
		oneMessage = chplan.ManyToManyMatchLeftMessage
	}
	oneCheck := seriesCountCheckFrag(qualColFrag(oneAlias, joinSeriesCountAlias), oneMessage)
	otherCount := qualColFrag(otherAlias, joinSeriesCountAlias)
	if keeps {
		paired := Call("ifNull", otherCount, InlineLit(int64(0)))
		check := seriesCountCheckFrag(Add(paired, oneCheck), other)
		if keep != nil {
			paired = Mul(paired, Call("ifNull", keep, InlineLit(int64(0))))
		}
		return Lt(check, paired)
	}
	return keptPairFrag(seriesCountCheckFrag(Add(otherCount, oneCheck), other), keep)
}

// keptPairFrag is the condition a joined pair passes when check does not
// raise and keep, a comparison answering 0 or 1, holds: `<check> < <keep>`,
// or `<check> = 0` where every pair is kept. check answers 0 or raises, so
// the comparison reads as the conjunction of the two. It is one function call
// over both operands, which ClickHouse evaluates both of; the conjuncts of an
// AND it may reorder, skip, or move into the join.
func keptPairFrag(check, keep Frag) Frag {
	if keep == nil {
		return Eq(check, InlineLit(int64(0)))
	}
	return Lt(check, keep)
}

// joinResultBarrier is the LIMIT of a guarded join's SELECT, which no result
// reaches.
const joinResultBarrier = math.MaxInt64

// joinResultBarrierKey is the one LIMIT BY key every row of a guarded join's
// result shares. It is a string because ClickHouse reads an integer literal
// there as the position of a SELECT column.
const joinResultBarrierKey = ""

// filterJoinedPairs gives sb, a vector join under these guard roles, its
// WHERE clause: the duplicate-series guard (duplicateSeriesGuardFrag) and the
// pairs keep holds for (nil keeps every pair).
//
// A guarded join also gets the joinResultBarrier LIMIT. ClickHouse moves a
// filter of an enclosing SELECT (a comparison with a scalar, a set operation's
// or a further join's match keys) below this one and, where it reads one
// side's columns, below the JOIN. It would then drop the rows a duplicated
// group pairs with, and the guard with them, where Prometheus evaluates the
// whole operand first. A filter does not commute with a LIMIT, so none passes
// it; a LIMIT that is never reached costs a row count per block.
//
// Under another join's right operand it is a LIMIT BY one key. ClickHouse
// reads a plain LIMIT as a row estimate, takes the operand for the larger
// one, and builds the hash table from the left operand where it knows that
// one's size; when the left operand is empty it then never reads the right
// one, and the guard never runs. A LIMIT BY has no estimate, so the right
// operand is the one the hash table is built from. It also merges the join's
// streams into one, which costs time and memory, so no other join has it.
func (e *emitter) filterJoinedPairs(sb *QueryBuilder, leftGuard, rightGuard joinGuardRole, card chplan.VectorCard, keep Frag) {
	if leftGuard == guardNone {
		if keep != nil {
			sb.Where(keep)
		}
		return
	}
	sb.Where(duplicateSeriesGuardFrag(leftGuard, rightGuard, card, keep)).Limit(joinResultBarrier)
	if e.inRightOperand {
		sb.LimitBy(InlineLit(joinResultBarrierKey))
	}
}

// rightOperand is an emitter for a vector join's right operand, which
// filterJoinedPairs tells from the rest of the statement.
func (e *emitter) rightOperand() *emitter {
	right := e.sub()
	right.inRightOperand = true
	return right
}

// seriesCountCheckFrag is `throwIf(<count> > 1, '<message>')`: 0 unless it
// raises.
func seriesCountCheckFrag(count Frag, message string) Frag {
	return Call("throwIf", Gt(count, joinSingleSeries), InlineLit(message))
}

// otherSideMessage is the reference's error for a duplicate on the side
// opposite the "one" operand: one-to-one's left operand matching twice, or
// a group_x "many" operand producing one result label set twice.
func otherSideMessage(card chplan.VectorCard) string {
	if card == chplan.CardOneToOne {
		return chplan.MultipleMatchesMessage
	}
	return chplan.GroupingLabelsMessage
}

// joinSideNames is how one side of a join reads its series' metric names.
type joinSideNames struct {
	// wire computes a row's Prometheus metric name; nil when the side
	// reads none.
	wire Frag
	// varies reports whether two series of the side can differ in their
	// metric name alone, which then belongs to each series' identity.
	varies bool
}

// sideNames returns how side ("L" or "R") of a join under m, operand n,
// reads its metric names: through m.Names.Wire when its series can differ
// in their name alone or the match is `on(__name__)`, and not at all
// otherwise. A join whose lowering set no wire expression matches
// `on(__name__)` on the stored name column, as a set operator does
// (setOpMatchKeyFrag). An
// operand of derived shape ([chplan.IsDerivedShape]) carries no metric
// name column: its rows all read the empty name.
func sideNames(m chplan.VectorMatch, side string, cols chplan.SampleColumns, n chplan.Node) joinSideNames {
	varies := m.Names.LeftVaries
	if side == "R" {
		varies = m.Names.RightVaries
	}
	if !varies && !matchesOnName(m) {
		return joinSideNames{}
	}
	if chplan.IsDerivedShape(n, cols) {
		return joinSideNames{wire: Lit("")}
	}
	if m.Names.Wire == nil {
		return joinSideNames{wire: Col(cols.MetricName), varies: varies}
	}
	wire := m.Names.Wire
	return joinSideNames{wire: func(b *Builder) { _ = b.Expr(wire) }, varies: varies}
}

// matchesOnName reports whether m matches on the metric name:
// `on(__name__, ...)`.
func matchesOnName(m chplan.VectorMatch) bool {
	return m.On && slices.Contains(m.Labels, metricNameLabel)
}

// labelsWithoutName returns labels without `__name__`, which no label set
// of the Attributes map holds.
func labelsWithoutName(labels []string) []string {
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		if l != metricNameLabel {
			out = append(out, l)
		}
	}
	return out
}

// matchKeyGroupFrags returns the GROUP BY keys that collapse rows onto
// one match key: matchKeyGroupExprFrag's, led by the side's wire name
// (wire) for `on(__name__, ...)`, which matches on it beside the other
// listed labels.
func matchKeyGroupFrags(m chplan.VectorMatch, attrsCol string, wire Frag) []Frag {
	if !matchesOnName(m) {
		return []Frag{matchKeyGroupExprFrag(m, attrsCol)}
	}
	rest := labelsWithoutName(m.Labels)
	if len(rest) == 0 {
		return []Frag{wire}
	}
	return []Frag{wire, matchKeyGroupExprFrag(chplan.VectorMatch{Labels: rest, On: true}, attrsCol)}
}

// sideWireColumn is an aggregating side's inner wire-name column for an
// `on(__name__)` match: a GROUP BY key of a roleOne side (its match key
// holds the name) and of a roleMany side whose names vary, any() of it on
// any other roleMany side.
func sideWireColumn(role sideRole, names joinSideNames) Frag {
	if role == roleOne || names.varies {
		return As(names.wire, joinWireAlias)
	}
	return As(Call("any", names.wire), joinWireAlias)
}

// manyArmKeys are a roleMany side's per-series GROUP BY keys: its
// canonical label set armKey, and its wire name where its series can
// differ in their name alone.
func manyArmKeys(armKey Frag, names joinSideNames) []Frag {
	if names.varies {
		return []Frag{armKey, names.wire}
	}
	return []Frag{armKey}
}

// oneAttrsFrag is a roleOne side's representative label set: pick for a
// match group, or any() of its rows' labels for a group under manyCollision
// (manyCollision.attrsFrag), which holds one series wherever it survives
// the guard and the join.
func oneAttrsFrag(attrsCol string, collision *manyCollision, pick Frag) Frag {
	if collision != nil {
		return collision.attrsFrag(attrsCol)
	}
	return pick
}

// manyCollision is a group_x "many" side's check that two of its series in
// one match group produce one result label set (#4802). Prometheus's
// resultMetric starts from the "many" series' labels, deletes the metric
// name when the operation drops it, and sets each include label from the
// "one" series or deletes it. The "one" series is the same for every row
// of a match group, so two "many" series of one group collide exactly when
// they agree on every label but the include labels and, where it survives
// unchanged, the metric name.
//
// Such a side is aggregated by that result identity, as a "one" side is by
// its match key, counting the distinct series each group holds
// (joinSeriesCountFrag): a group holding one series is that series' own
// row, and a group holding two is a collision the guard rejects wherever
// the other operand pairs with it, which is where Prometheus rejects it.
type manyCollision struct {
	// include are the group_x include labels other than `__name__`.
	include []string
	// nameInIdentity: the side's names vary and the result label set keeps
	// each series' own name.
	nameInIdentity bool
}

// shortcut reports whether the side's rows that carry none of the include
// labels can skip the result-identity work: such a row's result identity
// is its own label set (and name, where the result keeps it), so the rows
// of one group lacking every include label are one series. A side whose
// names vary under a result that drops them has no such rows: two of them
// can differ in the name alone.
func (c *manyCollision) shortcut(names joinSideNames) bool {
	return len(c.include) > 0 && (c.nameInIdentity || !names.varies)
}

// carriesIncludeFrag holds for a row carrying an include label.
func (c *manyCollision) carriesIncludeFrag(attrsCol string) Frag {
	carries := make([]Frag, len(c.include))
	for i, l := range c.include {
		carries[i] = Call("mapContains", Col(attrsCol), Lit(l))
	}
	if len(carries) == 1 {
		return carries[0]
	}
	return Paren(Or(carries...))
}

// reducedLabelsFrag is a row's labels but the include labels: computed for
// the rows carrying one under the shortcut, the row's own canonical label
// set for every other row.
func (c *manyCollision) reducedLabelsFrag(attrsCol string, names joinSideNames) Frag {
	labels := canonicalMatchKeyFrag(Col(attrsCol))
	if len(c.include) == 0 {
		return labels
	}
	reduced := canonicalMatchKeyFrag(func(b *Builder) { b.MapFilterExcept(attrsCol, c.include...) })
	if !c.shortcut(names) {
		return reduced
	}
	return Call("if", c.carriesIncludeFrag(attrsCol), reduced, labels)
}

// groupFrags are the GROUP BY keys of a side under the collision check:
// its labels but the include labels (reducedLabelsFrag), its wire name
// when the result keeps it, and its match key where those do not already
// determine it.
func (c *manyCollision) groupFrags(m chplan.VectorMatch, attrsCol string, names joinSideNames) []Frag {
	keys := []Frag{c.reducedLabelsFrag(attrsCol, names)}
	if c.nameInIdentity {
		keys = append(keys, names.wire)
	}
	if c.determinesMatchKey(m) {
		return keys
	}
	return append(matchKeyGroupFrags(m, attrsCol, names.wire), keys...)
}

// attrsFrag is a group's representative label set: any() of its rows'
// labels. Wherever the group holds more than one series, the guard rejects
// it or the join drops it, so the label set any() picks is the one series'
// own.
func (c *manyCollision) attrsFrag(attrsCol string) Frag {
	return Call("any", canonicalMatchKeyFrag(Col(attrsCol)))
}

// determinesMatchKey reports whether the result identity alone determines
// the match key: on(labels) reads only labels the include list leaves in
// place (and the wire name only where the identity holds it); ignoring
// and default matching read every label outside a list the include list
// stays within.
func (c *manyCollision) determinesMatchKey(m chplan.VectorMatch) bool {
	if matchesOnName(m) && !c.nameInIdentity {
		return false
	}
	if m.On {
		for _, l := range labelsWithoutName(m.Labels) {
			if slices.Contains(c.include, l) {
				return false
			}
		}
		return true
	}
	for _, l := range c.include {
		if !slices.Contains(m.Labels, l) {
			return false
		}
	}
	return true
}

// oneGroupFrags are a roleOne side's GROUP BY keys: its result identity
// under a manyCollision, its match key otherwise.
func oneGroupFrags(m chplan.VectorMatch, attrsCol string, names joinSideNames, collision *manyCollision) []Frag {
	if collision != nil {
		return collision.groupFrags(m, attrsCol, names)
	}
	return matchKeyGroupFrags(m, attrsCol, names.wire)
}

// collisionRoles returns a function mapping the join's per-side roles to
// the roles with its "many" side aggregated by result identity
// (roleOne) where collision applies.
func collisionRoles(card chplan.VectorCard, collision *manyCollision) func(left, right sideRole) (sideRole, sideRole) {
	return func(left, right sideRole) (sideRole, sideRole) {
		if collision == nil {
			return left, right
		}
		if card == chplan.CardOneToMany {
			return left, roleOne
		}
		return roleOne, right
	}
}

// newManyCollision returns the manyCollision of a group_x join with
// include labels include, whose "many" side's names vary (manyVaries) and
// whose result drops the "many" side's name (dropsName), or nil when no two
// of its series can collide: their label sets differ in some label that is
// neither an include label nor, when it is overwritten, the metric name.
func newManyCollision(card chplan.VectorCard, include []string, manyVaries, dropsName bool) *manyCollision {
	if card == chplan.CardOneToOne {
		return nil
	}
	labels := labelsWithoutName(include)
	nameOverwritten := len(labels) < len(include)
	nameInIdentity := manyVaries && !dropsName && !nameOverwritten
	if len(labels) == 0 && (!manyVaries || nameInIdentity) {
		return nil
	}
	return &manyCollision{include: labels, nameInIdentity: nameInIdentity}
}

// vectorJoinCollision is j's manyCollision, nil where none applies.
func vectorJoinCollision(j *chplan.VectorJoin) *manyCollision {
	return newManyCollision(j.Card, j.Include, manySideVaries(j.Match.Names, j.Card), vectorJoinDropsName(j))
}

// manySideVaries reports whether the series of a join's "many" side —
// Right under CardOneToMany, Left otherwise — can differ in their metric
// name alone.
func manySideVaries(names chplan.MatchNames, card chplan.VectorCard) bool {
	if card == chplan.CardOneToMany {
		return names.RightVaries
	}
	return names.LeftVaries
}

// sideCollision is collision for side when it is card's "many" side, and
// nil for the other side.
func sideCollision(card chplan.VectorCard, side string, collision *manyCollision) *manyCollision {
	many := "L"
	if card == chplan.CardOneToMany {
		many = "R"
	}
	if side != many {
		return nil
	}
	return collision
}

// setOpMatchKeyFrags returns the key a vector set operator matches
// on: the set-op label signature alone in instant mode, extended with the
// evaluation-timestamp column in range mode, where every arm
// projects the shared grid anchor under that name.
func setOpMatchKeyFrags(m chplan.VectorMatch, metricNameCol, attrsCol, tsCol string, stepAligned bool) []Frag {
	keys := []Frag{setOpMatchKeyFrag(m, metricNameCol, attrsCol)}
	if stepAligned {
		keys = append(keys, Col(tsCol))
	}
	return keys
}

func setOpMatchKeyFrag(m chplan.VectorMatch, metricNameCol, attrsCol string) Frag {
	labels := make([]string, 0, len(m.Labels))
	matchMetricName := false
	for _, label := range m.Labels {
		if label == metricNameLabel {
			matchMetricName = m.On
			continue
		}
		labels = append(labels, label)
	}

	attrsMatch := matchKeyGroupExprFrag(chplan.VectorMatch{Labels: labels, On: m.On}, attrsCol)
	if !matchMetricName {
		return attrsMatch
	}
	if m.On && len(labels) == 0 {
		return Col(metricNameCol)
	}
	return Call("tuple", Col(metricNameCol), attrsMatch)
}

// canonicalMatchKeyFrag wraps a Map-valued match key in the canonical
// key-order function.
//
// A CH Map compares and groups positionally over its (keys, values)
// arrays, so two logically identical label sets stored in different key
// orders are unequal; the wrap makes the key compare by label set. It is
// order-only and idempotent, so it can never merge two genuinely
// different label sets.
//
// It renders through [CanonicalMap], the same shape the plan IR's
// canonical key ([chplan.CanonicalAttributesExpr]) and the Loki metadata
// Frags emit, so a spilled GROUP BY over this key reads back on every
// supported server and this site cannot drift onto a different shape
// while the IR keeps believing the map is canonical.
func canonicalMatchKeyFrag(key Frag) Frag { return CanonicalMap(key) }

// matchKeyGroupExprFrag returns a Frag for the GROUP BY expression
// that collapses rows onto a single matching key. For default matching
// (full Attributes) this is the Attributes column; for on(labels)
// it's `mapFilter((k, v) -> k IN (...), Attributes)`; for
// ignoring(labels) it's the complementary mapFilter. Each of those is
// Map-valued, so each is canonicalised — see canonicalMatchKeyFrag.
func matchKeyGroupExprFrag(m chplan.VectorMatch, attrsCol string) Frag {
	if len(m.Labels) == 0 && !m.On {
		return canonicalMatchKeyFrag(Col(attrsCol))
	}
	if m.On && len(m.Labels) == 0 {
		// on() with no labels - group everything onto a single
		// match-key. CH doesn't allow an empty IN list, so emit a
		// constant tuple. Not a Map: nothing to canonicalise.
		return Call("tuple")
	}
	if m.On {
		// mapFilter((k, v) -> k IN (?, ?, …), Attributes) — keep only
		// the on(...) labels.
		lbls := make([]Frag, len(m.Labels))
		for i, lbl := range m.Labels {
			lbls[i] = Lit(lbl)
		}
		return canonicalMatchKeyFrag(Call(
			"mapFilter",
			Lambda2("k", "v", In(BareIdent("k"), lbls...)),
			Col(attrsCol),
		))
	}
	// ignoring(...) — the complementary mapFilter. MapFilterExcept is a
	// Builder helper that renders `mapFilter((k, v) -> NOT (k IN (…)), col)`.
	return canonicalMatchKeyFrag(func(b *Builder) { b.MapFilterExcept(attrsCol, m.Labels...) })
}

// outputMatchSetFrag returns a Frag for the qualified output Attributes
// of a CardOneToOne join, reduced to the matching label set per
// Prometheus's `resultMetric` (promql/engine.go):
//
//	if matching.Card == parser.CardOneToOne {
//	    if matching.On { enh.lb.Keep(matching.MatchingLabels...) }
//	    else           { enh.lb.Del(matching.MatchingLabels...) }
//	}
//
// This reduction is gated only on the cardinality being one-to-one - it
// runs for arithmetic, bool-comparison, AND bare-comparison ops alike.
// The op only governs `__name__` (shouldDropMetricName), handled
// separately by outputMetricNameFrag/vectorJoinDropsName. The shapes:
//
//   - default matching (Labels empty, On false): full Attributes,
//     unchanged - Del() of nothing drops nothing.
//   - on(labels): mapFilter((k, v) -> k IN (...), Attributes) - keep
//     only the on(...) labels (Keep()).
//   - on() with no labels: an empty map (Keep() with no labels) - the
//     constant-false mapFilter preserves the Map(String, String) type
//     while yielding {}.
//   - ignoring(labels): the complementary mapFilter - drop the ignored
//     labels (Del()).
//   - ignoring() with no labels: full Attributes, unchanged - Del() of
//     nothing.
//
// `side` is the bare L / R qualifier the output projection reads from
// (always "L" for one-to-one).
func outputMatchSetFrag(m chplan.VectorMatch, side, attrsCol string) Frag {
	qual := qualColFrag(side, attrsCol)
	if len(m.Labels) == 0 {
		if m.On {
			// on() - Keep() with no labels yields an empty map. A
			// constant-false predicate keeps the Map(String, String)
			// type so wrapping SELECTs still see a map column.
			return Call(
				"mapFilter",
				Lambda2("k", "v", InlineLit(int64(0))),
				qual,
			)
		}
		// default matching or ignoring() - no labels to drop.
		return qual
	}
	if m.On {
		lbls := make([]Frag, len(m.Labels))
		for i, lbl := range m.Labels {
			lbls[i] = Lit(lbl)
		}
		return Call(
			"mapFilter",
			Lambda2("k", "v", In(BareIdent("k"), lbls...)),
			qual,
		)
	}
	// ignoring(labels) - drop the ignored labels via the complementary
	// mapFilter.
	lbls := make([]Frag, len(m.Labels))
	for i, lbl := range m.Labels {
		lbls[i] = Lit(lbl)
	}
	return Call(
		"mapFilter",
		Lambda2("k", "v", Not(Paren(In(BareIdent("k"), lbls...)))),
		qual,
	)
}

// outputAttributesFrag returns a Frag for the output Attributes
// expression. For CardOneToOne the output is the LHS Attributes reduced
// to the matching label set (on()/ignoring()), matching Prometheus's
// `resultMetric` Keep/Del logic — see outputMatchSetFrag. For
// group_left(<labels>) the output takes the named labels from the "one"
// side over the "many" side's full Attributes (includeOverlayAttributesFrag);
// group_right mirrors with roles swapped. The
// CardOneToOne reduction does NOT apply to group_left/right - Prometheus
// skips the Keep/Del block for those cards, keeping the many side's full
// labels (then overlaying Include).
//
// When no Include labels are present (bare `group_left` without an
// explicit label list, which is uncommon but parser-legal), the
// "many" side's Attributes flows through unchanged - this matches
// Prometheus's behaviour where bare group_left/right copies nothing
// beyond the matching key.
func outputAttributesFrag(j *chplan.VectorJoin) Frag {
	attrs := j.AttributesColumn
	manySide := ""
	switch j.Card {
	case chplan.CardManyToOne:
		manySide = "L"
	case chplan.CardOneToMany:
		manySide = "R"
	}
	if manySide == "" {
		// CardOneToOne — output is the LHS Attributes reduced to the
		// matching label set per Prometheus resultMetric. The explicit
		// `AS Attributes` alias re-canonicalises the column name.
		return As(outputMatchSetFrag(j.Match, "L", attrs), attrs)
	}
	if len(j.Include) == 0 {
		// Bare group_left/right (no Include labels) - output is the
		// "many" side's full Attributes (L for ManyToOne, R for
		// OneToMany). The CardOneToOne Keep/Del reduction does NOT
		// apply here (Prometheus skips it for group_x). The explicit
		// `AS Attributes` alias is load-bearing for the R side:
		// ClickHouse keeps the `R.` qualifier in the output column name
		// of an unaliased right-table projection (the left side
		// collapses to the bare column name), so without the alias
		// every wrapping SELECT fails with "Unknown expression
		// identifier 'Attributes'" - the group_right bug the
		// showcase-promql sweep surfaced.
		return As(qualColFrag(manySide, attrs), attrs)
	}

	// group_left/right with Include labels — the "one" side's include
	// labels replace the "many" side's.
	return As(includeOverlayAttributesFrag(manySide, vectorJoinOneSide(manySide), attrs, j.Include), attrs)
}

// includeOverlayAttributesFrag renders the group_left(<labels>) /
// group_right(<labels>) Include-label overlay every card-changing vector
// join with a non-empty Include list emits:
//
//	mapConcat(
//	    mapFilter((k, v) -> NOT (k IN (...)), <manySide>.<attrs>),
//	    mapFilter((k, v) -> (k IN (...)) AND (v != ''), <oneSide>.<attrs>))
//
// Prometheus's `resultMetric` sets each include label from the "one" side
// when it is non-empty there and deletes it otherwise, so every include
// key is stripped from the "many" side's map before the "one" side's
// non-empty values are appended. ClickHouse's mapConcat keeps duplicate
// keys rather than letting the later one win, so the strip is what makes
// the one side's value the only one: grouping, joins and the wire encoder
// all read one value per key. Shared by outputAttributesFrag (plain
// VectorJoin) and histogramFloatVectorJoinOutputAttributesFrag
// (HistogramFloatVectorJoin) — the identical shape, differing only in
// whether the caller wraps the result in an `AS <attrs>` alias.
func includeOverlayAttributesFrag(manySide, oneSide, attrs string, include []string) Frag {
	includes := make([]Frag, len(include))
	for i, lbl := range include {
		includes[i] = Lit(lbl)
	}
	base := Call(
		"mapFilter",
		Lambda2("k", "v", Not(Paren(In(BareIdent("k"), includes...)))),
		qualColFrag(manySide, attrs),
	)
	overlay := Call(
		"mapFilter",
		Lambda2("k", "v", And(Paren(In(BareIdent("k"), includes...)), Paren(Neq(BareIdent("v"), Lit(""))))),
		qualColFrag(oneSide, attrs),
	)
	return ParsedMapType(Call("mapConcat", base, overlay))
}

// outputMetricNameFrag returns a Frag for the joined output's
// MetricName slot, following Prometheus's `resultMetric`
// (promql/engine.go): the output starts from the "many" side's labels
// (outerSide — L, or R for group_right), drops `__name__` when the
// operation changes the metric's meaning ([vectorJoinDropsName]), and
// then takes every group_x include label from the "one" side, deleting
// it where the one side lacks it. `group_left(__name__)` therefore
// carries the one side's name even for arithmetic.
//
// A dropped name is a parameterised empty string aliased back to the
// MetricName column.
func outputMetricNameFrag(j *chplan.VectorJoin, outerSide string) Frag {
	if slices.Contains(j.Include, metricNameLabel) {
		return As(qualColFrag(vectorJoinOneSide(outerSide), j.MetricNameColumn), j.MetricNameColumn)
	}
	if vectorJoinDropsName(j) {
		return As(Lit(""), j.MetricNameColumn)
	}
	return As(qualColFrag(outerSide, j.MetricNameColumn), j.MetricNameColumn)
}

// vectorJoinDropsName reports whether the V-V binop output drops the
// "many" side's `__name__`. Prometheus drops it for arithmetic
// (`changesMetricSchema`) and for a `bool` comparison; a filtering
// comparison keeps it. One-to-one matching then reduces the labels to
// the matching set — `on(...)` keeps only the listed labels and
// `ignoring(...)` deletes them — so the name survives `on` only when it
// is listed and survives `ignoring` only when it is not.
func vectorJoinDropsName(j *chplan.VectorJoin) bool {
	if !isComparisonOp(j.Op) || j.ReturnBool {
		return true
	}
	if j.Card != chplan.CardOneToOne {
		return false
	}
	listed := slices.Contains(j.Match.Labels, metricNameLabel)
	if j.Match.On {
		return !listed
	}
	return listed
}

// vectorJoinSideNeedsName reports whether the join's output reads side's
// metric name: the "many" side's when [vectorJoinDropsName] keeps it, the
// "one" side's when `__name__` is a group_x include label.
func vectorJoinSideNeedsName(j *chplan.VectorJoin, side string) bool {
	outerSide := vectorJoinOuterSide(j)
	if slices.Contains(j.Include, metricNameLabel) {
		return side == vectorJoinOneSide(outerSide)
	}
	return side == outerSide && !vectorJoinDropsName(j)
}

// vectorJoinOuterSide is the side whose labels seed the output: R for
// group_right, L otherwise.
func vectorJoinOuterSide(j *chplan.VectorJoin) string {
	if j.Card == chplan.CardOneToMany {
		return "R"
	}
	return "L"
}

// vectorJoinOneSide is the side opposite outerSide.
func vectorJoinOneSide(outerSide string) string {
	if outerSide == "R" {
		return "L"
	}
	return "R"
}

// vectorJoinValueExprFrag returns a Frag for the joined value
// expression. The default shape is `(L.<val> <op> R.<val>) AS <val>`.
//
// PromQL `^` (exponentiation) is special-cased: in ClickHouse the `^`
// token is bitwise-XOR (integer-only), not exponentiation, so emitting
// it directly against Float64 columns yields a CH ILLEGAL_TYPE_OF_ARGUMENT
// error (HTTP 502 at the compat lane). PromQL semantics call for
// floating-point exponentiation, which CH spells `pow(x, y)` — matching
// the scalar `exprBinary` path's special case for OpPow.
//
// When ReturnBool is set on a comparison op (PromQL `lhs > bool rhs`),
// the binary result is wrapped with `toFloat64(...)` so every matched
// pair emits 1.0 or 0.0 instead of being dropped by the comparison —
// matching Prometheus's `bool` semantics for V-V comparisons.
//
// Bare comparison op (no `bool` modifier): Prom's V-V comparison-as-
// filter rule applies — preserve the LHS sample value where the
// comparison holds and drop rows where it doesn't. emitVectorJoin
// pairs this projection with a `WHERE (L.Value <op> R.Value)` clause
// via vectorJoinCompareFilterFrag; here we project `L.Value` directly
// rather than the comparison expression so the surviving rows carry
// the LHS sample value (Float64) rather than a UInt8 comparison
// result. Without the LHS projection the rendered Value column would
// be `Float64 <cmp> Float64` → UInt8, which clickhouse-go cannot scan
// into `*float64` (the 502 the compat lane surfaces).
func vectorJoinValueExprFrag(j *chplan.VectorJoin) Frag {
	left := qualColFrag("L", j.ValueColumn)
	right := qualColFrag("R", j.ValueColumn)
	if isComparisonOp(j.Op) && !j.ReturnBool {
		// Plain V-V comparison: filter wraps the join via the WHERE
		// clause; the Value column carries the LHS sample value
		// (Float64) to satisfy the scan contract.
		return As(left, j.ValueColumn)
	}
	var inner Frag
	switch j.Op {
	case chplan.OpPow:
		inner = Call("pow", left, right)
	case chplan.OpAtan2:
		// PromQL `l atan2 r` is Go's math.Atan2(l, r); ClickHouse has
		// no infix atan2 spelling, so render the function-call form —
		// same posture as OpPow above and exprBinary's scalar path.
		inner = Call("atan2", left, right)
	default:
		inner = Paren(binOp(string(j.Op), left, right))
	}
	if j.ReturnBool {
		inner = Call("toFloat64", inner)
	}
	return As(inner, j.ValueColumn)
}

// vectorJoinCompareFilterFrag returns the WHERE-clause Frag used for
// bare V-V comparisons (no `bool` modifier). PromQL's semantics keep
// LHS samples where `L.Value <op> R.Value` holds and drop the rest;
// the comparison expression is emitted as a WHERE predicate so CH
// drops the non-matching rows at the join's output level.
//
// PromQL's vector-vector comparison ops are limited to the six listed
// in [isComparisonOp]; OpPow (a special case in the value expression)
// is intentionally not a comparison so this branch never sees it.
func vectorJoinCompareFilterFrag(j *chplan.VectorJoin) Frag {
	left := qualColFrag("L", j.ValueColumn)
	right := qualColFrag("R", j.ValueColumn)
	return Paren(binOp(string(j.Op), left, right))
}

// isComparisonOp reports whether op is one of PromQL's six comparison
// binary ops. Kept local to the emitter so the chsql package doesn't
// take a dep on internal/promql for the BinaryOp predicate.
func isComparisonOp(op chplan.BinaryOp) bool {
	switch op {
	case chplan.OpEq, chplan.OpNe, chplan.OpLt, chplan.OpLe, chplan.OpGt, chplan.OpGe:
		return true
	}
	return false
}

// qualColFrag returns a Frag for `<bareSide>.<col>` — the bare-alias
// L / R qualifier the legacy emitter pins. The side is a synthetic,
// emitter-chosen single-letter alias (never user input) so it rides
// `verbatim` rather than Ident's backtick quoting; the column is a real
// identifier and flows through Col.
func qualColFrag(side, col string) Frag {
	return func(b *Builder) {
		verbatim(side + ".")(b)
		Col(col)(b)
	}
}

// aliasedFrag wraps inner in a trailing ` AS <bareAlias>`. The alias
// is rendered bare (no backticks) — CH accepts unquoted single-letter
// aliases, and the vector_join / structural_join fixtures pin that
// shape. The bare alias is an emitter-chosen synthetic token (L / R /
// _seed / ns / …), so the AS-suffix is a verbatim synthetic-token
// splice rather than the backtick-quoting As Frag.
func aliasedFrag(inner Frag, bareAlias string) Frag {
	return func(b *Builder) {
		inner(b)
		verbatim(" AS " + bareAlias)(b)
	}
}

// vectorMatchPredicateFrag returns a Frag for an unguarded join's ON
// clause — the label match (matchKeyPredicateFrag) alone.
//
// When stepAligned is true the rendered predicate additionally ANDs in
// `L.<tsCol> = R.<tsCol>` so each anchor joins its own per-anchor
// pair — required when both sides emit a per-step matrix (range mode).
// Without that conjunct the join would degenerate into a full cross
// across anchors (roleMany) or fold the matrix down to a single per-
// match-key row at the surviving anchor (roleOne).
func vectorMatchPredicateFrag(m chplan.VectorMatch, attrsCol, tsCol string, stepAligned bool) Frag {
	key := matchKeyPredicateFrag(m, attrsCol)
	if !stepAligned {
		return key
	}
	// Step-aligned (range mode): additionally pin each anchor to its own
	// per-anchor pair — `<key> AND L.<tsCol> = R.<tsCol>`.
	return And(key, Eq(qualColFrag("L", tsCol), qualColFrag("R", tsCol)))
}

// matchKeyPredicateFrag renders just the label-matching half of the
// join's ON clause — extracted so the step-alignment AND and the guard's
// disjunct can be composed on top without copying the per-shape branches.
//
//   - default (Labels empty, On false) → L.Attributes = R.Attributes
//   - on(l1, l2)                       → AND of L.Attributes[k] = R.Attributes[k]
//   - on(__name__, l1)                 → L._join_wire = R._join_wire AND the above
//   - ignoring(l1, l2)                 → mapFilter-stripped equality
//
// `on()` with no labels matches every pair and has no label equality to
// render; it is always a guarded join, and guardedMatchPredicateFrag pairs
// its rows through the guard columns instead.
func matchKeyPredicateFrag(m chplan.VectorMatch, attrsCol string) Frag {
	if len(m.Labels) == 0 && !m.On {
		return Eq(
			canonicalMatchKeyFrag(qualColFrag("L", attrsCol)),
			canonicalMatchKeyFrag(qualColFrag("R", attrsCol)),
		)
	}
	if m.On {
		// `L.<attrs>[?] = R.<attrs>[?]` per on(...) label, AND-joined.
		// Per-label subscripts are Strings, not Maps — already
		// order-insensitive, so nothing to canonicalise. `__name__` is
		// the sides' published wire names (joinWireAlias).
		var perLabel []Frag
		if matchesOnName(m) {
			perLabel = append(perLabel, Eq(qualColFrag("L", joinWireAlias), qualColFrag("R", joinWireAlias)))
		}
		for _, lbl := range labelsWithoutName(m.Labels) {
			perLabel = append(perLabel, Eq(
				Subscript(qualColFrag("L", attrsCol), Lit(lbl)),
				Subscript(qualColFrag("R", attrsCol), Lit(lbl)),
			))
		}
		return And(perLabel...)
	}
	// ignoring(...) — equate the complementary mapFilter on each side.
	ignFilter := func(side string) Frag {
		lbls := make([]Frag, len(m.Labels))
		for i, lbl := range m.Labels {
			lbls[i] = Lit(lbl)
		}
		return Call(
			"mapFilter",
			Lambda2("k", "v", Not(Paren(In(BareIdent("k"), lbls...)))),
			qualColFrag(side, attrsCol),
		)
	}
	return Eq(canonicalMatchKeyFrag(ignFilter("L")), canonicalMatchKeyFrag(ignFilter("R")))
}
