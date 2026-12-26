//go:build agpl_oracle

// Package lsyntax's A/B oracle test. It parses a LogQL corpus with BOTH
// the in-house clean-room parser and the upstream AGPL grafana/loki
// reference parser, then asserts the two produce structurally identical
// ASTs (and agree on accept/reject).
//
// This file is the ONLY place that imports the AGPL parser, and it is
// gated behind the `agpl_oracle` build tag so neither the production
// build nor the default test run pulls it in. Run it explicitly with:
//
//	CGO_ENABLED=1 go test -tags agpl_oracle ./internal/logql/lsyntax/
//
// The structural comparison normalizes each AST to a canonical string by
// reflecting over the exported field names (which the two ASTs share by
// design) plus a handful of accessor-backed nodes whose payload lives in
// unexported fields. The label-filter / extraction / format leaf values
// are now in-house lsyntax types (no longer shared with upstream's
// `pkg/logql/log`); they have byte-identical String()/field shapes, so
// they normalise to the same text. The one cosmetic difference —
// upstream's NewStringLabelFilter returns a LineFilterLabelFilter that
// renders regex matchers with backticks, while the in-house parser keeps
// a StringLabelFilter (matcher promotion, double quotes) — is normalised
// by rendering the string/line-filter leaves via their embedded matcher.
package lsyntax

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	lokisyntax "github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/prometheus/prometheus/model/labels"
)

