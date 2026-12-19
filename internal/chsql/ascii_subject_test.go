package chsql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
)

func TestASCIIByConstruction(t *testing.T) {
	t.Parallel()

	call := func(fn chplan.Fn, args ...chplan.Expr) chplan.Expr { return &chplan.FuncCall{Fn: fn, Args: args} }
	col := func(name string) chplan.Expr { return &chplan.ColumnRef{Name: name} }
	bare := func(name string) chplan.Expr { return &chplan.BareIdent{Name: name} }
	str := func(v string) chplan.Expr { return &chplan.InlineString{V: v} }
	let := func(param string, value, body chplan.Expr) chplan.Expr {
		return &chplan.Subscript{
			Container: call(chplan.FnArrayMap, &chplan.Lambda{Params: []string{param}, Body: body}, call(chplan.FnArray, value)),
			Key:       &chplan.LitInt{V: 1},
		}
	}
	number := call(chplan.FnToFloat64, col("Value"))
	text := call(chplan.FnToString, number)

	for _, tc := range []struct {
		name string
		e    chplan.Expr
		want bool
	}{
		{"an ASCII literal", &chplan.LitString{V: "+Inf"}, true},
		{"a literal holding a non-ASCII byte", &chplan.LitString{V: "µs"}, false},
		{"an inline literal holding a non-ASCII byte", str("\xff"), false},
		{"a column", col("le"), false},
		{"a map lookup", &chplan.MapAccess{Map: col("Attributes"), Key: &chplan.LitString{V: "le"}}, false},
		{"a number's text", text, true},
		{"a column's text", call(chplan.FnToString, col("le")), false},
		{"the text of a conversion the proof does not list", call(chplan.FnToString, call(chplan.FnToFloat64OrNull, col("le"))), false},
		{"a length's text", call(chplan.FnToString, call(chplan.FnLength, col("le"))), true},
		{"arithmetic's text", call(chplan.FnToString, &chplan.Binary{Op: chplan.OpAdd, Left: number, Right: &chplan.LitInt{V: 1}}), true},
		{"text of arithmetic over a column", call(chplan.FnToString, &chplan.Binary{Op: chplan.OpAdd, Left: col("v"), Right: &chplan.LitInt{V: 1}}), false},
		{"a concat of ASCII texts", call(chplan.FnConcat, str("0."), text), true},
		{"a concat with a column", call(chplan.FnConcat, str("0."), col("le")), false},
		{"a substring of ASCII text", call(chplan.FnSubstring, text, &chplan.LitInt{V: 2}), true},
		{"a substring of a column", call(chplan.FnSubstring, col("le"), &chplan.LitInt{V: 2}), false},
		{"a leftPad with an ASCII pad", call(chplan.FnLeftPad, str(""), &chplan.LitInt{V: 3}, str("0")), true},
		{"a leftPad with a non-ASCII pad", call(chplan.FnLeftPad, str(""), &chplan.LitInt{V: 3}, str("µ")), false},
		{"an if() of ASCII branches over any condition", call(chplan.FnIf, &chplan.Binary{Op: chplan.OpEq, Left: col("le"), Right: str("\xff")}, str("a"), text), true},
		{"an if() with a column branch", call(chplan.FnIf, col("c"), str("a"), col("le")), false},
		{"a multiIf() of ASCII branches", call(chplan.FnMultiIf, col("c"), str("NaN"), col("d"), str("+Inf"), text), true},
		{"a multiIf() with a column default", call(chplan.FnMultiIf, col("c"), str("NaN"), col("le")), false},
		{"a parameter bound to a number, read as text", let("v", number, call(chplan.FnToString, bare("v"))), true},
		{"a parameter bound to a column, read as text", let("v", col("le"), call(chplan.FnToString, bare("v"))), false},
		{"a parameter bound to ASCII text", let("s", text, call(chplan.FnSubstring, bare("s"), &chplan.LitInt{V: 2})), true},
		{"a parameter bound to a column", let("s", col("le"), bare("s")), false},
		{"an unbound parameter", bare("s"), false},
		{"an inner binding shadows an outer one", let("s", text, let("s", col("le"), bare("s"))), false},
		{"a binding read at a position other than its value", &chplan.Subscript{
			Container: call(chplan.FnArrayMap, &chplan.Lambda{Params: []string{"s"}, Body: bare("s")}, call(chplan.FnArray, text)),
			Key:       &chplan.LitInt{V: 2},
		}, false},
		{"a map over an array of several values", &chplan.Subscript{
			Container: call(chplan.FnArrayMap, &chplan.Lambda{Params: []string{"s"}, Body: bare("s")}, call(chplan.FnArray, text, col("le"))),
			Key:       &chplan.LitInt{V: 1},
		}, false},
		{"a literal holding the byte 0x80", &chplan.LitString{V: "\x80"}, false},
		{"an empty concat", call(chplan.FnConcat), false},
		{"a substring of nothing", call(chplan.FnSubstring), false},
		{"a leftPad without its pad", call(chplan.FnLeftPad, str(""), &chplan.LitInt{V: 3}), false},
		{"an if() whose then-branch is a column", call(chplan.FnIf, col("c"), col("le"), str("a")), false},
		{"a multiIf() with an even argument count", call(chplan.FnMultiIf, col("c"), str("a"), col("le"), str("b")), false},
		{"the text of a number bound to a parameter", call(chplan.FnToString, let("v", number, bare("v"))), true},
		{"the text of a column bound to a parameter", call(chplan.FnToString, let("v", col("le"), bare("v"))), false},
		{"a subscript of another higher-order function", &chplan.Subscript{
			Container: call(chplan.FnArrayFilter, &chplan.Lambda{Params: []string{"s"}, Body: bare("s")}, call(chplan.FnArray, text)),
			Key:       &chplan.LitInt{V: 1},
		}, false},
		{"a lambda with more parameters than arrays", &chplan.Subscript{
			Container: call(chplan.FnArrayMap, &chplan.Lambda{Params: []string{"s", "t"}, Body: bare("s")}, call(chplan.FnArray, text)),
			Key:       &chplan.LitInt{V: 1},
		}, false},
		{"a map over a column rather than one value", &chplan.Subscript{
			Container: call(chplan.FnArrayMap, &chplan.Lambda{Params: []string{"s"}, Body: bare("s")}, col("les")),
			Key:       &chplan.LitInt{V: 1},
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := asciiByConstruction(tc.e); got != tc.want {
				t.Errorf("asciiByConstruction = %v, want %v", got, tc.want)
			}
		})
	}
}
