//go:build chdb

package profile

import (
	"fmt"
	"strings"
)

// planHasCrossJoin reports whether an EXPLAIN PLAN actions=1 body
// contains a CROSS join. ClickHouse renders cross joins as a `Join`
// operator node followed by a `Type: CROSS` line (see the probe under
// internal/perf/profile — `Join (JOIN FillRightFirst)` / `Type: CROSS`).
// Matching `Type: CROSS` is precise: inner/left/right joins render
// `Type: INNER` / `LEFT` / `RIGHT` instead.
func planHasCrossJoin(plan string) bool {
	return strings.Contains(plan, "Type: CROSS")
}

// planHasArrayJoin reports whether the plan contains an ARRAY JOIN
// operator. ClickHouse renders it as an `ArrayJoin (ARRAY JOIN)` node.
func planHasArrayJoin(plan string) bool {
	return strings.Contains(plan, "ArrayJoin (ARRAY JOIN)") ||
		strings.Contains(plan, "ARRAY JOIN")
}

// planHasRecursiveCTE reports whether the plan reads from a recursive
// CTE. ClickHouse renders the recursion as a `ReadFromRecursiveCTEStep`
// node.
func planHasRecursiveCTE(plan string) bool {
	return strings.Contains(plan, "ReadFromRecursiveCTEStep") ||
		strings.Contains(plan, "RecursiveCTE")
}

// fromSourceLevels returns the SQL text of each FROM-source subquery
// level, OUTERMOST FIRST, so callers can run `count() FROM (<level>)` per
// level to build the intermediate-cardinality decomposition. Depth 0 is
// the full query; each subsequent entry strips one layer of `SELECT ...
// FROM (<inner>) ...` nesting, descending through every UNION ALL arm and
// down to each leaf scan.
//
// The LEFTMOST FROM source is descended at each ordinary level — the common
// fan-out shape in cerberus's emitted SQL is a straight nest of
// `SELECT ... FROM (SELECT ... FROM (... merge(...)))`, where each layer
// is the Project / Aggregate / Filter / RangeWindow stage wrapping the
// one below. A CROSS JOIN / ARRAY JOIN widens the row set WITHIN a level
// (so its inflated count shows up as that level's count()), which is
// exactly what we want the per-level count to capture. UNION ALL is the
// exception: each arm is a separate scan pipeline, so every arm is descended
// and its leaf is marked as a scan source. Join RHS and scalar/IN subqueries
// remain represented only by the level's own count.
//
// A non-recursive relational WITH head (`WITH n AS (<body>) SELECT …`,
// the shape the emitters use to name a subplan once and reference it
// several times — RangeBucketFanout's fold-cost guard, the set-op CSE) is
// INLINED before the descent: every reference to `n` is replaced by
// `(<body>)`, which is exactly what ClickHouse itself does with a
// non-recursive CTE (a name, not a materialisation), so the inlined
// statement counts the same rows at every level and the descent sees
// through the wrap. A scalar `(<body>) AS n` entry, the emitter's binding
// of a scalar subquery it reads more than once, is inlined the same way:
// ClickHouse computes the value once either way, so every level counts
// the same rows. A recursive WITH is kept intact at its level and not
// descended: the recursion's closure has no standalone per-level count.
// The outer count() still measures the post-CTE result, and the EXPLAIN
// plan flags still detect the recursive/cross operators.
// FromSourceLevels is the exported wrapper over [fromSourceLevels] for
// callers outside the corpus profiler that need the same per-level
// decomposition — notably the scale-wall pin (test/perf), which counts
// each level over its own seeded-at-scale table to derive the peak
// intermediate cardinality. Keeping the decomposition in ONE place means
// the corpus ratchet and the scale-wall pin agree on what "a pipeline
// level" is by construction.
//
// This wrapper deliberately drops the uncountable-level reasons
// [levelsWithReasons] also returns: FromSourceLevels' only caller
// (test/perf's scale-wall pin) already tolerates an individual level
// failing to count in isolation (see its own comment at the call site),
// so it has no honesty gap to plug the way [Record.FanFactor] does — see
// issue #1519 part 2.
func FromSourceLevels(query string) []string {
	levels, _ := levelsWithReasons(query)
	return levels
}

// fromSourceLevels is the levels-only view of [levelsWithReasons], kept
// for callers (and tests) that only need the descent, not why it stopped.
func fromSourceLevels(query string) []string {
	levels, _ := levelsWithReasons(query)
	return levels
}

