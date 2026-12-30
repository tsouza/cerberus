// Package spec — chplan IR pretty-printer used by TXTAR `-- chplan --` golden
// sections.
//
// Renders an internal/chplan tree as a deterministic, human-readable string
// with one node per line and two-space indentation showing parent/child
// relationships. Expression operands are inlined on the same line as the node
// whose field they belong to.
//
// The printer is intentionally stable: no map iteration, no time.Now, no
// pointer addresses — same input → same output across calls and across runs.

package spec

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// PrintChplan returns the IR tree as a deterministic multi-line string.
// Each line ends with `\n`; the result has a trailing newline.
func PrintChplan(n chplan.Node) string {
	if n == nil {
		return "<nil>\n"
	}
	var b strings.Builder
	printNode(&b, n, 0)
	return b.String()
}

func printHistogramQuantileLevels(levels []chplan.HistogramQuantileLevel) string {
	parts := make([]string, len(levels))
	for i, level := range levels {
		parts[i] = fmt.Sprintf("%s=%s", level.Label, strconv.FormatFloat(level.Phi, 'g', -1, 64))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// printNode renders one node and its subtree.
//
// The per-kind arms below reach their structural children through
// printChild, which records each one it visited. Once the arm returns,
// printUnvisitedChildren compares that record against the node's own
// Children() accessor and renders anything the arm failed to reach. That
// backstop is why a newly added optional subtree — RangeWindow's
// DeltaPrefixAggregateInput and DownsampleTierInput, MetricsCompare's
// RootLookup — cannot be silently dropped from a golden by an arm that
// hard-codes single-child recursion: an unreached child still prints,
// under an explicit marker naming the omission.
func printNode(b *strings.Builder, n chplan.Node, depth int) {
	if n == nil {
		fmt.Fprintf(b, "%s<nil>\n", strings.Repeat("  ", depth))
		return
	}
	var visited []chplan.Node
	printNodeArm(b, n, depth, &visited)
	printUnvisitedChildren(b, n, depth, visited)
}

// printChild renders one structural child and records that the calling
// arm reached it, so printUnvisitedChildren can tell a labelled
// rendering from a forgotten field.
func printChild(b *strings.Builder, visited *[]chplan.Node, n chplan.Node, depth int) {
	if n != nil {
		*visited = append(*visited, n)
	}
	printNode(b, n, depth)
}

// printUnvisitedChildren renders every member of n.Children() the
// per-kind arm did not reach through printChild.
//
// Reaching a child only via this backstop is a defect in the arm rather
// than a supported rendering, so the marker says so: a golden that grows
// an `UnvisitedChild` line is telling its reviewer that chplan gained a
// subtree the printer has no label for.
func printUnvisitedChildren(b *strings.Builder, n chplan.Node, depth int, visited []chplan.Node) {
	indent := strings.Repeat("  ", depth)
	for _, c := range n.Children() {
		if c == nil || nodeVisited(visited, c) {
			continue
		}
		fmt.Fprintf(b, "%s  UnvisitedChild:\n", indent)
		printNode(b, c, depth+2)
	}
}

// nodeVisited reports whether c is one of the already-rendered children.
// Comparison is by interface identity: every chplan node kind is a
// pointer type, so the dynamic values are comparable and two distinct
// children never collide.
func nodeVisited(visited []chplan.Node, c chplan.Node) bool {
	return slices.Contains(visited, c)
}

// flag pairs a printed name with the node field it renders.
type flag struct {
	name string
	set  bool
}

// printFlags appends the name of every set flag, in declaration order.
// A cleared flag prints nothing, so a golden only carries the modes a
// plan actually selected.
func printFlags(b *strings.Builder, flags []flag) {
	for _, f := range flags {
		if f.set {
			b.WriteString(" " + f.name)
		}
	}
}

// printSampleShape renders the Histogram / Mixed pair carried by the
// vector-set nodes whose emitter branches genuinely depend on them.
// NaryVectorSetOp and InfoJoin carry Histogram alone and pass false for mixed.
func printSampleShape(b *strings.Builder, histogram, mixed bool) {
	printFlags(b, []flag{
		{"histogram", histogram},
		{"mixed", mixed},
	})
}

func printNodeArm(b *strings.Builder, n chplan.Node, depth int, visited *[]chplan.Node) {
	indent := strings.Repeat("  ", depth)
	switch v := n.(type) {
	case *chplan.Scan:
		tbl := v.Table
		if v.Database != "" {
			tbl = v.Database + "." + v.Table
		}
		if len(v.UnionTables) > 0 {
			// Multi-table union scan (the OTel-hostmetrics / sqlquery
			// fallback the PromQL matcher path uses for unsuffixed
			// names — see schema.Metrics.TablesFor). Render the member
			// tables joined with `|` so the chplan-IR snapshot stays
			// terse but unambiguous about which physical layouts the
			// scan covers.
			tbl = "merge(" + strings.Join(v.UnionTables, "|") + ")"
		}
		shift := ""
		if v.TimeShiftMillis != 0 {
			shift = fmt.Sprintf(" timeShiftMillis=%d", v.TimeShiftMillis)
		}
		if v.ReadMillis != nil {
			shift += fmt.Sprintf(" readMillis=[%d, %d]", v.ReadMillis.From, v.ReadMillis.To)
		}
		if len(v.Columns) == 0 {
			fmt.Fprintf(b, "%sScan(%s)%s\n", indent, tbl, shift)
		} else {
			fmt.Fprintf(b, "%sScan(%s, columns=[%s])%s\n", indent, tbl, strings.Join(v.Columns, ", "), shift)
		}
	case *chplan.OneRow:
		fmt.Fprintf(b, "%sOneRow\n", indent)
		_ = v
	case *chplan.StepGrid:
		fmt.Fprintf(b, "%sStepGrid start=%s end=%s step=%s\n",
			indent, v.Start.Format("2006-01-02T15:04:05.000000000Z"),
			v.End.Format("2006-01-02T15:04:05.000000000Z"), v.Step)
	case *chplan.CrossJoin:
		fmt.Fprintf(b, "%sCrossJoin\n", indent)
		printChild(b, visited, v.Left, depth+1)
		printChild(b, visited, v.Right, depth+1)
	case *chplan.UnionAll:
		fmt.Fprintf(b, "%sUnionAll arms=%d", indent, len(v.Inputs))
		printSeriesKey(b, v.SeriesKey)
		b.WriteString("\n")
		for _, in := range v.Inputs {
			printChild(b, visited, in, depth+1)
		}
	case *chplan.Filter:
		fmt.Fprintf(b, "%sFilter predicate=%s", indent, printExpr(v.Predicate))
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.TraceLookupFilter:
		expose := ""
		if v.ExposeLookups {
			expose = " exposeLookups"
		}
		if v.LookupsReadRows {
			expose += " lookupsReadRows"
		}
		fmt.Fprintf(b, "%sTraceLookupFilter lookups=%d predicate=%s%s\n", indent, len(v.Lookups), printExpr(v.Predicate), expose)
		printChild(b, visited, v.Input, depth+1)
		for _, lookup := range v.Lookups {
			printChild(b, visited, lookup, depth+1)
		}
	case *chplan.Project:
		marks := ""
		if v.SubqueryGrid {
			marks = " subqueryGrid"
		}
		if v.OneScopeRows {
			marks += " oneScopeRows"
		}
		parts := make([]string, len(v.Projections))
		for i, p := range v.Projections {
			if p.Alias != "" {
				parts[i] = fmt.Sprintf("%s AS %s", printExpr(p.Expr), p.Alias)
			} else {
				parts[i] = printExpr(p.Expr)
			}
		}
		if len(parts) == 0 {
			reps := make([]string, len(v.Replacements))
			for i, p := range v.Replacements {
				reps[i] = fmt.Sprintf("%s AS %s", printExpr(p.Expr), p.Alias)
			}
			if len(reps) == 0 {
				fmt.Fprintf(b, "%sProject *%s\n", indent, marks)
			} else {
				fmt.Fprintf(b, "%sProject * REPLACE [%s]%s\n", indent, strings.Join(reps, ", "), marks)
			}
		} else {
			fmt.Fprintf(b, "%sProject [%s]%s\n", indent, strings.Join(parts, ", "), marks)
		}
		printChild(b, visited, v.Input, depth+1)
	case *chplan.Aggregate:
		gb := make([]string, len(v.GroupBy))
		for i, e := range v.GroupBy {
			if i < len(v.GroupByAliases) && v.GroupByAliases[i] != "" {
				gb[i] = fmt.Sprintf("%s AS %s", printExpr(e), v.GroupByAliases[i])
			} else {
				gb[i] = printExpr(e)
			}
		}
		aggs := make([]string, len(v.AggFuncs))
		for i, f := range v.AggFuncs {
			aggs[i] = printAggFunc(f)
		}
		fmt.Fprintf(b, "%sAggregate groupBy=[%s] funcs=[%s]",
			indent, strings.Join(gb, ", "), strings.Join(aggs, ", "))
		// HAVING carries the deliberate query aborts (the info() tie guard,
		// the name-drop duplicate-labelset guard). Printing it is what makes
		// a Layer 2a snapshot able to pin that a guard is present at all —
		// the clause is invisible in the node's group-by/func summary.
		if v.Having != nil {
			fmt.Fprintf(b, " having=%s", printExpr(v.Having))
		}
		if v.DropEmptyOnNoGroup {
			b.WriteString(" dropEmptyOnNoGroup")
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.Limit:
		fmt.Fprintf(b, "%sLimit %d\n", indent, v.Count)
		printChild(b, visited, v.Input, depth+1)
	case *chplan.TopK:
		dir := "ASC"
		if v.Desc {
			dir = "DESC"
		}
		switch {
		case v.Unordered:
			// limitk: no ranking by value — K rows per partition.
			fmt.Fprintf(b, "%sLimitK k=%d", indent, v.K)
		case v.KExpr != nil:
			fmt.Fprintf(b, "%sTopK k=<expr> sort=%s %s", indent, printExpr(v.SortExpr), dir)
		default:
			fmt.Fprintf(b, "%sTopK k=%d sort=%s %s", indent, v.K, printExpr(v.SortExpr), dir)
		}
		if len(v.TieKeys) > 0 {
			ties := make([]string, len(v.TieKeys))
			for i, e := range v.TieKeys {
				ties[i] = printExpr(e)
			}
			fmt.Fprintf(b, " tie=[%s]", strings.Join(ties, ", "))
		}
		if len(v.By) > 0 {
			bys := make([]string, len(v.By))
			for i, e := range v.By {
				bys[i] = printExpr(e)
			}
			fmt.Fprintf(b, " by=[%s]", strings.Join(bys, ", "))
		}
		if len(v.Columns) > 0 {
			fmt.Fprintf(b, " columns=[%s]", strings.Join(v.Columns, ", "))
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
		if v.KExpr != nil {
			fmt.Fprintf(b, "%s  KExpr:\n", indent)
			printChild(b, visited, v.KExpr, depth+2)
		}
	case *chplan.OrderBy:
		keys := make([]string, len(v.Keys))
		for i, k := range v.Keys {
			dir := "ASC"
			if k.Desc {
				dir = "DESC"
			}
			keys[i] = fmt.Sprintf("%s %s", printExpr(k.Expr), dir)
		}
		fmt.Fprintf(b, "%sOrderBy [%s]\n", indent, strings.Join(keys, ", "))
		printChild(b, visited, v.Input, depth+1)
	case *chplan.RangeWindow:
		fmt.Fprintf(b, "%sRangeWindow func=%s range=%s step=%s",
			indent, v.Func, v.Range, v.Step)
		if v.OuterRange != 0 {
			fmt.Fprintf(b, " outerRange=%s", v.OuterRange)
		}
		if v.Offset != 0 {
			fmt.Fprintf(b, " offset=%s", v.Offset)
		}
		if v.Identity {
			b.WriteString(" identity=true")
		}
		if v.LagAdjacency {
			b.WriteString(" lagAdjacency=true")
		}
		if v.IgnoreInputTemporality {
			b.WriteString(" ignoreInputTemporality=true")
		}
		if len(v.Variants) > 0 {
			vs := make([]string, len(v.Variants))
			for i, a := range v.Variants {
				vs[i] = fmt.Sprintf("%s:%s=%s", a.Label, a.Func, a.ValueColumn)
			}
			fmt.Fprintf(b, " variants=[%s] variantCol=%s",
				strings.Join(vs, ", "), v.VariantColumn)
		}
		if v.TimestampColumn != "" {
			fmt.Fprintf(b, " ts=%s", v.TimestampColumn)
		}
		if v.ValueColumn != "" {
			fmt.Fprintf(b, " value=%s", v.ValueColumn)
		}
		if v.PredictLinearPairsColumn != "" {
			fmt.Fprintf(b, " predictPairs=%s", v.PredictLinearPairsColumn)
		}
		if v.PredictLinearInterceptShift != nil {
			fmt.Fprintf(b, " predictInterceptShift=%s", printExpr(v.PredictLinearInterceptShift))
		}
		if v.TimeShiftMillis != 0 {
			fmt.Fprintf(b, " timeShiftMillis=%d", v.TimeShiftMillis)
		}
		if v.StartBeyond != 0 || v.EndBeyond != 0 {
			fmt.Fprintf(b, " startBeyond=%s endBeyond=%s", v.StartBeyond, v.EndBeyond)
		}
		if len(v.GroupBy) > 0 {
			gb := make([]string, len(v.GroupBy))
			for i, e := range v.GroupBy {
				gb[i] = printExpr(e)
			}
			fmt.Fprintf(b, " groupBy=[%s]", strings.Join(gb, ", "))
		}
		if len(v.Scalars) > 0 {
			ss := make([]string, len(v.Scalars))
			for i, s := range v.Scalars {
				ss[i] = strconv.FormatFloat(s, 'g', -1, 64)
			}
			fmt.Fprintf(b, " scalars=[%s]", strings.Join(ss, ", "))
		}
		if len(v.ScalarExprs) > 0 {
			ss := make([]string, len(v.ScalarExprs))
			for i, e := range v.ScalarExprs {
				ss[i] = printExpr(e)
			}
			fmt.Fprintf(b, " scalarExprs=[%s]", strings.Join(ss, ", "))
		}
		if !v.Start.IsZero() || !v.End.IsZero() {
			fmt.Fprintf(b, " start=%s end=%s", v.Start.UTC().Format("2006-01-02T15:04:05Z"), v.End.UTC().Format("2006-01-02T15:04:05Z"))
		}
		// The emitter picks a different SQL shape for each of these, so an
		// IR snapshot that hid them could not tell two plans apart that
		// ClickHouse executes completely differently — DownsampleTier in
		// particular makes the emitter read DownsampleTierInput and ignore
		// Input outright (internal/chsql/range_window.go's emitRangeWindow).
		printFlags(b, []flag{
			{"stepAlign", v.StepAlign},
			{"instantScanBounded", v.InstantScanBounded},
			{"fixedAccumulatorExtrapolated", v.FixedAccumulatorExtrapolated},
			{"sortedSlabOverTime", v.SortedSlabOverTime},
			{"downsampleTier", v.DownsampleTier},
			{"nativeGroupArray", v.NativeGroupArray},
			{"distinctSampleRows", v.DistinctSampleRows},
		})
		printSeriesKey(b, v.SeriesKey)
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
		if v.DeltaPrefixAggregateInput != nil {
			fmt.Fprintf(b, "%s  DeltaPrefixAggregateInput:\n", indent)
			printChild(b, visited, v.DeltaPrefixAggregateInput, depth+2)
		}
		if v.DownsampleTierInput != nil {
			fmt.Fprintf(b, "%s  DownsampleTierInput:\n", indent)
			printChild(b, visited, v.DownsampleTierInput, depth+2)
		}
	case *chplan.RangeWindowGridNative:
		fmt.Fprintf(b, "%sRangeWindowGridNative func=%s range=%s step=%s",
			indent, v.Func, v.Range, v.Step)
		if v.Offset != 0 {
			fmt.Fprintf(b, " offset=%s", v.Offset)
		}
		if v.TimestampColumn != "" {
			fmt.Fprintf(b, " ts=%s", v.TimestampColumn)
		}
		if v.ValueColumn != "" {
			fmt.Fprintf(b, " value=%s", v.ValueColumn)
		}
		if len(v.GroupBy) > 0 {
			gb := make([]string, len(v.GroupBy))
			for i, e := range v.GroupBy {
				gb[i] = printExpr(e)
			}
			fmt.Fprintf(b, " groupBy=[%s]", strings.Join(gb, ", "))
		}
		if len(v.Recollapse) > 0 {
			rc := make([]string, len(v.Recollapse))
			for i, p := range v.Recollapse {
				rc[i] = fmt.Sprintf("%s AS %s", printExpr(p.Expr), p.Alias)
			}
			fmt.Fprintf(b, " recollapse=[%s]", strings.Join(rc, ", "))
		}
		printSeriesKey(b, v.SeriesKey)
		if !v.Start.IsZero() || !v.End.IsZero() {
			fmt.Fprintf(b, " start=%s end=%s", v.Start.UTC().Format("2006-01-02T15:04:05Z"), v.End.UTC().Format("2006-01-02T15:04:05Z"))
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.RangeWindowGridNativeVectorAgg:
		gb := make([]string, len(v.GroupBy))
		for i, e := range v.GroupBy {
			if i < len(v.GroupByAliases) && v.GroupByAliases[i] != "" {
				gb[i] = fmt.Sprintf("%s AS %s", printExpr(e), v.GroupByAliases[i])
			} else {
				gb[i] = printExpr(e)
			}
		}
		fmt.Fprintf(b, "%sRangeWindowGridNativeVectorAgg fn=%s groupBy=[%s] anchorAlias=%s",
			indent, v.Fn, strings.Join(gb, ", "), v.AnchorAlias)
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.RangeLWR:
		fmt.Fprintf(b, "%sRangeLWR step=%s lookback=%s", indent, v.Step, v.Lookback)
		if v.Offset != 0 {
			fmt.Fprintf(b, " offset=%s", v.Offset)
		}
		if v.TimestampCol != "" {
			fmt.Fprintf(b, " ts=%s", v.TimestampCol)
		}
		if v.ValueCol != "" {
			fmt.Fprintf(b, " value=%s", v.ValueCol)
		}
		if v.SampleTimestamp {
			fmt.Fprintf(b, " sample_ts=%s", chplan.RangeLWRSampleTimestampColumn)
		}
		printFlags(b, []flag{
			{"stepAlign", v.StepAlign},
			{"argAndMaxFusion", v.ArgAndMaxFusion},
		})
		if !v.Start.IsZero() || !v.End.IsZero() {
			fmt.Fprintf(b, " start=%s end=%s", v.Start.UTC().Format("2006-01-02T15:04:05Z"), v.End.UTC().Format("2006-01-02T15:04:05Z"))
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.RangeWindowStaleResample:
		fmt.Fprintf(b, "%sRangeWindowStaleResample step=%s lookback=%s", indent, v.Step, v.Lookback)
		if v.Offset != 0 {
			fmt.Fprintf(b, " offset=%s", v.Offset)
		}
		if !v.Start.IsZero() || !v.End.IsZero() {
			fmt.Fprintf(b, " start=%s end=%s", v.Start.UTC().Format("2006-01-02T15:04:05Z"), v.End.UTC().Format("2006-01-02T15:04:05Z"))
		}
		if v.MergeName != nil {
			fmt.Fprintf(b, " mergeName=%s", printExpr(v.MergeName))
		}
		printSeriesKey(b, v.SeriesKey)
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.RangeBucketFanout:
		gb := make([]string, len(v.GroupBy))
		for i, e := range v.GroupBy {
			if i < len(v.GroupByAliases) && v.GroupByAliases[i] != "" {
				gb[i] = fmt.Sprintf("%s AS %s", printExpr(e), v.GroupByAliases[i])
			} else {
				gb[i] = printExpr(e)
			}
		}
		aggs := make([]string, len(v.AggFuncs))
		for i, f := range v.AggFuncs {
			aggs[i] = printAggFunc(f)
		}
		fmt.Fprintf(b, "%sRangeBucketFanout step=%s lookback=%s", indent, v.Step, v.Lookback)
		if v.Offset != 0 {
			fmt.Fprintf(b, " offset=%s", v.Offset)
		}
		if v.MinSamples > 1 {
			fmt.Fprintf(b, " minSamples=%d", v.MinSamples)
		}
		fmt.Fprintf(b, " groupBy=[%s] funcs=[%s]", strings.Join(gb, ", "), strings.Join(aggs, ", "))
		printFlags(b, []flag{
			{"stepAlign", v.StepAlign},
			{"peakIndependentOfGrid", v.PeakIndependentOfGrid},
			{"partialGroups", v.PartialGroups},
		})
		if !v.Start.IsZero() || !v.End.IsZero() {
			fmt.Fprintf(b, " start=%s end=%s", v.Start.UTC().Format("2006-01-02T15:04:05Z"), v.End.UTC().Format("2006-01-02T15:04:05Z"))
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.RangeBucketGridNative:
		gb := make([]string, len(v.GroupBy))
		for i, e := range v.GroupBy {
			if i < len(v.GroupByAliases) && v.GroupByAliases[i] != "" {
				gb[i] = fmt.Sprintf("%s AS %s", printExpr(e), v.GroupByAliases[i])
			} else {
				gb[i] = printExpr(e)
			}
		}
		fmt.Fprintf(b, "%sRangeBucketGridNative step=%s range=%s", indent, v.Step, v.Range)
		if v.Offset != 0 {
			fmt.Fprintf(b, " offset=%s", v.Offset)
		}
		fmt.Fprintf(b, " groupBy=[%s] buckets=%s bounds=%s",
			strings.Join(gb, ", "), v.BucketCountsCol, v.ExplicitBoundsCol)
		if !v.Start.IsZero() || !v.End.IsZero() {
			fmt.Fprintf(b, " start=%s end=%s", v.Start.UTC().Format("2006-01-02T15:04:05Z"), v.End.UTC().Format("2006-01-02T15:04:05Z"))
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.VectorJoin:
		fmt.Fprintf(b, "%sVectorJoin op=%s match=%s card=%s",
			indent, v.Op, printVectorMatch(v.Match), printVectorCard(v.Card))
		if len(v.Include) > 0 {
			fmt.Fprintf(b, " include=[%s]", strings.Join(v.Include, ", "))
		}
		if v.ReturnBool {
			b.WriteString(" bool")
		}
		if v.StepAligned {
			b.WriteString(" stepAligned")
		}
		if v.ArgAndMaxFusion {
			b.WriteString(" argAndMaxFusion")
		}
		if v.RefuseUnpairedDuplicates {
			b.WriteString(" refuseUnpairedDuplicates")
		}
		b.WriteString("\n")
		printChild(b, visited, v.Left, depth+1)
		printChild(b, visited, v.Right, depth+1)
	case *chplan.VectorSetOp:
		fmt.Fprintf(b, "%sVectorSetOp op=%s match=%s",
			indent, v.Op, printVectorMatch(v.Match))
		if v.StepAligned {
			b.WriteString(" stepAligned")
		}
		printSampleShape(b, v.Histogram, v.Mixed)
		printFlags(b, []flag{
			{"mixedHistogramOnLeft", v.MixedHistogramOnLeft},
			{"mixedDropCollisions", v.MixedDropCollisions},
			{"mixedAbortOnCollision", v.MixedAbortOnCollision},
			{"mixedDisjoint", v.MixedDisjoint},
		})
		b.WriteString("\n")
		printChild(b, visited, v.Left, depth+1)
		printChild(b, visited, v.Right, depth+1)
	case *chplan.NaryVectorSetOp:
		fmt.Fprintf(b, "%sNaryVectorSetOp op=%s match=%s arms=%d",
			indent, v.Op, printVectorMatch(v.Match), len(v.Arms))
		if v.StepAligned {
			b.WriteString(" stepAligned")
		}
		printSampleShape(b, v.Histogram, false)
		b.WriteString("\n")
		for _, arm := range v.Arms {
			printChild(b, visited, arm, depth+1)
		}
	case *chplan.InfoJoin:
		fmt.Fprintf(b, "%sInfoJoin identity=[%s]", indent, strings.Join(v.IdentityLabels, ", "))
		if len(v.DataLabels) > 0 {
			fmt.Fprintf(b, " dataLabels=[%s]", strings.Join(v.DataLabels, ", "))
		}
		if v.DropUnmatched {
			b.WriteString(" dropUnmatched")
		}
		if v.MergeInfoMetrics {
			b.WriteString(" mergeInfoMetrics")
		}
		printSampleShape(b, v.Histogram, false)
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
		printChild(b, visited, v.Info, depth+1)
	case *chplan.StructuralJoin:
		fmt.Fprintf(b, "%sStructuralJoin op=%s", indent, v.Op)
		if v.MaxDepth != 0 {
			fmt.Fprintf(b, " maxDepth=%d", v.MaxDepth)
		}
		if v.CandidatePrefilter {
			b.WriteString(" candidatePrefilter")
		}
		b.WriteString("\n")
		printChild(b, visited, v.Left, depth+1)
		printChild(b, visited, v.Right, depth+1)
	case *chplan.SetOperation:
		fmt.Fprintf(b, "%sSetOperation op=%s\n", indent, v.Op)
		printChild(b, visited, v.Left, depth+1)
		printChild(b, visited, v.Right, depth+1)
	case *chplan.NestedSetAnnotate:
		if v.TraceLimit > 0 {
			fmt.Fprintf(b, "%sNestedSetAnnotate table=%s traceLimit=%d\n", indent, v.SpansTable, v.TraceLimit)
		} else {
			fmt.Fprintf(b, "%sNestedSetAnnotate table=%s\n", indent, v.SpansTable)
		}
		printChild(b, visited, v.Input, depth+1)
	case *chplan.SearchTraceLimit:
		if v.Rank == nil {
			fmt.Fprintf(b, "%sSearchTraceLimit traceLimit=%d\n", indent, v.TraceLimit)
			printChild(b, visited, v.Input, depth+1)
			break
		}
		// Input (the drain) first, then Rank (the row source the traces are
		// ranked over) and Complement, in Children() order.
		if v.Complement == nil {
			fmt.Fprintf(b, "%sSearchTraceLimit traceLimit=%d rank=second-child\n", indent, v.TraceLimit)
			printChild(b, visited, v.Input, depth+1)
			printChild(b, visited, v.Rank, depth+1)
			break
		}
		fmt.Fprintf(b, "%sSearchTraceLimit traceLimit=%d rank=second-child complement=third-child %s\n", indent, v.TraceLimit, overlapLabel(v.Overlap))
		printChild(b, visited, v.Input, depth+1)
		printChild(b, visited, v.Rank, depth+1)
		printChild(b, visited, v.Complement, depth+1)
	case *chplan.ChosenTraces:
		switch {
		case v.Complement == nil:
			fmt.Fprintf(b, "%sChosenTraces traceLimit=%d\n", indent, v.TraceLimit)
			printChild(b, visited, v.Rank, depth+1)
		case v.Rank == nil:
			fmt.Fprintf(b, "%sChosenTraces traceLimit=%d chosen=%d complement=child %s\n", indent, v.TraceLimit, len(v.Chosen), overlapLabel(v.Overlap))
			printChild(b, visited, v.Complement, depth+1)
		default:
			fmt.Fprintf(b, "%sChosenTraces traceLimit=%d complement=second-child %s\n", indent, v.TraceLimit, overlapLabel(v.Overlap))
			printChild(b, visited, v.Rank, depth+1)
			printChild(b, visited, v.Complement, depth+1)
		}
	case *chplan.MetricsAggregate:
		gb := make([]string, len(v.GroupBy))
		for i, e := range v.GroupBy {
			alias := ""
			if i < len(v.GroupByAliases) {
				alias = v.GroupByAliases[i]
			}
			display := ""
			if i < len(v.GroupByDisplayNames) {
				display = v.GroupByDisplayNames[i]
			}
			gb[i] = formatGroupByEntry(printExpr(e), alias, display)
		}
		fmt.Fprintf(b, "%sMetricsAggregate op=%s", indent, v.Op)
		if v.Attr != nil {
			fmt.Fprintf(b, " attr=%s", printExpr(v.Attr))
		}
		if len(gb) > 0 {
			fmt.Fprintf(b, " groupBy=[%s]", strings.Join(gb, ", "))
		}
		if len(v.Quantiles) > 0 {
			qs := make([]string, len(v.Quantiles))
			for i, q := range v.Quantiles {
				qs[i] = strconv.FormatFloat(q, 'g', -1, 64)
			}
			fmt.Fprintf(b, " quantiles=[%s]", strings.Join(qs, ", "))
		}
		if v.IsDuration {
			b.WriteString(" duration=true")
		}
		if v.ValueAlias != "" {
			fmt.Fprintf(b, " valueAlias=%s", v.ValueAlias)
		}
		printPerTraceLookback(b, v.PerTraceLookback)
		b.WriteString("\n")
		if v.Inner != nil {
			printChild(b, visited, v.Inner, depth+1)
		}
	case *chplan.MetricsSecondStage:
		fmt.Fprintf(b, "%sMetricsSecondStage op=%s", indent, v.Op)
		switch v.Op {
		case chplan.SecondStageTopK, chplan.SecondStageBottomK:
			fmt.Fprintf(b, " k=%d", v.K)
		case chplan.SecondStageThreshold:
			fmt.Fprintf(b, " threshold=(%s %s)", v.ThresholdOp,
				strconv.FormatFloat(v.ThresholdValue, 'g', -1, 64))
		}
		if len(v.PartitionBy) > 0 {
			fmt.Fprintf(b, " partitionBy=[%s]", strings.Join(v.PartitionBy, ", "))
		}
		b.WriteString("\n")
		if v.Input != nil {
			printChild(b, visited, v.Input, depth+1)
		}
	case *chplan.MetricsHistogramOverTime:
		gb := make([]string, len(v.GroupBy))
		for i, e := range v.GroupBy {
			alias := ""
			if i < len(v.GroupByAliases) {
				alias = v.GroupByAliases[i]
			}
			display := ""
			if i < len(v.GroupByDisplayNames) {
				display = v.GroupByDisplayNames[i]
			}
			gb[i] = formatGroupByEntry(printExpr(e), alias, display)
		}
		fmt.Fprintf(b, "%sMetricsHistogramOverTime", indent)
		if v.Attr != nil {
			fmt.Fprintf(b, " attr=%s", printExpr(v.Attr))
		}
		if v.IsDuration {
			b.WriteString(" duration=true")
		}
		if len(gb) > 0 {
			fmt.Fprintf(b, " groupBy=[%s]", strings.Join(gb, ", "))
		}
		if v.BucketAlias != "" {
			fmt.Fprintf(b, " bucketAlias=%s", v.BucketAlias)
		}
		if v.ValueAlias != "" {
			fmt.Fprintf(b, " valueAlias=%s", v.ValueAlias)
		}
		printPerTraceLookback(b, v.PerTraceLookback)
		b.WriteString("\n")
		if v.Inner != nil {
			printChild(b, visited, v.Inner, depth+1)
		}
	case *chplan.MetricsCompare:
		// Pairs (the full span-attribute explosion) is deliberately
		// summarised as present/absent — printing the whole arrayConcat
		// tree would dwarf the rest of the golden without adding
		// review signal; the SQL golden pins its exact shape.
		fmt.Fprintf(b, "%sMetricsCompare topN=%d selection=%s", indent, v.TopN, printExpr(v.Selection))
		if v.StartNs != 0 || v.EndNs != 0 {
			fmt.Fprintf(b, " window=(%d, %d]", v.StartNs, v.EndNs)
		}
		if v.ValueAlias != "" {
			fmt.Fprintf(b, " valueAlias=%s", v.ValueAlias)
		}
		if v.InnerRootScoped {
			b.WriteString(" innerRootScoped")
		}
		printPerTraceLookback(b, v.PerTraceLookback)
		b.WriteString("\n")
		if v.Inner != nil {
			printChild(b, visited, v.Inner, depth+1)
		}
		// RootLookup used to be summarised as `rootLookup=true` and never
		// recursed into, which hid a whole scan subtree from the golden.
		if v.RootLookup != nil {
			fmt.Fprintf(b, "%s  RootLookup:\n", indent)
			printChild(b, visited, v.RootLookup, depth+2)
		}
	case *chplan.AbsentOverTime:
		fmt.Fprintf(b, "%sAbsentOverTime range=%s step=%s", indent, v.Range, v.Step)
		if v.Offset != 0 {
			fmt.Fprintf(b, " offset=%s", v.Offset)
		}
		if v.TimestampColumn != "" {
			fmt.Fprintf(b, " ts=%s", v.TimestampColumn)
		}
		if v.ValueColumn != "" {
			fmt.Fprintf(b, " value=%s", v.ValueColumn)
		}
		if v.MetricNameColumn != "" {
			fmt.Fprintf(b, " name=%s", v.MetricNameColumn)
		}
		if v.AttributesColumn != "" {
			fmt.Fprintf(b, " attrs=%s", v.AttributesColumn)
		}
		if len(v.SynthLabels) > 0 {
			parts := make([]string, len(v.SynthLabels))
			for i, kv := range v.SynthLabels {
				parts[i] = fmt.Sprintf("%s=%q", kv.Key, kv.Value)
			}
			fmt.Fprintf(b, " synth=[%s]", strings.Join(parts, ", "))
		}
		if !v.Start.IsZero() || !v.End.IsZero() {
			fmt.Fprintf(b, " start=%s end=%s", v.Start.UTC().Format("2006-01-02T15:04:05Z"), v.End.UTC().Format("2006-01-02T15:04:05Z"))
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.HistogramQuantile:
		gb := make([]string, len(v.GroupBy))
		for i, e := range v.GroupBy {
			if i < len(v.GroupByAliases) && v.GroupByAliases[i] != "" {
				gb[i] = fmt.Sprintf("%s AS %s", printExpr(e), v.GroupByAliases[i])
			} else {
				gb[i] = printExpr(e)
			}
		}
		switch {
		case v.Fraction != nil:
			fmt.Fprintf(b, "%sHistogramQuantile fraction=[%s, %s]", indent, printExpr(v.Fraction.Lower), printExpr(v.Fraction.Upper))
		case v.PhiExpr != nil:
			fmt.Fprintf(b, "%sHistogramQuantile phi=%s", indent, printExpr(v.PhiExpr))
		default:
			fmt.Fprintf(b, "%sHistogramQuantile phi=%s", indent, strconv.FormatFloat(v.Phi, 'g', -1, 64))
		}
		if v.BucketCountsSigned {
			b.WriteString(" signed")
		}
		if len(gb) > 0 {
			fmt.Fprintf(b, " groupBy=[%s]", strings.Join(gb, ", "))
		}
		if v.UseNativeQuantileAggregate {
			b.WriteString(" useNativeQuantileAggregate")
		}
		if v.NativeKernel != "" {
			fmt.Fprintf(b, " nativeKernel=%s", v.NativeKernel)
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.HistogramQuantileNative:
		gb := make([]string, len(v.GroupBy))
		for i, e := range v.GroupBy {
			if i < len(v.GroupByAliases) && v.GroupByAliases[i] != "" {
				gb[i] = fmt.Sprintf("%s AS %s", printExpr(e), v.GroupByAliases[i])
			} else {
				gb[i] = printExpr(e)
			}
		}
		if v.PhiExpr != nil {
			fmt.Fprintf(b, "%sHistogramQuantileNative phi=%s", indent, printExpr(v.PhiExpr))
		} else {
			fmt.Fprintf(b, "%sHistogramQuantileNative phi=%s", indent, strconv.FormatFloat(v.Phi, 'g', -1, 64))
		}
		if len(gb) > 0 {
			fmt.Fprintf(b, " groupBy=[%s]", strings.Join(gb, ", "))
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.HistogramQuantiles:
		fmt.Fprintf(b, "%sHistogramQuantiles label=%s levels=%s\n", indent, v.LabelName, printHistogramQuantileLevels(v.Levels))
		if v.Histogram != nil {
			*visited = append(*visited, v.Histogram.Input)
			printNode(b, v.Histogram, depth+1)
		}
	case *chplan.HistogramQuantilesNative:
		fmt.Fprintf(b, "%sHistogramQuantilesNative label=%s levels=%s\n", indent, v.LabelName, printHistogramQuantileLevels(v.Levels))
		if v.Histogram != nil {
			*visited = append(*visited, v.Histogram.Input)
			printNode(b, v.Histogram, depth+1)
		}
	case *chplan.HistogramProjection:
		// Only the projection's own output list is printed. The nine
		// Histogram*Column source names are a mechanical function of the
		// schema (and their output aliases are fixed constants), so
		// spelling them in every golden would bury the one thing that
		// varies between two histogram-valued plans: which columns the
		// canonical quartet is bound from.
		gb := make([]string, len(v.GroupBy))
		for i, e := range v.GroupBy {
			if i < len(v.GroupByAliases) && v.GroupByAliases[i] != "" {
				gb[i] = fmt.Sprintf("%s AS %s", printExpr(e), v.GroupByAliases[i])
			} else {
				gb[i] = printExpr(e)
			}
		}
		fmt.Fprintf(b, "%sHistogramProjection", indent)
		if len(gb) > 0 {
			fmt.Fprintf(b, " project=[%s]", strings.Join(gb, ", "))
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.RangeWindowGridNativeInstant:
		fmt.Fprintf(b, "%sRangeWindowGridNativeInstant func=%s range=%s anchor=%s",
			indent, v.Func, v.Range, v.Anchor.UTC().Format(time.RFC3339Nano))
		if v.Offset != 0 {
			fmt.Fprintf(b, " offset=%s", v.Offset)
		}
		if v.TimestampColumn != "" {
			fmt.Fprintf(b, " ts=%s", v.TimestampColumn)
		}
		if v.ValueColumn != "" {
			fmt.Fprintf(b, " value=%s", v.ValueColumn)
		}
		if len(v.GroupBy) > 0 {
			gb := make([]string, len(v.GroupBy))
			for i, e := range v.GroupBy {
				gb[i] = printExpr(e)
			}
			fmt.Fprintf(b, " groupBy=[%s]", strings.Join(gb, ", "))
		}
		if len(v.Scalars) > 0 {
			fmt.Fprintf(b, " scalars=%v", v.Scalars)
		}
		b.WriteString("\n")
		printChild(b, visited, v.Input, depth+1)
	case *chplan.HistogramVectorJoin:
		fmt.Fprintf(b, "%sHistogramVectorJoin match=%s card=%s",
			indent, printVectorMatch(v.Match), printVectorCard(v.Card))
		if len(v.Include) > 0 {
			fmt.Fprintf(b, " include=[%s]", strings.Join(v.Include, ", "))
		}
		if v.StepAligned {
			b.WriteString(" stepAligned")
		}
		if v.DropsName {
			b.WriteString(" dropsName")
		}
		b.WriteString("\n")
		printChild(b, visited, v.Left, depth+1)
		printChild(b, visited, v.Right, depth+1)
	case *chplan.HistogramFloatVectorJoin:
		fmt.Fprintf(b, "%sHistogramFloatVectorJoin match=%s card=%s",
			indent, printVectorMatch(v.Match), printVectorCard(v.Card))
		if len(v.Include) > 0 {
			fmt.Fprintf(b, " include=[%s]", strings.Join(v.Include, ", "))
		}
		if v.StepAligned {
			b.WriteString(" stepAligned")
		}
		if v.LeftIsRHS {
			b.WriteString(" leftIsRHS")
		}
		if v.DropsName {
			b.WriteString(" dropsName")
		}
		b.WriteString("\n")
		printChild(b, visited, v.Left, depth+1)
		printChild(b, visited, v.Right, depth+1)
	case *chplan.MixedVectorJoin:
		fmt.Fprintf(b, "%sMixedVectorJoin match=%s card=%s",
			indent, printVectorMatch(v.Match), printVectorCard(v.Card))
		if len(v.Include) > 0 {
			fmt.Fprintf(b, " include=[%s]", strings.Join(v.Include, ", "))
		}
		if v.StepAligned {
			b.WriteString(" stepAligned")
		}
		b.WriteString("\n")
		printChild(b, visited, v.Left, depth+1)
		printChild(b, visited, v.Right, depth+1)
	default:
		// Every node kind must have a printer arm: an opaque leaf would hide
		// the whole subtree beneath it from the `-- chplan --` golden layer,
		// which is exactly the drift this printer exists to catch.
		panic(fmt.Sprintf("chplan_print: no printer arm for %T — add one above so its subtree stays visible to the goldens", n))
	}
}

func printExpr(e chplan.Expr) string {
	if e == nil {
		return "<nil>"
	}
	switch v := e.(type) {
	case *chplan.ColumnRef:
		if v.Qualifier != "" {
			return fmt.Sprintf("%s.%s", v.Qualifier, v.Name)
		}
		return v.Name
	case *chplan.LitString:
		return strconv.Quote(v.V)
	case *chplan.InlineString:
		// Inline string literal (emitted verbatim, not as a `?` param).
		// Rendered like LitString in the IR view — the inline-vs-param
		// distinction is an emit detail, not a plan-shape one.
		return strconv.Quote(v.V)
	case *chplan.LitInt:
		return strconv.FormatInt(v.V, 10)
	case *chplan.LitFloat:
		return strconv.FormatFloat(v.V, 'g', -1, 64)
	case *chplan.LitBool:
		return strconv.FormatBool(v.V)
	case *chplan.LitNull:
		return "NULL"
	case *chplan.Binary:
		return fmt.Sprintf("(%s %s %s)", printExpr(v.Left), v.Op, printExpr(v.Right))
	case *chplan.InList:
		items := make([]string, len(v.List))
		for i, e := range v.List {
			items[i] = printExpr(e)
		}
		op := "IN"
		if v.Negated {
			op = "NOT IN"
		}
		return fmt.Sprintf("(%s %s (%s))", printExpr(v.Left), op, strings.Join(items, ", "))
	case *chplan.FuncCall:
		args := make([]string, len(v.Args))
		for i, a := range v.Args {
			args[i] = printExpr(a)
		}
		return fmt.Sprintf("%s(%s)", fnDisplayName(v.Fn), strings.Join(args, ", "))
	case *chplan.MapAccess:
		return fmt.Sprintf("%s[%s]", printExpr(v.Map), printExpr(v.Key))
	case *chplan.FieldAccess:
		// MaterializedColumn being non-empty diverts the emitter off the
		// JSON-path extraction and onto a plain column read, and
		// MaterializedColumnNumeric decides whether that column is read
		// as a number or a string — two different SQL shapes the IR
		// snapshot could not previously distinguish.
		if v.MaterializedColumn == "" {
			return fmt.Sprintf("%s[%q]", printExpr(v.Source), v.Path)
		}
		kind := "str"
		if v.MaterializedColumnNumeric {
			kind = "num"
		}
		return fmt.Sprintf("%s[%q materialized=%s:%s]", printExpr(v.Source), v.Path, v.MaterializedColumn, kind)
	case *chplan.MapWithoutKeys:
		return fmt.Sprintf("mapWithout(%s, [%s])", printExpr(v.Map), strings.Join(v.Keys, ", "))
	case *chplan.MapWithoutEmptyValues:
		return fmt.Sprintf("mapWithoutEmpty(%s)", printExpr(v.Map))
	case *chplan.LabelReplace:
		return fmt.Sprintf("labelReplace(%s, dst=%q, replacement=%q, src=%q, regex=%q, emptyReplacement=%q%s%s%s)",
			printExpr(v.Map), v.Dst, v.Replacement, v.Src, v.Regex, v.EmptyReplacement,
			printLabelReplaceProbedRegex(v.ProbedRegex),
			printLabelReplaceSegments(v.Segments),
			printLabelReplaceKeepsUnmatched(v.KeepsUnmatched))
	case *chplan.LabelJoin:
		return fmt.Sprintf("labelJoin(%s, dst=%q, separator=%q, srcs=[%s])",
			printExpr(v.Map), v.Dst, v.Separator, strings.Join(v.Srcs, ", "))
	case *chplan.LineContent:
		flags := ""
		if v.IsRegex {
			flags += "regex"
		} else {
			flags += "substr"
		}
		if v.Negated {
			flags += ",not"
		}
		if v.TextIndexPrefilter {
			flags += ",textIndexPrefilter"
		}
		return fmt.Sprintf("lineContent(%s, %q, %s)", printExpr(v.Source), v.Pattern, flags)
	case *chplan.NestedArrayExists:
		switch v.Presence {
		case chplan.PresenceHasKey:
			if v.Key == "" {
				return fmt.Sprintf("nestedArrayNotEmpty(%s.%s)", v.Column, v.SubField)
			}
			return fmt.Sprintf("nestedArrayExists(%s.%s hasKey %q)",
				v.Column, v.SubField, v.Key)
		case chplan.PresenceLacksKey:
			if v.Key == "" {
				return fmt.Sprintf("nestedArrayEmpty(%s.%s)", v.Column, v.SubField)
			}
			return fmt.Sprintf("nestedArrayExists(%s.%s lacksKey %q)",
				v.Column, v.SubField, v.Key)
		}
		elem := fmt.Sprintf("%s.%s", v.Column, v.SubField)
		if v.Key != "" {
			// A map-key lookup; a direct-subfield comparison (nested
			// intrinsics like event:name → Events.Name) has none.
			elem = fmt.Sprintf("%s[%q]", elem, v.Key)
		}
		if v.Numeric {
			elem = "toFloat64OrNull(" + elem + ")"
		}
		return fmt.Sprintf("nestedArrayExists(%s %s %s)", elem, v.Op, printExpr(v.Value))
	case *chplan.Lambda:
		if len(v.Params) == 1 {
			return fmt.Sprintf("%s -> %s", v.Params[0], printExpr(v.Body))
		}
		return fmt.Sprintf("(%s) -> %s", strings.Join(v.Params, ", "), printExpr(v.Body))
	case *chplan.BareIdent:
		return v.Name
	case *chplan.Subscript:
		return fmt.Sprintf("%s[%s]", printExpr(v.Container), printExpr(v.Key))
	case *chplan.ScalarSubquery:
		// Embedded plan flattened onto one line ("; "-joined) — Expr
		// rendering is single-line by contract, and the subplan detail
		// stays greppable in the fixture's chplan section.
		var sb strings.Builder
		printNode(&sb, v.Input, 0)
		flat := strings.TrimRight(sb.String(), "\n")
		flat = strings.Join(strings.Fields(strings.ReplaceAll(flat, "\n", " ; ")), " ")
		return fmt.Sprintf("scalarSubquery{%s}", flat)
	case *chplan.InSubquery:
		// Same one-line flattening as ScalarSubquery: the membership plan
		// (e.g. a spanset-aggregate operand's trace cohort) stays visible in
		// the IR snapshot instead of collapsing to an opaque token.
		var sb strings.Builder
		printNode(&sb, v.Subquery, 0)
		flat := strings.TrimRight(sb.String(), "\n")
		flat = strings.Join(strings.Fields(strings.ReplaceAll(flat, "\n", " ; ")), " ")
		return fmt.Sprintf("(%s IN {%s})", printExpr(v.Left), flat)
	case *chplan.WindowExpr:
		args := make([]string, len(v.Args))
		for i, a := range v.Args {
			args[i] = printExpr(a)
		}
		partitionBy := make([]string, len(v.PartitionBy))
		for i, p := range v.PartitionBy {
			partitionBy[i] = printExpr(p)
		}
		return fmt.Sprintf("%s(%s) OVER (PARTITION BY [%s])",
			fnDisplayName(v.Fn), strings.Join(args, ", "), strings.Join(partitionBy, ", "))
	case *chplan.BoundedTraceScope:
		// One-line greppable form: the gate shows on each leaf Filter of a
		// bounded structure-tab row source so the IR snapshot proves the
		// closures are seeded from the top-N set, not the whole window. The
		// window suffix (when set) shows the top-N RANKING is itself bounded to
		// [start, end] — the #1109 GAP-3 rank-in-window fix.
		if v.WindowStartNano != 0 || v.WindowEndNano != 0 {
			return fmt.Sprintf("(%s IN topNewestRootTraces(%d, window=[%d,%d]))", v.TraceIDColumn, v.TraceLimit, v.WindowStartNano, v.WindowEndNano)
		}
		return fmt.Sprintf("(%s IN topNewestRootTraces(%d))", v.TraceIDColumn, v.TraceLimit)
	default:
		return fmt.Sprintf("<unknown:%T>", e)
	}
}

func printAggFunc(a chplan.AggFunc) string {
	args := make([]string, len(a.Args))
	for i, x := range a.Args {
		args[i] = printExpr(x)
	}
	var name strings.Builder
	name.WriteString(fnDisplayName(a.Fn))
	for _, c := range a.Combinators {
		name.WriteString(combinatorDisplayName(c))
	}
	var head string
	if len(a.Params) > 0 {
		ps := make([]string, len(a.Params))
		for i, p := range a.Params {
			ps[i] = printExpr(p)
		}
		head = fmt.Sprintf("%s(%s)(%s)", name.String(), strings.Join(ps, ", "), strings.Join(args, ", "))
	} else {
		head = fmt.Sprintf("%s(%s)", name.String(), strings.Join(args, ", "))
	}
	if a.Alias != "" {
		return head + " AS " + a.Alias
	}
	return head
}

// fnDisplayName renders a sealed FuncCall/AggFunc identity as its Go symbol
// for readable IR snapshots.
func fnDisplayName(fn chplan.Fn) string {
	if goName, ok := fnGoNames[fn]; ok {
		return goName
	}
	// No entry means fnGoNames has fallen behind chplan/fn.go's const
	// block — TestFnGoNames_CoversEveryDeclaredFn catches that; fall back
	// to the raw value so the dump still shows something instead of
	// silently dropping the function name.
	return string(fn)
}

// combinatorDisplayName renders a sealed AggFunc combinator suffix for
// readable IR snapshots — printAggFunc appends it directly onto the base
// Fn's own Go-symbol display name (fnDisplayName), so
// `AggFunc{Fn: FnArgMin, Combinators: []AggCombinator{CombIf}}` prints as
// `FnArgMinIf(...)`, byte-identical to the single combined Fn symbol this
// shape rendered as before the structural Combinators split (#2280) — the
// IR snapshot corpus documents PLAN SHAPE, not this representation
// change, so it must stay unchanged.
func combinatorDisplayName(c chplan.AggCombinator) string {
	if suffix, ok := combinatorGoNames[c]; ok {
		return suffix
	}
	// No entry means combinatorGoNames has fallen behind
	// aggregate.go's AggCombinator const block —
	// TestCombinatorGoNames_CoversEveryDeclaredAggCombinator catches
	// that; fall back to the raw value so the dump still shows
	// something instead of silently dropping the suffix.
	return string(c)
}

// combinatorGoNames maps every chplan.AggCombinator constant
// (internal/chplan/aggregate.go) to the suffix printAggFunc appends to
// the base Fn's display name — a display-only mirror of chsql's
// combinatorSuffixes (internal/chsql/fnresolution.go), ratcheted by
// TestCombinatorGoNames_CoversEveryDeclaredAggCombinator the same way
// fnGoNames is ratcheted against fn.go's const block.
var combinatorGoNames = map[chplan.AggCombinator]string{
	chplan.CombIf:      "If",
	chplan.CombOrNull:  "OrNull",
	chplan.CombForEach: "ForEach",
}

// fnGoNames maps every chplan.Fn constant (internal/chplan/fn.go) to its
// Go identifier, purely for IR-snapshot readability — the printer's own
// choice about how to label a symbol, not a resolution table like
// chsql's fnResolutions. TestFnGoNames_CoversEveryDeclaredFn (in
// chplan_print_fn_names_test.go) ratchets it against fn.go's const block
// the same way chsql's fnresolution_completeness_test.go ratchets
// fnResolutions, so a new Fn constant with no entry here fails loudly
// instead of silently printing its raw CH spelling.
var fnGoNames = map[chplan.Fn]string{
	chplan.FnArray:                            "FnArray",
	chplan.FnArrayAvg:                         "FnArrayAvg",
	chplan.FnArrayConcat:                      "FnArrayConcat",
	chplan.FnArrayCumSum:                      "FnArrayCumSum",
	chplan.FnArrayCumSumNonNegative:           "FnArrayCumSumNonNegative",
	chplan.FnArrayDifference:                  "FnArrayDifference",
	chplan.FnArrayFill:                        "FnArrayFill",
	chplan.FnArraySplit:                       "FnArraySplit",
	chplan.FnArrayWithConstant:                "FnArrayWithConstant",
	chplan.FnArrayDistinct:                    "FnArrayDistinct",
	chplan.FnArrayElement:                     "FnArrayElement",
	chplan.FnArrayEnumerate:                   "FnArrayEnumerate",
	chplan.FnArrayExists:                      "FnArrayExists",
	chplan.FnArrayFilter:                      "FnArrayFilter",
	chplan.FnArrayFlatten:                     "FnArrayFlatten",
	chplan.FnArrayFold:                        "FnArrayFold",
	chplan.FnArrayJoin:                        "FnArrayJoin",
	chplan.FnArrayMap:                         "FnArrayMap",
	chplan.FnArrayMax:                         "FnArrayMax",
	chplan.FnArrayMin:                         "FnArrayMin",
	chplan.FnArrayPopBack:                     "FnArrayPopBack",
	chplan.FnArrayPopFront:                    "FnArrayPopFront",
	chplan.FnArrayPushFront:                   "FnArrayPushFront",
	chplan.FnArrayPushBack:                    "FnArrayPushBack",
	chplan.FnArrayReduce:                      "FnArrayReduce",
	chplan.FnArrayReduceInRanges:              "FnArrayReduceInRanges",
	chplan.FnArrayResize:                      "FnArrayResize",
	chplan.FnArrayReverse:                     "FnArrayReverse",
	chplan.FnArraySlice:                       "FnArraySlice",
	chplan.FnArraySort:                        "FnArraySort",
	chplan.FnArrayStringConcat:                "FnArrayStringConcat",
	chplan.FnArraySum:                         "FnArraySum",
	chplan.FnArrayZip:                         "FnArrayZip",
	chplan.FnEmptyArrayFloat64:                "FnEmptyArrayFloat64",
	chplan.FnArrayHas:                         "FnArrayHas",
	chplan.FnIndexOf:                          "FnIndexOf",
	chplan.FnRange:                            "FnRange",
	chplan.FnTransform:                        "FnTransform",
	chplan.FnTuple:                            "FnTuple",
	chplan.FnTupleElement:                     "FnTupleElement",
	chplan.FnMap:                              "FnMap",
	chplan.FnMapApply:                         "FnMapApply",
	chplan.FnMapMerge:                         "FnMapMerge",
	chplan.FnMapContainsKey:                   "FnMapContainsKey",
	chplan.FnMapKeysContain:                   "FnMapKeysContain",
	chplan.FnMapFilter:                        "FnMapFilter",
	chplan.FnMapFromArrays:                    "FnMapFromArrays",
	chplan.FnMapKeys:                          "FnMapKeys",
	chplan.FnMapSort:                          "FnMapSort",
	chplan.FnMapUpdate:                        "FnMapUpdate",
	chplan.FnMapValues:                        "FnMapValues",
	chplan.FnChar:                             "FnChar",
	chplan.FnCoalesce:                         "FnCoalesce",
	chplan.FnConcat:                           "FnConcat",
	chplan.FnCountSubstrings:                  "FnCountSubstrings",
	chplan.FnRegexExtractFirst:                "FnRegexExtractFirst",
	chplan.FnRegexExtractAll:                  "FnRegexExtractAll",
	chplan.FnRegexExtractAllGroupsHorizontal:  "FnRegexExtractAllGroupsHorizontal",
	chplan.FnRegexExtractGroups:               "FnRegexExtractGroups",
	chplan.FnExtractKeyValuePairs:             "FnExtractKeyValuePairs",
	chplan.FnIsValidJSON:                      "FnIsValidJSON",
	chplan.FnJSONExtractKeysAndValuesRaw:      "FnJSONExtractKeysAndValuesRaw",
	chplan.FnJSONExtract:                      "FnJSONExtract",
	chplan.FnJSONExtractString:                "FnJSONExtractString",
	chplan.FnLeftPad:                          "FnLeftPad",
	chplan.FnLength:                           "FnLength",
	chplan.FnLower:                            "FnLower",
	chplan.FnRegexMatch:                       "FnRegexMatch",
	chplan.FnNullIf:                           "FnNullIf",
	chplan.FnParseTimeDelta:                   "FnParseTimeDelta",
	chplan.FnStringPosition:                   "FnStringPosition",
	chplan.FnReplaceAll:                       "FnReplaceAll",
	chplan.FnRegexReplaceAll:                  "FnRegexReplaceAll",
	chplan.FnRegexReplaceFirst:                "FnRegexReplaceFirst",
	chplan.FnStartsWith:                       "FnStartsWith",
	chplan.FnSubstring:                        "FnSubstring",
	chplan.FnToJSONString:                     "FnToJSONString",
	chplan.FnToString:                         "FnToString",
	chplan.FnSipHash128:                       "FnSipHash128",
	chplan.FnToLowCardinality:                 "FnToLowCardinality",
	chplan.FnXxHash64:                         "FnXxHash64",
	chplan.FnGreatest:                         "FnGreatest",
	chplan.FnLeast:                            "FnLeast",
	chplan.FnIf:                               "FnIf",
	chplan.FnIfNull:                           "FnIfNull",
	chplan.FnIndexHint:                        "FnIndexHint",
	chplan.FnIdentity:                         "FnIdentity",
	chplan.FnIsInfinite:                       "FnIsInfinite",
	chplan.FnIsNaN:                            "FnIsNaN",
	chplan.FnBitAnd:                           "FnBitAnd",
	chplan.FnIsNotNull:                        "FnIsNotNull",
	chplan.FnMultiIf:                          "FnMultiIf",
	chplan.FnNot:                              "FnNot",
	chplan.FnThrowIf:                          "FnThrowIf",
	chplan.FnTimeSeriesTagsToGroup:            "FnTimeSeriesTagsToGroup",
	chplan.FnTimeSeriesGroupToTags:            "FnTimeSeriesGroupToTags",
	chplan.FnTimeSeriesThrowDuplicateSeriesIf: "FnTimeSeriesThrowDuplicateSeriesIf",
	chplan.FnAccurateCastOrNull:               "FnAccurateCastOrNull",
	chplan.FnAssumeNotNull:                    "FnAssumeNotNull",
	chplan.FnCast:                             "FnCast",
	chplan.FnParseDateTime64BestEffort:        "FnParseDateTime64BestEffort",
	chplan.FnReinterpretAsFloat64:             "FnReinterpretAsFloat64",
	chplan.FnReinterpretAsUInt64:              "FnReinterpretAsUInt64",
	chplan.FnToFloat64:                        "FnToFloat64",
	chplan.FnToFloat64OrNull:                  "FnToFloat64OrNull",
	chplan.FnToFloat64OrZero:                  "FnToFloat64OrZero",
	chplan.FnToInt64:                          "FnToInt64",
	chplan.FnToInt64OrNull:                    "FnToInt64OrNull",
	chplan.FnToInt64OrZero:                    "FnToInt64OrZero",
	chplan.FnToIntervalNanosecond:             "FnToIntervalNanosecond",
	chplan.FnToNullable:                       "FnToNullable",
	chplan.FnToUInt32:                         "FnToUInt32",
	chplan.FnToUInt64:                         "FnToUInt64",
	chplan.FnToUInt64OrZero:                   "FnToUInt64OrZero",
	chplan.FnArrayFirstIndex:                  "FnArrayFirstIndex",
	chplan.FnArrayLastIndex:                   "FnArrayLastIndex",
	chplan.FnBase64Encode:                     "FnBase64Encode",
	chplan.FnBitOr:                            "FnBitOr",
	chplan.FnCountMatches:                     "FnCountMatches",
	chplan.FnDecodeURLFormComponent:           "FnDecodeURLFormComponent",
	chplan.FnEncodeURLFormComponent:           "FnEncodeURLFormComponent",
	chplan.FnEndsWith:                         "FnEndsWith",
	chplan.FnFormatDateTime:                   "FnFormatDateTime",
	chplan.FnGoRunes:                          "FnGoRunes",
	chplan.FnHex:                              "FnHex",
	chplan.FnIsValidUTF8:                      "FnIsValidUTF8",
	chplan.FnLeftPadUTF8:                      "FnLeftPadUTF8",
	chplan.FnLengthUTF8:                       "FnLengthUTF8",
	chplan.FnLowerUTF8:                        "FnLowerUTF8",
	chplan.FnReinterpretAsUInt8:               "FnReinterpretAsUInt8",
	chplan.FnRepeat:                           "FnRepeat",
	chplan.FnReplaceOne:                       "FnReplaceOne",
	chplan.FnRightPadUTF8:                     "FnRightPadUTF8",
	chplan.FnSplitByString:                    "FnSplitByString",
	chplan.FnSubstringUTF8:                    "FnSubstringUTF8",
	chplan.FnToUInt8:                          "FnToUInt8",
	chplan.FnTranslateUTF8:                    "FnTranslateUTF8",
	chplan.FnTrimBoth:                         "FnTrimBoth",
	chplan.FnTrimLeft:                         "FnTrimLeft",
	chplan.FnTrimRight:                        "FnTrimRight",
	chplan.FnTryBase64Decode:                  "FnTryBase64Decode",
	chplan.FnUpperUTF8:                        "FnUpperUTF8",
	chplan.FnToIPv4:                           "FnToIPv4",
	chplan.FnToIPv4OrNull:                     "FnToIPv4OrNull",
	chplan.FnToIPv6:                           "FnToIPv6",
	chplan.FnToIPv6OrNull:                     "FnToIPv6OrNull",
	chplan.FnIsIPv6String:                     "FnIsIPv6String",
	chplan.FnAddSeconds:                       "FnAddSeconds",
	chplan.FnDateDiff:                         "FnDateDiff",
	chplan.FnFromUnixNanos:                    "FnFromUnixNanos",
	chplan.FnFromUnixMicros:                   "FnFromUnixMicros",
	chplan.FnFromUnixMillis:                   "FnFromUnixMillis",
	chplan.FnFromUnixSeconds:                  "FnFromUnixSeconds",
	chplan.FnNow:                              "FnNow",
	chplan.FnNow64:                            "FnNow64",
	chplan.FnToUnixMillis:                     "FnToUnixMillis",
	chplan.FnToUnixNanos:                      "FnToUnixNanos",
	chplan.FnAbs:                              "FnAbs",
	chplan.FnBitShiftLeft:                     "FnBitShiftLeft",
	chplan.FnBitShiftRight:                    "FnBitShiftRight",
	chplan.FnCeil:                             "FnCeil",
	chplan.FnExp:                              "FnExp",
	chplan.FnFloor:                            "FnFloor",
	chplan.FnTrunc:                            "FnTrunc",
	chplan.FnLn:                               "FnLn",
	chplan.FnLog2:                             "FnLog2",
	chplan.FnLog10:                            "FnLog10",
	chplan.FnIntDiv:                           "FnIntDiv",
	chplan.FnModulo:                           "FnModulo",
	chplan.FnPow:                              "FnPow",
	chplan.FnRound:                            "FnRound",
	chplan.FnSign:                             "FnSign",
	chplan.FnSqrt:                             "FnSqrt",
	chplan.FnAcos:                             "FnAcos",
	chplan.FnAcosh:                            "FnAcosh",
	chplan.FnAsin:                             "FnAsin",
	chplan.FnAsinh:                            "FnAsinh",
	chplan.FnAtan:                             "FnAtan",
	chplan.FnAtanh:                            "FnAtanh",
	chplan.FnCos:                              "FnCos",
	chplan.FnCosh:                             "FnCosh",
	chplan.FnSin:                              "FnSin",
	chplan.FnSinh:                             "FnSinh",
	chplan.FnTan:                              "FnTan",
	chplan.FnTanh:                             "FnTanh",
	chplan.FnDegrees:                          "FnDegrees",
	chplan.FnRadians:                          "FnRadians",
	chplan.FnPromPredictLinearGrid:            "FnPromPredictLinearGrid",
	chplan.FnAny:                              "FnAny",
	chplan.FnArgMax:                           "FnArgMax",
	chplan.FnArgMin:                           "FnArgMin",
	chplan.FnAvg:                              "FnAvg",
	chplan.FnCount:                            "FnCount",
	chplan.FnCountEqual:                       "FnCountEqual",
	chplan.FnGroupArray:                       "FnGroupArray",
	chplan.FnGroupUniqArrayArray:              "FnGroupUniqArrayArray",
	chplan.FnMax:                              "FnMax",
	chplan.FnMin:                              "FnMin",
	chplan.FnMinSkipNaN:                       "FnMinSkipNaN",
	chplan.FnMaxSkipNaN:                       "FnMaxSkipNaN",
	chplan.FnQuantile:                         "FnQuantile",
	chplan.FnQuantiles:                        "FnQuantiles",
	chplan.FnStddevPop:                        "FnStddevPop",
	chplan.FnSum:                              "FnSum",
	chplan.FnSumForEach:                       "FnSumForEach",
	chplan.FnSumMap:                           "FnSumMap",
	chplan.FnUniqCombined64:                   "FnUniqCombined64",
	chplan.FnUniqExact:                        "FnUniqExact",
	chplan.FnUniqUpTo:                         "FnUniqUpTo",
	chplan.FnVarPop:                           "FnVarPop",
}

func printVectorMatch(m chplan.VectorMatch) string {
	out := "default"
	if len(m.Labels) > 0 || m.On {
		kind := "ignoring"
		if m.On {
			kind = "on"
		}
		out = fmt.Sprintf("%s(%s)", kind, strings.Join(m.Labels, ","))
	}
	return out + printMatchNames(m.Names)
}

// printMatchNames renders how a join reads its operands' metric names:
// nothing for the zero value, else the sides whose series can differ in
// their name alone and whether the wire-name expression is set.
func printMatchNames(n chplan.MatchNames) string {
	var parts []string
	if n.LeftVaries {
		parts = append(parts, "leftVaries")
	}
	if n.RightVaries {
		parts = append(parts, "rightVaries")
	}
	if n.Wire != nil {
		parts = append(parts, "wire")
	}
	if len(parts) == 0 {
		return ""
	}
	return " names[" + strings.Join(parts, ",") + "]"
}

func printVectorCard(c chplan.VectorCard) string {
	switch c {
	case chplan.CardOneToOne:
		return "one-to-one"
	case chplan.CardManyToOne:
		return "many-to-one"
	case chplan.CardOneToMany:
		return "one-to-many"
	}
	return "unknown"
}

// printPerTraceLookback renders a TraceQL metrics node's PerTraceLookback —
// the widening its per-trace subqueries read beyond the RangeWindow input
// span — when it is set. The bound itself is applied at emit time, so the
// lookback is the only trace of it the IR carries.
func printPerTraceLookback(b *strings.Builder, lookback time.Duration) {
	if lookback != 0 {
		fmt.Fprintf(b, " perTraceLookback=%s", lookback)
	}
}

// formatGroupByEntry renders one MetricsAggregate / MetricsHistogramOverTime
// group-by entry for the IR snapshot. When the lowering populated a
// display name (the Tempo-canonical wire form, e.g.
// `resource.service.name`) that differs from the SQL alias (the bare
// `service.name`) the snapshot surfaces both via the `AS alias|display`
// suffix so a reader can tell which name the SQL emitter uses (alias)
// vs. which name the Tempo handler surfaces on the wire (display).
// When they agree (e.g. unscoped attributes, intrinsics like `kind`)
// only the alias prints, keeping legacy fixtures byte-stable.
func formatGroupByEntry(expr, alias, display string) string {
	switch {
	case alias == "" && display == "":
		return expr
	case alias == "" || alias == display:
		return fmt.Sprintf("%s AS %s", expr, display)
	case display == "":
		return fmt.Sprintf("%s AS %s", expr, alias)
	default:
		return fmt.Sprintf("%s AS %s|%s", expr, alias, display)
	}
}

// printLabelReplaceProbedRegex renders the rewritten pattern the emitter
// reads capture groups out of, and nothing at all when there is none — so
// every fixture whose regex needed no probe keeps its golden line
// unchanged.
func printLabelReplaceProbedRegex(probed string) string {
	if probed == "" {
		return ""
	}
	return fmt.Sprintf(", probedRegex=%q", probed)
}

// printLabelReplaceKeepsUnmatched renders the flag where it is set.
func printLabelReplaceKeepsUnmatched(keeps bool) string {
	if !keeps {
		return ""
	}
	return ", keepsUnmatched"
}

// printLabelReplaceSegments renders the replacement decomposition a
// label_replace carries when its template references a capture group
// above ClickHouse's `\9` substitution ceiling, or a name several capture
// groups share, and nothing at all otherwise — so the fixtures that take
// the replaceRegexpOne path keep their existing golden line unchanged.
//
// A shared-name reference prints as its carrier indices joined by `|`
// (`$1|$2`), the "first of these with a non-empty capture" selection
// chplan.LabelReplaceSegment.Fallbacks describes. A carrier whose
// participation is read off a synthetic probe group instead of its own
// capture prints that group after an `@` (`$2@$1`), so a golden pins WHICH
// group answers for each carrier and not merely that some probe exists.
func printLabelReplaceSegments(segments []chplan.LabelReplaceSegment) string {
	if len(segments) == 0 {
		return ""
	}
	parts := make([]string, 0, len(segments))
	for _, seg := range segments {
		if seg.Group == chplan.NoCaptureGroup {
			parts = append(parts, fmt.Sprintf("%q", seg.Literal))
			continue
		}
		carriers := append([]int{seg.Group}, seg.Fallbacks...)
		indices := make([]string, 0, len(carriers))
		for i, carrier := range carriers {
			at := fmt.Sprintf("$%d", carrier)
			if i < len(seg.Probes) && seg.Probes[i] != carrier {
				at += fmt.Sprintf("@$%d", seg.Probes[i])
			}
			indices = append(indices, at)
		}
		parts = append(parts, strings.Join(indices, "|"))
	}
	return ", segments=[" + strings.Join(parts, ", ") + "]"
}

// overlapLabel renders a TraceOverlap's windows: the statement window a
// trace overlaps and the trace window its extent is read over.
func overlapLabel(o chplan.TraceOverlap) string {
	return fmt.Sprintf("overlap=[%d,%d] trace=[%d,%d]", o.WindowStartNano, o.WindowEndNano, o.TraceStartNano, o.TraceEndNano)
}

// printSeriesKey renders a node's per-series key request, if any, with its
// relabel.
func printSeriesKey(b *strings.Builder, k *chplan.SeriesKey) {
	if k == nil {
		return
	}
	fmt.Fprintf(b, " seriesKey=[%s]", strings.Join(k.Order, ", "))
	if k.Relabel != nil {
		fmt.Fprintf(b, " relabel=%s AS %s", printExpr(k.Relabel.Expr), k.Relabel.Alias)
	}
}
