package promparse

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	promparser "github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
)

// disposition is what [Prepare] does with one field of upstream's syntax
// tree.
type disposition int

const (
	// read: a consumer reads the field.
	read disposition = iota
	// folded: the field holds a duration expression Prepare evaluates into
	// a field a consumer reads.
	folded
	// refused: the field changes the answer and no consumer reads it, so
	// Prepare refuses a query that sets it.
	refused
	// inert: a position, printer state or the parser's own bookkeeping,
	// which changes no answer.
	inert
)

// census classifies every field of every struct upstream's syntax tree is
// built from. [TestPrepareCensusCoversEverySyntaxTreeField] fails when a
// parser upgrade adds a field or a node type the census does not name, so
// a new piece of syntax cannot reach a consumer unclassified.
var census = map[string]map[string]disposition{
	"AggregateExpr": {
		"Op": read, "Expr": read, "Param": read, "Grouping": read, "Without": read,
		"unquotedUTF8Names": inert, "keywordThenNumber": inert, "PosRange": inert,
	},
	"BinaryExpr": {
		"Op": read, "LHS": read, "RHS": read, "VectorMatching": read, "ReturnBool": read,
		"unquotedUTF8Names": inert, "keywordThenNumber": inert,
	},
	"VectorMatching": {
		"Card": read, "MatchingLabels": read, "On": read, "Include": read, "FillValues": refused,
	},
	"VectorMatchFillValues": {"RHS": refused, "LHS": refused},
	"DurationExpr": {
		"Op": read, "LHS": read, "RHS": read,
		"Wrapped": inert, "StartPos": inert, "EndPos": inert,
	},
	"Call":           {"Func": read, "Args": read, "PosRange": inert},
	"MatrixSelector": {"VectorSelector": read, "Range": read, "RangeExpr": folded, "EndPos": inert},
	"SubqueryExpr": {
		"Expr": read, "Range": read, "RangeExpr": folded, "OriginalOffset": read,
		"OriginalOffsetExpr": folded, "Offset": refused, "Timestamp": read, "StartOrEnd": read,
		"Step": read, "StepExpr": folded, "EndPos": inert,
	},
	"NumberLiteral":     {"Val": read, "Duration": inert, "PosRange": inert},
	"ParenExpr":         {"Expr": read, "PosRange": inert},
	"StringLiteral":     {"Val": read, "PosRange": inert},
	"UnaryExpr":         {"Op": read, "Expr": read, "StartPos": inert},
	"StepInvariantExpr": {"Expr": read},
	"VectorSelector": {
		"Name": read, "OriginalOffset": read, "OriginalOffsetExpr": folded, "Offset": refused,
		"Timestamp": read, "SkipHistogramBuckets": refused, "StartOrEnd": read, "LabelMatchers": read,
		"UnexpandedSeriesSet": refused, "Series": refused, "BypassEmptyMatcherCheck": inert,
		"Anchored": refused, "Smoothed": refused, "unquotedUTF8Names": inert, "PosRange": inert,
	},
}

// censusTypes are the census's structs, by name.
var censusTypes = map[string]reflect.Type{
	"AggregateExpr":         reflect.TypeFor[promparser.AggregateExpr](),
	"BinaryExpr":            reflect.TypeFor[promparser.BinaryExpr](),
	"VectorMatching":        reflect.TypeFor[promparser.VectorMatching](),
	"VectorMatchFillValues": reflect.TypeFor[promparser.VectorMatchFillValues](),
	"DurationExpr":          reflect.TypeFor[promparser.DurationExpr](),
	"Call":                  reflect.TypeFor[promparser.Call](),
	"MatrixSelector":        reflect.TypeFor[promparser.MatrixSelector](),
	"SubqueryExpr":          reflect.TypeFor[promparser.SubqueryExpr](),
	"NumberLiteral":         reflect.TypeFor[promparser.NumberLiteral](),
	"ParenExpr":             reflect.TypeFor[promparser.ParenExpr](),
	"StringLiteral":         reflect.TypeFor[promparser.StringLiteral](),
	"UnaryExpr":             reflect.TypeFor[promparser.UnaryExpr](),
	"StepInvariantExpr":     reflect.TypeFor[promparser.StepInvariantExpr](),
	"VectorSelector":        reflect.TypeFor[promparser.VectorSelector](),
}

