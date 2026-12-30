package chplan

import "slices"

// ManyToManyMatchMessage is the `throwIf` message a vector-vector binary
// operator raises when the "one" side of the match carries more than one
// series per matching key. It is the verbatim reference-engine text:
//
//	prometheus/prometheus@cerberus-parser/promql/engine.go
//	`ev.errorf("many-to-many matching not allowed: matching labels must be unique on one side")`
//
// Upstream detects the ambiguity while building its match groups and refuses
// to pick a winner; cerberus reaches the same refusal from the join's
// duplicate-series guard (chsql's joinGuardRole / duplicateSeriesGuardFrag),
// so a query upstream rejects is rejected here with the same words rather
// than answered with an arbitrary pair.
//
// It lives in chplan (not chsql) for the same reason
// [InfoConflictingLabelMessage] and [DuplicateLabelsetMessage] do: the
// lowering that describes the guard may not import the SQL-emission layer
// (see .go-arch-lint.yml).
const ManyToManyMatchMessage = "many-to-many matching not allowed: matching labels must be unique on one side"

// ManyToManyMatchLeftMessage is the `throwIf` message the same check raises
// where the "one" side is the left operand (group_right). Reference Loki
// names the side in its error text, and one statement can hold joins of both
// directions, so the message itself must say which side fired;
// [ManyToManyMatchMessage] alone is the right operand, the "one" side of
// every other match.
const ManyToManyMatchLeftMessage = ManyToManyMatchMessage + " (left hand-side)"

// MultipleMatchesMessage is the `throwIf` message a one-to-one vector-vector
// binary operator raises when two series of its left operand match one
// series of the right, the reference engine's verbatim
// `ev.errorf("multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)")`.
const MultipleMatchesMessage = "multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)"

// GroupingLabelsMessage is the `throwIf` message a group_left / group_right
// binary operator raises when two series of its "many" operand that match
// one series of the other produce the same result label set, the reference
// engine's verbatim
// `ev.errorf("multiple matches for labels: grouping labels must ensure unique matches")`.
const GroupingLabelsMessage = "multiple matches for labels: grouping labels must ensure unique matches"

// VectorMatch describes how two vector inputs join on labels in a PromQL
// binary expression. `Labels` is empty + `On` false → default matching on
// the full Attributes map. `On` true (with Labels non-empty) → match only
// on the listed labels. `On` false (with Labels non-empty) → match on
// everything except the listed labels (`ignoring(...)`). A listed
// `__name__` reads the metric name: `on(__name__, ...)` matches on it, and
// `ignoring(__name__)` changes nothing, the name being outside every match
// that is not `on` it.
type VectorMatch struct {
	Labels []string
	On     bool
	// Names says how the operands' metric names enter the join: through
	// `on(__name__)` and through the identity of a series. The zero value
	// reads no name.
	Names MatchNames
	// EmptyIsAbsent is set where an operand can have two series that differ in
	// a label with an empty value alone. Both Prometheus and Loki match by
	// label sets that have no such label. The operands then answer one row for a
	// series and an anchor.
	EmptyIsAbsent bool
}

// MatchNames is how a vector join reads its operands' metric names.
// Prometheus tells two series apart by every label, the metric name
// included, and matches `on(__name__)` on the name; the stored name is
// read through Wire, the name the Prometheus surface gives it, so one
// metric stored under two OTel spellings stays one series.
type MatchNames struct {
	// Wire computes a row's Prometheus metric name from its stored metric
	// name column. A join whose operands' names enter neither the match
	// nor the series identity leaves it nil.
	Wire Expr
	// LeftVaries and RightVaries report whether two series of the operand
	// can differ in their metric name alone; a side that reads one name,
	// or none, counts its series by their labels.
	LeftVaries, RightVaries bool
}

