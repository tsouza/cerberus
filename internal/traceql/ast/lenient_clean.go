package ast

import (
	"strconv"
	"strings"
)

// lenientQuery returns the query reference Tempo's lenient parser parses in
// place of s, which does not parse (pkg/traceql/lenient_parser.go,
// removeIncompleteMatchers): the tokens of s (lenientTokens), cleaned
// (cleanLenient) and written back as text (spellLenient). It reports false
// when no token is left. The text is parsed afresh, so the lexer's chunk
// boundaries fall where they fall in it, as they do for the reference.
func lenientQuery(s string) (string, bool) {
	kept, open, ok := cleanLenient(lenientTokens(s))
	if !ok {
		return "", false
	}
	return spellLenient(kept, open), true
}

// cleanLenient cleans the tokens of a query that does not parse the way
// reference Tempo's lenient parser does (removeIncompleteMatchers), and
// returns the tokens it keeps, with no end-of-attribute marker or end of
// input, and how many braces are left open; it reports false when no token
// is kept. Only the tokens before the first pipe are cleaned; the pipeline
// after it is kept as written.
//
//   - The comparison operator of a matcher whose attribute is followed by an
//     operator but not a value is removed, leaving the attribute bare
//     (markIncompleteMatchers).
//   - An `&&` or `||` with no operand left on one side — next to a brace, a
//     parenthesis, another connector, or the start or end of the cleaned part —
//     is removed, and so is a pair of parentheses whose contents were all
//     removed, until nothing more changes (cleanDanglingConnectors).
//
// The end-of-attribute markers the lexer emits are not tokens of the
// reference's lexer, so the rules look through them.
func cleanLenient(toks []token) (kept []token, open int, ok bool) {
	remove := make([]bool, len(toks))
	head := lenientHead(toks)
	markIncompleteMatchers(toks, head, remove)
	cleanDanglingConnectors(toks, head, remove)

	kept = make([]token, 0, len(toks))
	for i, t := range toks {
		if remove[i] || t.kind == tokEOF || t.kind == tokEndAttribute {
			continue
		}
		kept = append(kept, t)
		switch t.kind {
		case tokOpenBrace:
			open++
		case tokCloseBrace:
			open--
		}
	}
	return kept, max(open, 0), len(kept) > 0
}

// spellLenient writes the tokens kept back as query text, as the reference
// writes the cleaned query (rebuildQuery): a space between two tokens unless
// the first opens an attribute (a scope, `.`, `span.`, `event:`, …), each
// token as the reference spells it (lenientSpelling), and ` }` for each
// brace left open.
func spellLenient(kept []token, open int) string {
	var sb strings.Builder
	for i, t := range kept {
		if i > 0 && !opensAttribute(kept[i-1].kind) {
			sb.WriteByte(' ')
		}
		sb.WriteString(lenientSpelling(t))
	}
	sb.WriteString(strings.Repeat(" }", open))
	return sb.String()
}

// opensAttribute reports whether a token of kind is written with no space
// before the token after it: a scope or `.` that the attribute name follows.
func opensAttribute(kind tokenKind) bool {
	switch kind {
	case tokEventColon, tokLinkColon, tokTraceColon, tokSpanColon, tokInstrColon:
		return true
	}
	return startsAttribute(kind)
}

// lenientSpelling is t as the reference spells a token it writes back
// (tokenRepr): a literal by its value, a string and an identifier that
// holds a rune no bare attribute may hold quoted, and any other token by its
// fixed spelling (tokenSpelling, one per kind).
func lenientSpelling(t token) string {
	switch t.kind {
	case tokString:
		return strconv.Quote(t.str)
	case tokIdentifier:
		if containsNonAttributeRune(t.str) {
			return strconv.Quote(t.str)
		}
		return t.str
	case tokInteger:
		return strconv.Itoa(t.integer())
	case tokFloat:
		return strconv.FormatFloat(t.float(), 'g', -1, 64)
	case tokDuration:
		return t.duration().String()
	}
	return tokenSpelling[t.kind]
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
// not by a value. An attribute is read from its first token: past a scope
// prefix (`.`, `span.`, `parent.` and the `span.` or `resource.` after it,
// `event:`, …) to the token after it, whatever that token is, as the
// reference reads it (skipAttribute); an operator and a value after that
// token make a complete matcher, an operator alone an incomplete one, and
// otherwise the attribute's next token is read as one of its own.
func markIncompleteMatchers(toks []token, view []int, remove []bool) {
	kind := func(j int) tokenKind { return toks[view[j]].kind }
	for j := 0; j < len(view); {
		if !startsAttributeToken(kind(j)) {
			j++
			continue
		}
		name := attributeName(kind, j, len(view))
		switch {
		case name+2 < len(view) && isComparisonToken(kind(name+1)) && isValueToken(kind(name+2)):
			j = name + 3
		case name+1 < len(view) && isComparisonToken(kind(name+1)):
			remove[view[name+1]] = true
			j = name + 2
		default:
			j++
		}
	}
}

// attributeName is the position, among n tokens, of the token an attribute
// starting at position j names it by: the one past its scope prefix, `parent.`
// taking the `span.` or `resource.` after it into the prefix, or j itself
// for an attribute with no prefix (an identifier or an intrinsic). It is n
// when the prefix ends the tokens.
func attributeName(kind func(int) tokenKind, j, n int) int {
	switch kind(j) {
	case tokParentDot:
		if j+1 < n && (kind(j+1) == tokSpanDot || kind(j+1) == tokResourceDot) {
			return j + 2
		}
		return j + 1
	case tokDot, tokSpanDot, tokResourceDot, tokEventDot, tokLinkDot, tokInstrDot,
		tokEventColon, tokLinkColon, tokTraceColon, tokSpanColon, tokInstrColon:
		return j + 1
	}
	return j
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
		prev[j], next[j] = last, n
		if last >= 0 {
			next[last] = j
		}
		last = j
		if cleanable(toks[i].kind) {
			pass = append(pass, j)
		}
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
		// the position to visit next, and visitNext is set. A position the
		// pass holds twice, or one it has passed, is skipped.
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
			before, after := prev[j], next[j]
			marked := false
			switch kind(j) {
			case tokAnd, tokOr:
				marked = before < 0 || after >= n ||
					isOpeningOrConnector(kind(before)) || isClosingOrConnector(kind(after))
				if marked {
					unlink(j)
				}
			case tokOpenParen:
				// Every token between the pair is marked exactly when the
				// first unmarked token after the opening one closes it: an
				// unmarked inner parenthesis would itself be unmarked content.
				if marked = kind(after) == tokCloseParen; marked {
					after = next[after]
					unlink(next[j])
					unlink(j)
				}
			}
			if !marked {
				continue
			}
			if cleanable(kind(before)) {
				again = append(again, before)
			}
			if cleanable(kind(after)) {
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
