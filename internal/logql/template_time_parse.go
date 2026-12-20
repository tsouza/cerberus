package logql

import (
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// sprig's toDate and the reference's toDateInZone: time.ParseInLocation
// with a layout the template fixes, over a text read per row. The layout
// is split into literal text and elements as time's own parse splits it
// ([splitGoTimeLayout]), and each element consumes the text as time.parse
// consumes it, carrying the rest of the text and whether the parse still
// holds from one element to the next. Both functions drop the parse's
// error: a text the layout rejects yields the zero time.

// Day-count tables of time.parse.
var (
	shortMonthNames = shortNames(longMonthNames)
	shortDayNames   = shortNames(longDayNames)
	// daysBefore[m] is the number of days in a non-leap year before month
	// m+1.
	daysBefore = []int64{0, 31, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334, 365}
)

// Bounds and constants of time.parse.
const (
	// fracParseBytes is how many bytes of a fractional second (separator
	// included) parseNanoseconds reads.
	fracParseBytes = 10
	// twoDigitYearPivot splits a two-digit year between 19xx and 20xx.
	twoDigitYearPivot = 69
	century1900       = 1900
	century2000       = 2000
	// zoneHourMax / zoneMinMax are the largest offset hour and minute (or
	// second) parse accepts.
	zoneHourMax = 24
	zoneMinMax  = 60
	// gmtOffsetMax is the largest hour GMT±n may name.
	gmtOffsetMax = 23
	// maxZoneUpper is the run of upper-case letters past which a text is
	// no zone name.
	maxZoneUpper = 6
	// leapDayOfYear is February 29's day of the year.
	leapDayOfYear = 31 + 29
	daysPerLeap   = 366
	monthsInYear  = 12
	// ydayMonthWidth is the month estimate parse divides a day of the
	// year by.
	ydayMonthWidth = 31
)

// parseState is the walk's state after an element: whether the parse
// still holds, the text left, and the fields set so far.
type parseState struct {
	ok, rest chplan.Expr
	fields   map[string]chplan.Expr
}

func (st parseState) with(ok, rest chplan.Expr) parseState {
	f := make(map[string]chplan.Expr, len(st.fields))
	for k, v := range st.fields {
		f[k] = v
	}
	return parseState{ok: ok, rest: rest, fields: f}
}

func (st parseState) field(name string, def chplan.Expr) chplan.Expr {
	if v, ok := st.fields[name]; ok {
		return cl(v)
	}
	return def
}

// charAt is the byte of s at 1-based position i, "" past its end.
func charAt(s chplan.Expr, i int64) chplan.Expr {
	return fnCall(chplan.FnSubstring, cl(s), i64(i), i64(1))
}

// isDigitAt reports whether s has an ASCII digit at 1-based position i.
func digitAt(s chplan.Expr, i int64) chplan.Expr {
	ch := charAt(s, i)
	return chplan.AllOf(bin(chplan.OpGe, ch, lit("0")), bin(chplan.OpLe, cl(ch), lit("9")))
}

func from(s, i chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnSubstring, cl(s), fnCall(chplan.FnGreatest, i, i64(1)))
}

