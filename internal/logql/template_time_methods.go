package logql

import (
	"errors"
	"fmt"
	"reflect"
	"text/template/parse"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
)

// Methods a template calls on the values the walk produces: those of
// time.Time (`{{ with __timestamp__ }}{{ .Year }}{{ end }}`), and the
// String of time.Month and time.Weekday.

// paramDuration is a time.Duration parameter. No value the walk computes
// is a time.Duration, so only an integer literal reaches one.
const paramDuration paramKind = paramAny + 1

// timeMethod is one lowered time.Time method: its parameters and its
// lowering over the receiver and the checked arguments.
type timeMethod struct {
	params []paramKind
	lower  func(c *templateCompiler, t chplan.Expr, args []tplVal, plain bool) (tplVal, error)
}

// timeType is time.Time's reflected type, whose method set decides which
// names are methods.
var timeType = reflect.TypeOf(time.Time{})

// isUnexportedTimeField reports whether name is one of time.Time's own
// (unexported) struct fields.
func isUnexportedTimeField(name string) bool {
	f, ok := timeType.FieldByName(name)
	return ok && !f.IsExported()
}

// goodFuncError is text/template's goodFunc verdict on a method of the
// reflected type: "" when it may be called.
func goodFuncError(name string, typ reflect.Type) string {
	switch numOut := typ.NumOut(); {
	case numOut == 1:
		return ""
	case numOut == 2 && typ.Out(1) == reflect.TypeOf((*error)(nil)).Elem():
		return ""
	case numOut == 2:
		return fmt.Sprintf("invalid function signature for %s: second return value should be error; is %s", name, typ.Out(1))
	default:
		return fmt.Sprintf("function %s has %d return values; should be 1 or 2", name, typ.NumOut())
	}
}

// civilField lowers a method returning one civil field of the time.
func civilField(typ tplType, get func(civilTime) chplan.Expr) timeMethod {
	return timeMethod{lower: func(c *templateCompiler, t chplan.Expr, _ []tplVal, _ bool) (tplVal, error) {
		return tplVal{typ: typ, expr: c.civil(t, func(ct civilTime) chplan.Expr { return fnCall(chplan.FnToInt64, cl(get(ct))) })}, nil
	}}
}

// instantCompare lowers a method comparing the receiver's instant with
// another time's.
func instantCompare(build func(a, b chplan.Expr) tplVal) timeMethod {
	return timeMethod{params: []paramKind{paramTime}, lower: func(_ *templateCompiler, t chplan.Expr, args []tplVal, _ bool) (tplVal, error) {
		instant := func(e chplan.Expr) chplan.Expr { return fnCall(chplan.FnTuple, timeSec(e), timeNsec(e)) }
		return build(instant(t), instant(args[0].use())), nil
	}}
}

// unixCount lowers Unix / UnixMilli / UnixMicro / UnixNano: the second
// scaled to the unit, plus the nanosecond's whole units.
func unixCount(unitNanos int64) timeMethod {
	return timeMethod{lower: func(_ *templateCompiler, t chplan.Expr, _ []tplVal, _ bool) (tplVal, error) {
		if unitNanos == nanosPerSecond {
			return int64Val(timeSec(t)), nil
		}
		return int64Val(bin(chplan.OpAdd, bin(chplan.OpMul, timeSec(t), i64(nanosPerSecond/unitNanos)),
			fnCall(chplan.FnIntDiv, timeNsec(t), i64(unitNanos)))), nil
	}}
}

// timeMethods are the time.Time methods the lowering reproduces.
var timeMethods map[string]timeMethod

