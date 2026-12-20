package logql

import (
	"fmt"
	"sort"
	"strings"
	"text/template/parse"

	"github.com/tsouza/cerberus/internal/chplan"
)

// Time values of a reference template. A template's time.Time is held as
// a ClickHouse Tuple(Int64, Int64, Int64, String, UInt8): the Unix second
// and the nanosecond within it, as time.Time itself keeps them, then its
// location — the zone offset in seconds, the zone's name, and which
// location it is ([locUTC], [locLocal] or a fixed zone a parse made). A
// time outside DateTime64's range — a Unix second count of ten digits
// reaches 2286 — stays exact, as it is rendered by civil-date arithmetic
// rather than by formatDateTime. The reference's local zone is UTC, as
// its images run: `__timestamp__` and `unixToTime` are time.Unix values in
// it, and sprig's date renders in it.

// goTimeStringLayout is the layout time.Time.String formats with, which is
// how a template prints a time.
const goTimeStringLayout = "2006-01-02 15:04:05.999999999 -0700 MST"

// goFracDigits is the number of fractional-second digits a Go layout can
// print: nanoseconds.
const goFracDigits = 9

// Calendar constants of the civil-date arithmetic (Howard Hinnant's
// days-to-civil algorithm, which counts years from March).
const (
	secondsPerMinute = 60
	secondsPerHour   = 3600
	secondsPerDay    = 86400
	daysPerWeek      = 7
	hoursPerHalfDay  = 12
	// unixEpochWeekday is the weekday of 1970-01-01, a Thursday, counted
	// from Sunday as time.Weekday counts.
	unixEpochWeekday = 4
	// civilEpochShift moves day 0 from 1970-01-01 to 0000-03-01, the
	// start of the era the algorithm counts in.
	civilEpochShift = 719468
	daysPerEra      = 146097
	yearsPerEra     = 400
	daysPerYear     = 365
	// daysPer4Years / daysPerCentury / lastDayOfEra are the leap-day
	// corrections of a day within an era.
	daysPer4Years   = 1460
	daysPerCentury  = 36524
	lastDayOfEra    = daysPerEra - 1
	marchBasedMonth = 153
	// marchToJanuary is the month index, counting from March, at which
	// the months move into the next civil year.
	marchToJanuary  = 10
	yearsPerCentury = 100
	twoDigitYear    = 100
)

// The locations a time can carry: time.UTC, time.Local, or a fixed zone
// time.Parse made for an offset or zone name the local zone does not
// have.
const (
	locUTC   = 0
	locLocal = 1
	locFixed = 2
)

// localZoneName is the zone name the reference's local zone, UTC, gives
// every instant.
const localZoneName = "UTC"

// zeroTimeUnix is time.Time{}'s Unix second: January 1 of year 1, UTC.
const zeroTimeUnix = -62135596800

// zonedTime builds a time value from its parts. plain says the location is
// known to be time.UTC or time.Local, never a fixed zone.
func zonedTime(sec, nsec, offset, zone, loc chplan.Expr, plain bool) tplVal {
	return tplVal{typ: tplTime, plainZone: plain, expr: fnCall(chplan.FnTuple, sec, nsec, offset, zone, fnCall(chplan.FnToUInt8, loc))}
}

// timeVal builds a time.Unix value, in the local zone, from its Unix
// second and nanosecond.
func timeVal(sec, nsec chplan.Expr) tplVal {
	return zonedTime(sec, nsec, i64(0), lit(localZoneName), i64(locLocal), true)
}

// timeSec / timeNsec / timeOffset / timeZone / timeLoc read a time value's
// parts.
func timeSec(t chplan.Expr) chplan.Expr    { return tuple(t, 1) }
func timeNsec(t chplan.Expr) chplan.Expr   { return tuple(t, 2) }
func timeOffset(t chplan.Expr) chplan.Expr { return tuple(t, 3) }
func timeZone(t chplan.Expr) chplan.Expr   { return tuple(t, 4) }
func timeLoc(t chplan.Expr) chplan.Expr    { return tuple(t, 5) }

// inLocal is t.In(time.Local): the same instant in the local zone.
func inLocal(t chplan.Expr) chplan.Expr {
	return zonedTime(timeSec(t), timeNsec(t), i64(0), lit(localZoneName), i64(locLocal), true).expr
}