// step binds an element's outcome — a tuple of whether it parsed, the
// text left and its values — and continues the walk with it.
func (c *templateCompiler) step(st parseState, ok, rest chplan.Expr, values map[string]chplan.Expr, next func(parseState) chplan.Expr) chplan.Expr {
	names := make([]string, 0, len(values))
	for k := range values {
		names = append(names, k)
	}
	sortStrings(names)
	elems := []chplan.Expr{chplan.AllOf(cl(st.ok), ok), rest}
	for _, k := range names {
		elems = append(elems, values[k])
	}
	return c.let(fnCall(chplan.FnTuple, elems...), func(t chplan.Expr) chplan.Expr {
		ns := st.with(tuple(t, 1), tuple(t, 2))
		for i, k := range names {
			ns.fields[k] = tuple(t, int64(3+i))
		}
		return next(ns)
	})
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// getnum is time's getnum: one or two digits (two when fixed).
func getnum(r chplan.Expr, fixed bool) (ok, val, rest chplan.Expr) {
	d2 := digitAt(r, 2)
	ok = digitAt(r, 1)
	if fixed {
		ok = chplan.AllOf(ok, cl(d2))
	}
	n := fnCall(chplan.FnIf, d2, i64(2), i64(1))
	val = fnCall(chplan.FnToInt64OrZero, fnCall(chplan.FnSubstring, cl(r), i64(1), cl(n)))
	return ok, val, from(r, bin(chplan.OpAdd, n, i64(1)))
}

// getnum3 is time's getnum3: one to three digits (three when fixed).
func getnum3(r chplan.Expr, fixed bool) (ok, val, rest chplan.Expr) {
	n := fnCall(chplan.FnMultiIf,
		notExpr(digitAt(r, 1)), i64(0),
		notExpr(digitAt(r, 2)), i64(1),
		notExpr(digitAt(r, 3)), i64(2),
		i64(3))
	ok = bin(chplan.OpGt, cl(n), i64(0))
	if fixed {
		ok = bin(chplan.OpEq, cl(n), i64(3))
	}
	val = fnCall(chplan.FnToInt64OrZero, fnCall(chplan.FnSubstring, cl(r), i64(1), cl(n)))
	return ok, val, from(r, bin(chplan.OpAdd, n, i64(1)))
}

// lookup is time's lookup: the first name of tab the text starts with,
// ignoring ASCII case; idx counts from 1, 0 for none.
func lookup(tab []string, r chplan.Expr) (idx, rest chplan.Expr) {
	args := make([]chplan.Expr, 0, 2*len(tab)+1)
	lens := make([]chplan.Expr, 0, 2*len(tab)+1)
	for i, name := range tab {
		cond := bin(chplan.OpEq, fnCall(chplan.FnLower, fnCall(chplan.FnSubstring, cl(r), i64(1), i64(int64(len(name))))), lit(strings.ToLower(name)))
		args = append(args, cond, i64(int64(i+1)))
		lens = append(lens, cl(cond), i64(int64(len(name))))
	}
	args = append(args, i64(0))
	lens = append(lens, i64(0))
	return fnCall(chplan.FnMultiIf, args...), from(r, bin(chplan.OpAdd, fnCall(chplan.FnMultiIf, lens...), i64(1)))
}

// atoiPattern is the text time's atoi accepts: a sign and digits, either
// optional.
const atoiPattern = `^[+-]?[0-9]*$`

// atoi is time's atoi of a text atoiPattern accepts.
func atoi(s chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnToInt64OrZero, fnCall(chplan.FnReplaceOne, s, lit("+"), lit("")))
}

// pow10 is 10^n for 0 <= n <= 9, as an Int64.
func pow10(n chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnToInt64, fnCall(chplan.FnPow, &chplan.LitFloat{V: 10}, n))
}

// parseNanoseconds is time's parseNanoseconds of the first nbytes of r
// (a separator then digits): the digits after the separator, up to nine,
// as nanoseconds.
func parseNanoseconds(r, nbytes chplan.Expr) (ok, ns chplan.Expr) {
	n := fnCall(chplan.FnLeast, nbytes, i64(fracParseBytes))
	digits := fnCall(chplan.FnSubstring, cl(r), i64(2), bin(chplan.OpSub, cl(n), i64(1)))
	sep := charAt(r, 1)
	ok = chplan.AllOf(
		bin(chplan.OpOr, bin(chplan.OpEq, sep, lit(".")), bin(chplan.OpEq, cl(sep), lit(","))),
		fnCall(chplan.FnRegexMatch, cl(digits), lit(atoiPattern)),
		bin(chplan.OpGe, atoi(cl(digits)), i64(0)),
	)
	return ok, bin(chplan.OpMul, atoi(digits), pow10(bin(chplan.OpSub, i64(fracParseBytes), n)))
}

// leadingDigits is the run of ASCII digits s starts with.
func leadingDigits(s chplan.Expr) chplan.Expr {
	return fnCall(chplan.FnRegexExtractFirst, s, lit(`^[0-9]*`))
}

// signedOffsetLen is time's parseSignedOffset: the length of a sign and
// an hour of at most 23 at the start of v, 0 when there is none.
func signedOffsetLen(v chplan.Expr) chplan.Expr {
	sign := charAt(v, 1)
	digits := leadingDigits(from(v, i64(2)))
	sig := fnCall(chplan.FnRegexReplaceFirst, cl(digits), lit("^0+"), lit(""))
	valid := chplan.AllOf(
		bin(chplan.OpOr, bin(chplan.OpEq, sign, lit("+")), bin(chplan.OpEq, cl(sign), lit("-"))),
		bin(chplan.OpGt, fnCall(chplan.FnLength, cl(digits)), i64(0)),
		bin(chplan.OpLe, fnCall(chplan.FnLength, cl(sig)), i64(2)),
		bin(chplan.OpLe, fnCall(chplan.FnToInt64OrZero, sig), i64(gmtOffsetMax)),
	)
	return fnCall(chplan.FnIf, valid, bin(chplan.OpAdd, byteLen(digits), i64(1)), i64(0))
}

