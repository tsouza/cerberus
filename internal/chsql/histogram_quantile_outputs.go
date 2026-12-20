package chsql

import (
	"strings"

	"github.com/tsouza/cerberus/internal/chplan"
)

// hqOutputValue is the hqOutput.key of the quantile itself.
const hqOutputValue = -1

// hqOutput is one entry of a histogram quantile's select list, under alias
// (none when empty): the group key at index key, the quantile when key is
// hqOutputValue, or expr, which reads no column, when expr is set. projected
// marks an entry a wrapping Project's projection supplies, rendered as that
// Project renders it (projectedExpr).
type hqOutput struct {
	key       int
	expr      chplan.Expr
	alias     string
	projected bool
}

// hqKernelOutputs is the select list a histogram quantile answers on its
// own: each group key under its alias (a key past the end of the alias list
// stays unaliased), then the quantile as `Value`, the Sample contract the
// lowering's wrapping Project consumes.
func hqKernelOutputs(h *chplan.HistogramQuantile) []hqOutput {
	outputs := make([]hqOutput, 0, len(h.GroupBy)+1)
	for i := range h.GroupBy {
		alias := ""
		if i < len(h.GroupByAliases) {
			alias = h.GroupByAliases[i]
		}
		outputs = append(outputs, hqOutput{key: i, alias: alias})
	}
	return append(outputs, hqOutput{key: hqOutputValue, alias: "Value"})
}

// hqSelectOutputs adds outputs to query, whose rows the group keys of h and
// value read, and returns it.
func hqSelectOutputs(query *QueryBuilder, h *chplan.HistogramQuantile, value Frag, outputs []hqOutput) *QueryBuilder {
	for _, output := range outputs {
		var expr chplan.Expr
		switch {
		case output.expr != nil:
			expr = output.expr
		case output.key == hqOutputValue:
			query.SelectAs(value, output.alias)
			continue
		default:
			expr = h.GroupBy[output.key]
		}
		if output.projected && output.alias != "" {
			query.SelectAs(func(b *Builder) { _ = b.Expr(projectedExpr(b, expr)) }, output.alias)
			continue
		}
		query.SelectAs(func(b *Builder) { _ = b.Expr(expr) }, output.alias)
	}
	return query
}

// hqProjectedOutputs returns the select list of p, a Project over the
// histogram quantile h, as h's own select list, and whether p can be
// rendered that way: in h's SELECT, with no SELECT of its own above it.
//
// Each projection must read one of h's outputs as a plain column — a group
// key that is itself a column of the same name, or the quantile — at most
// once each, or read no column at all (the empty metric name, the evaluation
// instant). Read in h's SELECT, a projection's alias is visible to every
// other expression there, so an alias h does not already answer under must
// name nothing those expressions read: no group key, computed phi or
// computed fraction bound, and none of the kernel's own `_cerb_` names.
func hqProjectedOutputs(p *chplan.Project, h *chplan.HistogramQuantile) ([]hqOutput, bool) {
	if len(p.Projections) == 0 || len(p.Replacements) > 0 || p.OneScopeRows || p.SubqueryGrid {
		return nil, false
	}
	keyOf := map[string]int{"Value": hqOutputValue}
	for i, group := range h.GroupBy {
		ref, ok := group.(*chplan.ColumnRef)
		if !ok || i >= len(h.GroupByAliases) || ref.Qualifier != "" || ref.Name != h.GroupByAliases[i] {
			continue
		}
		keyOf[ref.Name] = i
	}
	read := map[string]bool{}
	reads := []chplan.Expr{h.PhiExpr}
	if h.Fraction != nil {
		reads = append(reads, h.Fraction.Lower, h.Fraction.Upper)
	}
	for _, group := range h.GroupBy {
		reads = append(reads, group)
	}
	for _, expr := range reads {
		if expr == nil {
			continue
		}
		chplan.InspectExpr(expr, func(sub chplan.Expr) bool {
			switch ref := sub.(type) {
			case *chplan.ColumnRef:
				read[ref.Name] = true
			case *chplan.BareIdent:
				read[ref.Name] = true
			}
			return true
		})
	}

	outputs := make([]hqOutput, 0, len(p.Projections))
	used := map[int]bool{}
	for _, projection := range p.Projections {
		output := hqOutput{alias: projection.Alias, projected: true}
		answersAs := ""
		if ref, ok := projection.Expr.(*chplan.ColumnRef); ok && ref.Qualifier == "" {
			key, isOutput := keyOf[ref.Name]
			if !isOutput || used[key] {
				return nil, false
			}
			used[key] = true
			output.key, answersAs = key, ref.Name
		} else {
			if readsAnyIdentifier(projection.Expr) {
				return nil, false
			}
			output.expr = projection.Expr
		}
		name := projection.Alias
		if name == "" {
			name = answersAs
		}
		if name != answersAs && (name == "" || read[name] || strings.HasPrefix(name, "_cerb_")) {
			return nil, false
		}
		outputs = append(outputs, output)
	}
	return outputs, true
}

// readsAnyIdentifier reports whether expr reads a column or a bare
// identifier anywhere in it.
func readsAnyIdentifier(expr chplan.Expr) bool {
	found := false
	chplan.InspectExpr(expr, func(sub chplan.Expr) bool {
		switch sub.(type) {
		case *chplan.ColumnRef, *chplan.BareIdent:
			found = true
		}
		return !found
	})
	return found
}
