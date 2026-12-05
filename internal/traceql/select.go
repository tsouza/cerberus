// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"slices"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// SelectedGroupKeyAliasPrefix starts the alias decorateSelected gives each
// by() group key of span rows it decorates. The rest of the alias is the
// key's GroupValueKind, a colon, and reference Tempo's name for the spanset
// attribute the by() stage adds (`by(span.rpc.method)`):
// `__cerberus_group:s:by(span.rpc.method)`. The /api/search envelope splits
// each trace's spans into one spanset per distinct combination of these
// values, and gives each spanset the attributes.
const SelectedGroupKeyAliasPrefix = "__cerberus_group:"

// GroupValueKind says how the /api/search envelope types the value of a by()
// key on the spanset attribute reference Tempo adds for it
// (Static.AsAnyValue).
type GroupValueKind byte

const (
	// GroupValueString is a string key: an attribute (OTel-CH stores every
	// attribute as a string) or a string intrinsic. The key's text is the
	// value; a key that is absent on the span reads Tempo's nil, "nil".
	GroupValueString GroupValueKind = 's'
	// GroupValueBool is a comparison, a logical operation or a boolean
	// literal: a boolValue.
	GroupValueBool GroupValueKind = 'b'
	// GroupValueEnum is the kind or status intrinsic: the lowercase word
	// Tempo encodes it as ("server", "error").
	GroupValueEnum GroupValueKind = 'e'
	// GroupValueText is any other key — arithmetic, a duration or another
	// numeric intrinsic — rendered as its ClickHouse text in a stringValue.
	// Reference Tempo types those as an int, a double or a duration string
	// (#ISSUE_TEXT_KIND).
	GroupValueText GroupValueKind = 't'
)

// groupLabel is reference Tempo's spanset attribute for one by() stage: its
// name (GroupOperation.String, `by(span.rpc.method)`) and how its value is
// typed.
type groupLabel struct {
	name string
	kind GroupValueKind
}

// groupValueKind classifies a by() key's FieldExpression by the static type
// reference Tempo evaluates it to.
func groupValueKind(e traceql.FieldExpression) GroupValueKind {
	switch v := e.(type) {
	case *traceql.BinaryOperation:
		if v.Op.IsBoolean() {
			return GroupValueBool
		}
	case traceql.UnaryOperation:
		if v.Op.IsBoolean() {
			return GroupValueBool
		}
	case *traceql.UnaryOperation:
		if v.Op.IsBoolean() {
			return GroupValueBool
		}
	}
	a, ok := fieldExprAttribute(e)
	if !ok {
		return GroupValueText
	}
	switch a.Intrinsic {
	case traceql.IntrinsicNone:
		return GroupValueString
	case traceql.IntrinsicName, traceql.IntrinsicStatusMessage, traceql.IntrinsicTraceRootSpan,
		traceql.IntrinsicTraceRootService, traceql.IntrinsicInstrumentationName, traceql.IntrinsicInstrumentationVersion:
		return GroupValueString
	case traceql.IntrinsicKind, traceql.IntrinsicStatus:
		return GroupValueEnum
	}
	return GroupValueText
}

// asSelectOperation unwraps a pipeline element into a SelectOperation when it
// is one, in value or pointer form.
func asSelectOperation(el traceql.PipelineElement) (traceql.SelectOperation, bool) {
	switch v := el.(type) {
	case traceql.SelectOperation:
		return v, true
	case *traceql.SelectOperation:
		return *v, true
	}
	return traceql.SelectOperation{}, false
}

// withSelected returns selected followed by each of attrs it does not
// already hold, never modifying selected's backing array.
func withSelected(selected, attrs []traceql.Attribute) []traceql.Attribute {
	out := slices.Clip(selected)
	for _, a := range attrs {
		if !slices.ContainsFunc(out, func(b traceql.Attribute) bool { return b.String() == a.String() }) {
			out = append(out, a)
		}
	}
	return out
}

// decorateSelected lowers the selected attributes of a search whose last
// stage returns span rows (pipelineStage.returnsSpanRows): a chplan.Project
// of the span identity columns (TraceId, SpanId, Timestamp), each selected
// attribute aliased to its TraceQL name, and — when by() stages still split
// the spans into spansets — each group key aliased to
// SelectedGroupKeyAliasPrefix and its label. The /api/search envelope reads
// the selected values onto each span and splits the spansets by the keys.
//
// Nested-set intrinsics (nestedSetParent / nestedSetLeft / nestedSetRight —
// what Grafana's Traces Drilldown "Structure" tab selects to rebuild the
// service tree) have no OTel-CH backing column; when any of them is selected
// the rows are wrapped in a chplan.NestedSetAnnotate, which recomputes
// Tempo's ingest-time nested-set numbering from the (TraceId, SpanId,
// ParentSpanId) adjacency at query time, and the projection reads the node's
// synthetic Int64 columns.
func decorateSelected(stage pipelineStage, s schema.Traces) (chplan.Node, error) {
	input := stage.node
	if selectsNestedSet(stage.selected) {
		input = nestedSetAnnotate(input, s)
	}
	projections := []chplan.Projection{
		{Expr: &chplan.ColumnRef{Name: s.TraceIDColumn}},
		{Expr: &chplan.ColumnRef{Name: s.SpanIDColumn}},
		{Expr: &chplan.ColumnRef{Name: s.TimestampColumn}},
	}
	for _, a := range stage.selected {
		var expr chplan.Expr
		if col, ok := nestedSetColumn(a.Intrinsic); ok {
			expr = &chplan.ColumnRef{Name: col}
		} else {
			var err error
			expr, err = lowerAttribute(a, s)
			if err != nil {
				return nil, err
			}
		}
		projections = append(projections, chplan.Projection{Expr: expr, Alias: a.Name})
	}
	readSelectedAttributesFrom(projections, input.RowType())
	for i, key := range stage.groupKeys {
		label := stage.groupLabels[i]
		projections = append(projections, chplan.Projection{
			Expr:  chplan.CloneExpr(key),
			Alias: SelectedGroupKeyAliasPrefix + string(label.kind) + ":" + label.name,
		})
	}
	return &chplan.Project{Input: input, Projections: projections}, nil
}

