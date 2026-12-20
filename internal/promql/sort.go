package promql

import (
	"fmt"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// naturalSortKeyPadWidth is the fixed width each digit run is left-padded
// to inside the sort_by_label natural-sort key. It must exceed the digit
// count of the largest int64 (19) so every value natsort compares
// numerically (`strconv.Atoi` within int64 range) is ordered numerically
// by the padded key; see [naturalSortKeyExpr].
const naturalSortKeyPadWidth = 20

// lowerSort implements PromQL `sort(v)` / `sort_desc(v)`: return the
// input instant vector sorted by SAMPLE VALUE — ascending for `sort`,
// descending for `sort_desc`. Both take a single instant-vector
// argument; Prom rejects a range-vector argument at type-check time, so
// the inner expression is always instant-shaped here.
//
// PromQL semantics (prometheus/promql/functions.go::funcSort /
// funcSortDesc): a sort on the sample value alone, NaN last in both
// directions — labels are preserved, only row order changes, and an
// instant query returns the vector in that order. We lower to an OrderBy
// on the Value column over the inner vector; ClickHouse orders a NaN
// after every number in both directions too. Samples of equal value are
// then ordered by the label sets the response carries, ascending in both
// directions ([labelSetOrderKey]), so every run returns the same vector. Prometheus
// leaves the order of equal values undefined: it is the order its storage
// yields the series in, and past 12 samples Go's unstable sort.Sort
// permutes it. The label-set order is a deterministic choice within that,
// not a reproduction of Prometheus's tie order.
//
// `sort`/`sort_desc` preserve `__name__` — they don't derive a new
// sample, they reorder existing ones — so no MetricName rewrite applies
// (unlike the instant-math fns); the inner plan's columns flow through
// the OrderBy unchanged.
//
// Prom's shared entry point (prometheus/promql/functions.go::funcSort /
// funcSortDesc) starts from `filterFloats(vectorVals[0])`, which drops
// every sample whose `.H` field is set before sorting the remainder —
// the same "process only float samples" rule the instant-math functions
// (#2221) and the clamp family (#2345) apply. `sort`/`sort_desc` never
// got the same treatment, so a bare exp-histogram selector argument fell
// through to the generic dispatch and hit the catch-all rejection
// instead of Prom's drop-and-answer-empty semantics (#2456). Checking
// [lowerExpHistogramValuedShape] first and answering via
// [dropExpHistogramSamples] closes that gap: an all-histogram input
// sorts to an (correctly empty) float vector rather than erroring.
func lowerSort(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if len(c.Args) != 1 {
		return nil, fmt.Errorf("promql: %s expects 1 argument, got %d", c.Func.Name, len(c.Args))
	}
	if hist, ok, err := lowerExpHistogramValuedShape(c.Args[0], s, ctx); ok {
		if err != nil {
			return nil, err
		}
		return dropExpHistogramSamples(hist, s), nil
	}
	// A nested drop-family argument (cerberus issue #2528) — e.g.
	// `sort(demo_latency_exp_hist + 0)`. filterFloats already drops every
	// H-set sample before sorting; an already-empty argument stays empty,
	// so the canonical empty shape [lowerExpHistogramDroppingShape]
	// already built is the answer as-is (an OrderBy over zero rows is a
	// no-op).
	if dropped, ok, err := lowerExpHistogramDroppingShape(c.Args[0], s, ctx); ok {
		if err != nil {
			return nil, err
		}
		return dropped, nil
	}
	// Admit the float operand once, then share the same ordering kernel.
	inner, err := lowerSortFloatOperand(c, s, ctx)
	if err != nil {
		return nil, err
	}
	desc := c.Func.Name == "sort_desc"
	return &chplan.OrderBy{
		Input: inner,
		Keys: []chplan.OrderKey{
			{Expr: &chplan.ColumnRef{Name: s.ValueColumn}, Desc: desc},
			{Expr: labelSetOrderKey(inner, s)},
		},
	}, nil
}

// labelSetOrderKey renders the label set the handler answers for each of
// input's rows — its attributes and, when the row carries a non-empty one,
// its metric name as `__name__`, every name in its served form — as the
// array of its (name, value) pairs sorted by name (servedLabelPairsExpr).
// Arrays of tuples order element by element and a tuple orders by name and
// then value, so the key orders rows the way Prometheus's labels.Compare
// orders the label sets in the response.
//
// When every row of input carries one literal metric name
// ([literalColumnValue]), its wire spelling is written into the key rather
// than computed per row.
func labelSetOrderKey(input chplan.Node, s schema.Metrics) chplan.Expr {
	attrs := &chplan.ColumnRef{Name: s.AttributesColumn}
	rows := input.RowType()
	if rows.Open {
		return servedLabelPairsExpr(attrs, nil)
	}
	if _, ok := rows.ByName(s.MetricNameColumn); !ok {
		return servedLabelPairsExpr(attrs, nil)
	}
	if key, ok := literalNameOrderKey(input, attrs, s.MetricNameColumn); ok {
		return key
	}
	return servedLabelPairsExpr(attrs, &chplan.ColumnRef{Name: s.MetricNameColumn})
}

// literalNameOrderKey is labelSetOrderKey's key when every row of input
// carries one literal metric name in column, with its wire spelling written
// in; it answers false when the plan states no such literal or the name has
// no literal wire spelling.
func literalNameOrderKey(input chplan.Node, attrs chplan.Expr, column string) (chplan.Expr, bool) {
	name, ok := literalColumnValue(input, column)
	if !ok {
		return nil, false
	}
	return servedLabelPairsWithLiteralName(attrs, name)
}

// literalColumnValue reports the string literal every row of n carries in
// the column named column, when the plan states one: a Project that writes
// the literal under that name, reached through Filters, Projects and
// Aggregates that pass the column through unchanged under its own name. Any
// other node, or any other expression for the column, answers false.
func literalColumnValue(n chplan.Node, column string) (string, bool) {
	sameColumn := func(e chplan.Expr) bool {
		ref, ok := e.(*chplan.ColumnRef)
		return ok && ref.Qualifier == "" && ref.Name == column
	}
	switch v := n.(type) {
	case *chplan.Filter:
		return literalColumnValue(v.Input, column)
	case *chplan.Project:
		projections := v.Projections
		if len(projections) == 0 {
			projections = v.Replacements
		}
		for _, p := range projections {
			if p.Alias != column {
				continue
			}
			if lit, ok := p.Expr.(*chplan.LitString); ok {
				return lit.V, true
			}
			if sameColumn(p.Expr) {
				return literalColumnValue(v.Input, column)
			}
			return "", false
		}
		if len(v.Projections) == 0 {
			return literalColumnValue(v.Input, column)
		}
	case *chplan.Aggregate:
		for i, g := range v.GroupBy {
			if i < len(v.GroupByAliases) && v.GroupByAliases[i] == column && sameColumn(g) {
				return literalColumnValue(v.Input, column)
			}
		}
	}
	return "", false
}

func lowerSortFloatOperand(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	// lowerCall reaches this recognizer at every nesting depth, unlike a
	// root-only histogram dispatch entry; outer wrappers share this path.
	if b, ok := sortOverMixedExpHistogramSetOp(c, s, ctx); ok {
		return lowerFloatOnlyMixedOperand(mixedSortFamily, mixedOperandAdmission, func() (chplan.Node, error) {
			return shadowResolveFloatArmChecked(b, s, ctx)
		})
	}
	inner, err := lower(c.Args[0], s, ctx)
	if err != nil || !mixedRowsNeedPreparation(inner) {
		return inner, err
	}
	return lowerFloatOnlyMixedOperand(mixedSortFamily, mixedPlanAdmission, func() (chplan.Node, error) { return inner, nil })
}

// lowerSortByLabel implements PromQL `sort_by_label(v, label, …)` /
// `sort_by_label_desc(v, label, …)`: return the input instant vector
// sorted by the VALUE of the named label(s) — ascending for
// `sort_by_label`, descending for `sort_by_label_desc`. The first arg
// is the instant vector; every subsequent arg is a string-literal label
// name. Later labels act as tie-breakers, so they lower to additional
// ORDER BY slots in the same direction, and series equal on every named
// label order by their whole label set ([labelSetOrderKey]), ascending for
// `sort_by_label` and descending for `sort_by_label_desc`, as
// funcSortByLabel's final labels.Compare does.
//
// PromQL semantics (prometheus/promql/functions.go::funcSortByLabel /
// funcSortByLabelDesc): a NATURAL-ORDER sort on the named label values,
// NOT lexicographic. Reference Prometheus compares label values with
// `github.com/facette/natsort` (natsort.Compare) — it splits each value
// into alternating digit / non-digit runs and compares digit runs
// NUMERICALLY, so `v1 < v2 < v10` (byte order would give `v1 < v10 < v2`).
// We reproduce that ordering with a derived sort KEY: see
// [naturalSortKeyExpr]. The series set and the sample values are
// unchanged; only row order changes, so — exactly like `sort`/`sort_desc`
// — `__name__` is preserved and no MetricName rewrite applies. The inner
// plan's columns flow through the OrderBy untouched; we only add sort keys:
// the natural-sort key of each label-value expression, then the label set.
//
// A label absent on a row resolves to the empty string (CH `Map`
// default / Prom's "absent label → empty value" rule). natsort's own
// handling of the empty string is degenerate (its Compare loop never
// runs for an empty operand, so `Compare("", x)` and `Compare(x, "")`
// are both false — empty is neither-less-than every value), which makes
// reference Prometheus's empty-vs-present ordering itself undefined; our
// key sorts empty first in ASC, the only transitive choice.
//
// The LABEL LIST IS OPTIONAL. Upstream declares both spellings
// `Variadic: -1` over a single required instant-vector argument, so
// `sort_by_label(v)` parses, type-checks and evaluates: funcSortByLabel's
// comparator loops over zero label names and falls through to its final
// labels.Compare, so the vector comes back ordered by label set
// (descending for `sort_by_label_desc`) — the whole-label-set key alone.
//
// UNLIKE `sort`/`sort_desc` (#2456), reference Prometheus's
// funcSortByLabel/funcSortByLabelDesc (promql/functions.go) do NOT start
// from filterFloats: they sort `vectorVals[0]` in place with
// `slices.SortFunc` over the named labels' VALUES alone, never touching
// `.H`/`.F`, so a histogram sample sorts (and survives) right alongside
// float samples — confirmed against the vendored reference engine
// (github.com/tsouza/prometheus's promql/promqltest,
// `sort_by_label(<native-histogram-series>, "job")` answers the sample
// unchanged, not empty). `lowerSortByLabel` still needs the
// [lowerExpHistogramValuedShape] check `sort`/`sort_desc` added, but for
// the OPPOSITE reason: an exp-histogram-valued argument must be
// recognised and PRESERVED, not dropped, because it fell through the
// generic [lower] dispatch and hit [expHistogramSelectorRouting]'s
// catch-all rejection instead of ever reaching label-sort logic at all
// (#2462). Once recognised, the histogram-valued plan is ordered by the
// exact same natural-sort-key machinery the float arm uses — the row
// shape underneath the sort keys never enters the comparison — and an
// OrderBy's row type is its input's, so the histogram fields (and
// [chplan.LiveSampleKind]'s histogram answer) pass through unchanged and
// the wire layer keeps every histogram column instead of re-projecting
// down to the canonical float quartet.
// lowerSortByLabelArg resolves sort_by_label/sort_by_label_desc's first
// (vector) argument, split out of [lowerSortByLabel] to keep that
// function's cyclomatic complexity in check (nestif). Tries, in order: a
// bare exp-histogram-valued shape (preserved, not dropped — see
// [lowerSortByLabel]'s own doc comment for why sort_by_label's rule is the
// opposite of sort/sort_desc's), a mixed float/histogram `or` (cerberus
// issue #2611), a nested drop-family shape (cerberus issue #2528), and
// finally the generic dispatch.
func lowerSortByLabelArg(arg parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if hist, ok, err := lowerExpHistogramValuedShape(arg, s, ctx); ok {
		return hist, err
	}
	if b, ok := mixedExpHistogramSetOp(arg, s, ctx); ok {
		return lowerWithMixedPreservePolicy(mixedSortByLabelFamily, mixedOperandAdmission, func() (chplan.Node, error) {
			return lowerMixedExpHistogramSetOp(b, s, ctx)
		})
	}
	if dropped, ok, err := lowerExpHistogramDroppingShape(arg, s, ctx); ok {
		return dropped, err
	}
	inner, err := lower(arg, s, ctx)
	if err != nil {
		return nil, err
	}
	return preserveMixedPlan(inner, mixedSortByLabelFamily)
}

func lowerSortByLabel(c *parser.Call, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	if len(c.Args) < 1 {
		return nil, fmt.Errorf("promql: %s expects at least 1 argument (vector[, label…]), got %d", c.Func.Name, len(c.Args))
	}
	inner, err := lowerSortByLabelArg(c.Args[0], s, ctx)
	if err != nil {
		return nil, err
	}
	desc := c.Func.Name == fnSortByLabelDesc
	keys := make([]chplan.OrderKey, 0, len(c.Args))
	for i := 1; i < len(c.Args); i++ {
		name, err := stringArg(c.Args[i], c.Func.Name, fmt.Sprintf("label_%d", i))
		if err != nil {
			return nil, err
		}
		keys = append(keys, chplan.OrderKey{Expr: naturalSortKeyExpr(mergedLabelValueExpr(name, s)), Desc: desc})
	}
	// Series equal on every named label order by their whole label set, in
	// the same direction: funcSortByLabel's last comparison is
	// labels.Compare, funcSortByLabelDesc's its negation.
	keys = append(keys, chplan.OrderKey{Expr: labelSetOrderKey(inner, s), Desc: desc})
	return &chplan.OrderBy{Input: inner, Keys: keys}, nil
}

// naturalSortKeyExpr wraps a string-valued expression in the derived
// sort KEY whose ClickHouse default (byte-order) collation reproduces
// reference Prometheus's `natsort.Compare` ordering. The emitted shape is
//
//	arrayStringConcat(
//	  arrayMap(c -> if(match(c, '^[0-9]+$'),
//	                   leftPad(c, 20, '0'),
//	                   c),
//	           extractAll(<value>, '[0-9]+|[^0-9]+')))
//
// `extractAll` splits the value into the same alternating digit /
// non-digit chunks natsort's `(\d+|\D+)` regex produces. Each pure-digit
// chunk is left-padded with '0' to a fixed width so that bytewise
// comparison of the padded chunk orders it numerically (and leading-zero
// variants like `01`/`1` collapse to the same padded form — matching
// natsort, which compares digit runs via `strconv.Atoi`). Non-digit
// chunks pass through verbatim, so they keep their byte-order comparison
// exactly where natsort applies its string-compare fallback. Concatenating
// the transformed chunks yields one key string whose byte order equals
// natsort's chunk-aligned order.
//
// Width is naturalSortKeyPadWidth (20). natsort compares digit runs
// numerically only while `strconv.Atoi` succeeds — i.e. within int64
// range (≤19 digits); beyond that natsort falls back to string compare.
// 20 > 19 covers every int64-range run faithfully; a digit run of 20+
// consecutive digits (outside any realistic OTel label value) is the
// sole residual divergence from natsort.
func naturalSortKeyExpr(value chplan.Expr) chplan.Expr {
	const chunkClass = "[0-9]+|[^0-9]+"
	const digitRunAnchor = "^[0-9]+$"
	chunks := &chplan.FuncCall{
		Fn:   chplan.FnRegexExtractAll,
		Args: []chplan.Expr{value, &chplan.LitString{V: chunkClass}},
	}
	padDigitRun := &chplan.Lambda{
		Params: []string{"c"},
		Body: &chplan.FuncCall{
			Fn: chplan.FnIf,
			Args: []chplan.Expr{
				&chplan.FuncCall{
					Fn:   chplan.FnRegexMatch,
					Args: []chplan.Expr{&chplan.BareIdent{Name: "c"}, &chplan.LitString{V: digitRunAnchor}},
				},
				&chplan.FuncCall{
					Fn: chplan.FnLeftPad,
					Args: []chplan.Expr{
						&chplan.BareIdent{Name: "c"},
						&chplan.LitInt{V: naturalSortKeyPadWidth},
						&chplan.LitString{V: "0"},
					},
				},
				&chplan.BareIdent{Name: "c"},
			},
		},
	}
	return &chplan.FuncCall{
		Fn: chplan.FnArrayStringConcat,
		Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{padDigitRun, chunks}},
		},
	}
}

