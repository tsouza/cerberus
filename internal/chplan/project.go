package chplan

import "slices"

// Projection is one SELECT-list entry: an expression and an optional alias.
// The emitter renders `<expr> AS <alias>` when alias is non-empty.
type Projection struct {
	Expr  Expr
	Alias string
}

// Equal reports structural equality with another Projection.
func (p Projection) Equal(other Projection) bool {
	return p.Alias == other.Alias && p.Expr.Equal(other.Expr)
}

// Project narrows or reshapes the columns flowing through it — the SELECT
// list of the eventual SQL. An empty Projections slice means "pass through
// all columns from Input"; the emitter renders that as `*`.
type Project struct {
	Input       Node
	Projections []Projection
	// Roles declares public output roles for expressions synthesized here.
	// Only names in the actual projection participate in RowType.
	Roles []Column

	// Replacements rewrites named columns IN PLACE on the pass-through
	// path, rendered as ClickHouse's `* REPLACE (<expr> AS <alias>)`
	// asterisk modifier. Each entry's Alias names an existing column of
	// Input and its Expr is the replacement value; the column keeps its
	// name, so nothing downstream has to be rewritten to see the new
	// value. That is what distinguishes it from Projections, which
	// REPLACE the whole SELECT list and therefore force every consumer
	// to be aware of the new shape.
	//
	// Only meaningful when Projections is empty — an explicit SELECT
	// list already states every column, so it has nothing to modify.
	Replacements []Projection

	// SubqueryGrid marks the relation of a PromQL subquery whose inner
	// expression was evaluated at the subquery's own grid: its rows already
	// sit on every step of that grid the enclosing evaluation reads, at the
	// instants the subquery's `@` and offset name. A lowering pass that
	// re-anchors a subquery's RangeWindow spine to an enclosing window
	// leaves such a relation, and everything below it, as it is.
	SubqueryGrid bool

	// OneScopeRows marks a Project whose Input is a LogQL per-row stage,
	// or the part of one a range aggregation reads the table in: Filters
	// and per-row Projects over a filtered table scan. The emitter may
	// render that stage as one SELECT whose WHERE
	// reads the stage's aliases next to the table's columns, instead of
	// one subquery per layer (chsql's rowChainFrag says when it does). A
	// Project without the mark reads its Input nested.
	OneScopeRows bool
}

// LogLevelSourceAlias and DetectedLevelAlias are the columns a LogQL range
// aggregation's per-row stage defines for the synthesized detected_level:
// the raw level source and its normalised value. internal/logql defines
// them, and internal/engine reads them to tell a filter on the level from a
// filter on a value the stage parses or unwraps.
const (
	LogLevelSourceAlias = "_logql_level_source"
	DetectedLevelAlias  = "_logql_detected_level"
)

func (*Project) planNode() {}

func (p *Project) Children() []Node { return []Node{p.Input} }

func (p *Project) Equal(other Node) bool {
	o, ok := other.(*Project)
	if !ok || len(p.Projections) != len(o.Projections) || len(p.Replacements) != len(o.Replacements) ||
		p.SubqueryGrid != o.SubqueryGrid || p.OneScopeRows != o.OneScopeRows {
		return false
	}
	for i := range p.Projections {
		if !p.Projections[i].Equal(o.Projections[i]) {
			return false
		}
	}
	if !(Schema{Columns: p.Roles}).Equal(Schema{Columns: o.Roles}) {
		return false
	}
	for i := range p.Replacements {
		if !p.Replacements[i].Equal(o.Replacements[i]) {
			return false
		}
	}
	return p.Input.Equal(o.Input)
}

// passesColumn reports whether p's rows carry Input's column col unchanged
// under its own name.
func (p *Project) passesColumn(col string) bool {
	if len(p.Projections) == 0 {
		return !slices.ContainsFunc(p.Replacements, func(r Projection) bool { return r.Alias == col })
	}
	return slices.ContainsFunc(p.Projections, func(proj Projection) bool {
		ref, ok := proj.Expr.(*ColumnRef)
		return ok && ref.Name == col && ref.Qualifier == "" && (proj.Alias == "" || proj.Alias == col)
	})
}
