package logql

import (
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
)

const (
	// anyValuePattern matches every value of a label, and no label.
	anyValuePattern = ".*"
	// anyLabelPattern matches every value of a label.
	anyLabelPattern = ".+"
)

// labelFilterMatcher is m, the matcher of a label filter, with its regular
// expression as Loki reads it. Loki turns an alternation of literals and
// wildcards into comparisons with each alternative, and leaves out one that is
// empty or `.*`: `eu|` and `.*|eu` accept `eu` alone, not a line without the
// label. An expression that is nothing but empty accepts every value. One that
// Loki cannot turn into comparisons (`[0-9]+|`) keeps its meaning.
//
// Loki looks for the literal of a concatenation (`eu.*`, or `eu|eu-1`, which
// parses as `eu(|-1)`) anywhere in the value, where the matcher is anchored. A
// `.*` beside one accepts every value still, but not a line without the label.
// So `=~` keeps every line Loki does, and also a value without the literal, and
// `!~` drops every line that has the label, where Loki keeps such a value
// (#5171).
//
// A stream selector, `| drop` and `| keep` read the expression as written.
func labelFilterMatcher(m *labels.Matcher) *labels.Matcher {
	if m.Type != labels.MatchRegexp && m.Type != labels.MatchNotRegexp {
		return m
	}
	if acceptsEmpty := m.Matches("") == (m.Type == labels.MatchRegexp); !acceptsEmpty {
		return m // No alternative is empty or `.*`.
	}
	re, err := syntax.Parse(m.Value, syntax.Perl)
	if err != nil {
		return m
	}
	alternatives, ok := comparedAlternatives(re.Simplify(), nil)
	if !ok {
		return m
	}
	compared := slices.DeleteFunc(slices.Clone(alternatives), acceptsAnyValue)
	pattern := anyValuePattern
	switch {
	case len(compared) == len(alternatives):
		return m
	case slices.ContainsFunc(alternatives, isAnyRun) && slices.ContainsFunc(compared, isConcat):
		pattern = anyLabelPattern
	case len(compared) > 0:
		texts := make([]string, len(compared))
		for i, alt := range compared {
			dotMatchesNewline(alt)
			texts[i] = alt.String()
		}
		pattern = strings.Join(texts, "|")
	case slices.ContainsFunc(alternatives, isAnyRun):
		return m // `.*` accepts every value as written.
	}
	read, err := labels.NewMatcher(m.Type, m.Name, pattern)
	if err != nil {
		return m
	}
	return read
}

// comparedAlternatives appends to out the alternatives of re, those of a
// nested alternation included, and reports whether Loki compares the value with
// each of them in place of matching re.
func comparedAlternatives(re *syntax.Regexp, out []*syntax.Regexp) ([]*syntax.Regexp, bool) {
	switch re.Op {
	case syntax.OpCapture:
		return comparedAlternatives(re.Sub[0], out)
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			var ok bool
			if out, ok = comparedAlternatives(sub, out); !ok {
				return nil, false
			}
		}
		return out, true
	case syntax.OpLiteral, syntax.OpEmptyMatch:
		return append(out, re), true
	case syntax.OpPlus:
		return append(out, re), re.Sub[0].Op == syntax.OpAnyCharNotNL
	case syntax.OpStar:
		return append(out, re), isAnyRun(re)
	case syntax.OpConcat:
		return append(out, re), comparedConcat(re, nil)
	}
	return nil, false
}

// maxComparedParts is the most parts a concatenation has that Loki compares.
const maxComparedParts = 3

// comparedConcat reports whether Loki compares the value with the literals re, a
// concatenation, stands for: one literal among `.*`, with alternations after it
// whose alternatives extend it. prefix is the literal re itself extends, or nil.
func comparedConcat(re, prefix *syntax.Regexp) bool {
	parts, literals := 0, 0
	for _, sub := range re.Sub {
		if sub.Op == syntax.OpCapture {
			sub = sub.Sub[0]
		}
		if sub.Op == syntax.OpEmptyMatch {
			continue
		}
		parts++
		switch {
		case isAnyRun(sub):
		case sub.Op == syntax.OpLiteral:
			literals++
			prefix = sub
		case sub.Op == syntax.OpAlternate && prefix != nil:
			for _, alt := range sub.Sub {
				if !extendsLiteral(alt, prefix) {
					return false
				}
			}
		default:
			return false
		}
	}
	return parts <= maxComparedParts && literals <= 1 && prefix != nil
}

// extendsLiteral reports whether Loki compares the value with prefix extended by
// alt, an alternative after it.
func extendsLiteral(alt, prefix *syntax.Regexp) bool {
	if alt.Flags&syntax.FoldCase != 0 && prefix.Flags&syntax.FoldCase == 0 {
		return false
	}
	switch alt.Op {
	case syntax.OpEmptyMatch, syntax.OpLiteral:
		return true
	case syntax.OpStar:
		return isAnyRun(alt)
	case syntax.OpConcat:
		return comparedConcat(alt, prefix)
	}
	return false
}

// acceptsAnyValue reports whether re, an alternative Loki compares, is one it
// takes for a comparison every value passes.
func acceptsAnyValue(re *syntax.Regexp) bool {
	return re.Op == syntax.OpEmptyMatch || isAnyRun(re)
}

func isConcat(re *syntax.Regexp) bool { return re.Op == syntax.OpConcat }

// isAnyRun reports whether re is `.*`.
func isAnyRun(re *syntax.Regexp) bool {
	return re.Op == syntax.OpStar && re.Sub[0].Op == syntax.OpAnyCharNotNL
}

// dotMatchesNewline makes every `.` of re match a newline, as it does in the
// comparisons Loki makes and in ClickHouse's match.
func dotMatchesNewline(re *syntax.Regexp) {
	if re.Op == syntax.OpAnyCharNotNL {
		re.Op = syntax.OpAnyChar
	}
	for _, sub := range re.Sub {
		dotMatchesNewline(sub)
	}
}