// queryLevel is one independently countable pipeline level. scanSource marks
// the leaf of one scan pipeline; a UNION ALL therefore has one scan source per
// arm, and ProfileFixture sums their counts for its ScanRows denominator.
type queryLevel struct {
	query      string
	depth      int
	scanSource bool
}

type queryDecomposition struct {
	levels  []queryLevel
	reasons []string
}

const maxFromSourceDepth = 64

// levelsWithReasons walks the same leftmost FROM-source chain
// [fromSourceLevels] documents, and ADDITIONALLY reports, as
// uncountableReasons, every point where the descent had to stop because
// the next level is a WITH-prefixed (CTE) subquery whose body references
// names only in scope at its own level — the profiler cannot run
// `count() FROM (<that level>)` standalone, so its contribution to
// PeakIntermediate is invisible.
//
// A RECURSIVE CTE (`WITH RECURSIVE ...`) is deliberately EXCLUDED from
// the reasons returned here, even though it also stops the descent: its
// closure can sit anywhere in the plan — the leftmost chain this function
// walks, or a JOIN's right-hand branch this function (by design, see the
// package doc) never visits at all, as `nested_set_left_position` and
// `structural_not_ancestor` demonstrate: the recursive CTE lives inside a
// JOIN RHS, so this descent never even reaches it. [ProfileFixture] gets
// full, structural coverage of recursion (leftmost-chain OR join-branch)
// from EXPLAIN PLAN's HasRecursiveCTE flag instead, and adds exactly one
// "recursive_cte_step" reason from that flag — reporting it again here,
// only for the fraction of cases the leftmost chain happens to pass
// through, would both double-count some fixtures and miss others.
//
// A non-recursive WITH head — a relational `WITH c AS (...) SELECT ...`
// CTE (RangeBucketFanout's fold-cost guard in
// internal/chsql/range_bucket_fanout.go, the set-op CSE) or a scalar
// `WITH (...) AS s` binding (a scalar subquery the statement reads more
// than once) — is inlined by [inlineCTEs] before the walk, so it neither
// stops the descent nor produces a reason. What remains reported here is a
// WITH head [inlineCTEs] cannot parse, such as a literal-array binding —
// the "CTE reference" / "pre-rendered subquery splice" category from
// issue #1519.
func levelsWithReasons(query string) ([]string, []string) {
	decomposition := decomposeQuery(query, 0)
	levels := make([]string, 0, len(decomposition.levels))
	for _, level := range decomposition.levels {
		levels = append(levels, level.query)
	}
	return levels, decomposition.reasons
}

func decomposeQuery(query string, depth int) queryDecomposition {
	query = strings.TrimSpace(query)
	decomposition := queryDecomposition{
		levels: []queryLevel{{query: query, depth: depth}},
	}
	if depth >= maxFromSourceDepth {
		decomposition.levels[0].scanSource = true
		return decomposition
	}

	// A RECURSIVE top-level query: 1 level, no reason (see doc above —
	// ProfileFixture's HasRecursiveCTE-driven reason covers it).
	if hasWithRecursivePrefix(query) {
		decomposition.levels[0].scanSource = true
		return decomposition
	}
	// A non-recursive WITH-prefixed top-level query: inline its CTEs and
	// walk the result. A head the inliner cannot rewrite stays as 1 level,
	// with a reason.
	if hasWithPrefix(query) {
		inlined, ok := inlineCTEs(query)
		if !ok {
			decomposition.levels[0].scanSource = true
			decomposition.reasons = []string{uncountableCTEReason(depth)}
			return decomposition
		}
		query = inlined
		decomposition.levels[0].query = query
	}

	if arms := splitTopLevelUnionAll(query); len(arms) > 1 {
		for _, arm := range arms {
			armDecomposition := decomposeQuery(trimEnclosingParens(arm), depth+1)
			decomposition.levels = append(decomposition.levels, armDecomposition.levels...)
			decomposition.reasons = append(decomposition.reasons, armDecomposition.reasons...)
		}
		return decomposition
	}

	inner, ok := leftmostFromSubquery(query)
	if !ok {
		decomposition.levels[0].scanSource = true
		return decomposition
	}
	inner = strings.TrimSpace(inner)
	if inner == "" || strings.EqualFold(inner, query) {
		decomposition.levels[0].scanSource = true
		return decomposition
	}
	if hasWithRecursivePrefix(inner) {
		// Same rationale as the top-level case: no reason here, the
		// HasRecursiveCTE flag covers it exactly once.
		decomposition.levels[0].scanSource = true
		return decomposition
	}
	if hasWithPrefix(inner) {
		inlined, ok := inlineCTEs(inner)
		if !ok {
			decomposition.levels[0].scanSource = true
			decomposition.reasons = []string{uncountableCTEReason(depth + 1)}
			return decomposition
		}
		inner = inlined
	}

	innerDecomposition := decomposeQuery(inner, depth+1)
	decomposition.levels = append(decomposition.levels, innerDecomposition.levels...)
	decomposition.reasons = append(decomposition.reasons, innerDecomposition.reasons...)
	return decomposition
}

