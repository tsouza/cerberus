package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/test/perf/latencygate"
)

// writeReport writes one A/A calibration report with one shape per CPU
// judgment (change, threshold) into dir.
func writeReport(t *testing.T, dir, run string, cpu ...[2]float64) {
	t.Helper()
	r := latencygate.Report{Run: run, ClickHouse: "26.8", Base: latencygate.Build{SHA: "abc"}, Head: latencygate.Build{SHA: "abc"}}
	for i, j := range cpu {
		r.Shapes = append(r.Shapes, latencygate.ShapeResult{
			ID: fmt.Sprintf("s%d", i),
			Comparison: latencygate.Comparison{
				CPU:    latencygate.Judgment{Change: j[0], Threshold: j[1], Verdict: latencygate.VerdictUnchanged},
				Memory: latencygate.Judgment{Verdict: latencygate.VerdictUnjudged},
			},
		})
	}
	runDir := filepath.Join(dir, "run-"+run)
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := latencygate.WriteReport(filepath.Join(runDir, "latency-gate-report-26.8.json"), r); err != nil {
		t.Fatal(err)
	}
	// A leg's report of the same shapes, which the command must not count.
	if err := latencygate.WriteReport(filepath.Join(runDir, "latency-gate-report-26.8-1.json"), r); err != nil {
		t.Fatal(err)
	}
}

func TestRun_PrintsTheSweepAndTheDerivedRule(t *testing.T) {
	dir := t.TempDir()
	writeReport(t, dir, "1", [2]float64{0.03, 0.02}, [2]float64{0.01, 0.04})
	writeReport(t, dir, "2", [2]float64{0.25, 0.12})
	writeReport(t, dir, "3", [2]float64{0.25, 0.12})
	out := t.TempDir()
	barsPath, powerPath := filepath.Join(out, "bars.json"), filepath.Join(out, "power.md")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-target", "0.1", "-bars", barsPath, "-power", powerPath, dir}, &stdout, &stderr); code != exitDerived {
		t.Fatalf("exit %d, stderr %s", code, stderr.String())
	}
	for _, want := range []string{
		"| 5.0% | 50.0% | 3.00% |",
		"3 runs, 3 reports, 4 observations",
		"unstable cut-off 4.0000%, floor 3.0000%",
		"| 1.00 | 0 | 0 |",
		"noise-bar margin 1.00",
		"| cpu | +10.0% |",
		"| memory | +20.0% |",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, stdout.String())
		}
	}
	buf, err := os.ReadFile(barsPath) //nolint:gosec // a file under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	var bars latencygate.NoiseBars
	if err := json.Unmarshal(buf, &bars); err != nil || bars.Margin != 1 || len(bars.Runs) != 3 || bars.For("26.8", "s0", latencygate.MetricCPU) == 0 {
		t.Errorf("bars file %s (%v): want margin 1, three runs and s0's CPU bar", buf, err)
	}
	power, err := os.ReadFile(powerPath) //nolint:gosec // a file under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(power), "# Latency gate detection power") || !strings.Contains(string(power), "| 26.8") {
		t.Errorf("power report lacks its title or its summary row:\n%s", power)
	}
}

func TestRun_RefusesWhatItCannotDerive(t *testing.T) {
	dir := t.TempDir()
	writeReport(t, dir, "1", [2]float64{0.08, 0.01})
	for name, args := range map[string][]string{
		"no target":            {dir},
		"no report":            {"-target", "0.1"},
		"a missing path":       {"-target", "0.1", filepath.Join(dir, "absent")},
		"no joined report":     {"-target", "0.1", t.TempDir()},
		"a target under noise": {"-target", "0.05", dir},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr); code != exitFailed {
			t.Errorf("%s: exit %d, want %d", name, code, exitFailed)
		}
	}
}
