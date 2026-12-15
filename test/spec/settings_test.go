package spec

import (
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/txtar"

	"github.com/tsouza/cerberus/internal/chplan"
)

func TestFormatQuerySettings(t *testing.T) {
	const queryLimit = int64(20)
	plan := &chplan.Limit{
		Count: queryLimit,
		Input: &chplan.OrderBy{
			Input: &chplan.Scan{Table: "otel_traces"},
			Keys:  []chplan.OrderKey{{Expr: &chplan.ColumnRef{Name: "Timestamp"}, Desc: true}},
		},
	}
	got := FormatQuerySettings(plan)
	const enabledOptions = "enabled_opts=aggregation_in_order,classic_bucket_layout_two_level,condition_cache,exp_histogram_two_level,join_spill,lazy_materialization,native_histogram_legacy_analyzer,result_cache,trace_id_bitmap_filter\n"
	if !strings.Contains(got, enabledOptions) {
		t.Errorf("settings do not record the resolved feature profile:\n%s", got)
	}
	if !strings.Contains(got, "query_plan_optimize_lazy_materialization=1\n") {
		t.Fatalf("settings probe did not activate on the eligible shape:\n%s", got)
	}
	if lines := strings.Split(strings.TrimSpace(got), "\n"); !sort.StringsAreSorted(lines) {
		t.Errorf("settings are not sorted:\n%s", got)
	}
	if again := FormatQuerySettings(plan); again != got {
		t.Errorf("settings changed between probes:\n%s\n%s", got, again)
	}
}

func TestLegacyAnalyzerClause(t *testing.T) {
	const (
		stamped   = "-- settings --\nenable_analyzer=0\nenabled_opts=\n"
		unstamped = "-- settings --\nenabled_opts=\n"
		// keepsStamp is chDB's own build: neither analyzer-mandatory nor
		// native-histogram-analyzer-faster.
		keepsStamp = "26.5.1.1"
		faster     = "26.8.10.6"
		mandatory  = "26.9.1.1"
	)
	caseOf := func(sections string) *Case { return &Case{archive: txtar.Parse([]byte(sections))} }
	for _, tc := range []struct {
		name, sections, version, want string
	}{
		{"stamp kept on a build that keeps it", stamped, keepsStamp, " SETTINGS enable_analyzer=0"},
		{"stamp withheld where the analyzer is faster", stamped, faster, ""},
		{"stamp withheld where the analyzer is mandatory", stamped, mandatory, ""},
		{"no recorded stamp", unstamped, keepsStamp, ""},
		{"no settings section", "-- sql --\nSELECT 1\n", keepsStamp, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LegacyAnalyzerClause(caseOf(tc.sections), tc.version)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("LegacyAnalyzerClause = %q, want %q", got, tc.want)
			}
		})
	}
	if _, err := LegacyAnalyzerClause(caseOf(stamped), "not-a-version"); err == nil {
		t.Error("LegacyAnalyzerClause accepted an unparseable version")
	}
}
