package traceql_test

import (
	"context"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/traceql"
	tempo "github.com/tsouza/cerberus/internal/traceql/ast"
)

// lowerMatching lowers expr as traceql.Lower does and returns the plan of the
// spans it matches, without the /api/search envelope's decoration
// (traceql.Undecorated). Tests that pin which spans a search matches, and
// how, read it.
func lowerMatching(ctx context.Context, expr *tempo.RootExpr, s schema.Traces) (chplan.Node, error) {
	plan, err := traceql.Lower(ctx, expr, s)
	return traceql.Undecorated(plan), err
}
