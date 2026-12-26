package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/test/perf/nightly"
)

// The committed bound file, relative to this package.
const testBaseline = "../../nightly-baseline.json"

// writeRunners writes one rounds file per runner, each measuring sentinel on
// ClickHouse 26.9 with the given rounds, and returns their paths.
func writeRunners(t *testing.T, sentinel string, perRunner ...[]uint64) []string {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, 0, len(perRunner))
	for i, rounds := range perRunner {
		buf, err := json.Marshal(map[string]any{
			"clickhouse": "26.9",
			"runner":     fmt.Sprintf("runner-%d", i),
			"sentinels":  []map[string]any{{"name": sentinel, "round_max_bytes": rounds}},
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, fmt.Sprintf("rounds-%d.json", i))
		if err := os.WriteFile(path, buf, 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	return paths
}

// TestRun_ExitStatusAndFileTellTheOutcomesApart pins the contract
// perf-nightly-aggregate.mjs reads: exitCombined only for a file written with
// no refusal; exitFailed with the file written for a refusal, and with no
// file for a combine that could not write one.
func TestRun_ExitStatusAndFileTellTheOutcomesApart(t *testing.T) {
	const sentinel = "label_values_matcher_stock_key_renamed"
	settled := []uint64{29_000_000, 29_100_000, 29_200_000, 29_300_000, 29_400_000}
	// The sentinel's headroom, 1.40x, of 29.4M leaves an 11.76M margin; 10M
	// spans 19.4M.
	low := []uint64{10_000_000, 29_100_000, 29_200_000, 29_300_000, 29_400_000}
	for _, tc := range []struct {
		name        string
		args        []string
		wantStatus  int
		wantWritten bool
	}{
		{"accepted", writeRunners(t, sentinel, settled, settled, settled, settled), exitCombined, true},
		{"refused", writeRunners(t, sentinel, settled, settled, settled, low), exitFailed, true},
		{"unknown sentinel", writeRunners(t, "no_such_sentinel", settled, settled, settled, settled), exitFailed, false},
		{"no rounds files", nil, exitFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "nightly-baseline.json")
			args := append([]string{"-baseline", testBaseline, "-out", out}, tc.args...)
			if got := run(args, io.Discard, io.Discard); got != tc.wantStatus {
				t.Errorf("exit %d, want %d", got, tc.wantStatus)
			}
			_, err := os.Stat(out)
			if written := err == nil; written != tc.wantWritten {
				t.Errorf("written %v, want %v (stat: %v)", written, tc.wantWritten, err)
			}
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		})
	}
}

// TestRun_PlanningOut pins that -planning-out derives the planning ceilings,
// leaves the sentinels' bound file alone, and writes nothing when the
// derivation refuses the runs.
func TestRun_PlanningOut(t *testing.T) {
	phases := map[string]uint64{}
	for _, phase := range nightly.PlanningPhases {
		phases[phase] = 100
	}
	dir := t.TempDir()
	const runners = 4 // the fewest the derivation takes
	paths := make([]string, runners)
	for i := range paths {
		buf, err := json.Marshal(map[string]any{
			"clickhouse": "26.8",
			"runner":     fmt.Sprintf("runner-%d", i),
			"panels":     map[string]any{"dense/instant": phases},
		})
		if err != nil {
			t.Fatal(err)
		}
		paths[i] = filepath.Join(dir, fmt.Sprintf("planning-%d.json", i))
		if err := os.WriteFile(paths[i], buf, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	out, bounds := filepath.Join(dir, "planning-baseline.json"), filepath.Join(dir, "nightly-baseline.json")
	args := []string{"-out", bounds, "-planning-out", out}
	var stdout strings.Builder
	if got := run(append(args, paths[1:]...), &stdout, io.Discard); got != exitFailed {
		t.Errorf("too few runners: exit %d, want %d", got, exitFailed)
	}
	if !strings.Contains(stdout.String(), "::error::no planning ceilings written") {
		t.Errorf("too few runners: printed %q, want the refusal", stdout.String())
	}
	if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("too few runners: the ceilings were written (stat: %v)", err)
	}

	if got := run(append(args, paths...), io.Discard, io.Discard); got != exitCombined {
		t.Fatalf("exit %d, want %d", got, exitCombined)
	}
	buf, err := os.ReadFile(out) //nolint:gosec // a path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Panels map[string]map[string]struct {
			CeilingMicros uint64 `json:"ceiling_us"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(buf, &got); err != nil {
		t.Fatal(err)
	}
	for _, phase := range nightly.PlanningPhases {
		if ceiling := got.Panels["dense/instant"][phase].CeilingMicros; ceiling <= phases[phase] {
			t.Errorf("%s: ceiling %d, want one above the measured %d", phase, ceiling, phases[phase])
		}
	}
	if _, err := os.Stat(bounds); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("-planning-out wrote the sentinels' bound file too (stat: %v)", err)
	}
}
