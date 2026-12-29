package logql

import (
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	syntax "github.com/tsouza/cerberus/internal/logql/lsyntax"
	"github.com/tsouza/cerberus/internal/schema"
)

// seriesIdentityOf is the SQL of the identity the one range window of q keeps
// its series under.
func seriesIdentityOf(t *testing.T, q string) string {
	t.Helper()
	var out []string
	chplan.Walk(logPlan(t, q, LowerOpts{}), func(n chplan.Node) bool {
		if w, ok := n.(*chplan.RangeWindow); ok {
			for _, p := range w.Input.(*chplan.Project).Projections {
				if p.Alias == schema.DefaultOTelLogs().ResourceAttributesColumn {
					out = append(out, emittedSQL(t, p.Expr))
				}
			}
		}
		return true
	})
	if len(out) != 1 {
		t.Fatalf("%s has %d identities", q, len(out))
	}
	return out[0]
}

// TestSeriesIdentityHoldsWhatItsReaderNeeds: a sum of what adds up keeps no
// series apart by a label it does not group by, an aggregation that needs them
// apart keeps the hash of the labels, and any other reader the labels.
func TestSeriesIdentityHoldsWhatItsReaderNeeds(t *testing.T) {
	t.Parallel()
	const count, unwrap = `count_over_time({TraceId=~"a.+"}[5m])`, `({TraceId=~"a.+"} | logfmt | unwrap n [5m])`
	const merged, hashed, whole = "merged", "hashed", "whole"
	for q, want := range map[string]string{
		`sum(` + count + `)`:                             merged,
		`sum by (job) (` + count + `)`:                   merged,
		`sum(rate({TraceId=~"a.+"}[5m]) * 60)`:           merged,
		`sum(60 * bytes_rate({TraceId=~"a.+"}[5m]) / 2)`: merged,
		`sum(` + count + ` > 0)`:                         merged,
		`sum(` + count + ` >= 0)`:                        merged,
		`sum(rate({TraceId=~"a.+"}[5m]) != 0)`:           merged,
		`sum(` + count + ` > 1)`:                         hashed,
		`sum(` + count + ` > bool 0)`:                    hashed,
		`sum(` + count + ` < 0)`:                         hashed,
		`sum(` + count + ` / 0)`:                         hashed,
		`sum(` + count + ` + 1)`:                         hashed,
		`sum(2 / ` + count + `)`:                         hashed,
		`sum(bytes_over_time({TraceId=~"a.+"}[5m]) > 0)`: hashed,
		`sum(rate` + unwrap + ` > 0)`:                    hashed,
		`sum(max_over_time` + unwrap + `)`:               hashed,
		`max(` + count + `)`:                             hashed,
		`count(` + count + `)`:                           hashed,
		`max by (job) (` + count + `)`:                   hashed,
		`max(count_over_time({job="a"} | logfmt [5m]))`:  hashed,
		count:                               whole,
		`topk(2, ` + count + `)`:            whole,
		`sort(` + count + `)`:               whole,
		`sum without (job) (` + count + `)`: whole,
		`max without (job) (` + count + `)`: whole,
		`sum(label_replace(` + count + `, "x", "", "", ""))`: whole,
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			sql, got := seriesIdentityOf(t, q), whole
			switch {
			case strings.Contains(sql, "sipHash128("):
				got = hashed
			case !strings.Contains(sql, "TraceId"):
				got = merged
			}
			if strings.Contains(q, "logfmt") && !strings.Contains(q, "TraceId") && got == merged {
				got = whole
			}
			if got != want {
				t.Errorf("the identity is %s, want %s\n%s", got, want, sql)
			}
		})
	}

	// A label with one value tells no series apart, and a level that a stage
	// wrote only does for a reader that does not merge them.
	if sql := seriesIdentityOf(t, `max(count_over_time({TraceId="abc"}[5m]))`); strings.Contains(sql, "abc") || strings.Contains(sql, "sipHash128(") {
		t.Errorf("the identity holds a constant: %s", sql)
	}
	if sql := seriesIdentityOf(t, `max(count_over_time({TraceId="abc"} | drop TraceId="abd" [5m]))`); !strings.Contains(sql, "sipHash128(") {
		t.Errorf("the identity merges series a stage told apart: %s", sql)
	}
	const written = `(count_over_time({job="a"} | label_format detected_level="{{.pod}}" [5m]))`
	if sql := seriesIdentityOf(t, `sum`+written); strings.Contains(sql, "map('detected_level'") {
		t.Errorf("the identity holds a written level nobody reads: %s", sql)
	}
	if sql := seriesIdentityOf(t, `sum by (detected_level)`+written); !strings.Contains(sql, "map('detected_level'") {
		t.Errorf("the identity lacks the level the sum groups by: %s", sql)
	}
}