// zoneNameLen is time's parseTimeZone: the length of the zone name r
// starts with, 0 when there is none.
func zoneNameLen(r chplan.Expr) chplan.Expr {
	upper := byteLen(fnCall(chplan.FnRegexExtractFirst, cl(r), lit(`^[A-Z]{0,6}`)))
	prefix := func(p string) chplan.Expr { return fnCall(chplan.FnStartsWith, cl(r), lit(p)) }
	return fnCall(chplan.FnMultiIf,
		bin(chplan.OpLt, byteLen(cl(r)), i64(3)), i64(0),
		bin(chplan.OpOr, prefix("ChST"), prefix("MeST")), i64(4),
		prefix("GMT"), bin(chplan.OpAdd, i64(3), fnCall(chplan.FnIf, bin(chplan.OpEq, byteLen(from(r, i64(4))), i64(0)), i64(0), signedOffsetLen(from(r, i64(4))))),
		bin(chplan.OpOr, prefix("+"), prefix("-")), signedOffsetLen(r),
		bin(chplan.OpEq, cl(upper), i64(3)), i64(3),
		chplan.AllOf(bin(chplan.OpEq, cl(upper), i64(4)), bin(chplan.OpOr, bin(chplan.OpEq, charAt(r, 4), lit("T")), prefix("WITA"))), i64(4),
		chplan.AllOf(bin(chplan.OpEq, cl(upper), i64(5)), bin(chplan.OpEq, charAt(r, 5), lit("T"))), i64(5),
		i64(0))
}

// skipPrefix is time's skip: the literal text must open the value, a run
// of spaces in it matching any run of spaces (or none, at the end).
func (c *templateCompiler) skipPrefix(st parseState, prefix string, next func(parseState) chplan.Expr) chplan.Expr {
	if prefix == "" {
		return next(st)
	}
	if prefix[0] == ' ' {
		ok := bin(chplan.OpOr, bin(chplan.OpEq, cl(st.rest), lit("")), fnCall(chplan.FnStartsWith, cl(st.rest), lit(" ")))
		rest := fnCall(chplan.FnTrimLeft, cl(st.rest), lit(" "))
		return c.step(st, ok, rest, nil, func(ns parseState) chplan.Expr {
			return c.skipPrefix(ns, strings.TrimLeft(prefix, " "), next)
		})
	}
	n := strings.IndexByte(prefix, ' ')
	if n < 0 {
		n = len(prefix)
	}
	run := prefix[:n]
	ok := fnCall(chplan.FnStartsWith, cl(st.rest), lit(run))
	rest := from(st.rest, i64(int64(len(run)+1)))
	return c.step(st, ok, rest, nil, func(ns parseState) chplan.Expr { return c.skipPrefix(ns, prefix[n:], next) })
}