// posMod is a mod b in [0, b).
func posMod(a chplan.Expr, b int64) chplan.Expr {
	return fnCall(chplan.FnModulo, bin(chplan.OpAdd, fnCall(chplan.FnModulo, a, i64(b)), i64(b)), i64(b))
}

// timeFromNanos is time.Unix(0, nanos).
func timeFromNanos(nanos chplan.Expr) tplVal {
	return timeVal(floorDiv(nanos, nanosPerSecond), posMod(cl(nanos), nanosPerSecond))
}

// civilTime is a time's fields in its own location, each an expression
// over bound identifiers, with the location's offset and zone name.
type civilTime struct {
	year, month, day, yday, weekday, hour, minute, second, nsec chplan.Expr
	offset, zone                                                chplan.Expr
}

// tuple reads field i of a bound tuple.
func tuple(t chplan.Expr, i int64) chplan.Expr {
	return fnCall(chplan.FnTupleElement, cl(t), &chplan.LitInt{V: i})
}

// civil binds t's civil fields and hands them to body.
func (c *templateCompiler) civil(t chplan.Expr, body func(civilTime) chplan.Expr) chplan.Expr {
	idiv := func(a chplan.Expr, b int64) chplan.Expr { return fnCall(chplan.FnIntDiv, a, i64(b)) }
	return c.let(t, func(tv chplan.Expr) chplan.Expr {
		local := func() chplan.Expr { return bin(chplan.OpAdd, timeSec(tv), timeOffset(tv)) }
		days := floorDiv(local(), secondsPerDay)
		parts := fnCall(chplan.FnTuple, days, posMod(local(), secondsPerDay), timeNsec(tv))
		return c.let(parts, func(dsn chplan.Expr) chplan.Expr {
			z := bin(chplan.OpAdd, tuple(dsn, 1), i64(civilEpochShift))
			era := floorDiv(z, daysPerEra)
			return c.let(fnCall(chplan.FnTuple, era, bin(chplan.OpSub, cl(z), bin(chplan.OpMul, cl(era), i64(daysPerEra)))), func(ed chplan.Expr) chplan.Expr {
				doe := func() chplan.Expr { return tuple(ed, 2) }
				yoe := idiv(bin(chplan.OpSub, bin(chplan.OpAdd, bin(chplan.OpSub, doe(), idiv(doe(), daysPer4Years)),
					idiv(doe(), daysPerCentury)), idiv(doe(), lastDayOfEra)), daysPerYear)
				return c.let(yoe, func(yo chplan.Expr) chplan.Expr {
					doy := bin(chplan.OpSub, doe(), bin(chplan.OpSub, bin(chplan.OpAdd, bin(chplan.OpMul, i64(daysPerYear), cl(yo)),
						idiv(cl(yo), 4)), idiv(cl(yo), yearsPerCentury)))
					return c.let(doy, func(dy chplan.Expr) chplan.Expr {
						mp := idiv(bin(chplan.OpAdd, bin(chplan.OpMul, i64(5), cl(dy)), i64(2)), marchBasedMonth)
						return c.let(mp, func(m chplan.Expr) chplan.Expr {
							day := bin(chplan.OpAdd, bin(chplan.OpSub, cl(dy),
								idiv(bin(chplan.OpAdd, bin(chplan.OpMul, i64(marchBasedMonth), cl(m)), i64(2)), 5)), i64(1))
							month := fnCall(chplan.FnIf, bin(chplan.OpLt, cl(m), i64(marchToJanuary)),
								bin(chplan.OpAdd, cl(m), i64(3)), bin(chplan.OpSub, cl(m), i64(9)))
							year := bin(chplan.OpAdd, bin(chplan.OpAdd, cl(yo), bin(chplan.OpMul, tuple(ed, 1), i64(yearsPerEra))),
								fnCall(chplan.FnIf, bin(chplan.OpLe, cl(month), i64(2)), i64(1), i64(0)))
							return c.let(fnCall(chplan.FnTuple, year, month, day), func(ymd chplan.Expr) chplan.Expr {
								sod := func() chplan.Expr { return tuple(dsn, 2) }
								yday := bin(chplan.OpAdd, bin(chplan.OpSub, tuple(dsn, 1), c.daysFromCivilJan1(tuple(ymd, 1))), i64(1))
								return body(civilTime{
									year: tuple(ymd, 1), month: tuple(ymd, 2), day: tuple(ymd, 3),
									yday:    yday,
									weekday: posMod(bin(chplan.OpAdd, tuple(dsn, 1), i64(unixEpochWeekday)), daysPerWeek),
									hour:    idiv(sod(), secondsPerHour),
									minute:  idiv(posMod(sod(), secondsPerHour), secondsPerMinute),
									second:  posMod(sod(), secondsPerMinute),
									nsec:    tuple(dsn, 3),
									offset:  timeOffset(tv),
									zone:    timeZone(tv),
								})
							})
						})
					})
				})
			})
		})
	})
}

