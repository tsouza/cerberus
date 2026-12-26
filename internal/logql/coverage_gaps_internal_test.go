package logql

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/tsouza/cerberus/internal/api/httperr"
	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// =================================================================
// Lang — the engine adapter surface
// =================================================================

func TestLang_Name(t *testing.T) {
	l := &Lang{Schema: schema.DefaultOTelLogs()}
	if got := l.Name(); got != telemetry.QLLogQL {
		t.Fatalf("Name() = %q, want %q", got, telemetry.QLLogQL)
	}
}

func TestLang_Parse_LogStreamQuery(t *testing.T) {
	l := &Lang{Schema: schema.DefaultOTelLogs()}
	plan, meta, err := l.Parse(context.Background(), `{service_name="api"}`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if plan == nil {
		t.Fatal("Parse returned a nil plan")
	}
	if meta.IsMetric {
		t.Fatal("a stream selector must not classify as a metric query")
	}
	if meta.ResponseShape != "loki-streams" {
		t.Fatalf("ResponseShape = %q, want loki-streams", meta.ResponseShape)
	}
	if _, ok := meta.Extra["expr"]; !ok {
		t.Fatalf("Meta.Extra must carry the parsed expr, got %v", meta.Extra)
	}
}

func TestLang_Parse_MetricQuery(t *testing.T) {
	l := &Lang{Schema: schema.DefaultOTelLogs()}
	_, meta, err := l.Parse(context.Background(), `rate({service_name="api"}[5m])`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !meta.IsMetric {
		t.Fatal("rate(...) must classify as a metric query")
	}
	if meta.ResponseShape != "loki-matrix" {
		t.Fatalf("ResponseShape = %q, want loki-matrix", meta.ResponseShape)
	}
}

func TestLang_Parse_ParseFailureIsA400BadData(t *testing.T) {
	l := &Lang{Schema: schema.DefaultOTelLogs()}
	_, _, err := l.Parse(context.Background(), `{service_name=`)
	var he *httperr.Error
	if !errors.As(err, &he) {
		t.Fatalf("want *httperr.Error, got %#v", err)
	}
	if he.Status != http.StatusBadRequest || he.Kind != errBadData {
		t.Fatalf("parse failure mapped to %d/%s, want 400/%s", he.Status, he.Kind, errBadData)
	}
}

func TestLang_Parse_NormalisesDottedStreamSelectorKeys(t *testing.T) {
	// A Grafana Loki datasource sends `service.name`; the upstream grammar
	// rejects the dot, so Parse must rewrite it before parsing. Without the
	// normalisation this is a 400.
	l := &Lang{Schema: schema.DefaultOTelLogs()}
	if _, _, err := l.Parse(context.Background(), `{service.name="api"}`); err != nil {
		t.Fatalf("dotted selector must parse: %v", err)
	}
}

func TestNormalizeDottedLabels_RewritesOnlyTheSelectorKeys(t *testing.T) {
	got := NormalizeDottedLabels(`{service.name="a.b"}`)
	if !strings.Contains(got, `service_name=`) {
		t.Fatalf("key not normalised: %q", got)
	}
	if !strings.Contains(got, `"a.b"`) {
		t.Fatalf("the value must not be rewritten: %q", got)
	}
}

// =================================================================
// NormalizeDetectedLevel
// =================================================================

func TestNormalizeDetectedLevel(t *testing.T) {
	cases := map[string]string{
		"":            "unknown",
		"INFO":        "info",
		"Inf":         "info",
		"information": "info",
		"WRN":         "warn",
		"warning":     "warn",
		"ERR":         "error",
		"Error":       "error",
		"TRC":         "trace",
		"dbg":         "debug",
		"CRITICAL":    "critical",
		"Fatal":       "fatal",
		// An unknown variant falls through UNCHANGED, case and all —
		// upstream normalizeLogLevel matches with bytes.EqualFold but its
		// default branch is `return level`, "Return the original value if
		// it doesn't match any known level". The lowercase spelling of the
		// same word is listed beside it so a fix that lowercases only
		// SOME inputs cannot pass either.
		"NOTICE":    "NOTICE",
		"notice":    "notice",
		"Audit":     "Audit",
		"SEVERE":    "SEVERE",
		"Emergency": "Emergency",
		// A capital outside ASCII is no spelling of a variant: Go's
		// Unicode lowercasing maps U+0130 to `i`, ClickHouse's lower and
		// upstream's EqualFold do not.
		"İNFO":     "İNFO",
		"CRİTİCAL": "CRİTİCAL",
	}
	for in, want := range cases {
		if got := NormalizeDetectedLevel(in); got != want {
			t.Fatalf("NormalizeDetectedLevel(%q) = %q, want %q", in, got, want)
		}
	}
}

// =================================================================
// MatchesIPPattern — the Go-side twin of the SQL rendering
// =================================================================

// =================================================================
// SelectorPredicate — the /index/stats + /index/volume entry point
// =================================================================

func TestSelectorPredicate(t *testing.T) {
	s := schema.DefaultOTelLogs()

	if got := SelectorPredicate(nil, s); got != nil {
		t.Fatalf("no matchers must yield a nil predicate, got %#v", got)
	}

	one := SelectorPredicate([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "api"),
	}, s)
	b, ok := one.(*chplan.Binary)
	if !ok {
		t.Fatalf("single matcher lowered to %T, want *chplan.Binary", one)
	}
	if b.Op != chplan.OpEq {
		t.Fatalf("op = %v, want OpEq", b.Op)
	}
	if lit, ok := b.Right.(*chplan.LitString); !ok || lit.V != "api" {
		t.Fatalf("rhs = %#v, want LitString{api}", b.Right)
	}

	two := SelectorPredicate([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "api"),
		labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"),
	}, s)
	and, ok := two.(*chplan.Binary)
	if !ok || and.Op != chplan.OpAnd {
		t.Fatalf("two matchers must AND-fold, got %#v", two)
	}
	if !and.Left.Equal(one) {
		t.Fatalf("the AND's left arm must be the first matcher's predicate, got %#v", and.Left)
	}
}

