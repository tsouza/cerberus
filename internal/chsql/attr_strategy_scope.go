package chsql

import "github.com/tsouza/cerberus/internal/chplan"

// The attribute strategies resolve a column by its stored name, but a name
// stops naming the stored column once a layer of the plan defines it again.
// A LogQL range aggregation's per-row stage computes the stream's label map
// — the stored attributes with the synthesised detected_level and the
// parsed labels folded in — and names it ResourceAttributes, the stored
// column's own name; a projection that names a JSON-strategy column's
// output reconstructs it as a Map (projectedExpr). Every layer above reads
// a Map(String, String) under that name. Read through the stored column's
// JSON strategy, a key lookup renders as a JSON subcolumn read and a key
// check as JSONAllPaths, both of which ClickHouse rejects on a Map.
//
// scopeStrategies therefore renders each node under the strategies of the
// scope it reads: the statement's, with every JSON-strategy column that no
// longer carries the stored JSON value in the node's input resolved as a
// Map.

// scopeStrategies returns the strategies n's own SELECT renders under.
func (e *emitter) scopeStrategies(n chplan.Node) SchemaStrategies {
	scoped := e.storedStrategies
	input, ok := scopeInput(n)
	if !ok {
		return scoped
	}
	var attrs AttrStrategies
	for col, strategy := range scoped.Attrs {
		if strategy != AttrStrategyJSON || carriesStoredJSON(input, col) {
			continue
		}
		if attrs == nil {
			attrs = make(AttrStrategies, len(scoped.Attrs))
			for c, s := range scoped.Attrs {
				attrs[c] = s
			}
		}
		attrs[col] = AttrStrategyMap
	}
	if attrs != nil {
		scoped.Attrs = attrs
	}
	return scoped
}

// scopeInput returns the one input n's own SELECT reads its columns from,
// for the nodes whose columns [carriesStoredJSON] can follow. Every other
// node — a Scan reading the table itself, a join reading two inputs —
// renders under the statement's strategies.
func scopeInput(n chplan.Node) (chplan.Node, bool) {
	switch v := n.(type) {
	case *chplan.Filter:
		return v.Input, true
	case *chplan.Project:
		return v.Input, true
	case *chplan.Aggregate:
		return v.Input, true
	case *chplan.RangeWindow:
		return v.Input, true
	case *chplan.Limit:
		return v.Input, true
	case *chplan.OrderBy:
		return v.Input, true
	}
	return nil, false
}

// carriesStoredJSON reports whether n's output column col still carries the
// stored JSON-typed column rather than a value a layer of n defined under
// its name. A node it cannot follow answers true, the strategy the
// statement resolves for the column.
func carriesStoredJSON(n chplan.Node, col string) bool {
	switch v := n.(type) {
	case *chplan.Project:
		return projectCarriesStoredJSON(v, col)
	case *chplan.Aggregate:
		for i, key := range v.GroupBy {
			alias := ""
			if i < len(v.GroupByAliases) {
				alias = v.GroupByAliases[i]
			}
			if (alias == "" || alias == col) && isColumnRef(key, col) {
				return carriesStoredJSON(v.Input, col)
			}
		}
		// renamedJSONAttrMap keeps any(col) AS col the stored type.
		for _, af := range v.AggFuncs {
			if af.Alias == col {
				return af.Fn == chplan.FnAny && len(af.Args) == 1 && isColumnRef(af.Args[0], col) &&
					carriesStoredJSON(v.Input, col)
			}
		}
		return false
	case *chplan.RangeWindow:
		for _, key := range v.GroupBy {
			if isColumnRef(key, col) {
				return carriesStoredJSON(v.Input, col)
			}
		}
		return false
	}
	if input, ok := scopeInput(n); ok {
		return carriesStoredJSON(input, col)
	}
	return true
}

// projectCarriesStoredJSON is [carriesStoredJSON] for a Project: only an
// unaliased bare reference passes the stored column through (emitProject);
// a projection naming its output defines a new value, and an aliased bare
// JSON-strategy column renders as the reconstructed Map.
func projectCarriesStoredJSON(p *chplan.Project, col string) bool {
	if len(p.Projections) == 0 {
		for _, pr := range p.Replacements {
			if pr.Alias == col {
				return false
			}
		}
		return carriesStoredJSON(p.Input, col)
	}
	for _, pr := range p.Projections {
		if chplan.ProjectionOutputsColumn(pr, col) {
			return pr.Alias == "" && isColumnRef(pr.Expr, col) && carriesStoredJSON(p.Input, col)
		}
	}
	return false
}

// isColumnRef reports whether e is an unqualified reference to col.
func isColumnRef(e chplan.Expr, col string) bool {
	ref, ok := e.(*chplan.ColumnRef)
	return ok && ref.Qualifier == "" && ref.Name == col
}
