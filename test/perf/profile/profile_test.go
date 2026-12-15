//go:build chdb

package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/test/spec"
)

// writeFixture writes a TXTAR fixture body to a temp file and loads it
// through the spec seam, returning the prepared round-trip.
func writeFixture(t *testing.T, body string) *spec.PreparedRoundTrip {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fx.txtar")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	c, err := spec.Load(path)
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	prep, ok, err := spec.PrepareRoundTrip(c)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !ok {
		t.Fatalf("fixture not recognised as round-trip")
	}
	return prep
}

// TestProfileFixture_ArrayJoinFanOut profiles a fixture whose SQL fans a
// single scanned row across an ARRAY JOIN, and asserts the profiler
// records the fan-out: array-join flag set, fan_factor > 1, scan_rows <
// peak_intermediate.
func TestProfileFixture_ArrayJoinFanOut(t *testing.T) {
	// Cerberus's emitter always nests the leaf Scan as the innermost
	// FROM-source subquery, with the fan-out operator (here ARRAY JOIN)
	// in an outer level — the same shape the histogram / topk range
	// fixtures emit. The inner level counts the pre-fan-out scan rows
	// (1); the outer level counts the post-array-join rows (5). The
	// decomposition recovers fan_factor = 5.
	const body = `-- seed --
CREATE TABLE arr (id UInt64, vals Array(UInt64)) ENGINE = MergeTree ORDER BY id;
INSERT INTO arr VALUES (1, [10, 20, 30, 40, 50]);
-- expected_rows --
[]
-- sql --
SELECT id, v FROM (SELECT id, vals FROM arr) ARRAY JOIN vals AS v
`
	prep := writeFixture(t, body)

	p, err := NewProfiler()
	if err != nil {
		t.Fatalf("NewProfiler: %v", err)
	}
	defer p.Close()

	rec := p.ProfileFixture("test/array_join", prep, "")
	if rec.Err != "" {
		t.Fatalf("unexpected profile error: %s", rec.Err)
	}
	if !rec.HasArrayJoin {
		t.Errorf("HasArrayJoin = false, want true")
	}
	if rec.HasCrossJoin || rec.HasRecursiveCTE {
		t.Errorf("unexpected join/cte flags: cross=%v rcte=%v", rec.HasCrossJoin, rec.HasRecursiveCTE)
	}
	// One scanned row fans to five via the array join.
	if rec.ScanRows != 1 {
		t.Errorf("ScanRows = %d, want 1", rec.ScanRows)
	}
	if rec.PeakIntermediate < 5 {
		t.Errorf("PeakIntermediate = %d, want >= 5", rec.PeakIntermediate)
	}
	if rec.UncountableLevels != 0 {
		t.Errorf("UncountableLevels = %d, want 0: %v", rec.UncountableLevels, rec.UncountableReasons)
	}
	if rec.FanFactor == nil {
		t.Fatalf("FanFactor = nil, want a measured value >= 5")
	}
	if *rec.FanFactor < 5 {
		t.Errorf("FanFactor = %.2f, want >= 5", *rec.FanFactor)
	}
}

