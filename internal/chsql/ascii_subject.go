package chsql

import (
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/chplan"
)

// asciiByConstruction reports whether no value e can take holds a byte
// outside ASCII, judged from e's structure alone: whatever its inputs hold, it only ever
// renders a number as text or puts ASCII literals and pieces of such text
// together. A regex test of such a subject needs no invalid-UTF-8 guard
// ([readingOf]): ASCII text is valid UTF-8, and RE2, ClickHouse's regex
// compiler and Go's regexp read it alike.
//
// The proof is by structure:
//
//   - an ASCII string literal is ASCII text;
//   - toString of a number is ASCII text: ClickHouse writes a number with
//     digits, a sign, a decimal point and an exponent marker, or as `nan`,
//     `inf` or `-inf`;
//   - concat of ASCII texts is ASCII text, and so is a substring of one, or
//     a leftPad of one with an ASCII pad: every byte of the result is a byte
//     of an operand;
//   - an if() or multiIf() whose every result branch is ASCII text is ASCII
//     text, whatever its conditions;
//   - a lambda parameter bound to one value
//     (`arrayMap(p -> body, [value])[1]`) reads as that value.
//
// A number is a numeric literal, a conversion to a number type that cannot
// answer NULL (toFloat64, toInt64, toUInt64, toUInt32), a length or a
// position, arithmetic over numbers, or an if() whose result branches are
// numbers. Anything else — a column, a map lookup, a function this list
// does not name — is not proven, and keeps the guard. A wrong proof would
// let an invalid byte through to RE2, where Go's regexp reads it as U+FFFD
// (#3664), so the rules admit only what holds for every input.
func asciiByConstruction(e chplan.Expr) bool {
	return asciiProof{}.text(e)
}

// asciiProof proves the values of an expression's lambda parameters, each
// bound to one value, by what that value is.
type asciiProof map[string]asciiKind

// asciiKind is what a proof established about a value.
type asciiKind uint8

const (
	asciiUnproven asciiKind = iota
	asciiText
	asciiNumber
)

// kind is what p proves e to be: ASCII text, a number, or neither.
func (p asciiProof) kind(e chplan.Expr) asciiKind {
	switch {
	case p.number(e):
		return asciiNumber
	case p.text(e):
		return asciiText
	}
	return asciiUnproven
}

// text reports whether p proves every value of e ASCII text.
func (p asciiProof) text(e chplan.Expr) bool {
	switch v := e.(type) {
	case *chplan.LitString:
		return isASCII(v.V)
	case *chplan.InlineString:
		return isASCII(v.V)
	case *chplan.BareIdent:
		return p[v.Name] == asciiText
	case *chplan.Subscript:
		bound, body, ok := p.binding(v)
		return ok && bound.text(body)
	case *chplan.FuncCall:
		switch v.Fn {
		case chplan.FnToString:
			return len(v.Args) == 1 && p.number(v.Args[0])
		case chplan.FnConcat:
			return len(v.Args) > 0 && p.all(v.Args, p.text)
		case chplan.FnSubstring:
			return len(v.Args) > 0 && p.text(v.Args[0])
		case chplan.FnLeftPad:
			return len(v.Args) == padArgs && p.text(v.Args[0]) && p.text(v.Args[padWithArg])
		case chplan.FnIf, chplan.FnMultiIf:
			return p.branches(v, p.text)
		}
	}
	return false
}

// number reports whether p proves every value of e a number.
func (p asciiProof) number(e chplan.Expr) bool {
	switch v := e.(type) {
	case *chplan.LitInt, *chplan.LitFloat:
		return true
	case *chplan.BareIdent:
		return p[v.Name] == asciiNumber
	case *chplan.Binary:
		switch v.Op {
		case chplan.OpAdd, chplan.OpSub, chplan.OpMul, chplan.OpDiv:
			return p.number(v.Left) && p.number(v.Right)
		}
	case *chplan.Subscript:
		bound, body, ok := p.binding(v)
		return ok && bound.number(body)
	case *chplan.FuncCall:
		switch v.Fn {
		case chplan.FnToFloat64, chplan.FnToInt64, chplan.FnToUInt64, chplan.FnToUInt32,
			chplan.FnLength, chplan.FnStringPosition:
			return true
		case chplan.FnIf, chplan.FnMultiIf:
			return p.branches(v, p.number)
		}
	}
	return false
}

// branches reports whether proven holds for every result branch of the
// if() or multiIf() f: each argument after a condition, and the last.
func (p asciiProof) branches(f *chplan.FuncCall, proven func(chplan.Expr) bool) bool {
	if len(f.Args) < ifArgs || len(f.Args)%2 == 0 {
		return false
	}
	for i := 1; i < len(f.Args); i += 2 {
		if !proven(f.Args[i]) {
			return false
		}
	}
	return proven(f.Args[len(f.Args)-1])
}

// all reports whether proven holds for every one of es.
func (p asciiProof) all(es []chplan.Expr, proven func(chplan.Expr) bool) bool {
	for _, e := range es {
		if !proven(e) {
			return false
		}
	}
	return true
}

// binding reads s as the one-value binding `arrayMap((p1, …) -> body,
// [v1], …)[1]` and answers the proof of body, with each parameter bound to
// what p proves its value to be, and body. It reports false for any other
// subscript.
func (p asciiProof) binding(s *chplan.Subscript) (asciiProof, chplan.Expr, bool) {
	if key, ok := s.Key.(*chplan.LitInt); !ok || key.V != 1 {
		return nil, nil, false
	}
	mapped, ok := s.Container.(*chplan.FuncCall)
	if !ok || mapped.Fn != chplan.FnArrayMap || len(mapped.Args) < 2 {
		return nil, nil, false
	}
	lambda, ok := mapped.Args[0].(*chplan.Lambda)
	if !ok || len(lambda.Params) != len(mapped.Args)-1 {
		return nil, nil, false
	}
	bound := make(asciiProof, len(p)+len(lambda.Params))
	for name, kind := range p {
		bound[name] = kind
	}
	for i, param := range lambda.Params {
		array, ok := mapped.Args[i+1].(*chplan.FuncCall)
		if !ok || array.Fn != chplan.FnArray || len(array.Args) != 1 {
			return nil, nil, false
		}
		bound[param] = p.kind(array.Args[0])
	}
	return bound, lambda.Body, true
}

// The argument counts the proof reads: an if() has a condition and two
// branches, and a leftPad its string, length and pad.
const (
	ifArgs     = 3
	padArgs    = 3
	padWithArg = 2
)

// isASCII reports whether every byte of s is below utf8.RuneSelf.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
