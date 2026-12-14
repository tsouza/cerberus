# Native ClickHouse — background

This document collects the design rationale, rejected alternatives, and upstream
positioning behind [`native-clickhouse.md`](native-clickhouse.md). It answers
"why does cerberus use ClickHouse this way, and why does it not push work
upstream" rather than "what does it use" — nothing here is needed to read the
capability list, the version floors, or the feature gates;
`native-clickhouse.md` is self-sufficient for that.

## Why the regression path reads milliseconds

`timeSeriesDerivToGrid` and `timeSeriesPredictLinearToGrid` take one timestamp
argument, which is both the least-squares x-axis and the key the aggregate
decides window membership on. The path used to feed them a whole-second axis
(`toDateTime(ts)`): it kept native bit-identical to the fan-out on
whole-second-aligned samples, but floored a sub-second sample both into the
wrong window when it straddled an edge and to the wrong instant in the fit.
Prometheus's samples are millisecond-resolution, so a millisecond axis makes
both membership and the fit Prometheus's own; the grid edges stay whole
seconds, which every eligible query's are.

The decided direction was to keep the native path auto-enabled and route to
the fan-out whenever a query's step and range can place a sub-second sample on
a window boundary. With a whole-second axis that holds for every query over a
`DateTime64` column, whatever its data, so the routing would have moved every
default-schema `deriv` and `predict_linear` onto the fan-out — the slowdown the
direction rules out. On the millisecond axis the native kernel represents
every edge an eligible query has, so no eligible query needs the route; the
whole-second eligibility of start, step, range and offset is the routing rule
that remains.

`predict_linear`'s forecast on the millisecond axis is the fitted value at the
anchor plus the slope per second times the horizon on every supported server
(26.3 through 26.8 measured; an earlier measurement of catastrophic
cancellation on a nanosecond axis no longer reproduces on them).
`timeSeriesDerivToGrid`'s slope is per timestamp unit (per millisecond here;
per nanosecond on the raw column) on 26.3.72.6, 26.4.5.143, 26.5.7.64, 26.6.8.7
and 26.7.38.18, and per second on 26.8.48.11. The emitted
statement normalises it with a scalar subquery that fits the line through
(0 s, 0) and (1 s, 1) on the same aggregate, rather than with a version flag
resolved at boot: the subquery runs on the server that finalises the
aggregate, so a fleet that mixes the two conventions during an upgrade still
gets one factor per executing server, and the factor is exactly 1 or 1000 after
rounding, so a 26.8 server's slope passes through unchanged. Any other answer
fails the statement through `throwIf`: an unchecked `round(1 / slope)` turns
a slope of zero or NaN into an infinite or NaN factor, and a unit coarser than
a second into a factor of zero, each of which would scale every slope wrong
without an error.

## Why `deriv` decides its axis window by window