// parseElement consumes one layout element. nextIsFrac says the next
// element of the layout is a fractional second, which a seconds element
// leaves its fraction to.
func (c *templateCompiler) parseElement(st parseState, el goStd, nextIsFrac bool, next func(parseState) chplan.Expr) chplan.Expr {
	r := st.rest
	set := func(ok, rest chplan.Expr, vals map[string]chplan.Expr) chplan.Expr {
		return c.step(st, ok, rest, vals, next)
	}
	num := func(name string, fixed bool, max int64, inclusive bool, input chplan.Expr) chplan.Expr {
		ok, v, rest := getnum(input, fixed)
		bound := bin(chplan.OpLt, cl(v), i64(max))
		if inclusive {
			bound = bin(chplan.OpLe, cl(v), i64(max))
		}
		if name == "month" {
			bound = chplan.AllOf(bound, bin(chplan.OpGt, cl(v), i64(0)))
		}
		return set(chplan.AllOf(ok, bound), rest, map[string]chplan.Expr{name: v})
	}
	stripSpace := func(s chplan.Expr) chplan.Expr {
		return fnCall(chplan.FnIf, fnCall(chplan.FnStartsWith, cl(s), lit(" ")), from(s, i64(2)), cl(s))
	}
	switch {
	case el.zone != nil:
		return c.parseZone(st, *el.zone, next)
	case el.digits > 0:
		if el.trim {
			// .999: an absent fraction leaves the text as it is.
			present := chplan.AllOf(bin(chplan.OpGe, byteLen(cl(r)), i64(2)),
				bin(chplan.OpOr, bin(chplan.OpEq, charAt(r, 1), lit(".")), bin(chplan.OpEq, charAt(r, 1), lit(","))),
				digitAt(r, 2))
			n := bin(chplan.OpAdd, byteLen(leadingDigits(from(r, i64(2)))), i64(1))
			ok, ns := parseNanoseconds(r, cl(n))
			return set(fnCall(chplan.FnIf, cl(present), ok, &chplan.LitBool{V: true}),
				fnCall(chplan.FnIf, cl(present), from(r, bin(chplan.OpAdd, n, i64(1))), cl(r)),
				map[string]chplan.Expr{"nsec": fnCall(chplan.FnIf, present, ns, st.field("nsec", i64(0)))})
		}
		ndigit := int64(1 + el.digits)
		ok, ns := parseNanoseconds(r, i64(ndigit))
		return set(chplan.AllOf(bin(chplan.OpGe, byteLen(cl(r)), i64(ndigit)), ok), from(r, i64(ndigit+1)),
			map[string]chplan.Expr{"nsec": ns})
	}
	switch el.std {
	case "06":
		p := fnCall(chplan.FnSubstring, cl(r), i64(1), i64(2))
		y := atoi(cl(p))
		return set(chplan.AllOf(bin(chplan.OpGe, byteLen(cl(r)), i64(2)), fnCall(chplan.FnRegexMatch, p, lit(atoiPattern))), from(r, i64(3)),
			map[string]chplan.Expr{"year": fnCall(chplan.FnIf, bin(chplan.OpGe, y, i64(twoDigitYearPivot)),
				bin(chplan.OpAdd, cl(y), i64(century1900)), bin(chplan.OpAdd, cl(y), i64(century2000)))})
	case "2006":
		p := fnCall(chplan.FnSubstring, cl(r), i64(1), i64(4))
		return set(fnCall(chplan.FnRegexMatch, cl(p), lit(`^[0-9]{4}$`)), from(r, i64(5)),
			map[string]chplan.Expr{"year": fnCall(chplan.FnToInt64OrZero, p)})
	case "Jan", "January", "Mon", "Monday":
		tab := map[string][]string{"Jan": shortMonthNames, "January": longMonthNames, "Mon": shortDayNames, "Monday": longDayNames}[el.std]
		idx, rest := lookup(tab, r)
		vals := map[string]chplan.Expr{}
		if el.std == "Jan" || el.std == "January" {
			vals["month"] = cl(idx)
		}
		return set(bin(chplan.OpGt, idx, i64(0)), rest, vals)
	case "1", "01":
		return num("month", el.std == "01", monthsInYear, true, r)
	case "2", "02":
		return set2(c, st, r, "day", el.std == "02", next)
	case "_2":
		return set2(c, st, stripSpace(r), "day", false, next)
	case "002", "__2":
		input := r
		if el.std == "__2" {
			input = stripSpace(stripSpace(r))
		}
		ok, v, rest := getnum3(input, el.std == "002")
		return set(ok, rest, map[string]chplan.Expr{"yday": v})
	case "15":
		return num("hour", false, hoursPerHalfDay*2, false, r)
	case "3", "03":
		return num("hour", el.std == "03", hoursPerHalfDay, true, r)
	case "4", "04":
		return num("minute", el.std == "04", secondsPerMinute, false, r)
	case "5", "05":
		ok, v, rest := getnum(r, el.std == "05")
		ok = chplan.AllOf(ok, bin(chplan.OpLt, cl(v), i64(secondsPerMinute)))
		if nextIsFrac {
			return set(ok, rest, map[string]chplan.Expr{"second": v})
		}
		// A fraction the layout does not name is read after the seconds.
		return c.step(st, ok, rest, map[string]chplan.Expr{"second": v}, func(ns parseState) chplan.Expr {
			r2 := ns.rest
			present := chplan.AllOf(bin(chplan.OpGe, byteLen(cl(r2)), i64(2)),
				bin(chplan.OpOr, bin(chplan.OpEq, charAt(r2, 1), lit(".")), bin(chplan.OpEq, charAt(r2, 1), lit(","))),
				digitAt(r2, 2))
			n := bin(chplan.OpAdd, byteLen(leadingDigits(from(r2, i64(2)))), i64(1))
			fok, fns := parseNanoseconds(r2, cl(n))
			return c.step(ns, fnCall(chplan.FnIf, cl(present), fok, &chplan.LitBool{V: true}),
				fnCall(chplan.FnIf, cl(present), from(r2, bin(chplan.OpAdd, n, i64(1))), cl(r2)),
				map[string]chplan.Expr{"nsec": fnCall(chplan.FnIf, present, fns, ns.field("nsec", i64(0)))}, next)
		})
	case "PM", "pm":
		p := fnCall(chplan.FnSubstring, cl(r), i64(1), i64(2))
		am, pm := "AM", "PM"
		if el.std == "pm" {
			am, pm = "am", "pm"
		}
		return set(bin(chplan.OpOr, bin(chplan.OpEq, cl(p), lit(am)), bin(chplan.OpEq, cl(p), lit(pm))), from(r, i64(3)),
			map[string]chplan.Expr{"pm": bin(chplan.OpEq, cl(p), lit(pm)), "am": bin(chplan.OpEq, p, lit(am))})
	case "MST":
		utc := fnCall(chplan.FnStartsWith, cl(r), lit("UTC"))
		n := zoneNameLen(r)
		return set(bin(chplan.OpOr, cl(utc), bin(chplan.OpGt, cl(n), i64(0))),
			fnCall(chplan.FnIf, cl(utc), from(r, i64(4)), from(r, bin(chplan.OpAdd, cl(n), i64(1)))),
			map[string]chplan.Expr{
				"zutc": bin(chplan.OpOr, st.field("zutc", &chplan.LitBool{V: false}), cl(utc)),
				"zname": fnCall(chplan.FnIf, utc, st.field("zname", lit("")),
					fnCall(chplan.FnSubstring, cl(r), i64(1), n)),
			})
	}
	// goTimeElement recognises no element this switch does not handle.
	panic("logql: unhandled time layout element " + el.std)
}

