// Command calibrate reads the decision rule of the latency gate off
// calibration runs: gate runs whose base and head are the same build of main
// (latencygate.DeriveRule).
//
// Usage, from the repository root:
//
//	go run ./test/perf/latencygate/calibrate -target <change> [-bars <file>] [-power <file>] <report.json or directory>...
//
// A directory is searched for the joined reports a gate run uploads
// (latency-gate-report-<line>.json). It prints the floor each cut-off needs,
// the derived rule, the noise bars' margin each run held out of the others
// supports (latencygate.DeriveMargin), how the committed GateRule and the
// derived noise bars judge the calibration runs, which a supported rule
// judges with no shape regressed or improved, and how large a regression
// each shape lets through. -bars writes the noise bars
// (test/perf/latencygate/noise_bars.json), and -power the per-shape
// detection power (docs/latency-gate-power.md).
package main

import (
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/tsouza/cerberus/test/perf/latencygate"
)

const (
	exitDerived = 0
	exitFailed  = 1
)

// sweepCutoffs are the cut-offs whose floors the command prints, so a reader
// sees how the floor grows with the cut-off around the derived one.
var sweepCutoffs = []float64{0.01, 0.02, 0.03, 0.05, 0.075, 0.10, 0.15, 0.20, 0.30, 0.50}

// powerMultiples are the regressions, as multiples of the target, whose
// detection under GateRule the command prints: the target itself and the
// sizes past it where catching one becomes near certain.
var powerMultiples = []float64{1, 1.05, 1.1, 1.2, 1.5, 2, 5}

// marginLadder is the noise-bar margins DeriveMargin tries, smallest first.
var marginLadder = []float64{1, 1.25, 1.5, 2, 2.5, 3, 4}

// shapeSizes are the regressions ShapesPower tries per shape, smallest
// first: 5% steps to +200%, then coarser.
var shapeSizes = func() []float64 {
	var sizes []float64
	for step := 1; step <= 40; step++ {
		sizes = append(sizes, 0.05*float64(step))
	}
	return append(sizes, 2.5, 3, 4, 5)
}()

// caughtShare is the share of a shape's calibration observations a
// regression has to be judged regressed in for the shape to count as
// catching it: nine runs in ten.
const caughtShare = 0.9

