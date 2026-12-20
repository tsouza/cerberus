package chsql

import "github.com/tsouza/cerberus/internal/chplan"

// A JSON-strategy attribute column is read by a compile-time path:
// `col.`key`.:String` (exprMapAccess) has no form with a runtime key. An
// `arrayMap(k -> body, array('k1', …))` over literal keys whose body reads
// such a column at `k` therefore cannot run as written; jsonKeyUnrolled
// renders it as `array(body[k := 'k1'], …)` instead, one element per key,
// which reads the column at each literal key. Any other arrayMap is left
// to render as written.

// jsonKeyUnrolled returns the unrolled array for f, and whether f is such an
// arrayMap.
func (b *Builder) jsonKeyUnrolled(f *chplan.FuncCall) (chplan.Expr, bool) {
	if f.Fn != chplan.FnArrayMap || len(f.Args) != 2 {
		return nil, false
	}
	lambda, ok := f.Args[0].(*chplan.Lambda)
	if !ok || len(lambda.Params) != 1 {
		return nil, false
	}
	keys, ok := f.Args[1].(*chplan.FuncCall)
	if !ok || keys.Fn != chplan.FnArray {
		return nil, false
	}
	for _, k := range keys.Args {
		if _, ok := k.(*chplan.LitString); !ok {
			return nil, false
		}
	}
	param := lambda.Params[0]
	if !b.readsJSONAtParam(lambda.Body, param) {
		return nil, false
	}
	elems := make([]chplan.Expr, len(keys.Args))
	for i, k := range keys.Args {
		e, ok := substituteParam(lambda.Body, param, k)
		if !ok {
			return nil, false
		}
		elems[i] = e
	}
	return &chplan.FuncCall{Fn: chplan.FnArray, Args: elems}, true
}

// readsJSONAtParam reports whether e reads a JSON-strategy column through a
// MapAccess keyed by the lambda parameter param.
func (b *Builder) readsJSONAtParam(e chplan.Expr, param string) bool {
	found := false
	chplan.InspectExpr(e, func(x chplan.Expr) bool {
		if m, ok := x.(*chplan.MapAccess); ok {
			if key, ok := m.Key.(*chplan.BareIdent); ok && key.Name == param {
				if _, ok := jsonAttrColumn(b, m.Map); ok {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// substituteParam returns e with every reference to the lambda parameter
// param replaced by with. It covers the expression kinds a key-folded
// arrayMap body is built from, and reports false on any other, so a body it
// cannot rewrite is never rendered half-substituted.
func substituteParam(e chplan.Expr, param string, with chplan.Expr) (chplan.Expr, bool) {
	switch v := e.(type) {
	case *chplan.BareIdent:
		if v.Name == param {
			return with, true
		}
		return v, true
	case *chplan.LitString, *chplan.LitInt, *chplan.ColumnRef:
		return v, true
	case *chplan.MapAccess:
		m, ok := substituteParam(v.Map, param, with)
		if !ok {
			return nil, false
		}
		k, ok := substituteParam(v.Key, param, with)
		if !ok {
			return nil, false
		}
		return &chplan.MapAccess{Map: m, Key: k}, true
	case *chplan.FuncCall:
		args := make([]chplan.Expr, len(v.Args))
		for i, a := range v.Args {
			s, ok := substituteParam(a, param, with)
			if !ok {
				return nil, false
			}
			args[i] = s
		}
		out := *v
		out.Args = args
		return &out, true
	}
	return nil, false
}
