package spec

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/schema"
)

const (
	probeQueryMemoryCap       = int64(1 << 30)
	probeResultCacheIngestLag = 5 * time.Minute
	probeResultCacheTTL       = 5 * time.Minute
)

// FormatQuerySettings snapshots eligibility with every optional plan-dependent
// rule enabled. This is a deterministic capability profile, not a claim that a
// deployed server supports every setting. It names no query language, which
// only the adaptive-aggregator rule reads, and that rule is off here. These settings are recorded; the
// round-trip runner and the perf profiler execute only the enable_analyzer
// stamp from them, through [LegacyAnalyzerClause].
func FormatQuerySettings(plan chplan.Node) string {
	probe := engine.ProbeQuerySettings(plan, "", engine.SettingsRules{
		OptimizeAggregationInOrder:  true,
		ConditionCache:              true,
		TraceIDBitmapFilter:         true,
		LogCommentShape:             true,
		ResultCache:                 true,
		LazyMaterialization:         true,
		JoinSpill:                   true,
		ExpHistogramTwoLevel:        true,
		ClassicBucketLayoutTwoLevel: true,
		ResultCacheIngestLag:        probeResultCacheIngestLag,
		ResultCacheTTL:              probeResultCacheTTL,
		Now:                         func() time.Time { return time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC) },
		Metrics:                     schema.DefaultOTelMetrics(),
		Logs:                        schema.DefaultOTelLogs(),
		Traces:                      schema.DefaultOTelTraces(),
	}, probeQueryMemoryCap, chsql.SchemaStrategies{})
	sort.Strings(probe.EnabledOpts)
	lines := []string{"enabled_opts=" + strings.Join(probe.EnabledOpts, ",")}
	for key, value := range probe.Settings {
		lines = append(lines, fmt.Sprintf("%s=%v", key, value))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n") + "\n"
}

// LegacyAnalyzerClause returns the SETTINGS clause that runs c's query under
// the analyzer cerberus's engine chooses for the ClickHouse build version, or
// "". The round-trip runner and the perf profiler both execute a fixture's
// query through it, so the two run the same plan.
//
// The engine stamps enable_analyzer=0 on a plan reaching the native-histogram
// machinery unless the server build withholds it: the analyzer is mandatory
// there (chopt.AnalyzerMandatory) or runs those plans faster
// (chopt.NativeHistogramAnalyzerFaster). A fixture's `-- settings --` section
// is FormatQuerySettings's read-out of that stamp, resolved with both of
// those build facts at their zero value, which keeps the stamp. This resolves
// the same two facts for version, through the same chopt predicates the
// engine's fleet probe uses, and applies the recorded enable_analyzer=0 only
// when that build keeps the stamp. A recorded section is therefore never
// replayed on a build the engine would not stamp.
func LegacyAnalyzerClause(c *Case, version string) (string, error) {
	recorded, _ := c.Section("settings")
	if !slices.Contains(strings.Split(recorded, "\n"), "enable_analyzer=0") {
		return "", nil
	}
	v, ok := chopt.ParseVersion(version)
	if !ok {
		return "", fmt.Errorf("ClickHouse version %q does not parse", version)
	}
	if chopt.AnalyzerMandatory(v) || chopt.NativeHistogramAnalyzerFaster(v) {
		return "", nil
	}
	return " SETTINGS enable_analyzer=0", nil
}
