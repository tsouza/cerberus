package latencygate

import (
	"encoding/json"
	"fmt"
	"os"
)

// Report is one gate run on one ClickHouse server: the two builds it
// compared, the rule it judged with, and every shape's measurements and
// verdict. It is the file the gate job uploads and the report scripts
// render, and what a calibration reads back from many runs.
type Report struct {
	// Run names the gate run the report came from (its workflow run ID),
	// and Shard of Shards the slice of the corpus it measured (1-based).
	Run        string `json:"run"`
	Shard      int    `json:"shard"`
	Shards     int    `json:"shards"`
	ClickHouse string `json:"clickhouse"`
	// ServerVersion is the full version the server reported.
	ServerVersion string `json:"server_version"`
	Base          Build  `json:"base"`
	Head          Build  `json:"head"`
	Rule          Rule   `json:"rule"`
	// Pairs is the number of timed pairs per shape, after Warmup pairs
	// that are run and discarded.
	Pairs  int           `json:"pairs"`
	Warmup int           `json:"warmup"`
	Shapes []ShapeResult `json:"shapes"`
	// Unmeasured lists the slice's shapes left unmeasured when the run's
	// deadline came near (reportReserve).
	Unmeasured []string `json:"unmeasured,omitempty"`
	// Unmeasurable lists the slice's fixtures the gate could not request
	// or whose seed it could not load, each with the reason.
	Unmeasurable []Unmeasurable `json:"unmeasurable,omitempty"`
}

// ReportRetentionDays is how long latency-gate.yml keeps every report it
// uploads: the window in which a calibration can be reproduced from its runs'
// reports (GateRule), and GitHub's longest retention.
const ReportRetentionDays = 90

// Build names one side of the comparison.
type Build struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

// Shape verdicts beyond the per-metric ones (stats.go).
const (
	// VerdictNewRefusal is a shape the head refuses where the base answers.
	VerdictNewRefusal = "new refusal"
	// VerdictRefusalLifted is a shape the head answers where the base
	// refuses.
	VerdictRefusalLifted = "refusal lifted"
	// VerdictBothRefuse is a shape both builds refuse with the same HTTP
	// status; its cost is not compared.
	VerdictBothRefuse = "both refuse"
	// VerdictRefusalChanged is a shape both builds refuse, with different
	// statuses: a refusal that became a timeout, say.
	VerdictRefusalChanged = "refusal changed"
)

// ShapeResult is one shape's measurements and verdict.
type ShapeResult struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	// Verdict is the shape's verdict: a refusal verdict when either build
	// refuses, else the worse of CPU's and memory's (new work over regressed
	// over unstable over improved over unchanged over unjudged).
	Verdict string   `json:"verdict"`
	CPU     Judgment `json:"cpu"`
	Memory  Judgment `json:"memory"`
	// Base and Head are each side's timed runs, summarised.
	Base Side `json:"base"`
	Head Side `json:"head"`
	// WallChange is the median paired wall ratio minus one: reported, not
	// judged.
	WallChange float64 `json:"wall_change"`
	// Unsteady marks a shape whose runs of one build logged different
	// numbers of statements even after the query log was read again: a run
	// short of its statements is measured short.
	Unsteady bool `json:"unsteady,omitempty"`
	// StoppedAtPair is, for a shape a build refused, the pair (1-based,
	// the warm-up counted) after which no pair ran: its verdict is the
	// refusal, which more pairs cannot change.
	StoppedAtPair int `json:"stopped_at_pair,omitempty"`
}

// Side summarises one build's timed runs of a shape.
type Side struct {
	// Status is the HTTP status of the build's runs; Refused is whether it
	// refused (any status outside 2xx) on any of them.
	Status  int  `json:"status"`
	Refused bool `json:"refused"`
	// Error is the first refusal's response body, cut short.
	Error string `json:"error,omitempty"`
	// Statements is the median number of ClickHouse statements one run
	// issued.
	Statements int     `json:"statements"`
	CPUMicros  float64 `json:"cpu_us"`
	PeakBytes  float64 `json:"peak_bytes"`
	ReadRows   float64 `json:"read_rows"`
	ReadBytes  float64 `json:"read_bytes"`
	WallMillis float64 `json:"wall_ms"`
}

// verdictRank orders the per-metric verdicts a shape combines, worst first.
var verdictRank = map[string]int{
	VerdictNewWork:   0,
	VerdictRegressed: 1,
	VerdictUnstable:  2,
	VerdictImproved:  3,
	VerdictUnchanged: 4,
	VerdictUnjudged:  5,
}

// ShapeVerdict combines a shape's refusals and metric verdicts.
func ShapeVerdict(base, head Side, cpu, memory Judgment) string {
	switch {
	case head.Refused && !base.Refused:
		return VerdictNewRefusal
	case base.Refused && !head.Refused:
		return VerdictRefusalLifted
	case base.Refused && head.Refused && base.Status != head.Status:
		return VerdictRefusalChanged
	case base.Refused && head.Refused:
		return VerdictBothRefuse
	}
	if verdictRank[memory.Verdict] < verdictRank[cpu.Verdict] {
		return memory.Verdict
	}
	return cpu.Verdict
}

// WriteReport writes r to path as indented JSON.
func WriteReport(path string, r Report) error {
	buf, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal the gate report: %w", err)
	}
	if err := os.WriteFile(path, append(buf, '\n'), 0o600); err != nil { //nolint:gosec // the report path the gate recipe names
		return fmt.Errorf("write the gate report: %w", err)
	}
	return nil
}

// ReadReport reads a report WriteReport wrote.
func ReadReport(path string) (Report, error) {
	buf, err := os.ReadFile(path) //nolint:gosec // a report named on the calibration's command line
	if err != nil {
		return Report{}, fmt.Errorf("read gate report %s: %w", path, err)
	}
	var r Report
	if err := json.Unmarshal(buf, &r); err != nil {
		return Report{}, fmt.Errorf("parse gate report %s: %w", path, err)
	}
	return r, nil
}