// TestPrepareCensusCoversEverySyntaxTreeField pins the census to the pinned
// parser: every field of every census struct is classified and every
// classified field exists, and every syntax-tree node type upstream's
// ast.go declares (each type with a PromQLExpr method) is in the census.
func TestPrepareCensusCoversEverySyntaxTreeField(t *testing.T) {
	t.Parallel()
	for name, typ := range censusTypes {
		fields := census[name]
		if fields == nil {
			t.Errorf("census has no entry for %s", name)
			continue
		}
		declared := map[string]bool{}
		for _, f := range reflect.VisibleFields(typ) {
			declared[f.Name] = true
			if _, ok := fields[f.Name]; !ok {
				t.Errorf("%s.%s is not in the census: classify it (read, folded, refused or inert) and make Prepare handle it", name, f.Name)
			}
		}
		for f := range fields {
			if !declared[f] {
				t.Errorf("census names %s.%s, which the pinned parser does not declare", name, f)
			}
		}
	}
	for name := range census {
		if censusTypes[name] == nil {
			t.Errorf("census names %s, which censusTypes does not map to a type", name)
		}
	}
	for _, node := range upstreamExprTypes(t) {
		if _, ok := census[node]; !ok {
			t.Errorf("upstream declares the syntax-tree node %s, which the census and Prepare's walk do not name", node)
		}
	}
}

// upstreamExprTypes returns every type the pinned parser's ast.go gives a
// PromQLExpr method: the node types an expression tree is built from.
func upstreamExprTypes(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/prometheus/prometheus").Output()
	if err != nil {
		t.Fatalf("locate the pinned prometheus module: %v", err)
	}
	path := filepath.Join(strings.TrimSpace(string(out)), "promql", "parser", "ast.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var names []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Name.Name != "PromQLExpr" {
			continue
		}
		recv := fn.Recv.List[0].Type
		if star, ok := recv.(*ast.StarExpr); ok {
			recv = star.X
		}
		if id, ok := recv.(*ast.Ident); ok {
			names = append(names, id.Name)
		}
	}
	if len(names) == 0 {
		t.Fatalf("%s declares no PromQLExpr method; the census can no longer read the node types", path)
	}
	slices.Sort(names)
	return names
}

// refusedFields builds, for every field the census marks refused, a tree
// that sets it where it changes the answer. A field the grammar cannot set
// from text (one only Prometheus's engine sets, a fill modifier the parser
// options leave off) is set on a parsed tree.
var refusedFields = map[string]func(t *testing.T) promparser.Expr{
	"VectorSelector.Anchored": parsed(`rate(m[5m] anchored)`),
	"VectorSelector.Smoothed": parsed(`m smoothed`),
	"VectorSelector.Offset": selector(func(vs *promparser.VectorSelector) {
		vs.Offset = time.Minute
	}),
	"VectorSelector.SkipHistogramBuckets": selector(func(vs *promparser.VectorSelector) {
		vs.SkipHistogramBuckets = true
	}),
	"VectorSelector.UnexpandedSeriesSet": selector(func(vs *promparser.VectorSelector) {
		vs.UnexpandedSeriesSet = storage.EmptySeriesSet()
	}),
	"VectorSelector.Series": selector(func(vs *promparser.VectorSelector) {
		vs.Series = []storage.Series{}
	}),
	"SubqueryExpr.Offset": func(t *testing.T) promparser.Expr {
		sq := parsed(`max_over_time(m[5m:1m])`)(t).(*promparser.Call).Args[0].(*promparser.SubqueryExpr)
		sq.Offset = time.Minute
		return sq
	},
	"VectorMatching.FillValues": fill(func(f *promparser.VectorMatchFillValues, v *float64) { f.LHS, f.RHS = v, v }),
	"VectorMatchFillValues.LHS": fill(func(f *promparser.VectorMatchFillValues, v *float64) { f.LHS = v }),
	"VectorMatchFillValues.RHS": fill(func(f *promparser.VectorMatchFillValues, v *float64) { f.RHS = v }),
}