// daysFromCivilJan1 is the day count since 1970 of January 1 of year:
// Hinnant's days-from-civil for January 1, which falls in the previous
// March-based year.
func (c *templateCompiler) daysFromCivilJan1(year chplan.Expr) chplan.Expr {
	y := bin(chplan.OpSub, year, i64(1))
	return c.let(fnCall(chplan.FnTuple, y, floorDiv(cl(y), yearsPerEra)), func(ye chplan.Expr) chplan.Expr {
		yoe := bin(chplan.OpSub, tuple(ye, 1), bin(chplan.OpMul, tuple(ye, 2), i64(yearsPerEra)))
		// The March-based day of the year January 1 is.
		const jan1DayOfYear = (marchBasedMonth*marchToJanuary + 2) / 5
		doe := bin(chplan.OpAdd, bin(chplan.OpSub, bin(chplan.OpAdd, bin(chplan.OpMul, cl(yoe), i64(daysPerYear)),
			fnCall(chplan.FnIntDiv, cl(yoe), i64(4))), fnCall(chplan.FnIntDiv, cl(yoe), i64(yearsPerCentury))), i64(jan1DayOfYear))
		return bin(chplan.OpSub, bin(chplan.OpAdd, bin(chplan.OpMul, tuple(ye, 2), i64(daysPerEra)), doe), i64(civilEpochShift))
	})
}

// goTimeChunk is one element of a Go time layout: literal text, or a
// layout element.
type goTimeChunk struct {
	literal string
	std     *goStd
}

// goTimeLayout lowers t formatted with the Go time layout to a ClickHouse
// String expression, recognising layout elements by Go's own rules (see
// time.Time.Format). An element it cannot render is refused.
func (c *templateCompiler) goTimeLayout(layout string, t chplan.Expr) (chplan.Expr, error) {
	chunks, err := splitGoTimeLayout(layout)
	if err != nil {
		return nil, err
	}
	return c.civil(t, func(ct civilTime) chplan.Expr {
		parts := make([]chplan.Expr, 0, len(chunks))
		for _, ch := range chunks {
			if ch.std == nil {
				parts = append(parts, lit(ch.literal))
				continue
			}
			parts = append(parts, ch.std.render(ct))
		}
		return concatParts(parts)
	}), nil
}

// field renders a non-negative field in decimal, padded with pad to
// width (unpadded for width 0).
func field(get func(civilTime) chplan.Expr, width int64, pad string) func(civilTime) chplan.Expr {
	return func(t civilTime) chplan.Expr {
		if width == 0 {
			return decimal(cl(get(t)))
		}
		return padLeft(decimal(cl(get(t))), i64(width), pad)
	}
}

func hour12(t civilTime) chplan.Expr {
	h := posMod(cl(t.hour), hoursPerHalfDay)
	return fnCall(chplan.FnIf, bin(chplan.OpEq, h, i64(0)), i64(hoursPerHalfDay), cl(h))
}

// renderName renders the name a field picks from names, the field
// counting from base.
func renderName(get func(civilTime) chplan.Expr, names []string, base int64) func(civilTime) chplan.Expr {
	return func(t civilTime) chplan.Expr {
		lits := make([]chplan.Expr, len(names))
		for i, n := range names {
			lits[i] = lit(n)
		}
		return fnCall(chplan.FnArrayElement, fnCall(chplan.FnArray, lits...), bin(chplan.OpAdd, cl(get(t)), i64(1-base)))
	}
}

var (
	longMonthNames = []string{
		"January", "February", "March", "April", "May", "June", "July",
		"August", "September", "October", "November", "December",
	}
	// longDayNames is ordered by time.Weekday: Sunday is 0.
	longDayNames = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
)