// TestSeriesIdentityReadsNamedLabelsOnce: a label that is read by name adds to the
// identity of the stored labels only the places that a record can hold it in
// beside them.
func TestSeriesIdentityReadsNamedLabelsOnce(t *testing.T) {
	t.Parallel()
	const (
		level  = "map('detected_level', `_logql_detected_level`)"
		stored = "mapFilter((k, v) -> (v != ''), `ResourceAttributes`)"
	)
	for q, want := range map[string]string{
		`count_over_time({job="a"}[5m])`:                                          level,
		`max by (job) (count_over_time({job="a"}[5m]))`:                           level,
		`max by (job, job) (count_over_time({job=~"a.*", job!=""}[5m]))`:          level,
		`label_replace(count_over_time({job="a"}[5m]), "x", "$1", "job", "(.*)")`: level,
		// The metadata is read at the scan.
		`max by (zone) (count_over_time({job="a", zone!="x"}[5m]))`: "mapFilter((k, v) -> (v != ''), map('detected_level', `_logql_detected_level`, 'zone', `_logql_scan_key_0`))",
	} {
		if got := seriesIdentityOf(t, q); got != `mapSort(mapUpdate(`+want+`, `+stored+`))` {
			t.Errorf("%s\n%s\nwant the stored labels and %s", q, got, want)
		}
	}
	// What a stage wrote or a column holds is not in the stored labels.
	for _, q := range []string{
		`max by (zone) (count_over_time({job="a"} | drop zone [5m]))`,
		`max by (zone) (count_over_time({job="a"} | logfmt [5m]))`,
		`max by (zone) (count_over_time({TraceId=~"a.+"}[5m]))`,
		`max by (TraceId) (count_over_time({job="a"}[5m]))`,
		`max by (level) (count_over_time({job="a"}[5m]))`,
		`max by (__error__) (count_over_time({job="a"}[5m]))`,
	} {
		if got := seriesIdentityOf(t, q); strings.HasSuffix(got, stored+`))`) {
			t.Errorf("%s: the identity is that of the stored labels\n%s", q, got)
		}
	}
}

// TestMatchedLabels: the labels a selector tells of are those of a top-level
// column that a matcher requires to hold something.
func TestMatchedLabels(t *testing.T) {
	t.Parallel()
	for selector, want := range map[string]string{
		`{TraceId="a"}`:                    `TraceId='a'`,
		`{TraceId=~"a.+", TraceId="a"}`:    `TraceId='a'`,
		`{TraceId="a", TraceId=~"a.+"}`:    `TraceId='a'`,
		`{service_name!="", TraceId="a"}`:  `service_name TraceId='a'`,
		`{SeverityNumber!~"^$"}`:           `SeverityNumber`,
		`{TraceId!="a", job="x"}`:          ``,
		`{TraceId=~"a|", job="x"}`:         ``,
		`{detected_level="info", job="x"}`: ``,
		`{k8s_pod_name="p"}`:               ``,
	} {
		pipe, ok := mustParseLogQL(t, selector).(*syntax.MatchersExpr)
		if !ok {
			t.Fatalf("%s is no selector", selector)
		}
		var got []string
		for _, l := range matchedLabels(pipe, schema.DefaultOTelLogs()) {
			text := l.name
			if value, ok := l.value.(*chplan.LitString); ok {
				text += "='" + value.V + "'"
			}
			if _, ok := l.value.(*chplan.LitString); ok != l.constant() {
				t.Errorf("%s: %s is constant: %v", selector, l.name, l.constant())
			}
			got = append(got, text)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s matches %q, want %q", selector, got, want)
		}
	}
}

// TestLevelGroupKeys: `level` is a key of its own where a stage or an inner
// aggregation made it one, and the derived level elsewhere.
func TestLevelGroupKeys(t *testing.T) {
	t.Parallel()
	const count = `count_over_time({job="a"} STAGES [5m])`
	for q, want := range map[string]bool{
		count: false,
		strings.Replace(count, "STAGES", `| drop level`, 1):                               true,
		strings.Replace(count, "STAGES", `| drop level="a"`, 1):                           true,
		strings.Replace(count, "STAGES", `| keep level`, 1):                               true,
		strings.Replace(count, "STAGES", `| keep job`, 1):                                 false,
		strings.Replace(count, "STAGES", `| label_format level=job`, 1):                   true,
		strings.Replace(count, "STAGES", `| label_format x=level`, 1):                     true,
		strings.Replace(count, "STAGES", `| label_format x="level"`, 1):                   false,
		strings.Replace(count, "STAGES", `| label_format detected_level=job`, 1):          true,
		strings.Replace(count, "STAGES", `| drop detected_level`, 1):                      true,
		`max by (level) (` + count + `)`:                                                  true,
		`max by (job) (` + count + `)`:                                                    false,
		`max(` + strings.Replace(count, "STAGES", `| drop level`, 1) + `)`:                false,
		`max without (job) (` + strings.Replace(count, "STAGES", `| drop level`, 1) + `)`: true,
		`topk(1, max by (level) (` + count + `))`:                                         true,
		`2 * max by (level) (` + count + `)`:                                              true,
		`max by (level) (` + count + `) > 1`:                                              true,
		`label_replace(` + count + `, "level", "$1", "job", "(.*)")`:                      true,
	} {
		q = strings.Replace(q, " STAGES", "", 1)
		if got := holdsLevelLabel(mustParseLogQL(t, q)); got != want {
			t.Errorf("%s holds a label level: %v, want %v", q, got, want)
		}
	}
	groups := []string{"job", "level"}
	if got := groupKeys(groups, false); !slices.Equal(got, []string{"job", DetectedLevelLabel}) {
		t.Errorf("the derived level is under %v", got)
	}
	if got := groupKeys(groups, true); !slices.Equal(got, groups) {
		t.Errorf("a label level is under %v", got)
	}
	if got := excludedKeys(groups, false); !slices.Contains(got, DetectedLevelLabel) || !slices.Contains(got, "level") {
		t.Errorf("without (level) excludes %v", got)
	}
	if got := excludedKeys(groups, true); slices.Contains(got, DetectedLevelLabel) {
		t.Errorf("without (level) excludes %v beside a label level", got)
	}
}
