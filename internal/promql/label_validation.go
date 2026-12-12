package promql

import (
	"fmt"
	"strconv"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/qlcommon"
)

// Reference Prometheus checks the static string arguments of label_replace,
// label_join and count_values when it evaluates the call, before it reads
// a series (prometheus/promql/functions.go evalLabelReplace / evalLabelJoin,
// engine.go's COUNT_VALUES arm), so it rejects a bad argument whether or
// not any series matches. Cerberus applies the same rules at lowering,
// before any SQL exists, with reference's messages verbatim
// ([verbatimErrorf]).
//
// The label-name rule is reference's own: model.UTF8Validation, a
// non-empty, valid UTF-8 string. It is the rule the compatibility
// harness's reference server runs with (UTF-8 label names are its
// default) and the rule cerberus's parser applies to label names.

// checkLabelReplaceArgs applies reference's label_replace checks, in
// reference's order: the regex must compile, then the destination label
// name must be valid. The source label name is not checked; reference
// reads it with labels.Get, which answers "" for any name.
func checkLabelReplaceArgs(dst, regex string) error {
	if !qlcommon.LabelReplaceRegexCompiles(regex) {
		return verbatimErrorf("invalid regular expression in label_replace(): %s", regex)
	}
	if !model.UTF8Validation.IsValidLabelName(dst) {
		return verbatimErrorf("invalid destination label name in label_replace(): %s", dst)
	}
	return nil
}

// checkLabelJoinArgs applies reference's label_join checks, in reference's
// order: every source label name, left to right, then the destination.
func checkLabelJoinArgs(dst string, srcs []string) error {
	for _, src := range srcs {
		if !model.UTF8Validation.IsValidLabelName(src) {
			return verbatimErrorf("invalid source label name in label_join(): %s", src)
		}
	}
	if !model.UTF8Validation.IsValidLabelName(dst) {
		return verbatimErrorf("invalid destination label name in label_join(): %s", dst)
	}
	return nil
}

// checkCountValuesLabel applies reference's count_values label-name check.
// Reference formats the label as its string literal prints, quoted.
func checkCountValuesLabel(label string) error {
	if !model.UTF8Validation.IsValidLabelName(label) {
		return verbatimErrorf("invalid label name %s", strconv.Quote(label))
	}
	return nil
}

// countValuesLabel resolves count_values' label-name parameter, a string
// literal, possibly parenthesised ([tryStringLiteral]), and applies
// [checkCountValuesLabel]. Every count_values lowering reads its label
// through here, so each one rejects exactly what reference rejects.
func countValuesLabel(agg *parser.AggregateExpr) (string, error) {
	label, ok := tryStringLiteral(agg.Param)
	if !ok {
		return "", fmt.Errorf("promql: count_values requires a string-literal label name as the first arg")
	}
	if err := checkCountValuesLabel(label); err != nil {
		return "", err
	}
	return label, nil
}