// set2 parses a day of the month.
func set2(c *templateCompiler, st parseState, input chplan.Expr, name string, fixed bool, next func(parseState) chplan.Expr) chplan.Expr {
	ok, v, rest := getnum(input, fixed)
	return c.step(st, ok, rest, map[string]chplan.Expr{name: v}, next)
}

// parseZone consumes a numeric zone element: `Z` for an ISO form reads as
// UTC; otherwise a sign and two-digit hours, minutes and seconds as the
// element spells them, none past 24 / 60 / 60.
func (c *templateCompiler) parseZone(st parseState, z goZoneElem, next func(parseState) chplan.Expr) chplan.Expr {
	r := st.rest
	var need int64
	var hh, mm, ss chplan.Expr
	var shape chplan.Expr = &chplan.LitBool{V: true}
	sub := func(i, n int64) chplan.Expr { return fnCall(chplan.FnSubstring, cl(r), i64(i), i64(n)) }
	switch {
	case z.colon && z.sec:
		need = 9
		hh, mm, ss = sub(2, 2), sub(5, 2), sub(8, 2)
		shape = chplan.AllOf(bin(chplan.OpEq, charAt(r, 4), lit(":")), bin(chplan.OpEq, charAt(r, 7), lit(":")))
	case z.colon:
		need = 6
		hh, mm, ss = sub(2, 2), sub(5, 2), lit("00")
		shape = bin(chplan.OpEq, charAt(r, 4), lit(":"))
	case z.short:
		need = 3
		hh, mm, ss = sub(2, 2), lit("00"), lit("00")
	case z.sec:
		need = 7
		hh, mm, ss = sub(2, 2), sub(4, 2), sub(6, 2)
	default:
		need = 5
		hh, mm, ss = sub(2, 2), sub(4, 2), lit("00")
	}
	two := func(s chplan.Expr) chplan.Expr { return chplan.AllOf(digitAt(s, 1), digitAt(s, 2)) }
	num := func(s chplan.Expr) chplan.Expr { return fnCall(chplan.FnToInt64OrZero, s) }
	sign := charAt(r, 1)
	offset := bin(chplan.OpAdd, bin(chplan.OpMul, bin(chplan.OpAdd, bin(chplan.OpMul, num(cl(hh)), i64(secondsPerMinute)), num(cl(mm))), i64(secondsPerMinute)), num(cl(ss)))
	ok := chplan.AllOf(bin(chplan.OpGe, byteLen(cl(r)), i64(need)), shape,
		two(hh), two(mm), two(ss),
		bin(chplan.OpLe, num(cl(hh)), i64(zoneHourMax)), bin(chplan.OpLe, num(cl(mm)), i64(zoneMinMax)), bin(chplan.OpLe, num(cl(ss)), i64(zoneMinMax)),
		bin(chplan.OpOr, bin(chplan.OpEq, sign, lit("+")), bin(chplan.OpEq, cl(sign), lit("-"))))
	signed := fnCall(chplan.FnIf, bin(chplan.OpEq, cl(sign), lit("-")), bin(chplan.OpSub, i64(0), cl(offset)), offset)
	rest := from(r, i64(need+1))
	if !z.iso {
		return c.step(st, ok, rest, map[string]chplan.Expr{"zoff": signed}, next)
	}
	isZ := fnCall(chplan.FnStartsWith, cl(r), lit("Z"))
	return c.step(st,
		bin(chplan.OpOr, cl(isZ), ok),
		fnCall(chplan.FnIf, cl(isZ), from(r, i64(2)), rest),
		map[string]chplan.Expr{
			"zutc": bin(chplan.OpOr, st.field("zutc", &chplan.LitBool{V: false}), cl(isZ)),
			"zoff": fnCall(chplan.FnIf, isZ, st.field("zoff", i64(-1)), signed),
		}, next)
}

