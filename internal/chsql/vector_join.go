package chsql

import (
	"fmt"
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

	leftRole, rightRole := vectorJoinRoles(j)
	// group_right — the "many" side is R; the output's representative
	// MetricName + TimeUnix come from there.
	outerSide := vectorJoinOuterSide(j)

	leftGuard, rightGuard := joinGuardRoles(leftRole, rightRole, j.Card)
	leftFrag, err := e.vectorJoinSideFrag(j, j.Left, "L", leftRole, leftGuard)
	if err != nil {
		return err
	}
	rightFrag, err := e.vectorJoinSideFrag(j, j.Right, "R", rightRole, rightGuard)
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
			InnerJoin,
			aliasedFrag(rightFrag, "R"),
			guardedMatchPredicateFrag(j.Match, j.AttributesColumn, j.TimestampColumn, j.StepAligned, leftGuard),
		)
	var where []Frag
	if leftGuard != guardNone {
		// The guard must precede the comparison filter below: Prometheus
		// rejects a duplicated match group before it decides whether the
		// pair survives the comparison, and ClickHouse evaluates the
		// conjuncts left to right, skipping the later ones on rows an
		// earlier one rejects.
		where = append(where, duplicateSeriesGuardFrag())
	}
	// Bare V-V comparison (no `bool` modifier): PromQL's
	// "preserve LHS where comparison holds" rule applies. The Value
	// expression (set by vectorJoinValueExprFrag) already projects
	// `L.Value` for this case, so add the comparison as a WHERE filter
	// so rows where the comparison is false are dropped. Without the
	// filter the join keeps every matched pair, producing rows whose
	// Value is the LHS even when the comparison would have dropped
	// them in Prometheus.
	//
	// Without `bool` the emit would otherwise project a UInt8 column
	// (CH's `Float64 <cmp> Float64` return type) into Value, which
	// clickhouse-go cannot scan into `*float64` — surfacing as a 502
	// at the compat lane for every plain V-V comparison with `on(...)`.
	if isComparisonOp(j.Op) && !j.ReturnBool {
		where = append(where, vectorJoinCompareFilterFrag(j))
	}
	if len(where) > 0 {
		sb.Where(where...)
	}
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
	// roleMany keeps per-series granularity: argMax over
	// (MetricName, Attributes). Used for the "many" side of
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
	// possible.
	roleOne
)

