package chsql

// allOf renders the conjunction of conds as nested if()s,
// `if(c1, if(c2, c3, 0), 0)`: true where every cond is, false otherwise.
// Read as a condition — an if() or multiIf() condition, an aggregate's -If
// condition, a filter — it answers as `c1 AND c2 AND c3` does for any
// conds, NULL included, because both are true on exactly the same rows.
// Read as a value it equals the `and` for conds that are non-nullable UInt8
// 0/1 tests (a comparison, isFinite, not() of one, or an allOf of them),
// which is what every caller passes.
//
// The emitters spell a row-level conjunction outside a filter clause and a
// lambda body this way because ClickHouse's analyzer answers an `and` of
// comparisons there with its compare-chain pass
// (optimize_and_compare_chain), which walks the operands' whole expression
// trees: over the stacked ladder stages of a histogram quantile that walk
// measured about a third of the request's ClickHouse CPU on 26.3 and 26.8,
// and over a range window's extrapolation about a tenth, for no comparison
// it could add. An `and` in a filter clause keeps And, where it is the
// shape ClickHouse's index analysis reads, and so does an `and` in a lambda
// body, which does not start the walk. chplan.AllOf is the same spelling
// for the lowerings, which build plan expressions.
func allOf(conds ...Frag) Frag {
	last := len(conds) - 1
	all := conds[last]
	for i := last - 1; i >= 0; i-- {
		all = If(conds[i], all, InlineLit(0))
	}
	return all
}

// anyOf is the disjunction of conds as nested ifs, `if(a, 1, if(b, 1, c))`.
//
// An `a = 0 OR b` costs the analysis more than its nodes: ClickHouse looks in
// every OR for a chain of equalities to turn into an IN, and hashes the
// operand of each equality it finds with every query beneath the column.
func anyOf(conds ...Frag) Frag {
	last := len(conds) - 1
	any := conds[last]
	for i := last - 1; i >= 0; i-- {
		any = If(conds[i], InlineLit(1), any)
	}
	return any
}
