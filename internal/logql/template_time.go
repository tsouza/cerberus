package logql

import (
	"fmt"
	"strings"

	"github.com/tsouza/cerberus/internal/chplan"
)

// goTimeStringLayout is the layout time.Time.String formats with, which is
// how a template prints `{{ __timestamp__ }}`.
const goTimeStringLayout = "2006-01-02 15:04:05.999999999 -0700 MST"

// templateTimeZone is the zone a template's time values are rendered in.
// The reference renders `__timestamp__` in its process's local zone, and
// its distributed images run in UTC.
const templateTimeZone = "UTC"

// goFracDigits is the number of fractional-second digits a Go layout can
// print: nanoseconds.
const goFracDigits = 9

// goTimeChunk is one element of a Go time layout: literal text, or a
// layout element and the ClickHouse expression rendering it.
type goTimeChunk struct {
	literal string
	render  func(t chplan.Expr) chplan.Expr
}

// goTimeLayout lowers t formatted with the Go time layout to a ClickHouse
// String expression, recognising layout elements by Go's own rules (see
// time.Time.Format). An element it cannot render is refused.
func goTimeLayout(layout string, t chplan.Expr) (chplan.Expr, error) {
	chunks, err := splitGoTimeLayout(layout)
	if err != nil {
		return nil, err
	}
	parts := make([]chplan.Expr, 0, len(chunks))
	for _, c := range chunks {
		if c.render == nil {
			parts = append(parts, &chplan.LitString{V: c.literal})
			continue
		}
		parts = append(parts, c.render(t))
	}
	return concatParts(parts), nil
}

// formatPart renders one ClickHouse formatDateTime specifier of t in the
// template zone.
func formatPart(t chplan.Expr, spec string) chplan.Expr {
	return fnCall(chplan.FnFormatDateTime, t, &chplan.LitString{V: spec}, &chplan.LitString{V: templateTimeZone})
}

// unpadded renders a zero-padded numeric specifier without its padding.
func unpadded(t chplan.Expr, spec string) chplan.Expr {
	return fnCall(chplan.FnToString, fnCall(chplan.FnToUInt32, formatPart(t, spec)))
}

func renderSpec(spec string) func(chplan.Expr) chplan.Expr {
	return func(t chplan.Expr) chplan.Expr { return formatPart(t, spec) }
}

func renderUnpadded(spec string) func(chplan.Expr) chplan.Expr {
	return func(t chplan.Expr) chplan.Expr { return unpadded(t, spec) }
}

func renderConst(s string) func(chplan.Expr) chplan.Expr {
	return func(chplan.Expr) chplan.Expr { return &chplan.LitString{V: s} }
}

// renderName renders a name picked from names by a 1-based numeric
// specifier.
func renderName(spec string, names []string) func(chplan.Expr) chplan.Expr {
	return func(t chplan.Expr) chplan.Expr {
		lits := make([]chplan.Expr, len(names))
		for i, n := range names {
			lits[i] = &chplan.LitString{V: n}
		}
		return fnCall(chplan.FnArrayElement, fnCall(chplan.FnArray, lits...), fnCall(chplan.FnToUInt32, formatPart(t, spec)))
	}
}

var (
	longMonthNames = []string{
		"January", "February", "March", "April", "May", "June", "July",
		"August", "September", "October", "November", "December",
	}
	// longDayNames is ordered by ClickHouse's `%u`: Monday is 1.
	longDayNames = []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}
)

// renderFraction renders the fractional second the way a `.000` (fixed)
// or `.999` (trailing zeros and an all-zero fraction dropped) layout
// element with digits places does, sep being its `.` or `,`.
func renderFraction(digits int, trim bool, sep string) func(chplan.Expr) chplan.Expr {
	return func(t chplan.Expr) chplan.Expr {
		// digitsOf builds a fresh tree per use: a plan node is never
		// aliased into two positions.
		digitsOf := func() chplan.Expr {
			// The fraction counts up from the second's start, before
			// 1970 too: the modulo is taken into [0, 1s).
			nanos := fnCall(chplan.FnModulo,
				bin(chplan.OpAdd, fnCall(chplan.FnModulo, fnCall(chplan.FnToUnixNanos, cl(t)), i64(nanosPerSecond)), i64(nanosPerSecond)),
				i64(nanosPerSecond))
			nine := fnCall(chplan.FnLeftPad, fnCall(chplan.FnToString, nanos),
				fnCall(chplan.FnToUInt64, &chplan.LitInt{V: goFracDigits}), &chplan.LitString{V: "0"})
			return fnCall(chplan.FnSubstring, nine, &chplan.LitInt{V: 1}, &chplan.LitInt{V: int64(digits)})
		}
		if !trim {
			return concatParts([]chplan.Expr{&chplan.LitString{V: sep}, digitsOf()})
		}
		trimmed := func() chplan.Expr { return fnCall(chplan.FnTrimRight, digitsOf(), &chplan.LitString{V: "0"}) }
		return fnCall(chplan.FnIf,
			&chplan.Binary{Op: chplan.OpEq, Left: trimmed(), Right: &chplan.LitString{V: ""}},
			&chplan.LitString{V: ""},
			concatParts([]chplan.Expr{&chplan.LitString{V: sep}, trimmed()}))
	}
}

// startsWithLower reports whether s begins with a lower-case ASCII
// letter, which keeps "Jan" / "Mon" in a word such as "Janet" literal.
func startsWithLower(s string) bool {
	return s != "" && 'a' <= s[0] && s[0] <= 'z'
}

