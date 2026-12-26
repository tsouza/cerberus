package logql

import (
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// parseProjectionExpr parses a LogQL selector for the projection tests
// and fails the test if the source doesn't parse.
func parseProjectionExpr(t *testing.T, q string) syntax.Expr {
	t.Helper()
	expr, err := syntax.ParseExpr(q)
	if err != nil {
		t.Fatalf("ParseExpr(%q): %v", q, err)
	}
	return expr
}

// TestSyntheticLevel_ProjectionOutcomes pins issue #1607:
// the synthesized `detected_level` is ordinary structured metadata in
// reference Loki, so a `| drop` / `| keep` stage projects it exactly
// like an indexed label. Cerberus splices it into the identity map
// AFTER [narrowIdentityByProjection] has filtered the real entries, so
// the projection has to ride on the VALUE — the enclosing
// `mapFilter((k, v) -> v != ”)` turns an empty value into an absent
// key.
//
// The three outcomes are structurally distinguishable, which is what
// this test asserts:
//
//   - nil          — removed on every row
//   - multiIf(...) — untouched (the raw [detectedLevelExpr] cascade)
//   - if(...)      — retained per row by a value matcher
//
// Pre-fix, every `| keep` / value-matcher case below returned the
// unconditional cascade: the old static gate only recognised a BARE
// `| drop detected_level` and a keep list that named the key, and it
// had no way to express a per-row decision at all.
func TestSyntheticLevel_ProjectionOutcomes(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()

	// outcome discriminates the three shapes without depending on the
	// (large) internals of the multiIf severity cascade.
	const (
		removed       = "removed"
		unconditional = "unconditional"
		conditional   = "conditional"
	)
	classify := func(t *testing.T, e chplan.Expr) string {
		t.Helper()
		if e == nil {
			return removed
		}
		fc, ok := e.(*chplan.FuncCall)
		if !ok {
			t.Fatalf("projected level -> %T, want *chplan.FuncCall or nil", e)
		}
		switch fc.Fn {
		case chplan.FnIf:
			if len(fc.Args) != 3 {
				t.Fatalf("if(...) has %d args, want 3", len(fc.Args))
			}
			empty, ok := fc.Args[2].(*chplan.LitString)
			if !ok || empty.V != "" {
				t.Errorf("if(...) else-branch = %#v, want LitString{\"\"} so the "+
					"enclosing mapFilter prunes the key", fc.Args[2])
			}
			return conditional
		case chplan.FnMultiIf:
			return unconditional
		default:
			t.Fatalf("projected level -> FuncCall %q, want if / multiIf", fc.Fn)
			return ""
		}
	}

	for _, tc := range []struct {
		query string
		want  string
		why   string
	}{
		{`{job="api"}`, unconditional, "no pipeline touches the label"},
		{`{job="api"} | logfmt`, unconditional, "a parser stage is not a projection stage"},
		{`{job="api"} | drop env`, unconditional, "an unrelated drop leaves the label alone"},
		{`{job="api"} | drop detected_level`, removed, "bare drop removes it on every row"},
		{`{job="api"} | drop env, detected_level`, removed, "a multi-name drop naming it removes it"},
		{`{job="api"} | drop env | drop detected_level`, removed, "a later stage still removes it"},
		{`{job="api"} | drop detected_level="info"`, conditional, "a value matcher decides per row"},
		{`{job="api"} | drop detected_level=~"e.+"`, conditional, "a regex value matcher decides per row"},
		{`{job="api"} | keep job`, removed, "a keep list that omits it drops it"},
		{`{job="api"} | keep job="api"`, removed, "a value-matched keep entry naming another label still omits it"},
		{`{job="api"} | keep job, detected_level`, unconditional, "a bare keep entry naming it retains it whole"},
		{`{job="api"} | keep detected_level="info"`, conditional, "a value-matched keep entry naming it decides per row"},
		{`{job="api"} | keep detected_level | drop detected_level`, removed, "the drop still runs after the keep"},
		{`{job="api"} | drop detected_level | keep detected_level`, removed, "an earlier bare drop wins outright"},
		{`{job="api"} | label_format detected_level="x"`, removed, "a stage that writes the label replaces the row's level"},
		{`{job="api"} | label_format lvl=detected_level`, removed, "a rename moves the label to its new name"},
		{`{job="api"} | label_format lvl="detected_level"`, unconditional, "a template's text names no label"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			got := classify(t, pipelineRowForTest(t, parseProjectionExpr(t, tc.query), s).synthetic.level.projected())
			if got != tc.want {
				t.Errorf("the level %q leaves = %s, want %s — %s", tc.query, got, tc.want, tc.why)
			}
		})
	}
}

// TestSyntheticLevel_MultipleKeepEntriesOr pins that two
// keep entries naming the level with different values compose as OR,
// not AND: `| keep detected_level="info", detected_level="warn"` keeps
// a row whose level is EITHER, and an AND fold would keep neither.
func TestSyntheticLevel_MultipleKeepEntriesOr(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	expr := parseProjectionExpr(t, `{job="api"} | keep detected_level="info", detected_level="warn"`)

	got, ok := pipelineRowForTest(t, expr, s).synthetic.level.projected().(*chplan.FuncCall)
	if !ok || got.Fn != chplan.FnIf {
		t.Fatalf("projected level -> %#v, want an if(...) FuncCall", got)
	}
	pred, ok := got.Args[0].(*chplan.Binary)
	if !ok {
		t.Fatalf("if(...) predicate = %T, want *chplan.Binary", got.Args[0])
	}
	if pred.Op != chplan.OpOr {
		t.Errorf("if(...) predicate op = %v, want OpOr — two keep entries are alternatives, "+
			"and an AND fold would drop the label on every row", pred.Op)
	}
}

