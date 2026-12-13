package promql

import (
	"github.com/prometheus/common/model"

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
	servedEntryParam     = "sl_e" // one (stored, value, served, position) entry
	servedPrevParam      = "sl_p" // the key of the entry before it
	servedOrdinalParam   = "sl_n" // an entry's 1-based position
	servedLabelsParam    = "sl_l" // the label Map, bound once
	servedSortedParam    = "sl_s" // a sorted entry array, bound once
	servedRawSortedParam = "sl_r" // the stored-name-sorted entry array, bound once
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

// The 1-based positions inside a (stored name, value, served name, stored
// position) entry.
const (
	servedStoredPos   = 1
	servedValuePos    = 2
	servedNamePos     = 3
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
// Both selections sort the entries so the survivor of each group comes first
// and keep an entry whose key differs from the previous entry's, so no
// per-entry lookup over the whole array is needed.
func servedLabelPairsExpr(attrs, name chplan.Expr) chplan.Expr {
	labels := attrs
	if name != nil {
		labels = &chplan.FuncCall{Fn: chplan.FnIf, Args: []chplan.Expr{
			&chplan.Binary{Op: chplan.OpNe, Left: name, Right: &chplan.InlineString{V: ""}},
			&chplan.FuncCall{Fn: chplan.FnMapUpdate, Args: []chplan.Expr{
				chplan.CloneExpr(attrs),
				&chplan.FuncCall{Fn: chplan.FnMap, Args: []chplan.Expr{
					&chplan.InlineString{V: model.MetricNameLabel}, wireMetricNameExpr(chplan.CloneExpr(name)),
				}},
			}},
			chplan.CloneExpr(attrs),
		}}
	}
	at := func(param string, pos int64) chplan.Expr {
		return &chplan.FuncCall{Fn: chplan.FnTupleElement, Args: []chplan.Expr{&chplan.BareIdent{Name: param}, &chplan.LitInt{V: pos}}}
	}
	bound := &chplan.BareIdent{Name: servedLabelsParam}
	keys := &chplan.FuncCall{Fn: chplan.FnMapKeys, Args: []chplan.Expr{bound}}
	entries := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedStoredKeyParam, servedValueParam, servedPositionParam}, Body: &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
			&chplan.BareIdent{Name: servedStoredKeyParam},
			&chplan.BareIdent{Name: servedValueParam},
			servedLabelNameExpr(&chplan.BareIdent{Name: servedStoredKeyParam}),
			&chplan.BareIdent{Name: servedPositionParam},
		}}},
		keys,
		&chplan.FuncCall{Fn: chplan.FnMapValues, Args: []chplan.Expr{chplan.CloneExpr(bound)}},
		&chplan.FuncCall{Fn: chplan.FnArrayEnumerate, Args: []chplan.Expr{chplan.CloneExpr(keys)}},
	}}
	// lastWins: each stored name's last entry first, then one per name.
	lastWins := firstOfEachKey(&chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedEntryParam}, Body: &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
			at(servedEntryParam, servedStoredPos),
			&chplan.Binary{Op: chplan.OpSub, Left: &chplan.LitInt{V: 0}, Right: at(servedEntryParam, servedPositionPos)},
		}}},
		entries,
	}}, servedRawSortedParam, servedStoredPos, at)
	// winners: each served name's policy winner first, then one per name.
	winners := firstOfEachKey(&chplan.FuncCall{Fn: chplan.FnArraySort, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedEntryParam}, Body: &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
			at(servedEntryParam, servedNamePos),
			&chplan.Binary{Op: chplan.OpNe, Left: at(servedEntryParam, servedNamePos), Right: at(servedEntryParam, servedStoredPos)},
			at(servedEntryParam, servedStoredPos),
		}}},
		lastWins,
	}}, servedSortedParam, servedNamePos, at)
	return letExpr(servedLabelsParam, labels, &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedEntryParam}, Body: &chplan.FuncCall{Fn: chplan.FnTuple, Args: []chplan.Expr{
			at(servedEntryParam, servedNamePos), at(servedEntryParam, servedValuePos),
		}}},
		&chplan.FuncCall{Fn: chplan.FnArrayFilter, Args: []chplan.Expr{
			&chplan.Lambda{Params: []string{servedEntryParam}, Body: &chplan.Binary{
				Op: chplan.OpNe, Left: at(servedEntryParam, servedNamePos), Right: &chplan.InlineString{V: ""},
			}},
			winners,
		}},
	}})
}

// firstOfEachKey keeps, of the entries sorted so that equal keys (the entry
// field at keyPos) are adjacent, the first entry of each run of equal keys:
// the one at position 1 and every one whose key differs from the key before
// it, which arrives as the entries' keys shifted one place right: an empty
// key before them all, the last one dropped, so the shifted array is as long
// as the entries — empty for a row with no labels, which arrayFilter
// requires.
func firstOfEachKey(sorted chplan.Expr, param string, keyPos int64, at func(string, int64) chplan.Expr) chplan.Expr {
	bound := &chplan.BareIdent{Name: param}
	keysOf := &chplan.FuncCall{Fn: chplan.FnArrayMap, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedEntryParam}, Body: at(servedEntryParam, keyPos)},
		bound,
	}}
	previous := &chplan.FuncCall{Fn: chplan.FnArrayPopBack, Args: []chplan.Expr{
		&chplan.FuncCall{Fn: chplan.FnArrayConcat, Args: []chplan.Expr{
			&chplan.FuncCall{Fn: chplan.FnArray, Args: []chplan.Expr{&chplan.InlineString{V: ""}}},
			keysOf,
		}},
	}}
	return letExpr(param, sorted, &chplan.FuncCall{Fn: chplan.FnArrayFilter, Args: []chplan.Expr{
		&chplan.Lambda{Params: []string{servedEntryParam, servedPrevParam, servedOrdinalParam}, Body: &chplan.Binary{
			Op:    chplan.OpOr,
			Left:  &chplan.Binary{Op: chplan.OpEq, Left: &chplan.BareIdent{Name: servedOrdinalParam}, Right: &chplan.LitInt{V: 1}},
			Right: &chplan.Binary{Op: chplan.OpNe, Left: at(servedEntryParam, keyPos), Right: &chplan.BareIdent{Name: servedPrevParam}},
		}},
		chplan.CloneExpr(bound),
		previous,
		&chplan.FuncCall{Fn: chplan.FnArrayEnumerate, Args: []chplan.Expr{chplan.CloneExpr(bound)}},
	}})
}