// shortNameLen is the length of a time layout's abbreviated names.
const shortNameLen = 3

func shortNames(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = n[:shortNameLen]
	}
	return out
}

// renderFraction renders the fractional second the way a `.000` (fixed)
// or `.999` (trailing zeros and an all-zero fraction dropped) layout
// element with digits places does, sep being its `.` or `,`.
func renderFraction(digits int, trim bool, sep string) func(civilTime) chplan.Expr {
	return func(t civilTime) chplan.Expr {
		digitsOf := func() chplan.Expr {
			nine := padLeft(decimal(cl(t.nsec)), i64(goFracDigits), "0")
			return fnCall(chplan.FnSubstring, nine, &chplan.LitInt{V: 1}, &chplan.LitInt{V: int64(digits)})
		}
		if !trim {
			return concatParts([]chplan.Expr{lit(sep), digitsOf()})
		}
		trimmed := func() chplan.Expr { return fnCall(chplan.FnTrimRight, digitsOf(), lit("0")) }
		return fnCall(chplan.FnIf,
			bin(chplan.OpEq, trimmed(), lit("")),
			lit(""),
			concatParts([]chplan.Expr{lit(sep), trimmed()}))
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
	for i := 0; i < len(layout); {
		rest := layout[i:]
		n, std, err := goTimeElement(layout, i)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			lit.WriteByte(rest[0])
			i++
			continue
		}
		if std.render == nil {
			// `_2006`: a literal underscore before the year.
			lit.WriteByte('_')
			i++
			continue
		}
		flush()
		out = append(out, goTimeChunk{std: &std})
		i += n
	}
	flush()
	return out, nil
}

// goZoneElem is one numeric zone layout element: its text, whether it is
// an ISO 8601 form (a `Z` for a zero offset), and which of a colon, the
// minutes and the seconds it writes.
type goZoneElem struct {
	elem                   string
	iso, colon, short, sec bool
}

// zoneElements are the numeric zone elements, longest first within each
// spelling.
var zoneElements = []goZoneElem{
	{elem: "Z07:00:00", iso: true, colon: true, sec: true},
	{elem: "-07:00:00", colon: true, sec: true},
	{elem: "Z070000", iso: true, sec: true},
	{elem: "-070000", sec: true},
	{elem: "Z07:00", iso: true, colon: true},
	{elem: "-07:00", colon: true},
	{elem: "Z0700", iso: true},
	{elem: "-0700"},
	{elem: "Z07", iso: true, short: true},
	{elem: "-07", short: true},
}

// renderZone renders the offset as time.Format writes the zone element z:
// the sign of the offset's whole minutes, hours, then minutes and seconds
// as z asks, each two digits.
func renderZone(z goZoneElem) func(civilTime) chplan.Expr {
	return func(t civilTime) chplan.Expr {
		minutes := fnCall(chplan.FnIntDiv, cl(t.offset), i64(secondsPerMinute))
		absMin := fnCall(chplan.FnAbs, cl(minutes))
		two := func(e chplan.Expr) chplan.Expr { return padLeft(decimal(e), i64(2), "0") }
		parts := []chplan.Expr{
			fnCall(chplan.FnIf, bin(chplan.OpLt, minutes, i64(0)), lit("-"), lit("+")),
			two(fnCall(chplan.FnIntDiv, cl(absMin), i64(secondsPerMinute))),
		}
		if z.colon {
			parts = append(parts, lit(":"))
		}
		if !z.short {
			parts = append(parts, two(fnCall(chplan.FnModulo, cl(absMin), i64(secondsPerMinute))))
		}
		if z.sec {
			if z.colon {
				parts = append(parts, lit(":"))
			}
			parts = append(parts, two(fnCall(chplan.FnModulo, fnCall(chplan.FnAbs, cl(t.offset)), i64(secondsPerMinute))))
		}
		out := concatParts(parts)
		if z.iso {
			return fnCall(chplan.FnIf, bin(chplan.OpEq, cl(t.offset), i64(0)), lit("Z"), out)
		}
		return out
	}
}

