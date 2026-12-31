package logql

import (
	"slices"

	"github.com/tsouza/cerberus/internal/chplan"
)

// maxKeyReadSize bounds, in expression nodes, what [keyResolver] puts in
// place of one read of a key of a stage's labels map. A stage whose value
// for the key is larger, or a chain of `| label_format` stages each reading
// the one before it several times, is read from the map it defines.
const maxKeyReadSize = 256

// keyRead is what a map holds under one key: whether the key is in it, and
// its value, empty when it is not.
type keyRead struct {
	present chplan.Expr
	value   chplan.Expr
	// inMap, when set, tells the presence from the value: the key is present
	// where inMap holds or the value is not empty.
	inMap chplan.Expr
}

// presentAs is k's presence for a reader of k's value. It reads inMap first:
// ClickHouse then computes a parser's map once for the presence and the value,
// where it computes it once for each of two operands it may skip.
func (k keyRead) presentAs(value chplan.Expr) chplan.Expr {
	if k.inMap == nil {
		return k.present
	}
	return orExpr(k.inMap, isHeld(value))
}

// source is k's value for a filter that converts it in several steps, each a
// column that reads the ones before. It reads a parser's map where the map
// holds the key, twice in all, and the emitter then renders the steps as one
// subquery each. Rendered as a single SELECT, as one read of the map is, a
// `| json | k8s_pod > 5B` takes ClickHouse 3.5 s to plan and not 0.3 s.
func (k keyRead) source() chplan.Expr {
	if k.inMap == nil {
		return k.value
	}
	inMap := func(value chplan.Expr) chplan.Expr {
		return fnCall(chplan.FnIf, chplan.CloneExpr(k.inMap), value, &chplan.LitString{V: ""})
	}
	chain, ok := k.value.(*chplan.FuncCall)
	if !ok || chain.Fn != chplan.FnMultiIf {
		return inMap(k.value)
	}
	args := slices.Clone(chain.Args)
	args[len(args)-1] = inMap(args[len(args)-1])
	return &chplan.FuncCall{Fn: chain.Fn, Args: args}
}

// keyResolver answers a read of a constant key of a map a pipeline stage
// defines — the labels map or the structured metadata after `| drop`,
// `| keep` or `| label_format` — from what the stage computes for that key
// alone. The map is built from every key of the table's maps, so a filter
// that reads one key of it reads those whole; the key's own expression reads
// the same key of the table's maps.
type keyResolver struct {
	// defs are the values the stack's layers define, by alias.
	defs map[string]chplan.Expr
	// memo holds the outcome for each layer and key, nil when the key is
	// read from the layer itself.
	memo map[tableRead]*keyRead
}

// resolveFilterKeys rewrites each filter of items, and each value of items
// computed once per row for a filter (any layer but a wide one), to read the
// keys of the stages' maps through a [keyResolver], and returns the filters
// it changed.
func (r *rowLayers) resolveFilterKeys(items []chplan.Node, defs map[string]chplan.Expr) map[*chplan.Filter]bool {
	k := &keyResolver{defs: defs, memo: map[tableRead]*keyRead{}}
	changed := map[*chplan.Filter]bool{}
	for _, item := range items {
		switch n := item.(type) {
		case *chplan.Project:
			if !slices.Contains(r.wide, n) {
				n.Projections[0].Expr = k.rewrite(n.Projections[0].Expr)
			}
		case *chplan.Filter:
			if pred := k.rewrite(n.Predicate); pred != n.Predicate {
				n.Predicate = pred
				changed[n] = true
			}
		}
	}
	return changed
}

// rewrite returns e with each read of a constant key of a layer's map that
// resolves replaced by what it reads, and the conditions that settles folded.
func (k *keyResolver) rewrite(e chplan.Expr) chplan.Expr {
	aliases := make([]string, 0, len(k.defs))
	for alias := range k.defs {
		aliases = append(aliases, alias)
	}
	out := rewriteMapReads(e, aliases, nil, func(read chplan.Expr) chplan.Expr {
		switch v := read.(type) {
		case *chplan.MapAccess:
			if alias, key, ok := constantKeyOf(v.Map, v.Key, aliases); ok {
				if got := k.layer(alias, key); got != nil {
					return chplan.CloneExpr(got.value)
				}
			}
		case *chplan.FuncCall:
			if alias, key, ok := constantKeyOf(v.Args[0], v.Args[1], aliases); ok {
				if got := k.layer(alias, key); got != nil {
					return chplan.CloneExpr(got.present)
				}
			}
		}
		return nil
	})
	if out == e {
		return e
	}
	return foldConditions(out)
}

