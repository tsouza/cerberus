package promql

import (
	"unicode/utf8"

	"github.com/prometheus/common/model"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chplan"
)

// The lambda parameter names servedLabelPairsExpr binds. Every one is
// distinct because the expression nests lambdas inside lambdas: a shadowed
// name would still parse and would silently bind the wrong scope.
const (
	servedStoredKeyParam = "sl_k" // one stored label name
	servedValueParam     = "sl_v" // that name's value
	servedPositionParam  = "sl_o" // its 1-based position in the stored Map
	servedByteIndexParam = "sl_i" // 1-based byte offset inside a name
	servedEntryParam     = "sl_e" // one (served, stored, value, position) entry
	servedPrevParam      = "sl_p" // the key of the entry before it
	servedLabelsParam    = "sl_l" // the label Map, bound once
	servedSortedParam    = "sl_s" // a sorted entry array, bound once
)

// letExpr binds value to param for body, evaluating and spelling value once
// however often body reads param: arrayMap over the one-element array
// [value], then its one element.
func letExpr(param string, value, body chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnArrayElement, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{param}, Body: body},
			&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{value}},
		}},
		&chplan.LitInt{V: 1},
	}}
}

// The 1-based positions inside a (served name, stored name, value, stored
// position) entry.
const (
	servedNamePos     = 1
	servedStoredPos   = 2
	servedValuePos    = 3
	servedPositionPos = 4
)

// servedLabelNameExpr is the SQL twin of format.OTelToPromLabel over the
// stored label name key, byte for byte: every byte outside `[a-zA-Z0-9_]`
// becomes `_`, and a leading digit gains a `_` prefix. It walks bytes with
// substring (byte-indexed) rather than a regex, which ClickHouse would
// match per UTF-8 rune.
func servedLabelNameExpr(key chplan.Expr) chplan.Expr {
	byteAt := func(idx chplan.Expr) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnSubstring, Args: []chplan.Expr{chplan.CloneExpr(key), idx, &chplan.LitInt{V: 1}}}
	}
	between := func(c chplan.Expr, lo, hi string) chplan.Expr {
		return &chplan.Binary{
			Op:    chplan.OpAnd,
			Left:  &chplan.Binary{Op: chplan.OpGe, Left: c, Right: &chplan.InlineString{V: lo}},
			Right: &chplan.Binary{Op: chplan.OpLe, Left: chplan.CloneExpr(c), Right: &chplan.InlineString{V: hi}},
		}
	}
	or := func(parts ...chplan.Expr) chplan.Expr {
		out := parts[0]
		for _, p := range parts[1:] {
			out = &chplan.Binary{Op: chplan.OpOr, Left: out, Right: p}
		}
		return out
	}
	c := func() chplan.Expr { return byteAt(&chplan.BareIdent{Name: servedByteIndexParam}) }
	inGrammar := or(between(c(), "0", "9"), between(c(), "A", "Z"), between(c(), "a", "z"),
		&chplan.Binary{Op: chplan.OpEq, Left: c(), Right: &chplan.InlineString{V: "_"}})
	rewritten := &chplan.FuncCall{Fn: chplan.FnArrayStringConcat, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{servedByteIndexParam}, Body: &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
				inGrammar, c(), &chplan.InlineString{V: "_"},
			}}},
			&chplan.FuncCall{Fn: chplan.FnRange, Args: []chplan.Expr{
				&chplan.LitInt{V: 1},
				&chplan.Binary{Op: chplan.OpAdd, Left: &chplan.FuncCall{Fn: chplan.FnLength, Args: []chplan.Expr{chplan.CloneExpr(key)}}, Right: &chplan.LitInt{V: 1}},
			}},
		}},
	}}
	first := byteAt(&chplan.LitInt{V: 1})
	return &chplan.FuncCall{Fn: chplan.FnConcat, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			between(first, "0", "9"), &chplan.InlineString{V: "_"}, &chplan.InlineString{V: ""},
		}},
		rewritten,
	}}
}

// servedLabelPairsExpr renders the label set the handler answers for a row
// whose stored labels are attrs and whose stored metric name is name — the
// SQL twin of format.NormalizeLabelMap(format.WithMetricName(attrs, name)) —
// as its array of (label name, value) pairs sorted by name.
//
// The metric name enters as `__name__` with its wire spelling
// (wireMetricNameExpr) when it is not empty. A ClickHouse Map can carry one
// stored name twice (the default schema's projection rewrites `x.y` and keeps
// `x_y`, both as `x_y`); the handler decodes it into a Go map, where the later
// entry wins, so each stored name counts once, at its last position. Every
// name is rewritten to its served form (servedLabelNameExpr) once. Among names
// that collide on one served form, the one that needed no rewriting wins, and
// between two rewrites the lexically first stored name wins, which is
// NormalizeLabelMap's policy read as an order. A stored name that serves as
// the empty name is dropped.
//
// One sort puts every served name's survivor first in its run — the
// policy's winner and, of that stored name, its last entry — and a filter
// keeps each run's first entry, so no per-entry lookup over the whole array
// is needed.
func servedLabelPairsExpr(attrs, name chplan.Expr) chplan.Expr {
	if name == nil {
		return servedLabelPairsOf(attrs)
	}
	return servedLabelPairsOf(&chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
		&chplan.Binary{Op: chplan.OpNe, Left: name, Right: &chplan.InlineString{V: ""}},
		withServedMetricName(chplan.CloneExpr(attrs), wireMetricNameExpr(chplan.CloneExpr(name))),
		chplan.CloneExpr(attrs),
	}})
}

