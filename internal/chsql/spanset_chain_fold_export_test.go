package chsql

import (
	"context"
	"fmt"

	"github.com/tsouza/cerberus/internal/chplan"
)

// FoldSpansetChainWritten renders the chain of spanset operations n heads
// through the fold from the inputs that write each operand's filter where
// they read it, whatever its relational rendering's size and its distinct
// operands, so a test can compare the renderings of a chain short enough to
// have them all.
func FoldSpansetChainWritten(ctx context.Context, n chplan.Node) (string, []any, error) {
	return foldSpansetChain(ctx, n, func(e *emitter, c *spansetChain) error {
		return e.emitSpansetChainFoldFrom(c, e.writtenFoldInputs)
	})
}

// FoldSpansetChainShared is FoldSpansetChainWritten from the inputs that
// write each distinct operand's filter once, with the disjunction of their
// own filters that prunes what ClickHouse reads.
func FoldSpansetChainShared(ctx context.Context, n chplan.Node) (string, []any, error) {
	return foldSpansetChain(ctx, n, func(e *emitter, c *spansetChain) error {
		return e.emitSpansetChainFoldFrom(c, e.sharedFoldInputs(true))
	})
}

// FoldSpansetChainSharedUnpruned is FoldSpansetChainShared without that
// disjunction, as a chain past the statement bound renders.
func FoldSpansetChainSharedUnpruned(ctx context.Context, n chplan.Node) (string, []any, error) {
	return foldSpansetChain(ctx, n, func(e *emitter, c *spansetChain) error {
		return e.emitSpansetChainFoldFrom(c, e.sharedFoldInputs(false))
	})
}

// OverRunFlags is fold rendering a chain whose fold reads its runs'
// operands' flags from the runs' flags whatever its distinct operands, as a
// chain of more than maxCapturedFoldOperands reads them.
func OverRunFlags(fold func(context.Context, chplan.Node) (string, []any, error)) func(context.Context, chplan.Node) (string, []any, error) {
	return func(ctx context.Context, n chplan.Node) (string, []any, error) {
		return fold(context.WithValue(ctx, overRunFlagsKey{}, true), n)
	}
}

type overRunFlagsKey struct{}

func foldSpansetChain(ctx context.Context, n chplan.Node, fold func(*emitter, *spansetChain) error) (string, []any, error) {
	e := newEmitter(ctx)
	chain, ok := e.spansetChainOf(n)
	if !ok {
		return "", nil, fmt.Errorf("%w: %T heads no chain the fold renders", ErrUnsupported, n)
	}
	if over, _ := ctx.Value(overRunFlagsKey{}).(bool); over {
		chain.capturedOperands = 0
	}
	if err := fold(e, chain); err != nil {
		return "", nil, err
	}
	return e.b.String(), e.args, nil
}

// MaxRelationalSpansetChain is maxRelationalSpansetChain, the most
// operations a chain the fold can render renders relationally.
const MaxRelationalSpansetChain = maxRelationalSpansetChain

// InlinedLength is inlinedLength, the length of a statement once its args
// are written in, as the client writes them.
func InlinedLength(sql string, args []any) int64 { return inlinedLength(len(sql), args) }

// MaxEmittedSQLBytes is maxEmittedSQLBytes, the default emitted-statement
// bound.
const MaxEmittedSQLBytes = maxEmittedSQLBytes

// MaxWrittenFoldOperands is maxWrittenFoldOperands, the most distinct
// operands a fold writes each operand's filter where it reads it for.
const MaxWrittenFoldOperands = maxWrittenFoldOperands