// renderZoneName renders the MST element: the zone's name, or, for a zone
// with none, its offset as -0700 writes it.
func renderZoneName(t civilTime) chplan.Expr {
	return fnCall(chplan.FnIf, bin(chplan.OpNe, cl(t.zone), lit("")), cl(t.zone), renderZone(goZoneElem{elem: "-0700"})(t))
}

func getYear(t civilTime) chplan.Expr    { return t.year }
func getMonth(t civilTime) chplan.Expr   { return t.month }
func getDay(t civilTime) chplan.Expr     { return t.day }
func getYday(t civilTime) chplan.Expr    { return t.yday }
func getWeekday(t civilTime) chplan.Expr { return t.weekday }
func getHour(t civilTime) chplan.Expr    { return t.hour }
func getMinute(t civilTime) chplan.Expr  { return t.minute }
func getSecond(t civilTime) chplan.Expr  { return t.second }

func getYear2(t civilTime) chplan.Expr { return posMod(cl(t.year), twoDigitYear) }

// goStd is one layout element, as time's nextStdChunk recognises it: the
// element's text (std) — its zone element or fraction shape for those —
// and its rendering of a time's civil fields.
type goStd struct {
	std    string
	zone   *goZoneElem
	digits int
	trim   bool
	sep    byte
	render func(civilTime) chplan.Expr
}

// goFixedElement is a layout element spelled by fixed text. word says the
// element is a name ("Jan", "Mon") that a lower-case letter after it turns
// back into literal text.
type goFixedElement struct {
	std    string
	word   bool
	render func(civilTime) chplan.Expr
}

// goFixedElements are the fixed-text layout elements, each before any
// shorter one it starts with, as time's nextStdChunk tries them. "_2006"
// has no renderer: it is a literal underscore before the year.
var goFixedElements = []goFixedElement{
	{std: "January", render: renderName(getMonth, longMonthNames, 1)},
	{std: "Jan", word: true, render: renderName(getMonth, shortNames(longMonthNames), 1)},
	{std: "Monday", render: renderName(getWeekday, longDayNames, 0)},
	{std: "Mon", word: true, render: renderName(getWeekday, shortNames(longDayNames), 0)},
	{std: "MST", render: renderZoneName},
	{std: "01", render: field(getMonth, 2, "0")},
	{std: "02", render: field(getDay, 2, "0")},
	{std: "03", render: field(hour12, 2, "0")},
	{std: "04", render: field(getMinute, 2, "0")},
	{std: "05", render: field(getSecond, 2, "0")},
	{std: "06", render: field(getYear2, 2, "0")},
	{std: "002", render: field(getYday, 3, "0")},
	{std: "15", render: field(getHour, 2, "0")},
	{std: "1", render: field(getMonth, 0, "")},
	{std: "2006", render: field(getYear, 4, "0")},
	{std: "2", render: field(getDay, 0, "")},
	{std: "_2006"},
	{std: "_2", render: field(getDay, 2, " ")},
	{std: "__2", render: field(getYday, 3, " ")},
	{std: "3", render: field(hour12, 0, "")},
	{std: "4", render: field(getMinute, 0, "")},
	{std: "5", render: field(getSecond, 0, "")},
	{std: "PM", render: meridiem("AM", "PM")},
	{std: "pm", render: meridiem("am", "pm")},
}

// goTimeElement reports the layout element starting at layout[i]: its
// length and element, a zero length for literal text, or an element with
// no renderer and length 1 for the `_` of `_2006`.
func goTimeElement(layout string, i int) (int, goStd, error) {
	rest := layout[i:]
	for _, e := range goFixedElements {
		if !strings.HasPrefix(rest, e.std) || (e.word && startsWithLower(rest[len(e.std):])) {
			continue
		}
		if e.render == nil {
			return 1, goStd{}, nil
		}
		return len(e.std), goStd{std: e.std, render: e.render}, nil
	}
	for k := range zoneElements {
		z := &zoneElements[k]
		if strings.HasPrefix(rest, z.elem) {
			return len(z.elem), goStd{std: z.elem, zone: z, render: renderZone(*z)}, nil
		}
	}
	return goFractionElement(rest)
}

