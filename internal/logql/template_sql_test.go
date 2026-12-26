package logql

import (
	"io"
	"strings"
	"testing"
	"text/template"

	"github.com/tsouza/cerberus/internal/chplan"
)

// templateSQL compiles src as a `| line_format` template over the labels
// map L and returns the emitted value and failure text, "" for a template
// that cannot fail.
func templateSQL(t *testing.T, src string) (value, failure string) {
	t.Helper()
	v, f, err := compileTemplate(templateKind{name: "line"}, src, templateRow{
		field: func(name string) chplan.Expr {
			return &chplan.MapAccess{Map: &chplan.ColumnRef{Name: "L"}, Key: lit(name)}
		},
		line: &chplan.ColumnRef{Name: "Body"},
		ts:   &chplan.ColumnRef{Name: "Timestamp"},
	})
	if err != nil {
		t.Fatalf("compile %s: %v", src, err)
	}
	if f != nil {
		failure = emittedSQL(t, f)
	}
	return emittedSQL(t, v), failure
}

// referenceTemplateError is the error text/template, which the reference
// engine executes a stage's template with, raises for src over labels.
func referenceTemplateError(t *testing.T, src string, labels map[string]string) string {
	t.Helper()
	tpl, err := template.New("line").Option("missingkey=zero").Funcs(template.FuncMap{
		"ToUpper": strings.ToUpper,
		"ToLower": strings.ToLower,
	}).Parse(src)
	if err != nil {
		t.Fatalf("parse %s: %v", src, err)
	}
	if err = tpl.Execute(io.Discard, labels); err == nil {
		t.Fatalf("the reference executes %s", src)
	}
	return err.Error()
}

// TestTemplateFailureTextIsTheReferences pins that a template the reference
// fails for every row fails with its text: a call with the wrong number of
// arguments, a label or a value given arguments, a field of a string, and
// an argument of the wrong type.
func TestTemplateFailureTextIsTheReferences(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`{{ printf }}`,
		`{{ printf 1 }}`,
		`{{ index }}`,
		`{{ not }}`,
		`{{ not .a .b }}`,
		`{{ .a | not .b }}`,
		`{{ ToUpper 1 }}`,
		`{{ ToUpper (ToLower 1) }}`,
		`{{ .a "x" }}`,
		`{{ "x" | .a }}`,
		`{{ .a.b }}`,
		`{{ .a.b "x" }}`,
		`{{ $.a.b }}`,
		`{{ $x := .a }}{{ $x.b }}`,
		`{{ $x := .a }}{{ $x "y" }}`,
		`{{ (ToUpper .a).b }}`,
		`{{ "x" 1 }}`,
		`{{ nil }}`,
		`{{ ToUpper nil }}`,
		`{{ .a }}{{ .b.c }}{{ .d.e }}`,
	} {
		t.Run(src, func(t *testing.T) {
			t.Parallel()
			_, failure := templateSQL(t, src)
			want := "'" + referenceTemplateError(t, src, map[string]string{"a": "1", "b": "2"}) + "'"
			if failure != want {
				t.Errorf("the failure is emitted as\n%s\nwant\n%s", failure, want)
			}
		})
	}
}

// TestTemplateFieldOfADotValueFailsWhereTheBodyRuns pins that a field read
// inside a `with` reads the value the `with` bound, not the row's labels.
func TestTemplateFieldOfADotValueFailsWhereTheBodyRuns(t *testing.T) {
	t.Parallel()
	const src = `{{ with .a }}{{ .b }}{{ end }}`
	value, failure := templateSQL(t, src)
	if strings.Contains(value, "`L`['b']") {
		t.Errorf("the template reads the label b: %s", value)
	}
	text := referenceTemplateError(t, src, map[string]string{"a": "1", "b": "2"})
	if want := "if((`L`['a'] != ''), '" + text + "', '')"; failure != want {
		t.Errorf("the failure is emitted as\n%s\nwant\n%s", failure, want)
	}
}

// TestTemplateValueSQL pins the expression a template that cannot fail
// renders to: what an action prints, what a declaration does not, and the
// arguments each function reads.
func TestTemplateValueSQL(t *testing.T) {
	t.Parallel()
	const a, b, c = "`L`['a']", "`L`['b']", "`L`['c']"
	for src, want := range map[string]string{
		``:                                      "''",
		`{{/* note */}}`:                        "''",
		`{{ define "x" }}y{{ end }}`:            "''",
		`x`:                                     "'x'",
		`{{ .a }}`:                              a,
		`{{ $x := .a }}{{ $x }}-{{ .b }}`:       "concat(" + a + ", '-', " + b + ")",
		`{{ $x := .a }}{{ $x = .b }}[{{ $x }}]`: "concat('[', " + b + ", ']')",
		// default renders its first given value when that is not empty,
		// whatever follows it.
		`{{ default "n/a" .a }}`:     "if((" + a + " != ''), " + a + ", 'n/a')",
		`{{ .a | default "n/a" }}`:   "if((" + a + " != ''), " + a + ", 'n/a')",
		`{{ default .b .a .c "d" }}`: "if((" + a + " != ''), " + a + ", " + b + ")",
		`{{ default "n/a" }}`:        "'n/a'",
		// and / or yield the argument that decides them.
		`{{ and .a .b }}`:                  "multiIf(not((" + a + " != '')), " + a + ", " + b + ")",
		`{{ or .a .b }}`:                   "multiIf(not(not((" + a + " != ''))), " + a + ", " + b + ")",
		`{{ and .a }}`:                     a,
		`{{ .c | or .a .b }}`:              "multiIf(not(not((" + a + " != ''))), " + a + ", not(not((" + b + " != ''))), " + b + ", " + c + ")",
		`{{ if .a }}x{{ else }}y{{ end }}`: "if((" + a + " != ''), 'x', 'y')",
	} {
		t.Run(src, func(t *testing.T) {
			t.Parallel()
			value, failure := templateSQL(t, src)
			if value != want {
				t.Errorf("the value is emitted as\n%s\nwant\n%s", value, want)
			}
			if failure != "" {
				t.Errorf("the template can fail with %s", failure)
			}
		})
	}
}

