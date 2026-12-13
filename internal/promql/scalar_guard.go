package promql

import (
	"slices"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// ScalarGuard is one scalar-parameter domain check whose verdict needs a
// value only ClickHouse can produce.
//
// A literal parameter is folded at lowering time, so its domain
// ([aggregationParamDomain], [holtWintersFactorDomain]) can be applied
// on the spot. A computed parameter — `scalar(<vector>)` and arithmetic
// over it — has no value until the query runs, and neither half of
// reference Prometheus's behaviour survives being pushed into the main
// statement:
//
//   - the message quotes the offending value, and ClickHouse's `throwIf`
//     requires a *constant* message, so the value cannot be interpolated
//     into it; and
//   - folding the offending value to a sentinel instead would answer a
//     query reference rejects, which is a wrong answer, not a lenient one.
//
// So the parameter's own evaluation rides beside the plan as its own
// query. Plan projects the parameter's value series in the canonical
// Sample shape — one row per evaluation step, exactly the series
// reference's `newFParams` builds by evaluating the parameter expression
// before the aggregation — and Check is the shared domain applied to
// those values. The executor runs Plan first and fails the request with
// Check's error, so the main statement is never reached, mirroring
// reference aborting before it aggregates.
type ScalarGuard struct {
	// Name identifies the guarded parameter in traces and in the wrapped
	// error, e.g. "topk K" or "double_exponential_smoothing sf, tf".
	Name string
	// Plan projects the parameter's per-step value series as canonical
	// Samples.
	Plan chplan.Node
	// Check applies the parameter's domain to the values Plan produced,
	// in ascending timestamp order.
	Check func(values []float64) error
	// Confirm, when set, projects the parameter's values at only the
	// steps reference applies the domain to; the executor judges it only
	// once Check has rejected Plan's values (engine.Guard.Confirm).
	Confirm chplan.Node
}

// plans returns every statement g runs: Plan, then Confirm when set. A
// pass that rewrites or seals guard plans walks these, so the two cannot
// read different frames.
func (g ScalarGuard) plans() []chplan.Node {
	if g.Confirm == nil {
		return []chplan.Node{g.Plan}
	}
	return []chplan.Node{g.Plan, g.Confirm}
}

// registerScalarGuard lowers a computed scalar parameter as its own
// standalone query and records it, with its domain, on the lowering's
// guard sink.
//
// It is a no-op when the caller did not supply a sink. Every guarded
// shape reaches lowering through more entry points than the HTTP handler
// ([Lower], [LowerAt], the spec harness), and those callers ask only
// "what plan does this become". The sink is wired by the query path that
// can actually execute a second statement — see [LowerOpts.Guards].
func registerScalarGuard(ctx lowerCtx, name string, e parser.Expr, s schema.Metrics, check func([]float64) error) error {
	if ctx.guards == nil {
		return nil
	}
	plan, err := scalarGuardPlan(e, s, ctx)
	if err != nil {
		return err
	}
	appendScalarGuard(ctx.guards, ScalarGuard{Name: name, Plan: plan, Check: check})
	return nil
}

// registerConfirmedScalarGuard is [registerScalarGuard] for a parameter
// whose domain reference applies at only some steps: e is the parameter,
// checked at every step, and confirm is the parameter at only the steps
// the domain applies to, which the executor checks once e's values are
// rejected ([ScalarGuard.Confirm]).
func registerConfirmedScalarGuard(ctx lowerCtx, name string, e, confirm parser.Expr, s schema.Metrics, check func([]float64) error) error {
	if ctx.guards == nil {
		return nil
	}
	plan, err := scalarGuardPlan(e, s, ctx)
	if err != nil {
		return err
	}
	confirmPlan, err := scalarGuardPlan(confirm, s, ctx)
	if err != nil {
		return err
	}
	appendScalarGuard(ctx.guards, ScalarGuard{Name: name, Plan: plan, Check: check, Confirm: confirmPlan})
	return nil
}

// appendScalarGuard records g on sink unless sink already holds the same
// guard: the same Name, which names the domain Check applies, over the
// same Plan and Confirm statements. Such a guard reads the same values
// and reaches the same verdict, so the executor runs it once.
//
// A parameter is lowered more than once wherever a lowering tries one
// shape before another, or binds the same level in two positions (a
// computed `quantile` level is both the aggregate's parameter and the
// level its out-of-range rules read). Each lowering registers the guards
// nested in the parameter, so without this every guarded parameter would
// cost its statement once per lowering. The first registration is kept,
// so the order guards run in — the order reference evaluates them — is
// unchanged.
func appendScalarGuard(sink *[]ScalarGuard, g ScalarGuard) {
	if !slices.ContainsFunc(*sink, g.sameAs) {
		*sink = append(*sink, g)
	}
}

// sameAs reports whether g and o are the same guard: the same domain over
// the same statements.
func (g ScalarGuard) sameAs(o ScalarGuard) bool {
	if g.Name != o.Name || !g.Plan.Equal(o.Plan) || (g.Confirm == nil) != (o.Confirm == nil) {
		return false
	}
	return g.Confirm == nil || g.Confirm.Equal(o.Confirm)
}

// scalarGuardPlan lowers a scalar-typed parameter expression as the
// standalone query reference Prometheus evaluates before it reaches the
// aggregation: one value per evaluation step in range mode, one value in
// instant mode.
//
// The value expression binds per step ([scalarStepValue]) so the guard
// sees the same series reference does — a parameter that is in domain at
// the eval anchor but out of domain three steps later must still fail the
// query.
//
// Three ctx adjustments make that true regardless of where the guarded
// parameter sits in the main plan:
//
//   - the anchor moves to the synthetic step grid's own `anchor_ts`,
//     because that is what names the step in the plan built below;
//   - per-step binding is re-enabled, because the position that pinned it
//     is a constraint of the MAIN statement's embedding site and this is a
//     different statement; and
//   - the guard sink is replaced by one that is discarded. A domain nested
//     inside the parameter (an out-of-domain literal factor of a
//     double_exponential_smoothing the parameter evaluates) still defers
//     to execution rather than refusing at lowering, as it would with no
//     sink; and nothing is checked twice, because the main statement's own
//     lowering of the same parameter registers those nested guards once.
func scalarGuardPlan(e parser.Expr, s schema.Metrics, ctx lowerCtx) (chplan.Node, error) {
	value, err := lowerScalarArg(e, s, scalarGuardCtx(ctx))
	if err != nil {
		return nil, err
	}
	return syntheticScalarVector(value, nil, s, ctx), nil
}

// scalarGuardCtx is the context a guard statement lowers its parameter
// in; see [scalarGuardPlan] for each adjustment.
func scalarGuardCtx(ctx lowerCtx) lowerCtx {
	guardCtx := ctx.withStepGridAnchor()
	guardCtx.pinScalarsOnce = false
	guardCtx.guards = new([]ScalarGuard)
	return guardCtx
}

// namedSyntheticScalarVector is [syntheticScalarVector] with its rows
// named name: a guard statement that projects several parameters per step
// names each parameter's rows, and the executor hands a step's values to
// the guard's Check in name order (engine.Guard.Check).
func namedSyntheticScalarVector(name string, value chplan.Expr, s schema.Metrics, ctx lowerCtx) chplan.Node {
	plan := syntheticScalarVector(value, nil, s, ctx)
	if p, ok := plan.(*chplan.Project); ok {
		for i := range p.Projections {
			if p.Projections[i].Alias == s.MetricNameColumn {
				p.Projections[i].Expr = &chplan.LitString{V: name}
			}
		}
	}
	return plan
}
