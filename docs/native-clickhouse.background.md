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

Measured on 26.3.72.6 and 26.8.48.11 against whole-second-aligned samples, the
millisecond axis moves a cell by at most one unit in the last place against the
whole-second axis, for both functions — inside the parity oracle's relative
bound, and the reason the dual-emit tests compare within it rather than
bit-for-bit.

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
rounding, so a 26.8 server's slope passes through unchanged.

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
