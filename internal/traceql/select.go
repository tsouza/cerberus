// See aggregate.go for the no-reflection / no-pointer-aliasing rule
// covering this file.

package traceql

import (
	"slices"
	"strconv"
	"strings"

	traceql "github.com/tsouza/cerberus/internal/traceql/ast"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// SelectedGroupKeyAliasPrefix starts the alias decorateSelected gives each
// by() group key of span rows it decorates. The rest of the alias is a group
// key label (GroupKeyLabel): the by() stage's position among the pipeline's
// by() stages, its GroupValueKind, and reference Tempo's name for the spanset
// attribute it adds (`by(span.rpc.method)`), colon-separated:
// `__cerberus_group:0:s:by(span.rpc.method)`. The /api/search envelope splits
// each trace's spans into one spanset per distinct combination of these
// values, and gives each spanset the attributes in by() stage order.
const SelectedGroupKeyAliasPrefix = "__cerberus_group:"

// GroupKeyLabel is the label of the ordinal-th by() stage's group key, whose
// spanset attribute is name, typed by kind.
func GroupKeyLabel(ordinal int, kind GroupValueKind, name string) string {
	return strconv.Itoa(ordinal) + ":" + string(kind) + ":" + name
}

// ParseGroupKeyLabel splits a GroupKeyLabel into its parts; ok is false when
// label is not one.
func ParseGroupKeyLabel(label string) (ordinal int, kind GroupValueKind, name string, ok bool) {
	pos, rest, found := strings.Cut(label, ":")
	if !found {
		return 0, 0, "", false
	}
	ordinal, err := strconv.Atoi(pos)
	if err != nil || len(rest) < len("k:") || rest[1] != ':' {
		return 0, 0, "", false
	}
	return ordinal, GroupValueKind(rest[0]), rest[2:], true
}

// SelectedAttributeAlias is the alias decorateSelected gives the ordinal-th
// selected attribute, whose response key is name (reference Tempo keys a
// span's attributes by Attribute.Name). The ordinal keeps two attributes of
// one name in different scopes (`span.service.name`, `resource.service.name`)
// two columns.
func SelectedAttributeAlias(ordinal int, name string) string {
	return strconv.Itoa(ordinal) + "|" + name
}

// SelectedAttributeName returns the response key of a SelectedAttributeAlias.
func SelectedAttributeName(alias string) string {
	if _, name, ok := strings.Cut(alias, "|"); ok {
		return name
	}
	return alias
}

// GroupValueKind says how the /api/search envelope types the value of a by()
// key on the spanset attribute reference Tempo adds for it: by the static
// type the key evaluates to (Static.AsAnyValue).
type GroupValueKind byte

const (
	// GroupValueString is a string key, the stringValue of its text. A bare
	// attribute is one: OTel-CH stores every attribute value as a string. A
	// bare attribute absent from a span is a NULL key, Tempo's nil, apart
	// from the empty string.
	GroupValueString GroupValueKind = 's'
	// GroupValueBool is a comparison, a logical operation or another
	// boolean: a boolValue.
	GroupValueBool GroupValueKind = 'b'
	// GroupValueInt is an integer (the nested-set intrinsics, integer
	// arithmetic): an intValue. Integer division computes a float, which
	// renders as a doubleValue (#4576).
	GroupValueInt GroupValueKind = 'i'
	// GroupValueFloat is a float: a doubleValue.
	GroupValueFloat GroupValueKind = 'f'
	// GroupValueDuration is a duration in nanoseconds (the duration
	// intrinsics and their negation), the stringValue of its Go duration text
	// ("1.5ms"), as Tempo encodes a duration. Arithmetic over a duration is
	// a float.
	GroupValueDuration GroupValueKind = 'd'
	// GroupValueEnum is the kind or status intrinsic: the lowercase word
	// Tempo encodes it as ("server", "error").
	GroupValueEnum GroupValueKind = 'e'
)

// groupLabel is reference Tempo's spanset attribute for one by() stage: its
// name (GroupOperation.String, `by(span.rpc.method)`) and how its value is
// typed.
type groupLabel struct {
	name string
	kind GroupValueKind
}

// groupValueKind classifies a by() key by the type of the static reference
// Tempo evaluates it to (FieldExpression.execute), which Static.AsAnyValue
// then encodes: a comparison, a logical operation and a NOT are booleans;
// arithmetic is an integer when both operands are and a float otherwise
// (BinaryOperation.execute keeps a type only for int∘int, and computes every
// other numeric pair, durations included, in float64); a unary minus keeps
// its operand's type; a bare field is its intrinsic's type, or a string.
func groupValueKind(e traceql.FieldExpression) GroupValueKind {
	switch v := e.(type) {
	case *traceql.BinaryOperation:
		if !isArithmeticTraceQLOp(v.Op) {
			return GroupValueBool
		}
		return arithmeticKind(v)
	}
	if u, ok := asUnaryOperation(e); ok {
		if u.Op != traceql.OpSub {
			return GroupValueBool
		}
		if traceql.ImpliedType(u.Expression) == traceql.TypeDuration {
			return GroupValueDuration
		}
		return numberKind(u.Expression)
	}
	switch traceql.ImpliedType(e) {
	case traceql.TypeBoolean:
		return GroupValueBool
	case traceql.TypeInt:
		return GroupValueInt
	case traceql.TypeFloat:
		return GroupValueFloat
	case traceql.TypeDuration:
		return GroupValueDuration
	case traceql.TypeKind, traceql.TypeStatus:
		return GroupValueEnum
	}
	return GroupValueString
}

// arithmeticKind is the kind of an arithmetic operation's result: an integer
// when both operands are integers, a float otherwise.
func arithmeticKind(b *traceql.BinaryOperation) GroupValueKind {
	if numberKind(b.LHS) == GroupValueInt && numberKind(b.RHS) == GroupValueInt {
		return GroupValueInt
	}
	return GroupValueFloat
}

// numberKind is the number kind of an arithmetic operand. An attribute counts
// as an integer, the type a numeric attribute most often carries; its value
// still renders as a float when its text is not an integer.
func numberKind(e traceql.FieldExpression) GroupValueKind {
	if b, ok := e.(*traceql.BinaryOperation); ok && isArithmeticTraceQLOp(b.Op) {
		return arithmeticKind(b)
	}
	if u, ok := asUnaryOperation(e); ok && u.Op == traceql.OpSub {
		return numberKind(u.Expression)
	}
	switch traceql.ImpliedType(e) {
	case traceql.TypeInt, traceql.TypeAttribute:
		return GroupValueInt
	}
	return GroupValueFloat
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
// attribute aliased SelectedAttributeAlias (its position and its TraceQL
// name), and — when by() stages still split the spans into spansets — each
// group key aliased to SelectedGroupKeyAliasPrefix and its label. The /api/search envelope reads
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
	for i, a := range stage.selected {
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
		projections = append(projections, chplan.Projection{Expr: expr, Alias: SelectedAttributeAlias(i, a.Name)})
	}
	readSelectedAttributesFrom(projections, input.RowType())
	for i, key := range stage.groupKeys {
		label := stage.groupLabels[i]
		projections = append(projections, chplan.Projection{
			Expr:  chplan.CloneExpr(key),
			Alias: SelectedGroupKeyAliasPrefix + GroupKeyLabel(i, label.kind, label.name),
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
