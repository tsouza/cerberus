# Function & construct coverage

The single pre-adoption question for a drop-in gateway is: **does it support
the queries my dashboards and alerts already run?** This page answers it
construct-by-construct for all three heads — every PromQL function /
aggregation / operator, every LogQL stage / aggregation, every TraceQL
intrinsic / metrics-op — with an honest support status.

## How to read this

Cerberus parses PromQL with the upstream Apache `prometheus/promql/parser`,
and parses LogQL and TraceQL with its own in-house clean-room Apache
reimplementations (`internal/logql/lsyntax`, `internal/traceql/ast`),
validated against the upstream AGPL `grafana/loki/v3/pkg/logql/syntax` and
`grafana/tempo/pkg/traceql` parsers as test-only differential oracles. So
anything those reference parsers accept, cerberus parses. The status below
reflects whether cerberus's full
`parse → fold → lower → optimize → emit` pipeline turns a symbol into
ClickHouse SQL, measured against what the reference backend does with the
same query.

| Status                               | Meaning                                                                                                                                                                                                                                                                                                                |
| ------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Supported**                        | Cerberus lowers it and the reference backend accepts it too — exact parity. This is the overwhelming majority of the surface.                                                                                                                                                                                          |
| **Supported (experimental)**         | A symbol the upstream parser gates behind an experimental-functions flag. Cerberus enables that flag in its production parser (PromQL: `--enable-feature=promql-experimental-functions`), so these work out of the box. Treat them as you would on upstream — they are experimental *upstream*, not flaky in cerberus. |
| **Supported (cerberus extension)**   | Cerberus accepts a query the reference's default configuration rejects, and answers it correctly. Rare; called out explicitly.                                                                                                                                                                                         |
| **Rejected (parity with reference)** | Cerberus rejects it *and so does the reference* under the same configuration — a deliberate, parity-preserving gate, not a gap.                                                                                                                                                                                        |
| **Not yet supported**                | Cerberus rejects a symbol the reference accepts — a real coverage gap. Specific argument *shapes* of supported symbols carry it too, and are counted separately in [Coverage at a glance](#coverage-at-a-glance).                                                                                                      |

This is the human-facing translation of cerberus's machine-readable
conformance **ledger** in [`test/surface-parity/`](../test/surface-parity/)
([Layer 6d](test-strategy.md#layer-6d--function-surface-parity-ledger) of the
test map). The ledger classifies each symbol four ways — `parity-accept`,
`parity-reject`, `wrong-reject`, `wrong-accept` — which is the right vocabulary
for the test ratchet but the wrong one for a reader. The table above performs
that translation.

The ledger is **symbol-level**: it records whether cerberus accepts a symbol at
all, not which argument *shapes* of that symbol it accepts. A function listed
as Supported here can still reject a specific argument shape the reference
accepts (a computed rather than literal scalar, say). Those narrower gaps are
tracked one-per-entry as `class: "divergence"` rows in
[`test/rejection-parity/catalogue/`](../test/rejection-parity/catalogue),
each citing an open issue and held to a count ceiling plus an age cap — see
[`test/rejection-parity/doc.go`](../test/rejection-parity/doc.go).

## Coverage at a glance

The numbers below are derived directly from
[`test/surface-parity/inventory/`](../test/surface-parity/inventory),
the pinned ledger of every grammar symbol the three upstream parsers expose.
The table is rendered from it by `.github/scripts/gen-coverage.mjs`, and every cell is
re-derived from the ledger on each pull request by the `doc-counts` gate
([`.github/scripts/doc-counts.mjs`](../.github/scripts/doc-counts.mjs)), so a
figure here can only ever be what the ledger tallies.

<!-- BEGIN AUTOGEN: coverage-glance (.github/scripts/gen-coverage.mjs) -->

| Head      | Symbols probed | Supported (incl. experimental) | Intentionally rejected (parity) | Wrong-rejected symbols |
| --------- | -------------- | ------------------------------ | ------------------------------- | ---------------------- |
| PromQL    | 127            | 127                            | 0                               | 0                      |
| LogQL     | 62             | 62                             | 0                               | 0                      |
| TraceQL   | 45             | 45                             | 0                               | 0                      |
| **Total** | **234**        | **234**                        | **0**                           | **0**                  |

<!-- END AUTOGEN: coverage-glance -->

> **This is an accept/reject ledger, not a correctness score.** "228/228
> supported" means cerberus *lowers to SQL* all 228 grammar symbols, each one
> the reference also accepts or a
> [query-context function](#a-note-on-the-promql-query-context-functions). It
> does **not** mean those 228 symbols return numerically correct rows — that is what the
> [differential harnesses](compatibility.md) measure (an accepted symbol
> can still emit wrong rows). Cite this number as **surface / rejection
> parity**, never as numerical correctness coverage.

### What the wrong-rejection column measures, and what it does not

The `Wrong-rejected symbols` column counts **symbols**, one probe each: it is
zero across all three heads, and what that buys a reader is that no grammar
symbol is wholly missing — cerberus lowers every one the reference backends
accept. It is silent on argument shapes. A symbol reaches the table through a
single canonical probe, so a function that lowers `sort_by_label(v, "l")` and
rejects `sort_by_label(v)` still counts as one supported symbol.

Shape-level wrong-rejections are measured separately, by the rejection-parity
catalogue: across all three heads it records **6** open divergences — queries
the reference backend answers and cerberus rejects. Two are argument shapes;
one is a TraceQL spanset filter or spanset operation after another pipeline stage, where it follows `by()` or `select()` or sits in a query whose spanset filters read what reference Tempo's fetch layer decides; three are PromQL queries whose answer the `anchored` or `smoothed` range-selector modifier changes. Each is one `class: "divergence"` row in
[`test/rejection-parity/catalogue/`](../test/rejection-parity/catalogue),
carries an open GitHub issue tracking its closure, and is re-verified against
both backends on every compat run in both directions — cerberus must still
reject it and the reference must still accept it — under a count ceiling and an
age cap ([`test/rejection-parity/doc.go`](../test/rejection-parity/doc.go)).
That count is re-derived from the catalogue by the same `doc-counts` gate that
validates the table above.

A PromQL query whose instants leave 1677-09-21T00:12:43.145224192Z to
2262-04-11T23:47:16.854775807Z, the int64 nanoseconds ClickHouse's
DateTime64(9) holds, is answered. A window is cut back to the range, which
holds every stored sample, with `rate`, `increase` and `delta` extrapolating
to the uncut window's edges over float samples and native and classic
histograms alike, and a grid that reads no sample there is moved into it. A
query that still needs an instant outside the range is evaluated in a frame
shifted in time by a multiple of every subquery step, with stored samples read
shifted into it and result timestamps shifted back; a result
timestamp outside the range is reported in milliseconds. A range query
spanning more than a frame holds is answered as consecutive runs of its
steps, and a range of one instant at its one instant, whatever its step. A
query whose subqueries reach further back than the range is long
evaluates the inner expression of each outermost subquery over its grid in
runs of their own, each reading only the storage Prometheus's own wrapped
read bounds.

Read the two measurements together, never one for the other: every grammar
symbol lowers, and a counted, individually-tracked set of argument shapes and
instants does not.

### A note on the PromQL query-context functions

`start()`, `end()`, `range()` and `step()` are experimental upstream and
**Supported** in cerberus. Cerberus folds each to a constant once per query,
wherever it sits (at the root, as a scalar argument, inside a subquery), exactly
as `foldQueryContextFunctions` does in Prometheus v3.16.0, the release its
parser, its test oracle and the surface-parity reference server all run:

| Function  | Instant query at `t` | Range query over `[start, end]` |
| --------- | -------------------- | ------------------------------- |
| `start()` | `t`                  | `start`                         |
| `end()`   | `t`                  | `end`                           |
| `range()` | `0`                  | `end - start`                   |
| `step()`  | `0`                  | the query_range step            |

Every value is in seconds. `start()` and `end()` are Unix times truncated to
whole milliseconds.

The `@ start()` / `@ end()` modifiers are a separate construct, also
**Supported**, and listed under Modifiers.

`start_timestamp(v)` is **Supported (experimental)** and answers an empty
vector, for instant and range queries, as Prometheus does without its
`use-start-timestamps` feature flag.

### PromQL: unquoted names (cerberus extension)

Cerberus parses PromQL with upstream's unquoted-names option on, the
parser setting behind Prometheus's `promql-unquoted-utf8-names` feature
flag, and the compatibility lane runs one of its two reference servers with
that flag (the other with Prometheus's default flags). A name
may hold Unicode letters and non-leading dots without quotes:

- a bare dotted metric name in selector position, such as
  `http.server.duration`, `rate(http.server.duration[5m])` or
  `http.server.duration{job="api"}`, selects what
  `{__name__="http.server.duration"}` selects;
- a dotted label name works in a matcher (`foo{service.name="api"}`), in
  a `by`, `without`, `on`, `ignoring`, `group_left` or `group_right` list
  and as a label function's label argument, as its quoted form
  (`"service.name"`) does;
- Unicode letters work in metric and label names (`température{équipe="ops"}`).

This is **Supported (cerberus extension)**: Prometheus's default
configuration rejects all of these. The parser reads the text the client
sent, so every error position is a position in that text.

Cerberus differs from upstream's option in one reading: a keyword directly
followed by a dot and a digit is the keyword and then a number, as it is
without the option. `1 > bool.5` compares with `0.5`, `foo offset.5`
offsets by 500ms and `time() atan2.5` is `atan2` with `0.5`; Prometheus
with `promql-unquoted-utf8-names` reads `bool.5`, `offset.5` and `atan2.5`
as metric names. This holds for every keyword of the PromQL lexer, so a
name such as `sum.5` or `fill.5`, which that flag reads as a metric name,
is rejected, as Prometheus's default configuration rejects it.

Cerberus answers a series under the Prometheus spelling of its stored
metric name, a dot written as an underscore
([`operations.md`](operations.md)): `compat.meta.dotted` answers with
`__name__="compat_meta_dotted"`, where Prometheus with
`promql-unquoted-utf8-names` answers with the name as stored. It answers a
stored label name the same way: `sum by (http.route) (dotted_labels_gauge)`
answers the groups and values Prometheus answers, each labelled `http_route`
where Prometheus labels it `http.route`.

Every way the extension changes an answer from Prometheus's default
configuration is one of the rows below. The `/format_query` answer is
shown, or `rejected` for a 400 parse error.

| Query                                                 | Prometheus default                                    | Cerberus                                              | Prometheus with `promql-unquoted-utf8-names`          |
| ----------------------------------------------------- | ----------------------------------------------------- | ----------------------------------------------------- | ----------------------------------------------------- |
| `http.server.duration`                                | rejected                                              | `http.server.duration`                                | `http.server.duration`                                |
| `rate(http.server.duration[5m])`                      | rejected                                              | `rate(http.server.duration[5m])`                      | `rate(http.server.duration[5m])`                      |
| `http.server.duration{job="api"}`                     | rejected                                              | `http.server.duration{job="api"}`                     | `http.server.duration{job="api"}`                     |
| `on.total + Inf.total`                                | rejected                                              | `on.total + Inf.total`                                | `on.total + Inf.total`                                |
| `température{équipe="ops"}`                           | rejected                                              | `température{équipe="ops"}`                           | `température{équipe="ops"}`                           |
| `foo{service.name="api"}`                             | rejected                                              | `foo{service.name="api"}`                             | `foo{service.name="api"}`                             |
| `foo{"service.name"="api"}`                           | `foo{"service.name"="api"}`                           | `foo{service.name="api"}`                             | `foo{service.name="api"}`                             |
| `sum by (service.name) (foo)`                         | rejected                                              | `sum by (service.name) (foo)`                         | `sum by (service.name) (foo)`                         |
| `sum by ("service.name") (foo)`                       | `sum by ("service.name") (foo)`                       | `sum by (service.name) (foo)`                         | `sum by (service.name) (foo)`                         |
| `foo + on (service.name) group_left (team.name) bar`  | rejected                                              | `foo + on (service.name) group_left (team.name) bar`  | `foo + on (service.name) group_left (team.name) bar`  |
| `sum by (a:b) (foo)`                                  | `sum by ("a:b") (foo)`                                | rejected                                              | rejected                                              |
| `foo + on (a:b) bar`                                  | `foo + on ("a:b") bar`                                | rejected                                              | rejected                                              |
| `1 > bool.5`                                          | `1 > bool 0.5`                                        | `1 > bool 0.5`                                        | `1 > bool.5`                                          |
| `foo offset.5`                                        | `foo offset 500ms`                                    | `foo offset 500ms`                                    | rejected                                              |
| `time() atan2.5`                                      | `time() atan2 0.5`                                    | `time() atan2 0.5`                                    | rejected                                              |
| `sum.5`                                               | rejected                                              | rejected                                              | `sum.5`                                               |
| `sum by ("bool.5") (foo)`                             | `sum by ("bool.5") (foo)`                             | `sum by ("bool.5") (foo)`                             | `sum by (bool.5) (foo)`                               |

A query both configurations reject can carry a different message, because
a dotted run is one name: `foo a.b` is rejected with
`1:5: parse error: unexpected identifier "a.b"`, where Prometheus's default
configuration names `"a"`. `internal/promql/promparse`'s
`TestUnquotedNamesExtensionDocumented` parses every row of the table with
all three configurations and fails when this section and the parser
disagree.

#### Declared differences in the compatibility lane

The PromQL compatibility lane runs its corpus against two reference
servers: Prometheus with its default flags, and Prometheus with
`promql-unquoted-utf8-names`. Every corpus query cerberus answers
differently from one of them is a declared difference, listed below and in
`compatibility/prometheus/declared-differences.json` with the concrete
answer of each server. That server's corpus run leaves the query out, and
the lane asks it of cerberus and of both references on every run and fails
when any answer is not the recorded one. Any other difference from either
reference fails the lane. A cell is the HTTP status of an instant
`/api/v1/query` at the lane's end time, marked `(differs)` where the
reference's answer is not cerberus's.

| Query                                                                                                    | Prometheus default | Cerberus | Prometheus with `promql-unquoted-utf8-names` |
| -------------------------------------------------------------------------------------------------------- | ------------------ | -------- | -------------------------------------------- |
| `compat.meta.dotted`                                                                                     | 400 (differs)      | 200      | 200 (differs)                                |
| `sum(compat.meta.dotted)`                                                                                | 400 (differs)      | 200      | 200                                          |
| `count_over_time(compat.meta.dotted[5m])`                                                                | 400 (differs)      | 200      | 200                                          |
| `compat.meta.dotted{form="dotted"} * 2`                                                                  | 400 (differs)      | 200      | 200                                          |
| `compat_méta_utf8 * 1`                                                                                   | 400 (differs)      | 200      | 200                                          |
| `dotted_labels_gauge{http.route="/users"}`                                                               | 400 (differs)      | 200      | 200 (differs)                                |
| `count(dotted_labels_gauge{http.route="/users"})`                                                        | 400 (differs)      | 200      | 200                                          |
| `count(dotted_labels_gauge{service.name="svc-api"})`                                                     | 400 (differs)      | 200      | 200                                          |
| `sum by (http.route) (dotted_labels_gauge)`                                                              | 400 (differs)      | 200      | 200 (differs)                                |
| `sum by ("http.route") (dotted_labels_gauge)`                                                            | 200 (differs)      | 200      | 200 (differs)                                |
| `sum by (service.name) (dotted_labels_gauge)`                                                            | 400 (differs)      | 200      | 200 (differs)                                |
| `count without (service.name, http.route) (dotted_labels_gauge)`                                         | 400 (differs)      | 200      | 200 (differs)                                |
| `sum by (team.name) (dotted_labels_gauge) / on (team.name) count by (team.name) (dotted_labels_gauge)`   | 400 (differs)      | 200      | 200 (differs)                                |
| `dotted_labels_gauge * on (team.name, http.route) group_left () dotted_labels_gauge`                     | 400 (differs)      | 200      | 200 (differs)                                |
| `sum(up) # it's a comment\n+ sum(compat.meta.dotted)`                                                    | 400 (differs)      | 200      | 200                                          |
| `sum by (a:b) (demo_memory_usage_bytes)`                                                                 | 200 (differs)      | 400      | 400                                          |
| `demo_num_cpus > bool.5`                                                                                 | 200                | 200      | 200 (differs)                                |
| `demo_num_cpus offset.5`                                                                                 | 200                | 200      | 400 (differs)                                |
| `time() atan2.5`                                                                                         | 200                | 200      | 400 (differs)                                |
| `sum.5`                                                                                                  | 400                | 400      | 200 (differs)                                |

## Per-symbol tables

The tables below are generated from the inventory, as is the summary table
above; regenerate both after a burndown that changes the surface with:

```sh
CERBERUS_UPDATE_INVENTORY=1 go test ./test/surface-parity/   # re-pin the ledger
node .github/scripts/gen-coverage.mjs                        # re-render this doc
```

The `Probe` column is the exact query the ledger evaluates for that symbol.

<!-- BEGIN AUTOGEN: coverage-tables (.github/scripts/gen-coverage.mjs) -->

### PromQL (127 symbols)

#### Aggregations

| Symbol         | Probe                   | Status    |
| -------------- | ----------------------- | --------- |
| `avg`          | `avg(up)`               | Supported |
| `bottomk`      | `bottomk(3, up)`        | Supported |
| `count`        | `count(up)`             | Supported |
| `count_values` | `count_values("v", up)` | Supported |
| `group`        | `group(up)`             | Supported |
| `limit_ratio`  | `limit_ratio(0.5, up)`  | Supported |
| `limitk`       | `limitk(3, up)`         | Supported |
| `max`          | `max(up)`               | Supported |
| `min`          | `min(up)`               | Supported |
| `quantile`     | `quantile(0.9, up)`     | Supported |
| `stddev`       | `stddev(up)`            | Supported |
| `stdvar`       | `stdvar(up)`            | Supported |
| `sum`          | `sum(up)`               | Supported |
| `topk`         | `topk(3, up)`           | Supported |

#### Functions

| Symbol                         | Probe                                                                            | Status                   |
| ------------------------------ | -------------------------------------------------------------------------------- | ------------------------ |
| `abs`                          | `abs(up)`                                                                        | Supported                |
| `absent`                       | `absent(up)`                                                                     | Supported                |
| `absent_over_time`             | `absent_over_time(up[5m])`                                                       | Supported                |
| `acos`                         | `acos(up)`                                                                       | Supported                |
| `acosh`                        | `acosh(up)`                                                                      | Supported                |
| `asin`                         | `asin(up)`                                                                       | Supported                |
| `asinh`                        | `asinh(up)`                                                                      | Supported                |
| `atan`                         | `atan(up)`                                                                       | Supported                |
| `atanh`                        | `atanh(up)`                                                                      | Supported                |
| `avg_over_time`                | `avg_over_time(up[5m])`                                                          | Supported                |
| `ceil`                         | `ceil(up)`                                                                       | Supported                |
| `changes`                      | `changes(http_server_request_duration_count[5m])`                                | Supported                |
| `clamp`                        | `clamp(up, 0.5, 0.5)`                                                            | Supported                |
| `clamp_max`                    | `clamp_max(up, 0.5)`                                                             | Supported                |
| `clamp_min`                    | `clamp_min(up, 0.5)`                                                             | Supported                |
| `cos`                          | `cos(up)`                                                                        | Supported                |
| `cosh`                         | `cosh(up)`                                                                       | Supported                |
| `count_over_time`              | `count_over_time(up[5m])`                                                        | Supported                |
| `day_of_month`                 | `day_of_month(up)`                                                               | Supported                |
| `day_of_week`                  | `day_of_week(up)`                                                                | Supported                |
| `day_of_year`                  | `day_of_year(up)`                                                                | Supported                |
| `days_in_month`                | `days_in_month(up)`                                                              | Supported                |
| `deg`                          | `deg(up)`                                                                        | Supported                |
| `delta`                        | `delta(http_server_request_duration_count[5m])`                                  | Supported                |
| `deriv`                        | `deriv(http_server_request_duration_count[5m])`                                  | Supported                |
| `double_exponential_smoothing` | `double_exponential_smoothing(http_server_request_duration_count[5m], 0.5, 0.5)` | Supported (experimental) |
| `end`                          | `end()`                                                                          | Supported (experimental) |
| `exp`                          | `exp(up)`                                                                        | Supported                |
| `first_over_time`              | `first_over_time(up[5m])`                                                        | Supported                |
| `floor`                        | `floor(up)`                                                                      | Supported                |
| `histogram_avg`                | `histogram_avg(showcase_latency_exp_hist)`                                       | Supported                |
| `histogram_count`              | `histogram_count(showcase_latency_exp_hist)`                                     | Supported                |
| `histogram_fraction`           | `histogram_fraction(0, 1, showcase_latency_exp_hist)`                            | Supported                |
| `histogram_quantile`           | `histogram_quantile(0.9, showcase_latency_exp_hist)`                             | Supported                |
| `histogram_quantiles`          | `histogram_quantiles(showcase_latency_exp_hist, "q", 0.5, 0.9)`                  | Supported (experimental) |
| `histogram_stddev`             | `histogram_stddev(showcase_latency_exp_hist)`                                    | Supported                |
| `histogram_stdvar`             | `histogram_stdvar(showcase_latency_exp_hist)`                                    | Supported                |
| `histogram_sum`                | `histogram_sum(showcase_latency_exp_hist)`                                       | Supported                |
| `hour`                         | `hour(up)`                                                                       | Supported                |
| `idelta`                       | `idelta(http_server_request_duration_count[5m])`                                 | Supported                |
| `increase`                     | `increase(http_server_request_duration_count[5m])`                               | Supported                |
| `info`                         | `info(http_server_request_duration_count)`                                       | Supported (experimental) |
| `integral`                     | `integral(up[5m], 0.5)`                                                          | Supported                |
| `irate`                        | `irate(http_server_request_duration_count[5m])`                                  | Supported                |
| `label_join`                   | `label_join(up, "dst", ",", "job")`                                              | Supported                |
| `label_replace`                | `label_replace(up, "dst", "$1", "job", "(.*)")`                                  | Supported                |
| `last_over_time`               | `last_over_time(up[5m])`                                                         | Supported                |
| `ln`                           | `ln(up)`                                                                         | Supported                |
| `log10`                        | `log10(up)`                                                                      | Supported                |
| `log2`                         | `log2(up)`                                                                       | Supported                |
| `mad_over_time`                | `mad_over_time(up[5m])`                                                          | Supported (experimental) |
| `max_of`                       | `max_of(0.5, 0.5)`                                                               | Supported (experimental) |
| `max_over_time`                | `max_over_time(up[5m])`                                                          | Supported                |
| `min_of`                       | `min_of(0.5, 0.5)`                                                               | Supported (experimental) |
| `min_over_time`                | `min_over_time(up[5m])`                                                          | Supported                |
| `minute`                       | `minute(up)`                                                                     | Supported                |
| `month`                        | `month(up)`                                                                      | Supported                |
| `pi`                           | `pi()`                                                                           | Supported                |
| `predict_linear`               | `predict_linear(http_server_request_duration_count[5m], 0.5)`                    | Supported                |
| `present_over_time`            | `present_over_time(up[5m])`                                                      | Supported                |
| `quantile_over_time`           | `quantile_over_time(0.5, up[5m])`                                                | Supported                |
| `rad`                          | `rad(up)`                                                                        | Supported                |
| `range`                        | `range()`                                                                        | Supported (experimental) |
| `rate`                         | `rate(http_server_request_duration_count[5m])`                                   | Supported                |
| `resets`                       | `resets(http_server_request_duration_count[5m])`                                 | Supported                |
| `round`                        | `round(up, 0.5)`                                                                 | Supported                |
| `scalar`                       | `scalar(up)`                                                                     | Supported                |
| `sgn`                          | `sgn(up)`                                                                        | Supported                |
| `sin`                          | `sin(up)`                                                                        | Supported                |
| `sinh`                         | `sinh(up)`                                                                       | Supported                |
| `sort`                         | `sort(up)`                                                                       | Supported                |
| `sort_by_label`                | `sort_by_label(up, "s")`                                                         | Supported (experimental) |
| `sort_by_label_desc`           | `sort_by_label_desc(up, "s")`                                                    | Supported (experimental) |
| `sort_desc`                    | `sort_desc(up)`                                                                  | Supported                |
| `sqrt`                         | `sqrt(up)`                                                                       | Supported                |
| `start`                        | `start()`                                                                        | Supported (experimental) |
| `start_timestamp`              | `start_timestamp(up)`                                                            | Supported (experimental) |
| `stddev_over_time`             | `stddev_over_time(up[5m])`                                                       | Supported                |
| `stdvar_over_time`             | `stdvar_over_time(up[5m])`                                                       | Supported                |
| `step`                         | `step()`                                                                         | Supported (experimental) |
| `sum_over_time`                | `sum_over_time(up[5m])`                                                          | Supported                |
| `tan`                          | `tan(up)`                                                                        | Supported                |
| `tanh`                         | `tanh(up)`                                                                       | Supported                |
| `time`                         | `time()`                                                                         | Supported                |
| `timestamp`                    | `timestamp(up)`                                                                  | Supported                |
| `ts_of_first_over_time`        | `ts_of_first_over_time(up[5m])`                                                  | Supported (experimental) |
| `ts_of_last_over_time`         | `ts_of_last_over_time(up[5m])`                                                   | Supported (experimental) |
| `ts_of_max_over_time`          | `ts_of_max_over_time(up[5m])`                                                    | Supported (experimental) |
| `ts_of_min_over_time`          | `ts_of_min_over_time(up[5m])`                                                    | Supported (experimental) |
| `vector`                       | `vector(0.5)`                                                                    | Supported                |
| `year`                         | `year(up)`                                                                       | Supported                |

#### Binary operators

| Symbol       | Probe                              | Status    |
| ------------ | ---------------------------------- | --------- |
| `add`        | `up + up`                          | Supported |
| `and`        | `up and up`                        | Supported |
| `atan2`      | `up atan2 up`                      | Supported |
| `div`        | `up / up`                          | Supported |
| `eql`        | `up == up`                         | Supported |
| `gte`        | `up >= up`                         | Supported |
| `gtr`        | `up > up`                          | Supported |
| `lss`        | `up < up`                          | Supported |
| `lte`        | `up <= up`                         | Supported |
| `mod`        | `up % up`                          | Supported |
| `mul`        | `up * up`                          | Supported |
| `neq`        | `up != up`                         | Supported |
| `or`         | `up or up`                         | Supported |
| `pow`        | `up ^ up`                          | Supported |
| `sub`        | `up - up`                          | Supported |
| `trim_lower` | `showcase_latency_exp_hist >/ 0.5` | Supported |
| `trim_upper` | `showcase_latency_exp_hist </ 0.5` | Supported |
| `unless`     | `up unless up`                     | Supported |

#### Modifiers

| Symbol     | Probe          | Status    |
| ---------- | -------------- | --------- |
| `at`       | `up @ 0`       | Supported |
| `at_end`   | `up @ end()`   | Supported |
| `at_start` | `up @ start()` | Supported |
| `offset`   | `up offset 5m` | Supported |

### LogQL (62 symbols)

#### Vector aggregations

| Symbol        | Probe                                                           | Status    |
| ------------- | --------------------------------------------------------------- | --------- |
| `approx_topk` | `approx_topk(3, count_over_time({service_name="gateway"}[5m]))` | Supported |
| `avg`         | `avg(count_over_time({service_name="gateway"}[5m]))`            | Supported |
| `bottomk`     | `bottomk(3, count_over_time({service_name="gateway"}[5m]))`     | Supported |
| `count`       | `count(count_over_time({service_name="gateway"}[5m]))`          | Supported |
| `max`         | `max(count_over_time({service_name="gateway"}[5m]))`            | Supported |
| `min`         | `min(count_over_time({service_name="gateway"}[5m]))`            | Supported |
| `sort`        | `sort(count_over_time({service_name="gateway"}[5m]))`           | Supported |
| `sort_desc`   | `sort_desc(count_over_time({service_name="gateway"}[5m]))`      | Supported |
| `stddev`      | `stddev(count_over_time({service_name="gateway"}[5m]))`         | Supported |
| `stdvar`      | `stdvar(count_over_time({service_name="gateway"}[5m]))`         | Supported |
| `sum`         | `sum(count_over_time({service_name="gateway"}[5m]))`            | Supported |
| `topk`        | `topk(3, count_over_time({service_name="gateway"}[5m]))`        | Supported |

#### Range aggregations

| Symbol               | Probe                                                                               | Status    |
| -------------------- | ----------------------------------------------------------------------------------- | --------- |
| `absent_over_time`   | `absent_over_time({service_name="gateway"}[5m])`                                    | Supported |
| `avg_over_time`      | `avg_over_time({service_name="gateway"} \| logfmt \| unwrap status [5m])`           | Supported |
| `bytes_over_time`    | `bytes_over_time({service_name="gateway"}[5m])`                                     | Supported |
| `bytes_rate`         | `bytes_rate({service_name="gateway"}[5m])`                                          | Supported |
| `count_over_time`    | `count_over_time({service_name="gateway"}[5m])`                                     | Supported |
| `first_over_time`    | `first_over_time({service_name="gateway"} \| logfmt \| unwrap status [5m])`         | Supported |
| `last_over_time`     | `last_over_time({service_name="gateway"} \| logfmt \| unwrap status [5m])`          | Supported |
| `max_over_time`      | `max_over_time({service_name="gateway"} \| logfmt \| unwrap status [5m])`           | Supported |
| `min_over_time`      | `min_over_time({service_name="gateway"} \| logfmt \| unwrap status [5m])`           | Supported |
| `quantile_over_time` | `quantile_over_time(0.9, {service_name="gateway"} \| logfmt \| unwrap status [5m])` | Supported |
| `rate`               | `rate({service_name="gateway"}[5m])`                                                | Supported |
| `rate_counter`       | `rate_counter({service_name="gateway"} \| logfmt \| unwrap status [5m])`            | Supported |
| `stddev_over_time`   | `stddev_over_time({service_name="gateway"} \| logfmt \| unwrap status [5m])`        | Supported |
| `stdvar_over_time`   | `stdvar_over_time({service_name="gateway"} \| logfmt \| unwrap status [5m])`        | Supported |
| `sum_over_time`      | `sum_over_time({service_name="gateway"} \| logfmt \| unwrap status [5m])`           | Supported |

#### Parser stages

| Symbol    | Probe                                                 | Status    |
| --------- | ----------------------------------------------------- | --------- |
| `json`    | `{service_name="shop"} \| json`                       | Supported |
| `logfmt`  | `{service_name="gateway"} \| logfmt`                  | Supported |
| `pattern` | `{service_name="proxy"} \| pattern "<method> <path>"` | Supported |
| `regexp`  | `{service_name="gateway"} \| regexp "(?P<lvl>\\w+)"`  | Supported |
| `unpack`  | `{service_name="packer"} \| unpack`                   | Supported |

#### Label / format stages

| Symbol          | Probe                                                                                               | Status    |
| --------------- | --------------------------------------------------------------------------------------------------- | --------- |
| `decolorize`    | `{service_name="painter"} \| decolorize`                                                            | Supported |
| `drop`          | `{service_name="gateway"} \| logfmt \| drop level`                                                  | Supported |
| `keep`          | `{service_name="gateway"} \| logfmt \| keep level`                                                  | Supported |
| `label_format`  | `{service_name="gateway"} \| logfmt \| label_format lvl="{{.level}}"`                               | Supported |
| `label_replace` | `label_replace(count_over_time({service_name="gateway"}[5m]), "dst", "$1", "service_name", "(.*)")` | Supported |
| `line_format`   | `{service_name="gateway"} \| line_format "{{.status}}"`                                             | Supported |

#### Label filters

| Symbol  | Probe                                                                      | Status    |
| ------- | -------------------------------------------------------------------------- | --------- |
| `ip`    | `{service_name="gateway"} \| logfmt \| remote_addr = ip("192.168.0.0/16")` | Supported |
| `match` | `{service_name="gateway"} \| logfmt \| level = "error"`                    | Supported |

#### Line filters

| Symbol | Probe                                  | Status    |
| ------ | -------------------------------------- | --------- |
| `eq`   | `{service_name="gateway"} \|= "error"` | Supported |
| `neq`  | `{service_name="gateway"} != "error"`  | Supported |
| `nre`  | `{service_name="gateway"} !~ "err.*"`  | Supported |
| `re`   | `{service_name="gateway"} \|~ "err.*"` | Supported |

#### Conversion functions

| Symbol             | Probe                                                                                     | Status    |
| ------------------ | ----------------------------------------------------------------------------------------- | --------- |
| `bytes`            | `sum_over_time({service_name="gateway"} \| logfmt \| unwrap bytes(size) [5m])`            | Supported |
| `duration`         | `sum_over_time({service_name="gateway"} \| logfmt \| unwrap duration(took) [5m])`         | Supported |
| `duration_seconds` | `sum_over_time({service_name="gateway"} \| logfmt \| unwrap duration_seconds(took) [5m])` | Supported |

#### Binary operators

| Symbol   | Probe                                                                                                | Status    |
| -------- | ---------------------------------------------------------------------------------------------------- | --------- |
| `!=`     | `count_over_time({service_name="gateway"}[5m]) != count_over_time({service_name="gateway"}[5m])`     | Supported |
| `%`      | `count_over_time({service_name="gateway"}[5m]) % count_over_time({service_name="gateway"}[5m])`      | Supported |
| `*`      | `count_over_time({service_name="gateway"}[5m]) * count_over_time({service_name="gateway"}[5m])`      | Supported |
| `+`      | `count_over_time({service_name="gateway"}[5m]) + count_over_time({service_name="gateway"}[5m])`      | Supported |
| `-`      | `count_over_time({service_name="gateway"}[5m]) - count_over_time({service_name="gateway"}[5m])`      | Supported |
| `/`      | `count_over_time({service_name="gateway"}[5m]) / count_over_time({service_name="gateway"}[5m])`      | Supported |
| `<`      | `count_over_time({service_name="gateway"}[5m]) < count_over_time({service_name="gateway"}[5m])`      | Supported |
| `<=`     | `count_over_time({service_name="gateway"}[5m]) <= count_over_time({service_name="gateway"}[5m])`     | Supported |
| `==`     | `count_over_time({service_name="gateway"}[5m]) == count_over_time({service_name="gateway"}[5m])`     | Supported |
| `>`      | `count_over_time({service_name="gateway"}[5m]) > count_over_time({service_name="gateway"}[5m])`      | Supported |
| `>=`     | `count_over_time({service_name="gateway"}[5m]) >= count_over_time({service_name="gateway"}[5m])`     | Supported |
| `^`      | `count_over_time({service_name="gateway"}[5m]) ^ count_over_time({service_name="gateway"}[5m])`      | Supported |
| `and`    | `count_over_time({service_name="gateway"}[5m]) and count_over_time({service_name="gateway"}[5m])`    | Supported |
| `or`     | `count_over_time({service_name="gateway"}[5m]) or count_over_time({service_name="gateway"}[5m])`     | Supported |
| `unless` | `count_over_time({service_name="gateway"}[5m]) unless count_over_time({service_name="gateway"}[5m])` | Supported |

### TraceQL (45 symbols)

#### Aggregates

| Symbol  | Probe                                                          | Status    |
| ------- | -------------------------------------------------------------- | --------- |
| `avg`   | `{ resource.service.name = "gateway" } \| avg(duration) > 1ms` | Supported |
| `count` | `{ resource.service.name = "gateway" } \| count() > 0`         | Supported |
| `max`   | `{ resource.service.name = "gateway" } \| max(duration) > 1ms` | Supported |
| `min`   | `{ resource.service.name = "gateway" } \| min(duration) > 1ms` | Supported |
| `sum`   | `{ resource.service.name = "gateway" } \| sum(duration) > 1ms` | Supported |

#### Intrinsics

| Symbol                    | Probe                                                   | Status    |
| ------------------------- | ------------------------------------------------------- | --------- |
| `duration`                | `{ duration > 1ms }`                                    | Supported |
| `event:name`              | `{ event:name = "exception" }`                          | Supported |
| `event:timeSinceStart`    | `{ event:timeSinceStart > 1ms }`                        | Supported |
| `instrumentation:name`    | `{ instrumentation:name = "showcase-instrumentation" }` | Supported |
| `instrumentation:version` | `{ instrumentation:version = "1.2.3" }`                 | Supported |
| `kind`                    | `{ kind = server }`                                     | Supported |
| `link:spanID`             | `{ link:spanID != "" }`                                 | Supported |
| `link:traceID`            | `{ link:traceID != "" }`                                | Supported |
| `name`                    | `{ name = "charge" }`                                   | Supported |
| `nestedSetLeft`           | `{ nestedSetLeft > 0 }`                                 | Supported |
| `nestedSetParent`         | `{ nestedSetParent > 0 }`                               | Supported |
| `nestedSetRight`          | `{ nestedSetRight > 0 }`                                | Supported |
| `rootName`                | `{ rootName = "request" }`                              | Supported |
| `rootServiceName`         | `{ rootServiceName = "gateway" }`                       | Supported |
| `span:childCount`         | `{ span:childCount > 0 }`                               | Supported |
| `span:duration`           | `{ span:duration > 1ms }`                               | Supported |
| `span:id`                 | `{ span:id != "" }`                                     | Supported |
| `span:kind`               | `{ span:kind = server }`                                | Supported |
| `span:name`               | `{ span:name = "charge" }`                              | Supported |
| `span:parentID`           | `{ span:parentID != "" }`                               | Supported |
| `span:status`             | `{ span:status = error }`                               | Supported |
| `span:statusMessage`      | `{ span:statusMessage = "card declined" }`              | Supported |
| `status`                  | `{ status = error }`                                    | Supported |
| `statusMessage`           | `{ statusMessage = "card declined" }`                   | Supported |
| `trace:duration`          | `{ trace:duration > 1ms }`                              | Supported |
| `trace:id`                | `{ trace:id != "" }`                                    | Supported |
| `trace:rootName`          | `{ trace:rootName = "request" }`                        | Supported |
| `trace:rootService`       | `{ trace:rootService = "gateway" }`                     | Supported |
| `traceDuration`           | `{ traceDuration > 1ms }`                               | Supported |

#### Metrics operators

| Symbol                | Probe                                                                        | Status    |
| --------------------- | ---------------------------------------------------------------------------- | --------- |
| `avg_over_time`       | `{ resource.service.name = "gateway" } \| avg_over_time(duration)`           | Supported |
| `bottomk`             | `{ resource.service.name = "gateway" } \| rate() by (name) \| bottomk(3)`    | Supported |
| `compare`             | `{ resource.service.name = "gateway" } \| compare({ status = error })`       | Supported |
| `count_over_time`     | `{ resource.service.name = "gateway" } \| count_over_time()`                 | Supported |
| `histogram_over_time` | `{ resource.service.name = "gateway" } \| histogram_over_time(duration)`     | Supported |
| `max_over_time`       | `{ resource.service.name = "gateway" } \| max_over_time(duration)`           | Supported |
| `min_over_time`       | `{ resource.service.name = "gateway" } \| min_over_time(duration)`           | Supported |
| `quantile_over_time`  | `{ resource.service.name = "gateway" } \| quantile_over_time(duration, 0.9)` | Supported |
| `rate`                | `{ resource.service.name = "gateway" } \| rate()`                            | Supported |
| `sum_over_time`       | `{ resource.service.name = "gateway" } \| sum_over_time(duration)`           | Supported |
| `topk`                | `{ resource.service.name = "gateway" } \| rate() by (name) \| topk(3)`       | Supported |

<!-- END AUTOGEN: coverage-tables -->

A LogQL `line_format` or `label_format` template that ClickHouse cannot
reproduce exactly answers 400 `invalid line template`: `range`, `define` /
`template`, `fromJson`, `now`, `addf` / `subf` / `mulf` / `divf`, a `printf`
float verb with a precision, a regular expression that can match the empty
string, and a regular expression or time layout read from the line.

## See also

- [`test-strategy.md`](test-strategy.md#layer-6d--function-surface-parity-ledger)
  — Layer 6d, the conformance ledger this page translates, and the CI ratchet
  that keeps it honest.
- [`compatibility.md`](compatibility.md) — the differential harnesses that
  prove an *accepted* query returns the right rows, not just that it parses.
- [`engine.md`](engine.md) — how a parsed query becomes ClickHouse SQL.
