package latencygate

import (
	"strings"
	"testing"

	traceqlast "github.com/tsouza/cerberus/internal/traceql/ast"
)

func TestIsolatePromQL_EverySelectorReadsItsFixture(t *testing.T) {
	got, err := isolatePromQL(`sum(rate(a{job="x"}[5m])) / on() group_left b`, "f7")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(got, FixtureLabel+`="f7"`); n != 2 {
		t.Fatalf("%s: %d selectors carry the fixture label, want 2", got, n)
	}
}

func TestIsolateLogQL_EveryStreamSelectorReadsItsFixture(t *testing.T) {
	got, err := isolateLogQL(`sum(count_over_time({app="a"} |= "{not a selector}" [5m])) / count_over_time({app="b"}[5m])`, "f3")
	if err != nil {
		t.Fatal(err)
	}
	want := `sum(count_over_time({gate_fixture="f3", app="a"} |= "{not a selector}" [5m])) / count_over_time({gate_fixture="f3", app="b"}[5m])`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestIsolateTraceQL(t *testing.T) {
	for _, c := range []struct{ query, want string }{
		{`{ span.a = "}" }`, `{ ( span.a = "}" ) && resource.gate_fixture = "f1" }`},
		{`{}`, `{ resource.gate_fixture = "f1" }`},
		{`{ .a = 1 } >> { .b = 2 }`, `{ ( .a = 1 ) && resource.gate_fixture = "f1" } >> { ( .b = 2 ) && resource.gate_fixture = "f1" }`},
	} {
		got, err := isolateTraceQL(c.query, "f1")
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		if got != c.want {
			t.Errorf("%s:\ngot  %s\nwant %s", c.query, got, c.want)
		}
	}
}

func TestRewriteBraces_UnbalancedIsAnError(t *testing.T) {
	for _, q := range []string{`{a="b"`, `a="b"}`, `{a="b}`} {
		if _, err := rewriteBraces(q, func(s string) string { return s }); err == nil {
			t.Errorf("%s: accepted", q)
		}
	}
}

// TestIsolateTraceQL_ShiftsATokenOffTheScannerBoundary pins the #4913
// workaround: a query whose attribute token straddles byte 1024 is
// requested with the leading spaces that make it parse.
func TestIsolateTraceQL_ShiftsATokenOffTheScannerBoundary(t *testing.T) {
	parsedAll := true
	for n := 960; n < 1030; n++ {
		query := "{" + strings.Repeat(" ", n) + `span.a_b = "x" }`
		got, err := isolateTraceQL(query, "f1")
		if err != nil {
			t.Fatalf("padding %d: %v", n, err)
		}
		if _, err := traceqlast.Parse(got); err != nil {
			t.Errorf("padding %d: the request %q does not parse: %v", n, got, err)
			parsedAll = false
		}
	}
	if !parsedAll {
		t.FailNow()
	}
}