// parsed returns a builder of the tree New parses q into.
func parsed(q string) func(t *testing.T) promparser.Expr {
	return func(t *testing.T) promparser.Expr {
		t.Helper()
		e, err := New().ParseExpr(q)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", q, err)
		}
		return e
	}
}

// selector returns a builder of `sum(m)` with set applied to its selector.
func selector(set func(*promparser.VectorSelector)) func(t *testing.T) promparser.Expr {
	return func(t *testing.T) promparser.Expr {
		e := parsed(`sum(m)`)(t)
		set(e.(*promparser.AggregateExpr).Expr.(*promparser.VectorSelector))
		return e
	}
}

// fill returns a builder of `a + on (x) b` with set applied to its fill
// values.
func fill(set func(*promparser.VectorMatchFillValues, *float64)) func(t *testing.T) promparser.Expr {
	return func(t *testing.T) promparser.Expr {
		e := parsed(`a + on (x) b`)(t)
		v := 0.0
		set(&e.(*promparser.BinaryExpr).VectorMatching.FillValues, &v)
		return e
	}
}

// TestPrepareRefusesEveryRefusedField pins that every field the census
// marks refused refuses the query, and that the refusal is not a
// *DurationError, which the HTTP API answers 400: the refused constructs
// are queries Prometheus answers and cerberus cannot.
func TestPrepareRefusesEveryRefusedField(t *testing.T) {
	t.Parallel()
	for name, fields := range census {
		for field, d := range fields {
			if d != refused {
				continue
			}
			key := name + "." + field
			build, ok := refusedFields[key]
			if !ok {
				t.Errorf("census marks %s refused, and refusedFields has no tree setting it", key)
				continue
			}
			t.Run(key, func(t *testing.T) {
				t.Parallel()
				_, err := Prepare(build(t), Request{})
				if err == nil {
					t.Fatalf("Prepare admitted a tree setting %s", key)
				}
				var de *DurationError
				if errors.As(err, &de) {
					t.Fatalf("Prepare refused %s with the duration error %v", key, err)
				}
			})
		}
	}
	for key := range refusedFields {
		name, field, _ := strings.Cut(key, ".")
		if census[name][field] != refused {
			t.Errorf("refusedFields names %s, which the census does not mark refused", key)
		}
	}
}

// foldedFields spells, for every field the census marks folded, a query
// holding it and the same query with the value written as a literal.
var foldedFields = map[string]struct{ expr, literal string }{
	"MatrixSelector.RangeExpr":          {`rate(m[1m+1m])`, `rate(m[2m])`},
	"VectorSelector.OriginalOffsetExpr": {`m offset +(5m)`, `m offset 5m`},
	"SubqueryExpr.RangeExpr":            {`max_over_time(m[2m*3:1m])`, `max_over_time(m[6m:1m])`},
	"SubqueryExpr.StepExpr":             {`max_over_time(m[6m:30s*2])`, `max_over_time(m[6m:1m])`},
	"SubqueryExpr.OriginalOffsetExpr":   {`max_over_time(m[6m:1m] offset -(-5m))`, `max_over_time(m[6m:1m] offset 5m)`},
}

// TestPrepareFoldsEveryFoldedField pins that every field the census marks
// folded is evaluated into the field consumers read: the prepared tree
// prints its fields as the literal query does once the expression is
// dropped, and holds a non-zero value there.
func TestPrepareFoldsEveryFoldedField(t *testing.T) {
	t.Parallel()
	for name, fields := range census {
		for field, d := range fields {
			if d != folded {
				continue
			}
			key := name + "." + field
			q, ok := foldedFields[key]
			if !ok {
				t.Errorf("census marks %s folded, and foldedFields has no query holding it", key)
				continue
			}
			t.Run(key, func(t *testing.T) {
				t.Parallel()
				got, err := Prepare(parsed(q.expr)(t), Request{})
				if err != nil {
					t.Fatalf("Prepare(%q): %v", q.expr, err)
				}
				if printed, want := dropDurationExprs(got).String(), parsed(q.literal)(t).String(); printed != want {
					t.Fatalf("Prepare(%q) reads as %q, want %q", q.expr, printed, want)
				}
			})
		}
	}
	for key := range foldedFields {
		name, field, _ := strings.Cut(key, ".")
		if census[name][field] != folded {
			t.Errorf("foldedFields names %s, which the census does not mark folded", key)
		}
	}
}