// goParseInLocation is time.ParseInLocation(layout, value, loc) with the
// error dropped, for a local location of UTC rules — time.UTC (loc
// locUTC) or the reference's time.Local (locLocal). plain reports that
// the result's location is always one of those two: the layout names no
// zone.
func (c *templateCompiler) goParseInLocation(layout string, value chplan.Expr, local int64) (chplan.Expr, bool, error) {
	chunks, err := splitGoTimeLayout(layout)
	if err != nil {
		return nil, false, err
	}
	plain := true
	has := map[string]bool{}
	for _, ch := range chunks {
		if ch.std == nil {
			continue
		}
		if ch.std.zone != nil || ch.std.std == "MST" {
			plain = false
		}
		has[ch.std.std] = true
	}
	start := parseState{ok: &chplan.LitBool{V: true}, rest: value, fields: map[string]chplan.Expr{}}
	var walk func(i int, st parseState) chplan.Expr
	walk = func(i int, st parseState) chplan.Expr {
		if i == len(chunks) {
			return c.parsedTime(st, has, local)
		}
		ch := chunks[i]
		if ch.std == nil {
			return c.skipPrefix(st, ch.literal, func(ns parseState) chplan.Expr { return walk(i+1, ns) })
		}
		nextIsFrac := false
		for _, later := range chunks[i+1:] {
			if later.std != nil {
				nextIsFrac = later.std.digits > 0
				break
			}
		}
		return c.parseElement(st, *ch.std, nextIsFrac, func(ns parseState) chplan.Expr { return walk(i+1, ns) })
	}
	return walk(0, start), plain, nil
}