// goFractionElement reports a `.000` / `.999` (or comma) fractional-second
// element at the start of rest: a run of one digit, 0 or 9, not followed by
// another digit.
func goFractionElement(rest string) (int, goStd, error) {
	if len(rest) < 2 || (rest[0] != '.' && rest[0] != ',') || (rest[1] != '0' && rest[1] != '9') {
		return 0, goStd{}, nil
	}
	ch := rest[1]
	j := 1
	for j < len(rest) && rest[j] == ch {
		j++
	}
	if isDigitAt(rest, j) {
		return 0, goStd{}, nil
	}
	digits := j - 1
	if digits > goFracDigits {
		return 0, goStd{}, fmt.Errorf("a %d-digit fractional second", digits)
	}
	return j, goStd{
		std: rest[:j], digits: digits, trim: ch == '9', sep: rest[0],
		render: renderFraction(digits, ch == '9', string(rest[0])),
	}, nil
}

func meridiem(am, pm string) func(civilTime) chplan.Expr {
	return func(t civilTime) chplan.Expr {
		return fnCall(chplan.FnIf, bin(chplan.OpGe, cl(t.hour), i64(hoursPerHalfDay)), lit(pm), lit(am))
	}
}

// nanosPerMicrosecond is time.Microsecond in nanoseconds.
const nanosPerMicrosecond = 1_000

// unixToTimeUnits maps the length of unixToTime's text to the unit it
// counts, in nanoseconds; 0 means days.
var unixToTimeUnits = map[int64]int64{
	5:  0,
	10: nanosPerSecond,
	13: nanosPerMillisecond,
	16: nanosPerMicrosecond,
	19: 1,
}

// tplUnixToTime lowers the reference's unixToTime: the text parsed by
// strconv.ParseInt(s, 10, 64) and read, by its length in bytes, as days
// (5), seconds (10), milliseconds (13), microseconds (16) or nanoseconds
// (19) — time.Unix(i*86400, 0), time.Unix(i, 0) or time.Unix(0, i*unit),
// the product wrapping as Go's int64 does. A text ParseInt rejects, or of
// another length, fails the call.
func tplUnixToTime(cc callCtx) (tplVal, error) {
	c := cc.c
	s := cc.args[0]
	n := byteLen(s.use())
	i := fnCall(chplan.FnToInt64OrZero, s.use())
	lengths := make([]int64, 0, len(unixToTimeUnits))
	for l := range unixToTimeUnits {
		lengths = append(lengths, l)
	}
	sort.Slice(lengths, func(a, b int) bool { return lengths[a] < lengths[b] })
	var sec, nsec []chplan.Expr
	var knownLen chplan.Expr = &chplan.LitBool{V: false}
	for _, l := range lengths {
		unit := unixToTimeUnits[l]
		cond := func() chplan.Expr { return bin(chplan.OpEq, cl(n), i64(l)) }
		knownLen = bin(chplan.OpOr, knownLen, cond())
		switch unit {
		case 0:
			sec = append(sec, cond(), bin(chplan.OpMul, cl(i), i64(secondsPerDay)))
			nsec = append(nsec, cond(), i64(0))
		case nanosPerSecond:
			sec = append(sec, cond(), cl(i))
			nsec = append(nsec, cond(), i64(0))
		default:
			nanos := bin(chplan.OpMul, cl(i), i64(unit))
			sec = append(sec, cond(), floorDiv(nanos, nanosPerSecond))
			nsec = append(nsec, cond(), posMod(cl(nanos), nanosPerSecond))
		}
	}
	sec = append(sec, i64(0))
	nsec = append(nsec, i64(0))
	out := timeVal(fnCall(chplan.FnMultiIf, sec...), fnCall(chplan.FnMultiIf, nsec...))
	// The parse error, else fmt.Errorf's %w of the nil error the length
	// switch wraps.
	reason := c.let(c.goParseIntDecError(s.use()), func(pe chplan.Expr) chplan.Expr {
		return fnCall(chplan.FnMultiIf, bin(chplan.OpNe, cl(pe), lit("")), cl(pe), notExpr(knownLen), lit("%!w(<nil>)"), lit(""))
	})
	return cc.failWith(out, c.let(reason, func(r chplan.Expr) chplan.Expr {
		return fnCall(chplan.FnIf, bin(chplan.OpEq, cl(r), lit("")), lit(""),
			concatParts([]chplan.Expr{lit("unable to parse time '"), s.use(), lit("': "), cl(r)}))
	})), nil
}