How far the native slope sits from Prometheus's depends on the arithmetic the
server's aggregate runs, and that changed across versions. Measured with
gauges sampled every 15 s at random values in a 1000-wide band above a
baseline, a 5-minute window, eight seeds per baseline, against Prometheus's
`linearRegression` (Kahan sums over x relative to the window's first sample):

- On 26.3.72.6, 26.4.5.143, 26.5.7.64 and 26.6.8.7 (and the chDB 26.5
  substrate), `timeSeriesDerivToGrid` on the whole-second axis is
  Prometheus's computation: bit-identical at baselines 0, 1e6 and 1e9.
- On 26.7.38.18 and 26.8.48.11 the aggregate fits by Welford's method. Its
  slope is up to 4.1e-12 (26.7.38.18) and 5.1e-12 (26.8.48.11) relative from
  Prometheus's at baseline 1e6, and up to 6.8e-9 (26.7.38.18) and 5.9e-9
  (26.8.48.11) at 1e9 — a different rounding of the same slope, not a worse
  one: Prometheus's own slope there is up to 7.1e-9 from the exact one.

On a server that reports per millisecond, the millisecond axis runs the same
arithmetic over x values a thousand times larger, which is not Prometheus's
computation. On 26.3.72.6 it moved the slope 5e-15 relative from Prometheus's
at baseline 0, 9.3e-12 at 1e6 and up to 1.0e-8 at 1e9, against a parity bound
of 9.1e-13 and against 0 for the whole-second axis. Only a window that holds a
sample inside a second needs the millisecond axis: such a sample belongs to the
windows its millisecond falls in, and a window of whole-second samples is the
same window on either axis. Deciding per series instead would move every
window of a series with one sub-second sample onto the millisecond axis,
including windows that hold only whole-second samples, and answer those
windows differently from an instant query at the same timestamp. The flag
comes from a resample grid fed only the sub-second samples, with the window
as its staleness: its cell is non-NULL exactly when the window holds one, and
since a sub-second sample can never sit on a whole-second window edge, the
resample grid's own edge convention cannot misplace it. Each -If grid takes
only the rows it answers from — the whole-second grid the whole-second
samples, the flag grid the sub-second ones — and neither takes any row on a
per-second server, where the millisecond axis is already the whole answer.

A window holding a sub-second sample on a per-millisecond server still has
no exact answer at large values: no axis the aggregate accepts carries the
seconds Prometheus fits over and the millisecond placement at once. Before
the millisecond axis, that window floored the sample to its second, which
put it in the wrong window or at the wrong x and moved the slope far more.
The fan-out `deriv` runs Prometheus's own linearRegression (Kahan sums over
x relative to the window's first sample) and answers Prometheus's slope in
every window on every server, at a cost the native aggregate does not pay:
it materialises each window's samples. In every window of whole-second samples the native answer
matches what the native path answered before the millisecond axis: the same
whole-second grid on a per-millisecond server, and on 26.8.48.11 the
millisecond axis at most 3 units in the last place from the whole-second axis
(at most 1 at baselines 1e6 and 1e9).

## Why the native regression path keeps the experimental label despite auto-select

The auto-picker selects `ts_grid_deriv` and `ts_grid_predict_linear` on any
server `>= 25.9`, yet the registry keeps them at experimental maturity. The
label mirrors ClickHouse's own: `allow_experimental_time_series_aggregate_functions`
gates the whole family, and ClickHouse changed `timeSeriesDerivToGrid`'s slope
unit between 26.7 and 26.8 without renaming it — the kind of change an
experimental aggregate is allowed to make. The parity proven on the chDB
substrate and against the Prometheus engine is what earns the auto-select.

## Upstream positioning

The `timeSeries*ToGrid` aggregates cerberus's heavy lowerings would push
upstream are largely already shipped or in-flight by ClickHouse staff; the
one cerberus-adjacent gap lives in an engine cerberus does not use. cerberus's
actual job sits in the gap both of ClickHouse's observability tracks leave.

ClickHouse pursues observability along two parallel tracks, and cerberus
is on neither:

1. **Core "Prometheus backend"** — the `TimeSeries` table engine, the
   `prometheusQuery` / `prometheusQueryRange` PromQL engine, and the
   native `timeSeries*ToGrid` aggregates (experimental, behind
   `allow_experimental_time_series_aggregate_functions`). This track
   assumes data lives in ClickHouse's own Prometheus-shaped schema.
2. **ClickStack / HyperDX** — OpenTelemetry `otel_metrics_*` tables
   queried via SQL or Lucene, with **no** PromQL surface at all.

Cerberus's job is PromQL/LogQL/TraceQL over **arbitrary, pre-existing**
ClickHouse schemas. That sits in the gap both tracks leave: track 1
requires you adopt ClickHouse's Prometheus schema, and track 2 offers no
PromQL. Arbitrary-schema PromQL is cerberus's moat, and it is exactly the
thing neither upstream track provides.

### We are not upstreaming aggregates to ClickHouse

The decision is to **not** contribute aggregates upstream. ClickHouse's AI
contribution policy is permissive, so policy is not the blocker. The
reasons are substantive:

- Most candidate native aggregates cerberus would have proposed
  (`increase`, the `*_over_time` family, classic `histogram_quantile`) are
  **already shipped or in-flight** by ClickHouse staff.
- The one cerberus-adjacent gap — exp-histogram `histogram_quantile` —
  lives inside ClickHouse's **own** `prometheusQuery` PromQL engine, which
  cerberus does not use. Fixing it there would not help cerberus.
- Cerberus's real value — arbitrary-schema PromQL/LogQL/TraceQL — is not
  expressible as a single aggregate and sits in the gap both ClickHouse
  tracks leave. There is nothing schema-agnostic to upstream.

So cerberus stays a consumer of ClickHouse's shipped native features, not a
contributor of new ones. If that calculus changes — a genuinely novel
aggregate with no upstream equivalent and clear cross-track value — this
document is where that reasoning is recorded.