// Equal reports structural equality with another MatchNames.
func (n MatchNames) Equal(other MatchNames) bool {
	if n.LeftVaries != other.LeftVaries || n.RightVaries != other.RightVaries {
		return false
	}
	if n.Wire == nil || other.Wire == nil {
		return n.Wire == nil && other.Wire == nil
	}
	return n.Wire.Equal(other.Wire)
}

// Equal reports structural equality with another VectorMatch.
func (m VectorMatch) Equal(other VectorMatch) bool {
	return m.On == other.On && m.EmptyIsAbsent == other.EmptyIsAbsent && slices.Equal(m.Labels, other.Labels) && m.Names.Equal(other.Names)
}

// VectorCard captures the cardinality modifier on a PromQL vector-vector
// binary expression — the `group_left` / `group_right` family.
//
// Default is one-to-one: each row on each side must match exactly one row
// on the other side under the matching key. Many-to-one (`group_left`)
// allows multiple rows on the left side to share one row on the right;
// one-to-many (`group_right`) mirrors the other way. The chsql emitter
// uses Card to shape its per-side aggregation + cardinality check;
// `group_left(...)` / `group_right(...)` Include labels surface as extra
// columns in the output via `Include`.
type VectorCard int

const (
	// CardOneToOne is the default vector-matching cardinality: each
	// matching-key value must appear at most once on each side. The
	// emitter wraps each side with a runtime throwIf-count check so
	// many-to-many ambiguity surfaces as a CH error rather than a
	// silent cross-product.
	CardOneToOne VectorCard = iota
	// CardManyToOne is the `group_left` shape: the left side is the
	// "many" and the right side is the "one". Include labels copy
	// onto the output from the right side.
	CardManyToOne
	// CardOneToMany is the `group_right` shape: the right side is the
	// "many" and the left side is the "one". Include labels copy onto
	// the output from the left side.
	CardOneToMany
)