// goParseIntDecError is the error text of strconv.ParseInt(s, 10, 64), ""
// when it parses: an optional sign and decimal digits whose magnitude
// fits int64.
func (c *templateCompiler) goParseIntDecError(s chplan.Expr) chplan.Expr {
	return c.let(s, func(src chplan.Expr) chplan.Expr {
		digits := fnCall(chplan.FnRegexReplaceFirst, cl(src), lit("^[+-]"), lit(""))
		mag := fnCall(chplan.FnRegexReplaceFirst, digits, lit("^0+"), lit(""))
		limit := goIntSyntaxes[0].limit
		limitLen := &chplan.LitInt{V: int64(len(limit))}
		inRange := bin(chplan.OpOr,
			bin(chplan.OpLt, fnCall(chplan.FnLength, cl(mag)), limitLen),
			chplan.AllOf(bin(chplan.OpEq, fnCall(chplan.FnLength, cl(mag)), cl(limitLen)),
				fnCall(chplan.FnIf, fnCall(chplan.FnStartsWith, cl(src), lit("-")),
					bin(chplan.OpLe, cl(mag), lit(limit)), bin(chplan.OpLt, mag, lit(limit)))))
		reason := fnCall(chplan.FnMultiIf,
			notExpr(fnCall(chplan.FnRegexMatch, cl(src), lit(`^[+-]?[0-9]+$`))), lit("invalid syntax"),
			notExpr(inRange), lit("value out of range"),
			lit(""))
		return c.let(reason, func(r chplan.Expr) chplan.Expr {
			return fnCall(chplan.FnIf, bin(chplan.OpEq, cl(r), lit("")), lit(""),
				concatParts([]chplan.Expr{lit("strconv.ParseInt: parsing "), c.goQuote(cl(src)), lit(": "), cl(r)}))
		})
	})
}

// tplEpoch lowers unixEpoch / unixEpochMillis / unixEpochNanos: the
// time's Unix count of the unit, as a decimal string — time.Time's Unix
// (the second), UnixMilli (second·1e3 + nanosecond/1e6) and UnixNano
// (second·1e9 + nanosecond, wrapping as int64).
func tplEpoch(cc callCtx, unitNanos int64) (tplVal, error) {
	return strVal(cc.c.let(cc.arg(0), func(t chplan.Expr) chplan.Expr {
		sec, nsec := timeSec(cl(t)), timeNsec(cl(t))
		switch unitNanos {
		case nanosPerSecond:
			return decimal(sec)
		case 1:
			return decimal(bin(chplan.OpAdd, bin(chplan.OpMul, sec, i64(nanosPerSecond)), nsec))
		}
		perSecond := nanosPerSecond / unitNanos
		return decimal(bin(chplan.OpAdd, bin(chplan.OpMul, sec, i64(perSecond)), fnCall(chplan.FnIntDiv, nsec, i64(unitNanos))))
	})), nil
}

// tplDate lowers sprig's `date layout t` for a constant layout: t
// formatted in the local zone. A time is formatted as it is, and an int
// or int64 as time.Unix(t, 0); for any other operand sprig formats
// time.Now(), which the reference reads per row as it renders it.
func tplDate(cc callCtx) (tplVal, error) {
	layout, err := cc.constStr(0, "layout")
	if err != nil {
		return tplVal{}, err
	}
	t := cc.args[1]
	switch t.typ {
	case tplTime:
		// dateInZone formats t.In(time.Local).
		t = tplVal{typ: tplTime, plainZone: true, expr: inLocal(t.use())}
	case tplInt, tplInt64:
		t = timeVal(t.use(), i64(0))
	default:
		return tplVal{}, cc.c.unsupported(cc.nodes[1], "date over a "+t.typ.String()+", which formats the reference's wall clock")
	}
	out, err := cc.c.goTimeLayout(layout, t.use())
	if err != nil {
		return tplVal{}, cc.c.unsupported(cc.nodes[0], err.Error())
	}
	return strVal(out), nil
}

// printTime renders a time value as time.Time.String does.
func (c *templateCompiler) printTime(n parse.Node, v tplVal) (chplan.Expr, error) {
	out, err := c.goTimeLayout(goTimeStringLayout, v.use())
	if err != nil {
		return nil, c.unsupported(n, err.Error())
	}
	return out, nil
}
