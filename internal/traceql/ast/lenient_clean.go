package ast

import "slices"

// cleanLenient cleans the tokens of a query that does not parse the way
// reference Tempo's lenient parser does (pkg/traceql/lenient_parser.go,
// removeIncompleteMatchers), and reports false when nothing is left to parse.
// Only the tokens before the first pipe are cleaned; the pipeline after it is
// kept as written.
//
//   - The comparison operator of a matcher whose attribute is not followed by
//     an operator and a value is removed, leaving the attribute bare
//     (markIncompleteMatchers).
//   - An `&&` or `||` with no operand left on one side — next to a brace, a
//     parenthesis, another connector, or the start or end of the cleaned part —
//     is removed, and so is a pair of parentheses whose contents were all
//     removed, until nothing more changes (cleanDanglingConnectors).
//   - Every brace still open at the end of the query is closed.
//
// The end-of-attribute markers the lexer emits are not tokens of the
// reference's lexer, so the rules look through them.
func cleanLenient(toks []token) ([]token, bool) {
	view := make([]int, 0, len(toks))
	for i, t := range toks {
		if t.kind != tokEndAttribute && t.kind != tokEOF {
			view = append(view, i)
		}
	}
	pipe := len(view)
	for j, i := range view {
		if toks[i].kind == tokPipe {
			pipe = j
			break
		}
	}
	remove := make([]bool, len(toks))
	head := view[:pipe]
	markIncompleteMatchers(toks, head, remove)
	cleanDanglingConnectors(toks, head, remove)

	out := make([]token, 0, len(toks)+1)
	depth := 0
	for i, t := range toks {
		if remove[i] || t.kind == tokEOF {
			continue
		}
		out = append(out, t)
		switch t.kind {
		case tokOpenBrace:
			depth++
		case tokCloseBrace:
			depth--
		}
	}
	if !slices.ContainsFunc(out, func(t token) bool { return t.kind != tokEndAttribute }) {
		return nil, false
	}
	for ; depth > 0; depth-- {
		out = append(out, token{kind: tokCloseBrace, str: "}"})
	}
	return append(out, token{kind: tokEOF}), true
}

// markIncompleteMatchers marks for removal the comparison operator of each
// attribute in view (indices into toks) that is followed by an operator but
// not by a value.
func markIncompleteMatchers(toks []token, view []int, remove []bool) {
	kind := func(j int) tokenKind { return toks[view[j]].kind }
	for j := 0; j < len(view); {
		if !startsAttributeToken(kind(j)) {
			j++
			continue
		}
		start := j
		j = skipScopePrefix(view, toks, j)
		switch {
		case j+2 < len(view) && isComparisonToken(kind(j+1)) && isValueToken(kind(j+2)):
			j += 3
		case j+1 < len(view) && isComparisonToken(kind(j+1)):
			remove[view[j+1]] = true
			j += 2
		default:
			j = start + 1
		}
	}
}

// skipScopePrefix returns the position in view of the attribute name that
// the attribute starting at j names: past its scope prefix, or j itself for a
// bare intrinsic or identifier.
func skipScopePrefix(view []int, toks []token, j int) int {
	switch toks[view[j]].kind {
	case tokParentDot:
		j++
		if j < len(view) && (toks[view[j]].kind == tokSpanDot || toks[view[j]].kind == tokResourceDot) {
			j++
		}
	case tokDot, tokSpanDot, tokResourceDot, tokEventDot, tokLinkDot, tokInstrDot,
		tokEventColon, tokLinkColon, tokTraceColon, tokSpanColon, tokInstrColon:
		j++
	}
	return j
}

// cleanDanglingConnectors marks for removal, until nothing more changes, each
// `&&` / `||` in view with no operand on one side and each pair of
// parentheses whose contents are all marked.
func cleanDanglingConnectors(toks []token, view []int, remove []bool) {
	for changed := true; changed; {
		changed = false
		for j, i := range view {
			if remove[i] {
				continue
			}
			switch toks[i].kind {
			case tokAnd, tokOr:
				prev, next := adjacentKept(toks, view, remove, j, -1), adjacentKept(toks, view, remove, j, 1)
				if prev < 0 || next < 0 ||
					prev == tokOpenBrace || prev == tokOpenParen || prev == tokAnd || prev == tokOr ||
					next == tokCloseBrace || next == tokCloseParen || next == tokAnd || next == tokOr {
					remove[i] = true
					changed = true
				}
			case tokOpenParen:
				if closing, empty := emptiedParens(toks, view, remove, j); closing >= 0 && empty {
					remove[i], remove[view[closing]] = true, true
					changed = true
				}
			}
		}
	}
}

// adjacentKept returns the kind of the nearest unmarked token from position
// j of view in direction dir, or -1 when there is none.
func adjacentKept(toks []token, view []int, remove []bool, j, dir int) tokenKind {
	for k := j + dir; k >= 0 && k < len(view); k += dir {
		if !remove[view[k]] {
			return toks[view[k]].kind
		}
	}
	return -1
}

// emptiedParens finds the unmarked closing parenthesis matching the one at
// position j of view, and reports whether every token between them is
// marked.
func emptiedParens(toks []token, view []int, remove []bool, j int) (closing int, empty bool) {
	depth := 0
	for k := j + 1; k < len(view); k++ {
		if remove[view[k]] {
			continue
		}
		switch toks[view[k]].kind {
		case tokOpenParen:
			depth++
		case tokCloseParen:
			if depth == 0 {
				for m := j + 1; m < k; m++ {
					if !remove[view[m]] {
						return k, false
					}
				}
				return k, true
			}
			depth--
		}
	}
	return -1, false
}

// startsAttributeToken reports whether kind begins an attribute reference: a
// scope prefix, an identifier, or an intrinsic.
func startsAttributeToken(kind tokenKind) bool {
	switch kind {
	case tokIdentifier, tokParentDot, tokDot, tokSpanDot, tokResourceDot, tokEventDot, tokLinkDot, tokInstrDot,
		tokEventColon, tokLinkColon, tokTraceColon, tokSpanColon, tokInstrColon,
		tokIDuration, tokChildCount, tokName, tokStatus, tokStatusMessage, tokKind,
		tokRootName, tokRootServiceName, tokRootService, tokTraceDuration,
		tokNestedSetLeft, tokNestedSetRight, tokNestedSetParent,
		tokID, tokTraceID, tokSpanID, tokParentID, tokTimeSinceStart, tokVersion, tokParent:
		return true
	}
	return false
}

func isComparisonToken(kind tokenKind) bool {
	switch kind {
	case tokEq, tokNeq, tokRe, tokNre, tokGt, tokGte, tokLt, tokLte:
		return true
	}
	return false
}

// isValueToken reports whether kind can be the value of a complete matcher.
func isValueToken(kind tokenKind) bool {
	switch kind {
	case tokString, tokInteger, tokFloat, tokDuration, tokTrue, tokFalse, tokNil,
		tokStatusOk, tokStatusError, tokStatusUnset,
		tokKindUnspecified, tokKindInternal, tokKindServer, tokKindClient, tokKindProducer, tokKindConsumer,
		tokIdentifier:
		return true
	}
	return false
}
