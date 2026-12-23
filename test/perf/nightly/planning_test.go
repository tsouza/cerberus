package nightly

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"
)

// planningRunOf is one runner's run of one panel with every phase at micros,
// except those over names.
func planningRunOf(runner string, micros uint64, over map[string]uint64) planningRun {
	phases := map[string]uint64{}
	for _, phase := range PlanningPhases {
		phases[phase] = micros
	}
	maps.Copy(phases, over)
	return planningRun{ClickHouse: "26.8", Runner: runner, Panels: map[string]map[string]uint64{"dense/instant": phases}}
}

func calibrationRuns() []planningRun {
	runs := make([]planningRun, nightlyCalibrationRunners)
	for i := range runs {
		runs[i] = planningRunOf(fmt.Sprintf("runner-%d", i), uint64(100+i), nil)
	}
	return runs
}

func TestDerivePlanningBaseline_CeilingIsHeadroomOverTheHighestRunner(t *testing.T) {
	b, err := derivePlanningBaseline(calibrationRuns())
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range PlanningPhases {
		if got, want := b.Panels["dense/instant"][phase], (planningBound{MaxMicros: 103, CeilingMicros: 206}); got != want {
			t.Errorf("%s: bound %+v, want %+v", phase, got, want)
		}
	}
}

func TestDerivePlanningBaseline_Refuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func([]planningRun) []planningRun
		want   string
	}{
		"too few runners":          {func(r []planningRun) []planningRun { return r[1:] }, "distinct runners"},
		"one runner counted twice": {func(r []planningRun) []planningRun { r[1].Runner = r[0].Runner; return r }, "distinct runners"},
		"two release lines":        {func(r []planningRun) []planningRun { r[1].ClickHouse = "26.9"; return r }, "different ClickHouse lines"},
		"a panel one runner lacks": {func(r []planningRun) []planningRun { r[1].Panels["x"] = r[1].Panels["dense/instant"]; return r }, "different panels"},
		"a phase with no time":     {func(r []planningRun) []planningRun { r[1].Panels["dense/instant"][PlanningPhases[1]] = 0; return r }, PlanningPhases[1]},
		"no run":                   {func([]planningRun) []planningRun { return nil }, "distinct runners"},
		"a file that is not a run": {func(r []planningRun) []planningRun { r[0] = planningRun{}; return r }, "names no"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := derivePlanningBaseline(tc.change(calibrationRuns())); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one naming %q", err, tc.want)
			}
		})
	}
}

func TestPlanningViolations(t *testing.T) {
	b, err := derivePlanningBaseline(calibrationRuns())
	if err != nil {
		t.Fatal(err)
	}
	ceiling := b.Panels["dense/instant"][PlanningPhases[0]].CeilingMicros
	if got := b.violations(planningRunOf("at the ceiling", ceiling, nil)); len(got) != 0 {
		t.Errorf("a run at every ceiling breaks %v", got)
	}
	// Each phase is bounded on its own: one over its ceiling, or one the
	// server recorded nothing for, is reported whatever the others measure.
	for _, phase := range PlanningPhases {
		for _, micros := range []uint64{ceiling + 1, 0} {
			got := b.violations(planningRunOf("r", 1, map[string]uint64{phase: micros}))
			if len(got) != 1 || !strings.Contains(got[0], phase) {
				t.Errorf("%s at %d: violations %v, want exactly one naming it", phase, micros, got)
			}
		}
	}
	otherLine := planningRunOf("r", 1, nil)
	otherLine.ClickHouse = "26.9"
	if got := b.violations(otherLine); len(got) != 1 || !strings.Contains(got[0], "calibrated on") {
		t.Errorf("another release line: violations %v, want one", got)
	}
	unbounded := planningRunOf("r", 1, nil)
	unbounded.Panels["new panel"] = unbounded.Panels["dense/instant"]
	if got := b.violations(unbounded); len(got) != len(PlanningPhases) {
		t.Errorf("a panel with no ceilings: violations %v, want one per phase", got)
	}
}

// TestPlanningBaseline_IsDerived pins that the committed ceilings are the
// derivation's output for the committed maxima, for every phase: a hand-edited
// ceiling, or a planningHeadroom change without a regeneration, fails here.
func TestPlanningBaseline_IsDerived(t *testing.T) {
	var b planningBaseline
	if err := readJSON(planningBaselinePath, &b); err != nil {
		t.Fatal(err)
	}
	if len(b.Panels) == 0 {
		t.Fatal("no panel has a ceiling")
	}
	for panel, bounds := range b.Panels {
		for _, phase := range PlanningPhases {
			if bound := bounds[phase]; bound.MaxMicros == 0 || bound.CeilingMicros != planningHeadroom*bound.MaxMicros {
				t.Errorf("%s: %s: bound %+v is not derived; run `just update-planning-baseline`", panel, phase, bound)
			}
		}
	}
}

func TestCombinePlanningFiles_WritesTheDerivedCeilings(t *testing.T) {
	dir := t.TempDir()
	runs := calibrationRuns()
	paths := make([]string, len(runs))
	for i, run := range runs {
		paths[i] = filepath.Join(dir, run.Runner+".json")
		if err := writeJSON(paths[i], run); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(dir, "out.json")
	if err := CombinePlanningFiles(out, paths); err != nil {
		t.Fatal(err)
	}
	var got planningBaseline
	if err := readJSON(out, &got); err != nil {
		t.Fatal(err)
	}
	if v := got.violations(planningRunOf("r", 103, nil)); got.ClickHouse != "26.8" || len(v) != 0 {
		t.Errorf("wrote %+v (violations %v)", got, v)
	}
	if err := CombinePlanningFiles(out, paths[1:]); err == nil {
		t.Error("too few runs wrote ceilings")
	}
}