// splitTopLevelUnionAll splits a UNION ALL chain only at depth zero and
// outside string literals. A one-element result means query is not a top-level
// UNION ALL. Cerberus emits UNION arms parenthesised, but accepting bare SELECT
// arms as well keeps the decomposition faithful to valid ClickHouse SQL.
func splitTopLevelUnionAll(query string) []string {
	var arms []string
	start := 0
	depth := 0
	inString := false
	for i := 0; i < len(query); i++ {
		if inString {
			switch query[i] {
			case '\\':
				i++
			case '\'':
				if i+1 < len(query) && query[i+1] == '\'' {
					i++
				} else {
					inString = false
				}
			}
			continue
		}
		switch query[i] {
		case '\'':
			inString = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		default:
			if depth != 0 || !sqlWordAt(query, i, "UNION") {
				continue
			}
			allStart := skipSQLSpace(query, i+len("UNION"))
			if !sqlWordAt(query, allStart, "ALL") {
				continue
			}
			arms = append(arms, strings.TrimSpace(query[start:i]))
			i = allStart + len("ALL") - 1
			start = i + 1
		}
	}
	if len(arms) == 0 {
		return []string{query}
	}
	return append(arms, strings.TrimSpace(query[start:]))
}

func sqlWordAt(query string, start int, word string) bool {
	end := start + len(word)
	if start < 0 || end > len(query) || !strings.EqualFold(query[start:end], word) {
		return false
	}
	return (start == 0 || !isSQLWordByte(query[start-1])) &&
		(end == len(query) || !isSQLWordByte(query[end]))
}

func isSQLWordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

func skipSQLSpace(query string, start int) int {
	for start < len(query) && strings.ContainsRune(" \t\n\r", rune(query[start])) {
		start++
	}
	return start
}

func trimEnclosingParens(query string) string {
	query = strings.TrimSpace(query)
	inner, ok := balancedParen(query)
	if !ok || len(query) != len(inner)+2 {
		return query
	}
	return strings.TrimSpace(inner)
}

// uncountableCTEReason renders the human-readable line recorded in
// [Record.UncountableReasons] when the descent stops on a non-recursive
// WITH-prefixed subquery at the given depth that [inlineCTEs]
// could not rewrite.
func uncountableCTEReason(depth int) string {
	return fmt.Sprintf(
		"depth %d: WITH-prefixed subquery (a head the inliner cannot parse / pre-rendered subquery splice) not descended — "+
			"its body's inner row counts are out of scope to measure standalone", depth,
	)
}