// TestTemplateNumberLiteralHasTheReferencesType pins the type of a number
// literal where no parameter decides it — a float only when written as one,
// which a hexadecimal or a character literal holding an `e` is not — by the
// type text/template gives it.
func TestTemplateNumberLiteralHasTheReferencesType(t *testing.T) {
	t.Parallel()
	for literal, value := range map[string]string{
		"0": "0", "7": "7", "-7": "-7", "1.5": "1.5", "1e3": "1000", "1E3": "1000",
		"0x1e": "30", "0X1E": "30", "0xf": "15", "0x1p4": "16", "0X1P4": "16", "0b11": "3", "07": "7", "-0x1e": "-30",
		"'e'": "101", "'.'": "46", "'x'": "120",
	} {
		t.Run(literal, func(t *testing.T) {
			t.Parallel()
			src := "{{ if " + literal + " }}x{{ end }}"
			var typ strings.Builder
			if err := template.Must(template.New("line").Parse(`{{ printf "%T" `+literal+` }}`)).Execute(&typ, nil); err != nil {
				t.Fatalf("the reference: %v", err)
			}
			// How the literal and the zero it is compared with are emitted.
			truth, ok := map[string]string{
				"int":     "toInt64(%s) != 0",
				"float64": "toFloat64(toFloat64(%s)) != toFloat64(0)",
			}[typ.String()]
			if !ok {
				t.Fatalf("the reference types %s as %s", literal, typ.String())
			}
			got, _ := templateSQL(t, src)
			if want := "if((" + strings.Replace(truth, "%s", value, 1) + "), 'x', '')"; got != want {
				t.Errorf("%s is emitted as %s, want %s", src, got, want)
			}
		})
	}
}

// TestLineFormatFailureKeepsTheLineAndMarksTheRow pins what a
// `| line_format` that can fail defines: the failure's text once, the line
// it leaves as it was where that text is not empty, and the reference's
// error labels there.
func TestLineFormatFailureKeepsTheLineAndMarksTheRow(t *testing.T) {
	t.Parallel()
	plan := logPlan(t, `{job="j"} | line_format "{{ if .a }}{{ .a.b }}{{ end }}"`, LowerOpts{})
	for alias, want := range map[string]string{
		"_logql_line_0":   "if((`_logql_labels_0_tplerr` = ''), if((if(mapContains(`LogAttributes`, 'a'), `LogAttributes`['a'], `ResourceAttributes`['a']) != ''), '', ''), `Body`)",
		"_logql_labels_0": "mapUpdate(`ResourceAttributes`, if((`_logql_labels_0_tplerr` = ''), map(), map('__error__', 'TemplateFormatErr', '__error_details__', `_logql_labels_0_tplerr`)))",
	} {
		if got := strings.ReplaceAll(emittedColumn(t, plan, alias), "has(`LogAttributes`.`keys`, 'a')", "mapContains(`LogAttributes`, 'a')"); got != want {
			t.Errorf("%s is\n%s\nwant\n%s", alias, got, want)
		}
	}
	if marked := emittedColumn(t, logPlan(t, `{job="j"} | line_format "{{ .a }}"`, LowerOpts{}), "_logql_labels_0"); marked != "" {
		t.Errorf("a template that cannot fail marks the labels: %s", marked)
	}
}

// TestTemplateReadsTheRowsDetectedLevel pins that a template and a rename
// read detected_level from the row's normalised level, which exists when it
// is not empty, rather than from the stored labels alone.
func TestTemplateReadsTheRowsDetectedLevel(t *testing.T) {
	t.Parallel()
	const level = "`_logql_detected_level`"
	if got := emittedColumn(t, logPlan(t, `{job="j"} | line_format "[{{ .detected_level }}]"`, LowerOpts{}), "_logql_line_0"); got != "concat('[', "+level+", ']')" {
		t.Errorf("the line is %s, want the row's level between brackets", got)
	}
	renamed := emittedColumn(t, logPlan(t, `{job="j"} | label_format dst=detected_level`, LowerOpts{}), "_logql_labels_0")
	for _, want := range []string{"map('dst', " + level + ")", " OR (" + level + " != ''))"} {
		if !strings.Contains(renamed, want) {
			t.Errorf("the renamed labels %s do not contain %s", renamed, want)
		}
	}
	other := emittedColumn(t, logPlan(t, `{job="j"} | label_format dst=env`, LowerOpts{}), "_logql_labels_0")
	if strings.Contains(other, level) {
		t.Errorf("a rename of another label reads the row's level: %s", other)
	}
}
