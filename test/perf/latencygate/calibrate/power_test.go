package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/test/perf/latencygate"
)

// TestRenderPower_SummarisesEachLineAndMetricAndNamesTheUnguarded pins the
// power report: one summary row per line and metric, each line's CPU before
// its memory, counting the shape metrics that catch each size, and one list
// per line and metric of those that do not catch guardedSize, a metric that
// catches nothing on the ladder included.
func TestRenderPower_SummarisesEachLineAndMetricAndNamesTheUnguarded(t *testing.T) {
	bars := latencygate.NoiseBars{Runs: []string{"1", "2"}, Margin: 2}
	shapes := []latencygate.ShapePower{
		{Line: "26.3", Shape: "promql/a", Metric: latencygate.MetricCPU, Detectable: 0.1},
		{Line: "26.3", Shape: "promql/a", Metric: latencygate.MetricMemory, Detectable: 0.05},
		{Line: "26.3", Shape: "promql/b", Metric: latencygate.MetricCPU, Detectable: 0.75},
		{Line: "26.3", Shape: "promql/b", Metric: latencygate.MetricMemory, Detectable: 0.5},
		{Line: "26.8", Shape: "promql/a", Metric: latencygate.MetricCPU, Detectable: 0},
		{Line: "26.8", Shape: "promql/a", Metric: latencygate.MetricMemory, Detectable: 0.2},
	}
	got := renderPower(bars, shapes)
	for _, want := range []string{
		"noise bars (`test/perf/latencygate/noise_bars.json`, margin 2)",
		"in at least 90% of the shape's calibration runs",
		"Calibration runs: 1, 2.",
		"| ClickHouse | Metric      | Shapes | Catch +10% | Catch +20% | Catch +50% | Catch +100% | Unguarded |",
		"| 26.3       | CPU         |      2 |          1 |          1 |          1 |           2 |         1 |",
		"| 26.3       | peak memory |      2 |          1 |          1 |          2 |           2 |         0 |",
		"| 26.8       | CPU         |      1 |          0 |          0 |          0 |           0 |         1 |",
		"### ClickHouse 26.3, CPU\n\n- `promql/b`: catches +75%\n",
		"### ClickHouse 26.8, CPU\n\n- `promql/a`: catches nothing up to +500%\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("power report lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "peak memory\n\n- ") {
		t.Errorf("a line whose memory is guarded everywhere has an unguarded memory list:\n%s", got)
	}
	// The summary rows come line by line, CPU before memory.
	order := []string{"| 26.3       | CPU", "| 26.3       | peak memory", "| 26.8       | CPU", "| 26.8       | peak memory"}
	last := -1
	for _, row := range order {
		at := strings.Index(got, row)
		if at <= last {
			t.Fatalf("summary row %q at %d, not after the previous one (%d):\n%s", row, at, last, got)
		}
		last = at
	}
}

func TestGuarded_IsCatchingTheGuardedSizeOrLess(t *testing.T) {
	for _, c := range []struct {
		detectable float64
		want       bool
	}{{0.05, true}, {guardedSize, true}, {guardedSize + 0.05, false}, {0, false}} {
		if got := guarded(latencygate.ShapePower{Detectable: c.detectable}); got != c.want {
			t.Errorf("detectable %v: guarded %v, want %v", c.detectable, got, c.want)
		}
	}
}