// layer resolves key in the map the layer alias defines, or returns nil when
// it is to be read from the layer.
func (k *keyResolver) layer(alias, key string) *keyRead {
	at := tableRead{column: alias, key: key, keyed: true}
	if got, done := k.memo[at]; done {
		return got
	}
	got := k.resolve(k.defs[alias], key)
	if got != nil {
		got = &keyRead{present: k.rewrite(got.present), value: k.rewrite(got.value)}
		if exprSize(got.present)+exprSize(got.value) > maxKeyReadSize {
			got = nil
		}
	}
	k.memo[at] = got
	return got
}

// resolve returns what the map expression m holds under key, or nil when m is
// not one of the forms the stages build from keyed parts: a parser's map, for
// one, whose keys are known only per row.
func (k *keyResolver) resolve(m chplan.Expr, key string) *keyRead {
	if m.Equal(emptyLabelMap()) {
		return absentKey()
	}
	switch v := m.(type) {
	case *chplan.ColumnRef:
		if _, isLayer := k.defs[v.Name]; isLayer {
			if got := k.layer(v.Name, key); got != nil {
				return got
			}
		}
		return &keyRead{
			present: fnCall(chplan.FnMapContainsKey, chplan.CloneExpr(v), &chplan.LitString{V: key}),
			value:   &chplan.MapAccess{Map: chplan.CloneExpr(v), Key: &chplan.LitString{V: key}},
		}
	case *chplan.FuncCall:
		return k.resolveCall(v, key)
	}
	return nil
}

func (k *keyResolver) resolveCall(m *chplan.FuncCall, key string) *keyRead {
	switch m.Fn {
	case chplan.FnMap:
		return literalMapKey(m.Args, key)
	case chplan.FnMapUpdate:
		if len(m.Args) != 2 {
			return nil
		}
		under, over := k.resolve(m.Args[0], key), k.resolve(m.Args[1], key)
		if under == nil || over == nil {
			return nil
		}
		return &keyRead{
			present: foldConditions(&chplan.Binary{Op: chplan.OpOr, Left: over.present, Right: under.present}),
			value:   foldConditions(fnCall(chplan.FnIf, chplan.CloneExpr(over.present), over.value, under.value)),
		}
	case chplan.FnIf:
		if len(m.Args) != 3 {
			return nil
		}
		then, otherwise := k.resolve(m.Args[1], key), k.resolve(m.Args[2], key)
		if then == nil || otherwise == nil {
			return nil
		}
		return &keyRead{
			present: foldConditions(fnCall(chplan.FnIf, chplan.CloneExpr(m.Args[0]), then.present, otherwise.present)),
			value:   foldConditions(fnCall(chplan.FnIf, chplan.CloneExpr(m.Args[0]), then.value, otherwise.value)),
		}
	case chplan.FnMapFilter:
		if len(m.Args) != 2 {
			return nil
		}
		keep, ok := m.Args[0].(*chplan.Lambda)
		if !ok || !slices.Equal(keep.Params, []string{projectionKeyParam, projectionValueParam}) {
			return nil
		}
		from := k.resolve(m.Args[1], key)
		if from == nil {
			return nil
		}
		kept, ok := bindEntry(keep.Body, &chplan.LitString{V: key}, from.value)
		if !ok {
			return nil
		}
		return &keyRead{
			present: foldConditions(&chplan.Binary{Op: chplan.OpAnd, Left: from.present, Right: kept}),
			value:   foldConditions(fnCall(chplan.FnIf, chplan.CloneExpr(kept), from.value, &chplan.LitString{V: ""})),
		}
	}
	return nil
}

// absentKey is a key the map does not hold.
func absentKey() *keyRead {
	return &keyRead{present: &chplan.LitBool{V: false}, value: &chplan.LitString{V: ""}}
}

// literalMapKey resolves key in `map(k1, v1, …)`, or returns nil when a key
// of it is not a constant.
func literalMapKey(entries []chplan.Expr, key string) *keyRead {
	got := absentKey()
	for entry := range slices.Chunk(entries, 2) {
		name, ok := entry[0].(*chplan.LitString)
		if !ok {
			return nil
		}
		if name.V == key {
			got = &keyRead{present: &chplan.LitBool{V: true}, value: chplan.CloneExpr(entry[1])}
		}
	}
	return got
}