// inlineCTEs rewrites a non-recursive `WITH <e1>[, <e2>…] <select>`
// statement, each entry a relational `name AS (<body>)` or a scalar
// `(<body>) AS name`, into `<select>` with every whole-word reference to
// each name — in the tail and in every later entry's body — replaced by
// the parenthesised body. That is the substitution ClickHouse performs
// itself for a non-recursive CTE, and a scalar subquery's value is the
// same wherever it is written, so the rewritten statement counts the same
// rows at every level; it only makes the levels visible to
// [leftmostFromSubquery]'s descent, which cannot otherwise see past a
// name whose body lives in the WITH head.
//
// Reports false, leaving the statement untouched, for anything it cannot
// rewrite faithfully: a recursive head, or a head whose shape does not
// parse as those entries (a literal-array binding, say). The emitters
// render the names as bare synthetic tokens (`_rbf_group_N`,
// `_struct_closure`, `_shared_scalar_N`), so a whole-word match outside
// string literals is the name's every reference and nothing else.
func inlineCTEs(query string) (string, bool) {
	query = strings.TrimSpace(query)
	if hasWithRecursivePrefix(query) || !hasWithPrefix(query) {
		return query, false
	}
	rest := strings.TrimSpace(query[len("WITH "):])
	var ctes []cte
	for {
		var (
			c  cte
			ok bool
		)
		if strings.HasPrefix(rest, "(") {
			c, rest, ok = scalarWithEntry(rest)
		} else {
			c, rest, ok = relationalWithEntry(rest)
		}
		if !ok {
			return query, false
		}
		ctes = append(ctes, c)
		if strings.HasPrefix(rest, ",") {
			rest = strings.TrimSpace(rest[1:])
			continue
		}
		break
	}
	if rest == "" {
		return query, false
	}
	// Substitute in declaration order: a later body may reference an
	// earlier name, and the tail may reference any of them.
	for i, c := range ctes {
		replacement := "(" + c.body + ")"
		for j := i + 1; j < len(ctes); j++ {
			ctes[j].body = replaceSQLWord(ctes[j].body, c.name, replacement)
		}
		rest = replaceSQLWord(rest, c.name, replacement)
	}
	return rest, true
}

// cte is one WITH-head entry: the name it binds and its body, without the
// body's enclosing parentheses.
type cte struct{ name, body string }

// relationalWithEntry parses the relational entry `name AS (<body>)` at the
// start of rest and answers it with what follows it.
func relationalWithEntry(rest string) (cte, string, bool) {
	nameEnd := 0
	for nameEnd < len(rest) && isSQLWordByte(rest[nameEnd]) {
		nameEnd++
	}
	name := rest[:nameEnd]
	after := skipSQLSpace(rest, nameEnd)
	if name == "" || !sqlWordAt(rest, after, "AS") {
		return cte{}, rest, false
	}
	bodyStart := skipSQLSpace(rest, after+len("AS"))
	if bodyStart >= len(rest) || rest[bodyStart] != '(' {
		return cte{}, rest, false
	}
	body, ok := balancedParen(rest[bodyStart:])
	if !ok {
		return cte{}, rest, false
	}
	return cte{name: name, body: body}, strings.TrimSpace(rest[bodyStart+len(body)+2:]), true
}

// scalarWithEntry parses the scalar entry `(<body>) AS name` at the start of
// rest — a scalar subquery bound to a name, as the emitter binds a scalar
// subquery it reads more than once — and answers it with what follows it.
func scalarWithEntry(rest string) (cte, string, bool) {
	body, ok := balancedParen(rest)
	if !ok {
		return cte{}, rest, false
	}
	after := skipSQLSpace(rest, len(body)+2)
	if !sqlWordAt(rest, after, "AS") {
		return cte{}, rest, false
	}
	nameStart := skipSQLSpace(rest, after+len("AS"))
	nameEnd := nameStart
	for nameEnd < len(rest) && isSQLWordByte(rest[nameEnd]) {
		nameEnd++
	}
	if nameEnd == nameStart {
		return cte{}, rest, false
	}
	return cte{name: rest[nameStart:nameEnd], body: body}, strings.TrimSpace(rest[nameEnd:]), true
}