func isDigitAt(s string, i int) bool {
	return i < len(s) && '0' <= s[i] && s[i] <= '9'
}

// splitGoTimeLayout splits a Go time layout into literal text and layout
// elements, recognising each element where time.Time.Format does.
func splitGoTimeLayout(layout string) ([]goTimeChunk, error) {
	var out []goTimeChunk
	var lit strings.Builder
	flush := func() {
		if lit.Len() > 0 {
			out = append(out, goTimeChunk{literal: lit.String()})
			lit.Reset()
		}
	}
	emit := func(r func(chplan.Expr) chplan.Expr) {
		flush()
		out = append(out, goTimeChunk{render: r})
	}
	for i := 0; i < len(layout); {
		rest := layout[i:]
		n, render, err := goTimeElement(layout, i)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			lit.WriteByte(rest[0])
			i++
			continue
		}
		if render == nil {
			// `_2006`: a literal underscore before the year.
			lit.WriteByte('_')
			i++
			continue
		}
		emit(render)
		i += n
	}
	flush()
	return out, nil
}

// zoneElements are the numeric zone elements, longest first, with the
// text each renders for UTC; a `Z` form renders "Z" for UTC.
var zoneElements = []struct{ elem, utc string }{
	{"-07:00:00", "+00:00:00"},
	{"-070000", "+000000"},
	{"-07:00", "+00:00"},
	{"-0700", "+0000"},
	{"-07", "+00"},
}

// goTimeElement reports the layout element starting at layout[i]: its
// length and renderer, a zero length for literal text, or a renderer of
// nil with length 1 for the `_` of `_2006`.
func goTimeElement(layout string, i int) (int, func(chplan.Expr) chplan.Expr, error) {
	rest := layout[i:]
	switch rest[0] {
	case 'J':
		if strings.HasPrefix(rest, "January") {
			return len("January"), renderName("%m", longMonthNames), nil
		}
		if strings.HasPrefix(rest, "Jan") && !startsWithLower(rest[3:]) {
			return len("Jan"), renderSpec("%b"), nil
		}
	case 'M':
		if strings.HasPrefix(rest, "Monday") {
			return len("Monday"), renderName("%u", longDayNames), nil
		}
		if strings.HasPrefix(rest, "Mon") && !startsWithLower(rest[3:]) {
			return len("Mon"), renderSpec("%a"), nil
		}
		if strings.HasPrefix(rest, "MST") {
			return len("MST"), renderConst(templateTimeZone), nil
		}
	case '0':
		if len(rest) >= 2 && '1' <= rest[1] && rest[1] <= '6' {
			spec := [...]string{"%m", "%d", "%I", "%i", "%S", "%y"}[rest[1]-'1']
			return 2, renderSpec(spec), nil
		}
		if strings.HasPrefix(rest, "002") {
			return 3, renderSpec("%j"), nil
		}
	case '1':
		if strings.HasPrefix(rest, "15") {
			return 2, renderSpec("%H"), nil
		}
		return 1, renderUnpadded("%m"), nil
	case '2':
		if strings.HasPrefix(rest, "2006") {
			return 4, renderSpec("%Y"), nil
		}
		return 1, renderUnpadded("%d"), nil
	case '_':
		if strings.HasPrefix(rest, "_2006") {
			return 1, nil, nil
		}
		if strings.HasPrefix(rest, "_2") {
			return 2, func(t chplan.Expr) chplan.Expr {
				return fnCall(chplan.FnLeftPad, unpadded(t, "%d"), fnCall(chplan.FnToUInt64, &chplan.LitInt{V: 2}), &chplan.LitString{V: " "})
			}, nil
		}
		if strings.HasPrefix(rest, "__2") {
			return 3, func(t chplan.Expr) chplan.Expr {
				return fnCall(chplan.FnLeftPad, unpadded(t, "%j"), fnCall(chplan.FnToUInt64, &chplan.LitInt{V: 3}), &chplan.LitString{V: " "})
			}, nil
		}
	case '3':
		return 1, renderUnpadded("%I"), nil
	case '4':
		return 1, renderUnpadded("%i"), nil
	case '5':
		return 1, renderUnpadded("%S"), nil
	case 'P':
		if strings.HasPrefix(rest, "PM") {
			return 2, renderSpec("%p"), nil
		}
	case 'p':
		if strings.HasPrefix(rest, "pm") {
			return 2, func(t chplan.Expr) chplan.Expr { return fnCall(chplan.FnLowerUTF8, formatPart(t, "%p")) }, nil
		}
	case '-':
		for _, z := range zoneElements {
			if strings.HasPrefix(rest, z.elem) {
				return len(z.elem), renderConst(z.utc), nil
			}
		}
	case 'Z':
		for _, z := range zoneElements {
			if strings.HasPrefix(rest, "Z"+z.elem[1:]) {
				return len(z.elem), renderConst("Z"), nil
			}
		}
	case '.', ',':
		if len(rest) > 1 && (rest[1] == '0' || rest[1] == '9') {
			ch := rest[1]
			j := 1
			for j < len(rest) && rest[j] == ch {
				j++
			}
			if !isDigitAt(rest, j) {
				digits := j - 1
				if digits > goFracDigits {
					return 0, nil, fmt.Errorf("a %d-digit fractional second", digits)
				}
				return j, renderFraction(digits, ch == '9', string(rest[0])), nil
			}
		}
	}
	return 0, nil, nil
}