// corpus covers every LogQL construct the in-house parser implements.
var corpus = []string{
	// bare selectors + matcher operators
	`{app="api"}`,
	`{app="api", env=~"prod|stg", region!="us", tier!~"gold"}`,
	`{app="api"} | json`,
	// line filters
	`{app="api"} |= "error"`,
	`{app="api"} != "debug" |~ "5.." !~ "health"`,
	`{app="api"} |= "a" or "b" or "c"`,
	`{app="api"} != "a" or "b"`,
	`{app="api"} != "a" or "b" or "c"`,
	`{app="api"} |= "x" != "a" or "b"`,
	`{app="api"} |= "x" != "a" or "b" or "c" |= "y"`,
	`{app="api"} |= "x" |~ "a" or "b" !> "<_>c" or "<_>d"`,
	`{app="api"} != ip("10.0.0.1") or ip("10.0.0.2") or "c"`,
	`{app="api"} |= ip("10.0.0.1") or "b"`,
	`{app="api"} |= "a" or ip("10.0.0.1") or "c"`,
	`{app="api"} |= "a" or "b" or ip("10.0.0.1")`,
	`{app="api"} |~ "a" or ip("10.0.0.1") or "b" or ip("10.0.0.2") or "c"`,
	`{app="api"} |= "a" or ip("10.0.0.1") or ip("10.0.0.2")`,
	`{app="api"} |= "a" or "b" or ip("10.0.0.1") or "c"`,
	`{app="api"} |= "a" or ip("10.0.0.1") or "b" or "c"`,
	`{app="api"} |= ip("10.0.0.1") or ip("10.0.0.2") or "c"`,
	`{app="api"} != "a" or ip("10.0.0.1") or "c"`,
	`{app="api"} != "a" or ip("10.0.0.1") or "b" or "c"`,
	`{app="api"} |= "x" != "a" or ip("10.0.0.1") or "c"`,
	`{app="api"} |= "x" |= "a" or ip("10.0.0.1") or "c"`,
	`{app="api"} |> "<_> error <_>"`,
	`{app="api"} !> "<_> ok"`,
	`{app="api"} |= ip("192.168.0.0/16")`,
	`{app="api"} != ip("10.0.0.1")`,
	// label filters
	`{app="api"} | level="error"`,
	`{app="api"} | level="error" and status=~"5.."`,
	`{app="api"} | level="error" or status="500"`,
	`{app="api"} | duration > 5s`,
	`{app="api"} | duration >= 1m30s`,
	`{app="api"} | size > 1KB`,
	`{app="api"} | size <= 1.5MiB`,
	`{app="api"} | code >= 400`,
	`{app="api"} | code == 200`,
	`{app="api"} | code != -1`,
	`{app="api"} | addr = ip("1.2.3.4")`,
	`{app="api"} | (a="1" or b="2") and c="3"`,
	`{app="api"} | a="1" b="2"`,
	// Label-filter associativity/precedence where `,` and juxtaposition
	// meet `or` / `and`. Upstream's grammar gives the two conjunction
	// spellings NO precedence, so goyacc default-shifts every conflict
	// they take part in — see [labelFilterConjLbp]. Nothing in the
	// corpus combined them at the same nesting level before, which is
	// why the divergence survived (cerberus issue #3183). The last entry
	// is upstream's own pinned case from
	// pkg/logql/syntax/parser_test.go.
	`{app="api"} | a="1", b="2" or c="3"`,
	`{app="api"} | a="1" b="2" or c="3"`,
	`{app="api"} | a="1" or b="2", c="3"`,
	`{app="api"} | a="1" or b="2" c="3"`,
	`{app="api"} | a="1" and b="2", c="3"`,
	`{app="api"} | a="1", b="2" and c="3"`,
	`{app="api"} | a="1", b="2", c="3"`,
	`{app="api"} | a="1" b="2" c="3"`,
	`{app="api"} | a="1", b="2" or c="3", d="4"`,
	`{app="api"} | foo="bar" buzz!="blip", blop=~"boop" or fuzz==5`,
	// parsers
	`{app="api"} | logfmt`,
	`{app="api"} | logfmt --strict --keep-empty`,
	`{app="api"} | logfmt foo, bar="baz"`,
	`{app="api"} | json foo="response.code", bar="status"`,
	`{app="api"} | regexp "(?P<method>\\w+) (?P<path>\\S+)"`,
	`{app="api"} | pattern "<ip> <_> <method> <path>"`,
	`{app="api"} | unpack`,
	// format / decolorize / drop / keep
	`{app="api"} | line_format "[{{.level}}] {{__line__}}"`,
	`{app="api"} | label_format svc=job, lvl="{{.severity}}"`,
	`{app="api"} | decolorize`,
	`{app="api"} | drop env, pod`,
	`{app="api"} | drop env="prod", region`,
	`{app="api"} | keep job, env`,
	// range aggregations
	`count_over_time({app="api"}[5m])`,
	`rate({app="api"} |= "error" [1m])`,
	`bytes_over_time({app="api"}[5m]) offset 1h`,
	`sum_over_time({app="api"} | unwrap latency [5m])`,
	`quantile_over_time(0.99, {app="api"} | unwrap latency [5m])`,
	`avg_over_time({app="api"} | logfmt | unwrap duration(latency) [5m])`,
	`max_over_time({app="api"} | unwrap bytes(size) [5m]) by (job)`,
	`count_over_time(({app="api"})[5m])`,
	`absent_over_time({app="api"}[1m])`,
	`sum_over_time({app="api"} | unwrap latency | __error__="" [5m])`,
	// vector aggregations
	`sum(rate({app="api"}[1m]))`,
	`sum by (job) (rate({app="api"}[1m]))`,
	`sum without (pod) (count_over_time({app="api"}[5m]))`,
	`topk(5, sum by (job) (rate({app="api"}[1m])))`,
	`bottomk(3, rate({app="api"}[1m]))`,
	`avg(max_over_time({app="api"} | unwrap latency [5m]))`,
	`sort_desc(sum by (job) (rate({app="api"}[1m])))`,
	// binary ops + modifiers
	`rate({app="api"}[1m]) + rate({app="db"}[1m])`,
	`sum(rate({app="api"}[1m])) / sum(rate({app="db"}[1m]))`,
	`rate({app="api"}[1m]) > bool 0.5`,
	`rate({app="api"}[1m]) and on(job) rate({app="db"}[1m])`,
	`rate({app="api"}[1m]) / ignoring(pod) group_left(team) rate({app="db"}[1m])`,
	`2 * rate({app="api"}[1m])`,
	`1 + 1`,
	`10 / 2 + 3`,
	`-5 * count_over_time({app="api"}[5m])`,
	// literal / vector / label_replace
	`5`,
	`vector(1)`,
	`label_replace(rate({app="api"}[1m]), "dst", "$1", "src", "(.*)")`,
	// variants
	`variants(count_over_time({app="api"}[1m]), bytes_over_time({app="api"}[1m])) of ({app="api"}[1m])`,
	// nesting / parens
	`(rate({app="api"}[1m]))`,
	`sum(rate({app="api"}[1m]) + rate({app="db"}[1m]))`,
}

// rejectCorpus collects queries both parsers must reject.
var rejectCorpus = []string{
	`{app="api"`,                     // unterminated selector
	`rate({app="api"}[`,              // unterminated range
	`{="api"}`,                       // missing matcher name
	`avg_over_time({app="api"}[5m])`, // typed agg without unwrap
	`{app=~".*"}`,                    // empty-compatible (strict ParseExpr rejects)
	`sum by (job) (5)`,               // grouping over literal? both should agree
}

