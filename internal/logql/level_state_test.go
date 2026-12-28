package logql

import (
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// filtersAfterSelector are the filters query emits on top of its selector
// and its time range.
func filtersAfterSelector(t *testing.T, query string) []string {
	t.Helper()
	return slices.DeleteFunc(emittedFilters(t, logPlan(t, query, LowerOpts{})), func(f string) bool {
		return f == "(`ResourceAttributes`['job'] = 'j')" || strings.HasPrefix(f, "(`Timestamp` ")
	})
}

// TestLevelFilterComparesTheLabelTheStagesLeft pins the predicate of a
// detected_level filter after stages that delete, keep or write the label: a
// row that lost it compares as the empty string, a row a stage wrote it on
// compares what was written, and a filter every row passes is no filter.
func TestLevelFilterComparesTheLabelTheStagesLeft(t *testing.T) {
	t.Parallel()
	const (
		isError = "(`_logql_detected_level` = 'error')"
		isInfo  = "(`_logql_detected_level` = 'info')"
		// The variants of the level, over the source it is normalised from.
		fromError = "has(array('error', 'err'), lower(`_logql_level_source`))"
		fromInfo  = "has(array('info', 'inf', 'information'), lower(`_logql_level_source`))"
		fromWarn  = "has(array('warn', 'wrn', 'warning'), lower(`_logql_level_source`))"
		// The line holds the name a bare logfmt would extract the label by.
		inLine = "(position(`Body`, 'detected_level') > 0)"
		// The line or the resource attributes do.
		stored    = "has(`ResourceAttributes`.`keys`, 'detected_level')"
		mentioned = "(" + inLine + " OR " + stored + ")"
		extracted = "`_logql_labels_1`['detected_level']"
	)
	for pipeline, want := range map[string][]string{
		// The label as it was stored.
		`| drop zone | detected_level="error"`:                          {isError},
		`| keep detected_level | detected_level="error"`:                {isError},
		`| label_format x="y" | detected_level="error"`:                 {isError},
		"| pattern `<detected_level> <_>` | detected_level=\"error\"":   {isError},
		`| drop zone | detected_level="error" or detected_level="info"`: {"(" + isError + " OR " + isInfo + ")"},
		`| drop zone | detected_level!="error"`:                         {"(`_logql_detected_level` != 'error')"},
		// Deleted on every row.
		`| drop detected_level | detected_level="error"`:                               {"false"},
		`| drop detected_level | detected_level!="error"`:                              nil,
		`| drop detected_level | detected_level=~"debug|error"`:                        {"false"},
		`| drop detected_level | detected_level=~"|error"`:                             nil,
		`| keep job | detected_level!~"err.*"`:                                         nil,
		`| label_format lvl=detected_level | detected_level="error"`:                   {"false"},
		`| label_format detected_level=detected_level | detected_level=""`:             nil,
		`| label_format detected_level=job | drop detected_level | detected_level="a"`: {"false"},
		`| drop detected_level | drop detected_level="error" | detected_level="info"`:  {"false"},
		`| drop detected_level | keep detected_level="error" | detected_level="error"`: {"false"},
		// Deleted on some rows.
		`| drop detected_level="error" | detected_level="info"`: {"not(" + fromError + ")", fromInfo},
		`| drop detected_level="error" | detected_level!="info"`: {
			"(not(not(" + fromError + ")) OR not(" + fromInfo + "))",
		},
		`| drop detected_level="error", detected_level="info" | detected_level="warn"`: {
			"not(" + fromError + ")", "not(" + fromInfo + ")", fromWarn,
		},
		`| keep detected_level="error" | detected_level="info"`: {fromError, fromInfo},
		`| drop detected_level="error" | detected_level="error" or detected_level="info"`: {
			"((not(" + fromError + ") AND " + fromError + ") OR (not(" + fromError + ") AND " + fromInfo + "))",
		},
		// Written.
		`| label_format detected_level="debug" | detected_level="debug"`: {"true"},
		`| label_format detected_level="debug" | detected_level="error"`: {"false"},
		`| label_format detected_level="{{.pod}}" | detected_level="error"`: {
			"(if(has(`LogAttributes`.`keys`, 'pod'), `LogAttributes`['pod'], `ResourceAttributes`['pod']) = 'error')",
		},
		`| drop detected_level="info" | label_format detected_level="{{.pod}}" | detected_level="error"`: {
			"(if(has(`ResourceAttributes`.`keys`, 'pod'), `ResourceAttributes`['pod'], `LogAttributes`['pod']) = 'error')",
		},
		// Written on some rows: the others keep the level.
		`| label_format detected_level=job | detected_level="error"`: {
			"if(not(" + hasJob + "), " + fromError + ", (if(if(" + hasJob + ", true, false), " +
				"if(" + hasJob + ", if(has(`LogAttributes`.`keys`, 'job'), `LogAttributes`['job'], `ResourceAttributes`['job']), ''), " +
				"`ResourceAttributes`['detected_level']) = 'error'))",
		},
		`| label_format detected_level="{{ unixToTime .zone }}" | detected_level="error"`: {
			"if(not((`_logql_labels_0_fmt1_err` = '')), " + fromError + ", (`_logql_labels_0`['detected_level'] = 'error'))",
		},
		// Extracted: a parser writes the label itself on a row that lost it.
		`| drop detected_level | logfmt | detected_level="error"`:  {mentioned, "(" + extracted + " = 'error')"},
		`| drop detected_level | logfmt | detected_level!="error"`: {"(`_logql_labels_1`['detected_level'] != 'error')"},
		`| drop detected_level | json | detected_level="error"`:    {"(`_logql_labels_1`['detected_level'] = 'error')"},
		`| drop detected_level | logfmt detected_level="lvl" | detected_level="error"`: {
			"(`_logql_labels_1`['detected_level'] = 'error')",
		},
		`| drop detected_level | logfmt | json | detected_level="error"`:   {"(`_logql_labels_2`['detected_level'] = 'error')"},
		`| drop detected_level | json | logfmt | detected_level="error"`:   {"(`_logql_labels_2`['detected_level'] = 'error')"},
		`| logfmt | drop detected_level | logfmt | detected_level="error"`: {"(`_logql_labels_2`['detected_level'] = 'error')"},
		`| drop detected_level | line_format "{{.pod}}" | logfmt | detected_level="error"`: {
			"((position(`_logql_line_1`, 'detected_level') > 0) OR " + stored + ")", "(`_logql_labels_2`['detected_level'] = 'error')",
		},
		`| drop detected_level | logfmt | label_format detected_level=zone | detected_level="error"`: {
			"(if(if((mapContains(`_logql_labels_1`, 'zone') OR has(`LogAttributes`.`keys`, 'zone')), true, false), if((mapContains(`_logql_labels_1`, 'zone') OR has(`LogAttributes`.`keys`, 'zone')), if(mapContains(`_logql_labels_1`, 'zone'), `_logql_labels_1`['zone'], `LogAttributes`['zone']), ''), " + extracted + ") = 'error')",
		},
		`| drop detected_level="error" | logfmt | detected_level!="info"`: {
			"(not(not(" + fromError + ")) OR not(" + fromInfo + "))",
			"if(not(" + fromError + "), not(" + fromInfo + "), (" + extracted + " != 'info'))",
		},
		`| drop detected_level="error" | json | detected_level="info"`: {
			"(not(not(" + fromError + ")) OR " + fromInfo + ")",
			"if(not(" + fromError + "), " + fromInfo + ", (" + extracted + " = 'info'))",
		},
		`| drop detected_level="error" | logfmt | drop detected_level="q" | detected_level="p"`: {
			"if((not(" + fromError + ") AND not(has(array('q'), `_logql_level_source`))), has(array('p'), `_logql_level_source`), " + mentioned + ")",
			"if((not(" + fromError + ") AND not(has(array('q'), `_logql_level_source`))), has(array('p'), `_logql_level_source`), " +
				"(if(not((" + extracted + " = 'q')), " + extracted + ", '') = 'p'))",
		},
		`| logfmt | drop detected_level="error" | detected_level="info"`: {
			"not(" + fromError + ")", fromInfo,
		},
		`| logfmt | label_format detected_level="{{.zone}}" | drop detected_level="q" | detected_level="p"`: {
			"(if(not((" + parsedZone + " = 'q')), " + parsedZone + ", '') = 'p')",
		},
		`| logfmt | label_format detected_level="{{.zone}}" | keep detected_level="q" | detected_level="p"`: {
			"(if((" + parsedZone + " = 'q'), " + parsedZone + ", '') = 'p')",
		},
		`| drop detected_level | logfmt | drop detected_level="q" | keep detected_level | detected_level="p"`: {
			mentioned,
			"(if(not((`_logql_labels_1`['detected_level'] = 'q')), `_logql_labels_1`['detected_level'], '') = 'p')",
		},
		// Written again, and extracted again, after a stage deleted it on some rows.
		`| logfmt | label_format detected_level="{{.pod}}" | drop detected_level="q" | label_format detected_level="{{.zone}}" | detected_level="p"`: {
			"(" + parsedZone + " = 'p')",
		},
		// A row that kept its level is decided before the parser reads its line,
		// and one that lost it where a bare logfmt cannot extract the label.
		`| drop detected_level="error" | logfmt | detected_level="info"`: {
			"if(not(" + fromError + "), " + fromInfo + ", " + mentioned + ")",
			"if(not(" + fromError + "), " + fromInfo + ", (`_logql_labels_1`['detected_level'] = 'info'))",
		},
		`| drop detected_level="error" | logfmt | label_format detected_level="{{.zone}}" | detected_level="info"`: {
			"(if(mapContains(`_logql_labels_1`, 'zone'), `_logql_labels_1`['zone'], `LogAttributes`['zone']) = 'info')",
		},
		`| label_format detected_level="{{.pod}}" | drop detected_level="q" | logfmt | detected_level="p"`: {
			"(`_logql_labels_2`['detected_level'] = 'p')",
		},
		// Moved to another name, from the level or from what a stage wrote.
		`| drop detected_level="error" | label_format zone=detected_level | drop job | zone=""`: {
			"(if((if(not(" + fromError + "), true, false) OR has(`ResourceAttributes`.`keys`, 'zone')), " +
				"if(if(not(" + fromError + "), true, false), " +
				"if(not(" + fromError + "), if(not(" + fromError + "), `_logql_detected_level`, ''), ''), " +
				"`ResourceAttributes`['zone']), " + storedZone + ") = '')",
		},
	} {
		t.Run(pipeline, func(t *testing.T) {
			t.Parallel()
			assertFilters(t, `{job="j"} `+pipeline, want)
		})
	}
}

// storedZone and storedJob are the values the table stores under zone and
// job, as read after a stage: the stream label, then structured metadata. hasJob is whether it
// stores job.
const (
	storedZone = "if(has(`ResourceAttributes`.`keys`, 'zone'), `ResourceAttributes`['zone'], `LogAttributes`['zone'])"
	storedJob  = "if(has(`ResourceAttributes`.`keys`, 'job'), `ResourceAttributes`['job'], `LogAttributes`['job'])"
	// parsedZone is the value of zone in the maps a first parser left.
	parsedZone = "if(mapContains(`_logql_labels_0`, 'zone'), `_logql_labels_0`['zone'], `LogAttributes`['zone'])"
	hasJob     = "(has(`ResourceAttributes`.`keys`, 'job') OR has(`LogAttributes`.`keys`, 'job'))"
)

// assertFilters asserts that query filters on want, whatever the order.
func assertFilters(t *testing.T, query string, want []string) {
	t.Helper()
	got := slices.Sorted(slices.Values(filtersAfterSelector(t, query)))
	want = slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		t.Errorf("the filters are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestLabelFilterFollowsTheLabelByName pins the predicate of a filter on a
// label the table can store under a dotted spelling, after stages that
// delete, keep, move or write it: every spelling is read, once, in the maps
// the table stores, and what the stages did is applied to that value.
func TestLabelFilterFollowsTheLabelByName(t *testing.T) {
	t.Parallel()
	const (
		stored = "if(((has(`ResourceAttributes`.`keys`, 'k8s_pod') OR has(`ResourceAttributes`.`keys`, 'k8s.pod')) OR has(`ResourceAttributes`.`keys`, 'k8s/pod')), " +
			"if(has(`ResourceAttributes`.`keys`, 'k8s_pod'), `ResourceAttributes`['k8s_pod'], if(has(`ResourceAttributes`.`keys`, 'k8s.pod'), `ResourceAttributes`['k8s.pod'], `ResourceAttributes`['k8s/pod'])), " +
			"if(has(`LogAttributes`.`keys`, 'k8s_pod'), `LogAttributes`['k8s_pod'], if(has(`LogAttributes`.`keys`, 'k8s.pod'), `LogAttributes`['k8s.pod'], `LogAttributes`['k8s/pod'])))"
		is = "(" + stored + " = 'p')"
		// written is the label a rename wrote over a deleted one.
		written = "(if(if(" + hasJob + ", true, false), if(if(" + hasJob + ", true, false), if(" + hasJob + ", " + storedJob + ", ''), ''), '') = 'p')"
		// parsed is the label in the maps a parser left.
		parsed = "(if(((mapContains(`_logql_labels_0`, 'k8s_pod') OR mapContains(`_logql_labels_0`, 'k8s.pod')) OR mapContains(`_logql_labels_0`, 'k8s/pod')), " +
			"if(mapContains(`_logql_labels_0`, 'k8s_pod'), `_logql_labels_0`['k8s_pod'], if(mapContains(`_logql_labels_0`, 'k8s.pod'), `_logql_labels_0`['k8s.pod'], `_logql_labels_0`['k8s/pod'])), " +
			"if(has(`LogAttributes`.`keys`, 'k8s_pod'), `LogAttributes`['k8s_pod'], if(has(`LogAttributes`.`keys`, 'k8s.pod'), `LogAttributes`['k8s.pod'], `LogAttributes`['k8s/pod']))) = 'p')"
		// extracted is the start of a read of the map the parser built.
		extracted = "(if(mapContains(`_logql_labels_0`, "
	)
	for pipeline, want := range map[string]string{
		`| drop zone | k8s_pod="p"`:           is,
		`| keep zone, k8s_pod | k8s_pod="p"`:  is,
		`| label_format x="y" | k8s_pod="p"`:  is,
		"| pattern `<x> <_>` | k8s_pod=\"p\"": is,
		// Deleted.
		`| drop k8s_pod | k8s_pod="p"`:                            "false",
		`| keep zone | k8s_pod="p"`:                               "false",
		`| label_format x=k8s_pod | k8s_pod="p"`:                  "false",
		`| label_format x=k8s_pod | drop zone | k8s_pod="p"`:      "false",
		`| drop k8s_pod="q" | k8s_pod="p"`:                        "(if(not((" + stored + " = 'q')), " + stored + ", '') = 'p')",
		`| drop zone="q", k8s_pod="q" | k8s_pod="p"`:              "(if(not((" + stored + " = 'q')), " + stored + ", '') = 'p')",
		`| keep k8s_pod="q" | k8s_pod="p"`:                        "(if((" + stored + " = 'q'), " + stored + ", '') = 'p')",
		`| label_format k8s_pod="v" | k8s_pod="p"`:                "false",
		`| label_format x=k8s_pod, k8s_pod=job | k8s_pod="p"`:     written,
		`| drop k8s_pod | label_format k8s_pod=job | k8s_pod="p"`: written,
		// Known only from the row's maps.
		"| pattern `<k8s_pod> <_>` | drop zone | k8s_pod=\"p\"": parsed,
		`| logfmt | drop zone | k8s_pod="p"`:                    parsed,
		`| logfmt | label_format x="y" | k8s_pod="p"`:           parsed,
		`| logfmt | drop zone | pod="p"`:                        "(if(mapContains(`_logql_labels_0`, 'pod'), `_logql_labels_0`['pod'], `LogAttributes`['pod']) = 'p')",
		`| logfmt | drop zone="q" | keep zone="q" | zone="p"`:   "(if((if(not((" + parsedZone + " = 'q')), " + parsedZone + ", '') = 'q'), if(not((" + parsedZone + " = 'q')), " + parsedZone + ", ''), '') = 'p')",
		"| pattern `<k8s_pod> <_>` | k8s_pod_extracted=\"p\"":   extracted + "'k8s_pod_extracted')",
		`| logfmt | k8s_pod="p"`:                                extracted + "'k8s_pod')",
		"| pattern `<x> <_>` | label_format x=job | x=\"p\"": "(if((if((mapContains(`ResourceAttributes`, 'job') OR has(`LogAttributes`.`keys`, 'job')), true, false) OR mapContains(`_logql_labels_0`, 'x')), " +
			"if(if((mapContains(`ResourceAttributes`, 'job') OR has(`LogAttributes`.`keys`, 'job')), true, false), if((mapContains(`ResourceAttributes`, 'job') OR has(`LogAttributes`.`keys`, 'job')), if(mapContains(`ResourceAttributes`, 'job'), `ResourceAttributes`['job'], `LogAttributes`['job']), ''), `_logql_labels_0`['x']), " +
			"if(not((mapContains(`ResourceAttributes`, 'job') OR has(`LogAttributes`.`keys`, 'job'))), `LogAttributes`['x'], '')) = 'p')",
		`| drop zone | __error__="p"`:          "(if(has(`ResourceAttributes`.`keys`, '__error__'), `ResourceAttributes`['__error__'], `LogAttributes`['__error__']) = 'p')",
		`| drop zone | __error_details__="p"`:  "(if(has(`ResourceAttributes`.`keys`, '__error_details__'), `ResourceAttributes`['__error_details__'], `LogAttributes`['__error_details__']) = 'p')",
		`| drop zone | __preserve_error__="p"`: "(if(has(`ResourceAttributes`.`keys`, '__preserve_error__'), `ResourceAttributes`['__preserve_error__'], `LogAttributes`['__preserve_error__']) = 'p')",
	} {
		t.Run(pipeline, func(t *testing.T) {
			t.Parallel()
			got := filtersAfterSelector(t, `{job="j"} `+pipeline)
			if len(got) != 1 || (got[0] != want && (!strings.HasPrefix(want, extracted) || !strings.HasPrefix(got[0], want))) {
				t.Errorf("the filters are\n%s\nwant\n%s", strings.Join(got, "\n"), want)
			}
		})
	}
}

// TestRenameTakesTheLabelWhereTheRowHasIt pins the condition under which
// `| label_format x=<label>` sets x: the row still has the label, under any
// spelling, after what the stages before did to it.
func TestRenameTakesTheLabelWhereTheRowHasIt(t *testing.T) {
	t.Parallel()
	const (
		held = "(((mapContains(`ResourceAttributes`, 'k8s_pod') OR ((mapContains(`LogAttributes`, 'k8s_pod') OR mapContains(`LogAttributes`, 'k8s.pod')) OR mapContains(`LogAttributes`, 'k8s/pod'))) " +
			"OR mapContains(`ResourceAttributes`, 'k8s.pod')) OR mapContains(`ResourceAttributes`, 'k8s/pod'))"
		value = "if(((mapContains(`ResourceAttributes`, 'k8s_pod') OR mapContains(`ResourceAttributes`, 'k8s.pod')) OR mapContains(`ResourceAttributes`, 'k8s/pod')), " +
			"if(mapContains(`ResourceAttributes`, 'k8s_pod'), `ResourceAttributes`['k8s_pod'], if(mapContains(`ResourceAttributes`, 'k8s.pod'), `ResourceAttributes`['k8s.pod'], `ResourceAttributes`['k8s/pod'])), " +
			"if(mapContains(`LogAttributes`, 'k8s_pod'), `LogAttributes`['k8s_pod'], if(mapContains(`LogAttributes`, 'k8s.pod'), `LogAttributes`['k8s.pod'], `LogAttributes`['k8s/pod'])))"
		leftLevel = "not(has(array('error', 'err'), lower(`_logql_level_source`)))"
	)
	for pipeline, want := range map[string]string{
		`| label_format x=k8s_pod`:                                               held,
		`| drop zone | label_format x=k8s_pod`:                                   held,
		`| drop k8s_pod="q" | label_format x=k8s_pod`:                            "(" + held + " AND not((" + value + " = 'q')))",
		`| label_format zone=job | label_format x=zone`:                          "(mapContains(`_logql_labels_0`, 'zone') OR (mapContains(`ResourceAttributes`, 'zone') OR mapContains(`LogAttributes`, 'zone')))",
		`| logfmt | drop zone | label_format x=pod`:                              "(mapContains(`_logql_labels_0`, 'pod') OR mapContains(`LogAttributes`, 'pod'))",
		`| drop detected_level="error" | label_format x=detected_level`:          leftLevel,
		`| drop detected_level="error" | logfmt | label_format x=detected_level`: "(" + leftLevel + " OR mapContains(`_logql_labels_1`, 'detected_level'))",
	} {
		t.Run(pipeline, func(t *testing.T) {
			t.Parallel()
			sql := emittedStatement(t, logPlan(t, `{job="j"} `+pipeline, LowerOpts{}))
			if set := "if(" + want + ", map('x', "; !strings.Contains(sql, set) {
				t.Errorf("the statement is\n%s\nwant it to hold\n%s", sql, set)
			}
		})
	}
}

// TestRenameDeletesTheLabelItMoves pins the keys of the labels map a rename
// deletes: every spelling its source can be stored under, and after a parser,
// whose names are known only per row, the source's own name.
func TestRenameDeletesTheLabelItMoves(t *testing.T) {
	t.Parallel()
	const everySpelling = "mapFilter((k, v) -> not((((k = 'k8s_pod') OR (k = 'k8s.pod')) OR (k = 'k8s/pod'))), mapUpdate("
	for query, want := range map[string]string{
		`{job="j"} | drop zone | label_format x=k8s_pod`:           everySpelling,
		"{job=\"j\"} | pattern `<y> <_>` | label_format x=k8s_pod": everySpelling,
		`{job="j"} | logfmt | label_format x=k8s_pod`:              "mapFilter((k, v) -> not((k = 'k8s_pod')), mapUpdate(",
	} {
		if got := emittedColumn(t, logPlan(t, query, LowerOpts{}), "_logql_labels_1"); !strings.HasPrefix(got, want) {
			t.Errorf("%s: the labels are\n%s\nwant them to start\n%s", query, got, want)
		}
	}
}

// TestDropMatcherComparesTheLevelsSource pins what a `| drop` matcher on
// detected_level compares after a stage took the level off some rows: the
// source of the level, and not the level itself, which holds that source
// once for every level there is.
func TestDropMatcherComparesTheLevelsSource(t *testing.T) {
	t.Parallel()
	got := emittedColumn(t, logPlan(t, `{job="j"} | drop detected_level="error" | drop detected_level="info"`, LowerOpts{}), "_logql_labels_1")
	if got == "" || strings.Contains(got, "_logql_detected_level") {
		t.Errorf("the labels are %q, want them to read the level's source alone", got)
	}
}

// TestDropMatcherReadsTheDottedSpellingAfterAParser pins that a `| drop`
// matcher compares a stream label a parser kept under its dotted spelling: a
// matcher accepting the empty value must not find the label empty.
func TestDropMatcherReadsTheDottedSpellingAfterAParser(t *testing.T) {
	t.Parallel()
	got := emittedColumn(t, logPlan(t, `{job="j"} | logfmt | drop k8s_pod=""`, LowerOpts{}), "_logql_labels_1")
	if want := "`_logql_labels_0`['k8s.pod']"; !strings.Contains(got, want) {
		t.Errorf("the labels are\n%s\nwant them to read %s", got, want)
	}
}

// TestMapReadWithoutStructuredMetadata pins that a schema without structured
// metadata reads a label in the labels map alone.
func TestMapReadWithoutStructuredMetadata(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	s.AttributesColumn = ""
	got := mapRead(s, &chplan.ColumnRef{Name: "m"}, "pod")
	if present, value := emittedSQL(t, got.present), emittedSQL(t, got.value); present != "mapContains(`m`, 'pod')" || value != "`m`['pod']" {
		t.Errorf("the label is %s where %s", value, present)
	}
}

// TestRangeAggregationReadsTheLabelTheStagesLeft pins the reads a range
// aggregation adds to its pipeline: the unwrap source, the filters after
// `| unwrap`, and the level of the series identity.
func TestRangeAggregationReadsTheLabelTheStagesLeft(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		query, holds string
		lacks        string
	}{
		{query: `sum_over_time({job="j"} | drop zone | unwrap k8s_pod [1m])`, holds: "`ResourceAttributes`['k8s.pod']"},
		{query: `sum_over_time({job="j"} | logfmt | drop detected_level | unwrap n | detected_level="error" [1m])`, holds: "false", lacks: "_logql_detected_level"},
		{query: `count_over_time({job="j"} | drop detected_level="error" | detected_level="info" [1m])`, holds: "has(array('info', 'inf', 'information'), lower("},
		{query: `count_over_time({job="j"} | drop detected_level [1m])`, holds: "`ResourceAttributes`", lacks: "_logql_detected_level"},
		{query: `count_over_time({job="j"} | drop detected_level="error" [1m])`, holds: "if(not(has(array('error', 'err'), lower("},
	} {
		sql := emittedStatement(t, logPlan(t, tc.query, LowerOpts{}))
		if !strings.Contains(sql, tc.holds) || (tc.lacks != "" && strings.Contains(sql, tc.lacks)) {
			t.Errorf("%s: the statement is\n%s\nwant it to hold %q and lack %q", tc.query, sql, tc.holds, tc.lacks)
		}
	}
}
