package logql

import (
	"slices"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/schema"
)

// filtersAfterSelector are the filters query emits on top of its selector
// and its time range.
func filtersAfterSelector(t *testing.T, query string) []string {
	t.Helper()
	filters := slices.DeleteFunc(emittedFilters(t, logPlan(t, query, LowerOpts{})), func(f string) bool {
		return f == "(`ResourceAttributes`['job'] = 'j')" || strings.HasPrefix(f, "(`Timestamp` ")
	})
	for i, f := range filters {
		// The wrapper that keeps a filter from the indexes ([opaqueToIndexes])
		// says nothing of what the filter compares.
		if inner, ok := strings.CutPrefix(f, "identity("); ok {
			filters[i] = strings.TrimSuffix(inner, ")")
		}
	}
	return filters
}

// streamLevelsSQL are the places the record's stream has detected_level in.
var streamLevelsSQL = []string{"`ResourceAttributes`['detected_level']", "`ResourceAttributes`['detected.level']", "`ResourceAttributes`['detected/level']"}

// storedLevel is the level the record has: the stream's own, or else the
// derived one.
var storedLevel = firstHeldSQL(append(slices.Clone(streamLevelsSQL), "`_logql_detected_level`")...)

// levelIsSQL is the predicate that the level the record has is value, and
// levelIsNotSQL that it is not: derived is the same of the derived level.
func levelIsSQL(value, derived string) string { return levelComparesSQL("=", value, derived) }

func levelIsNotSQL(value, derived string) string { return levelComparesSQL("!=", value, derived) }

func levelComparesSQL(op, value, derived string) string {
	var sql strings.Builder
	sql.WriteString("multiIf(")
	for _, stored := range streamLevelsSQL {
		sql.WriteString("(" + stored + " != ''), (" + stored + " " + op + " '" + value + "'), ")
	}
	return sql.String() + derived + ")"
}

