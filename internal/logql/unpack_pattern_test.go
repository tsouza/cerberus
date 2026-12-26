package logql_test

import (
	"context"
	"strings"
	"testing"

	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/logql"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestLowerUnpack_FiltersResolveAgainstExtractedLabels pins the other
// half of the `| unpack` contract: because the stage's extraction is
// modelled in SQL, a label filter that follows it — including one on
// the `__error__` family, which only exists as unpack's own marker —
// lowers to a predicate over the extracted map rather than surviving
// into a Go pass or silently pushing at the wrong columns.
//
// The assertion is that the SQL DIFFERS from the same query without the
// filter. A filter that resolved against columns unpack never writes
// would collapse back to the unfiltered SQL (`__error__=""` matching
// every row), which is exactly the #1611 shape.
func TestLowerUnpack_FiltersResolveAgainstExtractedLabels(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	unfiltered := emitSQL(t, `{job="api"} | unpack`, s)
	cases := []string{
		`{job="api"} | unpack | level="error"`,
		`{job="api"} | unpack | __error__=""`,
		`{job="api"} | unpack | __error__="JSONParserErr"`,
	}
	for _, q := range cases {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			got := emitSQL(t, q, s)
			if got == unfiltered {
				t.Errorf("filter after `| unpack` produced no SQL predicate\nwith filter: %s\nunfiltered:  %s", got, unfiltered)
			}
		})
	}
}

// TestLowerUnpackPattern_AcceptsAllParsers pins that `| json`, `| logfmt`,
// `| regexp` are lowered alongside `| unpack` / `| pattern`. Used to
// pin rejection of the json / regexp shapes; both are now supported.
func TestLowerUnpackPattern_AcceptsAllParsers(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	cases := []string{
		`{job="api"} | json`,
		`{job="api"} | logfmt`,
		`{job="api"} | regexp "(?P<status>\\d+)"`,
	}
	for _, q := range cases {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			expr, err := syntax.ParseExpr(q)
			if err != nil {
				t.Fatalf("ParseExpr: %v", err)
			}
			if _, err := logql.Lower(context.Background(), expr, s); err != nil {
				t.Errorf("expected Lower(%q) to succeed; got %v", q, err)
			}
		})
	}
}

// TestParserMalformedPattern — Loki's upstream parser is responsible
// for rejecting malformed patterns (it panics inside ParseExpr with a
// ParseError). Cerberus relies on that; the test pins the contract so
// we notice if upstream relaxes it.
func TestParserMalformedPattern(t *testing.T) {
	t.Parallel()

	// `bar` has no captures — invalid pattern per Loki's own rules.
	_, err := syntax.ParseExpr(`{job="api"} | pattern "bar"`)
	if err == nil {
		t.Fatalf("expected ParseExpr to reject `| pattern \"bar\"`; got nil error")
	}
	if !strings.Contains(err.Error(), "pattern") {
		t.Errorf("error message should mention `pattern`; got: %v", err)
	}
}

func emitSQL(t *testing.T, q string, s schema.Logs) string {
	t.Helper()
	expr, err := syntax.ParseExpr(q)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", q, err)
	}
	plan, err := logql.Lower(context.Background(), expr, s)
	if err != nil {
		t.Fatalf("Lower(%q): %v", q, err)
	}
	sqlStr, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit(%q): %v", q, err)
	}
	return sqlStr
}

// emitSelectionSQL lowers q and emits the rows its log query selects:
// the plan below the Project layers on top of it — the output projection
// and the per-row values only that projection reads — so a stage that
// changes only a returned line or label set leaves it unchanged.
func emitSelectionSQL(t *testing.T, q string, s schema.Logs) string {
	t.Helper()
	expr, err := syntax.ParseExpr(q)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", q, err)
	}
	plan, err := logql.Lower(context.Background(), expr, s)
	if err != nil {
		t.Fatalf("Lower(%q): %v", q, err)
	}
	for {
		p, ok := plan.(*chplan.Project)
		if !ok {
			break
		}
		plan = p.Input
	}
	sqlStr, _, err := chsql.Emit(context.Background(), plan)
	if err != nil {
		t.Fatalf("Emit(%q): %v", q, err)
	}
	return sqlStr
}
