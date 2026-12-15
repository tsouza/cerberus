package chplan

// TopK selects the top (or bottom) K rows of its input by the given
// SortExpr, optionally partitioned by the `By` expressions so the
// limit fires per partition (one K-sized window per group).
//
// This is PromQL's `topk(K, expr)` and `bottomk(K, expr)` shape:
// per-group, return the K rows whose `expr` is largest (topk) or
// smallest (bottomk). Unlike a regular Aggregate the output preserves
// every input column — `by(g1, g2)` only partitions, it does not drop
// labels.
//
// SQL form (literal K <= KeptMaxK, with TieKeys, over a closed Input row
// type; Rank is SortExpr for bottomk, its negation for topk, and absent for
// limitk):
//
//	SELECT _topk_row.<i> AS <col>, ... FROM (
//	  SELECT groupArraySorted(K)((<Rank>, <TieKeys>..., <other columns>...)) AS _topk_rows
//	  FROM (<input>) [GROUP BY <By>...]
//	) ARRAY JOIN _topk_rows AS _topk_row
//
// SQL form (any other literal-K, KExpr == nil, Unordered == false):
//
//	SELECT <Columns> FROM (<input>) ORDER BY <SortExpr> [DESC][, <TieKeys>...] LIMIT K [BY <By>...]
//
// SQL form (literal-K, Unordered == true — limitk):
//
//	SELECT <Columns> FROM (<input>) [ORDER BY <TieKeys>...] LIMIT K [BY <By>...]
//
// SQL form (computed-K, KExpr != nil):
//
//	SELECT <Columns> FROM (
//	  SELECT *, row_number() OVER (PARTITION BY <By> ORDER BY <SortExpr> [DESC][, <TieKeys>...]) AS _rn
//	  FROM (<input>)
//	) WHERE toFloat64(_rn) <= (SELECT toFloat64(`<RoleValue>`) FROM (<KExpr>) LIMIT 1)
//
// `Desc=true` renders `ORDER BY ... DESC` (topk). `Desc=false` renders
// `ORDER BY ... ASC` (bottomk).
//
// `By` empty means "no partitioning" — the limit applies to the whole
// result, equivalent to bare `LIMIT K`. Non-empty `By` emits CH's
// `LIMIT K BY <exprs>` extension so each partition gets its own
// K-row window.
//
// `Columns` names the explicit projection list for the outer SELECT.
// Empty renders `SELECT *` (preserves the inner subquery's column
// order verbatim). Non-empty renders `SELECT col1, col2, ...` —
// PromQL lowering populates it with the canonical Sample names
// (MetricName / Attributes / TimeUnix / Value) so downstream
// consumers (chDB roundtrip runner, handler projection) see a
// fixed-arity column list rather than the opaque-arity `*`.
// [TopK.RowType] derives the resulting schema from Input and this list, so a
// wildcard preserves Input's whole physical schema while an explicit list
// carries only the selected columns and their existing roles.
//
// `KExpr` is the computed-K variant: a chplan subtree whose evaluation
// yields the K integer at execution time. When non-nil, the emitter
// uses the row_number() window pattern instead of `LIMIT K [BY …]` —
// CH does not accept a subquery directly in a LIMIT clause, so the
// "per-partition top-K with computed K" semantics flow through a
// rank-based filter. The subtree is expected to produce a single-row
// vector shape (PromQL `scalar(<vector>)`) with exactly one named
// [RoleValue] column; the emitter resolves that live name and wraps it as
// `(SELECT toFloat64(<RoleValue>) FROM <KExpr> LIMIT 1)`. `K` and `KExpr`
// are mutually exclusive — set one or the other, never both.
//
// `Unordered` models PromQL's experimental `limitk(K, v)` aggregator:
// per group, return up to K series with no ranking by value — the
// surviving series keep their original samples unchanged. When
// `Unordered` is true `SortExpr` is nil, and the emitter orders by
// `TieKeys` alone (or, with none, omits the ORDER BY and renders a
// bare `LIMIT K BY <By>`, keeping whichever rows CH encounters first).
// `Unordered` composes with BOTH K bindings: the computed-K form
// (`limitk(scalar(<vector>), v)`) reuses the row_number() rank filter
// with the window ordered by TieKeys alone. The ranking variants
// (topk/bottomk) keep `Unordered == false`.
//
// `TieKeys` are ascending order keys that decide between rows the
// ranking leaves tied: rows whose SortExpr values are equal, or, under
// `Unordered`, every row of a partition. The emitter appends them after
// SortExpr — in the kept-rows tuple or the ORDER BY on the literal-K path,
// in the rank window's ORDER BY on the computed-K path — so the K
// survivors of a partition are a function of the data alone. None leaves
// ties to whatever order ClickHouse reads the rows in, which varies between
// evaluations.
//
// `KeptMaxK` is the largest literal K the emitter selects with the
// kept-rows form; 0 never selects it. The kept form holds K tuples per
// partition where the ORDER BY form sorts every input row by the TieKeys,
// which materialises an attribute Map that a range grid's ARRAY JOIN had
// left lazily replicated, one copy per step. Each kept tuple, though, is
// held as a generic value of about 2.6 KB, so its cost grows with K times
// the partition count. The PromQL lowering sets KeptMaxK on range TopKs,
// whose partitions are per step, and leaves it 0 on instant ones, whose
// input carries no replicated Map.
type TopK struct {
	Input     Node
	K         int64
	KExpr     Node // computed-K subtree (mutually exclusive with K > 0)
	By        []Expr
	SortExpr  Expr     // value column reference used as the ORDER BY key; nil when Unordered
	Desc      bool     // true = topk (DESC), false = bottomk (ASC)
	Unordered bool     // true = limitk (no value ranking)
	TieKeys   []Expr   // ascending order keys among rows the ranking ties; empty = none
	KeptMaxK  int64    // largest literal K rendered in the kept-rows form; 0 = never
	Columns   []string // explicit outer SELECT column list; empty = `SELECT *`
}

func (*TopK) planNode() {}

func (t *TopK) Children() []Node {
	if t.KExpr != nil {
		return []Node{t.Input, t.KExpr}
	}
	return []Node{t.Input}
}

func (t *TopK) Equal(other Node) bool {
	o, ok := other.(*TopK)
	if !ok || t.K != o.K || t.Desc != o.Desc || t.Unordered != o.Unordered || t.KeptMaxK != o.KeptMaxK ||
		len(t.By) != len(o.By) || len(t.TieKeys) != len(o.TieKeys) || len(t.Columns) != len(o.Columns) {
		return false
	}
	if t.SortExpr == nil || o.SortExpr == nil {
		if t.SortExpr != o.SortExpr {
			return false
		}
	} else if !t.SortExpr.Equal(o.SortExpr) {
		return false
	}
	for i := range t.By {
		if !t.By[i].Equal(o.By[i]) {
			return false
		}
	}
	for i := range t.Columns {
		if t.Columns[i] != o.Columns[i] {
			return false
		}
	}
	for i := range t.TieKeys {
		if !t.TieKeys[i].Equal(o.TieKeys[i]) {
			return false
		}
	}
	if t.KExpr == nil || o.KExpr == nil {
		if t.KExpr != o.KExpr {
			return false
		}
	} else if !t.KExpr.Equal(o.KExpr) {
		return false
	}
	return t.Input.Equal(o.Input)
}
