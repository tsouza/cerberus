package latencygate

import (
	"encoding/json"
	"fmt"
	"os"
)

// Report is one gate run on one ClickHouse server: the builds it compared,
// the rule it judged with, and every shape's measurements and verdicts. It is
// the file the gate job uploads and the report scripts render, and what a
// calibration reads back from many runs.
//
// The head is compared with two bases. Base is the previous release: the
// comparison every shape's top-level verdict reports, so the cost
// accumulated since the release stays in view. MergeBase is the commit the
// head was merged onto (a pull request's target branch, a main commit's
// parent): the comparison whose verdict passes or fails the gate (Fails), so
// a pull request answers only for what it changes itself.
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
	MergeBase     Build  `json:"merge_base"`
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

// Comparison is the head judged against one base: the verdict, each
// metric's judgment, the base's timed runs summarised, and the median paired
// wall ratio minus one (reported, not judged).
type Comparison struct {
	// Verdict is a refusal verdict when either build refuses, else the
	// worse of CPU's and memory's (new work over regressed over unstable
	// over improved over unchanged over unjudged).
	Verdict    string   `json:"verdict"`
	CPU        Judgment `json:"cpu"`
	Memory     Judgment `json:"memory"`
	Base       Side     `json:"base"`
	WallChange float64  `json:"wall_change"`
	// SameStatements is whether every run the verdict reads sent ClickHouse
	// the same statements under the same settings on both builds, so that
	// their costs differ only by noise.
	SameStatements bool `json:"same_statements"`
}

// ShapeResult is one shape's measurements and verdicts: its comparison with
// the previous release, inline, and with the merge base, which decides the
// gate.
type ShapeResult struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Comparison
	// Head is the head's timed runs, summarised.
	Head Side `json:"head"`
	// MergeBase is the head against the merge base. It is absent from a
	// report written before the gate measured one.
	MergeBase *Comparison `json:"merge_base,omitempty"`
	// Fails is whether the merge-base comparison fails the gate (fails): its
	// verdict does (Failing), and it is not the noise of statements the
	// merge base sends too.
	Fails bool `json:"fails"`
	// Unsteady marks a shape whose runs of one build logged different
	// numbers of statements even after the query log was read again: a run
	// short of its statements is measured short.
	Unsteady bool `json:"unsteady,omitempty"`
	// StoppedAtPair is, for a shape a build refused, the round (1-based,
	// the warm-up counted) after which no round ran: its verdict is the
	// refusal, which more rounds cannot change.
	StoppedAtPair int `json:"stopped_at_pair,omitempty"`
}

// failingVerdicts are the merge-base verdicts that fail the gate: a cost
// past its bar, work where the base did none, and a refusal the merge base
// did not give.
var failingVerdicts = map[string]bool{
	VerdictRegressed:      true,
	VerdictNewWork:        true,
	VerdictNewRefusal:     true,
	VerdictRefusalChanged: true,
}

// Failing reports whether a merge-base verdict fails the gate, on a shape
// whose statements the head changed.
func Failing(verdict string) bool { return failingVerdicts[verdict] }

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
	// PlanningMicros is the time in each of nightly.PlanningPhases, reported
	// and not judged; absent when the server records none (before 26.7).
	PlanningMicros map[string]float64 `json:"planning_us,omitempty"`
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