// dropDurationExprs returns e with every duration expression cleared, so it
// prints the values Prepare folded rather than the expressions.
func dropDurationExprs(e promparser.Expr) promparser.Expr {
	return MapExpr(e, func(node promparser.Expr) promparser.Expr {
		switch n := node.(type) {
		case *promparser.VectorSelector:
			cp := *n
			cp.OriginalOffsetExpr = nil
			return &cp
		case *promparser.MatrixSelector:
			cp := *n
			cp.RangeExpr = nil
			return &cp
		case *promparser.SubqueryExpr:
			cp := *n
			cp.RangeExpr, cp.StepExpr, cp.OriginalOffsetExpr = nil, nil, nil
			return &cp
		}
		return node
	})
}

// unknownNode is a syntax-tree node Prepare's walk has no case for.
type unknownNode struct{ promparser.NumberLiteral }

// TestPrepareRefusesAnUnknownNode pins the walk's default: a node type a
// parser upgrade adds is refused, not walked past.
func TestPrepareRefusesAnUnknownNode(t *testing.T) {
	t.Parallel()
	if _, err := Prepare(&promparser.ParenExpr{Expr: &unknownNode{}}, Request{}); err == nil {
		t.Fatal("Prepare admitted a node type its walk has no case for")
	}
}

// TestPrepareOrdersDurationRefusalsFirst pins Prometheus's order: a
// duration expression its engine refuses while building the query wins over
// a construct cerberus cannot answer, wherever the two sit.
func TestPrepareOrdersDurationRefusalsFirst(t *testing.T) {
	t.Parallel()
	for _, q := range []string{
		`rate(m[5m] anchored) + rate(m[2m-2m])`,
		`rate(m[2m-2m]) + rate(m[5m] anchored)`,
		`m smoothed + max_over_time(m[5m:step()])`,
	} {
		_, err := Prepare(parsed(q)(t), Request{})
		var de *DurationError
		if !errors.As(err, &de) {
			t.Errorf("Prepare(%q) = %v, want the *DurationError Prometheus refuses it with", q, err)
		}
	}
}

// TestPrepareOfflineLeavesRequestDurations pins the offline request: an
// expression naming `step()` or `range()` is neither refused nor read, and
// every other expression is folded.
func TestPrepareOfflineLeavesRequestDurations(t *testing.T) {
	t.Parallel()
	got, err := Prepare(parsed(`max_over_time(m[1h:step()] offset (30m*2))`)(t), Request{Offline: true})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	sq := got.(*promparser.Call).Args[0].(*promparser.SubqueryExpr)
	if sq.Step != 0 || sq.OriginalOffset != time.Hour || sq.Range != time.Hour {
		t.Fatalf("offline Prepare = step %v, offset %v, range %v; want 0, 1h, 1h", sq.Step, sq.OriginalOffset, sq.Range)
	}
	if _, err := Prepare(parsed(`max_over_time(m[1h:step()])`)(t), Request{}); err == nil {
		t.Fatal("an instant request admitted `step()` as a subquery step; Prometheus refuses its zero step")
	}
}

// TestPrepareLeavesItsInputUnchanged pins that Prepare copies every node it
// fills.
func TestPrepareLeavesItsInputUnchanged(t *testing.T) {
	t.Parallel()
	in := parsed(`rate(m[1m+1m] offset (1m*2))`)(t)
	if _, err := Prepare(in, Request{}); err != nil {
		t.Fatal(err)
	}
	ms := in.(*promparser.Call).Args[0].(*promparser.MatrixSelector)
	if ms.Range != 0 || ms.VectorSelector.(*promparser.VectorSelector).OriginalOffset != 0 {
		t.Fatalf("Prepare wrote into its input: range %v, offset %v", ms.Range, ms.VectorSelector.(*promparser.VectorSelector).OriginalOffset)
	}
}