func TestAGPLOracle_Accept(t *testing.T) {
	for _, q := range corpus {
		t.Run(q, func(t *testing.T) {
			mine, myErr := ParseExpr(q)
			ref, refErr := lokisyntax.ParseExpr(q)
			if (myErr == nil) != (refErr == nil) {
				t.Fatalf("accept/reject disagreement:\n  in-house err=%v\n  loki err=%v", myErr, refErr)
			}
			if myErr != nil {
				return // both rejected; acceptable for this corpus entry
			}
			got := normalize(reflect.ValueOf(mine))
			want := normalize(reflect.ValueOf(ref))
			if got != want {
				// Full dumps can be long; ORACLE_DUMP_DIR captures them to
				// disk for inspection when a mismatch surfaces.
				if dir := os.Getenv("ORACLE_DUMP_DIR"); dir != "" {
					_ = os.WriteFile(dir+"/got.txt", []byte(got), 0o644)
					_ = os.WriteFile(dir+"/want.txt", []byte(want), 0o644)
				}
				t.Fatalf("AST mismatch for %q\n in-house: %s\n     loki: %s", q, got, want)
			}
		})
	}
}

func TestAGPLOracle_Reject(t *testing.T) {
	for _, q := range rejectCorpus {
		t.Run(q, func(t *testing.T) {
			_, myErr := ParseExpr(q)
			_, refErr := lokisyntax.ParseExpr(q)
			if (myErr == nil) != (refErr == nil) {
				t.Fatalf("reject disagreement for %q:\n  in-house err=%v\n  loki err=%v", q, myErr, refErr)
			}
		})
	}
}

// TestAGPLOracle_NumberLiterals compares every row of numberLiteralCases
// with Loki (see numberLiteralDisagreement for what must agree).
func TestAGPLOracle_NumberLiterals(t *testing.T) {
	for _, c := range numberLiteralCases {
		if d := numberLiteralDisagreement(c.query); d != "" {
			t.Errorf("%q: %s", c.query, d)
		}
	}
}

// Parts a generated number literal is assembled from: every combination of
// a prefix, an integer part, a fraction, an exponent and a unit suffix,
// including malformed ones, so each scanner branch and each error meets
// Loki's answer.
var (
	genPrefixes  = []string{"", "0", "0x", "0X", "0o", "0O", "0b", "0B"}
	genIntegers  = []string{"", "1", "17", "1_0", "1__0", "_1", "1_", "89", "fA"}
	genFractions = []string{"", ".", ".5", ".a", "._5", ".5_"}
	genExponents = []string{"", "e3", "E-3", "e1_0", "e", "e_1", "p4", "P-1", "p1f", "e309"}
	genSuffixes  = []string{"", "KB", "ms", "h30m", "µs", "us", "_KB", "PB"}
	// genPositions place the literal where its handling differs: after a
	// space, a tab, a newline, a carriage return or no whitespace at all
	// (the 0b prefix depends on it), after a minus sign (a negative
	// duration or number), as a metric comparison operand, and as an
	// offset, positive and negative.
	genPositions = []string{
		`{a="b"} | x > %s`,
		"{a=\"b\"} | x >\t%s",
		"{a=\"b\"} | x >\n%s",
		"{a=\"b\"} | x >\r%s",
		`{a="b"} | x>%s`,
		`{a="b"} | x > -%s`,
		`count_over_time({a="b"}[5m]) > %s`,
		`count_over_time({a="b"}[5m] offset %s)`,
		`count_over_time({a="b"}[5m] offset -%s)`,
	}
)

// maxReportedLiteralDisagreements bounds how many disagreeing generated
// queries a failure lists.
const maxReportedLiteralDisagreements = 10

// TestAGPLOracleSweep_GeneratedNumberLiterals compares cerberus with Loki over
// the cross product of the gen* parts in every gen position.
func TestAGPLOracleSweep_GeneratedNumberLiterals(t *testing.T) {
	var queries []string
	for _, prefix := range genPrefixes {
		for _, integer := range genIntegers {
			for _, fraction := range genFractions {
				for _, exponent := range genExponents {
					for _, suffix := range genSuffixes {
						lit := prefix + integer + fraction + exponent + suffix
						if !startsNumberLiteral(lit) {
							continue
						}
						for _, pos := range genPositions {
							queries = append(queries, fmt.Sprintf(pos, lit))
						}
					}
				}
			}
		}
	}
	failed := 0
	var reported []string
	for i, d := range parallelMap(queries, numberLiteralDisagreement) {
		if d == "" {
			continue
		}
		failed++
		if len(reported) < maxReportedLiteralDisagreements {
			reported = append(reported, fmt.Sprintf("%q: %s", queries[i], d))
		}
	}
	if failed > 0 {
		t.Errorf("%d of %d generated queries disagree with Loki; the first %d:\n%s",
			failed, len(queries), len(reported), strings.Join(reported, "\n"))
	}
}