// orStreamLevelSQL is what a filter evaluates ahead of a parser: the stream has
// a key for the level, or cond holds of the derived one. It reads no value of
// the stream's map, so that ClickHouse evaluates it before the condition that
// needs the parser.
func orStreamLevelSQL(cond string) string {
	return "(((has(`ResourceAttributes`.`keys`, 'detected_level') OR has(`ResourceAttributes`.`keys`, 'detected.level')) OR " +
		"has(`ResourceAttributes`.`keys`, 'detected/level')) OR " + cond + ")"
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
		// The variants of the derived level, over the source it is normalised
		// from.
		derivedError   = "has(array('error', 'err'), lower(`_logql_level_source`))"
		derivedInfo    = "has(array('info', 'inf', 'information'), lower(`_logql_level_source`))"
		derivedNotInfo = "not(" + derivedInfo + ")"
		derivedP       = "has(array('p'), `_logql_level_source`)"
		derivedQ       = "has(array('q'), `_logql_level_source`)"
		// The line holds the name a bare logfmt would extract the label by.
		inLine = "(position(`Body`, 'detected_level') > 0)"
		// The line or the resource attributes do.
		stored    = "has(`ResourceAttributes`.`keys`, 'detected_level')"
		mentioned = "(" + inLine + " OR " + stored + ")"
		extracted = "`_logql_labels_1`['detected_level']"
	)
	var (
		// The variants of the level the record has.
		fromError = levelIsSQL("error", derivedError)
		fromInfo  = levelIsSQL("info", derivedInfo)
		fromWarn  = levelIsSQL("warn", "has(array('warn', 'wrn', 'warning'), lower(`_logql_level_source`))")
		fromP     = levelIsSQL("p", derivedP)
		fromQ     = levelIsSQL("q", derivedQ)
		notInfo   = levelIsNotSQL("info", derivedNotInfo)
	)
	var (
		storedPod  = firstHeldSQL("`ResourceAttributes`['pod']", "`LogAttributes`['pod']")
		storedZone = firstHeldSQL("`ResourceAttributes`['zone']", "`LogAttributes`['zone']")
		// zone as the record holds it, or as the pipeline's second stage, a
		// parser, extracted it.
		zone1    = firstHeldSQL("`ResourceAttributes`['zone']", "`LogAttributes`['zone']", "`_logql_labels_1`['zone']")
		hasZone1 = "(" + zone1 + " != '')"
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
		`| drop detected_level | detected_level=~"|error"`:                             {"false"},
		`| drop detected_level | detected_level=~"(error)?"`:                           nil,
		`| keep job | detected_level!~"err.*"`:                                         nil,
		`| label_format lvl=detected_level | detected_level="error"`:                   {"false"},
		`| label_format detected_level=detected_level | detected_level=""`:             nil,
		`| label_format detected_level=job | drop detected_level | detected_level="a"`: {"false"},
		`| drop detected_level | drop detected_level="error" | detected_level="info"`:  {"false"},
		`| drop detected_level | keep detected_level="error" | detected_level="error"`: {"false"},
		// Deleted on some rows.
		`| drop detected_level="error" | detected_level="info"`: {"not(" + fromError + ")", fromInfo},
		`| drop detected_level="error" | detected_level!="info"`: {
			"(not(not(" + fromError + ")) OR " + notInfo + ")",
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
			"(" + storedPod + " = 'error')",
		},
		`| drop detected_level="info" | label_format detected_level="{{.pod}}" | detected_level="error"`: {
			"(" + storedPod + " = 'error')",
		},
		// Written on some rows: the others keep the level.
		`| label_format detected_level=job | detected_level="error"`: {
			"if(not(" + hasJob + "), " + fromError + ", (if(if(" + hasJob + ", true, false), " +
				"if(" + hasJob + ", " + storedJob + ", ''), `ResourceAttributes`['detected_level']) = 'error'))",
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
			"(if(if(" + hasZone1 + ", true, false), if(" + hasZone1 + ", " + zone1 + ", ''), " + extracted + ") = 'error')",
		},
		`| drop detected_level="error" | logfmt | detected_level!="info"`: {
			orStreamLevelSQL("(not(not(" + derivedError + ")) OR " + derivedNotInfo + ")"),
			"if(not(" + fromError + "), " + notInfo + ", (" + extracted + " != 'info'))",
		},
		`| drop detected_level="error" | json | detected_level="info"`: {
			orStreamLevelSQL("(not(not(" + derivedError + ")) OR " + derivedInfo + ")"),
			"if(not(" + fromError + "), " + fromInfo + ", (" + extracted + " = 'info'))",
		},
		`| drop detected_level="error" | logfmt | drop detected_level="q" | detected_level="p"`: {
			orStreamLevelSQL("if((not(" + derivedError + ") AND not(" + derivedQ + ")), " + derivedP + ", " + inLine + ")"),
			"if((not(" + fromError + ") AND not(" + fromQ + ")), " + fromP + ", " +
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
			orStreamLevelSQL("if(not(" + derivedError + "), " + derivedInfo + ", " + inLine + ")"),
			"if(not(" + fromError + "), " + fromInfo + ", (`_logql_labels_1`['detected_level'] = 'info'))",
		},
		`| drop detected_level="error" | logfmt | label_format detected_level="{{.zone}}" | detected_level="info"`: {
			"(" + zone1 + " = 'info')",
		},
		`| label_format detected_level="{{.pod}}" | drop detected_level="q" | logfmt | detected_level="p"`: {
			"(`_logql_labels_2`['detected_level'] = 'p')",
		},
		// Moved to another name, from the level or from what a stage wrote.
		`| drop detected_level="error" | label_format zone=detected_level | drop job | zone=""`: {
			"(if(not(" + fromError + "), " +
				"if(if(not(" + fromError + "), true, false), " +
				"if(not(" + fromError + "), if(not(" + fromError + "), " + storedLevel + ", ''), ''), " +
				"`ResourceAttributes`['zone']), " + storedZone + ") = '')",
		},
	} {
		t.Run(pipeline, func(t *testing.T) {
			t.Parallel()
			assertFilters(t, `{job="j"} `+pipeline, want)
		})
	}
}

// firstHeldSQL is the text of [firstHeld] over values.
func firstHeldSQL(values ...string) string {
	last := len(values) - 1
	var sql strings.Builder
	sql.WriteString("multiIf(")
	for _, value := range values[:last] {
		sql.WriteString("(" + value + " != ''), " + value + ", ")
	}
	return sql.String() + values[last] + ")"
}

