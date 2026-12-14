# Native ClickHouse: what cerberus uses

This note records the native ClickHouse capabilities cerberus exploits.
Cerberus is a consumer of ClickHouse's shipped native features, not a
contributor of new ones: no cerberus aggregate is proposed upstream.

## What cerberus uses

Cerberus opportunistically lowers PromQL/LogQL/TraceQL to ClickHouse's
*shipped* native aggregates and engine features whenever the connected
server supports them. Each lowering is version-floored and feature-gated,
so an older or differently-configured server transparently falls back to
the portable SQL path. The capabilities:

- **`timeSeriesRateToGrid`** (`rate`, ClickHouse 25.6; auto-enabled at 25.9,
  the left-open window fix) — computes a whole PromQL grid in one columnar pass
  per series instead of exploding each sample into per-anchor copies.
- **`timeSeriesChangesToGrid` / `timeSeriesResetsToGrid`**
  (`changes` / `resets`, ClickHouse 25.9) — same one-pass shape for the
  adjacent-pair counters.
- **`timeSeriesDerivToGrid` / `timeSeriesPredictLinearToGrid`**
  (`deriv` / `predict_linear`, ClickHouse 25.8, registry-pinned to the family's
  25.9 floor) — a per-window least-squares fit whose slope is `deriv` and whose
  `slope*t + intercept` projection is `predict_linear`, in place of the
  fan-out's `arrayFold` of Prometheus's linearRegression. `predict_linear` threads its
  whole-second horizon `t` as the aggregate's 5th parametric arg; a computed or
  fractional `t` stays on the fan-out. Both aggregates read the samples on a
  millisecond axis (`toDateTime64(ts, 3)`), so window membership and the
  regression x-axis are Prometheus's own at sub-second sample offsets. The grid
  start, step, range and offset must be whole seconds; any other query stays
  on the fan-out. `timeSeriesDerivToGrid` reports its slope per timestamp unit
  before ClickHouse 26.8 and per second from 26.8; a constant one-second probe
  through the same aggregate tells the emitted statement which, and a probe
  answer in neither unit fails the statement. Where the slope is per
  millisecond, `deriv` decides each window on its own: a window holding a
  sample inside a second answers the millisecond-axis grid, scaled to per
  second, and every other window answers a grid over the whole-second samples
  on the whole-second axis (`toDateTime(ts)`). A resample grid over the
  sub-second samples alone marks which windows hold one. Native and fan-out
  agree within the parity oracle's comparison, proven on the chDB CI substrate
  (ClickHouse 26.5) by the dual-emit parity tests
  (`range_window_deriv_chdb_test.go` / `range_window_predict_linear_chdb_test.go`);
  for samples straddling a window boundary, both agree with the Prometheus
  engine (`range_window_regression_subsecond_chdb_test.go`). At sample values
  near 1e6 and 1e9 the native `predict_linear` answers the Prometheus engine's
  value within that comparison on chDB, 26.3, 26.7 and 26.8, and so does the
  native `deriv` in every window of whole-second samples on chDB and 26.3
  (`TestLargeMagnitudeRegression_NativeMatchesPrometheus_ChDB`,
  `TestMixedPrecisionDeriv_PerWindow_ChDB`,
  `TestNaNExtremesAndSortOrder_RealCH`). Past that comparison, all near 1e9
  and tracked by cerberus issue #4820: a native `deriv` window holding a
  sub-second sample on a per-millisecond server (3.5e-9 relative in those
  tests), every native `deriv` window on 26.7 and 26.8 (up to 1.3e-8), and the
  fan-out `deriv` on every server.
- **`timeSeriesResampleToGridWithStaleness`** — native instant-vector
  selection with Prometheus staleness, retiring the staleness fan-out.
- **`condition_cache`** and **`aggregation_in_order`** — server-side
  execution settings cerberus enables where available.
- **Client-side columnar result decode** — decoding result blocks
  column-at-a-time over the Native protocol cerberus already speaks,
  rather than row-scanning.

The authoritative, generated list — exact aggregates, version floors,
experimental-setting names, and feature gates — is the catalog in
[`docs/clickhouse-optimizations.md`](clickhouse-optimizations.md). That
file is the source of truth; this note deliberately does not duplicate it.

---

For the rationale behind these choices — alternatives considered, incidents,
measurements — see [native-clickhouse.background.md](native-clickhouse.background.md).
