package chsql_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
	tql "github.com/tsouza/cerberus/internal/traceql"
	"github.com/tsouza/cerberus/internal/traceql/ast"
)

// TestSpansetChainFoldTakesOverPastMaxRelational pins where the fold takes
// over a chain: a chain of MaxRelationalSpansetChain operations renders
// relationally, a closure per relation, and one more renders as the fold,
// one arrayFold over the chain's steps. (A union relation, `&>>`, renders
// past the statement bound sooner, and the fold takes over there.)
func TestSpansetChainFoldTakesOverPastMaxRelational(t *testing.T) {
	t.Parallel()
	for _, op := range []string{">>", "~", "!>", "<<", "||"} {
		for height, folded := range map[int]bool{
			chsql.MaxRelationalSpansetChain:     false,
			chsql.MaxRelationalSpansetChain + 1: true,
		} {
			q := "{ }" + strings.Repeat(" "+op+" { }", height)
			expr, err := ast.Parse(q)
			if err != nil {
				t.Fatalf("parse %q: %v", q, err)
			}
			plan, err := tql.Lower(context.Background(), expr, schema.DefaultOTelTraces())
			if err != nil {
				t.Fatalf("lower %q: %v", q, err)
			}
			sql, _, err := chsql.Emit(context.Background(), plan)
			if err != nil {
				t.Fatalf("emit %q: %v", q, err)
			}
			if got := strings.Contains(sql, "`_sf_kept`"); got != folded {
				t.Errorf("%q: rendered by the fold %t; want %t", q, got, folded)
			}
		}
	}
}

// TestIntersectChainFoldsPastStatementBound pins that a chain of `&&` alone
// renders as one scan however tall while that scan fits the statement
// bound, and through the fold past it: the scan writes each operand's filter
// twice, so a chain of thousands of `&&` over two filters outgrows the bound
// well within the default size cap.
func TestIntersectChainFoldsPastStatementBound(t *testing.T) {
	t.Parallel()
	const fits, outgrows = 100, 4000
	for height, folded := range map[int]bool{fits: false, outgrows: true} {
		var b strings.Builder
		b.WriteString("{ duration > 1 }")
		for i := range height {
			b.WriteString(" && { duration > " + strconv.Itoa(1+(i+1)%2) + " }")
		}
		expr, err := ast.Parse(b.String())
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		plan, err := tql.Lower(context.Background(), expr, schema.DefaultOTelTraces())
		if err != nil {
			t.Fatalf("lower: %v", err)
		}
		sql, _, err := chsql.Emit(context.Background(), plan)
		if err != nil {
			t.Fatalf("height %d: %v", height, err)
		}
		if got := strings.Contains(sql, "`_sf_kept`"); got != folded {
			t.Errorf("height %d: rendered by the fold %t; want %t", height, got, folded)
		}
	}
}
