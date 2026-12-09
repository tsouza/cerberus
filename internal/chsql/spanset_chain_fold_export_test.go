package chsql

import (
	"context"
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
)

// FoldSpansetChain renders the chain of spanset operations n heads through
// the fold, whatever its relational rendering's size, so a test can compare
// the two renderings of a chain short enough to have both.
func FoldSpansetChain(ctx context.Context, n chplan.Node) (string, []any, error) {
	e := newEmitter(ctx)
	chain, ok := e.spansetChainOf(n)
	if !ok {
		return "", nil, fmt.Errorf("%w: %T heads no chain the fold renders", ErrUnsupported, n)
	}
	if err := e.emitSpansetChainFold(chain); err != nil {
		return "", nil, err
	}
	return e.b.String(), e.args, nil
}

// MaxRelationalSpansetChain is maxRelationalSpansetChain, the most
// operations a chain the fold can render renders relationally.
const MaxRelationalSpansetChain = maxRelationalSpansetChain