// vectorJoinRoles resolves the per-side aggregation roles for the join.
//
//   - CardManyToOne (`group_left`)   → L is many, R is one.
//   - CardOneToMany (`group_right`)  → R is many, L is one.
//   - CardOneToOne with subset match → both sides are "one"
//     (uniqueness must be enforced at runtime).
//   - CardOneToOne with full-Attributes match → both sides are
//     "many"; the per-series aggregation already guarantees one row
//     per matching key.
func vectorJoinRoles(j *chplan.VectorJoin) (sideRole, sideRole) {
	switch j.Card {
	case chplan.CardManyToOne:
		return roleMany, roleOne
	case chplan.CardOneToMany:
		return roleOne, roleMany
	}
	if len(j.Match.Labels) == 0 && !j.Match.On {
		return roleMany, roleMany
	}
	return roleOne, roleOne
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
func (e *emitter) vectorJoinSideFrag(j *chplan.VectorJoin, n chplan.Node, side string, role sideRole, guard joinGuardRole) (Frag, error) {
	return e.joinSideFrag(j.Match, j.MetricNameColumn, j.AttributesColumn, j.TimestampColumn, j.ValueColumn, j.StepAligned, j.ArgAndMaxFusion, vectorJoinSideNeedsName(j, side), n, role, guard)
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
func (e *emitter) joinSideFrag(match chplan.VectorMatch, metricNameCol, attrsCol, tsCol, valCol string, stepAligned, argAndMaxFusion, readName bool, n chplan.Node, role sideRole, guard joinGuardRole) (Frag, error) {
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
		armKey := canonicalMatchKeyFrag(Col(j.AttributesColumn))
		armAttrs := As(armKey, joinAlias(j.AttributesColumn))
		switch {
		case j.StepAligned:
			inner.Select(
				nameFrag,
				armAttrs,
				As(Col(j.TimestampColumn), joinAlias(j.TimestampColumn)),
				argMaxAs(j.ValueColumn, j.TimestampColumn, joinAlias(j.ValueColumn)),
			).GroupBy(
				armKey,
				Col(j.TimestampColumn),
			)
		case derived:
			inner.Select(
				nameFrag,
				armAttrs,
				joinTimestampFrag(j),
				aggAnyAs(j.ValueColumn, joinAlias(j.ValueColumn)),
			).GroupBy(
				armKey,
			)
		case fuseValueTimestamp:
			inner.Select(
				nameFrag,
				armAttrs,
				argAndMaxAs(j.ValueColumn, j.TimestampColumn, joinArgAndMaxAlias),
			).GroupBy(
				armKey,
			)
		default:
			inner.Select(
				nameFrag,
				armAttrs,
				aggMaxAs(j.TimestampColumn, joinAlias(j.TimestampColumn)),
				argMaxAs(j.ValueColumn, j.TimestampColumn, joinAlias(j.ValueColumn)),
			).GroupBy(
				armKey,
			)
		}
	} else {
		// "one" side — aggregate by matching key, counting the distinct
		// series the key collapses for the duplicate-series guard.
		// argMax(Attributes, TimeUnix) picks one representative series
		// per match key; the guard rejects the group when it holds more
		// than one and the join has an operand to match it against.
		//
		// Step-aligned joins extend the match key with TimeUnix so
		// each (match-key, anchor) gets its own row and the guard
		// judges each anchor on its own rather than the full per-step
		// matrix.
		groupFrags := []Frag{matchKeyGroupExprFrag(j.Match, j.AttributesColumn)}
		if j.StepAligned {
			groupFrags = append(groupFrags, Col(j.TimestampColumn))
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
				As(Call("argMax", canonicalMatchKeyFrag(Col(j.AttributesColumn)), Col(j.TimestampColumn)), joinAlias(j.AttributesColumn)),
				As(Col(j.TimestampColumn), joinAlias(j.TimestampColumn)),
				argMaxAs(j.ValueColumn, j.TimestampColumn, joinAlias(j.ValueColumn)),
				joinSeriesCountFrag(j.AttributesColumn),
			).GroupBy(groupFrags...)
		case derived:
			// Range-vector operand: no TimeUnix to argMax by. The
			// instant operand is already one row per series, so any()
			// picks the representative Attributes/Value and the
			// timestamp is synthesized (see the roleMany note above).
			inner.Select(
				nameFrag,
				As(Call("any", canonicalMatchKeyFrag(Col(j.AttributesColumn))), joinAlias(j.AttributesColumn)),
				joinTimestampFrag(j),
				aggAnyAs(j.ValueColumn, joinAlias(j.ValueColumn)),
				joinSeriesCountFrag(j.AttributesColumn),
			).GroupBy(groupFrags...)
		case fuseValueTimestamp:
			inner.Select(
				nameFrag,
				As(Call("argMax", canonicalMatchKeyFrag(Col(j.AttributesColumn)), Col(j.TimestampColumn)), joinAlias(j.AttributesColumn)),
				argAndMaxAs(j.ValueColumn, j.TimestampColumn, joinArgAndMaxAlias),
				joinSeriesCountFrag(j.AttributesColumn),
			).GroupBy(groupFrags...)
		default:
			inner.Select(
				nameFrag,
				As(Call("argMax", canonicalMatchKeyFrag(Col(j.AttributesColumn)), Col(j.TimestampColumn)), joinAlias(j.AttributesColumn)),
				aggMaxAs(j.TimestampColumn, joinAlias(j.TimestampColumn)),
				argMaxAs(j.ValueColumn, j.TimestampColumn, joinAlias(j.ValueColumn)),
				joinSeriesCountFrag(j.AttributesColumn),
			).GroupBy(groupFrags...)
		}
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
	outerCols := append([]Frag{
		As(Col(joinAlias(j.MetricNameColumn)), j.MetricNameColumn),
		As(Col(joinAlias(j.AttributesColumn)), j.AttributesColumn),
		timestampCol,
		valueCol,
	}, joinGuardColumnsFrags(role, guard)...)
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
// holds one series once the uniqueness guard admits it, so any() is that
// series' name. Every other side, and an operand of derived shape
// ([chplan.IsDerivedShape]: instant rate/irate/increase/delta, an
// aggregation), projects a constant empty string: the join key and label
// matching derive solely from Attributes (PromQL vector matching excludes
// `__name__`), and a derived operand has no MetricName column to read —
// referencing one is ClickHouse code 47 "Unknown expression identifier".
func joinMetricNameFrag(j *chplan.VectorJoin, n chplan.Node, readName bool) Frag {
	cols := chplan.SampleColumns{
		MetricName: j.MetricNameColumn,
		Attributes: j.AttributesColumn,
		Timestamp:  j.TimestampColumn,
		Value:      j.ValueColumn,
	}
	if !readName || chplan.IsDerivedShape(n, cols) {
		return As(Lit(""), joinAlias(j.MetricNameColumn))
	}
	return As(Call("any", Col(j.MetricNameColumn)), joinAlias(j.MetricNameColumn))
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
//   - group_x's "many" side carries no duplicate rule of its own.
//
// Each roleOne side therefore counts the distinct series of its group
// (joinSeriesCountAlias) instead of failing on its own. The guarded join
// matches every other-side row at a step with a sentinel copy of each
// duplicated one-side group at that step, and rejects any joined row
// whose side counts exceed one (duplicateSeriesGuardFrag): a duplicate
// fails the query exactly when the other operand has a row to pair it
// with.
type joinGuardRole int

const (
	// guardNone marks both sides of a join with no roleOne side: default
	// one-to-one matching is unique on the full label set by
	// construction, so the join carries no guard columns at all.
	guardNone joinGuardRole = iota
	// guardOne marks the "one" side: it publishes a sentinel copy of
	// every duplicated group (joinSentinelAlias = 1).
	guardOne
	// guardOther marks the side opposite guardOne: every row carries the
	// marks (joinMarkAlias, joinSentinelMarkAlias) the ON clause pairs
	// with the one side's own rows and with its same-step sentinels.
	guardOther
)

const (
	// joinSeriesCountAlias is a side's count of distinct series in its
	// row's group: uniqExact over the canonical label set for roleOne,
	// the literal 1 for roleMany, which keeps one row per series.
	joinSeriesCountAlias = "_join_n"
	// joinSentinelAlias is the "one" side's sentinel flag: 0 on every
	// group's own row, 1 on the extra copy a duplicated group publishes.
	joinSentinelAlias = "_join_g"
	// joinMarkAlias is the other side's own-row mark, the constant 0
	// every row carries; the ON clause pairs it with the one side's own
	// rows.
	joinMarkAlias = "_join_mark"
	// joinSentinelMarkAlias is the other side's sentinel mark, the
	// constant 1 every row carries; the ON clause pairs it with the one
	// side's sentinel copies. It is a column of its own rather than
	// `_join_mark + 1` because ClickHouse casts a key column to one type
	// across every disjunct of an OR join, and the sum's wider type
	// would no longer match the flag's.
	joinSentinelMarkAlias = "_join_sentinel_mark"
)

// joinSentinelFlags are the joinSentinelAlias values a group's rows carry:
// its own row, then — only for a duplicated group — the sentinel copy.
var (
	joinSentinelOwnRow      = InlineLit(int64(0))
	joinSentinelCopy        = InlineLit(int64(1))
	joinSingleSeriesLiteral = InlineLit(int64(1))
)

// joinGuardRoles assigns the guard roles from the per-side aggregation
// roles: no roleOne side means no guard; group_right's "one" side is the
// left operand; every other guarded join's is the right operand.
func joinGuardRoles(leftRole, rightRole sideRole, card chplan.VectorCard) (joinGuardRole, joinGuardRole) {
	if leftRole == roleMany && rightRole == roleMany {
		return guardNone, guardNone
	}
	if card == chplan.CardOneToMany {
		return guardOne, guardOther
	}
	return guardOther, guardOne
}

// joinSeriesCountFrag is roleOne's inner aggregate counting the distinct
// series its match-key group collapses. The label set is canonicalised
// (canonicalMatchKeyFrag): two deliveries of one series under different
// physical key orders are one series, not a duplicate.
func joinSeriesCountFrag(attrsCol string) Frag {
	return As(Call("uniqExact", canonicalMatchKeyFrag(Col(attrsCol))), joinSeriesCountAlias)
}

// joinGuardColumnsFrags returns the guard columns a side's outer
// projection publishes: the series count and, for the "one" side, the
// sentinel flag — `arrayJoin` emits a duplicated group's row twice, once
// per flag — or, for the other side, the mark.
func joinGuardColumnsFrags(role sideRole, guard joinGuardRole) []Frag {
	if guard == guardNone {
		return nil
	}
	count := Col(joinSeriesCountAlias)
	if role == roleMany {
		count = joinSingleSeriesLiteral
	}
	cols := []Frag{As(count, joinSeriesCountAlias)}
	switch guard {
	case guardOne:
		flags := Call(
			"if",
			Gt(Col(joinSeriesCountAlias), joinSingleSeriesLiteral),
			Array(joinSentinelOwnRow, joinSentinelCopy),
			Array(joinSentinelOwnRow),
		)
		cols = append(cols, As(Call("arrayJoin", flags), joinSentinelAlias))
	case guardOther:
		cols = append(cols, As(joinSentinelOwnRow, joinMarkAlias), As(joinSentinelCopy, joinSentinelMarkAlias))
	}
	return cols
}

// guardedMatchPredicateFrag returns a join's ON clause. Without a guard
// (leftGuard == guardNone) it is vectorMatchPredicateFrag unchanged. A
// guarded join ORs two disjuncts:
//
//	(<match> [AND L.ts = R.ts] AND <other>._join_mark = <one>._join_g)
//	OR (<other>._join_sentinel_mark = <one>._join_g [AND L.ts = R.ts])
//
// The first pairs matching rows, the "one" side's own rows only (flag 0
// equals the own-row mark). The second pairs every other-side row with
// each sentinel copy (flag 1) at the same step, so a duplicated group reaches
// the guard whenever the other operand is non-empty there. ClickHouse
// requires an equality between the two tables in every disjunct, which
// the mark/flag comparison supplies even for `on()`, whose label match is
// empty.
func guardedMatchPredicateFrag(m chplan.VectorMatch, attrsCol, tsCol string, stepAligned bool, leftGuard joinGuardRole) Frag {
	if leftGuard == guardNone {
		return vectorMatchPredicateFrag(m, attrsCol, tsCol, stepAligned)
	}
	one, other := "R", "L"
	if leftGuard == guardOne {
		one, other = "L", "R"
	}
	flag := qualColFrag(one, joinSentinelAlias)
	mark := qualColFrag(other, joinMarkAlias)
	var matched []Frag
	if len(m.Labels) > 0 || !m.On {
		matched = append(matched, matchKeyPredicateFrag(m, attrsCol))
	}
	matched = append(matched, Eq(mark, flag))
	sentinel := []Frag{Eq(qualColFrag(other, joinSentinelMarkAlias), flag)}
	if stepAligned {
		sameStep := Eq(qualColFrag("L", tsCol), qualColFrag("R", tsCol))
		matched = append(matched, sameStep)
		sentinel = append(sentinel, sameStep)
	}
	return Or(Paren(And(matched...)), Paren(And(sentinel...)))
}

// duplicateSeriesGuardFrag returns the guarded join's WHERE conjunct:
//
//	throwIf(greatest(L._join_n, R._join_n) > 1, '<ManyToManyMatchMessage>') = 0
//
// A joined row whose side counts exceed one is a duplicated group with a
// row to pair it with — a matching pair, or a sentinel copy paired with
// any other-side row at its step — so the query fails exactly where
// Prometheus's does (see joinGuardRole). The conjunct reads BOTH sides on
// purpose: ClickHouse pushes a WHERE conjunct that reads one side only
// below the JOIN, where it would see every duplicated group whether or not
// the other side has rows. It is a WHERE conjunct, not a SELECT column,
// because ClickHouse prunes a SELECT-list expression nothing reads,
// throwIf side effect included.
//
// The message is inlined rather than bound as a positional `?` because
// ClickHouse requires `throwIf`'s message to be a compile-time constant.
func duplicateSeriesGuardFrag() Frag {
	return Eq(
		Call(
			"throwIf",
			Gt(Call("greatest", qualColFrag("L", joinSeriesCountAlias), qualColFrag("R", joinSeriesCountAlias)), joinSingleSeriesLiteral),
			InlineLit(chplan.ManyToManyMatchMessage),
		),
		InlineLit(int64(0)),
	)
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

// vectorMatchPredicateFrag returns a Frag for the join's ON clause.
//
//   - default (Labels empty, On false) → L.Attributes = R.Attributes
//   - on(l1, l2)                       → AND of L.Attributes[k] = R.Attributes[k]
//   - ignoring(l1, l2)                 → mapFilter-stripped equality
//   - on() with no labels              -> 1 = 1 (per-side aggregation
//     already collapses to one row via the throwIf guard).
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
// join's ON clause — extracted so the step-alignment AND can be
// composed on top without copying the per-shape branches.
func matchKeyPredicateFrag(m chplan.VectorMatch, attrsCol string) Frag {
	if len(m.Labels) == 0 && !m.On {
		return Eq(
			canonicalMatchKeyFrag(qualColFrag("L", attrsCol)),
			canonicalMatchKeyFrag(qualColFrag("R", attrsCol)),
		)
	}
	if m.On && len(m.Labels) == 0 {
		// on() with no labels - every row on the left pairs with
		// every row on the right. The per-side aggregation already
		// collapses each side to one row via the throwIf-guard, so
		// the join condition is just a constant TRUE.
		return Eq(InlineLit(1), InlineLit(1))
	}
	if m.On {
		// `L.<attrs>[?] = R.<attrs>[?]` per on(...) label, AND-joined.
		// Per-label subscripts are Strings, not Maps — already
		// order-insensitive, so nothing to canonicalise.
		perLabel := make([]Frag, len(m.Labels))
		for i, lbl := range m.Labels {
			perLabel[i] = Eq(
				Subscript(qualColFrag("L", attrsCol), Lit(lbl)),
				Subscript(qualColFrag("R", attrsCol), Lit(lbl)),
			)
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
