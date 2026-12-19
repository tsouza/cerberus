package main

import (
	"bytes"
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
	for _, j := range cpu {
		r.Shapes = append(r.Shapes, latencygate.ShapeResult{
			CPU:    latencygate.Judgment{Change: j[0], Threshold: j[1], Verdict: latencygate.VerdictUnchanged},
			Memory: latencygate.Judgment{Verdict: latencygate.VerdictUnjudged},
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
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-target", "0.1", dir}, &stdout, &stderr); code != exitDerived {
		t.Fatalf("exit %d, stderr %s", code, stderr.String())
	}
	for _, want := range []string{
		"| 5.0% | 66.7% | 3.00% |",
		"2 runs, 2 reports, 3 observations",
		"unstable cut-off 4.00%, floor 3.00%",
		"| cpu | +10.0% |",
		"| memory | +20.0% |",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, stdout.String())
		}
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