// mergedLabelValueExpr resolves a Prom label NAME to the chplan
// expression that yields that label's VALUE on a row whose Attributes
// column is ALREADY the merged read-path projection
// ([mergeResourceAttributesExpr]). `__name__` reads the dedicated
// MetricName column; a label backed by a top-level OTel-CH column (e.g.
// `service_name`) coalesces the column with its Attributes-map fallback;
// everything else is an [attributeLookup] on the Attributes map (with the
// dotted-candidate if-chain for underscored names). Used by
// [lowerSortByLabel] to build ORDER BY keys over label values.
//
// There is no ResourceAttributes arm because there is no raw
// ResourceAttributes column at this point in the plan — the merge already
// folded those keys into Attributes under their sanitised spelling. The
// raw-row counterpart is [rawLabelValueExpr].
func mergedLabelValueExpr(name string, s schema.Metrics) chplan.Expr {
	if name == model.MetricNameLabel {
		return &chplan.ColumnRef{Name: s.MetricNameColumn}
	}
	mapLookup := attributeLookup(s.AttributesColumn, name)
	if col := schemaTopLevelColumn(s, name); col != "" {
		return &chplan.FuncCall{
			Fn: chplan.FnCoalesce,
			Args: []chplan.Expr{
				&chplan.FuncCall{
					Fn: chplan.FnNullIf,
					Args: []chplan.Expr{
						&chplan.ColumnRef{Name: col},
						&chplan.LitString{V: ""},
					},
				},
				mapLookup,
			},
		}
	}
	return mapLookup
}