// parsedTime assembles the parsed fields as time.parse does after the
// walk: no text may be left; PM and AM adjust the hour; a day of the year
// sets (or must agree with) the month and day; the day must exist in its
// month; then the location — UTC for a `Z` or "UTC", the local zone for a
// zero offset or none, else a fixed zone of the parsed offset (or of a
// zone name's, which carries no offset but GMT±n's).
func (c *templateCompiler) parsedTime(st parseState, has map[string]bool, local int64) chplan.Expr {
	f := func(name string, def int64) chplan.Expr { return st.field(name, i64(def)) }
	year := f("year", 0)
	hour := f("hour", 0)
	if has["PM"] || has["pm"] {
		hour = fnCall(chplan.FnMultiIf,
			chplan.AllOf(st.field("pm", &chplan.LitBool{V: false}), bin(chplan.OpLt, cl(hour), i64(hoursPerHalfDay))), bin(chplan.OpAdd, cl(hour), i64(hoursPerHalfDay)),
			chplan.AllOf(st.field("am", &chplan.LitBool{V: false}), bin(chplan.OpEq, cl(hour), i64(hoursPerHalfDay))), i64(0),
			cl(hour))
	}
	monthSet := has["1"] || has["01"] || has["Jan"] || has["January"]
	daySet := has["2"] || has["02"] || has["_2"]
	ydaySet := has["002"] || has["__2"]
	leap := func(y chplan.Expr) chplan.Expr {
		return chplan.AllOf(bin(chplan.OpEq, fnCall(chplan.FnModulo, cl(y), i64(4)), i64(0)),
			bin(chplan.OpOr, bin(chplan.OpNe, fnCall(chplan.FnModulo, cl(y), i64(yearsPerCentury)), i64(0)),
				bin(chplan.OpEq, fnCall(chplan.FnModulo, cl(y), i64(yearsPerEra)), i64(0))))
	}
	before := func(m chplan.Expr) chplan.Expr {
		lits := make([]chplan.Expr, len(daysBefore))
		for i, d := range daysBefore {
			lits[i] = i64(d)
		}
		return fnCall(chplan.FnArrayElement, fnCall(chplan.FnArray, lits...), bin(chplan.OpAdd, m, i64(1)))
	}
	// No text may be left after the layout.
	ok := chplan.AllOf(cl(st.ok), bin(chplan.OpEq, cl(st.rest), lit("")))
	month, day := f("month", 1), f("day", 1)
	return c.let(fnCall(chplan.FnTuple, year, hour), func(yh chplan.Expr) chplan.Expr {
		y := func() chplan.Expr { return tuple(yh, 1) }
		var assemble func(month, day, ok chplan.Expr) chplan.Expr
		assemble = func(month, day, ok chplan.Expr) chplan.Expr {
			return c.let(fnCall(chplan.FnTuple, month, day), func(md chplan.Expr) chplan.Expr {
				m, d := func() chplan.Expr { return tuple(md, 1) }, func() chplan.Expr { return tuple(md, 2) }
				daysIn := fnCall(chplan.FnIf, chplan.AllOf(bin(chplan.OpEq, m(), i64(2)), leap(y())), i64(leapDayOfYear-ydayMonthWidth),
					bin(chplan.OpSub, before(m()), before(bin(chplan.OpSub, m(), i64(1)))))
				valid := chplan.AllOf(ok, bin(chplan.OpGe, d(), i64(1)), bin(chplan.OpLe, d(), daysIn))
				unix := c.civilToUnix(y(), m(), d(), tuple(yh, 2), f("minute", 0), f("second", 0), i64(0))
				return c.let(fnCall(chplan.FnTuple, valid, unix), func(vu chplan.Expr) chplan.Expr {
					return c.zoneResolve(st, tuple(vu, 1), tuple(vu, 2), f("nsec", 0), local)
				})
			})
		}
		if !ydaySet {
			return assemble(month, day, ok)
		}
		// Day of the year: February 29 in a leap year, else the year-day
		// with the leap day taken out, mapped to a month and day.
		yd := f("yday", -1)
		return c.let(fnCall(chplan.FnTuple, yd, leap(y())), func(yl chplan.Expr) chplan.Expr {
			isLeapDay := chplan.AllOf(tuple(yl, 2), bin(chplan.OpEq, tuple(yl, 1), i64(leapDayOfYear)))
			adj := fnCall(chplan.FnIf, chplan.AllOf(tuple(yl, 2), bin(chplan.OpGt, tuple(yl, 1), i64(leapDayOfYear))),
				bin(chplan.OpSub, tuple(yl, 1), i64(1)), tuple(yl, 1))
			return c.let(fnCall(chplan.FnTuple, adj, isLeapDay), func(ai chplan.Expr) chplan.Expr {
				a := func() chplan.Expr { return tuple(ai, 1) }
				est := bin(chplan.OpAdd, fnCall(chplan.FnIntDiv, bin(chplan.OpSub, a(), i64(1)), i64(ydayMonthWidth)), i64(1))
				return c.let(est, func(e chplan.Expr) chplan.Expr {
					m := fnCall(chplan.FnIf, tuple(ai, 2), i64(2),
						fnCall(chplan.FnIf, bin(chplan.OpLt, before(cl(e)), a()), bin(chplan.OpAdd, cl(e), i64(1)), cl(e)))
					return c.let(m, func(mm chplan.Expr) chplan.Expr {
						d := fnCall(chplan.FnIf, tuple(ai, 2), i64(leapDayOfYear-ydayMonthWidth), bin(chplan.OpSub, a(), before(bin(chplan.OpSub, cl(mm), i64(1)))))
						yok := chplan.AllOf(cl(ok), bin(chplan.OpGe, a(), i64(1)), bin(chplan.OpLe, a(), i64(daysPerYear)))
						if monthSet {
							yok = chplan.AllOf(yok, bin(chplan.OpEq, cl(month), cl(mm)))
						}
						return c.let(d, func(dd chplan.Expr) chplan.Expr {
							if daySet {
								yok = chplan.AllOf(yok, bin(chplan.OpEq, cl(day), cl(dd)))
							}
							return assemble(cl(mm), cl(dd), yok)
						})
					})
				})
			})
		})
	})
}