// =================================================================
// FiltersErrorLabel — the dynamic-label gate shared with the HTTP layer
// =================================================================

// =================================================================
// Small mapping helpers
// =================================================================

func TestLabelFilterOp(t *testing.T) {
	want := map[syntax.LabelFilterType]chplan.BinaryOp{
		syntax.LabelFilterEqual:              chplan.OpEq,
		syntax.LabelFilterNotEqual:           chplan.OpNe,
		syntax.LabelFilterGreaterThan:        chplan.OpGt,
		syntax.LabelFilterGreaterThanOrEqual: chplan.OpGe,
		syntax.LabelFilterLesserThan:         chplan.OpLt,
		syntax.LabelFilterLesserThanOrEqual:  chplan.OpLe,
	}
	for in, exp := range want {
		if got := labelFilterOp(in); got != exp {
			t.Fatalf("labelFilterOp(%v) = %v, want %v", in, got, exp)
		}
	}
}

func TestLogqlBinaryOp(t *testing.T) {
	want := map[string]chplan.BinaryOp{
		syntax.OpTypeAdd:   chplan.OpAdd,
		syntax.OpTypeSub:   chplan.OpSub,
		syntax.OpTypeMul:   chplan.OpMul,
		syntax.OpTypeDiv:   chplan.OpDiv,
		syntax.OpTypeMod:   chplan.OpMod,
		syntax.OpTypePow:   chplan.OpPow,
		syntax.OpTypeCmpEQ: chplan.OpEq,
		syntax.OpTypeNEQ:   chplan.OpNe,
		syntax.OpTypeLT:    chplan.OpLt,
		syntax.OpTypeLTE:   chplan.OpLe,
		syntax.OpTypeGT:    chplan.OpGt,
		syntax.OpTypeGTE:   chplan.OpGe,
	}
	for in, exp := range want {
		got, err := logqlBinaryOp(in)
		if err != nil {
			t.Fatalf("logqlBinaryOp(%q): %v", in, err)
		}
		if got != exp {
			t.Fatalf("logqlBinaryOp(%q) = %v, want %v", in, got, exp)
		}
	}
	// The logical ops are routed to lowerVectorSetOp before this is called,
	// so reaching here with one is a genuine unknown-operator error.
	if _, err := logqlBinaryOp(syntax.OpTypeOr); err == nil {
		t.Fatal("a logical op must not resolve to a chplan binary op")
	}
}

func TestGateMark_GatesTheConditionAndKeepsTheDiagnostics(t *testing.T) {
	m := labelFilterMark{
		cond:    &chplan.ColumnRef{Name: "c"},
		kind:    "SampleExtractionErr",
		details: &chplan.LitString{V: "boom"},
	}
	gate := &chplan.ColumnRef{Name: "g"}

	out := gateMark(m, gate)
	if want := chplan.AllOf(gate, m.cond); !out.cond.Equal(want) {
		t.Fatalf("gateMark cond = %#v, want the gate then the original condition, %#v", out.cond, want)
	}
	if out.kind != m.kind || !out.details.Equal(m.details) {
		t.Fatalf("gateMark must carry kind/details through, got %q/%#v", out.kind, out.details)
	}
	// The input mark is left untouched — the caller may reuse it.
	if _, mutated := m.cond.(*chplan.Binary); mutated {
		t.Fatal("gateMark mutated its input mark")
	}
}

func TestJPToken_Text(t *testing.T) {
	cases := []struct {
		tok  jpToken
		want string
	}{
		{jpToken{kind: jpEOF}, "<eof>"},
		{jpToken{kind: jpField, str: "user"}, "user"},
		{jpToken{kind: jpString, str: "a.b"}, "a.b"},
		{jpToken{kind: jpIndex, idx: 12}, "12"},
		{jpToken{kind: jpDot}, "."},
		{jpToken{kind: jpLSB}, "["},
		{jpToken{kind: jpRSB}, "]"},
		{jpToken{kind: jpTokenKind(99)}, "?"},
	}
	for _, tc := range cases {
		if got := tc.tok.text(); got != tc.want {
			t.Fatalf("jpToken{kind:%v}.text() = %q, want %q", tc.tok.kind, got, tc.want)
		}
	}
}
