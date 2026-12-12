package promql

import (
	"context"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestScalarGuard_ConfirmReadsTheGuardsFrame pins that a guard's Confirm
// plan is moved into the frame its Plan reads: a query lowered in a shifted
// frame (an evaluation instant past the storage floor) must confirm a
// rejection on the instants it reads, or Confirm would scan outside the
// frame its Plan judged. Every scan of both plans carries the frame's
// non-zero shift.
func TestScalarGuard_ConfirmReadsTheGuardsFrame(t *testing.T) {
	t.Parallel()

	end := instantDomainNearFloor.Add(-6 * time.Minute)
	var guards []ScalarGuard
	expr := mustParseExperimental(t, `double_exponential_smoothing(m[5m], scalar(sum(m)), 0.5)`)
	if _, err := LowerAtRangeOpts(context.Background(), expr, schema.DefaultOTelMetrics(), end.Add(-time.Hour), end, time.Minute,
		LowerOpts{Guards: &guards}); err != nil {
		t.Fatal(err)
	}
	if len(guards) != 1 || guards[0].Confirm == nil {
		t.Fatalf("guards = %+v, want the computed smoothing factor's guard with a Confirm plan", guards)
	}
	for name, plan := range map[string]chplan.Node{"Plan": guards[0].Plan, "Confirm": guards[0].Confirm} {
		scans := 0
		chplan.WalkDeep(plan, func(n chplan.Node) bool {
			if sc, ok := n.(*chplan.Scan); ok && (sc.Table != "" || len(sc.UnionTables) > 0) {
				scans++
				if sc.TimeShiftMillis == 0 {
					t.Errorf("%s scan of %s%v reads unshifted, outside the guard's frame", name, sc.Table, sc.UnionTables)
				}
			}
			return true
		})
		if scans == 0 {
			t.Errorf("%s reads no table", name)
		}
	}
}

// TestScalarGuard_Plans pins the statements a guard runs: its Plan, then
// its Confirm plan when it has one, and never a nil one.
func TestScalarGuard_Plans(t *testing.T) {
	t.Parallel()

	plan, confirm := &chplan.OneRow{}, &chplan.OneRow{}
	if got := (ScalarGuard{Plan: plan}).plans(); len(got) != 1 || got[0] != plan {
		t.Errorf("plans() without Confirm = %v, want [Plan]", got)
	}
	if got := (ScalarGuard{Plan: plan, Confirm: confirm}).plans(); len(got) != 2 || got[0] != plan || got[1] != confirm {
		t.Errorf("plans() with Confirm = %v, want [Plan, Confirm]", got)
	}
}
