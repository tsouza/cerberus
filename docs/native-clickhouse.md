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
  `slope*t + intercept` projection is `predict_linear`, retiring the
  `simpleLinearRegression`/`arrayReduce` fan-out. `predict_linear` threads its
  whole-second horizon `t` as the aggregate's 5th parametric arg; a computed or
  fractional `t` stays on the fan-out. Both aggregates read the samples on a
  millisecond axis (`toDateTime64(ts, 3)`), so window membership and the
  regression x-axis are Prometheus's own at sub-second sample offsets; the grid
  start, step, range and offset are whole seconds, and a query whose are not
  stays on the fan-out. `timeSeriesDerivToGrid` reports its slope per
  millisecond on this axis before ClickHouse 26.8 and per second from 26.8; the
  emitted statement normalises it to per second with a constant one-second
  probe through the same aggregate, so every server answers the per-second
  slope. Native and fan-out agree within the parity oracle's comparison, proven
  on the chDB CI substrate (ClickHouse 26.5) by the dual-emit parity tests
  (`range_window_deriv_chdb_test.go` / `range_window_predict_linear_chdb_test.go`)
  and, for samples straddling a window boundary, against the Prometheus engine
  by `range_window_regression_subsecond_chdb_test.go`.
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