// storedJob is what the table holds job with, and hasJob whether it does.
var storedJob = firstHeldSQL("`ResourceAttributes`['job']", "`LogAttributes`['job']")

// parsedZone is the value of zone after a first parser: the record's, or the
// one the parser extracted.
var parsedZone = firstHeldSQL("`ResourceAttributes`['zone']", "`LogAttributes`['zone']", "`_logql_labels_0`['zone']")

const hasJob = "((`ResourceAttributes`['job'] != '') OR (`LogAttributes`['job'] != ''))"

// podSpellingsSQL are the values the record can hold k8s_pod with.
func podSpellingsSQL() []string {
	var values []string
	for _, m := range []string{"ResourceAttributes", "LogAttributes"} {
		for _, key := range []string{"k8s_pod", "k8s.pod", "k8s/pod"} {
			values = append(values, "`"+m+"`['"+key+"']")
		}
	}
	return values
}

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
	var (
		stored = firstHeldSQL(podSpellingsSQL()...)
		is     = "(" + stored + " = 'p')"
		// written is the label a rename wrote over a deleted one.
		written = "(if(" + hasJob + ", if(if(" + hasJob + ", true, false), if(" + hasJob + ", " + storedJob + ", ''), ''), '') = 'p')"
		// parsed is the label in the maps a parser left.
		parsed = "(" + firstHeldSQL(append(podSpellingsSQL(), "`_logql_labels_0`['k8s_pod']")...) + " = 'p')"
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
		`| logfmt | drop zone | pod="p"`:                        "(" + firstHeldSQL("`ResourceAttributes`['pod']", "`LogAttributes`['pod']", "`_logql_labels_0`['pod']") + " = 'p')",
		`| logfmt | drop zone="q" | keep zone="q" | zone="p"`:   "(if((if(not((" + parsedZone + " = 'q')), " + parsedZone + ", '') = 'q'), if(not((" + parsedZone + " = 'q')), " + parsedZone + ", ''), '') = 'p')",
		`| logfmt | pod="p"`:                                    extracted + "'pod')",
		// The stream can store the label under another spelling.
		`| logfmt | k8s_pod="p"`:          parsed,
		`| logfmt k8s_pod | k8s_pod="p"`:  parsed,
		`| json | k8s_pod="p"`:            parsed,
		`| unpack | k8s_pod="p"`:          parsed,
		"| pattern `<x> <_>` | pod=\"p\"": "(" + firstHeldSQL("`ResourceAttributes`['pod']", "`LogAttributes`['pod']") + " = 'p')",
		"| pattern `<x> <_>` | label_format x=job | x=\"p\"": "(if(" + hasJob + ", if(if(" + hasJob + ", true, false), if(" + hasJob + ", " + storedJob + ", ''), `_logql_labels_0`['x']), " +
			firstHeldSQL("`ResourceAttributes`['x']", "`LogAttributes`['x']", "`_logql_labels_0`['x']") + ") = 'p')",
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
	pod := podSpellingsSQL()
	held := "(" + pod[0] + " != '')"
	for _, spelling := range pod[1:] {
		held = "(" + held + " OR (" + spelling + " != ''))"
	}
	value := firstHeldSQL(pod...)
	leftLevel := "not(" + levelIsSQL("error", "has(array('error', 'err'), lower(`_logql_level_source`))") + ")"
	for pipeline, want := range map[string]string{
		`| label_format x=k8s_pod`:                                               held,
		`| drop zone | label_format x=k8s_pod`:                                   held,
		`| drop k8s_pod="q" | label_format x=k8s_pod`:                            "(" + held + " AND not((" + value + " = 'q')))",
		`| label_format zone=job | label_format x=zone`:                          "(" + hasJob + " OR ((`ResourceAttributes`['zone'] != '') OR (`LogAttributes`['zone'] != '')))",
		`| logfmt | drop zone | label_format x=pod`:                              "(" + firstHeldSQL("`ResourceAttributes`['pod']", "`LogAttributes`['pod']", "`_logql_labels_0`['pod']") + " != '')",
		`| drop detected_level="error" | label_format x=detected_level`:          leftLevel,
		`| drop detected_level="error" | logfmt | label_format x=detected_level`: "(" + leftLevel + " OR (`_logql_labels_1`['detected_level'] != ''))",
		`| logfmt pod | logfmt | label_format x=pod`:                             "(((`ResourceAttributes`['pod'] != '') OR (`LogAttributes`['pod'] != '')) OR mapContains(`_logql_labels_1`, 'pod'))",
		`| logfmt --keep-empty | label_format x=pod`:                             "(((`ResourceAttributes`['pod'] != '') OR (`LogAttributes`['pod'] != '')) OR mapContains(`_logql_labels_0`, 'pod'))",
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
// deletes: every spelling its source can be stored under.
func TestRenameDeletesTheLabelItMoves(t *testing.T) {
	t.Parallel()
	const everySpelling = "mapFilter((k, v) -> not((((k = 'k8s_pod') OR (k = 'k8s.pod')) OR (k = 'k8s/pod'))), mapUpdate("
	for _, stage := range []string{"| drop zone", "| pattern `<y> <_>`", "| logfmt"} {
		got := emittedColumn(t, logPlan(t, `{job="j"} `+stage+` | label_format x=k8s_pod`, LowerOpts{}), "_logql_labels_1")
		if !strings.HasPrefix(got, everySpelling) {
			t.Errorf("after %s the labels are\n%s\nwant them to start\n%s", stage, got, everySpelling)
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
// matcher compares a stream label stored under its dotted spelling: a
// matcher accepting the empty value must not find the label empty.
func TestDropMatcherReadsTheDottedSpellingAfterAParser(t *testing.T) {
	t.Parallel()
	got := emittedColumn(t, logPlan(t, `{job="j"} | logfmt | drop k8s_pod=""`, LowerOpts{}), "_logql_labels_1")
	if want := "`ResourceAttributes`['k8s.pod']"; !strings.Contains(got, want) {
		t.Errorf("the labels are\n%s\nwant them to read %s", got, want)
	}
}

// TestComparedLabelLeavesTheMetadataOfAStreamLabel pins that a `| drop` or
// `| keep` that compares a label takes the structured metadata's copy of one
// the stream has off the entry, whether or not the label stays, and that one
// that only names it reads no stream label.
func TestComparedLabelLeavesTheMetadataOfAStreamLabel(t *testing.T) {
	t.Parallel()
	const copied = "((k = 'msg') AND (`ResourceAttributes`['msg'] != ''))"
	for stage, want := range map[string]bool{
		`| drop msg="a"`:      true,
		`| keep job, msg="a"`: true,
		`| drop msg`:          false,
		`| keep job, msg`:     false,
	} {
		got := emittedColumn(t, logPlan(t, `{job="j"} `+stage, LowerOpts{}), "_logql_metadata_0")
		if strings.Contains(got, copied) != want {
			t.Errorf("%s: the structured metadata is\n%s\nwant it to test %s: %v", stage, got, copied, want)
		}
	}
}

// TestStoredReadWithoutStructuredMetadata pins that a schema without structured
// metadata reads a label in the labels map alone.
func TestStoredReadWithoutStructuredMetadata(t *testing.T) {
	t.Parallel()
	s := schema.DefaultOTelLogs()
	s.AttributesColumn = ""
	got := storedReads(s, nil).record("pod")
	if present, value := emittedSQL(t, got.present), emittedSQL(t, got.value); present != "(`ResourceAttributes`['pod'] != '')" || value != "`ResourceAttributes`['pod']" {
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
		{query: `count_over_time({job="j"} | drop detected_level="error" [1m])`, holds: "if(not(" + levelIsSQL("error", "has(array('error', 'err'), lower(`_logql_level_source`))") + "), " + storedLevel + ", '')"},
	} {
		sql := emittedStatement(t, logPlan(t, tc.query, LowerOpts{}))
		if !strings.Contains(sql, tc.holds) || (tc.lacks != "" && strings.Contains(sql, tc.lacks)) {
			t.Errorf("%s: the statement is\n%s\nwant it to hold %q and lack %q", tc.query, sql, tc.holds, tc.lacks)
		}
	}
}