// TestPrepareReachesEveryNodeType pins that Prepare's walk and its fold
// descend through every node type an expression nests in: a duration
// expression under each one is refused when Prometheus refuses it and
// folded when it evaluates.
func TestPrepareReachesEveryNodeType(t *testing.T) {
	t.Parallel()
	wrappers := []struct {
		name string
		wrap func(inner string) promparser.Expr
	}{
		{"aggregation parameter", func(in string) promparser.Expr { return parsed(`topk(scalar(sum(` + in + `)), m)`)(t) }},
		{"aggregation", func(in string) promparser.Expr { return parsed(`sum by (a) (` + in + `)`)(t) }},
		{"binary operation", func(in string) promparser.Expr { return parsed(`m * on (a) group_left ` + in)(t) }},
		{"parentheses", func(in string) promparser.Expr { return parsed(`(` + in + `)`)(t) }},
		{"unary minus", func(in string) promparser.Expr { return parsed(`-` + in)(t) }},
		{"string argument", func(in string) promparser.Expr { return parsed(`label_replace(` + in + `, "a", "b", "c", "d")`)(t) }},
		{"step-invariant node", func(in string) promparser.Expr {
			return &promparser.StepInvariantExpr{Expr: parsed(in)(t)}
		}},
	}
	for _, w := range wrappers {
		t.Run(w.name, func(t *testing.T) {
			t.Parallel()
			var de *DurationError
			if _, err := Prepare(w.wrap(`rate(m[1m-1m])`), Request{}); !errors.As(err, &de) {
				t.Fatalf("Prepare under %s = %v, want the *DurationError of the zero range", w.name, err)
			}
			got, err := Prepare(w.wrap(`rate(m[1m+1m])`), Request{})
			if err != nil {
				t.Fatal(err)
			}
			if printed, want := dropDurationExprs(got).String(), w.wrap(`rate(m[2m])`).String(); printed != want {
				t.Fatalf("Prepare under %s reads as %q, want %q", w.name, printed, want)
			}
		})
	}
}

// TestPrepareModifierRefusals pins each refusal of the `anchored` and
// `smoothed` modifiers, and the two placements Prepare admits: `anchored`
// on an instant selector, which Prometheus ignores, and a subquery with no
// duration expression, which the fold leaves as it is.
func TestPrepareModifierRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ query, want string }{
		{`max_over_time(m[5m] anchored)`, "anchored modifier can only be used with: changes, delta, increase, rate, resets - not with max_over_time"},
		{`changes(m[5m] smoothed)`, "smoothed modifier can only be used with: delta, increase, rate - not with changes"},
		{`rate(m[5m] anchored)`, "promql: cerberus cannot answer rate() over a range selector carrying the anchored modifier"},
		{`increase(m[5m] smoothed)`, "promql: cerberus cannot answer increase() over a range selector carrying the smoothed modifier"},
		{`m[5m] smoothed`, "promql: cerberus cannot answer the smoothed modifier on a range selector outside a function call"},
		{`m smoothed`, "promql: cerberus cannot answer the smoothed modifier on an instant selector"},
		{`m anchored`, ""},
		{`max_over_time(m[5m:1m])`, ""},
	} {
		_, err := Prepare(parsed(tc.query)(t), Request{})
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("Prepare(%q) = %v, want it admitted", tc.query, err)
		case tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)):
			t.Errorf("Prepare(%q) = %v, want %q", tc.query, err, tc.want)
		}
	}
}

// censusSelector is a vector selector Prepare admits.
func censusSelector() *promparser.VectorSelector {
	return &promparser.VectorSelector{
		Name:          "m",
		LabelMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "m")},
	}
}