func init() {
	timeMethods = map[string]timeMethod{
		"Year":       civilField(tplInt, getYear),
		"Month":      civilField(tplMonth, getMonth),
		"Day":        civilField(tplInt, getDay),
		"YearDay":    civilField(tplInt, getYday),
		"Weekday":    civilField(tplWeekday, getWeekday),
		"Hour":       civilField(tplInt, getHour),
		"Minute":     civilField(tplInt, getMinute),
		"Second":     civilField(tplInt, getSecond),
		"Nanosecond": civilField(tplInt, func(ct civilTime) chplan.Expr { return ct.nsec }),
		"Unix":       unixCount(nanosPerSecond),
		"UnixMilli":  unixCount(nanosPerMillisecond),
		"UnixMicro":  unixCount(nanosPerMicrosecond),
		"UnixNano":   unixCount(1),
		"String": {lower: func(c *templateCompiler, t chplan.Expr, _ []tplVal, _ bool) (tplVal, error) {
			out, err := c.goTimeLayout(goTimeStringLayout, t)
			return strVal(out), err
		}},
		"GoString": {lower: func(c *templateCompiler, t chplan.Expr, _ []tplVal, _ bool) (tplVal, error) {
			return strVal(c.goTimeGoString(t)), nil
		}},
		"Format": {params: []paramKind{paramString}, lower: func(c *templateCompiler, t chplan.Expr, args []tplVal, _ bool) (tplVal, error) {
			if args[0].k == nil {
				return tplVal{}, errPerRowLayout
			}
			out, err := c.goTimeLayout(args[0].k.s, t)
			return strVal(out), err
		}},
		"IsZero": {lower: func(_ *templateCompiler, t chplan.Expr, _ []tplVal, _ bool) (tplVal, error) {
			return boolVal(chplan.AllOf(bin(chplan.OpEq, timeSec(t), i64(zeroTimeUnix)), bin(chplan.OpEq, timeNsec(t), i64(0)))), nil
		}},
		"IsDST": {lower: func(_ *templateCompiler, _ chplan.Expr, _ []tplVal, _ bool) (tplVal, error) {
			// No location a template time carries observes daylight
			// saving time.
			return boolVal(&chplan.LitBool{V: false}), nil
		}},
		"UTC": {lower: func(_ *templateCompiler, t chplan.Expr, _ []tplVal, _ bool) (tplVal, error) {
			return zonedTime(timeSec(t), timeNsec(t), i64(0), lit("UTC"), i64(locUTC), true), nil
		}},
		"Local": {lower: func(_ *templateCompiler, t chplan.Expr, _ []tplVal, _ bool) (tplVal, error) {
			return tplVal{typ: tplTime, plainZone: true, expr: inLocal(t)}, nil
		}},
		"Before": instantCompare(func(a, b chplan.Expr) tplVal { return boolVal(bin(chplan.OpLt, a, b)) }),
		"After":  instantCompare(func(a, b chplan.Expr) tplVal { return boolVal(bin(chplan.OpGt, a, b)) }),
		"Equal":  instantCompare(func(a, b chplan.Expr) tplVal { return boolVal(bin(chplan.OpEq, a, b)) }),
		"Compare": instantCompare(func(a, b chplan.Expr) tplVal {
			return intVal(fnCall(chplan.FnMultiIf, bin(chplan.OpLt, a, b), i64(-1), bin(chplan.OpGt, cl(a), cl(b)), i64(1), i64(0)))
		}),
		"Add":     {params: []paramKind{paramDuration}, lower: lowerTimeAdd},
		"AddDate": {params: []paramKind{paramInt, paramInt, paramInt}, lower: lowerTimeAddDate},
	}
}

// errPerRowLayout refuses a Format layout computed per row: the layout is
// translated as the template is lowered.
var errPerRowLayout = fmt.Errorf("a layout computed per row")

// lowerTimeAdd is t.Add(d) for a duration the template fixes: the
// nanosecond carried into the second, the location kept.
func lowerTimeAdd(c *templateCompiler, t chplan.Expr, args []tplVal, plain bool) (tplVal, error) {
	d := args[0].k.i
	dsec, dnsec := d/nanosPerSecond, d%nanosPerSecond
	v := c.let(t, func(tv chplan.Expr) chplan.Expr {
		ns := bin(chplan.OpAdd, timeNsec(tv), i64(dnsec))
		carry := fnCall(chplan.FnMultiIf, bin(chplan.OpGe, cl(ns), i64(nanosPerSecond)), i64(1), bin(chplan.OpLt, cl(ns), i64(0)), i64(-1), i64(0))
		return c.let(carry, func(cr chplan.Expr) chplan.Expr {
			return zonedTime(
				bin(chplan.OpAdd, bin(chplan.OpAdd, timeSec(tv), i64(dsec)), cl(cr)),
				bin(chplan.OpSub, cl(ns), bin(chplan.OpMul, cl(cr), i64(nanosPerSecond))),
				timeOffset(tv), timeZone(tv), timeLoc(tv), plain,
			).expr
		})
	})
	return tplVal{typ: tplTime, plainZone: plain, expr: v}, nil
}