// VectorJoin produces the per-pair binary-op result of matching two vector
// inputs by labels. The emitter renders an INNER JOIN of per-series latest
// samples (argMax(Value, TimeUnix) grouped by series-identity columns),
// then evaluates `(L.Value <Op> R.Value)` on the joined rows.
//
// Card + Include capture the `group_left(...)` / `group_right(...)`
// cardinality modifier. Default (CardOneToOne, Include nil) is the
// one-to-one match shape; the emitter enforces uniqueness on the
// matching key at runtime via a throwIf-count guard. With CardManyToOne
// the right side is the "one"; the emitter aggregates the right side by
// the matching key (carrying the Include labels), and the output's
// Attributes map merges the right's Include values onto the left's
// Attributes. CardOneToMany mirrors the orientation.
//
// ReturnBool models PromQL's `bool` modifier on a comparison op. When
// the input op is one of the six comparison ops (=, !=, <, <=, >, >=)
// and ReturnBool is true, the emitter produces `toFloat64(L.Value <Op>
// R.Value)` instead of the default `(L.Value <Op> R.Value)` so the
// join keeps every matched pair (emitting 1.0 / 0.0 per pair) rather
// than letting the comparison drop non-matching rows the way the
// default V-V comparison shape would in Prometheus. The flag has no
// effect for non-comparison ops; lowerings set it only for ops where
// `isComparison(Op)` holds.
type VectorJoin struct {
	Left  Node
	Right Node
	Op    BinaryOp
	Match VectorMatch

	// Card is the cardinality modifier; default CardOneToOne.
	Card VectorCard
	// Include is the `group_left(<labels>)` / `group_right(<labels>)`
	// extra-label list. Nil/empty when no Include was specified.
	Include []string
	// ReturnBool models PromQL's `bool` modifier on a comparison op
	// (`lhs > bool rhs`). Only meaningful when `Op` is a comparison op;
	// the emitter wraps the per-pair binary result with `toFloat64(...)`
	// so every matched pair surfaces as 1.0 / 0.0 rather than being
	// filtered out by the comparison.
	ReturnBool bool

	// StepAligned reports whether the join must step-align on the
	// per-anchor TimestampColumn. Set by the PromQL binary lowering
	// when ctx.step > 0 (range mode) and one or both sides produce a
	// per-step matrix (via wrapRangeLatestPerSeries / matrix
	// RangeWindow). The emitter then:
	//
	//   - adds TimestampColumn to each per-side aggregation's GROUP BY
	//     so each (series, anchor) row survives instead of being
	//     collapsed to a single per-series row, and
	//   - ANDs `L.TimestampColumn = R.TimestampColumn` into the JOIN's
	//     ON clause so the per-pair comparison fires per anchor.
	//
	// Without this flag, the per-side aggregation collapses N anchors
	// onto a single match-key, the `on(...)` join finds N×N matches
	// (or a single per-match-key row in roleOne), and the comparison
	// either fails the runtime uniqueness guard or silently degenerates
	// into a cartesian product across anchors.
	//
	// Default false preserves the instant-mode shape; the existing
	// V-V fixtures stay byte-stable.
	StepAligned bool

	// RefuseUnpairedDuplicates asks the emitter to refuse a "one" operand
	// holding two series of one match group at a step where the other
	// operand has no row, as Loki does: its vectorBinop checks the "one"
	// operand at every step. Prometheus's VectorBinop returns before that
	// check when either operand is empty, so the PromQL lowering leaves it
	// false and such a step answers nothing. The LogQL lowering sets it on
	// every join whose "one" operand can hold a duplicate.
	RefuseUnpairedDuplicates bool

	// ArgAndMaxFusion asks the emitter to collapse each per-side
	// aggregation's `argMax(ValueColumn, TimestampColumn)` +
	// `max(TimestampColumn)` pair into a single
	// `argAndMax(ValueColumn, TimestampColumn)` call, destructured back via
	// `tupleElement` (cerberus issue #2764). It applies ONLY to the
	// non-derived, non-StepAligned "latest sample" arms — the StepAligned
	// (range-mode) arm never pairs the two (TimestampColumn is a plain
	// GROUP BY key there, not a second aggregate), and the derived
	// (range-vector-operand) arm has no real TimestampColumn to argMax by
	// at all — so the emitter reads this flag only inside the arms that
	// already pair the two aggregates today; it is otherwise inert.
	//
	// Set from the boot-resolved chopt.FeatureArgAndMaxFusion verdict
	// (promql.RangeLowerers.ArgAndMaxFusion) — never read directly by
	// chplan or promql, which cannot import chopt (the dependency-cone
	// rule). False everywhere below the feature's version floor, which
	// keeps every such deployment's SQL byte-unchanged. LogQL's own
	// VectorJoin lowering (internal/logql/binary.go) does not participate
	// in the chopt optimization suite at all and never sets this, so it
	// always stays on the pre-fusion shape.
	ArgAndMaxFusion bool

	MetricNameColumn string
	AttributesColumn string
	TimestampColumn  string
	ValueColumn      string
}

func (*VectorJoin) planNode() {}

func (v *VectorJoin) Children() []Node { return []Node{v.Left, v.Right} }

func (v *VectorJoin) Equal(other Node) bool {
	o, ok := other.(*VectorJoin)
	if !ok {
		return false
	}
	if v.Op != o.Op || !v.Match.Equal(o.Match) {
		return false
	}
	if v.Card != o.Card || !slices.Equal(v.Include, o.Include) {
		return false
	}
	if v.ReturnBool != o.ReturnBool {
		return false
	}
	if v.StepAligned != o.StepAligned || v.ArgAndMaxFusion != o.ArgAndMaxFusion ||
		v.RefuseUnpairedDuplicates != o.RefuseUnpairedDuplicates {
		return false
	}
	if v.MetricNameColumn != o.MetricNameColumn ||
		v.AttributesColumn != o.AttributesColumn ||
		v.TimestampColumn != o.TimestampColumn ||
		v.ValueColumn != o.ValueColumn {
		return false
	}
	return v.Left.Equal(o.Left) && v.Right.Equal(o.Right)
}
