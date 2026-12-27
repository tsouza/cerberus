package engine

import (
	"context"
	"log/slog"
	"strings"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// applyNativeKernelBounds stamps, on a query whose plan calls a native kernel
// (f.nativeKernel), how many rows ClickHouse hands the kernel per call and how
// much fuel one call may burn: the bounds that keep the kernel inside its
// sandbox (chplan.NativeKernelMaxBlockRows, chplan.NativeKernelMaxFuel). A
// server that refuses either setting runs the statement without it, and a call
// that then fails is answered by nativeKernelFailed's caller.
func applyNativeKernelBounds(ctx context.Context, f planShapeFacts) context.Context {
	if !f.nativeKernel {
		return ctx
	}
	ctx = chclient.WithQuerySetting(ctx, chopt.SettingWebAssemblyMaxInputBlockSize, chplan.NativeKernelMaxBlockRows)
	return chclient.WithQuerySetting(ctx, chopt.SettingWebAssemblyMaxFuel, chplan.NativeKernelMaxFuel)
}

// nativeKernelFailed reports whether err is a native kernel plan calls not
// answering: the server does not have the function or the function failed in
// its sandbox (chclient.IsNativeKernelFailure), or a row is outside the
// kernel's domain (chplan.NativeKernelInputMessage). The generated SQL answers
// such a query (chplan.WithoutNativeKernels). The plan is read only once such
// an error is in hand.
func nativeKernelFailed(err error, plan chplan.Node) bool {
	message, guarded := chclient.ThrowIfMessage(err)
	refused := guarded && strings.Contains(message, chplan.NativeKernelInputMessage)
	return (refused || chclient.IsNativeKernelFailure(err)) && chplan.HasNativeKernel(plan)
}

// withoutNativeKernels returns plan's generated-SQL form, for the query to run
// after err, and logs why.
func withoutNativeKernels(language string, plan chplan.Node, err error) chplan.Node {
	slog.Default().Warn("engine: a native kernel did not answer; the query runs the generated SQL",
		"cerberus_ql", language, "shape_id", planShapeID(plan), "err", err)
	return chplan.WithoutNativeKernels(plan)
}

// openPlanCursor dispatches an optimized plan for streaming and, when a native
// kernel the plan calls fails, its generated-SQL form instead: at once when
// the dispatch itself fails, and through the result's Retry when the drain
// does.
func (e *Engine) openPlanCursor(ctx context.Context, lang Lang, meta Meta, plan chplan.Node) (CursorResult, error) {
	result, err := e.dispatchPlanCursor(ctx, lang, meta, plan)
	if err != nil {
		if !nativeKernelFailed(err, plan) {
			return CursorResult{}, err
		}
		return e.dispatchPlanCursor(chclient.RenewDrainByteBudget(ctx, ctx), lang, meta, withoutNativeKernels(lang.Name(), plan, err))
	}
	if !chplan.HasNativeKernel(plan) {
		return result, nil
	}
	return e.withNativeKernelRetry(ctx, lang, meta, plan, result), nil
}

// withNativeKernelRetry returns result, a dispatch of plan opened under
// openCtx, with a Retry that answers a native kernel's failure mid-drain with
// plan's generated SQL. That dispatch keeps the Retry it would have had
// without the kernel, and every other drain error goes to result's own Retry,
// whose cursor calls the kernel too.
func (e *Engine) withNativeKernelRetry(openCtx context.Context, lang Lang, meta Meta, plan chplan.Node, result CursorResult) CursorResult {
	inner := result.Retry
	strategies, _ := chsql.SchemaStrategiesFromContext(openCtx)
	result.Retry = func(retryCtx context.Context, drainErr error) (CursorResult, bool) {
		if !nativeKernelFailed(drainErr, plan) {
			if inner == nil {
				return CursorResult{}, false
			}
			retried, ok := inner(retryCtx, drainErr)
			if !ok {
				return CursorResult{}, false
			}
			return e.withNativeKernelRetry(openCtx, lang, meta, plan, retried), true
		}
		// retryCtx is the drain's, not the one the request entered with, so
		// what the request carries on that one is put on it again.
		retryCtx = chsql.WithSchemaStrategies(retryCtx, strategies)
		retryCtx = chclient.RenewDrainByteBudget(retryCtx, openCtx)
		generated, err := e.dispatchPlanCursor(retryCtx, lang, meta, withoutNativeKernels(lang.Name(), plan, drainErr))
		if err != nil {
			// The generated SQL's own error is the request's, not the
			// kernel's.
			return CursorResult{Cursor: failedCursor{err: err}, Meta: meta}, true
		}
		return generated, true
	}
	return result
}

// failedCursor is the cursor of a statement that failed before its first row.
type failedCursor struct{ err error }

func (failedCursor) Next() bool              { return false }
func (failedCursor) Sample() chclient.Sample { return chclient.Sample{} }
func (c failedCursor) Err() error            { return c.err }
func (failedCursor) Close() error            { return nil }
func (failedCursor) Inspected() int64        { return 0 }