// lowerTimeAddDate is t.AddDate(years, months, days): time.Date of the
// shifted civil date and the same clock in t's location, which normalizes
// a month or day out of range.
func lowerTimeAddDate(c *templateCompiler, t chplan.Expr, args []tplVal, plain bool) (tplVal, error) {
	years, months, days := args[0], args[1], args[2]
	v := c.let(t, func(tv chplan.Expr) chplan.Expr {
		return c.civil(cl(tv), func(ct civilTime) chplan.Expr {
			sec := c.civilToUnix(
				bin(chplan.OpAdd, cl(ct.year), years.use()),
				bin(chplan.OpAdd, cl(ct.month), months.use()),
				bin(chplan.OpAdd, cl(ct.day), days.use()),
				cl(ct.hour), cl(ct.minute), cl(ct.second), timeOffset(tv),
			)
			return zonedTime(sec, timeNsec(tv), timeOffset(tv), timeZone(tv), timeLoc(tv), plain).expr
		})
	})
	return tplVal{typ: tplTime, plainZone: plain, expr: v}, nil
}

// monthsPerYear is the length of the month cycle time.Date normalizes a
// month by.
const monthsPerYear = 12

// civilToUnix is time.Date's Unix second for a civil date and clock in a
// zone of the given offset: a month outside 1..12 carries into the year,
// and a day outside the month counts on from its first day.
func (c *templateCompiler) civilToUnix(year, month, day, hour, minute, second, offset chplan.Expr) chplan.Expr {
	m0 := bin(chplan.OpSub, month, i64(1))
	return c.let(fnCall(chplan.FnTuple, bin(chplan.OpAdd, year, floorDiv(cl(m0), monthsPerYear)), bin(chplan.OpAdd, posMod(cl(m0), monthsPerYear), i64(1))), func(ym chplan.Expr) chplan.Expr {
		days := bin(chplan.OpAdd, c.daysFromCivil(tuple(ym, 1), tuple(ym, 2)), bin(chplan.OpSub, day, i64(1)))
		clock := bin(chplan.OpAdd, bin(chplan.OpAdd, bin(chplan.OpMul, hour, i64(secondsPerHour)), bin(chplan.OpMul, minute, i64(secondsPerMinute))), second)
		return bin(chplan.OpSub, bin(chplan.OpAdd, bin(chplan.OpMul, days, i64(secondsPerDay)), clock), offset)
	})
}

// daysFromCivil is Hinnant's days-from-civil: the day count since 1970 of
// the first day of month (1..12) of year.
func (c *templateCompiler) daysFromCivil(year, month chplan.Expr) chplan.Expr {
	return c.let(fnCall(chplan.FnTuple, year, month), func(ym chplan.Expr) chplan.Expr {
		marchBased := bin(chplan.OpLe, tuple(ym, 2), i64(2))
		y := bin(chplan.OpSub, tuple(ym, 1), fnCall(chplan.FnIf, marchBased, i64(1), i64(0)))
		return c.let(fnCall(chplan.FnTuple, y, floorDiv(cl(y), yearsPerEra)), func(ye chplan.Expr) chplan.Expr {
			yoe := bin(chplan.OpSub, tuple(ye, 1), bin(chplan.OpMul, tuple(ye, 2), i64(yearsPerEra)))
			mp := bin(chplan.OpAdd, tuple(ym, 2), fnCall(chplan.FnIf, bin(chplan.OpGt, tuple(ym, 2), i64(2)), i64(-3), i64(9)))
			doy := fnCall(chplan.FnIntDiv, bin(chplan.OpAdd, bin(chplan.OpMul, i64(marchBasedMonth), mp), i64(2)), i64(5))
			doe := bin(chplan.OpAdd, bin(chplan.OpSub, bin(chplan.OpAdd, bin(chplan.OpMul, cl(yoe), i64(daysPerYear)),
				fnCall(chplan.FnIntDiv, cl(yoe), i64(4))), fnCall(chplan.FnIntDiv, cl(yoe), i64(yearsPerCentury))), doy)
			return bin(chplan.OpSub, bin(chplan.OpAdd, bin(chplan.OpMul, tuple(ye, 2), i64(daysPerEra)), doe), i64(civilEpochShift))
		})
	})
}

