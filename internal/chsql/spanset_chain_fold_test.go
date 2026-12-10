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
// bound, and through the fold past it: the scan writes each distinct
// operand's filter twice, and the fold once, so a chain of a few hundred
// `&&` over long distinct filters outgrows the bound within the default size
// cap while its fold does not.
func TestIntersectChainFoldsPastStatementBound(t *testing.T) {
	t.Parallel()
	// longFilterLiteral is the length of the literal each operand's filter
	// compares the span name with, which makes each operand's filter long
	// enough that the scan outgrows the bound at outgrows operands and the
	// fold does not.
	const longFilterLiteral = 200
	const fits, outgrows = 100, 550
	literal := strings.Repeat("x", longFilterLiteral)
	for height, folded := range map[int]bool{fits: false, outgrows: true} {
		var b strings.Builder
		b.WriteString(`{ name = "` + literal + `" }`)
		for i := range height {
			b.WriteString(` && { name = "` + literal + strconv.Itoa(i) + `" }`)
		}
		if b.Len() > schema.DefaultMaxQueryExpressionSizeBytes {
			t.Fatalf("height %d: %d bytes, past the default size cap", height, b.Len())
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