// parallelMap returns f of each query, in the queries' order, computed on
// GOMAXPROCS goroutines. The oracle corpora run to hundreds of thousands of
// queries, each parsed by both parsers, and neither parser keeps state
// between calls, so the queries are checked independently.
func parallelMap[T any](queries []string, f func(string) T) []T {
	out := make([]T, len(queries))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(queries); i = int(next.Add(1)) - 1 {
				out[i] = f(queries[i])
			}
		})
	}
	wg.Wait()
	return out
}

// packageAgnostic drops the parser package from Go type names a message
// quotes (`*lsyntax.PipelineExpr`, `*syntax.PipelineExpr`), the way
// normalize compares ASTs across the two packages.
func packageAgnostic(msg string) string {
	return strings.NewReplacer("*lsyntax.", "*", "*syntax.", "*").Replace(msg)
}

// startsNumberLiteral reports whether lit begins the way a number literal
// does: a digit, or a radix point followed by a digit.
func startsNumberLiteral(lit string) bool {
	switch {
	case lit == "":
		return false
	case lit[0] >= '0' && lit[0] <= '9':
		return true
	default:
		return len(lit) > 1 && lit[0] == '.' && lit[1] >= '0' && lit[1] <= '9'
	}
}

// numberLiteralDisagreement parses q with cerberus and with Loki and
// describes how the answers differ: acceptance, a lexer error's text, the
// normalised AST, or String(). It returns "" when they agree.
func numberLiteralDisagreement(q string) string {
	mine, myErr := ParseExpr(q)
	ref, refErr := lokisyntax.ParseExpr(q)
	switch {
	case (myErr == nil) != (refErr == nil):
		return fmt.Sprintf("accept/reject disagreement: in-house err=%v, loki err=%v", myErr, refErr)
	case myErr != nil:
		// The error comes back word for word, position included, whether
		// Loki's scanner raised it on the literal or its grammar raised it
		// on the token after.
		if mine, ref := packageAgnostic(myErr.Error()), packageAgnostic(refErr.Error()); mine != ref {
			return fmt.Sprintf("reject message mismatch: in-house %q, loki %q", myErr, refErr)
		}
		return ""
	}
	if got, want := normalize(reflect.ValueOf(mine)), normalize(reflect.ValueOf(ref)); got != want {
		return fmt.Sprintf("AST mismatch: in-house %s, loki %s", got, want)
	}
	// Loki wraps a binary operation's String() in parentheses; every other
	// expression must render as Loki renders it.
	if _, isBin := mine.(*BinOpExpr); !isBin && mine.String() != ref.String() {
		return fmt.Sprintf("String() mismatch: in-house %q, loki %q", mine.String(), ref.String())
	}
	return ""
}

// normalize renders an AST value to a canonical, package-agnostic string
// by walking exported fields. Two structurally equivalent trees from the
// two different parser packages render identically.
func normalize(v reflect.Value) string {
	if !v.IsValid() {
		return "nil"
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return "nil"
		}
		// Leaf value types (labels.Matcher, upstream log.* filterers, and
		// their in-house lsyntax equivalents) are compared by their
		// normalised String(). BinaryLabelFilter is excluded so it is
		// walked structurally on both sides — that way its Left/Right
		// leaves get normalised individually (avoiding upstream's
		// LineFilterLabelFilter backtick rendering leaking into the parent).
		et := v.Elem().Type()
		if isStringifiedLeaf(et) {
			if v.CanInterface() {
				return leafString(v.Interface())
			}
		}
		return normalize(v.Elem())
	case reflect.Interface:
		if v.IsNil() {
			return "nil"
		}
		return normalize(v.Elem())
	case reflect.Slice, reflect.Array:
		parts := make([]string, 0, v.Len())
		for i := 0; i < v.Len(); i++ {
			parts = append(parts, normalize(v.Index(i)))
		}
		return "[" + strings.Join(parts, ",") + "]"
	case reflect.Struct:
		return normalizeStruct(v)
	default:
		if v.CanInterface() {
			return strings.TrimSpace(stringify(v.Interface()))
		}
		return v.String()
	}
}