// goTimeGoString is time.Time.GoString: `time.Date(…)` of the civil
// fields in the time's location and the location's Go spelling.
func (c *templateCompiler) goTimeGoString(t chplan.Expr) chplan.Expr {
	return c.let(t, func(tv chplan.Expr) chplan.Expr {
		return c.civil(cl(tv), func(ct civilTime) chplan.Expr {
			loc := fnCall(chplan.FnMultiIf,
				bin(chplan.OpEq, timeLoc(tv), i64(locUTC)), lit("time.UTC"),
				bin(chplan.OpEq, timeLoc(tv), i64(locLocal)), lit("time.Local"),
				concatParts([]chplan.Expr{lit("time.Location("), goTimeQuote(timeZone(tv)), lit(")")}))
			sep := func() chplan.Expr { return lit(", ") }
			return concatParts([]chplan.Expr{
				lit("time.Date("), decimal(cl(ct.year)), lit(", time."), renderName(getMonth, longMonthNames, 1)(ct), sep(),
				decimal(cl(ct.day)), sep(), decimal(cl(ct.hour)), sep(), decimal(cl(ct.minute)), sep(),
				decimal(cl(ct.second)), sep(), decimal(cl(ct.nsec)), sep(), loc, lit(")"),
			})
		})
	})
}

// stringerName is time.Month's or time.Weekday's String: its name.
func stringerName(v tplVal) chplan.Expr {
	names, base := longMonthNames, int64(1)
	if v.typ == tplWeekday {
		names, base = longDayNames, 0
	}
	lits := make([]chplan.Expr, len(names))
	for i, n := range names {
		lits[i] = lit(n)
	}
	return fnCall(chplan.FnArrayElement, fnCall(chplan.FnArray, lits...), bin(chplan.OpAdd, v.use(), i64(1-base)))
}

// callMethod evaluates the method name of recv, with the command's
// arguments args (args[0] being the method's own node) and the piped
// final value: text/template's arity check, goodFunc's check of the
// method's results, then each argument against the method's parameter.
// handled is false when recv has no such method.
func (c *templateCompiler) callMethod(n parse.Node, recv tplVal, name string, args []parse.Node, final *tplVal, dot tplDot) (tplVal, bool, error) {
	var rt reflect.Type
	switch recv.typ {
	case tplTime:
		rt = timeType
	case tplMonth:
		rt = reflect.TypeOf(time.January)
	case tplWeekday:
		rt = reflect.TypeOf(time.Sunday)
	default:
		return tplVal{}, false, nil
	}
	m, ok := rt.MethodByName(name)
	if !ok {
		return tplVal{}, false, nil
	}
	mt := m.Type
	numIn := 0
	if len(args) > 1 {
		numIn = len(args) - 1
	}
	if final != nil {
		numIn++
	}
	// The method's parameters, the receiver aside.
	if want := mt.NumIn() - 1; numIn != want {
		return c.fail(fmt.Sprintf("wrong number of args for %s: want %d got %d", name, want, numIn)), true, nil
	}
	if msg := goodFuncError(name, reflect.FuncOf(inTypes(mt)[1:], outTypes(mt), false)); msg != "" {
		return c.fail(msg), true, nil
	}
	if recv.typ != tplTime {
		// String, the one method of time.Month and time.Weekday.
		return strVal(stringerName(recv)), true, nil
	}
	tm, ok := timeMethods[name]
	if !ok {
		return tplVal{}, true, c.unsupported(n, "the time.Time method "+name)
	}
	var marks []tplMark
	vals := make([]tplVal, 0, numIn)
	if len(args) > 1 {
		for i, an := range args[1:] {
			v, err := c.evalArg(an, tm.params[i], dot)
			if err != nil {
				return tplVal{}, true, err
			}
			marks = append(marks, v.marks...)
			if v.dead {
				v.marks = marks
				return v, true, nil
			}
			vals = append(vals, v.bare())
		}
	}
	if final != nil {
		v := c.validateType(*final, tm.params[len(vals)])
		marks = append(marks, v.marks...)
		if v.dead {
			v.marks = marks
			return v, true, nil
		}
		vals = append(vals, v.bare())
	}
	out, err := tm.lower(c, recv.use(), vals, recv.plainZone)
	if errors.Is(err, errPerRowLayout) {
		return tplVal{}, true, c.unsupported(n, "a Format layout computed per row")
	}
	if err != nil {
		return tplVal{}, true, c.unsupported(n, err.Error())
	}
	out.marks = append(marks, out.marks...)
	return out, true, nil
}

func inTypes(t reflect.Type) []reflect.Type {
	out := make([]reflect.Type, t.NumIn())
	for i := range out {
		out[i] = t.In(i)
	}
	return out
}

func outTypes(t reflect.Type) []reflect.Type {
	out := make([]reflect.Type, t.NumOut())
	for i := range out {
		out[i] = t.Out(i)
	}
	return out
}