// TestProfileFixture_IsolatedFromEarlierFixture profiles a fixture that
// seeds one arm of a merge() fan-out, then a fixture whose SQL scans both
// arms but seeds only the other, and asserts the second fixture's
// scan_rows counts its own seed alone. In a session shared across fixtures
// the first fixture's rows would answer the second's fan-out too.
func TestProfileFixture_IsolatedFromEarlierFixture(t *testing.T) {
	const earlier = `-- seed --
CREATE TABLE iso_sum (a UInt64) ENGINE = MergeTree ORDER BY a;
INSERT INTO iso_sum SELECT number FROM numbers(10);
-- expected_rows --
[]
-- sql --
SELECT a FROM (SELECT a FROM iso_sum)
`
	const later = `-- seed --
CREATE TABLE iso_gauge (a UInt64) ENGINE = MergeTree ORDER BY a;
INSERT INTO iso_gauge VALUES (1), (2);
-- expected_rows --
[]
-- sql --
SELECT a FROM (SELECT a FROM merge(currentDatabase(), '^iso_(gauge|sum)$'))
`
	earlierPrep := writeFixture(t, earlier)
	laterPrep := writeFixture(t, later)

	p, err := NewProfiler()
	if err != nil {
		t.Fatalf("NewProfiler: %v", err)
	}
	defer p.Close()

	if rec := p.ProfileFixture("test/iso_earlier", earlierPrep, ""); rec.Err != "" {
		t.Fatalf("profile earlier fixture: %s", rec.Err)
	}
	rec := p.ProfileFixture("test/iso_later", laterPrep, "")
	if rec.Err != "" {
		t.Fatalf("profile later fixture: %s", rec.Err)
	}
	const laterSeedRows = 2
	if rec.ScanRows != laterSeedRows {
		t.Errorf("ScanRows = %d, want %d: the fan-out read rows another fixture seeded", rec.ScanRows, laterSeedRows)
	}
}

// TestProfileFixture_NoFanOut profiles a straight filtered scan and
// asserts fan_factor == 1 and no fan-out operators.
func TestProfileFixture_NoFanOut(t *testing.T) {
	const body = `-- seed --
CREATE TABLE flat (a UInt64) ENGINE = MergeTree ORDER BY a;
INSERT INTO flat SELECT number FROM numbers(100);
-- expected_rows --
[]
-- sql --
SELECT a FROM flat WHERE a >= 90
`
	prep := writeFixture(t, body)

	p, err := NewProfiler()
	if err != nil {
		t.Fatalf("NewProfiler: %v", err)
	}
	defer p.Close()

	rec := p.ProfileFixture("test/flat", prep, "")
	if rec.Err != "" {
		t.Fatalf("unexpected profile error: %s", rec.Err)
	}
	if rec.HasArrayJoin || rec.HasCrossJoin || rec.HasRecursiveCTE {
		t.Errorf("unexpected fan-out operators: array=%v cross=%v rcte=%v",
			rec.HasArrayJoin, rec.HasCrossJoin, rec.HasRecursiveCTE)
	}
	if rec.UncountableLevels != 0 {
		t.Errorf("UncountableLevels = %d, want 0: %v", rec.UncountableLevels, rec.UncountableReasons)
	}
	if rec.FanFactor == nil {
		t.Fatalf("FanFactor = nil, want a measured value of 1.0")
	}
	if *rec.FanFactor != 1 {
		t.Errorf("FanFactor = %.2f, want 1.0 (no fan-out)", *rec.FanFactor)
	}
}

// TestProfileFixture_FoldCostGuardCTEIsMeasured profiles the corpus
// fixtures whose emitted SQL wraps a RangeBucketFanout collapse in the
// fold-cost guard's `WITH _rbf_group_N AS (…)` head — the groupArray-family
// histogram range shapes — and asserts the profiler measures their fan-out
// through the CTE: no uncountable level, a real fan factor. These are the
// exact shapes whose fan-out the release perf gate exists to watch, so an
// unmeasured fan factor there is a hole in the gate, not a null.
func TestProfileFixture_FoldCostGuardCTEIsMeasured(t *testing.T) {
	specDir := filepath.Join("..", "..", "spec")
	p, err := NewProfiler()
	if err != nil {
		t.Fatalf("NewProfiler: %v", err)
	}
	defer p.Close()

	for _, fixture := range []string{
		"promql/exp_histogram_rate_range",
		"promql/histogram_quantile_classic_agg_offset_range",
		"promql/histogram_quantile_native_ladder_offset",
	} {
		t.Run(fixture, func(t *testing.T) {
			path := filepath.Join(specDir, fixture+".txtar")
			c, err := spec.Load(path)
			if err != nil {
				t.Fatalf("load %s: %v", path, err)
			}
			prep, ok, err := spec.PrepareRoundTrip(c)
			if err != nil || !ok {
				t.Fatalf("prepare %s: ok=%v err=%v", fixture, ok, err)
			}
			if !strings.Contains(prep.Query, "_rbf_group_") {
				t.Fatalf("%s no longer emits the fold-cost guard CTE; pick a fixture that does", fixture)
			}
			settings, err := spec.LegacyAnalyzerClause(c, p.version)
			if err != nil {
				t.Fatal(err)
			}
			rec := p.ProfileFixture(fixture, prep, settings)
			if rec.Err != "" {
				t.Fatalf("profile error: %s", rec.Err)
			}
			if rec.UncountableLevels != 0 {
				t.Errorf("UncountableLevels = %d, want 0: %v", rec.UncountableLevels, rec.UncountableReasons)
			}
			if rec.FanFactor == nil {
				t.Fatalf("FanFactor = nil, want a measured value")
			}
			if *rec.FanFactor < 1 {
				t.Errorf("FanFactor = %.2f, want >= 1", *rec.FanFactor)
			}
			t.Logf("%s: fan_factor=%.2f scan_rows=%d peak_intermediate=%d", fixture, *rec.FanFactor, rec.ScanRows, rec.PeakIntermediate)
		})
	}
}