func TestTrimFloat(t *testing.T) {
	for in, want := range map[float64]string{2: "2", 1.25: "1.25", 75: "75", 0.5: "0.5", 12.3456: "12.35"} {
		if got := trimFloat(in); got != want {
			t.Errorf("trimFloat(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestAlignedTable_PadsEveryColumnAndRightAlignsTheNumbers(t *testing.T) {
	got := alignedTable([]string{"Name", "N"}, [][]string{{"a", "1"}, {"longer", "100"}}, 1)
	want := "| Name   |    N |\n" +
		"| ------ | ---: |\n" +
		"| a      |    1 |\n" +
		"| longer |  100 |\n"
	if got != want {
		t.Fatalf("table:\n%s\nwant:\n%s", got, want)
	}
}

// TestRun_FailsWhenNoMarginHoldsAHeldOutRun pins the held-out check the
// command derives the noise bars' margin from: a shape whose one run swings
// far past what the other runs ever saw leaves a false positive at every
// margin of the ladder, and the command writes no bars.
func TestRun_FailsWhenNoMarginHoldsAHeldOutRun(t *testing.T) {
	dir := t.TempDir()
	// s0 is quiet and sets the cut-off; s1 is noisy (an 8% threshold, past
	// GateRule's cut-off) and moves 1% in two runs and 100% in the third.
	writeReport(t, dir, "1", [2]float64{0.001, 0.01}, [2]float64{0.01, 0.08})
	writeReport(t, dir, "2", [2]float64{0.001, 0.01}, [2]float64{0.01, 0.08})
	writeReport(t, dir, "3", [2]float64{0.001, 0.01}, [2]float64{1.0, 0.08})
	barsPath := filepath.Join(t.TempDir(), "bars.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-target", "0.1", "-bars", barsPath, dir}, &stdout, &stderr); code != exitFailed {
		t.Fatalf("exit %d, want %d:\n%s", code, exitFailed, stdout.String())
	}
	if !strings.Contains(stderr.String(), "no margin of the ladder") {
		t.Errorf("stderr %q does not name the failed margin derivation", stderr.String())
	}
	// Every margin of the ladder is listed with the false positive the
	// held-out third run shows.
	for _, m := range marginLadder {
		if row := fmt.Sprintf("| %.2f | 1 | 1 |", m); !strings.Contains(stdout.String(), row) {
			t.Errorf("margin table lacks %q:\n%s", row, stdout.String())
		}
	}
	if _, err := os.Stat(barsPath); !os.IsNotExist(err) {
		t.Errorf("bars written despite no margin holding (stat: %v)", err)
	}
}

// TestRun_ReportsAWriteThatFails pins that a bars or power file the command
// cannot write fails the run.
func TestRun_ReportsAWriteThatFails(t *testing.T) {
	dir := t.TempDir()
	writeReport(t, dir, "1", [2]float64{0.03, 0.02}, [2]float64{0.01, 0.04})
	writeReport(t, dir, "2", [2]float64{0.25, 0.12})
	writeReport(t, dir, "3", [2]float64{0.25, 0.12})
	missing := filepath.Join(t.TempDir(), "absent", "file")
	for _, flag := range []string{"-bars", "-power"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"-target", "0.1", flag, missing, dir}, &stdout, &stderr); code != exitFailed {
			t.Errorf("%s into a missing directory: exit %d, want %d", flag, code, exitFailed)
		}
		if stderr.Len() == 0 {
			t.Errorf("%s into a missing directory: nothing on stderr", flag)
		}
	}
}

// TestRun_PrintsTheBareRuleAndTheUnguardedCount pins the two lines that tie
// the noisy bar to the calibration: what the threshold and the floor alone
// would judge, and how many shape metrics miss guardedSize.
func TestRun_PrintsTheBareRuleAndTheUnguardedCount(t *testing.T) {
	dir := t.TempDir()
	writeReport(t, dir, "1", [2]float64{0.03, 0.02}, [2]float64{0.01, 0.04})
	writeReport(t, dir, "2", [2]float64{0.25, 0.12})
	writeReport(t, dir, "3", [2]float64{0.25, 0.12})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-target", "0.1", dir}, &stdout, &stderr); code != exitDerived {
		t.Fatalf("exit %d, stderr %s", code, stderr.String())
	}
	// s0 moves 25% past a 12% threshold in two runs: judged by the
	// threshold and the floor alone, those two reports call it regressed.
	for _, want := range []string{
		"judged by its threshold and the floor alone, a noisy shape would give: map[regressed:2 ",
		"shape metrics do not catch +50% in 90% of the calibration runs",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, stdout.String())
		}
	}
}