// guardedSize is the regression a shape has to catch to count as guarded:
// the deliberate 1.5x cost the gate's acceptance proves it fails on.
const guardedSize = 0.5

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("calibrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	target := flags.Float64("target", 0, "the smallest change the gate has to catch, as a relative change (0.1 is 10%)")
	barsPath := flags.String("bars", "", "write the derived noise bars to this file")
	powerPath := flags.String("power", "", "write the per-shape detection power to this Markdown file")
	if err := flags.Parse(args); err != nil {
		return exitFailed
	}
	if flags.NArg() == 0 || *target <= 0 {
		_, _ = fmt.Fprintln(stderr, "usage: calibrate -target <change> <report.json or directory>...")
		return exitFailed
	}
	reports, err := readReports(flags.Args())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return exitFailed
	}
	floors, judged, total, err := latencygate.FloorAt(reports, sweepCutoffs)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return exitFailed
	}
	_, _ = fmt.Fprintln(stdout, "| cut-off | judged | floor needed |\n| ---: | ---: | ---: |")
	for i, c := range sweepCutoffs {
		_, _ = fmt.Fprintf(stdout, "| %.1f%% | %.1f%% | %.2f%% |\n", 100*c, 100*float64(judged[i])/float64(total), 100*floors[i])
	}
	cal, err := latencygate.DeriveRule(reports, *target)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return exitFailed
	}
	_, _ = fmt.Fprintf(stdout, "\n%d runs, %d reports, %d observations (CPU and memory per shape and server)\n", cal.Runs, cal.Reports, cal.Observations)
	_, _ = fmt.Fprintf(stdout, "derived for a %.1f%% target: unstable cut-off %.4f%%, floor %.4f%%, noisy scale %.4f; %d observations noisy (%.1f%%), %d quiet ones held by the floor alone, largest change %.1f%%\n",
		100**target, 100*cal.Rule.UnstableCutoff, 100*cal.Rule.Floor, cal.Rule.NoisyThresholdScale, cal.Unstable, 100*float64(cal.Unstable)/float64(cal.Observations), cal.Covered, 100*cal.MaxChange)
	bare := latencygate.GateRule
	bare.NoisyThresholdScale = 1
	_, _ = fmt.Fprintf(stdout, "judged by its threshold and the floor alone, a noisy shape would give: %v\n",
		latencygate.Verdicts(reports, bare, latencygate.NoiseBars{}))
	margin, heldOut, ok, err := latencygate.DeriveMargin(reports, latencygate.GateRule, marginLadder)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return exitFailed
	}
	_, _ = fmt.Fprintln(stdout, "\nNoise-bar margins, each run judged by the scale and the bars of the others:\n\n| margin | false positives | reports with one |\n| ---: | ---: | ---: |")
	for _, h := range heldOut {
		_, _ = fmt.Fprintf(stdout, "| %.2f | %d | %d |\n", h.Margin, h.FalsePositives, h.Reports)
	}
	if !ok {
		_, _ = fmt.Fprintln(stderr, "no margin of the ladder leaves every held-out run without a false positive")
		return exitFailed
	}
	bars, err := latencygate.DeriveNoiseBars(reports, margin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return exitFailed
	}
	_, _ = fmt.Fprintf(stdout, "\nnoise-bar margin %.2f; GateRule (floor %.2f%%, cut-off %.2f%%, noisy scale %.2f) and these bars judge the calibration shapes: %v\n",
		margin, 100*latencygate.GateRule.Floor, 100*latencygate.GateRule.UnstableCutoff, latencygate.GateRule.NoisyThresholdScale,
		latencygate.Verdicts(reports, latencygate.GateRule, bars))
	changes := make([]float64, len(powerMultiples))
	for i, m := range powerMultiples {
		changes[i] = m * *target
	}
	powers, err := latencygate.DetectionPower(reports, latencygate.GateRule, bars, changes)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return exitFailed
	}
	_, _ = fmt.Fprintln(stdout, "\nGateRule's detection of a regression added to every calibration shape:\n\n| metric | regression | quiet | caught |\n| --- | ---: | ---: | ---: |")
	for _, p := range powers {
		_, _ = fmt.Fprintf(stdout, "| %s | +%.1f%% | %.1f%% | %.1f%% |\n", p.Metric, 100*p.Change,
			percent(p.Judged, p.Observations), percent(p.Caught, p.Observations))
	}
	shapes, err := latencygate.ShapesPower(reports, latencygate.GateRule, bars, shapeSizes, caughtShare)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return exitFailed
	}
	unguarded := 0
	for _, p := range shapes {
		if !guarded(p) {
			unguarded++
		}
	}
	_, _ = fmt.Fprintf(stdout, "\n%d of %d shape metrics do not catch +%.0f%% in %.0f%% of the calibration runs\n", unguarded, len(shapes), 100*guardedSize, 100*caughtShare)
	if *barsPath != "" {
		if err := latencygate.WriteNoiseBars(*barsPath, bars); err != nil {
			_, _ = fmt.Fprintf(stderr, "%v\n", err)
			return exitFailed
		}
	}
	if *powerPath != "" {
		if err := os.WriteFile(*powerPath, []byte(renderPower(bars, shapes)), 0o600); err != nil { //nolint:gosec // the path named on the command line
			_, _ = fmt.Fprintf(stderr, "write the power report: %v\n", err)
			return exitFailed
		}
	}
	return exitDerived
}

// guarded is whether a shape metric catches guardedSize in caughtShare of
// its calibration runs.
func guarded(p latencygate.ShapePower) bool {
	return p.Detectable > 0 && p.Detectable <= guardedSize
}

// percent is n of total as a percentage, 0 for no total.
func percent(n, total int) float64 {
	if total == 0 {
		return 0
	}
	return 100 * float64(n) / float64(total)
}

// joinedReport is the file name of a server's joined report, the one a gate
// run's latency-gate-reports artifact holds. A downloaded run also holds each
// leg's report of the same shapes, which would count every observation twice.
var joinedReport = regexp.MustCompile(`^latency-gate-report-[0-9]+\.[0-9]+\.json$`)

// readReports reads every joined report named, or found under a named
// directory.
func readReports(paths []string) ([]latencygate.Report, error) {
	var reports []latencygate.Report
	for _, p := range paths {
		err := filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !joinedReport.MatchString(d.Name()) {
				return err
			}
			r, err := latencygate.ReadReport(path)
			if err != nil {
				return err
			}
			reports = append(reports, r)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return reports, nil
}