// TestProfileFixture_StampedMergeScanIsCounted profiles a fixture that carries
// the engine's enable_analyzer=0 stamp and scans merge() over tables with
// different columns, and asserts every level is counted. The legacy analyzer
// cannot count that scan in isolation (Code 47), so counting it under the
// stamp leaves the scan uncountable, the fan factor unmeasured and scan_rows 0.
func TestProfileFixture_StampedMergeScanIsCounted(t *testing.T) {
	const fixture = "promql/regex_name_matcher_scans_sum_table"
	p, err := NewProfiler()
	if err != nil {
		t.Fatalf("NewProfiler: %v", err)
	}
	defer p.Close()

	c, err := spec.Load(filepath.Join("..", "..", "spec", fixture+".txtar"))
	if err != nil {
		t.Fatal(err)
	}
	prep, ok, err := spec.PrepareRoundTrip(c)
	if err != nil || !ok {
		t.Fatalf("prepare %s: ok=%v err=%v", fixture, ok, err)
	}
	if !strings.Contains(prep.Query, "merge(currentDatabase()") {
		t.Fatalf("%s no longer scans merge(); pick a stamped fixture that does", fixture)
	}
	settings, err := spec.LegacyAnalyzerClause(c, p.version)
	if err != nil {
		t.Fatal(err)
	}
	if settings == "" {
		t.Fatalf("%s runs without the analyzer stamp on chDB %s; pick a fixture and build that keep it", fixture, p.version)
	}
	rec := p.ProfileFixture(fixture, prep, settings)
	if rec.Err != "" {
		t.Fatalf("profile error: %s", rec.Err)
	}
	if rec.UncountableLevels != 0 {
		t.Errorf("UncountableLevels = %d, want 0: %v", rec.UncountableLevels, rec.UncountableReasons)
	}
	if rec.ScanRows == 0 {
		t.Errorf("ScanRows = 0, want the merge() scan's rows")
	}
}