// bindEntry returns the mapFilter predicate pred for one entry: its key and
// value parameters replaced by key and value. It reports false for a
// predicate holding an expression it does not rebuild.
func bindEntry(pred, key, value chplan.Expr) (chplan.Expr, bool) {
	switch v := pred.(type) {
	case *chplan.BareIdent:
		switch v.Name {
		case projectionKeyParam:
			return key, true
		case projectionValueParam:
			return chplan.CloneExpr(value), true
		}
		return nil, false
	case *chplan.Binary:
		left, okLeft := bindEntry(v.Left, key, value)
		right, okRight := bindEntry(v.Right, key, value)
		return &chplan.Binary{Op: v.Op, Left: left, Right: right}, okLeft && okRight
	case *chplan.InList:
		left, ok := bindEntry(v.Left, key, value)
		return &chplan.InList{Left: left, List: v.List, Negated: v.Negated}, ok
	case *chplan.FuncCall:
		args := make([]chplan.Expr, len(v.Args))
		for i, arg := range v.Args {
			bound, ok := bindEntry(arg, key, value)
			if !ok {
				return nil, false
			}
			args[i] = bound
		}
		return &chplan.FuncCall{Fn: v.Fn, Args: args}, true
	case *chplan.MapAccess, *chplan.ColumnRef, *chplan.LitString, *chplan.LitInt, *chplan.LitFloat, *chplan.LitBool:
		return chplan.CloneExpr(pred), true
	}
	return nil, false
}

// foldConditions returns e with the ANDs, ORs, NOTs, ifs, and string
// equalities and IN lists whose outcome its constants settle, and the ifs
// whose branches are equal, replaced by that outcome, so a branch a constant
// key rules out reads nothing.
func foldConditions(e chplan.Expr) chplan.Expr {
	switch v := e.(type) {
	case *chplan.Binary:
		return foldBinary(v)
	case *chplan.InList:
		return foldInList(v)
	case *chplan.FuncCall:
		return foldCall(v)
	}
	return e
}

// foldBinary is [foldConditions] of an operator.
func foldBinary(v *chplan.Binary) chplan.Expr {
	left, right := foldConditions(v.Left), foldConditions(v.Right)
	switch v.Op {
	case chplan.OpAnd, chplan.OpOr:
		// settles is the operand value that decides the whole.
		settles := v.Op == chplan.OpOr
		l, leftKnown := left.(*chplan.LitBool)
		r, rightKnown := right.(*chplan.LitBool)
		switch {
		case leftKnown && l.V == settles, rightKnown && r.V == settles:
			return &chplan.LitBool{V: settles}
		case leftKnown:
			return right
		case rightKnown:
			return left
		}
	case chplan.OpEq, chplan.OpNe:
		l, leftKnown := left.(*chplan.LitString)
		r, rightKnown := right.(*chplan.LitString)
		if leftKnown && rightKnown {
			return &chplan.LitBool{V: (l.V == r.V) == (v.Op == chplan.OpEq)}
		}
	}
	return &chplan.Binary{Op: v.Op, Left: left, Right: right}
}

// foldInList is [foldConditions] of an IN list.
func foldInList(v *chplan.InList) chplan.Expr {
	left, ok := v.Left.(*chplan.LitString)
	if !ok {
		return v
	}
	found := false
	for _, item := range v.List {
		lit, constant := item.(*chplan.LitString)
		if !constant {
			return v
		}
		found = found || lit.V == left.V
	}
	return &chplan.LitBool{V: found != v.Negated}
}

// foldCall is [foldConditions] of a function call.
func foldCall(v *chplan.FuncCall) chplan.Expr {
	args := make([]chplan.Expr, len(v.Args))
	for i, arg := range v.Args {
		args[i] = foldConditions(arg)
	}
	switch v.Fn {
	case chplan.FnNot:
		if cond, known := args[0].(*chplan.LitBool); known {
			return &chplan.LitBool{V: !cond.V}
		}
	case chplan.FnIf:
		cond, known := args[0].(*chplan.LitBool)
		if args[1].Equal(args[2]) || known && cond.V {
			return args[1]
		}
		if known {
			return args[2]
		}
	case chplan.FnMultiIf:
		return foldBranches(args)
	}
	return &chplan.FuncCall{Fn: v.Fn, Args: args}
}

// foldBranches is a multiIf of args without the branches whose condition is
// known.
func foldBranches(args []chplan.Expr) chplan.Expr {
	var open []chplan.Expr
	last := args[len(args)-1]
	for i := 0; i+1 < len(args); i += 2 {
		cond, known := args[i].(*chplan.LitBool)
		if known && cond.V {
			last = args[i+1]
			break
		}
		if !known {
			open = append(open, args[i], args[i+1])
		}
	}
	if len(open) == 0 {
		return last
	}
	return &chplan.FuncCall{Fn: chplan.FnMultiIf, Args: append(open, last)}
}
