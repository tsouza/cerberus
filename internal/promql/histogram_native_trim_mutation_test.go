package promql

// NOT KILLABLE — documented, not defended by a test.
//
// histogram_native_trim.go:trimStages:`len(carried)+len(extra)`
// (ARITHMETIC_BASE, `+` -> `-`) is EQUIVALENT. The expression is only the
// capacity hint of `names`, a slice local to trimStages's `forward`
// closure: it is appended to, then passed to forwardedColumns, which only
// ranges over it. A capacity changes no element and no length, so the plan
// is the same under any capacity make accepts. The mutant's capacity is
// never negative: `extra` holds at most three aliases (trimPointAlias and
// the two bound aliases), and `carried` publishes every histogram column
// the fold reads, more than three.