func normalizeStruct(v reflect.Value) string {
	t := v.Type()
	name := t.Name()

	// Leaf value types (upstream log.* types, prometheus labels, and their
	// in-house lsyntax equivalents) compare by value/String(): both parsers
	// build semantically identical leaves that render the same text.
	if isStringifiedLeaf(t) {
		if v.CanInterface() {
			return leafString(v.Interface())
		}
	}

	// Accessor-backed nodes whose payload is unexported in both ASTs.
	switch name {
	case "DropLabelsExpr", "KeepLabelsExpr":
		return name + "{" + callStringSlice(v, "Names") + "}"
	case "MultiVariantExpr":
		return name + "{variants=" + callNormalize(v, "Variants") +
			",logRange=" + callNormalize(v, "LogRange") + "}"
	}

	var fields []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" {
			continue // unexported
		}
		fv := v.Field(i)
		fields = append(fields, f.Name+"="+normalize(fv))
	}
	sort.Strings(fields)
	return name + "{" + strings.Join(fields, ",") + "}"
}

// isLeafLabelType reports whether a type name is one of the label-filter /
// extraction / format leaf value types (in-house lsyntax or upstream
// log.*). These are compared by their normalised String()/value rather
// than walked structurally. BinaryLabelFilter is intentionally absent: it
// is walked so its Left/Right leaves get normalised individually.
// isStringifiedLeaf reports whether a type should be rendered by its
// (normalised) String() rather than walked structurally. The upstream
// log.* leaf types, prometheus labels, and the in-house leaf equivalents
// qualify — except BinaryLabelFilter, which is always walked so its
// children get normalised one by one.
func isStringifiedLeaf(t reflect.Type) bool {
	if t.Name() == "BinaryLabelFilter" {
		return false
	}
	return strings.Contains(t.PkgPath(), "logql/log") ||
		strings.Contains(t.PkgPath(), "prometheus/model/labels") ||
		isLeafLabelType(t.Name())
}

func isLeafLabelType(name string) bool {
	switch name {
	case "StringLabelFilter", "LineFilterLabelFilter", "NumericLabelFilter",
		"DurationLabelFilter", "BytesLabelFilter", "IPLabelFilter",
		"LabelExtractionExpr", "LabelFmt":
		return true
	}
	return false
}

// leafString renders a label-filter leaf to a canonical string. For the
// string/line-filter family it renders via the embedded *labels.Matcher
// (double-quoted) rather than the type's own String(): upstream's
// NewStringLabelFilter returns a LineFilterLabelFilter whose String()
// renders regex matchers with backticks, while the in-house parser keeps
// a StringLabelFilter (matcher promotion). Both are valid, equivalent
// LogQL; normalising via the matcher makes the structural comparison
// ignore that purely cosmetic rendering choice.
func leafString(i any) string {
	rv := reflect.ValueOf(i)
	name := rv.Type().Name()
	if rv.Kind() == reflect.Pointer && rv.Elem().Kind() == reflect.Struct {
		name = rv.Elem().Type().Name()
	}
	if name == "StringLabelFilter" || name == "LineFilterLabelFilter" {
		if m := embeddedMatcher(rv); m != nil {
			return m.String()
		}
	}
	return stringify(i)
}

// embeddedMatcher returns the *labels.Matcher field embedded in a leaf
// label-filter value, or nil.
func embeddedMatcher(rv reflect.Value) *labels.Matcher {
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil
	}
	matcherPtrType := reflect.TypeFor[*labels.Matcher]()
	for _, f := range rv.Fields() {
		if f.Type() == matcherPtrType && f.CanInterface() {
			if m, ok := f.Interface().(*labels.Matcher); ok {
				return m
			}
		}
	}
	return nil
}

func stringify(i any) string {
	if s, ok := i.(interface{ String() string }); ok {
		return s.String()
	}
	return strings.TrimSpace(fmt.Sprintf("%v", i))
}

// callStringSlice invokes a no-arg method returning []string (addressable
// pointer receiver is taken automatically).
func callStringSlice(v reflect.Value, method string) string {
	m := methodValue(v, method)
	if !m.IsValid() {
		return ""
	}
	out := m.Call(nil)
	if len(out) == 0 {
		return ""
	}
	return normalize(out[0])
}

func callNormalize(v reflect.Value, method string) string {
	m := methodValue(v, method)
	if !m.IsValid() {
		return "nil"
	}
	out := m.Call(nil)
	if len(out) == 0 {
		return "nil"
	}
	return normalize(out[0])
}

func methodValue(v reflect.Value, method string) reflect.Value {
	if m := v.MethodByName(method); m.IsValid() {
		return m
	}
	if v.CanAddr() {
		if m := v.Addr().MethodByName(method); m.IsValid() {
			return m
		}
	}
	// Build an addressable copy.
	pv := reflect.New(v.Type())
	pv.Elem().Set(v)
	return pv.MethodByName(method)
}
