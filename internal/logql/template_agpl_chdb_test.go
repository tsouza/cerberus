//go:build chdb_agpl_oracle

// Differential coverage for [compileTemplate] against the reference
// engine's own `| line_format` stage.
//
// Each template in the corpus is rendered twice for every row: by the
// reference — Loki's pipeline, built from the parsed query and run
// in-process — and by ClickHouse, evaluating the expression
// compileTemplate lowers the template to. The two must agree byte for
// byte. The refused corpus checks the other half of the contract: a
// construct the lowering cannot reproduce is rejected with a
// [TemplateError], never rendered approximately.

package logql

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/chdb-io/chdb-go/chdb/driver"
	lokisyntax "github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// templateOracleRow is one row both engines render a template for.
type templateOracleRow struct {
	labels map[string]string
	line   string
	ts     int64
}

var templateOracleRows = []templateOracleRow{
	{
		labels: map[string]string{
			"date": "2024-01-15 14:05:09.123 +0200 PST",
			"app":  "api", "level": "error", "path": "/a/b/c", "num": "42", "empty": "", "size": "1.5 KiB", "dur": "1h2m3.5s",
			"spaces": " \t pad me  \n", "unicode": "Ünïcödé ΣΑΣ straße", "nl": "x\ny", "invalid": "a\xffb\xc3",
		},
		line: "hello world",
		ts:   time.Date(2024, 1, 15, 14, 5, 9, 123_450_000, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{"date": "2023-02-29", "app": "web-frontend", "level": "info", "path": "relative", "num": "-7", "size": "5,000 kb", "dur": "-5x"},
		line:   "\x1b[31mred\x1b[0m line\nsecond",
		ts:     time.Date(2023, 12, 3, 0, 0, 0, 0, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{"date": "Jan  2 15:04:05 2006", "app": "x", "level": "warn", "size": "abc", "dur": "5"},
		line:   "",
		ts:     time.Date(2025, 7, 4, 23, 59, 59, 999_999_999, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{"date": "2024-366", "app": "ab", "path": "//", "unicode": "日本語テキスト", "size": "5 zz", "dur": "5µs"},
		line:   "a/b a/b",
		ts:     time.Date(2022, 2, 28, 12, 30, 1, 7_000, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{
			"date": "15/Jan/2024:10:11:12 -0700",
			"app":  "hello wORLD-foo_bar ǆx ﬁx 3d", "num": "3.5", "b64": "aGVsbG8=", "url": "a%20b+c%C3%A9",
			"hex": "0x1F", "bin": "0b101", "oct": "017", "big": "9223372036854775808", "f": "1e3",
			"size": "99999999999 EiB", "dur": "1é",
		},
		line: "x",
		ts:   time.Date(1969, 12, 31, 23, 59, 58, 500_000_000, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{
			"date": "2020-02-30",
			"app":  "\xff\t", "num": "-9223372036854775808", "b64": "aGVs\nbG8", "url": "%zz", "hex": "1_000",
			"bin": "+5", "oct": "0o17", "big": "-.5e2", "f": "inf", "size": "12345678901234567890", "dur": "\"x\\", "unicode": "a\u0085b\u00adc\U0001F600\x7f\x00",
		},
		line: "line\twith\x00ctl",
		ts:   time.Date(2020, 6, 1, 0, 0, 0, 0, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{
			"date": "12:30 PM GMT+3",
			"app":  "Ab", "num": "abc", "b64": "YQ==x", "url": "%4", "hex": "0x_1p4", "bin": "1__0", "oct": "1.",
			"big": "0x1.8p1", "f": "-0", "invalid": "\xc3(", "path": "Y===",
		},
		line: "<a href=\"x\">&'=</a>",
		ts:   time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC).UnixNano(),
	},
	{
		labels: map[string]string{
			"date": "2024-02-29T23:59:59.999999999Z",
			"app":  "", "num": "1e400", "b64": "YQ=\n=", "url": "a%e9%", "hex": "0X10", "bin": "0b", "oct": ".5",
			"big": "18446744073709551616", "f": "NaN", "path": "!!",
		},
		line: "",
		ts:   time.Date(2024, 2, 29, 23, 0, 0, 1, time.UTC).UnixNano(),
	},
}

// templateOracleSupported are templates the lowering renders. Each is
// written as the reference parses it inside a backtick-quoted LogQL
// string.
var templateOracleSupported = []string{
	`{{.app}}`,
	`{{ .missing }}`,
	`prefix {{.app}} - {{ .level }} suffix`,
	`{{ __line__ }}`,
	`{{ __line__ | ToUpper }}`,
	`{{ ToLower .unicode }}`,
	`{{ upper .unicode }}`,
	`{{ lower .app }}`,
	`[{{ .spaces | TrimSpace }}]`,
	`[{{ trim .spaces }}]`,
	`{{ Replace .path "/" "_" -1 }}`,
	`{{ Replace .path "/" "_" 1 }}`,
	`{{ Replace .path "/" "_" 0 }}`,
	`{{ replace "a" "o" .app }}`,
	`{{ Trim .path "/" }}`,
	`{{ TrimLeft .path "/a" }}`,
	`{{ TrimRight .path "/c" }}`,
	`{{ trimAll "/" .path }}`,
	`{{ TrimPrefix .path "/a" }}`,
	`{{ TrimSuffix .path "/c" }}`,
	`{{ trimPrefix "/a" .path }}`,
	`{{ trimSuffix "c" .path }}`,
	`{{ if contains "a" .path }}yes{{ else }}no{{ end }}`,
	`{{ contains "" .missing }}`,
	`{{ hasPrefix "/a" .path }} {{ hasSuffix "c" .path }}`,
	`{{ b64enc .app }}`,
	`{{ b64enc .unicode }}`,
	`{{ indent 2 __line__ }}`,
	`{{ nindent 2 __line__ }}`,
	`{{ repeat 3 .app }}`,
	`{{ trunc 3 .app }}`,
	`{{ trunc -3 .app }}`,
	`{{ trunc 0 .app }}`,
	`[{{ alignLeft 5 .app }}]`,
	`[{{ alignRight 5 .unicode }}]`,
	`[{{ alignRight 0 .app }}]`,
	`[{{ alignLeft 0 .app }}]`,
	`[{{ alignLeft -1 .app }}]`,
	`{{ default "none" .missing }}`,
	`{{ .level | default "none" }}`,
	`{{ regexReplaceAll "(\\w+)/(\\w+)" .path "${2}-$1" }}`,
	`{{ regexReplaceAll "[aeiou]" .app "$$x$1y\\z" }}`,
	`{{ regexReplaceAll "(?P<first>\\w)" .app "<$first>" }}`,
	`{{ regexReplaceAllLiteral "[aeiou]" .app "$1\\" }}`,
	`{{ count "a" .path }} {{ count "/" .path }}`,
	`{{ len .app }} {{ len .unicode }}`,
	`{{ if eq .level "error" "warn" }}bad{{ else if eq .level "info" }}ok{{ else }}other{{ end }}`,
	`{{ if and .app .level }}both{{ end }}`,
	`{{ or .missing .app }}`,
	`{{ and .app .missing "z" }}`,
	`{{ not .missing }}`,
	`{{ if lt .app "m" }}lo{{ else }}hi{{ end }} {{ ge .app "ab" }} {{ ne .app "x" }}`,
	`{{ printf "%s=%s %d %v%%" .app .level (len .app) (eq .app "x") }}`,
	`{{ print .app 1 2 .level true }}`,
	`{{ println .app .level }}`,
	`{{ $x := .app }}{{ $x }}-{{ $x }}`,
	`{{ with .level }}L={{ . }}{{ else }}none{{ end }}`,
	`{{ with $v := .missing }}x{{ else }}none{{ end }}`,
	`{{ __timestamp__ }}`,
	`{{ __timestamp__ | unixEpoch }} {{ __timestamp__ | unixEpochMillis }} {{ __timestamp__ | unixEpochNanos }}`,
	`{{ __timestamp__ | date "2006-01-02T15:04:05.000Z07:00" }}`,
	`{{ date "Mon Jan _2 3:4:5 PM 2006 .999 -0700 MST" __timestamp__ }}`,
	`{{ date "January Monday 06 002 __2 pm 15 01 02 03 04 05 1 2 ,000000" __timestamp__ }}`,
	`{{ date "Janet Monaco _2006 -07:00 Z0700" __timestamp__ }}`,
	`{{ add (len .app) 3 }} {{ add }} {{ sub 10 (len .app) }} {{ mul 2 3 4 }}`,
	`{{ div (len .path) 2 }} {{ mod (len .path) 3 }} {{ div -7 2 }} {{ mod -7 3 }}`,
	`{{ max 1 (len .app) 3 }} {{ min 4 (len .app) }}`,
	`{{- .app -}}  `,
	`{{/* comment */}}x`,
	`{{ .app | printf "%v" }}`,
	`{{ eq (len .app) 3 }}`,
	`{{ if .empty }}y{{ else }}n{{ end }}`,
	`{{ ToUpper (ToLower .unicode) }}`,
	`{{ .nl }}`,
	`{{ regexReplaceAll "x.y" .nl "Z" }} {{ count "." .nl }}`,
	`{{ upper .invalid }}|{{ alignLeft 2 .invalid }}|{{ alignRight 9 .invalid }}|{{ len .invalid }}`,
	`{{ lower "ΣΑΣ İ ß ᾳ" }} {{ upper "ΣΑΣ İ ß ᾳ ﬁ ǅ" }}`,
	// Execution errors: the row keeps its line and carries the error.
	`{{ substr 1 9 .app }}`,
	`{{ substr 0 2 .app }}|{{ substr -1 2 .app }}|{{ substr 1 -1 .app }}|{{ substr 2 99 .app }}`,
	`{{ substr -1 -2 .app }}`,
	`{{ substr 5 3 .app }}`,
	`{{ .app | substr 2 1 }}`,
	`{{ substr "a" 1 .app }}`,
	`{{ substr 1 }}`,
	`{{ ToUpper 1 }}`,
	`{{ ToUpper (len .app) }}`,
	`{{ len .app | ToUpper }}`,
	`{{ .app 1 }}`,
	`{{ .app.b }}`,
	`{{ "x" 1 }}`,
	`{{ add 1 }}x{{ div 4 0 }}`,
	`{{ div (len .app) (sub (len .path) (len .path)) }}`,
	`{{ div -9223372036854775808 -1 }} {{ mod -9223372036854775808 -1 }} {{ mod 7 0 }}`,
	`{{ if eq .level "error" }}{{ div 1 0 }}{{ else }}ok{{ end }}`,
	`{{ and .missing (substr 1 99 .app) }}|{{ or .app (substr 1 99 .app) }}|{{ or .missing (substr 1 99 .app) }}`,
	`{{ and (len .app) (len (substr 1 99 .app)) }}`,
	`{{ eq 1 "a" }}`,
	`{{ eq .app "api" 1 }}`,
	`{{ eq 1 }}`,
	`{{ lt 1 2.5 }}`,
	`{{ lt true false }}`,
	`{{ ne .app 1 }}`,
	`{{ lt __timestamp__ 1 }}`,
	`{{ call .app }}|{{ .app | call }}`,
	`{{ len 3 }}`,
	`{{ repeat -1 "x" }}`,
	`{{ indent -2 .app }}`,
	`{{ regexReplaceAll "(" .app "x" }}`,
	// Strings.
	`{{ title .app }}|{{ title .unicode }}|{{ title .invalid }}`,
	`{{ b64dec .b64 }}|{{ b64dec .path }}|{{ b64dec .app }}`,
	`{{ urlencode .app }}|{{ urlencode .unicode }}|{{ urlencode .invalid }}`,
	`{{ urldecode .url }}`,
	`{{ trunc (len .level) .app }}|{{ trunc -2 .app }}|{{ trunc -99 .app }}`,
	`{{ index .app 0 }}|{{ index .app }}`,
	`{{ index .app 99 }}`,
	`{{ index .app (len .app) }}`,
	`{{ index .app 0 0 }}`,
	`{{ index .app "a" }}`,
	`{{ slice .app 1 }}|{{ slice .app 1 2 }}|{{ slice .app }}`,
	`{{ slice .app 2 1 }}`,
	`{{ slice .app 1 2 3 }}`,
	`{{ slice .app 0 99 }}`,
	`{{ eq (index .app 0) 97 }}`,
	`{{ html .line }}{{ html __line__ }}|{{ html 1 "<" }}`,
	`{{ js __line__ }}|{{ js .unicode }}|{{ js .invalid }}|{{ js .app }}`,
	`{{ urlquery .app " &" }}|{{ urlquery 1 2 }}`,
	// Numbers.
	`{{ 1.5 }} {{ 1e3 }} {{ 0x10 }} {{ 'a' }} {{ -0.0 }} {{ 1e21 }} {{ 1e-7 }} {{ 123456.789 }}`,
	`{{ int .num }}|{{ int .hex }}|{{ int .bin }}|{{ int .oct }}|{{ int .big }}|{{ int .f }}|{{ int .app }}`,
	`{{ float64 .num }}|{{ float64 .hex }}|{{ float64 .bin }}|{{ float64 .oct }}|{{ float64 .big }}|{{ float64 .f }}|{{ float64 .app }}`,
	`{{ add .num 1 }}|{{ sub .hex .oct }}|{{ mul .bin 3 }}|{{ max .num .hex }}|{{ min .num .hex 2 }}`,
	`{{ add 1.9 -1.9 true }}|{{ mul 9223372036854775807 2 }}|{{ add __timestamp__ 1 }}`,
	`{{ ceil .num }} {{ floor .num }} {{ ceil -0.5 }} {{ floor "x" }}`,
	`{{ round .num 0 }} {{ round 2.675 2 }} {{ round -2.5 0 }} {{ round 1.25 1 0.6 }}`,
	`{{ maxf .num 1 }} {{ minf .num 1 }} {{ maxf 0 -0.0 }} {{ minf 0 -0.0 }} {{ maxf .f 1 }}`,
	`{{ if lt (float64 .num) 4.0 }}lo{{ else }}hi{{ end }} {{ gt 2.5 1.0 }} {{ le .app .level }} {{ ge 1 2 }}`,
	`{{ eq (len .app) (add 1 2) }} {{ eq (count "a" .app) 1 }}`,
	`{{ printf "%v %v" 1.5 (float64 .num) }}`,
	`{{ bytes .size }}`,
	`{{ toDate "2006-01-02 15:04:05.000 -0700 MST" .date }}|{{ toDate "2006-01-02" .date }}|{{ toDate "Jan _2 15:04:05 2006" .date }}`,
	`{{ (toDate "2006-002" .date).GoString }}|{{ toDate "02/Jan/2006:15:04:05 -0700" .date }}|{{ toDate "3:04 PM MST" .date }}|{{ toDate "2006-01-02T15:04:05.999999999Z07:00" .date }}`,
	`{{ toDateInZone "2006-01-02" "UTC" .date }}|{{ (toDateInZone "2006-01-02" "Local" .date).GoString }}|{{ toDateInZone "2006-01-02 15:04" "Nowhere/Zone" .date }}|{{ toDateInZone "2006-01-02T15:04:05Z07:00" "" .date }}`,
	`{{ toDate "2006-01-02" "2024-02-29" }}|{{ toDate "06-1-2" "24-2-3" }}|{{ toDate "Monday, January 2, 2006 3:04:05pm" "Friday, March 1, 2024 9:07:30am" }}|{{ toDate "2006-01-02 15:04:05" "2024-01-02 15:04:05.123456789123" }}`,
	`{{ toDate "2006 MST" "2024 GMT-03" }}|{{ toDate "2006 MST" "2024 ChST" }}|{{ toDate "2006 -07:00:00" "2024 -00:00:01" }}|{{ toDate "2006 .000" "2024 ,+12" }}|{{ toDate "2006__2" "2024 60" }}|{{ toDate "2006 MST" "2024 WITA" }}|{{ toDate "15 PM" "12 AM" }}`,
	`{{ unixEpoch (toDate "2006-01-02 -0700" "2024-01-02 +0530") }}|{{ date "2006-01-02 15:04 MST" (toDate "2006-01-02 15:04 -0700" "2024-01-02 10:00 +0530") }}|{{ (toDate "2006 Z07" "2024 -03").GoString }}|{{ toDate "2006-01-02  15" "2024-01-02 15" }}|{{ toDate "2006-01-02 15" "2024-01-0215" }}`,
	`{{ (toDate "2006-01-02" .date).Year }}|{{ (toDate "2006-01-02 -0700" "2024-03-04 -0130").Hour }}|{{ eq (toDate "2006" "2024") (toDate "2006" "2024") }}`,
	`{{ with __timestamp__ }}{{ .Year }}-{{ .Month }}-{{ .Day }} {{ .Hour }}:{{ .Minute }}:{{ .Second }}.{{ .Nanosecond }} {{ .YearDay }} {{ .Weekday }} {{ .Unix }} {{ .UnixMilli }} {{ .UnixMicro }} {{ .UnixNano }}{{ end }}`,
	`{{ (__timestamp__).Format "2006-01-02T15:04:05Z07:00 MST" }}|{{ $t := __timestamp__ }}{{ $t.String }}|{{ $t.GoString }}|{{ $t.IsZero }}|{{ $t.IsDST }}|{{ $t.UTC }}|{{ $t.UTC.GoString }}|{{ $t.Local.GoString }}`,
	`{{ $t := __timestamp__ }}{{ $u := unixToTime "1700000000" }}{{ $t.Before $u }} {{ $t.After $u }} {{ $t.Equal $u }} {{ $t.Compare $u }} {{ $t.Equal $t }} {{ $u.Compare $t }}`,
	`{{ $t := __timestamp__ }}{{ ($t.Add 3600000000000).String }}|{{ $t.Add -1500000000 }}|{{ $t.AddDate 1 13 40 }}|{{ $t.AddDate 0 -1 -31 }}|{{ $t.AddDate (len .app) 0 0 }}`,
	`{{ $m := (__timestamp__).Month }}{{ $w := (__timestamp__).Weekday }}{{ printf "%v|%d|%s|%q|%x|%#v|%T|%-10v|%v" $m $m $m $m $m $m $m $m $w }}{{ $m.String }}|{{ eq $m 1 }}|{{ add $m 1 }}|{{ $m }}|{{ $w }}|{{ print $m $w }}`,
	`{{ printf "%#v|%30.15v|%.10s" __timestamp__ __timestamp__ __timestamp__ }}`,
	`{{ (__timestamp__).Clock }}`,
	`{{ (__timestamp__).ISOWeek }}`,
	`{{ (__timestamp__).ZoneBounds }}`,
	`{{ (__timestamp__).Year 1 }}`,
	`{{ (__timestamp__).Format 1 }}`,
	`{{ (__timestamp__).Add .app }}`,
	`{{ (__timestamp__).Add "x" }}`,
	`{{ (__timestamp__).Before 1 }}`,
	`{{ (__timestamp__).wall }}`,
	`{{ (__timestamp__).Foo }}`,
	`{{ $m := (__timestamp__).Month }}{{ $m.Foo }}`,
	`{{ printf "%*d|%-*s|%.*s|%*.*d|%0*d" (len .level) 7 (sub 0 (len .app)) .app (len .level) .unicode (len .app) 2 5 (len .path) -42 }}`,
	`{{ printf "%*d|%.*d|%.*x" (mul (len .app) 1000000) 1 (sub 0 (len .app)) 5 (len .app) 255 }}`,
	`{{ printf "%*s" "x" .app }}|{{ printf "%.*s" .app 1 }}|{{ printf "%*" 3 }}|{{ printf "%-*d" (len .app) }}`,
	`{{ printf "%#v|%#5v|%#v|%#v|%#v" (index .app 0) (index .app 0) 1.5 (float64 .num) 1e21 }}`,
	`{{ printf "%#U|%#U|%#U|%#U|%#8U|%#.6U" 120 133 -1 0x1F600 (len .app) 39 }}`,
	`{{ float64 "0x1.fffffffffffff8p0" }} {{ float64 "0x1.fffffffffffff7ffffp0" }} {{ float64 "0x1.0000000000000800000000001p0" }} {{ float64 "0x1p-1074" }} {{ float64 "0x1p-1075" }} {{ float64 "0x1.8p-1075" }} {{ float64 "0x0.0000000000001p-1022" }}`,
	`{{ float64 "0x1.fffffffffffffp1023" }} {{ float64 "0x1p1024" }} {{ float64 "-0x0p0" }} {{ float64 "0X1P-1022" }} {{ float64 "0x123456789abcdef0123p-80" }} {{ float64 "0x1p-99999999" }} {{ float64 "0x.0001p00016" }} {{ float64 "-0x1.0000000000003p-1074" }}`,
	`{{ print nil 1 nil "a" }}|{{ printf "%v %d %T %5v %s" nil nil nil nil 1 }}|{{ printf "%s" "a" nil }}|{{ html nil }}|{{ urlquery nil .app }}`,
	`{{ eq nil nil }} {{ eq nil 1 }} {{ eq .app nil }} {{ ne nil 1 }} {{ eq __timestamp__ nil }} {{ not nil }} {{ default "d" nil }}|{{ int nil }}|{{ add nil 2 }}|{{ float64 nil }}`,
	`{{ printf "%T %T %T %T %T %T %p %p" 1 "a" 1.5 true (index .app 0) __timestamp__ 1 .app }}`,
	`{{ len nil }}`,
	`{{ index nil }}`,
	`{{ index .app nil }}`,
	`{{ slice nil 1 2 3 4 }}`,
	`{{ slice .app nil }}`,
	`{{ call nil }}`,
	`{{ lt nil 1 }}`,
	`{{ ToUpper nil }}`,
	`{{ substr nil 1 .app }}`,
	`{{ if nil }}y{{ end }}`,
	`{{ int (float64 .f) }}|{{ int 1e300 }}|{{ add (float64 .num) 1 }}|{{ int (float64 .big) }}|{{ max (float64 .num) 1 }}`,
	`{{ ceil (len .app) }}|{{ floor true }}|{{ round (len .app) 0 }}|{{ maxf (index .app 0) 1 }}`,
	`{{ $x := 1 }}{{ $x = 2 }}{{ $x }}|{{ $y := .app }}{{ if eq .level "error" }}{{ $y = "E" }}{{ else if .level }}{{ $y = .level }}{{ end }}{{ $y }}`,
	`{{ $n := 0 }}{{ with .path }}{{ $n = len . }}{{ end }}{{ $n }}|{{ $s := "" }}{{ if .missing }}{{ else }}{{ $s = "m" }}{{ end }}{{ $s }}`,
	`{{ unixToTime "1673798889" }}|{{ unixToTime "19373" }}|{{ unixToTime "1673798889902" }}|{{ unixToTime "1673798889902000" }}|{{ unixToTime "1673798889902000001" }}`,
	`{{ unixToTime "9999999999" }}|{{ unixToTime "-999999999" }}|{{ unixToTime "9999999999999" }}|{{ unixToTime "+1234" }}|{{ unixToTime "-9999" }}`,
	`{{ unixToTime .num }}`,
	`{{ unixToTime "abc" }}`,
	`{{ unixToTime "123" }}`,
	`{{ unixToTime "99999999999999999999" }}`,
	`{{ unixToTime "1673798889" | date "Mon Jan 2 15:04:05 2006 002 __2 PM" }}|{{ date "2006-01-02T15:04:05Z07:00" 0 }}|{{ date "2006 Jan" (len .app) }}`,
	`{{ unixEpoch (unixToTime "-1") }}|{{ unixEpochMillis (unixToTime "-1500000000000000") }}|{{ unixEpochNanos (unixToTime "9999999999") }}`,
	`{{ eq __timestamp__ __timestamp__ }}|{{ eq (unixToTime "1673798889") (unixToTime "1673798889000") }}|{{ ne __timestamp__ (unixToTime "0000000000") }}`,
	`{{ date "Monday January 2 2006 002" (unixToTime "-25000") }}|{{ date "2006-01-02" (unixToTime "11016") }}|{{ date "2006-01-02 002" (unixToTime "10957") }}`,
	`{{ printf "%5s|%-5s|%.2s|%5.1s|%05s|%q|%+q|%#q|%x|%X|% x|%#x|% #X|%.1x|%8x" .app .app .app .app .app .unicode .unicode .app .app .app .app .app .app .app .app }}`,
	`{{ printf "%d|%5d|%-5d|%05d|%+d|% d|%.3d|%8.3d|%x|%X|%#x|%o|%#o|%O|%b|%#b|%c|%q|%U|%.0d" (len .app) -42 7 -42 5 5 -7 9 255 255 255 8 8 8 5 5 233 233 233 0 }}`,
	`{{ printf "%c|%c|%c|%q|%U|%d" 0x1F600 -1 55296 39 0x1F600 (index .app 0) }}`,
	`{{ printf "%t|%5t|%v|%-6v|%s" true false (eq .app "x") true .level }}`,
	`{{ printf "%v|%8v|%-8v|%08v|%+v|% v|%g|%G|%+g" 1.5 2.25 -0.5 -3.5 1e21 1e-7 1e6 1e21 (float64 .num) }}`,
	`{{ printf "%v|%+v|% v|%5v|%05v" (float64 .f) (float64 .f) (float64 .f) (float64 .f) (float64 .f) }}`,
	`{{ printf "%d %s" .app 5 }}|{{ printf "%z" .app }}|{{ printf "%5z" 1 }}|{{ printf "%t" 1.5 }}`,
	`{{ printf "%s %s" .app }}|{{ printf "%s" .app 1 true }}|{{ printf "%[2]s %[1]s" .app .level }}|{{ printf "%[3]s" .app }}|{{ printf "%" }}|{{ printf "%[2]d" 1 }}`,
	`{{ printf "%*d|%-*d|%.*s|%*s" 5 1 4 2 2 .app -6 .app }}|{{ printf "%*d" "x" 1 }}|{{ printf "%.*d" -1 5 }}`,
	`{{ printf "%v %s %q" __timestamp__ __timestamp__ .app }}|{{ printf "%5.3v" .unicode }}|{{ printf "%#v %#v %#v" .app 1 true }}`,
	`{{ printf "%s" (printf "%d" .app) }}|{{ printf "%v" (index .app 0) }}|{{ printf "%x" .invalid }}|{{ printf "%q" .invalid }}`,
	`{{ Replace .path "" "_" -1 }}|{{ Replace .path "" "_" 2 }}|{{ Replace .invalid "" "_" -1 }}|{{ Replace .unicode "" "." 3 }}`,
	`{{ Replace .path "/" "_" 2 }}|{{ Replace .path .app "_" -1 }}|{{ Replace .app .app "x" 1 }}|{{ Replace .path "/" "/" -1 }}|{{ Replace .path "/" "_" (len .level) }}`,
	`{{ replace "" "-" .app }}|{{ replace .level "L" .app }}|{{ replace "a" .level .app }}`,
	`{{ Trim .unicode "Üé" }}|{{ TrimLeft .unicode "ÜnÏü" }}|{{ TrimRight .unicode "eßa" }}|{{ Trim .invalid "\xffa" }}|{{ Trim .invalid "\uFFFDa" }}`,
	`{{ Trim .path .app }}|{{ trimAll .level .app }}|{{ TrimLeft .invalid "a" }}|{{ TrimRight .app .app }}|{{ Trim .unicode .unicode }}`,
	`[{{ alignLeft (len .level) .app }}]|[{{ alignRight (len .level) .unicode }}]|[{{ alignRight (len .missing) .app }}]`,
	`{{ regexReplaceAll "(a)(b)(c)(d)(e)(f)(g)(h)(i)(j)(k)" "abcdefghijkl" "$11-$1-$10" }}`,
	`{{ regexReplaceAll "(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)(.)" .app "${11}|$10|$x" }}`,
	`{{ regexReplaceAll "(?i)(A)(b)(c)(d)(e)(f)(g)(h)(i)(j)(?P<k>k)" "ABCDEFGHIJK" "${k}$1" }}`,
	`{{ duration .dur }}|{{ duration_seconds .dur }}`,
}

// templateOracleRefused are templates the lowering must refuse.
var templateOracleRefused = []string{
	`{{ . }}`,
	`{{ range $i, $v := .x }}{{ end }}`,
	`{{ fromJson .x }}`,
	`{{ now }}`,
	`{{ addf 1 2 }}`,
	`{{ toDateInZone "2006" "America/New_York" .x }}`,
	`{{ eq (toDate "2006 MST" .x) (toDate "2006 MST" .x) }}`,
	`{{ (__timestamp__).Sub __timestamp__ }}`,
	`{{ (__timestamp__).Location }}`,
	`{{ default nil .app }}`,
	`{{ printf "%.2f" 1.5 }}`,
	`{{ printf "%e" 1.5 }}`,
	`{{ regexReplaceAll "a*" .x "y" }}`,
	`{{ count "a?" .x }}`,
	`{{ regexReplaceAll "(a)(b)(c)(d)(e)(f)(g)(h)(i)(j)" .x "$1$2$3$4$5$6$7$8$9$10" }}`,
	`{{ date "2006" .x }}`,
	`{{ $x := 1 }}{{ if .x }}{{ $x = "a" }}{{ end }}{{ $x }}`,
}

// templateOracleSettings are the query settings the oracle evaluates
// under: precise float parsing, ClickHouse's default from 26.7, which is
// what makes a string parsed as a float64 Go's correctly rounded value.
const templateOracleSettings = " SETTINGS precise_float_parsing = 1"

func TestTemplateMatchesReferenceLineFormat(t *testing.T) {
	// The reference's local zone is UTC, as its images run; a zone of its
	// own (rather than time.UTC itself) keeps time.Local a location
	// distinct from time.UTC, as it is there.
	time.Local = time.FixedZone("UTC", 0)

	db := openTemplateOracleDB(t)
	row := templateOracleRowRefs()

	for _, tmpl := range templateOracleSupported {
		t.Run(tmpl, func(t *testing.T) {
			for _, kind := range []templateKind{{name: "line"}, {name: "label", label: "dst"}} {
				got := renderTemplateRows(t, db, kind, tmpl, row)
				for idx, r := range templateOracleRows {
					want := referenceTemplate(t, kind, tmpl, r)
					if got[idx] != want {
						t.Errorf("%s row %d:\nclickhouse %+v\nreference  %+v", kind.name, idx, got[idx], want)
					}
				}
			}
		})
	}

	for _, tmpl := range templateOracleRefused {
		t.Run("refused/"+tmpl, func(t *testing.T) {
			_, _, err := compileTemplate(templateKind{name: "line"}, tmpl, row)
			var te *TemplateError
			if !errors.As(err, &te) {
				t.Fatalf("compile accepted a construct it cannot reproduce (err %v)", err)
			}
		})
	}
}

// templateOutcome is what a template does to one row: the text it renders
// when it executes, or the execution error it fails with.
type templateOutcome struct {
	value, failure string
}

func openTemplateOracleDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("CREATE TABLE tpl_rows (idx UInt32, labels Map(String, String), line String, ts DateTime64(9)) ENGINE = Memory"); err != nil {
		t.Fatalf("create: %v", err)
	}
	for i, r := range templateOracleRows {
		keys := make([]string, 0, len(r.labels))
		for k := range r.labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		mapArgs := []any{}
		var mapSQL strings.Builder
		mapSQL.WriteString("map(")
		for j, k := range keys {
			if j > 0 {
				mapSQL.WriteString(", ")
			}
			mapSQL.WriteString("?, ?")
			mapArgs = append(mapArgs, k, r.labels[k])
		}
		mapSQL.WriteString(")")
		args := append([]any{i}, mapArgs...)
		args = append(args, r.line, r.ts)
		if _, err := db.Exec("INSERT INTO tpl_rows SELECT ?, "+mapSQL.String()+", ?, fromUnixTimestamp64Nano(toInt64(?))", args...); err != nil {
			t.Fatalf("seed row %d: %v", i, err)
		}
	}
	return db
}

func templateOracleRowRefs() templateRow {
	return templateRow{
		field: func(name string) chplan.Expr {
			return &chplan.MapAccess{Map: &chplan.ColumnRef{Name: "labels"}, Key: &chplan.LitString{V: name}}
		},
		line: &chplan.ColumnRef{Name: "line"},
		ts:   &chplan.ColumnRef{Name: "ts"},
	}
}

// renderTemplateRows evaluates the lowered template over every row.
func renderTemplateRows(t *testing.T, db *sql.DB, kind templateKind, tmpl string, row templateRow) []templateOutcome {
	t.Helper()
	value, failure, err := compileTemplate(kind, tmpl, row)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if failure == nil {
		failure = &chplan.LitString{V: ""}
	}
	b := chsql.NewBuilder()
	if err := b.Expr(value); err != nil {
		t.Fatalf("emit: %v", err)
	}
	valueSQL, valueArgs, err := b.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	fb := chsql.NewBuilder()
	if err := fb.Expr(failure); err != nil {
		t.Fatalf("emit failure: %v", err)
	}
	failureSQL, failureArgs, err := fb.Build()
	if err != nil {
		t.Fatalf("build failure: %v", err)
	}
	q := inlineOracleArgs(t, "SELECT idx, "+valueSQL+", "+failureSQL+" FROM tpl_rows ORDER BY idx", append(valueArgs, failureArgs...)) +
		templateOracleSettings
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("query: %v\nsql: %s", err, q)
	}
	defer func() { _ = rows.Close() }()
	out := make([]templateOutcome, len(templateOracleRows))
	for rows.Next() {
		var idx int
		var o templateOutcome
		if err := rows.Scan(&idx, &o.value, &o.failure); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if o.failure != "" {
			o.value = ""
		}
		out[idx] = o
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// inlineOracleArgs writes each bound argument into the SQL as a
// ClickHouse literal. The chdb driver's own binding neither escapes a
// backslash in a string argument nor keeps a `\u` sequence in one as
// written.
func inlineOracleArgs(t *testing.T, q string, args []any) string {
	t.Helper()
	var b strings.Builder
	next := 0
	inQuote := false
	for i := 0; i < len(q); i++ {
		ch := q[i]
		switch {
		case inQuote && ch == '\\' && i+1 < len(q):
			b.WriteByte(ch)
			i++
			b.WriteByte(q[i])
			continue
		case ch == '\'':
			inQuote = !inQuote
		case ch == '?' && !inQuote:
			if next >= len(args) {
				t.Fatalf("more placeholders than arguments in %s", q)
			}
			b.WriteString(oracleLiteral(t, args[next]))
			next++
			continue
		}
		b.WriteByte(ch)
	}
	if next != len(args) {
		t.Fatalf("%d arguments for %d placeholders", len(args), next)
	}
	return b.String()
}

func oracleLiteral(t *testing.T, v any) string {
	t.Helper()
	switch v := v.(type) {
	case string:
		var b strings.Builder
		b.WriteByte('\'')
		for i := 0; i < len(v); i++ {
			switch c := v[i]; {
			case c == '\\' || c == '\'':
				b.WriteByte('\\')
				b.WriteByte(c)
			case c < ' ' || c == 0x7f:
				fmt.Fprintf(&b, `\x%02X`, c)
			default:
				b.WriteByte(c)
			}
		}
		b.WriteByte('\'')
		return b.String()
	case bool:
		return strconv.FormatBool(v)
	case float64:
		switch {
		case math.IsNaN(v):
			return "nan"
		case math.IsInf(v, 1):
			return "inf"
		case math.IsInf(v, -1):
			return "-inf"
		}
		return "toFloat64('" + strconv.FormatFloat(v, 'g', -1, 64) + "')"
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(v)
	}
	t.Fatalf("argument %v of type %T has no literal", v, v)
	return ""
}

// referenceTemplate runs the template through the reference engine's own
// `| line_format` or `| label_format` stage over one row.
func referenceTemplate(t *testing.T, kind templateKind, tmpl string, r templateOracleRow) templateOutcome {
	t.Helper()
	stage := fmt.Sprintf("line_format `%s`", tmpl)
	if kind.label != "" {
		stage = fmt.Sprintf("label_format %s=`%s`", kind.label, tmpl)
	}
	q := fmt.Sprintf("{__oracle__=\"x\"} | %s", stage)
	expr, err := lokisyntax.ParseLogSelector(q, true)
	if err != nil {
		t.Fatalf("reference parse %q: %v", q, err)
	}
	p, err := expr.Pipeline()
	if err != nil {
		t.Fatalf("reference pipeline %q: %v", q, err)
	}
	lbls := map[string]string{"__oracle__": "x"}
	maps.Copy(lbls, r.labels)
	sp := p.ForStream(labels.FromMap(lbls))
	line, res, ok := sp.ProcessString(r.ts, r.line, labels.EmptyLabels())
	if !ok {
		t.Fatalf("reference dropped the row")
	}
	if e := res.Labels().Get("__error__"); e != "" {
		if e != templateFormatErr {
			t.Fatalf("reference failed with %q", e)
		}
		return templateOutcome{failure: res.Labels().Get("__error_details__")}
	}
	if kind.label != "" {
		return templateOutcome{value: res.Labels().Get(kind.label)}
	}
	return templateOutcome{value: line}
}
