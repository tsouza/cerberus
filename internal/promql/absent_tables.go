package promql

import (
	"context"
	"slices"
)

// absentTablesKey is the context key [WithAbsentTables] stores under.
type absentTablesKey struct{}

// WithAbsentTables returns ctx carrying tables, metric tables known not to
// exist. A query lowering under ctx builds no name resolution that reads one of
// them ([nameResolution]): a scan over several tables reads them through
// `merge()`, which skips an absent table, where a resolution reads each by
// name and would fail the query with UNKNOWN_TABLE. The selector's regex
// `__name__` matchers are then tested row by row, as when no resolution
// applies.
func WithAbsentTables(ctx context.Context, tables []string) context.Context {
	if len(tables) == 0 {
		return ctx
	}
	return context.WithValue(ctx, absentTablesKey{}, tables)
}

// absentTablesFrom returns the tables [WithAbsentTables] stored in ctx.
func absentTablesFrom(ctx context.Context) []string {
	tables, _ := ctx.Value(absentTablesKey{}).([]string)
	return tables
}

// readsAbsentTable reports whether any of tables is one of absent.
func readsAbsentTable(tables, absent []string) bool {
	return slices.ContainsFunc(tables, func(t string) bool { return slices.Contains(absent, t) })
}
