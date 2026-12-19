package latencygate

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// gateWorkflow is the part of latency-gate.yml the test reads.
type gateWorkflow struct {
	Jobs map[string]struct {
		Steps []struct {
			Name string            `yaml:"name"`
			Uses string            `yaml:"uses"`
			With map[string]string `yaml:"with"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

// TestWorkflow_KeepsEveryReportForTheRetention pins that every report
// artifact the gate uploads, each leg's and the joined ones, is kept
// ReportRetentionDays, the window GateRule's calibration can be reproduced
// in, rather than whatever the repository's default retention is.
func TestWorkflow_KeepsEveryReportForTheRetention(t *testing.T) {
	buf, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "latency-gate.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf gateWorkflow
	if err := yaml.Unmarshal(buf, &wf); err != nil {
		t.Fatal(err)
	}
	reports := 0
	for job, j := range wf.Jobs {
		for _, step := range j.Steps {
			if !strings.HasPrefix(step.Uses, "actions/upload-artifact@") || !strings.HasPrefix(step.With["name"], "latency-gate-report") {
				continue
			}
			reports++
			if got := step.With["retention-days"]; got != strconv.Itoa(ReportRetentionDays) {
				t.Errorf("job %s, step %q: retention-days %q, want %d", job, step.Name, got, ReportRetentionDays)
			}
		}
	}
	if reports != 2 {
		t.Errorf("found %d report uploads, want 2 (each leg's report and the joined reports)", reports)
	}
}
