package ast

import "slices"

// cleanLenient cleans the tokens of a query that does not parse the way
// reference Tempo's lenient parser does (pkg/traceql/lenient_parser.go,
// removeIncompleteMatchers), and reports false when nothing is left to parse.
// Only the tokens before the first pipe are cleaned; the pipeline after it is
// kept as written.
//
//   - The comparison operator of a matcher whose attribute is followed by an
//     operator but not a value is removed, leaving the attribute bare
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
	remove := make([]bool, len(toks))
	head := lenientHead(toks)
	markIncompleteMatchers(toks, head, remove)
	cleanDanglingConnectors(toks, head, remove)

	out := make([]token, 0, len(toks))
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

// lenientHead returns the indices in toks of the tokens the cleanup reads:
// those before the first pipe, leaving out the end-of-attribute markers and
// the end of the input.
func lenientHead(toks []token) []int {
	view := make([]int, 0, len(toks))
	for i, t := range toks {
		switch t.kind {
		case tokPipe:
			return view
		case tokEndAttribute, tokEOF:
			continue
		}
		view = append(view, i)
	}
	return view
}

// markIncompleteMatchers marks for removal the comparison operator of each
// attribute in view (indices into toks) that is followed by an operator but
// not by a value. A scoped attribute is tested at its scope prefix and again
// at its name, which is an attribute start of its own, so an operator after
// the name is found whatever the prefix.
func markIncompleteMatchers(toks []token, view []int, remove []bool) {
	kind := func(j int) tokenKind { return toks[view[j]].kind }
	for j := 0; j < len(view); {
		switch {
		case !startsAttributeToken(kind(j)) || j+1 >= len(view) || !isComparisonToken(kind(j+1)):
			j++
		case j+2 < len(view) && isValueToken(kind(j+2)):
			j += 3
		default:
			remove[view[j+1]] = true
			j += 2
		}
	}
}

// cleanDanglingConnectors marks for removal each `&&` / `||` in view with no
// operand on one side and each pair of parentheses with nothing unmarked
// between them, as passes over view from left to right do, each mark taking
// effect at once, until a pass marks nothing (the reference's
// cleanDanglingConnectorsAndParens). Which of two adjacent connectors goes
// depends on that order, so the order is kept; only the cost changes.
//
// A token's rule reads only its nearest unmarked neighbours, so a pass
// changes nothing at a token whose neighbours are those it last kept it
// with. The unmarked tokens are linked to their neighbours; the first pass
// visits every connector and opening parenthesis, and a later one only those
// whose neighbours changed. When a mark unlinks tokens, the unmarked token
// after them is visited next in the same pass, as the scan reaches it, and
// the one before them, which the scan has passed, in the next pass. A token
// is visited once, and once more per mark beside it, so the work is linear
// in the tokens, however deep the parentheses nest.
func cleanDanglingConnectors(toks []token, view []int, remove []bool) {
	n := len(view)
	// prev[j] and next[j] are the positions in view of the unmarked tokens
	// either side of the unmarked one at j; -1 and n stand for none.
	prev, next := make([]int, n), make([]int, n)
	var pass []int
	last := -1
	for j, i := range view {
		if remove[i] {
			continue
		}
		prev[j] = last
		if last >= 0 {
			next[last] = j
		}
		last = j
		if cleanable(toks[i].kind) {
			pass = append(pass, j)
		}
	}
	if last >= 0 {
		next[last] = n
	}
	kind := func(j int) tokenKind {
		if j < 0 || j >= n {
			return tokEOF
		}
		return toks[view[j]].kind
	}
	unlink := func(j int) {
		remove[view[j]] = true
		if prev[j] >= 0 {
			next[prev[j]] = next[j]
		}
		if next[j] < n {
			prev[next[j]] = prev[j]
		}
	}
	for len(pass) > 0 {
		var again []int
		// at is the position this pass visited last; after a mark, it is
		// the position to visit next, and visitNext is set.
		at, visitNext := -1, false
		for k := 0; ; {
			if !visitNext {
				for k < len(pass) && pass[k] <= at {
					k++
				}
				if k == len(pass) {
					break
				}
				at = pass[k]
			}
			visitNext = false
			j := at
			if remove[view[j]] {
				continue
			}
			before, after := prev[j], next[j]
			switch kind(j) {
			case tokAnd, tokOr:
				if before < 0 || after >= n ||
					isOpeningOrConnector(kind(before)) || isClosingOrConnector(kind(after)) {
					unlink(j)
				} else {
					continue
				}
			case tokOpenParen:
				// Every token between the pair is marked exactly when the
				// first unmarked token after the opening one closes it: an
				// unmarked inner parenthesis would itself be unmarked content.
				if kind(after) != tokCloseParen {
					continue
				}
				after = next[after]
				unlink(next[j])
				unlink(j)
			default:
				continue
			}
			if cleanable(kind(before)) && (len(again) == 0 || again[len(again)-1] != before) {
				again = append(again, before)
			}
			if after < n {
				at, visitNext = after, true
			}
		}
		pass = again
	}
}

// cleanable reports whether a token of kind can be marked by its own rule:
// a connector or an opening parenthesis. Visiting any other token changes
// nothing.
func cleanable(kind tokenKind) bool {
	return kind == tokAnd || kind == tokOr || kind == tokOpenParen
}

// isOpeningOrConnector reports whether kind, before a connector, leaves it
// no operand on its left.
func isOpeningOrConnector(kind tokenKind) bool {
	return kind == tokOpenBrace || kind == tokOpenParen || kind == tokAnd || kind == tokOr
}

// isClosingOrConnector reports whether kind, after a connector, leaves it no
// operand on its right.
func isClosingOrConnector(kind tokenKind) bool {
	return kind == tokCloseBrace || kind == tokCloseParen || kind == tokAnd || kind == tokOr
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
