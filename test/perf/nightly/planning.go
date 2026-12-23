// planning.go — the dense native-histogram dashboard's planning ceilings: what
// ClickHouse spends per planning phase on each panel, read from the per-phase
// ProfileEvents, and the committed bound each phase is held under.
//
// Untagged, like baseline.go, so the derivation and the comparison are
// asserted by the unit lane; TestNativeDashboardRealCH measures.
package nightly

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/tsouza/cerberus/internal/chopt"
)

// PlanningPhases are the ProfileEvents ClickHouse charges a statement's
// planning to, one per phase, each in microseconds of wall time.
var PlanningPhases = []string{
	"QueryParseMicroseconds",
	"QueryAnalysisMicroseconds",
	"QueryPlanBuildMicroseconds",
	"QueryPipelineBuildMicroseconds",
}

// planningPhasesSince is the first release line that records PlanningPhases.
var planningPhasesSince = chopt.Version{Major: 26, Minor: 7}

// planningHeadroom multiplies the highest time any calibration runner
// measured for a phase into its ceiling. GitHub's hosted runners are not one
// CPU model: the first calibration's four runs differ by up to 1.8x on the
// same phase, so a ceiling has to clear a slower machine than it drew. The
// planning regression the check exists for (#4927) multiplied the analysis
// time of the dashboard's instant panels by more than six.
const planningHeadroom = 2

// planningBaselinePath is the committed ceiling file.
const planningBaselinePath = "../planning-baseline.json"

// planningRoundsEnv names the file a run writes its measurements to.
const planningRoundsEnv = "NATIVE_DASHBOARD_PLANNING_ROUNDS"

// planningRun is one run's measurements on one server: per dashboard panel
// and phase, the lowest time over the panel's repeats.
type planningRun struct {
	ClickHouse string                       `json:"clickhouse"`
	Runner     string                       `json:"runner"`
	Panels     map[string]map[string]uint64 `json:"panels"`
}

// planningBound is one phase's committed bound: the highest of the
// calibration runs' times, and the ceiling derived from it.
type planningBound struct {
	MaxMicros     uint64 `json:"max_us"`
	CeilingMicros uint64 `json:"ceiling_us"`
}

// planningBaseline is the ceilings of one ClickHouse release line, per panel
// and phase.
type planningBaseline struct {
	ClickHouse string                              `json:"clickhouse"`
	Panels     map[string]map[string]planningBound `json:"panels"`
}

// validate refuses a run that names no server or runner, or lacks a time for
// any phase of a panel.
func (r planningRun) validate() error {
	if r.ClickHouse == "" || r.Runner == "" || len(r.Panels) == 0 {
		return errors.New("a planning run names no ClickHouse release line, no runner or no panel")
	}
	for panel, phases := range r.Panels {
		for _, phase := range PlanningPhases {
			if phases[phase] == 0 {
				return fmt.Errorf("runner %s: %s: ClickHouse %s recorded no %s", r.Runner, panel, r.ClickHouse, phase)
			}
		}
	}
	return nil
}

// derivePlanningBaseline is the ceilings runs give: every phase's highest
// time times planningHeadroom. It takes nightlyCalibrationRunners distinct
// runners, all on one release line and over the same panels.
func derivePlanningBaseline(runs []planningRun) (planningBaseline, error) {
	runners := map[string]bool{}
	for _, run := range runs {
		if err := run.validate(); err != nil {
			return planningBaseline{}, err
		}
		if run.ClickHouse != runs[0].ClickHouse {
			return planningBaseline{}, fmt.Errorf("the runs measured different ClickHouse lines, %s and %s", runs[0].ClickHouse, run.ClickHouse)
		}
		if !slices.Equal(slices.Sorted(maps.Keys(run.Panels)), slices.Sorted(maps.Keys(runs[0].Panels))) {
			return planningBaseline{}, fmt.Errorf("runners %s and %s measured different panels", runs[0].Runner, run.Runner)
		}
		runners[run.Runner] = true
	}
	if len(runners) < nightlyCalibrationRunners {
		return planningBaseline{}, fmt.Errorf("%d distinct runners measured the panels, want at least %d", len(runners), nightlyCalibrationRunners)
	}
	b := planningBaseline{ClickHouse: runs[0].ClickHouse, Panels: map[string]map[string]planningBound{}}
	for panel := range runs[0].Panels {
		b.Panels[panel] = map[string]planningBound{}
		for _, phase := range PlanningPhases {
			var highest uint64
			for _, run := range runs {
				highest = max(highest, run.Panels[panel][phase])
			}
			b.Panels[panel][phase] = planningBound{MaxMicros: highest, CeilingMicros: planningHeadroom * highest}
		}
	}
	return b, nil
}

// violations is every way run breaks b: a phase over its ceiling, a phase or
// panel with no ceiling, a phase the server recorded no time for, and a
// server of another release line, whose times b does not bound.
func (b planningBaseline) violations(run planningRun) []string {
	if err := run.validate(); err != nil {
		return []string{err.Error()}
	}
	if run.ClickHouse != b.ClickHouse {
		return []string{fmt.Sprintf("the ceilings were calibrated on ClickHouse %s, not %s", b.ClickHouse, run.ClickHouse)}
	}
	var out []string
	for _, panel := range slices.Sorted(maps.Keys(run.Panels)) {
		for _, phase := range PlanningPhases {
			bound, ok := b.Panels[panel][phase]
			measured := run.Panels[panel][phase]
			switch {
			case !ok:
				out = append(out, fmt.Sprintf("%s: %s has no committed ceiling", panel, phase))
			case measured > bound.CeilingMicros:
				out = append(out, fmt.Sprintf("%s: %s is %d, over its ceiling %d (calibrated at %d)",
					panel, phase, measured, bound.CeilingMicros, bound.MaxMicros))
			}
		}
	}
	return out
}

// CombinePlanningFiles derives the planning ceilings from the runs' files and
// writes them to outPath.
func CombinePlanningFiles(outPath string, runPaths []string) error {
	runs := make([]planningRun, len(runPaths))
	for i, path := range runPaths {
		if err := readJSON(path, &runs[i]); err != nil {
			return err
		}
	}
	b, err := derivePlanningBaseline(runs)
	if err != nil {
		return err
	}
	return writeJSON(outPath, b)
}

func readJSON(path string, into any) error {
	buf, err := os.ReadFile(path) //nolint:gosec // the committed ceilings, or a run's file named on the command line
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(buf, into); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	buf, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	if err := os.WriteFile(path, append(buf, '\n'), 0o600); err != nil { //nolint:gosec // the path the recipe or workflow names
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