// readSelectedAttributesFrom routes every materialized attribute read in
// projections back to its attribute map unless a select() over rows of type
// row may read the column in the map cell's place (readAttributeOutputFrom).
// projections is rewritten in place.
func readSelectedAttributesFrom(projections []chplan.Projection, row chplan.Schema) {
	for _, projection := range projections {
		readAttributeOutputFrom(projection.Expr, row)
	}
}

// readAttributeOutputFrom routes every materialized attribute read in e (a
// FieldAccess whose MaterializedColumn is set) back to its attribute map
// unless an expression over rows of type row may read the column in the map
// cell's place. e is rewritten in place. It applies to an expression whose
// value is an output, such as a selected value or a by() group key,
// so the column stands in for the cell only when it is value-identical to it
// and the rows carry it:
//
//   - String-kind columns only. A numeric-kind column
//     (FieldAccess.MaterializedColumnNumeric) holds toInt32OrNull of the
//     cell — NULL for a malformed value, and not the cell's own spelling. A
//     group key read from it folds a malformed value into the absent one.
//   - The column must be one of row's columns. An open row type carries
//     every column of the span table: a Scan, under any Filter,
//     trace-scoped lookup or nested-set annotation. A closed one carries
//     only the columns it names: the structural-join span envelope and a
//     set operation's aligned arms name the attribute maps but no
//     materialized column.
func readAttributeOutputFrom(e chplan.Expr, row chplan.Schema) {
	chplan.InspectExpr(e, func(e chplan.Expr) bool {
		f, ok := e.(*chplan.FieldAccess)
		if !ok || f.MaterializedColumn == "" {
			return true
		}
		if _, carried := row.ByName(f.MaterializedColumn); f.MaterializedColumnNumeric || (!carried && !row.Open) {
			f.MaterializedColumn = ""
			f.MaterializedColumnNumeric = false
		}
		return true
	})
}

// materializedCarriedBy returns s with its materialized attribute
// registries narrowed to the columns rows of type row carry. A stage that
// lowers attribute reads over its input's rows lowers them with this
// schema, so a read over a closed row type that does not carry the
// materialized column (the structural-join span envelope, a set
// operation's aligned arms) reads the attribute map from the start: the
// numeric coercion a comparison or a metrics operand chooses then matches
// the map's String cell. An open row type is the span table itself and
// carries every column, so s is returned unchanged.
func materializedCarriedBy(row chplan.Schema, s schema.Traces) schema.Traces {
	if row.Open {
		return s
	}
	s.MaterializedSpanAttributeColumns = carriedColumns(row, s.MaterializedSpanAttributeColumns)
	s.MaterializedResourceAttributeColumns = carriedColumns(row, s.MaterializedResourceAttributeColumns)
	return s
}

// carriedColumns returns the entries of registry (attribute key → column)
// whose column is one of row's columns.
func carriedColumns(row chplan.Schema, registry map[string]string) map[string]string {
	if len(registry) == 0 {
		return registry
	}
	carried := make(map[string]string, len(registry))
	for key, column := range registry {
		if _, ok := row.ByName(column); ok {
			carried[key] = column
		}
	}
	return carried
}

// selectsNestedSet reports whether any selected attribute is one of
// the nested-set intrinsics.
func selectsNestedSet(attrs []traceql.Attribute) bool {
	for _, a := range attrs {
		if _, ok := nestedSetColumn(a.Intrinsic); ok {
			return true
		}
	}
	return false
}

// nestedSetColumn maps a nested-set intrinsic onto the synthetic
// column NestedSetAnnotate exposes for it.
func nestedSetColumn(i traceql.Intrinsic) (string, bool) {
	switch i {
	case traceql.IntrinsicNestedSetLeft:
		return chplan.NestedSetLeftColumn, true
	case traceql.IntrinsicNestedSetRight:
		return chplan.NestedSetRightColumn, true
	case traceql.IntrinsicNestedSetParent:
		return chplan.NestedSetParentColumn, true
	}
	return "", false
}
