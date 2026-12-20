package logql

import (
	"fmt"
	"strings"

	"github.com/tsouza/cerberus/internal/chplan"
)

// tplPrintf lowers `printf` for a constant format whose verbs are each
// %s, %v, %d or %t applied to an operand of the type the verb prints
// verbatim, plus %%.
func tplPrintf(cc callCtx) (tplVal, error) {
	format, err := cc.constStr(0, "format")
	if err != nil {
		return tplVal{}, err
	}
	var parts []chplan.Expr
	var text strings.Builder
	next := 1
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			text.WriteByte(format[i])
			continue
		}
		if i+1 >= len(format) {
			return tplVal{}, cc.c.unsupported(cc.n, "a printf format ending in %")
		}
		i++
		verb := format[i]
		if verb == '%' {
			text.WriteByte('%')
			continue
		}
		if next >= len(cc.args) {
			return tplVal{}, cc.c.unsupported(cc.n, "a printf verb with no operand")
		}
		arg := cc.args[next]
		ok := false
		switch verb {
		case 's':
			ok = arg.typ == tplString
		case 'v':
			ok = arg.typ != tplTime
		case 'd':
			ok = arg.typ.isInteger()
		case 't':
			ok = arg.typ == tplBool
		}
		if !ok {
			return tplVal{}, cc.c.unsupported(cc.n, fmt.Sprintf("printf verb %%%c on a %s", verb, arg.typ))
		}
		p, err := printed(cc, next)
		if err != nil {
			return tplVal{}, err
		}
		parts = append(parts, lit(text.String()), p)
		text.Reset()
		next++
	}
	if next != len(cc.args) {
		return tplVal{}, cc.c.unsupported(cc.n, "printf operands the format does not use")
	}
	parts = append(parts, lit(text.String()))
	return strVal(concatParts(parts)), nil
}
