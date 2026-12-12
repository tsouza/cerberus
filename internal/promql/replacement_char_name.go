package promql

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/promql/promparse"
)

// matchReplacementCharNames returns expr with every `__name__` equality
// (`=` / `!=`) whose value holds U+FFFD rewritten as the regex matcher
// (`=~` / `!~`) that accepts that value alone.
//
// The wire spells a stored metric name holding invalid UTF-8 as Go reads
// it, each invalid byte a U+FFFD ([format.WireMetricName]), so a value
// holding U+FFFD names every stored name whose Go reading it is — bytes
// no equality on the stored column compares equal to. The regex matcher
// reads the stored name as Go reads it ([chsql]'s invalid-UTF-8 guard), so
// it selects exactly those names, and the name resolution then prunes the
// scan by them. For every other value the two matchers select the same
// series.
func matchReplacementCharNames(expr parser.Expr) parser.Expr {
	return promparse.MapExpr(expr, func(node parser.Expr) parser.Expr {
		vs, ok := node.(*parser.VectorSelector)
		if !ok {
			return node
		}
		var rewritten []*labels.Matcher
		for i, m := range vs.LabelMatchers {
			re, ok := replacementCharNameRegex(m)
			if !ok {
				continue
			}
			if rewritten == nil {
				rewritten = slices.Clone(vs.LabelMatchers)
			}
			rewritten[i] = re
		}
		if rewritten == nil {
			return node
		}
		cp := *vs
		cp.Name = ""
		cp.LabelMatchers = rewritten
		return &cp
	})
}

// replacementCharNameRegex returns the regex matcher standing in for m
// when m is a `__name__` equality whose value holds U+FFFD
// ([matchReplacementCharNames]).
func replacementCharNameRegex(m *labels.Matcher) (*labels.Matcher, bool) {
	if m.Name != model.MetricNameLabel || !strings.ContainsRune(m.Value, utf8.RuneError) {
		return nil, false
	}
	var t labels.MatchType
	switch m.Type {
	case labels.MatchEqual:
		t = labels.MatchRegexp
	case labels.MatchNotEqual:
		t = labels.MatchNotRegexp
	default:
		return nil, false
	}
	// A quoted literal always compiles.
	re, err := labels.NewMatcher(t, m.Name, regexp.QuoteMeta(m.Value))
	if err != nil {
		return nil, false
	}
	return re, true
}