// servedLabelPairsWithLiteralName is [servedLabelPairsExpr] for rows whose
// stored metric name is the literal name, whose wire spelling
// (format.WireMetricName, the Go function wireMetricNameExpr mirrors) is
// written out rather than computed per row. ok is false for a name holding
// invalid UTF-8, which the handler and the SQL mirror spell apart.
func servedLabelPairsWithLiteralName(attrs chplan.Expr, name string) (chplan.Expr, bool) {
	switch {
	case !utf8.ValidString(name):
		return nil, false
	case name == "":
		return servedLabelPairsOf(attrs), true
	}
	return servedLabelPairsOf(withServedMetricName(attrs, &chplan.LitString{V: format.WireMetricName(name)})), true
}

// withServedMetricName is attrs with `__name__` set to wireName.
func withServedMetricName(attrs, wireName chplan.Expr) chplan.Expr {
	return &chplan.FuncCall{Fn: chplan.FnMapUpdate, Args: []chplan.Expr{
		attrs,
		&chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{&chplan.InlineString{V: model.MetricNameLabel}, wireName}},
	}}
}

// servedLabelPairsOf is [servedLabelPairsExpr] over the label Map labels, the
// metric name already in it.
func servedLabelPairsOf(labels chplan.Expr) chplan.Expr {
	at := func(param string, pos int64) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{&chplan.BareIdent{Name: param}, &chplan.LitInt{V: pos}}}
	}
	entry := func(pos int64) chplan.Expr { return at(servedEntryParam, pos) }
	bound := &chplan.BareIdent{Name: servedLabelsParam}
	keys := &chplan.FuncCall{Fn: chplan.FnMapKeys, Args: []chplan.Expr{bound}}
	entries := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedStoredKeyParam, servedValueParam, servedPositionParam}, Body: &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
			servedLabelNameExpr(&chplan.BareIdent{Name: servedStoredKeyParam}),
			&chplan.BareIdent{Name: servedStoredKeyParam},
			&chplan.BareIdent{Name: servedValueParam},
			&chplan.BareIdent{Name: servedPositionParam},
		}}},
		keys,
		&chplan.FuncCall{Fn: chplan.FnMapValues, Args: []chplan.Expr{chplan.CloneExpr(bound)}},
		&chplan.FuncCall{Fn: chplan.FnArrayEnumerate, Args: []chplan.Expr{chplan.CloneExpr(keys)}},
	}}
	// Each served name's winner first: the stored name that needed no
	// rewriting, else the lexically first stored name, and of that stored
	// name its last entry.
	sorted := &chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedEntryParam}, Body: &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
			entry(servedNamePos),
			&chplan.Binary{Op: chplan.OpNe, Left: entry(servedNamePos), Right: entry(servedStoredPos)},
			entry(servedStoredPos),
			&chplan.Binary{Op: chplan.OpSub, Left: &chplan.LitInt{V: 0}, Right: entry(servedPositionPos)},
		}}},
		entries,
	}}
	// The first entry of each run of one served name, its name not empty:
	// an entry whose name differs from the one before it, read off the names
	// shifted one place right (an empty name pushed in front, the last
	// popped), which also drops a leading run of empty names.
	sortedRef := &chplan.BareIdent{Name: servedSortedParam}
	previous := &chplan.FuncCall{Fn: chplan.FnArrayPopBack, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnArrayPushFront, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
				&chplan.Lambda{Params: []string{servedEntryParam}, Body: entry(servedNamePos)},
				sortedRef,
			}},
			&chplan.InlineString{V: ""},
		}},
	}}
	winners := &chplan.FuncCall{Fn: chplan.FnArrayFilter, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedEntryParam, servedPrevParam}, Body: &chplan.Binary{
			Op:    chplan.OpAnd,
			Left:  &chplan.Binary{Op: chplan.OpNe, Left: entry(servedNamePos), Right: &chplan.InlineString{V: ""}},
			Right: &chplan.Binary{Op: chplan.OpNe, Left: entry(servedNamePos), Right: &chplan.BareIdent{Name: servedPrevParam}},
		}},
		chplan.CloneExpr(sortedRef),
		previous,
	}}
	return letExpr(servedLabelsParam, labels, letExpr(servedSortedParam, sorted, &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedEntryParam}, Body: &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
			entry(servedNamePos), entry(servedValuePos),
		}}},
		winners,
	}}))
}