// censusNodes builds, for every census struct that is a syntax-tree node, a
// node of that type: one whose fields Prepare admits, or, for a node type
// walk refuses on purpose, the node it refuses.
var censusNodes = map[string]func() promparser.Expr{
	"AggregateExpr": func() promparser.Expr {
		return &promparser.AggregateExpr{Op: promparser.SUM, Expr: censusSelector()}
	},
	"BinaryExpr": func() promparser.Expr { return &promparser.BinaryExpr{Op: promparser.ADD, LHS: num(1), RHS: num(2)} },
	"Call": func() promparser.Expr {
		return &promparser.Call{Func: promparser.Functions["abs"], Args: promparser.Expressions{censusSelector()}}
	},
	"DurationExpr": func() promparser.Expr { return dur(promparser.ADD, num(60), num(60)) },
	"MatrixSelector": func() promparser.Expr {
		return &promparser.MatrixSelector{VectorSelector: censusSelector(), Range: time.Minute}
	},
	"NumberLiteral":     func() promparser.Expr { return num(1) },
	"ParenExpr":         func() promparser.Expr { return &promparser.ParenExpr{Expr: num(1)} },
	"StepInvariantExpr": func() promparser.Expr { return &promparser.StepInvariantExpr{Expr: num(1)} },
	"StringLiteral":     func() promparser.Expr { return &promparser.StringLiteral{Val: "a"} },
	"SubqueryExpr": func() promparser.Expr {
		return &promparser.SubqueryExpr{Expr: censusSelector(), Range: 5 * time.Minute, Step: time.Minute}
	},
	"UnaryExpr":      func() promparser.Expr { return &promparser.UnaryExpr{Op: promparser.SUB, Expr: num(1)} },
	"VectorSelector": func() promparser.Expr { return censusSelector() },
}

// unadmittedNodeRefusal is the text of walk's default refusal of node, the
// refusal of a node type walk has no case for.
func unadmittedNodeRefusal(node promparser.Expr) string {
	return fmt.Sprintf("promql: cerberus cannot answer a %T node (%s)", node, node)
}

// TestPrepareWalkNamesEveryCensusNode drives walk with a node of every
// type the census lists and fails on one that reaches walk's default
// refusal: a node type added to the census needs a case in walk too. walk
// admits every census node type but the duration expression, which it
// refuses by name.
func TestPrepareWalkNamesEveryCensusNode(t *testing.T) {
	t.Parallel()
	// The detector below recognises the default refusal by its text; an
	// unknown node type pins that text, so a change to the refusal fails
	// here instead of leaving the detector blind.
	unknown := &unknownNode{}
	if _, err := Prepare(unknown, Request{}); err == nil || err.Error() != unadmittedNodeRefusal(unknown) {
		t.Fatalf("Prepare(%T) = %v, want walk's default refusal %q", unknown, err, unadmittedNodeRefusal(unknown))
	}
	exprType := reflect.TypeFor[promparser.Expr]()
	for name, typ := range censusTypes {
		if !reflect.PointerTo(typ).Implements(exprType) {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			build := censusNodes[name]
			if build == nil {
				t.Fatalf("the census lists the node %s, which censusNodes does not build", name)
			}
			node := build()
			if got := reflect.TypeOf(node); got != reflect.PointerTo(typ) {
				t.Fatalf("censusNodes[%q] builds a %v, want a %v", name, got, reflect.PointerTo(typ))
			}
			_, err := Prepare(node, Request{})
			switch {
			case err != nil && err.Error() == unadmittedNodeRefusal(node):
				t.Fatalf("walk has no case for %s: %v", name, err)
			case name == "DurationExpr":
				if err == nil || !strings.HasPrefix(err.Error(), durationNodeRefusalPrefix) {
					t.Fatalf("Prepare(%s) = %v, want the refusal of a duration expression node", node, err)
				}
			case err != nil:
				t.Fatalf("Prepare(%s) refused a node it admits: %v", node, err)
			}
		})
	}
}

// durationNodeRefusalPrefix starts walk's refusal of a duration expression
// node.
const durationNodeRefusalPrefix = "promql: cerberus cannot answer a duration expression as a node of the expression tree"
