package testsql

import "strings"

// ProjectionConjunctions answers the offsets of every ` AND ` in sql that
// spells a row-level conjunction in a projection: one that sits neither in a
// lambda body, nor in a WHERE, PREWHERE, HAVING or JOIN ON clause, nor
// between a window frame's BETWEEN and its bound. ClickHouse's analyzer
// answers such an `and` of comparisons with its compare-chain pass, which
// walks the operands' whole expression trees, so the lowerings spell their
// projected conjunctions as nested if()s (chplan.AllOf, chsql's allOf) and
// their tests pin that none is left.
//
// A lambda body runs from its `->` to the comma or closing parenthesis that
// ends the lambda argument; a filter clause from its keyword to the next
// clause of its query or the parenthesis that closes the query. Text inside
// single quotes is skipped.
func ProjectionConjunctions(sql string) []int {
	const (
		and     = " AND "
		between = " BETWEEN "
	)
	filterKeywords := []string{" PREWHERE ", " WHERE ", " HAVING ", " ON "}
	clauseEnds := []string{
		" GROUP BY ", " ORDER BY ", " LIMIT ", " SETTINGS ", " WINDOW ", " QUALIFY ",
		" UNION ALL ", " UNION DISTINCT ", " INNER JOIN ", " LEFT JOIN ", " ARRAY JOIN ",
	}
	var (
		found    []int
		depth    int
		lambdas  []int // depths whose lambda body is open
		filters  []int // depths whose filter clause is open
		betweens []int // depths whose window frame awaits its AND
	)
	closeAt := func(stack []int, d int) []int {
		for len(stack) > 0 && stack[len(stack)-1] >= d {
			stack = stack[:len(stack)-1]
		}
		return stack
	}
	inQuote := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if c == '\'' {
			inQuote = !inQuote
		}
		if inQuote {
			continue
		}
		switch {
		case c == '(' || c == '[':
			depth++
		case c == ')' || c == ']':
			lambdas = closeAt(lambdas, depth)
			filters = closeAt(filters, depth)
			betweens = closeAt(betweens, depth)
			depth--
		case c == ',':
			lambdas = closeAt(lambdas, depth)
		case strings.HasPrefix(sql[i:], "->"):
			lambdas = append(lambdas, depth)
		case strings.HasPrefix(sql[i:], between):
			betweens = append(betweens, depth)
		case strings.HasPrefix(sql[i:], and):
			switch {
			case len(betweens) > 0 && betweens[len(betweens)-1] == depth:
				betweens = betweens[:len(betweens)-1]
			case len(lambdas) == 0 && len(filters) == 0:
				found = append(found, i)
			}
		}
		for _, end := range clauseEnds {
			if strings.HasPrefix(sql[i:], end) && len(filters) > 0 && filters[len(filters)-1] == depth {
				filters = filters[:len(filters)-1]
			}
		}
		for _, keyword := range filterKeywords {
			if strings.HasPrefix(sql[i:], keyword) {
				filters = append(filters, depth)
			}
		}
	}
	return found
}
