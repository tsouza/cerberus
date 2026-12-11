package chsql

import (
	"context"

	"github.com/tsouza/cerberus/internal/chplan"
)

// EmitCompact is the statement Emit renders for n in its compact form
// whose folds leave out their operands' disjunction (literal_tables.go),
// whatever the size of its other forms.
func EmitCompact(ctx context.Context, n chplan.Node) (string, []any, error) {
	e, err := emitStatement(ctx, n, compactUnprunedForm)
	if err != nil {
		return "", nil, err
	}
	return e.b.String(), e.args, nil
}
