package chplan

// AllOf is the conjunction of conds spelled as nested if()s,
// `if(c1, if(c2, c3, false), false)`: true where every cond is, false
// otherwise. Read as a condition — an if() or multiIf() condition, a filter,
// the operand of not() feeding one — it answers as `c1 AND c2 AND c3` does
// for any conds, NULL included, because both are true on exactly the same
// rows. Read as a value it equals the `and` for conds that are non-nullable
// UInt8 0/1 tests (a comparison, match, mapContains, startsWith, not() of
// one, or an AllOf of them), which is what every caller passes.
//
// A lowering spells a row-level conjunction it projects this way because
// ClickHouse's analyzer answers an `and` of comparisons in a projection with
// its compare-chain pass (optimize_and_compare_chain), which walks the
// operands' whole expression trees: over a large projection that walk is a
// measurable share of the request's ClickHouse CPU, for no comparison it
// could add. An `and` in a filter clause or a lambda body does not start the
// walk, so those keep Binary{OpAnd}.
//
// A single cond is returned unchanged; AllOf with no conds panics, as a
// conjunction of nothing has no caller.
func AllOf(conds ...Expr) Expr {
	last := len(conds) - 1
	all := conds[last]
	for i := last - 1; i >= 0; i-- {
		all = &FuncCall{Fn: FnIf, Args: []Expr{conds[i], all, &LitBool{V: false}}}
	}
	return all
}