// TestSyntheticLevel_TwoDropMatchersAnd is the complement:
// two `| drop` value matchers each REMOVE a row's label, so the
// survival predicate is the conjunction of both negations. An OR fold
// would keep the label on rows the first matcher already removed it
// from.
func TestSyntheticLevel_TwoDropMatchersAnd(t *testing.T) {
	t.Parallel()

	s := schema.DefaultOTelLogs()
	expr := parseProjectionExpr(t, `{job="api"} | drop detected_level="info", detected_level="warn"`)

	got, ok := pipelineRowForTest(t, expr, s).synthetic.level.projected().(*chplan.FuncCall)
	if !ok || got.Fn != chplan.FnIf {
		t.Fatalf("projected level -> %#v, want an if(...) FuncCall", got)
	}
	pred, ok := got.Args[0].(*chplan.Binary)
	if !ok {
		t.Fatalf("if(...) predicate = %T, want *chplan.Binary", got.Args[0])
	}
	if pred.Op != chplan.OpAnd {
		t.Errorf("if(...) predicate op = %v, want OpAnd — a row survives only if NEITHER "+
			"matcher removed the label", pred.Op)
	}
}

// TestSyntheticLabel_EmptyKeepIsIdentity mirrors
// [TestNarrowIdentityByProjection_EmptyKeepIsIdentity] for the
// synthetic-key half: a zero-entry `| keep` keeps EVERYTHING. The
// grammar has no source spelling for it, so the stage's entries are given
// directly. The inverted reading would delete the level from every
// series.
func TestSyntheticLabel_EmptyKeepIsIdentity(t *testing.T) {
	t.Parallel()

	value := &chplan.LitString{V: "sentinel"}
	got := syntheticLabel{name: DetectedLevelLabel, value: value}.keep(nil)
	if !got.asDerived() || !got.projected().Equal(value) {
		t.Errorf("empty keep list changed the label to %#v; want it untouched", got)
	}
}

// TestSyntheticLabel_FreshValuePerUse pins that a conditional outcome, which
// puts the value in both the predicate and the retained branch, does not
// alias one plan node into two live positions, which is exactly what the
// chplan tree forbids.
func TestSyntheticLabel_FreshValuePerUse(t *testing.T) {
	t.Parallel()

	stage := parseProjectionExpr(t, `{job="api"} | drop detected_level="info"`).(*syntax.PipelineExpr).MultiStages[0]
	label := syntheticLabel{name: DetectedLevelLabel, value: &chplan.LitString{V: "v"}}
	got := label.drop(stage.(*syntax.DropLabelsExpr).Matchers()).projected()
	fc, ok := got.(*chplan.FuncCall)
	if !ok || fc.Fn != chplan.FnIf {
		t.Fatalf("projected -> %#v, want an if(...) FuncCall", got)
	}
	not, ok := fc.Args[0].(*chplan.FuncCall)
	if !ok || not.Fn != chplan.FnNot {
		t.Fatalf("if(...) predicate = %#v, want not(...)", fc.Args[0])
	}
	cmp, ok := not.Args[0].(*chplan.Binary)
	if !ok {
		t.Fatalf("not(...) operand = %T, want *chplan.Binary", not.Args[0])
	}
	if cmp.Left == fc.Args[1] {
		t.Error("the predicate's value node is the SAME pointer as the retained branch's")
	}
}

// TestLevelAwareRangeGroupKey_RemovedLevelCollapsesToEmpty pins the
// grouping half of #1607: `by (detected_level)` after a stage that
// removed the label groups on the empty string, the same collapse
// reference Loki produces once its LabelsBuilder no longer carries the
// label — NOT on the raw severity cascade, which would resurrect a
// dimension the pipeline deleted.
func TestLevelAwareRangeGroupKey_RemovedLevelCollapsesToEmpty(t *testing.T) {
	t.Parallel()

	row := pipelineRowForTest(t, parseProjectionExpr(t, `{job="api"} | drop detected_level`), schema.DefaultOTelLogs())
	for _, label := range []string{"detected_level", "level"} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			got := levelAwareRangeGroupKey(label, row)
			lit, ok := got.(*chplan.LitString)
			if !ok {
				t.Fatalf("levelAwareRangeGroupKey(%q, no level) -> %T, want *chplan.LitString", label, got)
			}
			if lit.V != "" {
				t.Errorf("group key = %q, want the empty string", lit.V)
			}
		})
	}
}

// TestLevelAwareRangeGroupKey_UsesProjectedValue pins that the grouping
// key is the PROJECTED level value, not a freshly derived cascade: a
// `| drop detected_level="info"` before `by (level)` must group the
// "info" rows under the empty string like every other removed label.
func TestLevelAwareRangeGroupKey_UsesProjectedValue(t *testing.T) {
	t.Parallel()

	row := pipelineRowForTest(t, parseProjectionExpr(t, `{job="api"} | drop detected_level="info"`), schema.DefaultOTelLogs())
	want := row.synthetic.level.projected()
	if got := levelAwareRangeGroupKey("level", row); !got.Equal(want) {
		t.Errorf("levelAwareRangeGroupKey -> %#v, want the projected value %#v", got, want)
	}
}