// zoneResolve is the location step of time.parse over the Unix second
// of the parsed clock read as UTC.
func (c *templateCompiler) zoneResolve(st parseState, valid, unix, nsec chplan.Expr, local int64) chplan.Expr {
	zutc := st.field("zutc", &chplan.LitBool{V: false})
	zoff := st.field("zoff", i64(-1))
	zname := st.field("zname", lit(""))
	return c.let(fnCall(chplan.FnTuple, zoff, zname), func(zz chplan.Expr) chplan.Expr {
		off, name := func() chplan.Expr { return tuple(zz, 1) }, func() chplan.Expr { return tuple(zz, 2) }
		mk := func(sec, offset, zone chplan.Expr, loc int64) chplan.Expr {
			return zonedTime(sec, cl(nsec), offset, zone, i64(loc), false).expr
		}
		zero := zonedTime(i64(zeroTimeUnix), i64(0), i64(0), lit("UTC"), i64(locUTC), false).expr
		localTime := mk(cl(unix), i64(0), lit(localZoneName), local)
		gmt := fnCall(chplan.FnIf, chplan.AllOf(bin(chplan.OpGt, byteLen(name()), i64(3)), fnCall(chplan.FnStartsWith, name(), lit("GMT"))),
			bin(chplan.OpMul, atoi(from(name(), i64(4))), i64(secondsPerHour)), i64(0))
		return fnCall(chplan.FnMultiIf,
			notExpr(valid), zero,
			zutc, mk(cl(unix), i64(0), lit("UTC"), locUTC),
			bin(chplan.OpNe, off(), i64(-1)), fnCall(chplan.FnIf,
				chplan.AllOf(bin(chplan.OpEq, off(), i64(0)), bin(chplan.OpOr, bin(chplan.OpEq, name(), lit("")), bin(chplan.OpEq, name(), lit("UTC")))),
				mk(bin(chplan.OpSub, cl(unix), off()), i64(0), lit(localZoneName), local),
				mk(bin(chplan.OpSub, cl(unix), off()), off(), name(), locFixed)),
			bin(chplan.OpNe, name(), lit("")), mk(cl(unix), gmt, name(), locFixed),
			localTime)
	})
}

// tplToDate lowers sprig's `toDate layout text`: ParseInLocation in the
// local zone.
func tplToDate(cc callCtx) (tplVal, error) {
	return parseTimeCall(cc, 0, 1, locLocal)
}

// tplToDateInZone lowers the reference's `toDateInZone layout zone text`:
// ParseInLocation in the zone time.LoadLocation names, UTC when it names
// none. The zone must be fixed by the template; one of UTC's names, Local,
// or a name no zone has are lowered — a real zone's rules come from the
// reference host's zone database.
func tplToDateInZone(cc callCtx) (tplVal, error) {
	zone, err := cc.constStr(1, "zone")
	if err != nil {
		return tplVal{}, err
	}
	local := int64(locUTC)
	switch zone {
	case "", "UTC":
	case "Local":
		local = locLocal
	default:
		if loc, err := time.LoadLocation(zone); err == nil && loc != time.UTC {
			return tplVal{}, cc.c.unsupported(cc.nodes[1], "the time zone "+zone+", whose rules come from the reference host's zone database")
		}
	}
	return parseTimeCall(cc, 0, 2, local)
}

func parseTimeCall(cc callCtx, layoutIdx, valueIdx int, local int64) (tplVal, error) {
	layout, err := cc.constStr(layoutIdx, "layout")
	if err != nil {
		return tplVal{}, err
	}
	out, plain, err := cc.c.goParseInLocation(layout, cc.arg(valueIdx), local)
	if err != nil {
		return tplVal{}, cc.c.unsupported(cc.nodes[layoutIdx], err.Error())
	}
	return tplVal{typ: tplTime, expr: out, plainZone: plain}, nil
}
