package promql

import (
	"context"
	"errors"
	"slices"
)

// ErrReadsNoTable is the error a metadata lowering ([LowerMetadataRange],
// [LowerMetadataLabelNames], [LowerMetadataLabelValues]) answers for a
// selector every table of which is known not to exist ([WithAbsentTables])
// or is configured as none: the selector matches no series, and the
// metadata endpoint's answer holds none of it.
var ErrReadsNoTable = errors.New("promql: the selector reads only metric tables that do not exist")

// absentTablesKey is the context key [WithAbsentTables] stores under.
type absentTablesKey struct{}

// WithAbsentTables returns ctx carrying tables, metric tables known not to
// exist. A lowering under ctx reads none of them: a selector reading
// several tables reads the others ([lowerCtx.scanTables]), and no name
// resolution reads one ([nameResolution]), as an absent table holds no
// series. Without it, a scan over several tables reads them through
// `merge()`, which skips an absent table, while every other read names its
// table and fails the query with UNKNOWN_TABLE.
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

// scanTables returns the tables a selector configured to read tables
// reads: every one of them that is configured and not known absent. When
// none is left, the selector matches no series: a metadata lowering
// answers [ErrReadsNoTable], and the metadata endpoint drops the selector,
// while a query lowering reads tables as configured — a query has no plan
// standing for a selector that reads no table — and ClickHouse rejects it
// as it does without the knowledge.
func (c lowerCtx) scanTables(tables []string) ([]string, error) {
	unread := func(t string) bool { return t == "" || slices.Contains(c.absentTables, t) }
	if !slices.ContainsFunc(tables, unread) {
		return tables, nil
	}
	readable := slices.DeleteFunc(slices.Clone(tables), unread)
	switch {
	case len(readable) > 0:
		return readable, nil
	case c.metadataFullRange:
		return nil, ErrReadsNoTable
	default:
		return tables, nil
	}
}
