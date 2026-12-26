package chsql

import (
	"slices"

	"github.com/tsouza/cerberus/internal/chplan"
)

// withSortKeyPrunes returns conjuncts with, before every positive label
// matcher whose subject falls back from a sorting-key column to an attribute
// map, a membership condition on that column alone.
//
// Such a matcher (`service_name="api"`, `service_name=~"api|web"`) compares
//
//	coalesce(nullIf(<column>, ''), <map lookup>)
//
// with a finite set of literals S. ClickHouse's key analysis cannot see the
// column through the coalesce, so the matcher alone prunes no granule. A
// row it accepts has the column either in S or empty, because a non-empty
// column is the coalesce's value, so
//
//	<column> IN (S..., '')
//
// holds for every such row. The condition is a primary-key condition, it reads
// no wide column, and the matcher it accompanies still decides the row. A
// negated matcher accepts every column value outside S and gets none.
func withSortKeyPrunes(conjuncts []chplan.Expr, shape TableShape) []chplan.Expr {
	var out []chplan.Expr
	for i, c := range conjuncts {
		prune, ok := sortKeyPrune(c, shape)
		if !ok {
			if out != nil {
				out = append(out, c)
			}
			continue
		}
		if out == nil {
			out = append(make([]chplan.Expr, 0, len(conjuncts)+1), conjuncts[:i]...)
		}
		out = append(out, prune, c)
	}
	if out == nil {
		return conjuncts
	}
	return out
}

// sortKeyPrune returns the membership condition withSortKeyPrunes puts
// before conjunct e, or ok=false when e is not a positive matcher over a
// fallback from a sorting-key column of shape to a map.
func sortKeyPrune(e chplan.Expr, shape TableShape) (prune chplan.Expr, ok bool) {
	matcher, ok := e.(*chplan.Binary)
	if !ok {
		return nil, false
	}
	column, ok := fallbackColumn(matcher.Left)
	if !ok || !shape.IsSortColumn(column.Name) {
		return nil, false
	}
	accepted, ok := matcherLiteralSet(matcher)
	if !ok {
		return nil, false
	}
	if !slices.Contains(accepted, "") {
		accepted = append(slices.Clone(accepted), "")
	}
	members := make([]chplan.Expr, len(accepted))
	for i, v := range accepted {
		members[i] = &chplan.LitString{V: v}
	}
	return &chplan.InList{Left: column, List: members}, true
}

// fallbackColumn returns the column a label value reads first when the value
// is a coalesce over that column with its empty value nulled out, or ok=false
// when e has another shape.
func fallbackColumn(e chplan.Expr) (column *chplan.ColumnRef, ok bool) {
	value, ok := e.(*chplan.FuncCall)
	if !ok || value.Fn != chplan.FnCoalesce || len(value.Args) == 0 {
		return nil, false
	}
	first, ok := value.Args[0].(*chplan.FuncCall)
	if !ok || first.Fn != chplan.FnNullIf || len(first.Args) != 2 {
		return nil, false
	}
	if unset, isLit := first.Args[1].(*chplan.LitString); !isLit || unset.V != "" {
		return nil, false
	}
	column, ok = first.Args[0].(*chplan.ColumnRef)
	return column, ok && column.Qualifier == ""
}

// matcherLiteralSet returns the finite set of values the positive matcher m
// accepts, or ok=false when m is negated or accepts no finite set.
func matcherLiteralSet(m *chplan.Binary) (set []string, ok bool) {
	value, ok := m.Right.(*chplan.LitString)
	if !ok {
		return nil, false
	}
	switch m.Op {
	case chplan.OpEq:
		return []string{value.V}, true
	case chplan.OpMatch:
		anchored, ok := anchoredRegexPattern(value).(*chplan.LitString)
		if !ok {
			return nil, false
		}
		return anchoredRegexLiteralSet(anchored.V)
	}
	return nil, false
}