// replaceSQLWord replaces every whole-word occurrence of word in s that
// sits outside single-quoted string literals with replacement.
func replaceSQLWord(s, word, replacement string) string {
	var b strings.Builder
	b.Grow(len(s))
	inStr := false
	for i := 0; i < len(s); {
		c := s[i]
		if inStr {
			b.WriteByte(c)
			if c == '\'' {
				inStr = false
			}
			i++
			continue
		}
		if c == '\'' {
			inStr = true
			b.WriteByte(c)
			i++
			continue
		}
		if sqlWordAt(s, i, word) {
			b.WriteString(replacement)
			i += len(word)
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// recursiveCTEUncountableReason is the single reason [ProfileFixture]
// records, once, whenever EXPLAIN PLAN reports a recursive CTE step
// anywhere in the plan (leftmost chain or a JOIN branch) — see
// [levelsWithReasons]' doc for why this is a structural (EXPLAIN-driven)
// signal rather than one derived from the leftmost descent.
const recursiveCTEUncountableReason = "recursive_cte_step: EXPLAIN plan reports a recursive CTE " +
	"(ReadFromRecursiveCTEStep); the per-level count() decomposition cannot see the closure's own " +
	"internal peak size, only whatever row count reaches the level that embeds it"

// hasWithPrefix reports whether query begins with a `WITH ` keyword
// (case-insensitive), i.e. carries a leading CTE chain (recursive or
// not).
func hasWithPrefix(query string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "WITH ")
}

// hasWithRecursivePrefix reports whether query begins with `WITH
// RECURSIVE ` — the RECURSIVE-step subset of [hasWithPrefix].
func hasWithRecursivePrefix(query string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "WITH RECURSIVE ")
}

// leftmostFromSubquery extracts the parenthesised subquery that is the
// leftmost FROM source of query, returning (inner, true) when the FROM
// source is a `(SELECT ...)` subquery. Returns ("", false) when the FROM
// source is a bare table / merge(...) / table function (the leaf scan) or
// when the query has no depth-0 FROM.
//
// The scan walks at paren depth 0 for the ` FROM ` keyword, then checks
// whether the next non-space token opens a `(`. If so it returns the
// balanced contents of that paren group. Single-quoted strings shield
// any ` FROM ` or parens inside literals.
func leftmostFromSubquery(query string) (string, bool) {
	fromIdx := indexDepth0(query, " FROM ")
	if fromIdx < 0 {
		return "", false
	}
	rest := strings.TrimLeft(query[fromIdx+len(" FROM "):], " \t\n\r")
	if rest == "" || rest[0] != '(' {
		return "", false
	}
	inner, ok := balancedParen(rest)
	if !ok {
		return "", false
	}
	// The subquery must itself be a SELECT (or a WITH/SELECT) to be a
	// countable FROM source. A `(merge(...))` or `('a','b')` IN-list
	// isn't a level.
	trimmed := strings.TrimSpace(inner)
	up := strings.ToUpper(trimmed)
	if !strings.HasPrefix(up, "SELECT ") && !strings.HasPrefix(up, "WITH ") && !strings.HasPrefix(up, "(") {
		return "", false
	}
	return inner, true
}

// indexDepth0 returns the byte index of the first occurrence of needle in
// s that sits at parenthesis depth 0 and outside single-quoted string
// literals. Returns -1 when not found. needle must not contain quotes or
// parens (callers pass ` FROM `).
func indexDepth0(s, needle string) int {
	depth := 0
	inStr := false
	for i := 0; i+len(needle) <= len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && strings.EqualFold(s[i:i+len(needle)], needle) {
				return i
			}
		}
	}
	return -1
}

// balancedParen, given a string whose first byte is '(', returns the
// contents between that '(' and its matching ')' (exclusive), and true.
// Returns ("", false) when the parens are unbalanced. Single-quoted
// strings shield parens.
func balancedParen(s string) (string, bool) {
	if len(s) == 0 || s[0] != '(' {
		return "", false
	}
	depth := 0
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[1:i], true
			}
		}
	}
	return "", false
}

// InlineArgs is inlineArgs, for a perf test that runs an emitted statement
// through chDB's session API.
func InlineArgs(query string, args []any) string { return inlineArgs(query, args) }

// inlineArgs substitutes the positional `?` placeholders in query with
// the literal forms of args, left to right. chDB's session API has no
// placeholder binding, so the profiler inlines bound args textually. The
// substitution is plan- and count-faithful: a bound string becomes a
// single-quoted CH string literal, numbers become bare numeric literals.
//
// `?` characters inside single-quoted string literals are NOT
// placeholders and are left untouched.
func inlineArgs(query string, args []any) string {
	if len(args) == 0 || !strings.Contains(query, "?") {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16*len(args))
	argIdx := 0
	inStr := false
	for i := 0; i < len(query); i++ {
		c := query[i]
		if inStr {
			b.WriteByte(c)
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
			b.WriteByte(c)
		case '?':
			if argIdx < len(args) {
				b.WriteString(literalArg(args[argIdx]))
				argIdx++
			} else {
				b.WriteByte(c)
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// literalArg renders a bound arg as a CH SQL literal.
func literalArg(v any) string {
	switch x := v.(type) {
	case string:
		// Single-quote, escaping embedded quotes + backslashes.
		esc := strings.ReplaceAll(x, `\`, `\\`)
		esc = strings.ReplaceAll(esc, `'`, `\'`)
		return "'" + esc + "'"
	case bool:
		if x {
			return "1"
		}
		return "0"
	default:
		return fmt.Sprintf("%v", x)
	}
}