// TestProfileFixture_RecursiveCTE profiles a recursive CTE and asserts the
// recursive flag fires, max_recursion_depth reflects the closure size, and
// — the point of issue #1519 part 2 — fan_factor is nil rather than a
// fabricated 1.00: the per-level count() decomposition cannot see through
// a RECURSIVE CTE step, so it must admit the fan-out is unmeasured.
func TestProfileFixture_RecursiveCTE(t *testing.T) {
	const body = `-- seed --
CREATE TABLE anchor (n UInt64) ENGINE = MergeTree ORDER BY n;
INSERT INTO anchor VALUES (1);
-- expected_rows --
[]
-- sql --
WITH RECURSIVE walk AS (SELECT n FROM anchor UNION ALL SELECT n + 1 FROM walk WHERE n < 5) SELECT n FROM walk
`
	prep := writeFixture(t, body)

	p, err := NewProfiler()
	if err != nil {
		t.Fatalf("NewProfiler: %v", err)
	}
	defer p.Close()

	rec := p.ProfileFixture("test/rcte", prep, "")
	if rec.Err != "" {
		t.Fatalf("unexpected profile error: %s", rec.Err)
	}
	if !rec.HasRecursiveCTE {
		t.Errorf("HasRecursiveCTE = false, want true")
	}
	// Closure walks n=1..5, five rows.
	if rec.MaxRecursionDepth != 5 {
		t.Errorf("MaxRecursionDepth = %d, want 5", rec.MaxRecursionDepth)
	}
	if rec.UncountableLevels == 0 {
		t.Errorf("UncountableLevels = 0, want > 0: a recursive CTE step is opaque to the decomposition")
	}
	if rec.FanFactor != nil {
		t.Errorf("FanFactor = %.2f, want nil (unmeasured — see issue #1519 part 2)", *rec.FanFactor)
	}
	foundReason := false
	for _, r := range rec.UncountableReasons {
		if r == recursiveCTEUncountableReason {
			foundReason = true
		}
	}
	if !foundReason {
		t.Errorf("UncountableReasons = %v, want it to include the recursive-CTE reason", rec.UncountableReasons)
	}
}

// TestSortByFanFactor pins the descending ordering used by the nightly
// step-summary, including that an unmeasured (nil) fan_factor sorts
// first — ahead of every measured value, since an unknown fan-out is at
// least as much of a risk signal as a known-bad one.
func TestSortByFanFactor(t *testing.T) {
	recs := []Record{
		{Fixture: "a", FanFactor: new(float64(2))},
		{Fixture: "b", FanFactor: new(float64(10))},
		{Fixture: "c", FanFactor: new(float64(5))},
		{Fixture: "d", FanFactor: nil},
	}
	SortByFanFactor(recs)
	if recs[0].Fixture != "d" || recs[1].Fixture != "b" || recs[2].Fixture != "c" || recs[3].Fixture != "a" {
		t.Errorf("sort order = %s,%s,%s,%s; want d,b,c,a",
			recs[0].Fixture, recs[1].Fixture, recs[2].Fixture, recs[3].Fixture)
	}
}

// TestProfileCorpusFixture_RecordsEachFailure profiles a fixture that does
// not load, one that is not a round trip, and a stamped one whose analyzer
// stamp cannot be resolved against the chDB version, and asserts each lands
// in its record's Err, under its own identity, rather than being profiled.
func TestProfileCorpusFixture_RecordsEachFailure(t *testing.T) {
	p, err := NewProfiler()
	if err != nil {
		t.Fatalf("NewProfiler: %v", err)
	}
	defer p.Close()

	notRoundTrip := filepath.Join(t.TempDir(), "query_only.txtar")
	if err := os.WriteFile(notRoundTrip, []byte("-- query.promql --\nup\n"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	stamped := filepath.Join("..", "..", "spec", "promql", "regex_name_matcher_scans_sum_table.txtar")
	unresolvable := *p
	unresolvable.version = "not-a-version"
	for _, c := range []struct {
		name     string
		profiler *Profiler
		path     string
		wantErr  string
	}{
		{"missing", p, filepath.Join(t.TempDir(), "missing.txtar"), "load: "},
		{"not a round trip", p, notRoundTrip, "prepare: ok=false err=<nil>"},
		{"unresolvable stamp", &unresolvable, stamped, `settings: ClickHouse version "not-a-version" does not parse`},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := c.profiler.profileCorpusFixture(c.name, c.path)
			if rec.Fixture != c.name || !strings.HasPrefix(rec.Err, c.wantErr) {
				t.Fatalf("record = {Fixture: %q, Err: %q}, want {Fixture: %q, Err: %q…}", rec.Fixture, rec.Err, c.name, c.wantErr)
			}
		})
	}
}
