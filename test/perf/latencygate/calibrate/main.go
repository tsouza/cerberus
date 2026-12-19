// Command calibrate reads the decision rule of the latency gate off
// calibration runs: gate runs whose base and head are the same build of main
// (latencygate.DeriveRule).
//
// Usage, from the repository root:
//
//	go run ./test/perf/latencygate/calibrate -target <change> <report.json or directory>...
//
// A directory is searched for the joined reports a gate run uploads
// (latency-gate-report-<line>.json). It prints the floor each cut-off needs,
// the derived rule, and how the committed GateRule judges the calibration
// runs, which a supported rule judges with no shape regressed or improved.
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
var powerMultiples = []float64{1, 1.05, 1.1, 1.2, 1.5, 2}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("calibrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	target := flags.Float64("target", 0, "the smallest change the gate has to catch, as a relative change (0.1 is 10%)")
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
	_, _ = fmt.Fprintf(stdout, "derived for a %.1f%% target: unstable cut-off %.2f%%, floor %.2f%%; %d observations unstable (%.1f%%), %d judged ones held by the floor alone, largest change %.1f%%\n",
		100**target, 100*cal.Rule.UnstableCutoff, 100*cal.Rule.Floor, cal.Unstable, 100*float64(cal.Unstable)/float64(cal.Observations), cal.Covered, 100*cal.MaxChange)
	_, _ = fmt.Fprintf(stdout, "GateRule (floor %.2f%%, cut-off %.2f%%) judges the calibration shapes: %v\n",
		100*latencygate.GateRule.Floor, 100*latencygate.GateRule.UnstableCutoff, latencygate.Verdicts(reports, latencygate.GateRule))
	changes := make([]float64, len(powerMultiples))
	for i, m := range powerMultiples {
		changes[i] = m * *target
	}
	powers, err := latencygate.DetectionPower(reports, latencygate.GateRule, changes)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return exitFailed
	}
	_, _ = fmt.Fprintln(stdout, "\nGateRule's detection of a regression added to every calibration shape:\n\n| metric | regression | judged | caught, of judged | caught, of all |\n| --- | ---: | ---: | ---: | ---: |")
	for _, p := range powers {
		_, _ = fmt.Fprintf(stdout, "| %s | +%.1f%% | %.1f%% | %.1f%% | %.1f%% |\n", p.Metric, 100*p.Change,
			percent(p.Judged, p.Observations), percent(p.Caught, p.Judged), percent(p.Caught, p.Observations))
	}
	return exitDerived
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
