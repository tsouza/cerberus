# Changelog

All notable changes to cerberus will be documented in this file. The format roughly follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), with one entry per tagged release.

## [Unreleased]

### Upgrade notes

- **Metric names outside the Prometheus name grammar are returned as stored (#4710).**
  - A stored metric name holding a character outside `[a-zA-Z0-9_:.]` (other than a `/` separator) is now returned exactly as stored, where v1.25.0 replaced each such byte with `_`. For example, `spéll_utf8` was `sp__ll_utf8` and is now `spéll_utf8`; `spell-dash` was `spell_dash` and is now `spell-dash`; the companions of a classic histogram `spell-lat` were `spell_lat_bucket`, `spell_lat_count` and `spell_lat_sum` and are now `spell-lat_bucket`, `spell-lat_count` and `spell-lat_sum`. A name holding invalid UTF-8 is returned with U+FFFD for each invalid byte: `spell\xFF_invalid` was `spell__invalid` and is now `spell�_invalid`.
  - This is the spelling Prometheus 3 gives a UTF-8 metric name. Every endpoint uses it: `/api/v1/label/__name__/values`, `/api/v1/series`, `/api/v1/metadata`, and the `__name__` label of `query` and `query_range` results.
  - Queries, Grafana panels, alerts and recording rules that select such a metric by its old underscore spelling return no data after the upgrade, with no error. An alert on such a metric stops firing. In v1.25.0 the old spelling worked in a regular expression, such as `{__name__=~"spell_dash"}` or `{__name__=~"spell_.*"}`, and in every result, label value and `/api/v1/series` answer that a dashboard variable copies. Rewrite them with the stored name, quoted: `{"spéll_utf8"}` or `{__name__="spell-dash"}`.
  - Plain names (`http_requests_total`) and OTel dotted names (`http.server.duration`, returned as `http_server_duration`) keep their spelling.
  - A few names made only of letters, digits and separators change too, because no underscore spelling selects them back: a name starting with a digit or a `.` (`1st_metric` was `_1st_metric`); a name with a `/` whose separators do not run dots, then slashes, then underscores (`a/b.c` was `a_b_c`); and a name mixing `.` and `_` over more than six separators (`a_b.c_d.e_f.g_h` was `a_b_c_d_e_f_g_h`).
  - To list the affected names before upgrading, run this against the metric tables (default table names shown). A classic histogram is listed by its `_bucket` companion; its `_count` and `_sum` companions change with it:

    ```sql
    SELECT MetricName
    FROM
    (
        SELECT MetricName FROM otel_metrics_gauge GROUP BY MetricName
        UNION DISTINCT
        SELECT MetricName FROM otel_metrics_sum GROUP BY MetricName
        UNION DISTINCT
        SELECT concat(MetricName, '_bucket') AS MetricName FROM otel_metrics_histogram GROUP BY MetricName
        UNION DISTINCT
        SELECT MetricName FROM otel_metrics_exponential_histogram GROUP BY MetricName
    )
    WHERE NOT match(MetricName, '^[a-zA-Z_:][a-zA-Z0-9_:./]*$')
       OR (position(MetricName, '/') > 0 AND match(MetricName, '/.*\\.|_.*[./]'))
       OR (countMatches(MetricName, '[._/]') > 6 AND length(arrayDistinct(extractAll(MetricName, '[._/]'))) > 1)
    ORDER BY MetricName
    ```

  - After upgrading, the affected names are exactly the names `/api/v1/label/__name__/values` returns that do not match `^[a-zA-Z_:][a-zA-Z0-9_:]*$`.
- **A `__name__` equality selects only the series returned under its value (#4733).**
  - An equality on a spelling no series is returned under now selects nothing, as a regex on the same spelling already did. `{__name__="foo-bar_baz"}` no longer selects a metric stored as `foo-bar.baz`, which is returned as `foo-bar.baz`. `{__name__="q_w_e_r_t_y_u_count"}`, `_bucket` and `_sum` no longer select the companions of a classic histogram stored as `q.w.e.r.t.y.u`, which are returned as `q.w.e.r.t.y.u_count`, `_bucket` and `_sum`.
  - Select such a series by the name the endpoints return for it: `{__name__="foo-bar.baz"}`, `{__name__="q.w.e.r.t.y.u_count"}`.
- **cerberus refuses to start against a ClickHouse server older than 26.3 (#4451).** v1.25.0 started and logged a warning. Upgrade every ClickHouse server to 26.3 or later first. `CERBERUS_REQUIREMENTS_CHECK=false` turns the refusal, and the other startup checks, into a warning; such servers are not tested. An older server that cerberus first reaches after startup keeps it unready. The log names the server and its version; `/readyz` does too, unless it first has to report a missing database.
- **`CERBERUS_CH_TLS_ENABLED=true` now encrypts the native protocol (#4904).** v1.25.0 ignored the setting on the native protocol: against ClickHouse's plaintext port (9000) it connected unencrypted, password included, and against the TLS port (9440) it failed.
  - If you enabled TLS and cerberus v1.25.0 works, its connection is not encrypted. Point `CERBERUS_CH_ADDR` at the TLS port before you upgrade, or cerberus exits at startup with `tls: first record does not look like a TLS handshake`.
  - Consider changing the ClickHouse password, which v1.25.0 sent in clear text.
- **`CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL` needs a ClickHouse build with a fix (#4550, #4551).** On older builds this column TTL wipes or shifts the other `Events.*` and `Links.*` columns of the spans it expires. The fix is in 26.3.72.6, 26.8.48.11, 26.9.40.9, 26.10.12.13, 26.11.2.4, every later build of those lines, and every 26.12 build.
  - Where any server cerberus reaches lacks the fix, the schema apply (`CERBERUS_AUTO_CREATE_SCHEMA=true`) removes that column TTL from the traces table, whatever the setting says, and logs a warning. Values already lost are not recovered.
  - With a value other than `0` it also refuses to finish the schema apply: `/readyz` reports the schema as pending and cerberus retries. Upgrade ClickHouse, or set the TTL to `0`.
- **HTTP redirects from ClickHouse are no longer followed (`CERBERUS_CH_PROTOCOL=http` only).** clickhouse-go 2.53 refuses a `301`, `302`, `303`, `307` or `308` response with a `Location` header, so a proxy or load balancer that redirects cerberus fails every query with `HTTP redirects are not allowed`. Point `CERBERUS_CH_ADDR` and `CERBERUS_CH_HTTP_URL_PATH` at the final endpoint. The default native protocol is unaffected.
- **A regex `__name__` selector returns an exponential histogram as its native histogram (#4748).**
  - A regex `__name__` selector, or one with no `__name__` matcher, used to return an exponential histogram as two float series, `<name>_count` and `<name>_sum`. It now returns the native histogram under its own name, as Prometheus does: `{__name__=~"fq_depth.*"}` returns `fq_depth_exp_hist` with its histogram value, `rate({__name__=~"fq_depth.*"}[5m])` its histogram rate, and `histogram_count(rate({__name__=~"fq_depth.*"}[5m]))` its count rate. A float series and a native histogram that share a name under different label sets are two series, and a regex accepting the name returns both; one name and label set held by both answers as two series too (#4773).
  - `histogram_count()` and the other native-histogram functions over a regex selector accepting two native histograms whose label sets differ only by name answer 422 `vector cannot contain metrics with the same labelset`, as Prometheus does. They answered with one of the two.
  - A query whose selector reads native histograms this way first runs a probe statement of at most one row of `otel_metrics_exponential_histogram`. When the table holds no row the selector accepts over the instants the query reads, the query runs over the selector's float series alone, reading no exponential histogram row.
  - `/api/v1/series`, `/api/v1/labels` and `/api/v1/label/<name>/values` with a regex `match[]` return the native histogram under its own name too, where they returned `<name>_count` and `<name>_sum`.
  - Under a function that skips histogram samples, and under every consumer other than a bare selector, `rate`, `increase`, `delta`, `irate`, `idelta`, `sum`, `avg`, `count`, `group` and the native-histogram functions, a regex selector reads its float series alone (#4764). Queries that relied on the `<name>_count` and `<name>_sum` float series of a regex selector, `sum({__name__=~"..."})` among them, change their answer. Select the companions by their pinned name, `fq_depth_exp_hist_count`, which still returns them.
- **The exponential histogram table carries the metadata projections (#4745).** Auto-create adds `proj_series` and `proj_metric_metadata` to `otel_metrics_exponential_histogram` at the next boot. Back-fill existing parts with the `MATERIALIZE PROJECTION` runbook in `docs/operations.md`; until then ClickHouse does not merge the parts written before the boot with those written after it.
  - **Upgrade note.** A lightweight `DELETE FROM otel_metrics_exponential_histogram` then fails with code 344 (`SUPPORT_IS_DISABLED`), as it already does on the gauge, sum and classic histogram tables. Delete rows from these tables with `ALTER TABLE ... DELETE` (`docs/operations.md`, "Deleting rows from the catalog tables").
- **A query over metric tables that do not exist answers as no series (#4747).** A selector whose every table is absent, or configured as none, answers an empty vector, where it answered 502 or 500: `x or y` answers `y`, `absent(x)` answers 1.
- **`/api/v1/metadata?metric=<name>` answers the family keyed `<name>` (#4749).** It answers exactly the entry the unfiltered answer holds under `<name>`, so an OTel-dotted metric is found by its returned name (`http_server_duration`), and its stored spelling (`http.server.duration`) finds nothing.
- **Auto-create adds the stored-`le` skip index and back-fills it in the background (#4393).**
  - Every boot runs `ADD INDEX IF NOT EXISTS idx_attr_le` on the gauge, sum and classic histogram tables. When that adds the index, it also queues `MATERIALIZE INDEX idx_attr_le` without waiting for it. Boot and readiness do not wait.
  - The back-fill reads the `MetricName`, `Attributes` and `ResourceAttributes` columns of every existing part and writes a small index beside them: background IO proportional to those columns, once per table. Track it in `system.mutations`; `/info` lists the tables still waiting as `clickhouse.leIndexBackfillsPending`.
  - An index added by hand without `MATERIALIZE INDEX` is used at once and makes the queries below read the older parts' granules of the queried names; run the `MATERIALIZE INDEX` to back-fill them. See `docs/operations.md`, "The stored-`le` index".
- **The schema apply reconciles a mixed `MetricName` type on replicated and clustered layouts (#4559).** In a `Replicated` database, under `CERBERUS_SCHEMA_CLUSTER`, on `ReplicatedMergeTree` tables and under the experimental data sharding, the apply now retypes a gauge, sum or histogram table whose `MetricName` type differs from the other two (`String` to `LowCardinality(String)` or back, with no projection or skip index reading the column), where v1.25.0 logged a warning and left the repair to the runbook. PromQL queries over those tables that failed with ClickHouse code 182 now answer. On a `ReplicatedMergeTree` table the retype runs last and the table's catalog projections, temporality skip index and column statistics are added in the background once the retype's mutation finishes on every host; until then `/info` lists the table under `clickhouse.metricNameRetypesPending` and the new `cerberus_schema_metric_name_retypes_pending` gauge counts it. Readiness does not wait for either. With `CERBERUS_SCHEMA_CLUSTER` set, the check reads every host through `clusterAllReplicas`, which needs `GRANT REMOTE ON *.* TO <cerberus user>`; without it the check logs a warning and leaves the tables as they are.
- **A TraceQL query longer than 128 KiB is refused with 400 (#4672).** `CERBERUS_TEMPO_MAX_QUERY_EXPRESSION_SIZE_BYTES` (default `131072`, more than 0) sets the limit, as Tempo's `max_query_expression_size_bytes` does. Over gRPC the status is `InvalidArgument`.
- **A ClickHouse quota refusal answers 429 with `Retry-After`, where v1.25.0 answered 502 (#4835).** This holds for all three APIs. An alert on 502 no longer counts these; over gRPC the status is `ResourceExhausted`.
- **cerberus can require client certificates (#4904; by @mat-twg). Off by default.** `CERBERUS_HTTP_TLS_ENABLED=true` with `CERBERUS_HTTP_TLS_CERT_FILE`, `CERBERUS_HTTP_TLS_KEY_FILE` and `CERBERUS_HTTP_TLS_CLIENT_CA_FILE` serves TLS 1.3 and refuses a client without a trusted certificate. `GET` and `HEAD` on `/healthz` and `/readyz` stay open to probes.

### Changed answers

- **LogQL `| line_format`, `| label_format`, `| pattern` and `| decolorize` reach metric queries, and every pipeline stage runs in ClickHouse (#4943).** A metric query used to ignore these four stages; it now answers as Loki does: `sum by (lvl) (count_over_time({…} | label_format lvl="{{.severity}}" [5m]))` groups by `lvl`, `count_over_time({…} | pattern "<ip> <_>" | ip="10.0.0.1" [5m])` filters on the capture, and `bytes_over_time` counts the line the stages leave. Log queries change where v1.25.0 differed from Loki: a missing template field renders empty rather than `<no value>`, a line filter or parser after `| line_format` reads the formatted line, (nothing)`label_format a=a` deletes `a`, a template that fails on a row sets `__error__="TemplateFormatErr"` and keeps the line, and a later parser no longer overwrites a label `| pattern` would keep. `/tail` applies every stage, line filters included. A template construct ClickHouse cannot reproduce exactly (`range`, `define`/`template`, `fromJson`, `now`, `addf`/`subf`/`mulf`/`divf`, printf float verbs with a precision, a regex that can match the empty string, a per-row regex or layout, and the others listed in #4968) is refused with a 400 `invalid line template: … not supported`, where v1.25.0 answered. Loki answers these templates, so a dashboard that uses one has to be rewritten.
- **A LogQL label filter reads the label as the earlier stages left it (#4446).** `{job="api"} | drop detected_level | detected_level="error"` answers nothing and `{job="api"} | label_format detected_level="debug" | detected_level="debug"` answers every line, as in Loki, where v1.25.0 compared the level the record was stored with. The same holds after `| drop detected_level="error"`, after a `| keep` that leaves the label out, for `=`, `!=`, `=~` and `!~`, in a log query and in a range aggregation. Behind a parser a filter, an `| unwrap` and a grouping find such an attribute under every spelling (#5137): `{job="api"} | logfmt | k8s_pod="a"` answers the lines of a stream with `k8s.pod="a"`, whether or not the line has a `k8s_pod` of its own, where v1.25.0 compared the line's value or none. A filter on a stored attribute whose name has dots (`{job="api"} | drop env | k8s_pod_name="p1"` over a stored `k8s.pod.name`) still finds its lines after a `| drop`, `| keep` or `| label_format`, as in v1.25.0, and a `| drop k8s_pod_name="p1"` with a matcher keeps the attribute on the lines the matcher does not match. A label is read as Loki has it: the stream's value ahead of the structured metadata's where both hold the name, no label where the value is empty, and the stream's `detected_level` ahead of the derived one after a `| drop` or `| keep` that compares it. `sum by (...)` over a range aggregation reads the label the same way once a stage changed the labels, so `sum by (k8s_pod_name) (count_over_time({job="api"} | drop k8s_pod_name [5m]))` over a stored `k8s.pod.name` answers one series without the label, where v1.25.0 kept it. `sum by (detected_level)` after `| label_format detected_level="x"` groups by the written value.
- **The series of a LogQL metric query are the labels its pipeline leaves, as in Loki (#4973, #5134, #5133).**
  - `count_over_time({job="api"} | logfmt [5m])` answers one series for each set of labels, extracted ones included. v1.25.0 answered one for each stream.
  - So `count`, `max`, `min`, `avg`, `topk` and `sum without (...)` over it answer other values than v1.25.0. `sum` and `sum by (...)` of a count do not change for this reason.
  - Such a query can answer many series. Select labels with `| keep`, or aggregate with `sum by (...)`.
  - Two streams that differ only in a label a stage dropped are one series.
  - A label that a record holds in more than one place is grouped by the stream's value, or else the structured metadata's, or else a parser's. v1.25.0 took the metadata's first.
  - After a stage that names `level` or `detected_level` the two are different labels. Elsewhere `by (level)` groups by the detected level, as before.
  - A label that a `| drop` or a rename deleted stays out of the groups of a `sum by` over a counting range function when a later stage writes it again.
  - `max_over_time({job="api"} | logfmt | unwrap n [5m]) by (msg)` groups by a parsed label (part of #5127), and an `unwrap` takes the label it reads out of the series (#5145).
  - `on (...)`, `ignoring (...)`, `group_left (...)` and `label_replace` read a label stored under a dotted key: `max by (k8s_pod_name) (A) / on (k8s_pod_name) group_right () A` answered nothing in v1.25.0.
  - An instant query answers every series that a `label_replace` gives the same labels as another. v1.25.0 could lose all but one.
  - `label_replace` and `label_join` can write and read the metric name (#5228): `label_replace(c, "__name__", "new_$1", "__name__", "(.*)")` returns `new_c`, where v1.25.0 returned `c`, and `__name__` as the source of another label no longer reads empty. An aggregation `by (__name__)` or a subquery over a name that is built from the old one is still wrong, as in v1.25.0, and some results and matches keep a written name that Prometheus drops (#5231).
  - The series of a response come in the order ClickHouse answers them, where v1.25.0's order was random.
  - Cerberus makes no series of the structured metadata a record holds, except the level and a label the query groups by (#5144). The other differences left are under Known issues (#5023, #5176).
- **A LogQL label that the selector matched through a top-level column is a label of the stream (#5024, #5014).** `{TraceId="abc"} | TraceId="abc"` finds the lines whose trace is in the `TraceId` column alone, `count_over_time({TraceId="abc"}[5m])` answers a series with `TraceId="abc"`, and `count_over_time({TraceId=~".+"}[5m])` one for each trace, as Loki does, where v1.25.0 answered neither. The same holds for `service_name`, `SeverityText`, `SeverityNumber`, `SpanId`, `TraceFlags`, `ScopeName` and `ScopeVersion`, in filters, templates, `| drop`, `| keep`, renames, `by` and `without`. A parser names a key of such a name `<name>_extracted`. The streams a log query answers carry the label too: `{TraceId="abc"}` answers `{TraceId="abc", job="api"}` where v1.25.0 answered `{job="api"}`, and what `| drop`, `| keep` or `| label_format` left of it where one follows. A matcher that accepts the empty value (`!="abc"`, `=~".*"`) adds no label.
- **A LogQL label filter leaves an empty or `.*` alternative of its regular expression out, as Loki does (#5128).** `{job="api"} | zone=~"eu|"` answers the lines whose `zone` is `eu`, where v1.25.0 also answered the lines without a `zone`, and `| zone!~"eu|"` answers those lines, where v1.25.0 dropped them. To keep the lines without the label, write `| zone=~"eu" or zone=""`. The same holds for `.*|eu` and `(eu|us|)`. Where the `.*` stands beside an expression such as `eu.*`, or beside alternatives with a common start (`eu|eu-1|.*`), `=~` keeps every value and leaves out only the lines without the label, and `!~` drops every line that has the label. Loki keeps only the values with `eu` in them, and drops only those (#5171, see Known issues). An expression with an alternative that is neither a literal nor a wildcard (`[0-9]+|`), a stream selector, `| drop` and `| keep` read the expression as written.
- **A LogQL aggregation of something else than a range aggregation answers a value for each step and group (#5126, #5059).** With `R` as `count_over_time({job="api"}[5m])`, a range query of `sum(R / R)`, `sum(R and R > 1)`, `max(topk(3, R))` or `sum(sum by (env) (R) / count by (env) (R))` answered one point with the values of all its steps in it, a wrong value without an error; it now answers one value per step, as Loki does. With a `by` or `without`, an aggregation of a range aggregation times a number (`sum by (job) (rate({job="api"}[5m]) * 60)`), of two joined ones, of another aggregation (`sum by (job) (max by (job, pod) (R))`), of a `topk`, a `sort`, a `label_replace` or, in a range query, a `vector(1)` answered an error, as a range query and mostly as an instant one, and so did a range query of `sum(rate({job="api"}[5m]) * 60)`. They answer now.
- **LogQL `| regexp` and a typed `| json` write no label from a line they do not match (#4972).** `{job="api"} | regexp "msg=(?P<lvl>\\w+)" | label_format detected_level=lvl` keeps the stored level on a line without `msg=`, as in Loki, and `{job="api"} | regexp "(?P<ip>[0-9.]+)"` answers a line without an address in the stream without `ip`, where v1.25.0 answered it under `ip=""`. The same holds for `| json lvl="msg"` on a line that is not JSON. A second `| regexp` that captures a name an earlier stage extracted leaves its value: `{job="api"} | regexp "(?P<k>[0-9])" | regexp "(?P<k>[0-9]+)"` over `10` answers `k="1"`, where v1.25.0 answered `k="10"`. A label that `| regexp`, `| json name` or `| logfmt name` extracts under a name the stream stores with dots (`k8s_pod_name` over `k8s.pod.name`) is named `k8s_pod_name_extracted`, and the stream's label keeps its value.
- **A LogQL metric query that needs no label leaves the line of `| unpack` alone (#5111).** `sum(bytes_over_time({job="api"} | unpack [5m]))` measures the stored line and `sum(count_over_time({job="api"} | unpack |= "_entry" [5m]))` filters it, as Loki and v1.25.0 do; so do `absent_over_time` and any stages that need no label, such as `| drop n` or `| label_format a="b"`. A query that needs a label unpacks: `sum by (job) (bytes_over_time({job="api"} | unpack [5m]))` and `sum(bytes_over_time({job="api"} | unpack | n="1" [5m]))` measure the packed `_entry`, as Loki does, where v1.25.0 measured the line.
- **The level cerberus derives is structured metadata, not a stream label, when Grafana asks for categorized labels (#4909, #4910; by @mat-twg).** With `X-Loki-Response-Encoding-Flags: categorize-labels`, a log query answers one stream `{job="api"}` whose lines carry `detected_level`, as Loki does. v1.25.0 answered one stream for each level, which broke two actions of Grafana Logs Drilldown.
- **Numbers and byte sizes in a LogQL query follow Loki's grammar (#4200, #4555; from a contribution by @Beehtrix, #4548).** `1_000`, `0x10` and hexadecimal floats parse. `> 1PB` and `> 1PiB`, which v1.25.0 accepted, answer 400 as in Loki. Write `> 1000TB`, which cerberus accepts.
- **The first of a repeated key wins for a plain `| json` (#5013, #5026).** `{job="api"} | json` over `{"a":"1","a":"2"}` answers `a="1"`, as Loki does.
- **A grouped LogQL range aggregation over a JSON-typed `ResourceAttributes` answers (#4284).** On a logs table whose `ResourceAttributes` is a ClickHouse `JSON` column, a vector aggregation that groups a range aggregation by a stream label, a parsed label or `detected_level` answers the series it answers on a `Map(String, String)` column: `sum by (job) (count_over_time({job="api"}[1m]))`, `sum by (detected_level) (count_over_time({job="api"}[1m]))`, `sum by (job) (count_over_time({job="api"} | logfmt [1m]))`, `sum by (n) (count_over_time({job="api"} | regexp "api-(?P<n>\\d)" [1m]))` and `sum by (service_name) (rate({job="api"}[1m]))`. v1.25.0 answered each with HTTP 502, from ClickHouse code 47 (`Unknown expression or function identifier`) or code 43 (`JSONAllPaths requires argument with type JSON`).
- **`histogram_quantile` reads `le` labels stored on a plain-named metric (#4393).** Over an argument whose series keep a name without the `_bucket` suffix and carry no `le` matcher (`histogram_quantile(0.5, lat * 1)`), a metric stored with `le` labels answers as Prometheus does, where v1.25.0 answered the empty vector. This takes effect on a table once the stored-`le` index serves it (see the upgrade note); until then the answer stays the empty vector. A metric stored without `le` reads no row either way.
- **Each classic bucket bound takes its own newest sample (#4216).** `histogram_quantile(φ, x_bucket)` over a bare classic bucket selector reads each `le` bound's newest sample in the lookback, at the instant and at every range step, and a stale marker ends every bound, as Prometheus does. v1.25.0 read only each series' newest row, so for up to five minutes after a bucket-layout change it dropped the old layout's bounds: with `[1, 2]` replaced by `[1, 5]`, the median answered 3 where Prometheus answers 1.5.
- **Sample values use the reference's number format (#4233).** A value whose magnitude is below 1e-6 or at least 1e21 is written in exponent form (`"1e+21"`, `"1e-07"`), where v1.25.0 wrote it positionally (`"1000000000000000000000"`, `"0.0000001"`). A negative zero is written `"-0"` (`-step()` on an instant query, `-vector(0)`), where v1.25.0 wrote `"0"`. Histogram counts, sums, bucket bounds and bucket counts follow the same rule.
- **A native histogram's zero bucket spans both sides of zero (#4809).** A histogram with buckets on one side of zero only answers its zero bucket as `[-ZeroThreshold, ZeroThreshold]`, where v1.25.0 cut it at 0: `[3, "-0", "0", "2"]` for a zero threshold of 0, where v1.25.0 answered `[3, "0", "0", "2"]`.
- **A top-level subquery over `absent()` answers its own grid (#4233).** `absent(foo)[5m:1m]` answers the multiples of the step inside the subquery's left-open window, five points at an evaluation time one second past a minute, where v1.25.0 answered six points from the window's start.
- **Query answers carry the reference's `warnings` and `infos` (#4234, #4196).** A quantile parameter outside [0, 1] (`histogram_quantile`, `histogram_quantiles`, `quantile`), a `limit_ratio` ratio outside [-1, 1], and a sort function over more than one instant each add their warning. A trim operator (`</`, `>/`) that drops a pair of samples adds its incompatible-sample-types info. Both fields are absent when empty.
- **`histogram_quantile` and `histogram_fraction` over a native histogram answer Prometheus's value to the last bit (#4808).** Each bucket bound is read from the reference's own precalculated fractions, and each log2 and exp2 of the exponential interpolation is computed as Go computes it. At a positive scale, v1.25.0 answered within a few units in the last place: `histogram_quantile(0.5, …)` 2.6314050406672758 where Prometheus answers 2.631405040667275, and `histogram_fraction(2, 3, …)` 0.5689475010096186 where Prometheus answers 0.5689475010096189.
- **Native-histogram functions answer Prometheus's value at the edges of a histogram (#4956, #5110, #5136).** `histogram_quantile(1, …)` over a histogram with NaN observations answers NaN where the rank passes the buckets, where v1.25.0 answered the top bucket's bound; the fix started from a contribution by @ashishdhillon (#4962). `histogram_quantile(NaN, …)` answers NaN, where v1.25.0 answered a number. `histogram_stddev` and `histogram_stdvar` over a histogram whose Sum is infinite answer an infinity rather than NaN, and `histogram_sum` over a `rate`, `increase`, `sum_over_time` or `avg_over_time` whose samples' Sum turns infinite answers what Prometheus does, where v1.25.0 answered NaN. `histogram_fraction` answers over classic buckets (`histogram_fraction(0, 1, x_bucket)`), where v1.25.0 answered nothing (#4215). Over a selector that pins no one name it reads classic histograms beside the native ones, where v1.25.0 read the native ones alone, and answers 422 when two of them share a label set. In a schema that stores the zero threshold, a bucket that reaches into the zero bucket starts at the threshold. A quantile or a fraction of a `_bucket` selector whose `le` matchers select no bucket, such as `c_bucket{le=""}`, answers nothing, where v1.25.0's quantile answered NaN.
- **A failing `scalar()` argument of `histogram_quantile` or `histogram_fraction` always fails the query (#5138).** An argument such as `scalar(up / on() up)`, which matches two series of one label set, answers 422 as Prometheus does. v1.25.0 answered an empty result where the operand held floats alone, as in `histogram_fraction(0, scalar(up / on() up), up * 2)`.
- **The windowed fan-out's `deriv` and `predict_linear` fit the line as Prometheus does (#4820).** This applies where the native `timeSeries*ToGrid` aggregates are not used: `CERBERUS_CH_OPTIMIZATIONS=off`, the feature left out of an explicit list, or a horizon the native path does not take. The fan-out runs Prometheus's `linearRegression`, with Kahan-compensated sums over x relative to the intercept time. Near 1e9 and with sub-second samples it now answers Prometheus's value, where v1.25.0 drifted from it by up to 1.6e-8 relative.
- **`predict_linear` fits at the evaluation instant on every path, as Prometheus does (#4820).** Under `@` or `offset` the regression takes each evaluation instant as its intercept time, and a range query over an `@`-pinned window fits that window again at every step. `predict_linear(line[10m:1m] @ 1767228330.5, 60)` over a range answers 176.7619047619048 at 00:45:10 where v1.25.0 answered 176.76190476190476, one unit in the last place.
- **A range `histogram_quantile` over `sum_over_time`, `avg_over_time`, `max_over_time` or `min_over_time` of classic buckets answers (#4524).** v1.25.0 answered 422 `histogram window fold exceeds the collapsed-payload resource bound` past a few hundred series. For example, `histogram_quantile(0.9, avg_over_time(<bucket>[5m]))` over 3,000 series, one hour at a 60 s step, now answers on 26.3 and 26.8 under the 1 GiB cap. A window whose bucket layout changes at nearly every sample still answers 422 with the same message, once its per-layout groups would exceed twice the fold-cost ceiling (`CERBERUS_CH_RANGE_BUCKET_FANOUT_GROUP_MAX_COST_UNITS`).

- **`topk`, `bottomk` and `limitk` keep the label-set-earliest of tied series (#4511).** Among series of equal value, and for `limitk` among all of a group's series, the series kept are the ones whose metric name and labels sort first, on every evaluation. v1.25.0 kept whichever tied series ClickHouse read first, which could differ from one evaluation of the same query to the next, also under `histogram_quantile(φ, topk by (le) (…))`. This is the series Prometheus keeps when the ties are among a group's K best values or K is 1. Prometheus can keep a different tied series when a strictly better series follows the ties (#4876), and over an aggregation it orders tied groups by their first input series rather than by their own labels (#4877).
- **A classic histogram's near-equal buckets merge as Prometheus merges them (#4217).** `histogram_quantile` over classic buckets holds a cumulative bucket count within a relative 1e-12 of the last count it kept at that count, as Prometheus's `ensureMonotonicAndIgnoreSmallDeltas` does, on every path: the bare selector, `rate()`, aggregations, and range queries. v1.25.0 kept such a count as it was, so the rank walk could stop one bucket later. With per-bucket counts `[1e13, 1, 0]` over the bounds `[1, 2]`, `histogram_quantile(1, …)` answers 1 where v1.25.0 answered 2, and `histogram_quantile(0.9999999999999, …)` answers 0.9999999999999 where v1.25.0 answered 1. This applies to a series' bucket ladder of at most 2,000 bounds; a longer one, which only an aggregation over many differing bucket layouts produces, keeps v1.25.0's repair and can still answer differently from Prometheus (#4883).
- **A LogQL parse error carries Loki's message, line and column (#4201).** A query that does not parse answers 400 with the text Loki's parser gives for it. `{a="b"` answers `parse error at line 1, col 7: syntax error: unexpected $end, expecting } or ,`, where v1.25.0 answered `parse error : syntax error: expected '}'`; `rate({a="b"})` answers `parse error at line 1, col 13: syntax error: unexpected )`. A token the lexer reads past its first character (a range, a unit, a two-character operator) reports line 0, as Loki's does: `count_over_time({a="b"}[5x])` answers `parse error at line 0, col 24: unknown unit "x" in duration "5x"`.
- **LogQL shapes Loki refuses answer 400 (#4201).** These shapes v1.25.0 accepted now answer 400 with Loki's syntax error: two ranges in one log range (`count_over_time({a="b"}[5m] [5m])`, `count_over_time({a="b"} | json [5m] | logfmt)`); a stage other than a label filter after `| unwrap` (`sum_over_time({a="b"} | unwrap x | json [5m])`); a `variants` query nested, in parentheses or as an aggregation's operand (`sum(variants(…) of (…))`); two `offset`s in one log range; and invalid UTF-8 inside a `#` comment.
- **LogQL shapes Loki accepts answer (#4201, #4556).** These shapes v1.25.0 refused now parse as Loki parses them: a negative duration starting with a radix point or using `µs` (`{a="b"} | x > -.5ms`, `offset -.5m`); Go `//` and `/* */` comments; a log range in nested parentheses (`rate((({a="b"})[5m]))`); and any character no token starts with standing as a name (`| unwrap @`).
- **A LogQL `offset` renders as Loki renders it (#4556).** `/loki/api/v1/format_query` writes an offset as Go's `time.Duration` does, sub-millisecond and zero units included: `count_over_time({a="b"}[5m] offset 1h)` formats as `count_over_time({a="b"}[5m] offset 1h0m0s)` where v1.25.0 wrote `offset 1h`, and `offset .5ms` as `offset 500µs` where v1.25.0 wrote `offset 0s`.
- **`vector(N)` in a LogQL range query answers at every step (#4223, #4812).** On `query_range`, `vector(N)` answers one `{}` series carrying N at every step, as Loki does, alone and as an operand of `or`, `and`, `unless`, arithmetic and comparison operators. v1.25.0 answered one point at the request end: `vector(1)` from 00:10 to 00:15 at a one-minute step answered one sample, at 00:15, instead of six, `count_over_time({job="j"}[1m]) or vector(0)` lost its `{}` fallback series, and `vector(5) * on() count_over_time({job="api", env="prod"}[5m])` answered an empty matrix. A one-to-one operation whose left operand has two series matching the one right series, such as `count_over_time({job="api"}[5m]) * on() vector(5)` over two streams, answers HTTP 500 `multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)` on `query_range` and `query`, as Loki does; v1.25.0 answered an empty matrix or 502.
- **A LogQL operation refused for its vector matching answers Loki's status and text (#4422, #4810).** It answers HTTP 500 with `found duplicate series on the right hand-side;many-to-many matching not allowed: matching labels must be unique on one side` (`left` with `group_right`), or with Loki's `multiple matches for labels: …` text for the other two checks. v1.25.0 answered 502 with ClickHouse's exception text, and answered two results of one label set under `group_left` or `group_right`, which Loki refuses, as separate series.
- **A LogQL vector match with a duplicated operand is refused when the other operand is empty (#5041).** Loki checks the operand that must hold one series per match group (the right one, or the left one under `group_right`) at every step, whether or not the other operand has a series there. A query such as `count_over_time({job="api"}[5m]) * on(job) group_right() count_over_time({job="none"}[5m])`, where two `job="api"` streams share the match group and nothing matches `{job="none"}`, now answers HTTP 500 with `found duplicate series on the left hand-side;many-to-many matching not allowed: matching labels must be unique on one side`, as Loki does. v1.25.0 answered it with an empty result, and answered 502 where the duplicated operand is the right one. PromQL still answers an empty result, as Prometheus does.
- **A LogQL range metric query with `offset` answers every step at its request timestamp (#4222).** An `offset o` range aggregation evaluates step `t` over `(t - o - range, t - o]` and reports the sample at `t`, as Loki does, for log and unwrap range aggregations and for vector aggregations and binary operations over them. v1.25.0 stamped each sample at the shifted window end `t - o`: the request start clipped the shifted steps, the last `o` worth of steps went missing, and an offset leg paired with an unshifted leg on the wrong step. From 00:10 to 00:20 at a one-minute step, `sum(count_over_time({job="j"}[1m] offset 5m))` answers 6 at all 11 steps where v1.25.0 answered 6 at 00:10 to 00:15 only, and `sum(sum_over_time({job="j"} | logfmt | unwrap n [1m] offset 5m))` answers 165 at 00:10 where v1.25.0 answered 345, the value Loki reports at 00:15.

- **More PromQL queries answer as Prometheus v3.16.0 does.** v1.25.0's answer follows each.
  - Exemplars carry their value as a string and their time in milliseconds, so Grafana draws the markers (#4824, #4905; by @mat-twg). A NaN exemplar answers; v1.25.0 answered 500.
  - Duration expressions answer: `rate(x[2m+3m])`, `x[5m * 2]`. v1.25.0 answered 400. The `anchored` and `smoothed` modifiers are refused with 422 (#4667).
  - `x offset +(5m)` applies the offset (#4819). v1.25.0 ignored it and answered a wrong value.
  - `sum by (http.route) (x)`, `x{http.route="/a"}` and other unquoted dotted labels answer (#4270, #4792, #4830). v1.25.0 answered 400, and `sum by ("http.route") (x)` answered one series without the label. The label is returned as `http_route`.
  - `nosuch + on() dup`, where the other operand has several series but nothing matches, answers nothing (#4798). v1.25.0 answered 422.
  - The trim operators `</` and `>/` answer over native histograms (#4798). v1.25.0 answered 422.
  - `max_over_time`, `min_over_time` and `max(rate(x[5m]))` skip NaN samples; v1.25.0 could answer NaN (#4806).
  - `sort`, `sort_desc`, `sort_by_label` and range results come in Prometheus's order (#4806, #4845). v1.25.0 could return an instant `sort` unordered (#4534).
  - Set operations of a native histogram and a float inside `abs()`, `+ 2`, `label_replace` and similar answer (#4852). v1.25.0 answered 500.
  - `rate` of a delta histogram adds its samples in time order, so the last digit of its sum no longer varies (#5088, #5096).
  - Wrong arguments answer 422 with Prometheus's text (#4799): `label_replace(x, "d", "$1", "s", "(")` answered 502, and an empty or invalid label name in `label_replace`, `label_join` and `count_values` was accepted.
  - Parse errors read `invalid parameter "query": …`, as in Prometheus (#4835).
  - A PromQL `unless` no longer makes later queries lose series on ClickHouse 26.5 to 26.11 (#5198). After `node_load1 unless on(instance) up{job="node"}`, a plain `up` could answer nothing in v1.25.0, for every user of that server. After upgrading, run `SYSTEM DROP QUERY CONDITION CACHE` once on each of those servers.
  - `histogram_count`, `histogram_sum`, `histogram_avg`, `histogram_stddev`, `histogram_stdvar` and `histogram_fraction` inside a subquery are evaluated at the subquery's own steps (#5222). `sum_over_time(histogram_count(x_exp_hist * 2)[1m:20s])` answered nothing or a wrong sum in v1.25.0. A classic and a native histogram with the same labels are refused there with 422, as in Prometheus.
  - `limit` on an instant query keeps the same series on every run, the first ones in Prometheus's order for a selector, a function over one, a sort and an ungrouped `topk` or `bottomk` (#5197). v1.25.0 ignored `limit`.
- **TraceQL queries answer what Tempo answers.**
  - Search over a time window finds a trace whose matching spans, or whose parents of them, lie outside the window, as long as the trace overlaps it (#4310, #4685, #4728). v1.25.0 left out such traces.
  - The root name, root service and duration of a search result are those of the whole trace (#4315, #4632).
  - The spans of a search result carry the attributes that the query reads: `{ span.route = "/pay" }` returns each span with `route` (#4604, #4621, #4636). `{ .x = nil }` returns `x` as `nil`. Numbers and booleans keep their type (#4718).
  - `{ } | count() > 3`, `| avg(span.n) > 5` and `| by(...)` return the spans of each trace or group and the computed value. v1.25.0 returned traces without spans (#4604).
  - `| by(span.x)` puts spans without the attribute in a group `nil` (#4594).
  - A filter can follow another stage: `{ } | { status = error }`, `{ } | count() > 1 | { span.n > 7 }` (#4641). v1.25.0 answered 422. `(count()) > 1` parses (#4660).
  - `{ span.flag }` answers the spans where the attribute is true; v1.25.0 answered 502. `span.n / 2` of two integers is an integer division: `{ span.n / 2 = 3 }` finds `n=7` (#4592).
  - `histogram_over_time` and `quantile_over_time` over an attribute answer (#4591); so do numeric and boolean comparisons of event and link attributes (#4624). v1.25.0 answered 502.
  - `<` and `~` return each span once in searches and count it once in metrics (#4593).
  - Queries with hundreds of `&&`, `||` or `>>` answer up to the length limit; v1.25.0 answered 500 or 502 (#4696, #4723, #4754, #4761, #4774).
  - Tag names and values follow the whole `q` filter, structure included. More than 100 combinations of its conditions answer 400 (#4645, #4754).
- **TraceQL queries that Tempo refuses are refused (#4574, #4592, #4659).** v1.25.0 answered each of them.
  - 500: a division by zero in a filter (`division by zero`), a structural operator over a `by()` (`spanset operators are not supported for multiple spansets per trace. consider using coalesce()`), and `by(!span.flag)` where the attribute is missing or not a boolean.
  - 400: `compare()` with a top of 0 or an end before its start.
  - The text, line and column of other parse errors are Tempo's.
- **An ungrouped TraceQL metrics query over a past window answers (#5187).** `{ } | rate()` over a window that ended more than about five minutes ago answered 502 in v1.25.0.

### Known issues

These answers differ from Loki's, Prometheus's or Tempo's. "Changed" marks those that v1.25.0 answered rightly.

- **A second parser brings back a label that `| drop` removed or `| label_format` set (#5118). Changed.** `{job="api"} | logfmt | drop msg | logfmt` answers lines with `msg` again, where Loki and v1.25.0 have none, and `{job="api"} | label_format msg="k" | logfmt` answers the line's `msg` instead of `k`. A numeric read of such a label can fail: `max_over_time({job="api"} | label_format n="q" | logfmt n | unwrap n [5m])` answers 400. To avoid it, put the parser first and `| drop`, `| keep` or `| label_format` after the last parser.
- **A filter after `| drop` or `| keep` keeps lines that Loki drops (#5097). Changed.** Over the lines `n=1`, `n=2 msg=m1` and `n=3 msg=m2`, `{job="api"} | logfmt | drop msg | msg=""` answers all three, where Loki and v1.25.0 answer only `n=1`. To avoid it, filter before the `| drop`: `| logfmt | msg="" | drop msg`.
- **`| unpack` after a parser that already found the labels a metric query needs still replaces the line (#5168). Changed.** Over two lines `{"_entry":"hello","n":"1"}` and two with `"n":"2"`, `sum(bytes_over_time({job="api"} | json | unpack | n="1" [5m]))` answers 10, the size of `hello` twice, where Loki and v1.25.0 answer 52, the size of the two stored lines. `count_over_time` without a line filter is not affected.
- **A label with an empty value does not always make a series of its own (#5023). Changed for one shape.** Over the lines `n=1 p=` and `n=2`, `sum(max_over_time({job="api"} | logfmt | pattern "<_> p=<p>" | unwrap n [5m]))` answers 2, where Loki and v1.25.0 answer 3. Without an `unwrap`, `count(count_over_time({job="api"} | json | drop n [5m]))` over `{"n":"1","p":""}` and `{"n":"2"}` answers 1, as in v1.25.0, where Loki answers 2.
- **Two parsers that write the same label can split or rename a series (#5176).** Over `{"n":"4","zone":"a","o":"b"}` and `{"n":"4","o":"b"}`, `sum(max_over_time({job="api"} | json | json zone="o" | unwrap n [5m]))` answers 8, as in v1.25.0, where Loki answers 4. In a stream that stores `zone` as an empty value, `count_over_time({job="api"} | logfmt [5m])` names the parsed label `zone_extracted`, where Loki names it `zone`.
- **A label filter tests the whole value where Loki searches inside it, for some regular expressions (#5171).** `{job="api"} | zone=~"eu.*|.*"` also answers the lines with `zone="us"`, and `!~` drops them; Loki does the reverse. v1.25.0 treats these values the same way. Write `zone=~"eu.*"`.
- **Rare label collisions in LogQL.** Except where noted, v1.25.0 answers the same.
  - A key repeated on a line (#5112): over `msg=m1 n=1 msg=m2`, `| logfmt` answers `msg="m2"` where Loki answers `m1`, so `{job="api"} | logfmt | msg="m1"` answers nothing.
  - A parsed key named like a dotted label (#5112): in a stream with `k8s.pod.name`, a line `k8s_pod_name=x` replaces the stream's value; Loki keeps it and adds `k8s_pod_name_extracted`.
  - `sum by (__error__) (count_over_time({job="api"} | unpack [5m]))` answers 400; Loki answers (#5112).
  - `| json` marks no error on a line that is not JSON (#4971): `{job="api"} | json | __error__=""` keeps that line, where Loki drops it.
  - A name in both the stream and the structured metadata (#4918): with `env="staging"` on the stream and `env="prod"` in the metadata, `{job="api"} | env="prod"` answers the line and `| env="staging"` does not, where Loki does the reverse.

### Known costs

- **Recursive TraceQL searches and metrics (`>>`, `<<`) cost more CPU than in v1.25.0 on some shapes (#5190).** They answer with whole traces and with the spans outside the window, as Tempo does. Over 2M spans and a 15-minute window, on 26.8:
  - A search that finds fewer traces than its limit: `{ name = "op7" } >> { name = "op0" }` 3.4 → 10.3 s, a chain of three 10.8 → 17.7 s, a chain of four 13.1 → 31.9 s, and one that matches nothing 0.4 → 3.0 s. The peak is at most about 300 MB. A search that fills its limit mostly costs what it did; `{ kind = server } &>> { status = error }` takes 13.7 → 17.6 s.
  - Metrics over a recursive relation: 1.1–2.4 times the CPU over windows of 5 to 15 minutes and 0.8–1.4 times over 60 minutes, at about the same memory. Small windows are under #4980 below.
- **PromQL vector matches take up to 31% more CPU than in v1.25.0 (#5194, #5195).** They check every match group for duplicates, as Prometheus does. The cost test measures 9–20%; `x * on(instance) group_left(team) y` over 150,000 series takes 33 → 43 s on 26.8. Peak memory is level, or up to 10% higher for a `group_left` with labels.
- **A `sum by` over `rate` or `increase` with many groups peaks higher than in v1.25.0 on 26.8 (#5196).** A range `sum by (instance) (rate(x[5m]))` with 10,000 groups peaks at 240 → 282 MiB, the same over `increase` at 248 → 299 MiB, and a match of a `max by` with a `sum` of `rate` without `on` at 417 → 499 MiB. With few groups they peak lower than in v1.25.0.
- **`label_replace` with `__name__` as its source costs more than in v1.25.0, which read an empty name (#5228).** Over 20,000 series on 26.8, a range query of `label_replace(x, "orig", "$1", "__name__", "(.*)")` takes 6.9 → 8.1 s of CPU and peaks at 522 → 709 MiB.
- **A repeated PromQL `unless` no longer profits from ClickHouse's query condition cache on 26.5 to 26.11 (#5198).** The cache answered wrongly there. An `unless` takes 5–12% more CPU when repeated over data it matches, and one whose selectors match nothing 0.08 → 2.45 s over 5.6M rows.
- **`histogram_fraction` over a native histogram takes more CPU at an instant and in a subquery.** At an instant 2.0–2.5 times over 50 series (146 → 362 ms on 26.3) and 1.15–1.21 times over 3,000. In a subquery 2–3.4 times, for example 1.5 → 3.0 s over 300 series, and up to 2.7 times the memory: `sum_over_time(histogram_fraction(0, 3, x)[5m:30s])` over 200 series peaks at 36 → 96 MB over a range. A range query takes 0.6–0.7 times the CPU.
- **A LogQL regular expression over a JSON-typed attribute column takes 11–30% more CPU on 26.8 (#5221).** `{zone=~"z1|z2"}` reads 2.5 MB more over 400,000 rows, because it now matches numbers and booleans too. This does not concern the default `Map` columns.
- **`| drop detected_level="info"` in a range aggregation takes more CPU than in v1.25.0 over a small table (#5153).** `count_over_time({job="api"} | drop detected_level="info" [5m])`: 17.6 → 24.0 ms on 26.3, 12.9 → 16.4 ms on 26.8, and 1.4 → 1.75 MB of peak memory. It reads the same rows.
- **A histogram function over values that are not histograms evaluates its `scalar()` argument (#5138, #5178).** `histogram_fraction(0, scalar(…), up * 2)` over 8 series on 26.8 takes 39 → 133 ms at an instant and 46 → 172 ms over a range, and 0.7 → 2.1 and 2.7 MiB of peak memory.
- **Native-histogram range queries of a few series, and `histogram_fraction` with computed bounds over many, cost more than in v1.25.0 on some shapes (#5098).** CPU is ClickHouse's, memory is counted exactly:
  - A range `histogram_quantile` of one level over 8 to 60 series takes 46–53% more CPU on 26.8, for example 457 → 699 ms over 8 series at a 30 s step. On 26.3 and 26.6 it takes less than in v1.25.0.
  - A range `histogram_fraction` whose bounds are `scalar()` queries peaks 25–38% higher over 3,000 series of 160 buckets, for example 604 → 809 MiB on 26.3. With literal bounds it peaks at 157 MiB against 880 on 26.3 and 150 against 880 on 26.8 at a 60 s step; at a step longer than a third of the lookback it peaks 16–34% above v1.25.0, 99 → 133 MiB over 1,000 series on 26.3.
  - A range `histogram_quantile` over 3,000 series of 160 buckets answers within the default 1 GiB limit, and peaks at or below v1.25.0's memory.
- **A LogQL vector match that Loki refuses for a duplicated operand reads that operand even when the other one is empty (#5041).** This concerns `group_right` with an empty right operand, where the syntax does not rule out a duplicate on the left. Over 80,000 log rows, against v1.25.0: 259 → 517 ms of CPU on 26.8 and 199 → 384 ms on 26.3, twice the rows, and 5.1 → 14.1 MB and 5.8 → 14.7 MB read. Peak memory is v1.25.0's. When both operands are refused, cerberus answers one of the two error texts where Loki lists both.
- **PromQL windows with one to three samples per series can peak higher on ClickHouse 26.8 (#5062).** `enable_adaptive_aggregator=0`, which roughly halves the peak of windows with many samples per series (#4934, #4941), costs memory when each series holds only a few. Exact peaks without and with the setting: instant `max_over_time` over 1,000,000 series of one sample 392 → 506 MiB, instant `rate` over 500,000 series of two samples 282 → 347 MiB, and a classic `histogram_quantile` over `rate` as a range query over 125,000 series of two samples 249 → 402 MiB. ClickHouse versions before 26.8 do not have the setting.
- **A LogQL metric query that reads a label a `| label_format` or `| line_format` writes costs more ClickHouse 26.8 CPU than in v1.25.0 (#5117).** v1.25.0 left those stages out of its metric statements and answered as if they were not there. CPU and peak memory over 1,000,000 lines:
  - A label filter, a grouping or an `| unwrap` over a renamed or templated label: 1.1–2.0× the CPU on 26.8, for example 7.6 → 10.5 s for `| logfmt | label_format x=b | n!="3" | unwrap x`. On 26.3 it takes 0.5–1.06× the CPU.
  - Such a query peaks at up to 59 MB against 9–39 MB. The peak does not grow with the number of rows.
  - A `| label_format` behind a parser whose labels nothing reads is left out, and costs nothing, under a `sum` that merges its series, such as `sum by (env) (count_over_time(…))`. Where the series are kept apart (`max`, `count`, `topk`, an ungrouped query) it is computed, 0.9–1.3 s of CPU for each template over 1,000,000 lines.
  - A `| pattern` stage can read 7% more bytes, 141 → 151 MB, because the keys of `LogAttributes` are read beside the map.
  - A log query over many `| logfmt | label_format` pairs plans slower: 28 pairs and a label filter take 4.9 → 26.7 s on 26.3 and 3.2 → 10.3 s on 26.8, 6 pairs 0.8 → 0.9 s and 0.6 → 0.9 s.
  - ClickHouse refuses very long chains sooner. With a label filter after each `| label_format`, a metric query answers up to 29 pairs and a log query up to 45, where v1.25.0 answered at least 120.
- **LogQL pipeline stages run in ClickHouse rather than the gateway, which costs more ClickHouse CPU and memory (#4943).** Latency-gate medians against v1.25.0, on 26.3 and 26.8:
  - `| pattern` log queries over a few rows: 8–14 → 17–42 ms of CPU and 1.1–1.2 → 2.2–3.6 MiB of peak memory.
  - `| label_format` log queries, and metric queries with a `| label_format`, `| line_format` or `| pattern`, which v1.25.0 skipped: 1–11 ms more CPU and up to 0.7 MiB more peak memory.
  - `| line_format`, `| decolorize`, `| keep` and `| drop` log queries: 1–2 ms more CPU and up to 0.3 MiB more peak memory.
  - Over 200,000 lines, `| pattern` followed by a label filter takes 53–77% more CPU and 36–369% more peak memory.
  - Over 3M rows, where v1.25.0 answered wrongly: `| logfmt | line_format "status={{.status}}" |= "status=5"` in a `count_over_time` takes 73.9 s of CPU against 11.7 s on 26.3 and 32.2 s against 6.0 s on 26.8, and `| line_format "{{.tenant}}" |= "tenant-7"` about 3× the CPU, each peaking at 70–82 MiB against 21–30 MiB.
  - Over 3M rows, a label filter after `| keep`, `| drop` or `| label_format` peaks 40–60 MiB higher, and `duration_ms > 400` takes 1.7–2.5× the CPU, while reading fewer bytes: `| keep tenant | tenant="tenant-7"` reads 180 MB against 832 MB.
- **A LogQL label filter after a stage that changed the label costs more than v1.25.0 on some shapes (#4446).** Over 1M log rows, v1.25.0 → now, where v1.25.0 answers the same:
  - A level filter after one `| drop` or `| keep` with a matcher on the level takes 29% more CPU on 26.3 (1.10 → 1.42 s) and 5% more on 26.8 in a `count_over_time`, and after two of them 38% and 16% more; the exact peak is up to 2 MB higher on 11–13 MB. A log query with one takes 14% more CPU on 26.3 and less on 26.8.
  - `sum by (detected_level)` over a range aggregation after such a `| drop` takes 16% more CPU on 26.3 (1.74 → 2.02 s) and 7% more on 26.8.
  - `| drop detected_level="error" | logfmt | detected_level="info"` parses the lines whose level the `| drop` removed and that hold the text `detected_level`, as `logfmt` can set the label there. With a quarter of the lines at error and none holding the text, it takes 1.08 → 1.93 s of CPU and 13 → 21 MB of exact peak on 26.3, 0.88 → 1.62 s and 12 → 19 MB on 26.8, and reads 142 → 228 MB. With `!=` in the last filter all the lines the `| drop` changed are parsed: 1.53 → 5.67 s and 12 → 35 MB on 26.3, 1.55 → 4.29 s and 12 → 33 MB on 26.8, and 134 → 223 MB read. Where the stream has a `detected_level` label of its own, the lines the `| drop` changed are parsed whether or not they hold the text.
  - `sum by (detected_level)` over `| regexp "status_code=(?P<code>[0-9]+)" | label_format detected_level=code`, which v1.25.0 answered wrongly, takes 1.64 → 3.62 s of CPU and 11 → 19 MB of exact peak on 26.3, 1.56 → 3.59 s and 12 → 20 MB on 26.8, and reads 134 → 212 MB. A `| regexp` whose capture is named with an underscore, and so may be a dotted label of the stream, takes as much CPU as before for a label the stream holds, and 54% more on 26.3 (2.37 → 3.64 s) and 55% more on 26.8 (2.15 → 3.34 s) for one it does not hold (`sum by (status_code)`), whose value v1.25.0 left empty. The other `| regexp` and typed `| json` shapes measured take at most 5% more CPU than v1.25.0.
  - A filter or a grouping behind a parser by a name with an underscore reads the record's spellings before the line. For a label only the line has, `| logfmt | status_code="204"` takes no more CPU, 29 → 37 MB of exact peak on 26.3 and 29 → 35 MB on 26.8, and `| logfmt | host_ip=ip("10.0.0.0/25")` takes 5% more CPU on 26.8 and reads 160 → 210 MB. For a label the record has it parses fewer lines: `sum by (k8s_pod_name)` after `| logfmt` takes 45 → 3.4 s of CPU on 26.3 and 6.3 → 3.1 s on 26.8.
  - Planning a dotted filter takes 1.1 times v1.25.0's CPU after a plain `| drop` (101 → 113 ms on 26.8), and 2–6 times after a `| drop` with matchers (100 → 200 ms on 26.8 and 88 → 212 ms on 26.3; 102 → 392 ms and 92 → 521 ms with two of them).
  - Planning grows about 2 times with each stage on the level from the second one after `| drop detected_level="error" | logfmt`: with none to four further `| drop detected_level="…"` stages 0.82, 1.66, 3.51, 7.67 and 17.2 s of CPU on 26.3 and 0.52, 0.91, 1.78, 3.03 and 5.02 s on 26.8, and 10 to 133 MB, where v1.25.0 takes 0.26 to 0.37 s and 5 to 6 MB.
- **A LogQL metric query that answers the series its pipeline leaves costs more than v1.25.0 on some shapes (#4973, #5134, #5024).** Over 1M log rows, v1.25.0 → now, exact peak memory:
  - An aggregation that needs the series apart (`max`, `min`, `avg`, `count`, a comparison with a number other than zero) now finds every label set. `max(count_over_time({job="api"} | logfmt [50m]))` over 1M label sets takes 1.7 → 15.9 s of CPU and 11 → 187 MB on 26.3, 1.5 → 7.3 s and 11 → 104 MB on 26.8, and over 100,000 of them 0.6 → 1.8 s and 11 → 27 MB on 26.3. `max by (service_name) (count_over_time({TraceId=~".+"}[50m]))` over 1M series takes 2.4 → 4.5 s and 13 → 252 MB on 26.3, 1.8 → 3.8 s and 12 → 122 MB on 26.8. v1.25.0 answered these from the stored streams, so with other values. To count less, keep the labels that matter with `| keep`.
  - **An ungrouped query over parsed labels answers as many series as there are label sets, and the gateway holds them all.** `count_over_time({job="api"} | logfmt [50m])` over 900,000 label sets of 8 labels answers 195 MB, where v1.25.0 answered 300 streams in 0.1 MB, and takes the gateway from 36 MB to 1.7 GB of memory; with 15 labels each, 327 MB and 3.1 GB; over 90,000 label sets, 20 MB and 230 MB. No limit refuses such a query. A query of that size that v1.25.0 answered rightly, `sum by (<5 labels>)` with 900,000 groups, takes 2.1 → 1.2 GB.
  - An ungrouped `count_over_time({job="api"} | logfmt status_code [50m])`, whose series v1.25.0 answered without the extracted label, takes 1.7 → 5.7 s and 11 → 27 MB on 26.3, 1.3 → 4.5 s and 12 → 27 MB on 26.8, and reads 134 → 212 MB, as it now parses the lines.
  - `sum by (detected_level)` after `| label_format detected_level="{{.detected_level}}"` takes 38% more CPU on 26.3 (1.68 → 2.32 s) and 44% more on 26.8 (1.55 → 2.23 s), and 12 → 14 MB.
  - `topk(10, count_over_time({job="api"} | logfmt n, status_code [50m]))` takes 1.7 → 6.4 s of CPU and 12 → 364 MB on 26.3, 1.4 → 6.5 s and 12 → 361 MB on 26.8; `sum(count_over_time({job="api"} | logfmt [50m]) > 1)` 1.7 → 15.4 s and 10 → 184 MB on 26.3, 1.2 → 6.4 s and 12 → 106 MB on 26.8; `count_over_time({job="api"} | logfmt | drop msg, n, addr [50m])` 1.7 → 14.1 s and 9 → 22 MB on 26.3, 1.7 → 6.7 s and 12 → 26 MB on 26.8. v1.25.0 read no line for these. A query that now parses its lines can reach the query timeout over a window that v1.25.0 answered.
  - `label_replace(count_over_time({job="api"}[50m]), "x", "$1", "service_name", "(.*)")`, which v1.25.0 answered rightly, takes 20% more CPU on 26.3 (1.71 → 2.05 s) and 28% more on 26.8 (1.65 → 2.11 s), as the label is looked up in the structured metadata too. With a source that the selector requires (`"job"`) it is 3% and 11%, and with one that can be stored under a dotted key, which v1.25.0 did not find, 45% and 34%.
  - `max by`, `topk by` and `on` over an ungrouped `count_over_time` stay within 3% of v1.25.0's CPU on 26.3 and take 8 to 20% more on 26.8 (`max by (service_name)` 1.71 → 2.05 s), with up to 5 MB more on 11 MB there. `count_over_time({job="api"}[50m])` and `sum by (detected_level)` over it take up to 3% more on 26.3 and 10% more on 26.8 (1.56 → 1.69 s), and 1 to 2 MB more on 12 MB.
  - A `sum` with or without `by`, also one of `> 0`, `* 60` or another number, keeps no label set and stays within 11% of v1.25.0's CPU and 2 MB of its memory. `sum by (path) (count_over_time({job="api"} | logfmt [50m]))` takes 13.7 → 2.7 s on 26.3 and 6.1 → 3.0 s on 26.8.
- **TraceQL metrics over a structural relation or the nested-set numbering, and the `rootName` lookup, still cost more than v1.25.0 on small windows (#4980), with the Tempo-exact answers kept and the rooted climb's CPU tracked in #4960.** A positive `>` or `<` now keeps its spans by set membership rather than a parallel hash join, which brings the structural metrics shapes from about 9 times v1.25.0's peak memory down to about 1.2 times. What remains is the work the exact answers need: finding a parent or root that starts before the window, reading the window widened by the maximum trace duration, and testing roots for a `child_of` link. Latency-gate medians against v1.25.0 on 26.3 and 26.8, peak memory as the gate's default accounting reads it and counted exactly (`max_untracked_memory = 0`, #4993):
  - `metrics_window_structural_parent_before_input_span`: about +40% CPU; peak memory +21–27%, exactly +15–20%. v1.25.0 never found the parent before the window and answered 0.
  - `metrics_window_structural_child_before_start`: +5–14% CPU; peak memory +17–19%, exactly +18–23%.
  - `metrics_window_nested_set_*` and `metrics_window_structural_descendant_before_start`: +12–25% CPU; peak memory +10–14%, exactly +5–16%.
  - `metrics_window_root_name_span_operand`: up to +27% CPU; peak memory +7–11%, exactly +7% on 26.3 and +33% on 26.8 (1.24 against 1.65 MiB), the same as before this change.
  - At production scale (8M spans, a one-hour window, 26.8), the search `{ } > { }` uses 42–64% more CPU than v1.25.0, with less peak memory: 21.5 against 40.8 MB, exactly 27.4 against 42.9 MB.

- **A classic `histogram_quantile`, `histogram_quantiles` or `histogram_fraction` over a few series still peaks above v1.25.0's memory on some shapes (#4964), with the exact answers kept.** On a window of a few series the peak is ClickHouse analysing and planning the statement. The bucket coalescing and the 1e-12 repair (#4864, #4902) had added about 3.5 MiB to every classic quantile statement, +40–75% over v1.25.0. The ladder is now prepared in two derived queries and repaired in a third, and the kernel binds what it reads more than once. That leaves the tolerance repair itself, about 1 MiB per statement, above v1.25.0's repair without the tolerance. CPU is lower than v1.25.0's on most shapes. The answers are unchanged. Latency-gate medians, v1.25.0 → this release, peak MiB with every allocation counted (`max_untracked_memory = 0`):
  - `histogram_quantile(0.8, irate(<bucket>[5m]))`: 5.18 → 5.40 (+4%) on 26.8, and 5.52 → 5.74 (+4%) on 26.3.
  - `histogram_quantile(0.5, topk by (le) (2, sum_over_time(<bucket>[5m])))` over a range: 6.38 → 7.17 (+12%) on 26.8, and 6.46 → 7.25 (+12%) on 26.3. A range of one instant of `histogram_quantile(0.5, topk by (le) (1, rate(<bucket>[5m])))`: +18% on 26.8 and +17% on 26.3.
  - `histogram_quantile` through the native rank-walk aggregate (`rate_by_le_instant_native`): 10.07 → 11.80 (+17%) on 26.8, and 10.89 → 12.58 (+16%) on 26.3.
  - The other classic shapes measure −24% to +7% over v1.25.0. A computed-phi `histogram_quantiles` measures 10.33 → 7.87 (−24%) on 26.8.
  - The gate's own figures, with ClickHouse's default 4 MiB of untracked memory per thread, differ by a few points: `rate_by_le_instant_native` reads 9.25 → 8.63 on 26.8 and 9.57 → 12.50 on 26.3.
  - Over 1,000 series and a one-hour range the per-series quantile of a rate peaks at about 494 MiB in v1.25.0, `main` and this release alike. On #4902's ladders of 1,500 to 3,000 rungs the repair peaks 4–6% below `main`'s.

- **The fan-out `deriv` and `predict_linear`, the native `deriv` grid, and a computed-phi `histogram_quantile` still cost more than v1.25.0 over a few series (#4965), with the exact answers kept.** The answers are unchanged. The fan-out fits Prometheus's Kahan-compensated `linearRegression` (#4850) in one fold read once. Before, it fitted through nested bindings, and `predict_linear` fitted every window twice. A scalar subquery read inside a nested stage, such as the native `deriv` grid's unit probe or a computed phi, is now bound once on the statement. Latency-gate medians, v1.25.0 → this release, ClickHouse CPU ms / peak MiB:
  - `predict_linear(<counter>[5m], 3600)`: 27.4 / 1.46 → 32.3 / 1.83 on 26.8, and 20.8 / 1.35 → 28.9 / 1.74 on 26.3. The other instant and fan-out `predict_linear` shapes measure +12–30% CPU and +12–21% memory over v1.25.0.
  - `deriv(<gauge>[5m])`: +17–20% CPU and +17–21% memory over v1.25.0 on both versions.
  - A range `predict_linear` over an `@`-pinned window: +98–146% CPU and +93–138% memory over v1.25.0. For example, `predict_linear(machine_load[10m] @ 1767225480.5, 60)` costs 27.7 / 2.34 → 54.3 / 4.52 on 26.8.
  - The native `deriv` grid (`ts_grid_deriv`): +15–30% CPU and +6–30% memory over v1.25.0. The cost is the per-millisecond and sub-second aggregates that #4806 added.
  - `histogram_quantile(scalar(…), <bucket>)` and `histogram_quantiles(<bucket>, "q", scalar(…))`: +28–63% CPU over v1.25.0, the computed phi's scalar subquery. Their memory is the classic-kernel cost of #4964, now −24% to +5% over v1.25.0.
  - At scale the fitted shapes cost about 1.1× `irate` over the same windows in chDB.

- **`sort`, `sort_desc` and `sort_by_label` still cost more than v1.25.0 over a few series (#4979), with the tie order kept.** The answers and the tie order are unchanged. Series of equal value are ordered by the label set the response carries (#4806), a key v1.25.0 did not compute. That key now runs one sort instead of two. Where every row carries one metric name, the plan writes its wire spelling in rather than computing it per row. Latency-gate medians, v1.25.0 → this release, ClickHouse CPU ms / peak MiB:
  - `sort(<gauge>)`: 14.8 / 1.45 → 18.9 / 2.06 on 26.8, and 13.6 / 1.44 → 18.7 / 1.94 on 26.3. `sort_desc` and `sort_by_label` without labels measure the same: +27–43% CPU and +35–49% memory over v1.25.0.
  - `sort_by_label` with labels: +12–21% CPU and +12–24% memory over v1.25.0.
  - The mixed exponential-histogram wrapper shapes (`mixed_wrapper_*_shadow`, `*_mirror`, `sort_by_label_*mixed_or_mirror`) cost 2–4% less than on `main`. On 26.8 they cost +3–40% CPU and +10–42% memory over v1.25.0; on 26.3 their CPU is below v1.25.0's except `mixed_wrapper_sort_mirror`, at +61%.
  - `sort` inside a subquery: +47–55% CPU and +40–50% memory over v1.25.0.

- **`compare()` computes its top-N values, totals and zero-filled grid in ClickHouse, which costs more than v1.25.0 on some small windows (#4944).** v1.25.0 returned every value's raw counts and cerberus picked the top N, summed the totals and filled the grid itself; ClickHouse now does that work, through one more aggregation level. The answers are unchanged. Latency-gate medians against v1.25.0, as ClickHouse CPU µs and peak memory:
  - `trace_scoped_value_compare_root_name_eq_name`: 32,536 → 37,882 µs (+16.6%) and 3.16 → 3.61 MiB (+14.0%) on 26.3; 40,613 → 48,542 µs (+18.8%) and 3.05 → 3.47 MiB (+14.0%) on 26.8.
  - `metrics_compare` and `metrics_compare_window` stay within the gate's noise: +3–7% CPU and under +1% memory on both versions.

- **Native-histogram and bare classic `histogram_quantile` still cost more ClickHouse planning than v1.25.0 over a few series (#4927, #4928), with the exact answers kept, tracked in #4940.** On a window of a few series ClickHouse's cost is analysing the statement, and these statements are two to four times v1.25.0's size. Latency-gate medians against v1.25.0 on 26.3 and 26.8, ClickHouse CPU / peak memory:
  - A native histogram over a few series: +40–75% peak memory (`histogram_quantile(0.95, <native>)` 3.35 → 5.84 MiB on 26.8), and on 26.8 the smallest shapes +23–47% CPU. The cost is #4850's exact Go log2 and bound mirrors.
  - A bare classic bucket selector over a few series: about twice the CPU and +100–200% peak memory (`histogram_quantile(0.5, <bucket>)` 49 → 118 ms and 2.1 → 6.9 MiB on 26.8). Most of it is the per-layout merge of each `le` rung's newest sample (#4869), and the rest the bucket coalescing and 1e-12 repair (#4864, #4902). The bare classic range stand-in costs +12–14% CPU.
  - Large native shapes cost less than v1.25.0, for example `sum by (le) (rate(<native>[5m]))` 790 → 278 ms on 26.8. #4940 spikes a native quantile kernel that would remove the planning cost.
- **A range `topk`, `bottomk` or `limitk` still costs more than v1.25.0 to order its tied series on some shapes (#4895), tracked in #4900.** Ties over a selector, a native range function, the union of a counter's cumulative and delta arms, a `*_over_time` window over a selector, and a `label_replace` over any of these except the union are ordered by a rank computed once per series. A `label_replace` over the union keeps sorting tied series by their labels. ClickHouse CPU ms / peak MiB, v1.25.0 → this release, median of 9 runs, 20,000 series over 30 min at a 60 s step:
  - `histogram_quantile(0.5, topk by (le) (2, sum_over_time(<bucket>[5m])))`: 43264 / 655 → 48927 / 601 on 26.3 and 44959 / 632 → 50701 / 613 on 26.8, +13% CPU.
  - `topk(scalar(…), <selector>)`: 7254 / 169 → 7219 / 183 on 26.3 and 7790 / 102 → 8072 / 131 on 26.8, +8% and +29% memory.
  - `topk(scalar(…), rate(<counter>[5m]))`: 6685 / 144 → 6685 / 209 on 26.3, +45% memory, and 6416 / 149 → 7007 / 150 on 26.8, +9% CPU.
  - `topk(2, label_replace(rate(<counter>[5m]), …))`: 3098 / 297 → 4263 / 305 on 26.3 and 2852 / 250 → 4001 / 260 on 26.8, +38–40% CPU.
  - `topk(2, sum_over_time(<selector>[5m]))`: +5% CPU on both versions. `topk(2, rate(<counter>[5m]))`: +6–7% CPU. `topk(2, label_replace(<selector>, …))`: +2% CPU.
  - The answers are those of #4511.

- **`histogram_quantile` over a plain-named argument runs a probe of the stored-`le` index first (#4393).** Once the index serves the tables, `histogram_quantile(0.9, up * 2)` and its siblings run a one-row probe statement, then the empty-vector fold when the probe finds no `le` row: 0 rows and 0 bytes read, as before, for +10–35 ms of ClickHouse time and +0.4 MB peak memory. ClickHouse ms / peak MB, v1.25.0 → this release, 2,000 `up` series, 1 h, step 60 s:
  - `up * 2`: on 26.8, 4 / 1.3 → 41 / 1.7 at an instant and 6 / 1.4 → 31 / 1.8 over the range. On 26.3, 2 / 1.4 → 13 / 1.8 and 3 / 1.5 → 13 / 1.9.
  - `abs(up)`: on 26.8, 4 / 1.3 → 21 / 1.7 and 10 / 1.4 → 34 / 1.8. On 26.3, 2 / 1.4 → 15 / 1.8 and 5 / 1.5 → 16 / 1.9.
  - The classic shapes the bucket-rung change (#4216) and the index touch stay within 2× of v1.25.0 with the same rows and bytes, ClickHouse ms over 2,000 series × 10 buckets: bare `x_bucket` 540 → 601 (26.8) and 750 → 1017 (26.3) at an instant, 5564 → 5485 and 5091 → 3713 over the range, with range peak memory halved (558 → 272 MB, 553 → 251 MB); `rate` 1265 → 1303 and 2004 → 2064 at an instant, 7829 → 7662 and 6275 → 5800 over the range; `sum by (le) (rate(...))` 1213 → 1198 and 753 → 873, 6003 → 6408 and 2638 → 2899; `x_bucket * 1` 937 → 785 and 1108 → 942, 6438 → 6529 and 10010 → 8880.

- **A range classic `histogram_quantile` over `sum_over_time`, `avg_over_time`, `max_over_time` or `min_over_time` probes its per-layout groups before it folds them (#4524).**
  - Each of these queries reads its window three times, where v1.25.0's refusal read it twice: once for the pre-collapse row bound, once to price the per-layout groups, and once for the fold.
  - The shape of #4524 is 3,000 series and 720,000 rows, over one hour at a 60 s step. Measured as v1.25.0 → this release (latency / peak memory / rows read; median of 5):
    - `avg_over_time` on 26.8: 422 in 5.2 s / 558 MiB / 1.46M → answers in 10.0 s / 323 MiB / 2.17M.
    - `avg_over_time` on 26.3: 422 in 3.6 s / 602 MiB / 1.48M → answers in 5.3 s / 309 MiB / 2.16M.
    - `max_over_time{method="GET"}` on 26.8: 422 in 1.7 s / 286 MiB → answers in 3.4 s / 143 MiB / 565k.
    - `max_over_time{method="GET"}` on 26.3: 422 in 2.3 s / 310 MiB → answers in 3.5 s / 139 MiB / 2.16M.
    - The instant forms run the same SQL as v1.25.0.
  - Churn shapes change their bucket layout at every sample. Measured as the previous `main`, which refuses them as v1.25.0 does, → this release (single runs):
    - 10 bounds × 250 series: 422 in 0.6 s → answers in 4.9 s on 26.8 and 2.7 s on 26.3.
    - 10 bounds × 500 series: 422 in 0.8 s → answers in 8.0 s and 4.5 s.
    - 10 bounds × 1,000 series: 422 in 1.4 s / 1.2 s → answers in 16.6 s and 11.5 s, at 936 MiB and 1,007 MiB. This shape sits at the cap: in one run of three on 26.3 it answered 422 for ClickHouse's memory limit after 4.2 s.
    - 10 bounds × 3,000 series: 422 in 4.6 s / 3.0 s → 422 in 3.2 s / 1.7 s.
    - 100 bounds × 300 series: 422 in 4.5 s / 2.7 s → 422 in 2.5 s / 2.6 s.
  - A query the guard refuses is retried over narrower time slices, and each slice is held to its share of the ceiling. Shapes such as 100 bounds × 300 series are refused there too, although a sliced run would fit the cap in about 35 s. v1.25.0 refuses them as well.

- **A trim operator that drops samples evaluates its operands to raise its info (#4196).** The incompatible-sample-types info depends on whether the trim meets a pair of samples. One statement per query answers the infos of all its trims and evaluates each operand once, and the trim's own answer, the empty vector, reads none. In range mode an operand's evaluation includes its selector's fan-out guard read, as on every range query. Measured over 2,000 float series and 200 native histograms holding one hour at 15 s, against a 30-minute range at 15 s steps (`origin/main` → this release; rows read / peak memory / latency):
  - `trim_float </ 3`: on 26.8, 0 / 0.9 MB / 31 ms → 480,000 / 4.7 MB / 65 ms at an instant, and 480,000 / 48 MB / 152 ms → 960,000 / 69 MB / 892 ms over the range. On 26.3, 0 / 1.0 MB / 22 ms → 480,000 / 13 MB / 55 ms, and 480,000 / 60 MB / 81 ms → 960,000 / 86 MB / 671 ms.
  - `trim_float >/ trim_other`: on 26.8, 0 / 0.9 MB / 37 ms → 960,000 / 9.5 MB / 206 ms, and 480,000 / 48 MB / 207 ms → 1,920,000 / 116 MB / 2.4 s. On 26.3, 0 / 1.0 MB / 15 ms → 960,000 / 15 MB / 121 ms, and 480,000 / 61 MB / 117 ms → 1,920,000 / 133 MB / 1.5 s.
  - `trim_exp_hist </ trim_exp_hist`: on 26.8, 0 / 2.2 MB / 126 ms → 96,000 / 18 MB / 370 ms, and 48,000 / 15 MB / 607 ms → 144,000 / 179 MB / 1.4 s. On 26.3, 0 / 2.2 MB / 105 ms → 96,000 / 18 MB / 372 ms, and 48,000 / 16 MB / 243 ms → 144,000 / 185 MB / 1.4 s.
  - The non-dropping `trim_exp_hist </ 3` reads the same rows and runs within noise on both versions.
  - A trim over a mixed float-and-histogram operand, such as `(h or f) </ 3`, evaluates that operand twice: once to trim its histograms and once for the info (#4841).
  - A histogram trimmed by a float raises no info, and reads and runs what it did.
- **A computed-level `quantile` reads its level at each step (#4799).** Over several steps or inside a subquery, a `quantile` whose level is computed answered 502 or the end-of-range level at every step; it now answers each step's own level, through a per-step array. Measured on ClickHouse 26.8 over one group of 1M values (v1.25.0 → this release; peak memory / latency): `quantileExactInclusive(0.9)` 15.6 MiB / 12–58 ms → 47.0 MiB / 246–345 ms.
  - An instant computed-level quantile over 1M series stays on par on chDB: 2.8–4.7 s → 2.3–3.2 s.
  - A `double_exponential_smoothing` factor outside its domain runs one guard statement before the main one. An in-domain factor runs no statement it did not run before.
- **An include-label `group_left` checks its result label sets (#4811).** Two series of the "many" side that produce one result label set now fail as Prometheus fails them, which costs about 5% more ClickHouse CPU. Measured on ClickHouse 26.8.48.11 over 5.28 million gauge samples (before → after; CPU time / peak memory / rows read): range `ccp_m0 * on(job) group_left(version) ccp_info` 671–691 ms / 48.5–51.4 MB / 515,520 → 705–763 ms / 46.4–50.9 MB / 515,520.
- **NaN-skipping extremes, the native millisecond axis and ordered sorts (#4806).** Measured over 5.76M gauge and 5.76M counter rows (2,000 series, 12 h at 15 s), rows read identical (v1.25.0 → this release; best latency / peak memory):
  - Instant `sort_desc(sum by (inst) (pg))`: on 26.3.72.6, 258–336 ms / 11 MiB → 358–363 ms / 12–13 MiB; on 26.8.48.11, 307–331 ms / 7–8 MiB → 323–379 ms / 13–14 MiB. The tie key computes each row's served label set.
  - Native `predict_linear(pg[5m], 600)` on 26.3.72.6: 659–677 ms / 55–59 MiB → 703–830 ms / 56–67 MiB.
  - Native `deriv(pg[5m])` on 26.3 through 26.7, where every row lands in two grids: 659–934 ms / 57–65 MiB → 512–555 ms / 88–89 MiB on 26.3.72.6, and `deriv(pc_total[5m])` 637–886 ms / 56–58 MiB → 527–535 ms / 92–95 MiB. On 26.8.48.11, `deriv(pg[5m])` 501–505 ms / 83 MiB → 555–684 ms / 64–70 MiB.
  - `ts_of_max_over_time(pg[5m])` and `ts_of_min_over_time`: +5–10% best latency for a three-component key, 1,915–2,052 → 2,148–2,159 ms on 26.8.48.11 and 1,107–1,128 → 1,171–1,261 ms on 26.3.72.6.
- **An instant regex `__name__` selector merges its series by their returned spelling (#4830).** Each instant read of an unpinned `__name__=~` selector groups its latest samples a second time by wire name, a fixed 10–80 ms of planning and merging per query on 26.8. Rows read are unchanged on every shape. Measured over a 2,000-series gauge and the same series under a dotted name, 2 h at 15 s (before → after; latency / peak memory):
  - On 26.3, instant `sum by (job) ({__name__=~"perf_.*"})` 565 ms / 24.4 MB → 743 ms / 56.4 MB, and instant `sum by (job) ({__name__=~"perf[.]dotted.*"})` 326 ms / 15.3 MB → 539 ms / 15.4 MB.
  - On 26.8, instant `sum by (job) ({__name__=~"perf[.]dotted.*"})` 292 → 371 ms, `{__name__=~"perf.dotted.metric|nosuch"}` 288 → 321 ms, `sum by (job) ({__name__=~"perf_.*"})` 561 → 595 ms.
  - A range read through the native resample is within noise.
- **`/api/v1/format_query` answers Prometheus's multi-line rendering (#4835).** The rendering runs in cerberus, with no ClickHouse statement. The 6,001-byte query `1+1+…+1` took 0.18 s and returned 12,032 bytes; it takes 0.38 s and returns 17,737,088 bytes, where Prometheus v3.16.0 returns 17,737,087 bytes after 170 s.
- **`sort_by_label` orders ties by the whole label set (#4845).** The `sort_by_label` family now computes the whole-label-set key `sort` and `sort_desc` already compute, so ties answer in Prometheus's order. Rows and bytes read are unchanged. Measured over one 2,000-series gauge, 480,000 rows (before → after; peak memory / ClickHouse p50):
  - On 26.3, instant `sort_by_label(perf_metric, "b")` 10.3 → 11.1 MiB / 73 → 82 ms, `sort_by_label_desc(perf_metric, "b")` 10.3 → 11.1 MiB / 78 → 85 ms, and `sort_by_label(perf_metric)` 8.9 → 9.8 MiB / 69 → 74 ms.
  - On 26.8, instant `sort_by_label(perf_metric, "b")` 9.8 → 10.6 MiB / 79 → 80 ms, `sort_by_label_desc(perf_metric, "b")` 9.5 → 10.6 MiB / 80 → 89 ms, and `sort_by_label(perf_metric)` 7.9 → 9.0 MiB / 57 → 66 ms.
  - Range reads are within noise.
- **Exact native-histogram `histogram_quantile` and `histogram_fraction` cost more query analysis (#4808).** The exact bound and Go log2 / exp2 mirrors add expressions ClickHouse analyses per query: 0.41 s against 0.07 s for an instant `histogram_quantile` on 26.3. Measured over 500 native histograms holding two hours at 15 s (`origin/main` → this release, latency median of 3 runs, peak memory):
  - Instant `histogram_quantile(0.5, h)`: on 26.3, 0.14 s → 0.32 s (2.2×) idle and 0.31 s → 0.70 s under load, 21 MB → 30 MB; `histogram_quantile(0.9, h)` 0.14 s → 0.33 s (2.3×). On 26.8, 0.17 s → 0.24 s, 15 MB → 24 MB.
  - Range `histogram_quantile(0.5, h)` at a 60 s step: on 26.3, 0.68 s → 1.26 s, 147 MB → 152 MB. On 26.8, 0.92 s → 1.11 s, 136 MB → 137 MB.
  - `histogram_fraction(2, 3, h)`: instant on 26.3 0.10 s → 0.16 s and on 26.8 0.12 s → 0.12 s. Range at 60 s on 26.3 0.62 s → 1.13 s, 132 MB → 175 MB, and on 26.8 0.93 s → 0.99 s, 124 MB → 169 MB.
  - A trim (`h </ 3`) reads the same bound mirror and runs within 1.5× of `origin/main` on 26.3 and faster on 26.8.
  - `histogram_quantile` over `rate(h[5m])` and over `sum(rate(h[5m]))` across the two hours exceeds the 1 GiB per-query cap on both versions. This release reaches that 422 in 1.3 to 2.8 times the time on 26.3, and within 1.02 times on 26.8.
- **An `@`-pinned `predict_linear` under a range query fits its window again at every step (#4820).** Each series folds its window's samples once, with every step's sums held side by side. Measured over 2,000 gauge series holding two hours at 15 s, against `predict_linear(x[10m] @ T, 60)` over the two hours (`origin/main` → this release; median of 14 runs; end-to-end latency / ClickHouse query duration / peak memory):
  - At a 15 s step, on 26.3: 5.37 s / 1.82 s / 109 MiB → 6.71 s / 3.30 s / 177 MiB. On 26.8: 4.89 s / 1.73 s / 110 MiB → 5.82 s / 3.03 s / 109 MiB.
  - At a 60 s step, on 26.3: 1.28 s / 0.45 s / 36 MiB → 2.03 s / 1.17 s / 48 MiB, 1.58× end to end and 2.6× in ClickHouse. On 26.8: 1.69 s / 0.53 s / 37 MiB → 1.21 s / 0.53 s / 30 MiB.
  - `deriv(x[10m] @ T)` fits at its first sample and runs within noise at both steps on both versions.
- **A bare classic bucket selector's instant `histogram_quantile` takes 1.24–1.38× v1.25.0's CPU, about 190–270 ms more per query (#4864).** `histogram_quantile(0.9, x_bucket)` over 1,000 series of 961 samples takes 976–1002 ms of CPU, against 706–808 ms on v1.25.0, at equal peak memory (27–31 MiB). Part of that is the previous `main`'s own gap from the per-rung bare ladder (#4216): it takes 855–944 ms, 1.13–1.24× v1.25.0. The classic kernel adds 1.06–1.14× over the previous `main`. The range form takes 1.00–1.02× the previous `main`'s CPU and 1.07–1.16× v1.25.0's, at about 0.4× v1.25.0's peak memory (260–264 MiB against 640–652 MiB).
- **A TraceQL search runs up to three statements where v1.25.0 ran one (#4926).** Search reads the span table again to answer each trace's whole-trace root and duration as Tempo does (#4632, #4728). The cost is paid per read of the span table, so folding the statements into one does not lower it. ClickHouse CPU from `system.query_log`, query cache off, interleaved medians (v1.25.0 → this release; statements / CPU / rows read):
  - On the latency gate's small fixtures, 3.2–4.2× the CPU: `status_and_kind_combined` 1 → 3 / 12.1 → 44.5 ms / 3,246 → 7,324 on 26.8 and 1 → 3 / 23.4 → 75.7 ms / 3,247 → 7,325 on 26.3; `structural_not_parent` 1 → 3 / 39.6 → 164.4 ms / 11,383 → 36,358 on 26.8.
  - Over 8M spans in one hour, about 50 ms more per filtered search and 100 ms more for `{ }`: `{ status = error && kind = server }` 1 → 2 / 19.7 → 70.8 ms on 26.8 and 19.9 → 72.0 ms on 26.3, 377k → 623k rows; `{ }` 1 → 2 / 146.8 → 246.1 ms / 434k → 639k rows on 26.8.
- **A TraceQL search's span-row statement costs more ClickHouse CPU and peak memory than v1.25.0's whole search (#4930).** Each span a search returns carries the fields reference Tempo's fetch layer loads for it (#4604), so the statement projects one more value per field. Across the 191 TraceQL fixtures of the latency gate where v1.25.0 sends one statement, that statement alone costs, against v1.25.0's whole request, quartiles of 1.12 / 1.22 / 1.32× the CPU and 1.20 / 1.30 / 1.37× the peak memory on 26.8, and 1.14 / 1.22 / 1.33× and 1.10 / 1.22 / 1.30× on 26.3. A field every returned span fixes, an `=` on the span name, kind or status in a filter of one conjunction, is projected as its value rather than computed per span: `{ status = error && kind = server }` and 17 other fixtures go from about 1.30× to 1.24× v1.25.0's peak memory on 26.8.
- **`vector(N)` as an operand in a LogQL range query uses more peak memory than v1.25.0 (#4223, #4812).** The `vector(N)` leg now carries one row per step, and the join and the layers above it carry the matched rows, where v1.25.0's one-row leg matched no step. CPU stays within the latency gate's noise. Latency-gate medians, counted exactly (`max_untracked_memory = 0`, #4993), on `range_vector_add`, `range_vector_and`, `range_vector_compare`, `range_vector_or_fallback`, `range_vector_or_fallback_no_logs` and `range_vector_unless`:
  - On 26.8: +259–279 KB of peak memory, +9.9–10.8% over v1.25.0 and +9.8–10.5% over `main`.
  - On 26.3: +76–88 KB of peak memory, +2.4–3.3% over v1.25.0 and +2.4–2.8% over `main`.
- **An offset LogQL range metric query uses about 12 KB more peak memory than `main` (#4222).** An offset window's samples, vector-aggregation buckets and binary-operation legs read the window's step-anchored timestamp column. CPU and rows read are unchanged. Latency-gate medians, counted exactly (`max_untracked_memory = 0`, #4993), peak bytes over v1.25.0 on 26.3 and 26.8:
  - `sum(count_over_time(… offset 5m))`, `sum by (job) (count_over_time(… offset 5m)) > 5` and `sum(sum_over_time(… | unwrap n [1m] offset 5m))`: +12.2–19.5 KB (+0.50–0.63%).
  - `count_over_time(… offset 5m) + on(job) count_over_time(…)` and the `rate(… offset 3m)` ratio: +38–61 KB (+0.96–1.55%), of which `main` already uses 28–51 KB; this release adds 8.7–10.4 KB.

### Performance

- **Metadata requests with a regular expression on the metric name are faster (#4644, #4709, #4722; reported by @pascal-sochacki).** This is what Grafana Metrics Drilldown sends. On ClickHouse 26.3 over 902,000 rows, `/api/v1/labels` with a regex `match[]` went from 1.37 to 0.33 s and read 26,221 rows instead of 1.8 million; a range query with a regex name went from 2.79 to 0.57 s.
- **Optional native kernel for classic `histogram_quantile` (#5050, #5079).** On ClickHouse 26.6 or later an operator can install a WebAssembly function that cerberus then uses, with the same answers. See `docs/native-kernels.md`.
- **LogQL duration and bytes conversions, a native-histogram `==` and the range windows plan in less time (#4947).** These statements wrote values they read several times out at every read, or projected `and`s of comparisons, which start ClickHouse's compare-chain pass over the operands' whole expression trees. A duration's components are folded once and a byte count's unit is computed once on the row stage, and the projected conjunctions of the LogQL label filters and conversions, the native-histogram `==` and the range windows' extrapolation, DELTA prefix, irate and smoothing tests are nested `if()`s. Against the previous build, ClickHouse CPU / peak memory, 26.8 and 26.3:
  - `| unwrap duration(…)` and `| latency > 250ms`: statements 30–37% smaller, 22–36% less CPU and 22–35% less peak memory.
  - `| size > 10KB`: statements 53% smaller, 20–25% less CPU on 26.8 and 1–2% on 26.3, and 7–13% less peak memory.
  - `| unwrap bytes(…)`: statements 24% smaller, 6–7% less CPU and 19–20% less peak memory.
  - A native-histogram `==` without a matching modifier: 68–74% less CPU, `http_server_duration_exp_hist == bool http_client_duration_exp_hist` 125 → 36 ms on 26.8, and peak memory within 1%, or 13% less.
  - `rate`, `increase` and `irate` over a selector: 6–16% less CPU.

  The answers are unchanged.
- **A statement reads each repeated scalar subquery from one binding (#4947).** A `scalar(...)` argument read several times — a quantile's phi, a `topk`'s k, the smoothing factors of `double_exponential_smoothing` — and the classic bucket grid's guard probes were written out at every read, and ClickHouse analysed every copy. Each one now binds once on the outermost statement. A plan the engine may run under the legacy analyzer (a native-histogram node) keeps them inline, where the bound form is slower. Against the previous build, the 28 rewritten fixtures v1.25.0 also runs take 16–18% less peak memory on 26.3 and 26.8 at the geometric mean, up to 57%, and 6% less ClickHouse CPU on 26.8 and 3% less on 26.3: `quantile_over_time(scalar(threshold), up[5m])` from 72 to 43 ms and 8.9 to 3.9 MB on 26.8, its statement from 14,829 to 4,079 bytes. The answers are unchanged.
- **A regex over a classic bucket's `le` matches without the invalid-UTF-8 guard (#4947).** The `le` value an `le` matcher tests is the bound's Go `'f'` rendering, which is ASCII whatever the bound, so the guard's validity test and U+FFFD fallback, each a further copy of the rendering, answered nothing the plain match does not. The emitter now proves a regex subject ASCII from its structure and matches it as written; any subject it cannot prove keeps the guard. The `le=~` statements are 22–30% smaller, and against the previous build they take 21–40% less ClickHouse CPU and 26–40% less peak memory on 26.3 and 26.8: `histogram_quantile(0.5, <bucket>{le=~"1|2.5"})` from 117 to 79 ms and 14.6 to 8.8 MB on 26.8, and the same quantile over a `rate()` from 185 to 135 ms and 23.9 to 17.4 MB. The answers are unchanged.
- **Native-histogram and bare classic `histogram_quantile` plan in a fraction of the time (#4927, #4928).** ClickHouse spent most of these queries' CPU analysing their statements. The native quantile computes each per-row value once in a derived query of its own, `histogram_quantiles` computes one quantile at each level's phi, the bare classic ladder is built once, and the quantile kernels' row-level conditions are spelled as nested `if()`s, which keeps ClickHouse's compare-chain pass from walking the whole query. Against the previous build, ClickHouse CPU falls 13–91% and peak memory up to 84% on the latency gate's native and bare classic shapes, on 26.3 and 26.8: `histogram_quantile` over `sum by (le) (rate(<native>[5m]))` from 1084 to 273 ms on 26.8, and the three-level `histogram_quantiles` statement from 153,517 to about 54,000 characters, which `system.query_log` now keeps whole. The answers are unchanged.
- **A range `topk`, `bottomk` or `limitk` over a selector or a native range function orders its tied series at v1.25.0's cost (#4885, #4880).** Ordering tied series by their labels (#4511) made such a query hold each kept row as a generic tuple: `histogram_quantile(0.9, topk by (le) (1000, rate(x_bucket[5m])))` over 1,000 series × 11 bounds for 3 h at a 60 s step took 3.6–3.9× v1.25.0's ClickHouse CPU, and a literal K above 1000 took 2.2–2.9× its peak memory. The query now ranks each series once, before the grid expands it into steps, and orders ties by that rank. The same query runs in 15.4 s on 26.3 and 11.9 s on 26.8, against v1.25.0's 16.4 s and 12.9 s, with the same peak memory and rows read. The answers are unchanged.
- **Native-histogram plans run under the query analyzer on the ClickHouse builds where it is faster.** The engine stamped `enable_analyzer=0` on a plan reaching the native-histogram machinery while a reachable node ran below 26.8. It now withholds the stamp once every reachable node runs 26.8 or later, or a build at or after 26.3.17.56, 26.4.5.143, 26.5.7.64, 26.6.8.7 or 26.7.38.18 in its line. Replaying the same SQL on those builds, no measured native-histogram shape runs faster with the stamp beyond run-to-run noise (`histogram_quantile` and `histogram_quantiles` over `rate()`, an `or` between a float and a native-histogram operand, a regex `__name__` selector reading native histograms), and most run 1.2 to 15.6 times faster without it. An earlier build of those lines keeps the stamp, as do the other lines and vendor builds below 26.8: 26.5.1.882, the early build measured, runs the same plans up to 26 times faster with it. `docs/performance.background.md` holds the measurements.

## [v1.25.1] — 2026-12-31

### Fixed

- **chsql:** escape backslashes in quoted identifiers. We recommend this update for every deployment.

## [v1.25.0] — 2026-11-22

### Upgrade notes

- **ClickHouse 26.3 is the minimum supported version (#4451, #4506).**
  - cerberus follows ClickHouse's own LTS support window: the minimum is the oldest LTS line ClickHouse still supports. 24.8, 25.3 and 25.8 are no longer supported upstream.
  - Against an older server, v1.25.0 starts and runs. It logs a warning and sets the gauge `cerberus_clickhouse_unsupported_nodes`, and `/info` reports `clickhouse.minimumSupportedVersion` and `clickhouse.unsupportedNodes`.
  - Older servers are no longer tested, and some queries there read more or use more memory than on v1.24.0 (#4467, #4488, #4494).
  - v1.26.0 refuses to start against a server below 26.3. Upgrade to 26.3 or later.
- **`CERBERUS_TEMPO_MAX_TRACE_DURATION`, new, default `1h` (#4037).**
  - It is the longest trace the TraceQL head assumes. `rootName`, `rootServiceName` and `traceDuration` are read from each trace's spans inside the query window widened by this duration on both sides. The same applies to the per-trace cohort of a spanset aggregate used as an operand.
  - So a trace whose root span starts before the window, or which ends after it, now resolves its real root and duration, as Tempo does.
  - A windowed search returns every matching span of each chosen trace inside the widened window (#4038).
  - **Cost:** every per-trace scan reads twice this duration beyond the window. Shapes such as `{ traceDuration > 500s }` or `{ rootName = "…" }` over a 10-minute window peak at about 40–90 MiB, where v1.24.0 peaked at 13–21 MiB. Raising the setting widens the scan further. `0` restores v1.24.0's window-only reads.
- **Classic-histogram bucket-merge ceiling removed (#4128, #4307).** `CERBERUS_PROMQL_CLASSIC_BUCKET_MERGE_MAX_ENTRIES` and `CERBERUS_PROMQL_CLASSIC_BUCKET_MERGE_MAX_COST_UNITS` are ignored, with one startup warning each. The per-query ClickHouse memory cap (`CERBERUS_CH_QUERY_MAX_MEMORY`) bounds the merge. Wide merges that v1.24.0 refused now answer, and a merge past the cap answers 422.

### Changed answers

These all move cerberus to what Prometheus or Tempo answers for the same query.

#### PromQL

- `histogram_quantile` over classic buckets now answers where v1.24.0 answered empty or failed (#4131, #4156, #4157, #4158, #4396):
  - over `sum by (le) (irate|rate(...))`;
  - over arithmetic, `abs()`, `clamp_min()` or `info()`;
  - over `avg_over_time`, `max_over_time`, `min_over_time` and `last_over_time` of buckets (instant queries);
  - over `topk`, `bottomk`, `limitk` and `limit_ratio`.
- Some range forms of these now answer 422 at the memory limit or the collapsed-payload bound, where v1.24.0 answered an empty result.
- `histogram_quantile(0.9, {job="…"} * 2)` answers 422 "Multiple series have the same tags", as Prometheus does.
- A `{le="…"}` matcher compares against the bucket bound, also when the datapoint stores its own `le` attribute (#4396, #4494).
- A range `info({__name__=~"up|target_info"})` with neither series present answers an empty result, where v1.24.0 answered 422.

#### TraceQL

- `| by(...)` and `| coalesce()` group within each trace, and the search limit counts traces (#4027). `{ } | by(resource.service.name)` returns up to the limit's traces, not one per service.
  - The traces kept are the newest in the window (latest start first, as Tempo does), where v1.24.0 returned the oldest. The same `by()` query can therefore list different traces than on v1.24.0 (#4027, #4460).
  - After a regroup, `by(rootName)` returns an empty `rootTraceName` and `by(traceDuration*2)` omits `durationMs`.
  - A trace whose root span was never ingested reports `rootServiceName` `<root span not yet received>`.
- A windowed search returns every matching span of each chosen trace, including spans outside the window (#4038).
  - `metrics.inspectedTraces` on windowed compound and structural searches counts the chosen traces only (#4320).
- `{ } | by(X) | rate()` answers a single series (#4112). Write `{ } | rate() by (X)` for one series per X.
  - A pipeline that starts with a scalar filter, `by()` or `select()` is accepted as if `{ }` came first.
- `NOT` and static comparisons inside span filters answer what Tempo answers (#4139). For example, `{ kind = client && !("a" = "a") }` returns nothing and `{ resource.service.name = "checkout" || true }` returns only the checkout traces.
- Structural children whose parent started before the window are counted in structural metrics (#4100).
- Windowed structural searches, `>>` included, keep traces whose stored TraceId is shorter than 32 hex characters, and those traces get their real root metadata (#4495, #4500).
- Queries that failed with 500 or 502 now answer, among them `{ status = error } | coalesce() | rate()`, `{ kind = client } | by(span.http.method) | coalesce()` and `{ } | count() > 1 | rate()` (#4114, #4375).
- Queries that Tempo rejects are now rejected with 400, among them `{ } | count()`, `{ } | (count() > 1)`, `({ } | count() > 1) && { }`, `count() + 1 > 2` and `topk(0)` (#4111, #4180, #4296).

#### LogQL

- `| pattern ""` keeps its 400, now with Loki's message (#4177).

### Known costs

- A correct TraceQL answer reads what v1.24.0's wrong one skipped:
  - `by()` and `coalesce()` searches that now return their full trace set peak at up to about 87 MiB on 26.3 and 31 MiB on 26.8. `by(rootName)` and `by(traceDuration)` run up to 2.2× longer.
  - `{ span.http.method = "GET" || true }` runs about 1.8× longer.
- A classic-histogram `histogram_quantile` that now answers costs more than the empty answer it replaced:
  - range `histogram_quantile(0.9, sum by (le) (irate(…[5m])))` peaks at up to about 255 MiB on 26.3 and 293 MiB on 26.8;
  - instant quantiles over `avg_over_time` and `last_over_time` buckets peak at about 150 MiB on 26.3 and 45 MiB on 26.8.
- An instant classic-bucket query over a small metric, such as `sum by (le) (x_bucket)` over a few series, spends about 8 ms more ClickHouse planning and about 0.25 MiB more memory (#4398). This is the cost of the per-series layout that lets large classic-bucket selections answer where v1.24.0 refused them at the memory limit.
- On ClickHouse 26.3 to 26.7, a range classic-bucket selection over thousands of series uses about 18% more ClickHouse CPU, in exchange for about 25% less ClickHouse time and a lower peak than v1.24.0 (#4527).
- A query refused at the memory limit can read more before refusing than v1.24.0 did. For example, `({ true } &>> { }) || ({ true }) | select(status)` reads 11–24% more.
- On a cold ClickHouse 26.8 server, the first trace-duration search peaks near 90 MiB on both v1.24.0 and v1.25.0.

### Known issues

- `topk` and `bottomk` over tied values can return a different series on each evaluation (#4511). v1.24.0 behaves the same.
- A windowed search misses traces whose matches all lie outside the window (#4310).
- When a search matches a trace's root span, its `durationMs` is the extent of the matched spans rather than of the whole trace (#4315). v1.24.0 behaves the same.
- On ClickHouse 26.2 and 26.3, a limited TraceQL search can read more bytes than the same search without a limit (#4507). It reads less than on v1.24.0.
- A classic `histogram_quantile` over `rate()` of buckets selected by an `le` matcher that excludes `+Inf` fails with 500 (#4533). v1.24.0 behaves the same.
- Instant `sort()` and `sort_desc()` results can come back unordered (#4534). v1.24.0 behaves the same.

### Added

- **traceql:** read per-trace values over a bounded trace-duration lookback (#4108)

### Fixed

- v1.25.0 final release audit fixes (#4535)
- **logql:** read map keys of filters left above the scan in its scope (#4526)
- v1.25.0 release audit fixes (#4501)
- **logql:** keep a filter ahead of a later one that overtakes it at the scan on 24.8 (#4484)
- **chopt:** stamp query_plan_merge_filters only where a filter reads a value above the scan (#4482)
- **logql:** run a stored-label filter with a later line filter where the table is read (#4464)
- **chopt:** stamp query_plan_merge_filters where 24.8 leaves a LogQL filter above the scan (#4462)
- **logql:** read a parsed label by its own key in a pipeline's labels column (#4458)
- **logql:** read a range aggregation's detected_level regex matcher from the level source (#4449)
- **chsql:** cast a parsed Map only where an operator that spills reads it (#4441)
- **logql:** run a range aggregation's level filter ahead of its line filter on 24.8 (#4429)
- **chsql:** cast mapConcat and mapApply results to their parsed Map type below 25.1 (#4427)
- **logql:** keep a log query's filters in the order its pipeline writes them (#4415)
- **traceql:** evaluate metrics after coalesce() or by() over their spans (#4375)
- **logql:** evaluate range-aggregation filters in the scope that reads the table (#4383)
- **traceql:** evaluate a NOT over a span-free comparison (#4389)
- **ci:** run a coverage shard past the argument budget as several go test runs (#4410)
- **promql:** bound the memory of an instant classic-bucket selection (#4398)
- **traceql:** read a selected materialized attribute where its rows carry it (#4384)
- **promql:** fold histogram_quantile over a plain-named selector unread (#4394)
- **logql:** match only the empty lines with an empty pattern line filter (#4378)
- **tempo:** withhold the DISTINCT spill threshold from instrumentation-scope tag names (#4379)
- **traceql:** answer a pipeline led by a scalar filter, by() or select() (#4363)
- **promql:** answer histogram_quantile over classic buckets outside the idioms (#4338)
- **promql:** drop the classic bucket-merge ceiling, raise the per-series one (#4307)
- **promql:** answer instant histogram_quantile over a shaping bucket aggregation (#4318)
- **traceql:** give a trace-scoped intrinsic its value per span outside a spanset filter (#4321)
- **traceql:** return every matching span of each trace a windowed search chooses (#4320)
- **traceql:** reject Tempo's Validate-only shapes at parse with 400 (#4296)
- **compat:** draw a selector from every stream that meets its requirements (#4281)
- **chsql:** pass an unaliased JSON-strategy column through a Project raw (#4285)
- **promql:** read the classic-histogram window once, answer its over-cap stage with a 422 (#4189)
- **traceql:** reject the spanset shapes Tempo's grammar rejects at parse (#4180)
- **traceql:** read the RangeWindow's span in metrics recursive spans scans (#4187)
- **chclient:** hold unattributed canary verdicts behind a per-request HTTP balancer (#4182)
- **logql:** end a pattern at its first invalid UTF-8 sequence, as Loki does (#4177)
- **parser:** rewrite helpers sharing upstream statement sequences; abstract the copy scan (#4169)
- **promql:** answer histogram_quantile over avg/max/min/last_over_time buckets (#4157)
- **ci:** check out the workflow's own commit in the merge-queue requeue jobs (#4176)
- **chclient:** remember capability canary verdicts per server across fleet probes (#4149)
- **parser:** rewrite LogQL and TraceQL helpers from grammar and observed behaviour (#4138)
- **promql:** bound the instant classic-histogram window stage (#4129)
- **traceql:** evaluate metrics after a spanset-aggregate filter over its spans (#4114)
- **chclient:** hold a load-balanced fleet at its oldest replica's build (#4110)
- **ci:** match agpl-clean's go subcommands through one named pattern (#4109)

### Performance

- **chsql:** emit the classic quantile without an output boundary (#4530)
- **engine:** aggregate the classic-bucket stale-marker layout two-level on 26.3 to 26.7 (#4527)
- **chsql:** guard the classic quantile's empty ladder on observations alone (#4521)
- **chsql:** drain a bounded search through a scalar of its chosen traces (#4517)
- **logql:** run a level filter beside a stored-label filter at the scan (#4510)
- **logql:** run a level filter ahead of a later line filter without the WHERE-order fact (#4491)
- **tempo:** fold a search ending in by() or coalesce() into one per-trace aggregate (#4485)
- **logql:** filter on the normalised level unless WHERE order holds (#4480)
- **chsql:** test a search drain's chosen traces in the scan's PREWHERE (#4468)
- **traceql:** bound a search ending in a bare by() to the newest traces (#4460)
- **logql:** compute a log query's detected level above the limit again (#4437)
- **traceql:** group only the limited traces' spans in a search ending in coalesce() (#4435)
- **logql:** define each parser stage's labels map once per side of a log query's limit (#4301)
- **logql:** compute each per-row value of a range aggregation once (#4166)
- **tempo:** withhold the DISTINCT spill threshold only from harmed tag shapes (#4144)

### CI

- **e2e:** queue-coalesce main-push runs like coverage (#4305)
- **strict-scan:** run the classic-histogram ceiling tests in their own ch-server-safety shard (#4185)
- requeue a merge-queue entry dequeued for an interrupted check (#4147)
- **lint:** install golangci-lint once per job so the untagged pass cannot race it (#4145)

### Documentation

- **adopters:** add Formance (#4278)
- **semantic:** state contract text and the semantic-mutate comment as current (#4127)
- replace the personal contact address with project addresses (#4106)

## [v1.24.0] — 2026-11-14

### BREAKING

- **promql:** merge classic buckets by sort-and-split and bound the merge per query (#4081)
  - `CERBERUS_PROMQL_CLASSIC_BUCKET_MERGE_MAX_COST_UNITS` is retired and ignored. A deployment that still sets it starts and logs one startup warning. Remove it, and set `CERBERUS_PROMQL_CLASSIC_BUCKET_MERGE_MAX_ENTRIES` to an entry count only when the default does not fit; a value of the retired variable is not an entry count.
  - Unset, the ceiling is derived from `CERBERUS_CH_QUERY_MAX_MEMORY`: `2982616` entries at the 1 GiB default, scaling linearly with the cap (#4098). A query past it is refused with HTTP 422.

### Known issues

- The quickstart's `grafana` profile installs the catalogue Metrics Drilldown 2.5.1, which lacks the group-by guard in `deploy/grafana/metrics-drilldown.patch`: when label discovery is slow, opening a metric's Breakdown tab can send a query with an empty label matcher that fails with HTTP 400 (#3762). Moving to a plugin release that carries the guard is tracked in #4082.

### Fixed

- v1.24.0 release audit fixes (#4098)
- **promql:** merge classic buckets by sort-and-split and bound the merge per query (#4081)
- **ci:** read the deferral gates' file set from git; drop redundant .gitkeep (#4063)
- **chclient:** recover from a rolled-back ClickHouse node rejecting a version-gated name (#4060)
- **engine:** withhold native-histogram enable_analyzer=0 stamp on ClickHouse 26.8+ (#4052)
- **engine:** disable 26.8 adaptive aggregator on histogram sample windows (#4033)
- **traceql:** join per-trace value for trace-scoped vs span-operand comparisons (#4028)
- **chopt:** gate ClickHouse wrong-result defects per query shape (#4016)
- **traceql:** drop attribute-less steps from *_over_time metrics (#4010)
- **tempo:** return status message, span events and links on trace-by-id (#4007)

### Performance

- **api:** stamp the engine's spill thresholds on engine-bypassing statements (#4064)
- **chsql:** render literal-set regex label matchers as IN instead of match() (#4058)
- **prom:** serve histogram base-name enumeration from projection when window ends now (#4047)
- **traceql:** aggregate root-scoped intrinsics over root spans only (#4013)
- **engine:** stamp max_bytes_before_external_distinct on ClickHouse 26.9+ (#4015)

### CI

- cap and retry every Ubicloud checkout so a stalled connect fails and reruns (#4077)
- **chdb:** balance the promql roundtrip legs by measured test weight (#4062)
- never cancel a Mergify merge-queue draft's runs (#4070)
- abort a stalled git fetch so actions/checkout retries it (#4065)
- **strict-scan:** run the real-ClickHouse steps on five parallel shards (#4025)
- **chdb:** make the heaviest internal/promql chDB tests self-shard (#4011)

### Documentation

- add an adopters list (#4050)
- **governance:** add maintainers, governance, roadmap and DCO sign-off (#4018)

## [v1.23.1] — 2026-10-24

### Fixed

- **engine:** keep the legacy-analyzer stamp on unwired settings rules (#3992)
- **engine:** stop stamping enable_analyzer=0 on ClickHouse 26.9+ (#3989)

### CI

- **chdb:** split roundtrip (promql) across six runners (#4002)
- **chdb:** drop probe-promql, which roundtrip (promql) already covers (#3999)
- keep script-suite workflow commands from surfacing as annotations (#3990)

## [v1.23.0] — 2026-10-23

### Added

- **schema:** provision metrics tables with nanosecond or second timestamps (#3946)
- **preflight:** detect DateTime metrics timestamps and render PromQL for them (#3943)
- **promql:** answer @ pins outside the int64-nanosecond range (#3890)

### Fixed

- **e2e:** import containerd-store images for the k3d node's exact platform (#3976)
- **chsql:** keep the canonical series key readable after a GROUP BY spill (#3973)
- **release:** write the cask quarantine hook as goreleaser install_steps (#3974)
- **chplan:** surface plural quantile group keys to plan walkers (#3970)
- **chsql:** let ClickHouse place PREWHERE where it measured better (fixes #3955) (#3958)
- **ci:** make step-output and env writes injection-safe (#3956)
- split verify cutover in the column zone and rank PREWHERE by deployed sort key (#3954)
- **chclient:** confirm a server-aborted dispatch is gone before releasing capacity (#3950)
- **schema:** accept every DateTime metrics timestamp and re-resolve all schema strategies (#3949)
- **ci:** restore the seeder coverage floor and label epic issues (#3944)
- **compat:** serve the loki corpus index from the object store only (#3940)
- **promql:** extrapolate histogram rate to the edges of a window cut at the storage edge (#3937)
- pre-release audit fixes for v1.23.0 (#3932)
- **chserver:** hold the query at its observed entry until the request deadline (#3929)
- **ci:** set Go up through the hardened action in the tempo compat lane (#3924)
- **compat:** align the promql parser, oracle and reference server on v3.15.0 (#3923)
- **promql:** fold bare start() and end() to the request's bounds (#3922)
- **promql:** fold step() and range() per request, reject sub-ms subquery steps (#3917)
- **promql:** answer ranges and subqueries whose step outspans the range (#3919)
- **promql:** answer subqueries reaching past the DateTime64 range (#3909)
- **spec:** fail a parity seed reader whose reference query errors (#3912)
- **testsql:** unquote backtick-quoted names in SeedTableColumns (#3904)
- **chsql:** count and place grid anchors exactly past 292 years (#3903)
- **promql:** keep a subquery's widened span representable past 292y (#3899)
- **promql:** lower mixed-or select fns inside a nested subquery (#3897)
- **promql:** shift nested-subquery and request-pin regions out of range (#3898)
- **promql:** pre-1970 histogram ts_of_last and time()/timestamp() precision (#3891)
- **promql:** evaluate nodes below a subquery in their own context (#3889)
- **promql:** forecast predict_linear from the evaluation instant (#3887)
- **promql:** extrapolate rate past the stored range to Prometheus's edges (#3885)
- **promql:** answer @ pins and grids outside DateTime64(9) in SQL (#3874)
- **promql:** compare exemplar window bounds before 1900 exactly (#3868)
- **promql:** compare metadata window bounds before 1900 exactly (#3865)
- **promql:** compute date functions exactly over the full int64 range (#3854)
- **promql:** give a float-narrowed mixed relation its float schema as an operand (#3861)
- **promql:** keep every emitted instant inside ClickHouse's DateTime64(9) range (#3858)
- **promql:** lower a wrapper over a mixed or as a set-op operand (#3852)
- **hooks:** require lefthook's git hooks only in a repository that uses lefthook (#3850)
- **promql:** answer queries outside the evaluation domain as Prometheus does (#3840)
- **ci:** restore the newest per-mutant cache entry whose producing run verifies (#3831)
- **promql:** lower an or between a mixed operand and a histogram operand (#3827)
- **chclient:** disable hedged requests so the replica pin holds (#3813)
- **chsql:** drop the unreachable nil-seed fallback in the compare emitter (#3816)
- **chdbsession:** pin the embedded ClickHouse server timezone to UTC (#3810)
- **goldens:** regenerate the query_exemplars fixtures in the promql shard (#3807)
- **chserver:** re-arm the request deadline until it lands inside the call (#3809)
- **ci:** make the GHCR copies the source of record for the retained MinIO images (#3805)
- **chsql:** pin time-bound literals to UTC whatever the ClickHouse server timezone (#3796)
- **chserver:** judge array_fold cancellation by loop executions on a warmed server (#3799)
- **logql:** anchor instant range aggregations at the request time (#3786)
- **hooks:** read the hook payload as a stream so a guard cannot fail open (#3798)
- **prom:** answer query_exemplars for any expression, not only a bare selector (#3790)
- **chdb:** repair Parquet output after a rejected query (#3761) (#3771)

### Performance

- **engine:** plan plural native quantiles under the native-histogram analyzer fix (#3966)
- **chsql:** bind native quantile helpers as aliases, not lambdas (#3961)
- **engine:** read each table's deployed sort key and snapshot strategies once per request (#3953)
- **chplan:** divide span helpers in int64 when the span fits a Duration (#3914)

### CI

- **perf:** run perf-nightly sentinels on ClickHouse 24.8, 25.9 and 26.6 (#3972)
- **deps:** open a pull request when a tsouza fork carries a newer tag (#3936)
- **merge-queue:** lint each batch member's squash subject on a merge-queue draft (#3848)
- **merge-queue:** re-apply the queue label after a push to a queued pull request (#3846)
- **merge-queue:** queue labelled pull requests in batches of five (#3837)
- **merge-queue:** judge a merge-queue draft by the descriptions of its batch (#3836)
- **update-golden:** stop the parity predecessor asserting manual classification (#3835)
- **merge-queue:** queue pull requests through Mergify with in-place checks (#3834)
- **mutation:** pin the gremlins fork that splits --cache-env-ignore on commas (#3829)
- **ruleset:** require ch-server-safety on main and in the release preflight (#3820)
- **strict-scan:** shard ch-server-safety per cancellation build (#3814)
- **mutation:** pin the cover-gap and verdict-cache gremlins fork (#3817)
- **chdb:** run the probe lane on an 8-vCPU Ubicloud runner (#3797)
- run the self-hosted jobs on Ubicloud runners (#3794)

### Documentation

- **operations:** run the release perf regression gate per shard (#3938)
- **readme:** serve the DeepWiki badge from shields.io (#3905)
- **chclient:** state that the distributed-read pins cannot be overridden (#3822)
- **compat:** make the frozen v3.7.0 loki-bench snapshot the LogQL corpus of record (#3806)
- repair dead external links and stop counting bot challenges (#3793)

## [v1.22.0] — 2026-09-27

### Added

- **observability:** reconcile query actuals across rotated and replica query logs (#3670)
- **telemetry:** add metrics endpoint and signal controls (#3623)

### Fixed

- **promql:** re-lower a computed phi when the native bucket-rates path takes over (#3755)
- **promql:** key a classic histogram_quantile's computed phi on the row it lands in (#3753)
- **chserver:** widen cancellation calibration margin under CPU contention (#3748)
- **testsql:** exclude lambda parameters from fanout self-sufficiency check (#3734)
- **chsql:** hoist large repeated subplans into CTEs to shrink SQL (#3744)
- **chsql:** resolve matchesEmpty name collision breaking main's build (#3742)
- **chserver:** measure siblings' real time-to-call instead of extrapolating (#3738)
- **query:** read invalid UTF-8 in emitted regex shapes as Go's regexp does (#3705)
- **chsql:** never emit an every-match regex function with a nullable pattern (#3726)
- **docs:** preserve probe backslashes and gate coverage.md freshness (#3724)
- **ci:** set up Node unconditionally in setup-commitlint (#3722)
- **ci:** stop nightly coverage schedule from overlapping a main-push run (#3725)
- **logql:** reject duration literals past int64 nanosecond range (#3721)
- **promql:** honour stale markers on date-component subquery paths (#3723)
- **ci:** skip the shared Go cache in agpl-clean (#3728)
- **ci:** keep a heavy runner free for required jobs and cache commitlint (#3707)
- **promql:** honour stale markers on histogram paths and the downsample tier (#3701)
- **test:** cancel chserver probes only once the query is inside its call (#3700)
- **ci:** fan internal/api/prom's chDB suite out across processes (#3704)
- **actuals:** observe HTTP dispatches and routed requests once from the query log (#3690)
- **logql:** compute duration() seconds with Go's integer arithmetic (#3687)
- **chopt:** resolve optimizations against the lowest build across the fleet (#3688)
- **promql:** apply a subquery instant-transform after the stale-marker window (#3684)
- **chsql:** rank NaN lowest in the fan-out duplicate-timestamp tie-break (#3683)
- **promql:** stop label_replace splicing text around an early-closed anchor (#3682)
- **ci:** resolve the go binary explicitly instead of trusting inherited PATH (#3681)
- **ci:** route coverage.yml's heavy matrix jobs to the cerberus-heavy pool (#3679)
- **test:** accept both cancellation outcomes for routed_siblings on a build with a gap (#3676)
- **promql:** read the OTel NoRecordedValue flag as a Prometheus stale marker (#3656)
- **ci:** route check-test/check-build/lint to a dedicated heavy runner pool (#3678)
- **chsql:** reconcile native time-series tests with the 26.7/26.8 boundaries (#3650)
- **chopt:** gate condition cache and bound cancellation on real-server evidence (#3652)
- **helm:** define the ClickHouse 26.7/26.8 upgrade compatibility contract (#3651)
- **promql:** bound classic histogram quantile queries (#3643)
- **chsql:** bound native histogram dashboard memory (#3641)
- **release:** sync maintenance changelog to main (#3639)
- **ci:** partition complete instrumented coverage test inventory (#3637)
- **ci:** preserve staged images across maintenance release commits (#3635)
- **schema:** enable experimental aggregates for downsample DDL (#3634)
- **schema:** avoid duplicate body text index (#3622)

### Performance

- **promql:** bind repeated native histogram window/merge subexpressions once (#3694)
- **chsql:** cut native histogram quantile planning depth (#3665)
- **query:** verify ClickHouse 26.7 regex compilation on emitted shapes (#3667)

### Changed

- apply go 1.26 go fix modernizers and gate the fixed point in CI (#3685)

### CI

- **mutation:** cache leg verdicts by a content key of their dependency closure (#3709)
- pull the _pull-retry image list through a bounded concurrent pool (#3714)
- port scripts/ step logic to .github/scripts and guard against its return (#3698)
- route Docker-free heavy jobs to self-hosted cerberus runners (#3672)
- **dependabot:** push nested-module tidy fixups from a scheduled run (#3661)
- **dependabot:** shorten over-long dependabot PR titles to fit landing subject (#3658)

### Documentation

- **chserver:** stop claiming a disproven interrupted-call margin as fact (#3752)

## [v1.21.1] — 2026-09-20

### Fixed

- **ci:** partition complete instrumented coverage test inventory
- **ci:** preserve staged images across maintenance release commits
- **schema:** enable experimental aggregates for downsample DDL (#3634)
- **schema:** avoid duplicate body text index (#3622)

## [v1.21.0] — 2026-09-20

### BREAKING

- **telemetry:** remove the legacy cerberus_queries_duration_seconds instrument (#3583)

### Added

- **telemetry:** remove the legacy cerberus_queries_duration_seconds instrument (#3583)
- **test:** report bounded semantic-mutant escape and detector blind spots (#3534)
- **test:** execute contract-linked semantic mutants in isolation (#3517)
- **test:** route semantic counterexamples to their real replay tests (#3516)
- **test:** register verified historical semantic counterexamples (#3498)
- **test:** attach revision-bound execution observations to semantic coverage (#3496)
- **test:** explain patch impact using the existing dependency closure (#3494)
- **test:** generate semantic evidence coverage and assurance deficits (#3491)
- **test:** map lifecycle, real-substrate, performance and migration verifier limits (#3492)
- **test:** register LogQL pipeline contracts and correlated oracle evidence (#3488)
- **test:** register TraceQL structural contracts and transport-specific assurance (#3487)
- **test:** register cross-head admission and failure isolation contracts (#3486)
- **test:** register PromQL contracts and oracle authority (#3483)
- **test:** register universal pipeline and filtering obligations (#3484)
- **test:** model semantic outcomes separately from verifier execution failures (#3477)
- **test:** register the ARCH contract family for CLAUDE.md's mixed invariants (#3480)
- **test:** resolve semantic evidence against existing shapes and parity inventories (#3476)
- **test:** bind verifier policy to the existing CI lane registry (#3474)
- **test:** define and validate the semantic contract metadata model (#3473)
- **promql:** fold an aggregation over an exp-histogram or-subquery (#3275)
- **helm:** expose ClickHouse's Prometheus endpoint on the bundled StatefulSet (#3194)
- **telemetry:** collect cerberus_queries_duration_seconds as a native histogram (#3171)
- **loki:** make /patterns' volume floor configurable (#3164)

### Fixed

- **ci:** extend chdb coverage headroom (#3620)
- **ci:** cache chdb in perf profile lane (#3619)
- **ci:** stabilize chdb cache and scaling guard (#3618)
- **ci:** rebalance chdb profiling shards (#3617)
- **e2e:** increase datashard memory headroom and retain failure evidence (#3616)
- **chsql:** preserve fused subqueries through role projects (#3612)
- **e2e:** avoid query log collector distributed join (#3610)
- **e2e:** include exceptional query log parents (#3606)
- **e2e:** attribute datashard OOMs to Cerberus (#3605)
- **ci:** isolate datashard OOM checks and stabilize absence fixture (#3604)
- **e2e:** synchronize distributed seed inserts (#3603)
- **compat:** disable optional Tempo metrics exemplars (#3602)
- **e2e:** batch route memo seed backfill (#3601)
- **promql:** admit mixed or beside histogram vectors (#3598)
- **promql:** admit scalar-typed operands over mixed or (#3597)
- **ci:** read live pull request metadata (#3599)
- **promql:** lower nested mixed plans through the scale, unary and vector-join folds (#3588)
- **engine,chsql:** apportion route-B fan-out ceilings to the shard memory share (#3592)
- **ci:** import k3d images via the node's ctr on a containerd-image-store Docker host (#3595)
- **ci:** compute the golden-update changed-file set from the merge-base, never a tip (#3594)
- **schema:** fan the Replicated CREATE DATABASE out ON CLUSTER so every replica attaches it (#3587)
- correct the wrong-answer, gate and doc defects found across the tree since #3180 (#3575)
- **ci:** post update-golden-guard's verdict as a check-run, not a commit status (#3582)
- **config:** reject unknown cerberus.yaml keys; feed out-of-loader knobs from the file (#3576)
- **chsql:** parenthesize fixed-accumulator counter-delta; widen floor compat timeout (#3560)
- **promql:** bound merge width for binop and sumMap histogram merges (#3561)
- **promql:** downscale native-histogram merges to bound their width (#3559)
- **engine:** stamp exp-histogram analyzer/two-level fix on value-fn range fan-outs (#3557)
- **chsql:** stop resolving RangeBucketFanout's GROUP BY key by alias (#3553)
- **test:** generalize the tempo exemption-liveness non-canonical-shape check (#3554)
- **chsql:** anchor RangeBucketFanout/RangeLWR's query_range grid at Start (#3550)
- **chsql:** restore schema-on-Node compatibility for compare/subquery/set-intersect (#3548)
- **ci:** make update-golden-guard fail fast instead of busy-polling (#3539)
- **test:** rework linked_issue around resolved disposition, not declared (#3537)
- **ci:** forbid a non-synthetic mutant record from declaring a bare survived (#3532)
- **ci:** install libchdb.so before check-build's semantic-mutate step (#3530)
- **chsql:** bound RangeBucketFanout's collapse by fold cost, not group count (#3523)
- **ci:** correct compat-execution-report's fan-out unsoundness and gaps (#3525)
- **e2e,telemetry:** floor the P95-latency panel's query interval at 1m (#3515)
- **optimizer:** iterate the heuristic fold with the rule that re-arms it (#3512)
- **ci:** stop treating gate=skipped as a compatibility-head failure (#3504)
- **logql,spec:** resolve coverage-chdb RangeWindow and parity-liveness gaps (#3482)
- **test:** point semantic example bindings at real TXTAR fixtures (#3479)
- **api/reqctx:** exercise the negative-duration branch with an unsuffixed value (#3478)
- **chsql,engine:** bound RangeBucketFanout's collapse group count (#3471)
- **e2e:** derive the reseed-stability row-count bound from each family's own staleMargin (#3472)
- **promql:** bound scalar window subquery scans (#3383)
- **promql:** preserve scalar negative zero (#3381)
- **promql:** match set unions on metric names (#3382)
- **test:** decode arbitrary map projection aliases (#3380)
- **traceql:** close chdb session before race exit (#3378)
- **traceql:** coerce unscoped numeric aggregates (#3375)
- **ci:** retain failed golden regeneration patches (#3370)
- **promql:** preserve nested mixed selector kinds (#3356)
- **promql:** serialize mixed count_values samples by kind (#3355)
- **ci:** serialize parity ledger regeneration (#3324)
- **promql:** preserve mixed group semantics in nested sum and avg (#3318)
- **promql:** retain mixed samples through nested timestamp (#3319)
- **promql:** narrow nested mixed inputs before float aggregation (#3313)
- **promql:** narrow nested mixed sorts and preserve float proofs (#3311)
- **promql:** narrow mixed rows before scalar comparison filters (#3303)
- **promql:** narrow mixed samples before computed clamp bounds (#3300)
- **promql:** preserve label rewrites over name-dropped windows (#3295)
- **promql:** classify guard failures from exception messages only (#3291)
- **promql:** preserve IEEE-754 scalar division semantics (#3288)
- **testsql:** ignore leading comment parentheses in seed column catalog (#3286)
- **promql:** align spec oracle with shipping Prometheus behavior
- **promql,chsql:** give the exp-histogram fold family a series identity (#3262)
- **traceql:** preserve the scoped spelling of intrinsics with a bare twin (#3272)
- **traceql:** reject `<x> = nil` at validation, the stage the reference does (#3269)
- **optcorpus,chsql:** replicate the router corpus on a classic ON CLUSTER cluster (#3256)
- **loki,promql:** group on the identity the answer is served under (#3255)
- **optcorpus,perf:** correct the release-gate discriminator and pin the config wiring (#3254)
- **optcorpus,perf:** replicate the router corpus; tell a ratified change from a regression (#3249)
- **loki,traceql:** cut /index/volume on the served names; record the childCount decision (#3245)
- **optcorpus:** create the router corpus table ON CLUSTER (#3243)
- **promql,loki:** answer two compat wrong-answer bugs as the reference engines do (#3236)
- **loki,promql:** answer two compat wrong-answer bugs as the reference engines do (#3231)
- **promql:** build the exp-histogram reset mask without per-target array captures (#3235)
- close the remaining reference-engine divergences across all three heads (#3230)
- **chsql:** stop emitStructuralJoin mutating the plan it was handed (#3223)
- **routerrules:** give the benchmark corpus the shape production records (#3219)
- **promql,logql,traceql:** answer eleven wire divergences as the reference engines do (#3214)
- **traceql:** an unscoped attribute read is not a numeric expression (#3203)
- **routerrules:** make the calibration corpora match what production produces (#3205)
- **engine,telemetry:** give route B route A's bounds, settings and observability (#3201)
- **ci,test:** close the gate scope holes across three CI-gate issues (#3198)
- **helm:** give remote_servers a cross-node inter-server secret (#3191)
- **ci,test:** make checks that examined nothing fail (#3192)
- **audit:** apply the whole-tree ACPR findings (#3180)
- **helm:** require zookeeperPath at chart-render time when schema.replicated is enabled (#3179)
- **telemetry,ci:** rename exp-hist metric for routing, calibrate datashard memory diagnostics (#3174)
- **prom:** collapse the attrs-arm label-values scan under an explicit window too (#3173)
- **prom:** collapse label-values resource-arm scan to one per table (#3169)
- **release:** remove Homebrew formula-to-cask migration entirely (#3163)
- **e2e:** wait for clean inter-node health before the affinity burst (#3162)

### Performance

- **promql:** bound an exp-histogram window's samples-per-series-per-window (#3268)
- **engine:** stamp group_by_two_level_threshold_bytes on exp-histogram windows (#3251)
- **promql:** hand each reset-mask pair its own bucket ladders as arguments (#3248)
- **promql:** fold exp-histogram rate() ladders per row; DRY the two %g renderers (#3238)
- **promql:** fold exp-histogram rate/increase buckets in closed form (#3200)

### Changed

- **semantic:** region-pin mutant patches; drop pilot lane, ledger and adapter (#3593)
- **chsql:** resolve column roles through one chplan resolver (#3586)
- **test:** give TraceQL property datasets a typed trace model (#3497)
- **chplan:** model nested range-window timestamp ownership (#3418)
- **chplan:** resolve range input timestamp role (#3406)
- **chsql:** resolve input-only columns from child schemas (#3388)
- **chplan:** resolve search limit inputs from child schema (#3417)
- **chplan:** resolve native matrix inputs by role (#3413)
- **chsql:** resolve quantile payload roles (#3397)
- **chplan:** resolve range temporality role (#3401)
- **chplan:** resolve set-op identities from child schemas (#3415)
- **chplan:** split nested-set input identities (#3420)
- **chplan:** resolve RangeLWR child roles (#3393)
- **chplan:** resolve native instant value role (#3411)
- **logql:** resolve sample shape from schema roles (#3385)
- **chplan:** model nested metrics timestamp ownership (#3407)
- **chplan:** derive stale-resample input columns (#3399)
- **chplan:** resolve native bucket-grid child columns (#3395)
- **chplan:** model compare timestamp ownership (#3409)
- **chplan:** resolve second-stage value role (#3391)
- **chplan:** identify histogram schema fields (#3377)
- **chplan:** complete compositional row schema migration (#3363)
- **promql:** separate mixed payload from float proof (#3359)
- **promql:** execute selector mixed policies (#3358)
- **promql:** share count group aggregation kernel (#3325)
- **promql:** share date projection kernel (#3322)
- **promql:** execute shared scalar comparison policy (#3321)
- **promql:** preserve mixed sort-by-label inputs through shared policy (#3320)
- **promql:** execute float-only scalar operand policy (#3317)
- **promql:** share ordinary sort operand policy and ordering (#3316)
- **promql:** validate public payload before sample forwarding (#3314)
- **promql:** share scalar arithmetic value projection (#3315)
- **promql:** share label rewriting across admitted sample inputs (#3310)
- **promql:** share math kernels across admitted sample inputs (#3307)
- **promql:** gate mixed operand admission by family (#3304)
- **promql:** share role-driven sample forwarders (#3298)
- **chplan:** derive physical row schemas for every plan operator (#3283)
- pin the unpinned mirrors, and seed every emitter from its context (#3199)
- **ci:** promote the datashard inter-node health poll to a shared helper (#3177)

### CI

- **semantic:** wire the execution adapter into real property/compat runs (#3506)
- **semantic:** gate forbid-skip through just and enroll the lane registry (#3493)
- require core mutation checks on pull requests (#3389)
- **mutation:** print the source every surviving mutant actually ran (#3220)

### Documentation

- **chopt:** author effect notes for the thirteen registry features without prose (#3584)
- **ci:** correct stale corpus-composition comments in semantic-mutation-corpus (#3536)
- **test:** refresh contracts.json blind_spots stale after #3444's generator (#3531)
- **test:** generate a compact semantic guide for developers and agents (#3501)
- **scripts:** document the semantic-conformance script family in README (#3505)
- **ci:** correct update-golden-guard's claimed merge-gate requiredness (#3502)
- fix workload scheduling anchors (#3374)
- split docs/ by what-vs-background where the split earns its keep (#3278)
- **promql:** point the doubly-nested fanout deferral at its own issue (#3242)
- **chopt:** state the tag-group label-op conclusion instead of citing a tracker (#3217)
- make the documented behaviour true, and fix the code where the doc was right (#3196)
- **engine:** route-B sharding gives zero relief for groups-dominated RBGN rejections (#3166)
- **operations:** fix two dead ClickHouse settings-reference links (#3161)
- **release:** document the verified Homebrew migration workaround (#3160)

## [v1.20.0] — 2026-09-07

### BREAKING

- **helm:** hot-only and hot/cold storage tiering for bundled clickhouse (new default: hot/cold) (#3076)

### Added

- **perf:** gate releases on regressions against the last shipped version (#3151)
- **config:** gate multi-shard Distributed mode behind CERBERUS_EXPERIMENTAL_DISTRIBUTED_MODE (#3142)
- **chclient,docs:** verify ClickHouse Distributed settings and extend error taxonomy (#3078) (#3088)
- **schema,helm:** ClickHouse data-shard topology via Distributed tables (#3087)
- **solver:** bound aggregate ClickHouse data-shard fan-out in admission control (#3084)
- **helm:** hot-only and hot/cold storage tiering for bundled clickhouse (new default: hot/cold) (#3076)
- **traceql:** thread JSON attribute strategy through full-map ops and discovery endpoints (#3073)
- **logql:** thread JSON attribute strategy through full-map ops and discovery endpoints (#3071)
- **traceql:** thread JSON-typed attribute strategy through traces queries (#3066)
- **chsql:** thread attribute-access strategy for JSON-typed logs columns (#3064)
- **schema:** retire the legacy idx_lower_body tokenbf index (#3060)
- **promql:** extend sorted-slab over_time shape and close arraySlice probe (#3053)
- **promql:** wire timeSeriesThrowDuplicateSeriesIf into duplicate-labelset guard (#3052)
- **promql:** widen exp-histogram sumMap merge to range/query_range mode (#3032)
- **promql:** multi-group exp-histogram sumMap merge via WindowExpr pre-pass (#3028)
- **logql:** push Loki's limit into SQL for pipelines proven Go-filter-free (#3009)
- **tempo:** widen the tag catalog to event/link scopes (#2850) (#3011)
- **perf:** wire chopt SettingsRules into the perf-sentinel corpora + a 26.4+ join_spill tier (#2908)
- **chsql:** adopt timeSeriesGroupArrayIf for the split-window groupArrayIf sites (#2862) (#2890)
- **promql:** compose ts_grid_vector_agg with the rate/increase temporality union (#2887)
- **chplan,chsql:** add windowed-aggregate Expr primitive (#2889)
- **chopt,promql,chsql:** group the instant-mode duplicate-labelset guard by UInt64 tag-group id (#2750 grouping-keys slice) (#2881)
- **chsql:** extend fixed-accumulator rate/increase to temporality-bearing counters (#2885)
- **promql:** extend exp-histogram sumMap merge eligibility to avg() (#2866) (#2882)
- **preflight:** tolerate JSON-typed attribute maps on logs/traces at boot (#2879)
- **schema:** type http.status_code materialized column as Nullable(Int32) (#2869) (#2877)
- **tempo:** route auto-scope tag_values to materialized attr columns (#2874)
- **chsql:** swap fan-out window assembly for native timeSeriesGroupArray (#2871)
- **schema,chsql,traceql,tempo:** materialized span/resource attribute columns for traces (#2776) (#2872)
- **tempo:** push structural two-phase trace-id sets as external tables (#2783) (#2868)
- **promql,schema,downsampletier:** route last_over_time() gauges onto the downsample tier (#2867)
- **promql:** rows-independent budget guard for the exp-histogram sumMap merge (#2864)
- **promql,chsql:** merge multiple buckets in the downsample tier (#2857) (#2863)
- **promql:** add operator opt-in downsampled long-range tier (#2751) (#2860)
- **api:** emit .keys subcolumn for label/tag key enumeration (#2775) (#2861)
- **actuals,chclient,engine,solver:** query-actuals drift detection (#2789) (#2854)
- **chplan,chsql,promql:** -ForEach vector aggregation collapse (#2763) (#2856)
- **schema:** operator opt-in column TTL for logs Body and traces Events/Links (#2855)
- **tempo:** refreshable-MV tag catalog for /search/tags and tag-values (#2851)
- **chclient,engine,config,cmd:** opt-in ClickHouse workload-scheduling tag (#2785) (#2848)
- **loki:** refreshable-MV catalog for /detected_labels (#2770) (#2846)
- **promql,chplan,chsql:** native instant-mode grid for rate/changes/resets/deriv/predict_linear (#2845)
- **schema,chsql,chopt:** adopt GA text index for LogQL Body line filters (#2842)
- **engine,chclient,solver,chopt:** bounded cardinality pre-probe for routing (#2788) (#2841)
- **promql:** linearize single-group exp-histogram SUM merge via sumMap (#2835)
- **solver:** advisory EXPLAIN ESTIMATE pre-flight for K clamping and priors (#2836)
- **chsql,chopt,engine:** delete dead late_mat.go, adopt lazy materialization (#2830)
- **schema,chopt,engine:** add proj_trace_id lookup projection (#2831)
- **promql:** linearize classic-bucket SUM merge via sumMap (#2826)
- **chclient,api/info,docs:** S3 remote-fs read tuning audit + filesystem cache observability (#2828)
- **chopt,engine:** gate the ClickHouse query result cache on closed windows (#2824)
- **schema:** curate benchmarked column compression codecs (#2823)
- **chsql,chplan,chopt,promql:** fuse argMax+max into argAndMax (#2764) (#2821)
- **engine,chopt:** stamp max_bytes_before_external_join guardrail (join_spill) (#2819)
- **promql,chopt:** lower last_over_time() natively via ts_grid_last_over_time (#2813)
- **chsql,promql,chopt:** sorted-slab sum_over_time/avg_over_time (#2761) (#2805)
- **schema:** add curated column statistics DDL for PREWHERE/join ordering (#2811)
- **promql,chopt:** lower irate()/idelta() natively via ts_grid_irate/ts_grid_idelta (#2806)
- **chsql,promql,chopt:** fixed-accumulator rate/increase/delta (#2760) (#2801)
- **promql:** lower delta() natively via ts_grid_delta (#2800)
- **schema:** opt-in bucketed Map serialization for new logs/traces tables (#2799)
- **chsql:** adopt quantilePrometheusHistogram for the classic quantile rank walk (#2795)
- **promql:** lower increase() natively via ts_grid_increase (#2792)
- **chsql,promql,chopt:** lagInFrame annotation for changes/resets/irate/idelta (#2793)

### Fixed

- **audit:** apply the v1.20.0 release audit findings (#3145)
- **chsql:** render IN/NOT IN as GLOBAL whenever the subquery scans a physical table (#3144)
- **helm:** apportion a cluster-wide DataShardFanoutCap across cerberus replicas (#3143)
- **ci:** make Playwright chromium apt cache survive unprivileged restore (#3139)
- **e2e:** scope datashard fanout point-2 to Select-only, add datashard_only dispatch scope (#3138)
- **chclient:** kill in-flight statement before releasing fanout gate on cancel (#3137)
- **chclient:** move data-shard fanout gate from solver Executor to chclient dispatch (#3132)
- **ci:** match FQDN hostnames in datashard replica-affinity verify (#3133)
- **e2e/seed:** resolve stale-row DELETE cutoff client-side to avoid nondeterminism (#3124) (#3130)
- **test:** recognize @# as a comment start in tagged-test-enrollment lexer (#3129)
- **ci:** measure e2e-datashard-verify's per-trace kEff by peak concurrency (#3127)
- **e2e:** gate mode-toggle readiness check on the pod actually rolling (#3125)
- **chclient:** apportion route A's max_memory_usage by DataShardCount (#3122) (#3123)
- **promql:** render resultType scalar for top-level scalar()/time() (#3121)
- **chclient:** pin distributed_product_mode=global to unblock self-joins over Distributed (#3120)
- **chclient:** pin load_balancing=first_or_random to close cross-shard replica affinity gap (#3117)
- **helm,docs:** correct moveFactor/tierAfter conflation and a stale doc cross-reference (#3083)
- **promql:** route sub-second Step/Range/Offset off the ts_grid_resample native path (#3070)
- **chsql,docs:** consolidate review-pass fixes for the M5 delta (#3067)
- **logql:** don't push the log-line Timestamp LIMIT onto a metric query (#3069)
- **chsql,engine,docs:** consolidate review-pass fixes across the M4 delta (#3057)
- **chsql:** bound quantile_prom_histogram's ARRAY JOIN to a small window (#3056)
- **chsql:** bound sorted_slab_over_time's real per-block memory retention (#3051)
- **engine:** extend the cardinality pre-probe to five carrier kinds and an uncapped horizon (#3049)
- **chopt:** close the untracked optcorpus A/B deferral on two chopt features (#3048)
- **engine:** stop per-rung admission's actuals seed from renewing a stale decline (#3044)
- **chsql:** delete VectorJoin roleOne's redundant StepAligned max(TimeUnix) (#3042)
- **solver:** fold route-B's K per-shard actuals into one observation (#3039)
- **routememo:** wire MagnitudeFor into a corroboration-gated routing decision (#3040)
- **promql:** extend rate()'s instant arm with the temporality union split (#3031)
- **promql:** split irate() into a CUMULATIVE-native/DELTA-fan-out union (#3030)
- **promql:** fold avg/count into the rate/increase temporality-split union (#3029)
- **promql:** compose ts_grid_vector_agg with a Recollapse-bearing native grid (#3026)
- **chplan:** detect the instant rate()/increase() delta-prefix JOIN in HasJoin (#3020)
- **logql:** make the dynamicLabels gate call its shared predicate, not restate it (#3017)
- **tempo:** route instrumentation-scope tag-values off auto-scope fallback (#3012)
- **routememo:** recognize five more join kinds in HasJoin fingerprint (#3008)
- **ci:** refuse a floor the profile never measured, and pin the seed the ledger measures with (#3007)
- **logql,qlcommon:** make a scanner that stops advancing an error, not a memory runaway (#2977)
- **promql:** delete histogram_quantile's invariantly-true zero-window guard (#2970)
- **ci:** bound the memory guard's overshoot by notice latency, not a fitted byte multiple (#2960)
- **chclient:** classify CH errors by scope so statement rejections cannot trip the breaker (#2956)
- **ci:** count a run-phase timeout as a detection, and only a run-phase one (#2947)
- **ci:** stop generating the mutants no compiler accepts, and stop vet judging the rest (#2940)
- **promql:** count a duplicated metric sample row once in five more range functions (#2934)
- **ci:** stop paying every mutation leg for mutants the compiler rejected (#2932)
- **promql:** cumulate each row before the sumMap classic-bucket merge (#2926)
- **chsql:** count a duplicated metric sample row once in the *_over_time family (#2928)
- **ci:** bound a mutant's run, not its compile, and read the verdict from the output (#2929)
- **chsql,chopt:** pin the timeSeries*ToGrid NaN-duplicate survivor, and delete the claims it refutes (#2925)
- **ci:** bound a mutant's memory so a runaway is recorded, not fatal (#2921)
- **perf:** clamp the smoke sentinels' committed ceiling to the absolute one (#2915)
- **ci:** derive lane path attribution from the Go import graph (#2916)
- **spec:** compare parity floats with a derived relative epsilon, not exact equality (#2912)
- **spec:** close the parity-enrolled duplicate-timestamp class and gate a fourth (#2907)
- **ci:** stop scoring a starved mutation runner as a strong test suite (#2911)
- **ci:** scope the perf-sentinel obligation by mechanism, and gate what a green PR misses (#2904)
- **perf:** read nightly sample tuple fields by name, not prefix-collapsing dot access (#2897)
- **chclient:** stop the result cache failing queries ClickHouse declines to cache (#2898)
- **ci:** convert the promql, logql and traceql mutation legs to include_files (#2896)
- **solver:** give downsample-tier RangeWindows a bounded K-clipping signal (#2876)
- **ci:** convert chsql's curated mutation legs to include_files allowlists (#2815)
- **chsql:** use quantileExactInclusive for PromQL/LogQL quantile paths (#2807)
- **chsql:** close phase2-other's real gremlins gaps and reconcile the equivalent-mutant policy (#2742)

### Changed

- **justfile:** extract coverage-chdb recipe to .mjs (needs enrollment-scanner support) (#3135)
- **justfile:** dedupe e2e-datashard-up's image-import loop onto k3d-image-import.mjs (#3134)
- **justfile:** dedupe and complete release-section extraction (#3115)
- **justfile:** extract coverage family + baseline diff-stat helper to .mjs (#3114)
- **justfile:** extract migration-lane logic to .mjs (#3112)
- **justfile:** extract compose-grafana-smoke to .mjs (#3111)
- **justfile,e2e:** dedupe e2e-bwc-up against the e2e-up extraction (#3110)
- **justfile,e2e:** extract e2e-up family logic into .github/scripts/*.mjs (#3108)
- **justfile:** extract chdb-install to .mjs (#3106)
- **justfile:** split into just/*.just via native import (#3102)
- **schema:** unify the tag-catalog scope enumeration DDL and tempo share (#3024)
- **tempo:** add a canonical tag-scope enumeration and completeness ratchets (#3022)
- **chplan:** consolidate join-carrier detection into chplan.HasJoin (#3016)
- **promql:** give the parser options one source the pin asserts against (#2978)
- **logql:** delete six conditions that decide nothing and the token nothing reads (#2980)
- **promql:** state the exp-histogram availability rule once, not at 31 copied sites (#2972)
- **chsql:** delete metricsReducerFrag's unreachable row-counting arms (#2952)

### CI

- **e2e:** diagnose and fix the datashard N=2/N=4 helm-install timeout (#3116)
- **coverage:** raise twenty package floors from the profile fifteen-run evidence selects (#3005)
- stop killing nine main-push lanes mid-flight, and make the tier a partition (#3002)
- **markdownlint:** run one pinned engine locally and in CI so MD060 reproduces (#3004)
- **coverage:** report whether the required context measured, and stop cancelling main's run (#2993)
- derive the update path's lane guard from the profile, not from libchdb.so on disk (#2992)
- judge coverage enrollment in its own job so a new package can get a floor from CI (#2989)
- check a note's prose address and quoted block, not only its backticked citation (#2982)
- **mutation:** derive the lane's harness paths instead of hand-listing them (#2950)
- repoint the release-gate drift lane at the ruleset API and make it able to run (#2939)
- make update-golden-guard report and still guard on a merge queue (#2938)

### Documentation

- multi-shard topology operations guide and terminology sweep (#3104)
- extend invariant 15 to cover Justfile recipe bodies (#3101)
- **chsql:** reconcile WithAttrStrategies comment with Frag()'s real behavior (#3072)
- **chopt:** close M5's batched substrate probe (#2822, #2827, #2837, #2838) all negative (#3061)
- **chsql,chopt:** record the measured-negative verdict on the ts-grid NaN-duplicate gate (#3059)
- **traceql:** correct refuted root-cause claim for #2039 in smoke.txtar (#3058)
- **chopt:** close the ts_tag_groups paying-site search as a permanent negative (#3054)
- **chopt:** keep classic_bucket_merge_summap opt-in on measured parity (#3045)
- **chopt:** pin quantile_prom_histogram's cardinality ceiling from real-CH data (#3043)
- **actuals:** document Tracker's in-memory-only scope as intentional (#3037)
- **just:** give every recipe a real one-line description in `just --list` (#3006)
- **operations:** measure workload-scheduling IO isolation on S3/MinIO (#2847) (#2878)

## [v1.19.0] — 2026-08-30

### Fixed

- **ci:** gate release PRs on CHANGELOG.md staying current with their own commits (#2740)
- **ci:** partition internal/promql's unsharded test suite across roundtrip-promql-shard legs (#2738)
- **ci:** relieve roundtrip-promql-shard's CPU contention and timeout budget
- **chsql:** bound emitted SQL at ClickHouse's own max_query_size (#2734)
- **promql:** answer an outer range fn over the doubly-nested subquery composition (#2732)
- **promql:** thread histogram/mixed shape through doubly-nested subquery composition (#2727)
- **promql:** close further and/unless/or wrapping a mixed-or subquery (#2724) (#2725)
- **promql:** close remaining sum/avg-wrapped mixed-or subquery gaps (#2714, #2715) (#2723)

### Documentation

- **release:** backfill v1.19.0's CHANGELOG/chart annotation for two late fixes
- **promql:** correct widenSubquerySpine's VectorSetOp nesting rationale (#2735)

## [v1.18.1] — 2026-08-29

### Fixed

- **promql:** compose resets/changes over sum/avg-wrapped mixed-or subquery (#2718)
- **solver,engine:** gate the per-rung predictive bypass on observed evidence (#2717)
- **ci:** widen the compat comparer's per-query deadline for the floor lane (#2713)
- **promql:** wire the mixed-or recognizer into absent()/limitk/limit_ratio/unary (#2711)
- **engine:** apportion route-B's RangeBucketGridNative bounds by shard count (#2712)

## [v1.18.0] — 2026-08-28

### Added

- **chaudit:** audit a live deployment against the histogram resource bound (#2691)
- **chsql:** carry the guard's own numbers in its rejection message (#2693)

### Fixed

- **chaudit,solver,ci:** apply the v1.18.0 pre-release audit findings (#2706)
- **routememo:** require corroboration before BothFail, and record why Key fuses group-by (#2701)
- **chopt:** re-probe fast while pinned to the capability floor (#2702)
- **solver,promql:** let the classic-histogram ladder route predictively (#2689)
- **config,chclient,engine:** derive the histogram density bound from the query memory cap (#2686)
- **solver:** let route B time-shard the native classic-histogram ladder (#2683)

### Performance

- **promql:** decide the DELTA arm's peak flag at construction, not by a walk (#2690)

### CI

- **mutation:** gate the timed-out share, which efficacy cannot see (#2703)
- warm nested go modules, and gate that a built module is a warmed one (#2704)
- **mutation:** pin the gremlins per-mutant budget to the declared ceiling (#2698)
- warm the Go module cache through a shared setup-go composite with fetch retry (#2699)

## [v1.17.0] — 2026-08-27

### Added

- **chsql,promql:** make five more resource-bound safety ceilings configurable (#2668)

### Fixed

- **chaos:** recalibrate route-memo-activation's memory cap with real margin (#2669)
- **chsql:** recalibrate RangeBucketGridNative's density axis against real production spill settings (#2666)

### Documentation

- document the solver-tuning env vars, fix two stale doc refs (#2673)
- **config:** document issue #2667's 5 resource-bound env vars (#2672)

## [v1.16.1] — 2026-08-26

### Fixed

- **chaos:** widen route-memo-activation's detection deadline to 180s (#2660)
- **chaos:** fix route-memo probe metric description and gate the decline dump (#2659)
- **routememo:** give the chaos lane's route-memo-activation scenario real historical depth (#2658)
- **routememo:** keep the chaos lane's pinned query off route B's ordinary auto-route (#2656)
- **deltaprefix:** detect and warn on backfill days already past the aggregate table's TTL (#2657)
- **chsql:** give RangeBucketGridNative's resource bound real production headroom (#2653)
- **e2e:** narrow the chaos lane's CH memory cap so route-memo-activation fires (#2649)

### Documentation

- **test-strategy:** document chdb regression-pin/untagged-companion pairing (#2655)

## [v1.16.0] — 2026-08-26

### Added

- **test:** shard the rejection-parity catalogue by function, not file (#2564)
- **promql:** group_left()/group_right() over two mixed-or operands (#2542)
- **promql:** compose vector-vector comparisons over a mixed or's both operands (#2533)
- **chsql:** extend the exact DELTA-prefix aggregate mechanism to query_range (#2530)
- **promql:** compose vector-vector arithmetic over two mixed or operands (#2521)
- **promql,chsql,chplan:** window-slide anchor-injection classic-histogram fast path (#2493)
- **perf:** add a derived native-histogram sentinel to the nightly lane (#2491)
- **schema:** DELTA-prefix aggregate table schema, DDL, and backfill CLI (#2485)
- **perf:** render a clear pass/regression verdict in perf-nightly's step summary (#2455)
- **promql:** widen exp-histogram float-vector scaling to on()/ignoring()/group_left/right (#2450)
- **perf:** add the periodic mutation self-check for the nightly perf gate (#2441)
- **perf:** gate the #2370 nightly lane and settings changes on sentinel coverage (#2436)
- **perf:** load the real production sample into a nightly measurement harness (#2430)
- **perf:** add a real-ClickHouse perf-smoke sentinel differential (#2370 PR 1) (#2410)

### Fixed

- **promql:** thread rate's per-second factor into the native quantile window (#2644)
- **ci:** give coverage-chdb real headroom over its actual runtime (#2643)
- **ci:** gitignore the patches/ CI artifact-staging directory (#2642)
- **ci:** give post-merge-drift real headroom over its actual runtime (#2632)
- **test/spec:** widen exp-histogram interpolation ULP tolerance detection (#2630)
- **ci:** bump roundtrip's per-leg go-test timeout from 12 to 25 minutes (#2628)
- **promql:** pre-release audit fixes batch (findings 1-14, A-E) (#2624)
- **test/spec:** let RunParity's comparator selection tolerate non-PromQL queries (#2623)
- **promql:** compose histogram value functions and info() over a mixed or (#2620)
- **promql:** compose avg/sum/first/last/ts_of_first/ts_of_last_over_time under outer aggregation (#2621)
- **promql:** compose sum/avg-wrapped mixed-or subqueries for 11 of 15 fns (#2616)
- **promql:** compose timestamp/scalar/sort_by_label over a mixed float/histogram or (#2614)
- **promql:** compose date/time functions over a mixed float/histogram or (#2612)
- **promql:** let absent()'s subquery form skip the exp-histogram check (#2608)
- **promql:** compose sort()/sort_desc() over a mixed float/histogram or (#2607)
- **promql:** compose topk/bottomk/quantile over a mixed float/histogram or (#2606)
- **test/spec:** add a 2-ULP tolerance for pow, same class as atan2 (#2604)
- **promql:** compose count/group/min/max/stddev/stdvar/count_values over a mixed or (#2601)
- **promql:** retry the drop-family recognizer for a subquery's own inner (#2603)
- **promql:** retry count_over_time/present_over_time exp-histogram recognizer under nested wrappers (#2599)
- **promql:** join a regex/negated info() second-arg exp-histogram selector (#2594)
- **promql:** stop discarding a histogram/mixed subquery set-op payload (#2597)
- **promql:** compose the clamp family over a mixed float/histogram or (#2596)
- **promql:** support unary minus/plus over an exp-histogram-valued operand (#2593)
- **promql:** compose SELECT/FOLD-family fns over a label_replace-wrapped mixed-or subquery inner (#2592)
- **promql:** compose round()'s 2-arg to_nearest form over a mixed-or histogram (#2588)
- **promql:** let info()'s second-argument selector name an exp-histogram metric (#2586)
- **promql:** recognize limitk/limit_ratio over exp-histogram as a preserved shape (#2585)
- **promql:** compose the SELECT/FOLD-family outer fn over a mixed-or-inner subquery (#2582)
- **promql:** compose an and/unless-forwarded histogram into an outer or (#2580)
- **promql:** compose SELECT/FOLD-family fns over a nested histogram subquery (#2579)
- **promql:** thread histogram-aware count_values into lowerCountValues (#2576)
- **promql:** compose a mixed float/histogram or nested under a further setop (#2573)
- **promql:** compose histogram_quantile/aggregations over a nested topk/bottomk drop (#2572)
- **promql:** drop float-only range-vector fns to empty over a native-histogram subquery (#2570)
- **promql:** compose a mixed float/histogram or over a plain vector operand (#2558)
- **promql:** accept a set-op operand in the exp-histogram +/-/==/!= binops (#2560)
- **promql:** accept a set-op operand in exp-histogram scalar binop lowering (#2561)
- **promql:** support the select/count family over a histogram-native subquery (#2552)
- **promql:** read a histogram-valued nested argument in native value functions (#2556)
- **promql:** retry resets()/changes()/count()/group() when nested over an exp-histogram (#2553)
- **promql:** drop histogram-involving pairs for ^/%/atan2 over mixed-or operands (#2550)
- **promql:** answer a bare top-level matrix selector over a native histogram (#2551)
- **promql:** route a subquery's inner expression through histogram-native lowering (#2546)
- **promql:** reconcile bucket layouts for hist,hist +/- over mixed-or operands (#2547)
- **promql:** recognise the scaling-join shape as histogram-valued for aggregation (#2544)
- **promql:** allow the histogram operand on either side of a scaling join (#2541)
- **promql:** retry exp-histogram preserve/drop recognizers on a binop operand (#2538)
- **chplan,chsql,promql:** remove RangeBucketWindowSlide, root-caused unfixable (#2536)
- **promql:** retry the exp-histogram drop family on a nested sub-expression (#2535)
- **chsql:** add a density-aware second bound to RangeBucketGridNative (#2531)
- **promql:** preserve a histogram-valued input through limitk/limit_ratio (#2529)
- **chsql,api/prom:** recalibrate RangeBucketGridNative's bound and wire its 422 mapping (#2524)
- **promql:** answer scalar NaN for a histogram-valued scalar() argument (#2519)
- **promql:** rewrite exp-histogram merge picker from rescan to direct slice (#2513)
- **promql:** join/preserve a histogram-valued base vector in info() (#2516)
- **promql:** scale a histogram-shaped row when MUL/DIV wraps a mixed or (#2510)
- **promql:** disable RangeBucketWindowSlide for sum_over_time pending #2511 (#2512)
- **promql:** drop exp-histogram samples for the date-component functions (#2508)
- **promql:** filter non-finite ExplicitBounds in classic-histogram fan-out merge (#2502)
- **promql:** compose scalar comparisons over a mixed histogram/float or (#2506)
- **chsql:** add RangeBucketGridNative resource bound and fix unsorted-bounds quantile (#2504)
- **promql:** support ts_of_first/last/max/min_over_time over exp-histograms (#2503)
- **promql:** guard the histogram-merge cost check against Int64 overflow (#2505)
- **promql:** resource-bound guard for exp-histogram cross-series merge, overflow-safe (#2501)
- **promql:** support ts_of_first/last/max/min_over_time over exp-histograms (#2499)
- **perf:** tighten nightly headroom per-sentinel using measured noise (#2494)
- **test:** sort the reference oracle's samples with cerberus's own labelKey (#2489)
- **perf:** bump real-CH image floor and fix the classic-histogram nightly sentinel (#2488)
- **promql:** compose drop-family arithmetic binops over a mixed histogram/float or (#2483)
- **promql:** support min/max/count/present/last/first_over_time over exp-histograms (#2484)
- **promql:** drop exp-histogram samples for float-only range reducers (#2481)
- **promql:** compose single-arg math functions over a mixed histogram/float or (#2479)
- **promql:** answer timestamp() over an exp-histogram-valued argument (#2478)
- **promql:** compose label_replace/label_join over a mixed histogram/float or (#2476)
- **promql:** preserve exp-histogram samples for sort_by_label()/sort_by_label_desc() (#2462) (#2475)
- **promql:** accept a both-histogram set-op input to label_replace/label_join (#2473)
- **promql:** make the dedicated-column overlay win structurally, not by mapConcat ordering (#2472)
- **promql:** accept a windowed float side in a sum/avg-wrapped mixed or (#2464)
- **chsql:** give RangeLWR its own fan-out threshold, separate from RangeBucketFanout's (#2471)
- **promql:** drop native-histogram samples for sort()/sort_desc() (#2463)
- **chsql:** bound RangeBucketFanout/RangeLWR sample fanout row count (#2447) (#2459)
- **scripts:** auto-expand a narrow golden-shard dispatch to its full DAG (#2460)
- **promql:** answer absent() over a raw exp-histogram selector (#2457)
- **promql:** accept a windowed float side in a mixed histogram/float or (#2333) (#2446)
- **ci:** quote step names truncated by an unquoted YAML `#` comment (#2454)
- **promql:** compose a mixed exp-histogram or under sum/avg (#2346) (#2451)
- **engine:** charge histogram range-fanout subquery grids against the anchor budget (#2448)
- **promql:** bound the exp-histogram binop merge's bucket-width fan-out (#2445)
- **promql:** drop native-histogram samples for clamp/clamp_min/clamp_max (#2444)
- **ci:** skip chdb.yml's redundant push run after a release PR merge (#2440)
- **ci:** skip perf-profile.yml's redundant push run after a release PR merge (#2439)
- **ci:** skip property.yml's redundant push run after a release PR merge (#2438)
- **chclient:** classify throwIf guard aborts by typed exception code (#2434)
- **chsql:** bound range-window sample fanout to close the #2429 OOM (#2433)
- **ci:** retry a proxy.golang.org 403 as a transient registry fault (#2432)
- **engine/promql:** bound the native-histogram merge's series/bucket-width fan-out (#2427)
- **ci:** skip coverage.yml's redundant push run after a release PR merge (#2425)
- **ci:** resolve the source PR before release-preflight demands fresh check-runs (#2417)
- **ci:** close the update-golden.yml migration-shard and merge-race gaps (#2368, #2350) (#2415)
- **release:** re-validate release-staging PR's own dashboard result (#2361) (#2413)
- **chsql:** answer an exhausted native rank walk from the iterator's bucket edge (#2407)

### Performance

- **promql:** bound the classic-histogram cross-series bucket merge (#2520)
- **schema:** index AggregationTemporality to prune the rate() split's redundant scan (#2465)
- **chsql:** fuse sum()/count() aggregation over a RangeLWR fan-out (#2452)
- **ci:** shard cardinality golden regen across CI matrix jobs (#2419)
- **ci:** shard perf-profile.yml's corpus fan-out walk across a matrix (#2421)
- **promql:** lower the classic-histogram rate fold onto a native grid ladder (#2401)

### CI

- **coverage:** move coverage-chdb's TestCardinalityRatchet fanout to its own matrix (#2646)
- **mutation:** rebalance phase2 to 4 legs, split phase4-promql into 12 (#2641)
- **chdb:** shard roundtrip (promql) across dedicated runners (#2638)
- **post-merge-drift:** shard the drift job's regeneration across a matrix (#2640)
- **coverage:** shard coverage.yml's coverage job across parallel runners (#2639)
- **e2e:** notify on a nightly that does not reach a clean pass (#1861) (#2418)
- **lint:** raise golangci-lint's timeout to a runaway guard, not a contention tripwire (#2412)

## [v1.15.4] — 2026-08-20

### Added

- **solver:** make auto start on route A and escalate on real evidence (#2398)

### Fixed

- **chsql:** rebase the native-quantile fraction in the rank walk's own direction (#2404)
- **engine:** activate the costly-cancellation route evidence and warn on the legacy env name (#2400)
- **solver:** stop auto-routing carriers whose peak does not divide with the grid (#2396)
- **chsql:** prune the DELTA prefix scan on a CUMULATIVE-only metric (#2395)

### Documentation

- drop deployment attribution from the solver and chsql comments (#2399)

## [v1.15.3] — 2026-08-19

### Fixed

- **solver:** sweep HistogramQuantile's GroupBy/PhiExpr and fix carrier depth (#2392)
- **chsql:** bound the DELTA-temporality prefix-reconstruction scan (#2390)
- **solver:** slice RangeBucketFanout, fixing classic-histogram range OOMs (#2387)

### Performance

- **promql:** bind the exponential-histogram merged bucket start once per merge site (#2386)

## [v1.15.2] — 2026-08-19

### Added

- **engine:** log a WARN line for every non-ok query exit (#2376)

### Fixed

- **chclient:** stop clickhouse-go from clobbering the query timeout setting (#2377)

## [v1.15.1] — 2026-08-18

### Fixed

- **chsql:** materialize native-quantile bucket-edge scans instead of re-deriving them (#2366)

### Performance

- **chsql:** materialise the classic histogram_quantile array walks once per row (#2367)

## [v1.15.0] — 2026-08-18

### Added

- **promql:** scale a histogram by a float-vector MUL/DIV operand (#2343)
- **promql:** answer mixed float/histogram and/or/unless operands (#2337)
- **promql:** answer 'or' between float and histogram operands (#2335)
- **promql:** answer group_left()/group_right() for exp-histogram binops (#2334)
- **promql:** answer on()/ignoring() matching and bool modifier for exp-histogram binops (#2329)
- **promql:** answer == and != between two exponential histograms (#2323)
- **ci:** add forbid-verbatim-concat, catch verbatim() shape-building (#2322)
- **promql:** support +/- between two exponential-histogram selectors (#2278)
- **promql:** answer scalar * and / over a native-histogram sample (#2179)
- **chplan:** add the sealed Fn vocabulary and chsql resolution table (#2176)
- **property:** cover merged native histograms (#2165)
- **qlcommon:** probe capture participation to widen label_replace's shared-name guard (#2124)
- **solver:** make the UnionAll/RangeWindowNative spine re-anchorable for route B (#2121)
- **promql:** answer resets(), changes() and count() over an exp-histogram selector (#2112)
- **promql:** answer avg() over an exponential histogram (#2088)
- **logql:** scan the log stream once for a multi-arm variants(...) query (#2049)
- **dash:** break the cerberus error rate down by status class and failure reason (#2042)
- **parity:** carry a native-histogram answer through the promql oracle (#2022)
- **promql:** answer rate()/increase() over a native histogram with a histogram-valued result (#2018)
- **promql:** answer sum() over a native-histogram selector with a histogram-valued result (#2015)
- **promql:** answer a bare native-histogram selector with a histogram-valued result (#2006)
- **spec:** check TraceQL txtar fixtures against the real Tempo engine (#1995)
- **spec:** check LogQL txtar fixtures against the real Loki engine (#1988)
- **spec:** check txtar fixtures against the real Prometheus engine (#1983)
- **chclient,chplan,chsql,api/prom:** native-histogram wire prerequisite (#1926 steps 1-3) (#1968)
- **compat/tempo-grpc:** add the gRPC-side status-parity axis (#1961)
- **compat/prometheus:** differential parity for the metadata match[] grammar (#1959)
- **tempo:** one shared metrics-pipeline core, and q= narrowing on the tag-name routes (#1929)
- **loki:** one field inventory for detected_fields, its values route, and unwrap (#1903)
- **promql:** subquery args, sample-preserving inner transforms, computed K (#1846)
- **chart:** per-head query.timeout override in split mode (#1834)
- **rejection-parity:** ratchet the divergence class's count and age (#1776)
- **rejection-parity:** add divergence class for deliberate, tracked backend gaps (#1767)
- **promql:** add wireArms classifier skeleton for histogram matcher domains (#1757)
- **compat:** add a status-code parity axis to the compatibility corpora (#1717)
- **compat/tempo:** add gRPC/h2c StreamingQuerier differential lane (#1676)
- **corpus:** record non-PromQL dispatch reasons (#1421)

### Fixed

- **test:** pin mixedIsHistogram in TestLocateSampleColumns expectations (#2352)
- **promql:** regenerate stale expected_rows for two mixed-or fixtures (#2349)
- **promql:** stop flattening asymmetric-shape and/unless set-op chains (#2347)
- **promql:** drop, don't reject, a float-vector op histogram-vector binop (#2332)
- **promql:** route and/or/unless between two exp-histogram operands (#2326)
- **compat:** reclassify closed histogram matching divergences to rejection (#2327)
- **promql:** hoist exp-histogram merge sort out of the per-bucket loop (#2317)
- **chsql:** render nested-set window frames via typed Window Frags (#2319)
- **promql,chplan:** answer histogram-histogram incompatible binops empty; split AggFunc combinators (#2313)
- **api/tempo:** add the reqctx.ApplyQueryTimeout backstop to every query entrypoint (#2318)
- **optimizer:** align mixed GroupBy passthrough policy for both transposes (#2316)
- **optimizer:** close constant-fold and dead-code audit findings (#2300)
- **promql:** reattach lowerVectorSelector doc comment and dedup modifier-strip (#2311)
- **routememo:** touch LRU on corroboration bump and stale-PreferB revalidation (#2309)
- **chsql:** render the structural-join depth bound via typed Lt/InlineLit (#2301)
- **ci:** give the mutation lane's gremlins job a deep checkout for its diff_ref (#2294)
- **ci:** widen the property histogram-sweep timeout margin and stop truncating its own failure log (#2292)
- **migrate:** strict-decode corpus.json on both read paths (#2288)
- **e2e:** gate the required dashboard check on dashboard-crawl-merge (#2279)
- **ci:** shard the coverage job's TestCardinalityRatchet corpus walk (#2276)
- **promql:** reconstruct DELTA first counter level (#2240)
- **ci:** fan the property job's histogram sweep across processes (#2266)
- **promql:** pin the native-histogram cross-series merge's fold order (#2258)
- **test/property:** stop the instant-window oracle rejecting empty series (#2265)
- **rejection-parity:** repoint the exp-histogram V-V-op divergence at #2263 (#2264)
- **promql:** compose native histogram consumers (#2245)
- **ci:** mark CodeQL required in the lane registry to match release.yml (#2259)
- **e2e:** concentrate the api-service log seed onto one drain cluster (#2255)
- **ci:** isolate main pushes from scheduled deep tests (#2252)
- **release:** require CodeQL on the release publish gate (#2256)
- **promql:** evaluate native histogram over-time reducers (#2232)
- **ci:** resolve downloaded golden patches from workspace (#2248)
- **promql:** support native histograms in delta and instant-rate functions (#2231)
- **promql:** allow absent_over_time over native histograms (#2228)
- **promql:** drop native histograms in float-only functions (#2229)
- **promql:** drop native histograms from float aggregations (#2227)
- **promql:** preserve native histograms through label_replace (#2222)
- **promql:** drop incompatible histogram scalar binops (#2217)
- **traceql:** ignore rootless spans in structural operators (#2215)
- **tempo:** tolerate incomplete tag discovery queries (#2212)
- **e2e:** seed current database span system attribute (#2216)
- **ci:** gate package floor enrollment on pull requests (#2214)
- **migration:** isolate MIG-18 probe reruns (#2211)
- **migration:** require evidence for every verify query (#2208)
- **coverage:** fail closed on package test errors (#2209)
- **loki:** bound patterns and honor step (#2205)
- **drain:** tokenize structured logs by field (#2204)
- **perf:** count all union arms in cardinality scans (#2199)
- **promql:** fix native-histogram quantile domain order and NaN-Sum rank base (#2178)
- **chsql:** alias anchor_ts AS TimeUnix for array-reduce subquery reducers (#2192)
- **rejection-parity:** re-file the exp-histogram scalar-binop divergence tracking issue (#2190)
- **e2e:** pin Metrics Drilldown's legacy /trail redirector as a seed (#2186)
- **promql:** compare each counter-reset pair at its own scale, not the window's merged one (#2177)
- **promql:** honour a subquery's @ pin in absent()[range:step] lowering (#2175)
- **e2e:** seed metrics crawl at its canonical route (#2174)
- **traceql:** implement the rest of the reference's static-validation pass (#2159)
- **promql:** omit absent grouping labels from histogram sum-by output (#2168)
- **e2e:** select Grafana metrics by keyboard (#2169)
- **api/loki:** close the WebSocket instead of refusing /tail's handshake at the cap (#2166)
- **cmd/cerberus:** wire MaxQuerySamples into the Loki head's engine (#2167)
- **promql:** probe mandatory sibling alternations (#2147)
- **optimizer:** collapse pushdown column enumerators, fix Having/Temporality drops (#2158)
- **e2e:** de-gate k3d crawl coverage (#2156)
- **promql:** preserve classic quantile interpolation order (#2155)
- **e2e:** swap gh run download for actions/download-artifact in crawl merges (#2157)
- **migration:** decode complete tier2 rule responses (#2152)
- **e2e:** preserve compose crawl slices (#2154)
- **ci:** enable LogQL oracle in chDB coverage (#2151)
- **promql:** retain first classic duplicate bound (#2145)
- **promql:** preserve missing le histogram semantics (#1986) (#2142)
- **crawl:** partition frontier ownership across shards (#2005) (#2136)
- **parity:** translate OTel metric names for Prometheus oracle (#2133)
- **promql:** honor exp histogram aggregation temporality (#2115) (#2134)
- **test:** enroll exponential histogram ULP parity fixtures (#2132)
- **tests:** derive exponential histogram seed counts (#2023) (#2130)
- **promql:** split native rate by aggregation temporality (#2114) (#2131)
- **traceql:** read rootness from an empty ParentSpanId, never an absent parent row (#2129)
- **test:** pin the cardinality fan-out's test names so a rename cannot no-op it (#2125)
- **test:** close the chDB session at exit so -race chdb suites stop segfaulting (#2118)
- **qlcommon:** narrow the shared-capture-name guard to real participation ambiguity (#2116)
- **traceql:** reject scalar-filter operand shapes reference Tempo rejects (#2119)
- **promql:** honor AggregationTemporality for irate and subquery counters (#2113)
- **chsql:** divide rate()'s extrapolation factor, not its product, over a float counter (#2111)
- **optcorpus:** record a byte-budget-rejected drain instead of a clean query (#2110)
- **traceql:** window the structural closure's anchor arm, not just its step (#2106)
- **chclient:** bound a PromQL sample drain on bytes, not just rows (#2107)
- **compat/loki:** diff every advertised detected field, not an 8-field prefix (#2103)
- **promql:** detect a native-histogram counter reset per whole histogram (#2094)
- **ci:** log in to the GHCR mirror first and survive a Docker Hub outage (#2102)
- **ci:** bound and shard the chDB round-trip legs so promql stops racing go test's default (#2100)
- **api/tempo:** honour the q narrowing filter on the tag-value routes (#2098)
- **test/spec:** isolate chDB fixtures via database, not full session teardown (#2097)
- **coverage:** count a package's coverage from every test that runs it (#2092)
- **test/e2e:** shard the every-published-metric sweep so no test carries the whole catalog (#2086)
- **engine:** declare the response shape on every route-B solver dispatch (#2084)
- **deploy:** register the cerberus OCI chart on Artifact Hub (#2079)
- **promql:** honour a subquery offset in the absent() subquery lowering (#2075)
- **chsql:** walk native-histogram buckets backward for phi >= 0.5, as reference does (#2073)
- **solver:** widen the native and absent grid walks by Offset+Range (#2070)
- **api/tempo:** charge compare()'s synthesised sample grid against the query budget (#2056)
- **api/loki:** give /tail its own admission budget so tails cannot starve queries (#2047)
- **logql:** give log streams their own scan shape instead of a padding column (#2045)
- **traceql:** type-check comparison operands instead of letting ClickHouse reject them (#2034)
- **promql:** make the native-histogram result path decode, end to end (#2037)
- **e2e:** derive the crawl canonical key from declared vocabularies, not option counts (#2020)
- **e2e:** resync both crawl inventories' doc field with stacks.ts (#2021)
- **e2e:** bootstrap the k3d crawl surface inventory (#2013)
- **e2e:** pin the primarySignal Database option's actual label text (#2012)
- **compat/promql:** seed a shifting-shape exp-histogram oracle for aggregated rate (#1958)
- **spec:** isolate each fixture's chDB session (#1987) (#2003)
- **e2e:** classify the anonymous primarySignal Select as enumerate (#2000)
- **test:** accept atan2's proven 1-ULP libm divergence in the parity oracle (#2001)
- **e2e:** union lean membership across fold candidates, not the fold winner (#1993)
- **traceql:** lower arithmetic between aggregates in a scalar filter (#1981)
- **prom:** stream matrixFromCursor per series instead of buffering every row (#1979)
- **schema:** emit TTL ... TO VOLUME so a multi-volume storagePolicy actually tiers (#1980)
- **preflight:** scope requirements + Prom metadata to enabled signals (#1978)
- **e2e:** derive the crawl canonical key from control identity, not data or order (#1977)
- **traceql:** resolve the true root span for spanset aggregates (#1975)
- **solver:** admit an anchor-compatible scalar interior instead of kind-based scalar-heavy (#1974)
- **logql:** seed both attribute maps so the selector-unchanged fixture can fail (#1973)
- **chdb:** stop a session's exception from corrupting the next query's Parquet decode (#1972)
- **promql:** honor AggregationTemporality for rate/increase over DELTA counters (#1964)
- **ci:** scan untracked-but-not-ignored files in forbid-skip and repo-hygiene (#1970)
- **qlcommon:** anchor label_replace with (?s:...) to match reference Prometheus (#1966)
- **ci:** scan a merge-queue batch's PR descriptions per pull request (#1965)
- **promql:** report the selected sample's timestamp from range-mode timestamp() (#1953)
- **rejection-parity:** admit reference-verbatim guard messages into the catalogue (#1962)
- **ci:** narrow forbid-deferral's bare "deferred" match to predicate grammar (#1960)
- **qlcommon:** re-cite the label_replace divergence and close the nullability coverage gap (#1957)
- **qlcommon:** answer label_replace over non-nullable shared capture names (#1952)
- **e2e:** recover the stranded crawl mount-order and Drilldown version-pin fixes (#1950)
- **compat/loki:** restore the loki-compliance-tester coverage floor with real behaviour tests (#1946)
- **boot:** gate the metric-table existence check on configuration, not the resolved name (#1947)
- **migration:** let the Tier-0 harness answer the drift lane instead of refusing on sight (#1945)
- **logql:** model nested json flattening and unpack extraction in the SQL-side lowering (#1931)
- decide from the source, not a proxy — timestamp() argument shape and the spans-scan pass-through (#1939)
- **promql:** guard label rewrites over a matrix range window, and pin the boundary in the compat corpus (#1914)
- **ci:** derive generated territory by destination and validate the merged bytes (#1934)
- **promql:** reduce native exp-histogram windows per series before merging across series (#1930)
- **promql:** peel ParenExpr/StepInvariantExpr before matrix-arg type checks (#1913)
- **telemetry:** surface rollback failures instead of discarding them (#1923)
- **e2e:** derive structural-param retention from a declared closed option set (#1919)
- **promql,metadata:** fan out unpinned selectors to histograms, fail fast on absent metric tables (#1915)
- **spansscan:** decide co-scope by what a paren opens, not by nesting depth (#1911)
- **test:** anchor the loki tail overflow fixture to the tail's own start (#1918)
- **promql:** key a computed histogram_quantile scalar on the scope it lands in (#1916)
- **promql:** bind computed scalar args per step and share their domain checks (#1886)
- **promql:** evaluate non-reducer subquery inners per anchor instead of rejecting them (#1895)
- **e2e:** re-marshal the compose surface inventory into codepoint order (#1908)
- **chsql:** make the vector-join uniqueness guard a HAVING predicate (#1734) (#1893)
- **promql:** derive topk columns and the duplicate-labelset guard from the plan (#1897)
- **ci:** pair every go test timeout with the CI job budget that runs it (#1847) (#1894)
- **prom:** fan exemplar lookup across every table the schema resolves (#1904)
- **e2e:** make full-depth crawl interaction driving a function of the app (#1891)
- **histogram_quantile:** clamp the native zero bucket and lower shaping aggs (#1879)
- **promql:** carry `__name__` through subqueries and reject duplicate labelsets (#1842)
- **test:** classify generated artefacts by their writer, not by their name (#1870)
- **e2e:** stop the nightly full-depth crawl being cancelled and parameterize the field segment (#1871)
- **promql:** move seven lowering guards onto upstream's accept/reject boundary (#1856)
- **chsql:** saturate native histogram_quantile to populated buckets (#1835)
- **e2e:** parameterize var-groupBy in the crawl's canonical surface key (#1855)
- propagate cleanup errors instead of swallowing them (#1851)
- **harness:** resolve the guarded git branch from the directory the command runs in (#1853)
- **tempo:** accept the full upstream tag-scope vocabulary (#1593) (#1843)
- **test:** make the coverage claims match what the tests exercise (#1828)
- **logql:** project detected_level as ordinary structured metadata (#1819)
- **chsql:** bind the top-N trace scope once instead of re-deriving it per site (#1821)
- **runtime:** report live breaker phases, breaker-derived Retry-After, re-probed caps (#1823)
- **e2e:** unblock the red release gates — unary-! showcase contract + OTel resource env (#1822)
- **promql:** carry `__name__` through the subquery spine for last/first_over_time (#1812)
- **test:** match generated-artefact markers against the whole path, not the basename (#1816)
- **e2e:** drive the Traces-Drilldown wire pin over the proxy, restore report upload (#1814)
- **traceql:** flip the trace-scoped showcase panels to their real, now-implemented answers (#1813)
- **test/property:** anchor the TraceQL oracle's =~ / !~ to match Tempo (#1808)
- **promql:** add exp-histogram companion arms to the regex `__name__` path (#1781)
- **compat:** run the rejection-parity reference flag-on and inside the fixture window (#1796)
- **rejection-parity:** reclassify stale lowerHoltWinters internal entries (#1771)
- **rejection-parity:** repoint the exp-histogram divergence at its own tracking issue (#1774)
- **promql:** bind nested time() per range-query step (#1762)
- **chsql:** fully anchor regex label matchers before lowering to match() (#1746)
- **promql:** route exp-histogram companion selectors, reject the rest (#1750)
- **promql:** classic-histogram bare-name, le restriction, no-range-wrapper quantile (#1742)
- **chclient:** thread ResponseShape through CursorQuerier as defense-in-depth (#1754)
- **traceql:** compute trace-scoped root-identity filters and fix NOT-evaluation parity (#1740)
- **tempo:** count exemplar-attach failures on the metrics path (#1749)
- **tempo:** record cerberus_queries_* for gRPC StreamingQuerier RPCs (#1747)
- **chsql:** carve out NaN-both-sides pairs from changes() (#1737)
- **loki:** bucket /patterns mining per detected level (#1744)
- **prom:** return upstream's recursive AST shape from /api/v1/parse_query (#1745)
- **promql:** thread scalar args for predict_linear/holt_winters/quantile_over_time over a subquery (#1739)
- **promql:** collapse info() series sharing one identity signature (#1735)
- **chplan:** commensurate epoch-aligned subquery inner grids across shards (#1736)
- **traceql:** stop dotted attributes colliding with intrinsic names (#1731)
- **chplan:** honor RangeWindow.Offset when widening a spine's input grid (#1733)
- **api/prom:** parse metadata match[] with ParseMetricSelector (#1730)
- **bench:** reconcile docs/benchmarks.md set-op wall-vs-cardinality claims (#1728)
- **chsql:** resolve late-materialisation shape via request schema, not default table name (#1723)
- **optimizer:** restate scan-resource-bound witness set to include literal InList (#1718)
- **optimizer:** narrow Scan under fanout/LWR/metrics-agg/histogram-quantile (#1715)
- **perf:** make fan_factor honest — null instead of a fabricated 1.00 (#1713)
- **ci:** lower query-parallelism for the floor-pinned compat lane (#1699)
- **tempo:** stamp non-nil SearchMetrics on every gRPC streaming frame (#1697)
- **logql:** wire queryShouldSurfaceDetectedLevel to the drop-stage label set (#1682)
- **compat/loki:** seed a generic structured-metadata key and diff it (#1498) (#1686)
- **e2e:** use TimeUnix, not Timestamp, in the metrics stale-row DELETEs (#1677)
- **ci:** verify GitHub server-side merge ignores -merge, add structural guard (#1675)
- **e2e:** use heavyweight ALTER TABLE DELETE for stale-row cleanup (#1671)
- **spec:** reconstruct production wrap-projection for TraceQL round-trip (#1670)
- **e2e/playwright:** re-verify and repair drilldown-app click-drill selectors (#1667)
- **e2e:** bound rolling re-seed duplication for every fixture family (#1666)
- **e2e:** wire a real $job template variable into showcase-promql (#1663)
- **e2e/loki:** anchor loki_tail window to ClickHouse's own clock (#1660)
- **e2e:** assert drilldown-app drill depth instead of only annotating it (#1661)
- **ci:** skip empty placeholder commits in commitlint's PR range (#1658)
- **spec:** resolve bare-table SELECT * against the seed's own CREATE TABLE DDL (#1657)
- **codeql:** close remaining static-analysis findings (#1656)
- **compat:** add cerberus-owned corpus covering LogQL `| unpack` (#1648)
- **strict-scan:** reconstruct production wrap-projection for TraceQL search fixtures (#1654)
- **ci:** gate every AGPL parser import behind the agpl_oracle build tag (#1651)
- **ci:** route build-with-registry-retry's argv through bash positionally (#1645)
- **security:** sanitize request-derived values before logging (CodeQL go/log-injection) (#1644)
- **ci:** reject flag-shaped values in env-var script overrides (CodeQL #66) (#1646)
- **ci:** create the promql-surface-gate reference config via mkdtempSync (#1639)
- **ci:** anchor the goreleaser deprecation URL regex without breaking real anchors (#1638)
- add missing ^ anchors to exclude_files regexes in mutation-phases.mjs (#1637)
- use null instead of empty string for default ClickHouse password (#1636)
- **solver:** prove route B against a real ClickHouse, not just chDB or a fake emitter (#1641)
- **chaos:** pin the not-applicable rate so precondition drift is visible (#1640)
- **promql:** reduce classic-histogram agg windows per series before folding across series (#1633)
- **qlcommon:** expand label_replace backrefs above ClickHouse's \9 ceiling (#1632)
- **promql:** info() ignore-set pass-through and conflicting-label abort (#1631)
- **promql:** fold quantile by(le) over classic histogram buckets (#1627)
- **ci:** unbreak the compatibility gate by making the scan set one list (#1625)
- **logql:** narrow the range-aggregation grouping key by drop/keep (#1609)
- **loki:** stamp the parser-error labels Loki sets on a failed unpack (#1612)
- **promql:** keep `__name__` per series for regex-matched last/first_over_time (#1603)
- **qlcommon:** expand label_replace backrefs the way Go's ExpandString does (#1601)
- **ci:** resolve build base images through the mirror and pin the e2e pre-pull (#1605)
- **promql:** return the first bucket's bound when it is non-positive (#1604)
- **tempo:** populate span name when the query references the name intrinsic (#1599)
- **ci:** retry the mirror login and read every copy back out of GHCR (#1586)
- **promql:** merge classic bucket layouts in the cumulative per-le domain (#1592)
- **traceql:** match Tempo spanset && semantics (#1422)
- **traceql:** lower a spanset-aggregate operand to spans, not one row per trace (#1413)
- **chclient:** stall the teardown destroy arm's probe so the cancel cannot race the drain (#1555)
- **tempo:** reject scope=all on the tag-discovery endpoints (#1594)
- **tempo:** unify entrypoint error classification and search-metrics accounting (#1581)
- **traceql:** prune non-root compare root enrichment (#1423)
- **promql:** honour info() drop semantics and non-equality `__name__` matchers (#1589)
- **api:** report a cancelled query as canceled, not a server fault (#1585)
- **ci:** tell a missing issues:read permission from a nonexistent issue (#1582)
- **logql:** apply _extracted collision policy to json and regexp parser stages (#1578)
- **promql:** evaluate subquery inners on the epoch-aligned anchor grid (#1557)
- **promql:** key classic histogram bucket aggregation by bucket layout (#1571)
- **promql:** project resource labels for histograms (#1424)
- **solver:** gate RangeLWR slice commensurability (#1419)
- **chclient:** cancel in-flight breaker recovery ping on Close (#1425)
- **perf:** re-derive the cardinality baseline and give its ratchet teeth (#1446)
- **promql:** shift synthetic subquery offset grid (#1418)
- **traceql:** align select union arms (#1417)
- **engine:** stamp routed drain outcomes (#1420)
- **test:** fail on seeded-but-inert TXTAR fixtures instead of skipping them (#1411)
- **prom:** fan out histograms for regex metric names (#1415)
- **traceql:** align spanset and semantics with Tempo (#1416)
- **justfile:** record the cardinality baseline after the golden rewrite (#1414)
- **optcorpus:** publish partial route-B fan-outs instead of dropping them (#1410)
- **optcorpus:** fold routed cost at the Executor's effective shard concurrency (#1408)
- **solver:** extract features from every GridCarrier kind, not just RangeWindow (#1403)
- **engine:** record routed (route-B) dispatches in the router corpus (#1402)
- **engine:** size the spill threshold at half the cap, not 512 MiB (#1400)

### Performance

- **engine:** disable ClickHouse's new analyzer for native-histogram merge queries (#2358)
- **promql:** bind count_values' native-histogram float formatter instead of re-deriving it (#2353)
- **promql:** materialize rate/increase's extrapolation factor once per series row (#2351)
- **ci:** scope PR mutation testing to changed lines (#2253)
- **api/prom:** prune histogram arms for pinned gauges (#2206)
- **logql:** fuse variants sharing a value expression (#2210)
- **spec:** reuse round-trip work in parity (#2207)
- **ci:** size each cardinality-baseline leg's GOMAXPROCS to its share (#2188)
- **traceql:** fold phase-B trace-id restriction into the inverse closure anchor (#2164)
- **solver:** classify the decision ratchet under both lowering tables (#2160)
- **test:** shard the cardinality baseline write so its regeneration fans out (#2123)
- **chclient:** decline the columnar decode before dispatch on a declared non-matrix shape (#2105)
- **api/prom:** retire the redundant metadata-side metric-name fan-out (#2058)
- **traceql:** evaluate each spanset-intersect fallback arm once, not twice (#2057)
- **promql:** extend the fused subquery emitter to range queries (#2054)
- **traceql:** read the spans table once for a bare-selector spanset intersect (#2052)
- **golden:** fan the promql round-trip walk out across processes (#2041)
- **golden:** run same-stage update-golden shards concurrently (#2036)
- **golden:** shard `just update-golden` behind a derived coverage check (#1900)
- **chsql:** bind the compare root-lookup trace_id_ts envelope once (#1922)
- **ci:** shard the gremlins phase2 leg three ways

### Changed

- **promql:** dedup avg/scalar-binop histogram scaling, drop dead cols (#2314)
- **traceql:** reuse ast.NegateStatic instead of duplicating it in lower.go (#2298)
- **migration-lane:** dedupe HTTP getOK and errWriter helpers (#2307)
- **ci-scripts:** dedupe the buffered leg runner into spawn-tagged.mjs (#2306)
- **logql:** drop redundant private twin of NormalizeDottedLabels (#2295)
- **api:** dedupe writeEngineHeaders into shared httperr package (#2289)
- **promql:** dedup count_values group-key switch via subqueryAggregateGroupBy (#2287)
- **traceql:** dedup lowerAggregate's envelope AggFuncs via spansetEnvelopeAggFuncs (#2283)
- **chplan:** seal function and node vocabularies (#2220)
- **chplan:** seal traceql and shared function names (#2203)
- **chplan:** seal api and chsql function symbols (#2202)
- **logql:** replace raw function names with sealed symbols (#2201)
- **promql:** convert FuncCall/AggFunc construction sites to Fn (#2193)
- collapse mirrored production dispatch onto one classifier, and gate it (#2126)
- **test:** hoist duplicated instant-query wire helper into test/spec/wire (#1991)
- **chsql:** give the compare root leg a renderable boundary (#1976)
- **test:** delegate the chdb-go EOF sentinel to testsql.TolerantRowsErr (#1909)
- **test:** give the chDB SQL shim one owner and unlink test/spec from the heads (#1906)
- derive the facts three declarations were restating by hand (#1882)
- extract duplicated helpers into shared utilities (#1850)
- **perf:** shard the cardinality and solver-decision baselines one file per record (#1829)
- **rejection-parity:** shard the catalogue one file per lowering source (#1804)
- **promql:** migrate rewriteMetricName onto WireArms classification (#1775)
- **promql:** consolidate wire-arm classification into a WireArms resolver (#1763)
- **qlcommon:** lift instant-lookback constant to one owner (#1760)
- **chplan:** hoist trace_id_ts envelope builder into a shared helper (#1751)
- **chsql:** replace preflight double-render with sticky Builder.err (#1748)
- **loki:** decode log-stream rows into a named chclient.LogRow (#1426)

### CI

- extract registry-login and free-disk-space into composite actions (#2315)
- **link-check:** exclude slsa.dev from the external link checker (#2274)
- implement the two-tier merge/release test fence (#2230) (#2260)
- coalesce replaceable deep main tests (#2247)
- require the published quickstart canary (#2246)
- **goldens:** add manual shard update workflow (#2239)
- add test-fence enrollment guards (#2234)
- add shadow test-fence registry contract (#2233)
- **codeql:** exclude non-production Go binaries from extraction (#2109)
- **crawl:** ratchet the Grafana surface inventories to their canonical form (#2019)
- **e2e:** add a dispatch-driven regen path for the compose crawl inventory (#2016)
- **perf-guards:** shard the cardinality ratchet across 8 runner processes (#2011)
- **forbid-deferral:** stop reading a description the change's author did not write (#1940)
- **release-gate-drift:** assert live branch protection equals the in-tree pin (#1831)
- **spec:** round-trip the OPTIMIZED plan, not just the pre-optimizer one (#1710)
- **compatibility:** add a floor-pinned prometheus lane at ClickHouse 24.8 (#1691)
- **strict-scan:** wire TestHistogram_RealExporterSchema_Integration (#1678)
- **security:** pin GitHub Actions to commit SHAs (#1655)
- **compat:** finish compat-QL rename for the prometheus head (#1437) (#1624)
- add forbid-sql-raw gate for raw token writes in internal/chsql (#1441) (#1623)
- **e2e:** retire stale otel-collector-gateway BackOff flake caveat (#1621)
- migrate CodeQL to advanced setup, add merge_group trigger (#1558) (#1622)
- **forbid-skip:** remove 'not implemented' prose scan (#1538) (#1619)
- add agpl_oracle lane so tagged oracle tests actually run (#1610) (#1620)
- **lefthook:** mirror repo-hygiene gate into pre-push (#1618)
- **lint:** analyse every build configuration, not just the default one (#1613)
- close four gate-hygiene holes — required-set drift, a report that cannot fail (#1608)
- mirror every upstream CI image to GHCR and pull from there first (#1579)
- post every required context on the merge queue's projected trunk (#1559)
- put every image acquisition on the authenticated pull path (#1572)
- **git:** refuse to line-merge generated baselines (#1567)
- **registry:** a rate limit is not a retryable fault (#1563)
- **labels:** deterministic issue auto-labeler + backfill for the 62 unlabeled issues (#1553)
- **forbid-deferral:** own workflow, section scope, three-branch remedy (#1560)
- **forbid-deferral:** enforce the no-deferrals rule as a required status check (#1550)
- retry image builds on transient Docker Hub registry faults (#1534)

### Documentation

- **promql:** repoint #2296's citations now that #2245 closed the gap (#2320)
- **chplan:** repoint HistogramRowShape's stale #1967 citation to #2296 (#2299)
- correct merge-gate roster and coverage sharding drift (#2310)
- **performance,health:** correct perf-guards/profile gate tier and breaker file ref (#2308)
- **operations:** fix stale de-gated-lanes count after CodeQL row removal (#2305)
- **api/reqctx:** stop claiming Tempo shares the timeout backstop (#2303)
- **forbid-skip:** fix stale row numbering for should_skip/escape-hatch (#2291)
- **compatibility:** correct compat/<head> checks to release-gate, not PR-required (#2290)
- **optimizer:** correct false mirroring claim in range-window transpose (#2284)
- **chplan:** repoint stale combinator-split citation to #2280 (#2282)
- **ci:** fix stale mutation-context comment in mutation.yml (#2286)
- **promql:** drop the hqMerge alias' blanket compensated-fold claim (#2281)
- **compat:** correct the prometheus-floor timing claim with re-measured numbers (#2268)
- 1.15.0 pre-release audit (#2250)
- align engine and PREWHERE documentation (#2161)
- **readme:** add the Artifact Hub badge (#2083)
- correct the stale no-compose-isolation claim (#2046)
- **chsql:** pin why resets() staying float-only is correct, not partial (#2004)
- **engine:** record why a subquery is bounded by rejection, not by streaming reduction (#1936)
- **ci:** stop e2e.yml claiming its lanes are branch-protection gates (#1892)
- **process:** require local reproduction of a red check before the next push (#1860)
- **security:** document the authn / tenancy boundary operators must provide (#1852)
- **schema:** fix stale TablesForUnknownName comment on histogram UnionAll (#1764)
- correct six comments that contradict the code they describe (#1600)
- out-of-scope work becomes an issue, never PR deferral prose (#1427)
- require a PR for every pushed branch; promote strict-scan + CodeQL (#1409)

## [v1.14.0] — 2026-07-30

A minor rather than a patch because of the PromQL label-shaping hoist (#1388): OTel attribute shaping now happens after the native rate grid instead of before it, which changes the emitted SQL shape for every `rate()`-family query over shaped labels. Answers are unchanged — the rewrite is only sound for `-State`/`-Merge` aggregates, and the naive form of it returns wrong results — but the plan a query produces is not what v1.13.x produced, so it does not belong in a patch release.

### Fixed

- **ci:** pre-release audit fixes for v1.14.0 (#1391)
- **compose:** give every stack a per-checkout project name (#1390)
- **routerrules:** stop geometry gates firing on every unclassified failure (#1389)
- **solver:** distinguish routing-disabled from below-threshold (#1385)
- **solver:** record the real cost grid on every routing refusal (#1384)
- **brew:** migrate existing formula installs to the cask (#1380)

### Performance

- **promql:** defer OTel label shaping past the native rate grid (#1388)

### CI

- **mutation:** run the legs a PR's scope changed instead of skipping all (#1378)

### Documentation

- cask-only brew instructions and a README humans can skim (#1386)
- **migration:** install the cask, not the formula (#1383)

## [v1.13.2] — 2026-07-29

### Fixed

- **tempo:** stop zero-fill buckets turning quantiles into NaN (#1374)
- **ci:** analyse cold in the lint lane so a cache cannot decide the gate (#1363)
- **ci:** publish compat-scores from a scratch worktree, not the checkout (#1361)
- **chsql:** name the canonical key-order function once, not twice (#1365)
- **chsql:** canonicalise raw attribute-Map series keys at the emit chokepoint (#1362)
- **ci:** run the Tier-0 explain goldens on pull requests (#1364)
- **loki:** canonicalise Map key order on metadata series-identity keys (#1360)
- **logql:** canonicalise Map key order on stream-identity keys (#1358)
- **chsql:** dedupe TraceQL structural unions on span identity (#1357)
- **promql:** canonicalise Map key order on the non-join and histogram paths (#1356)
- **audit:** unwedge the routed fan-out, harden the enum guard and shutdown ordering (#1353)
- **release:** smoke the documented brew command on Linux too (#1352)
- **config:** one duration grammar for every CERBERUS_* knob (#1348)
- **chsql:** canonicalise Map-valued vector-match keys with mapSort (#1346)
- **chclient:** release pooled ClickHouse connections on cursor teardown (#1347)
- **ci:** retry the buildkit bootstrap pull behind one buildx setup action (#1345)
- **chsql:** bind a set-op arm's timestamp to the arm's own outer scope (#1344)
- **optcorpus:** ingest query_log exception exits and reconcile the exit_status enum (#1341)
- **cli:** lead the root help with an ASCII banner and a plain-English blurb (#1343)
- **promql:** evaluate vector set operators per evaluation timestamp (#1340)
- **release:** only the newest line takes Homebrew and the Latest pointer (#1335)

### CI

- **release:** open the release PR against the dispatched line (#1372)
- **compat:** gate the parity ratchet on per-case identity, not a count (#1350)
- **compat:** extract the compat-scores badge publisher to a module (#1342)
- detect release-gate rot before it breaks a publish (#1334)

### Documentation

- **config:** say what `0` does on every duration knob that accepts it (#1355)
- **operations:** audit the delta before the backport, not after (#1354)
- **operations:** document the canonical ordered release ritual (#1349)
- **migration:** replace the configuration dump with a step 0 (#1339)

## [v1.13.1] — 2026-07-28

### Changed

- **release:** container images publish as a single multi-arch index (#1320). The per-arch `:<version>-amd64` / `-arm64` tags are gone — they only ever existed as inputs to the manifest, and nothing in the repo, chart, or docs pulled one. buildx now also attaches an SBOM attestation to the index.

### Fixed

- **promql:** keep the `@` pin in range mode on every range-vector lowering (#1325)
- **prom:** bound windowless metadata discovery by real retention (#1327)
- **ci:** make the release gate, image probe and doc claims hold under audit (#1329)
- **migration:** forward the story dispatch input to the tier-2 run (#1328)
- **optimizer:** keep AggFunc.Params through a constant fold (#1326)
- **release:** close the three gaps that let a release ship unverified (#1322)
- **ci:** skip buildable images in the compose pre-pull (#1321)
- **ci:** retry every image pull instead of failing the lane (#1319)
- **release:** name the workflow a preflight wait is blocked on (#1318)

### Performance

- **chsql:** skip the spans-scan emit guard when the SQL never names the spans table (#1330)

### Documentation

- correct parity-gate, config-source and forbid-skip claims (#1323)

## [v1.13.0] — 2026-07-27

### Added

- **config:** accept the chart's nested shape in cerberus.yaml (#1316) — `clickhouse.addr`, `query.maxSamples`, `migrate.verify.ref` and the rest, so one file mirrors the chart's `values.yaml` instead of restating the `CERBERUS_*` table in YAML syntax. A nested file is exactly equivalent to exporting the corresponding variables, precedence unchanged (flag > env > file > default), and the flat `CERBERUS_*` key still works as the long-tail escape hatch. `docs/configuration.md` lists the config-file path beside every variable.
- **migrate:** read verify/inventory settings from cerberus.yaml (#1314)

### Changed

- **config:** a `cerberus.yaml` that exists but does not parse, or that carries a key cerberus does not recognise, is now a startup error naming the nearest key that does (#1316). Previously such a file was tolerated and its unrecognised settings silently ignored. **Upgrading:** a file with a typo, or one pointed at chart-only keys, will now stop the process at startup instead of running with defaults.

### Fixed

- **release:** make the Homebrew publish path actually work (Formula/ dir + a runner with brew) (#1306)
- **test/e2e:** scope the tempo duration-filter search to the seed corpus (#1305)

### Documentation

- **migration:** cut the configuration section down to what needs configuring (#1313)
- **migration:** restructure the guide as numbered steps with pre/post-conditions (#1312)
- **migration:** add the configuration step the guide jumped over (#1311)
- **migration:** rewrite as a readable guide, split the contract into a reference (#1310)
- document the Homebrew installer as the migration entry point (#1307)

## [v1.12.0] — 2026-07-27

### Added

- **release:** gate publish on migration-e2e and smoke the released artifact (#1296)
- **migration:** make Layer-14 coverage mean executed, and pin the PASS assertions (#1286)
- **migration:** stand up Tier-2 ruler substrate (Layer 14, phase 3a) (#1284)
- **migration:** drive cerberus migrate verify through Gherkin against the live tier-1 stack (#1283)
- **migrate:** extend inventory + rulegraph to Loki, fold into gate (#1276)
- **solver:** failure-driven route memo (`internal/routememo`) — when a route-A dispatch fails on ClickHouse resource exhaustion, retry it once on the sharded route and remember the outcome against a literal-free cost-shape fingerprint, so future cost-equivalent traffic routes directly instead of paying the same failure again; bounded by two-failure corroboration, a cluster-wide pressure damper, a single process-wide dispatch-token budget, and TTL-with-midpoint-revalidation. Off by default (`CERBERUS_SOLVER_ROUTE_MEMO_ENABLED`) (#1275)
- **migrate:** judge log-stream, trace-search and trace-by-id parity in verify (#1269)
- **telemetry:** classify query failures, extend latency tails, attribute stages by language (#1274)
- **migration:** pinned reference stack + deterministic all-signal seeder (#1267)
- **migrate:** verify the Loki + Tempo metric lanes for migration parity (#1266)
- **chopt:** native deriv/predict_linear via timeSeries*ToGrid (25.9) (#1259)
- **migrate:** explain + classify TraceQL queries (#1258)
- **migrate:** explain + classify LogQL corpus queries (#1257)
- **migrate:** harvest all three heads (LogQL + TraceQL) into one corpus (#1256)
- **migrate:** verify — failure verdict, --report json, bug-report repro, experimental-CH attribution (#1244)
- **migrate:** gate — fold migration artifacts into a go/no-go decision (#1243)
- **migrate:** rulegraph — recording-rule output → consumer dependency graph (#1242)
- **migrate:** classify — bucket each corpus query as PromQL-pure / rewritable / no-equivalent (#1241)
- **migrate:** inventory — cardinality + churn from the source Prometheus (#1240)
- **migrate:** verify — replay the corpus against Prometheus and cerberus and diff (parity gate) (#1239)
- **migrate:** harvest — build a query corpus from rule files + Grafana dashboards (#1238)
- **migrate:** explain — preview the ClickHouse SQL for your PromQL (#1236)
- **migrate:** offline schema preview (ddl.RenderAll + cmd/migrate --schema) (#1231)
- **engine:** add DryRunSQL to emit query SQL without executing (#1233)

### Fixed

- **ci:** retry the lychee download so link-check can't die before checking a link (#1303)
- **release:** eol-retire needs RELEASE_PAT — release/*.x is ruleset-protected (#1299)
- **solver:** count chDB shard opens atomically so the cap contract can't lose increments (#1297)
- **mutation:** cap per-mutant test timeout so runaway mutants can't OOM the runner (#1294)
- **ci:** let tier-2 write the run report its scenarios are attested from (#1293)
- **ci:** run the tier a job was given, not the closure of what it needs (#1292)
- **ci:** make migration-tier0 a plain job and teach every seed the ServiceName column (#1291)
- **promql:** project service_name on every selector + unstick the migration-e2e lane (#1289)
- **migration:** make the Tier-1 scenarios assert their stories (#1288)
- **migration:** make MIG-18 and MIG-19 pass against the live Tier-2 ruler (#1287)
- **migration:** keep tier-1 archetypes apart by identity, not by window (#1285)
- **ci:** log in to Docker Hub before k3d pulls in dashboard/chaos/bwc-minio (#1282)
- **mutation:** scope internal/logql/lsyntax out of the four logql legs (#1280)
- **ci:** pass migration-e2e's enumerator output to migration-tier0 as an artifact (#1278)
- **promql:** resolve label catalog answers at the scan, not above a per-series rebuild (#1270)
- **solver:** read the eval grid through a carrier interface, not a kind list (#1272)
- **prom:** resolve unpinned `__name__` matchers against the synthetic name set (#1271)
- **crawl:** reconcile the init-race 400 on both transports + its console twin (#1264)
- **e2e:** move the k3d ClickHouse substrate off the defective 26.5 line (#1263)
- **perf:** delegate traceql_compare scaling to the cardinality axis (#1261)
- **chsql:** whole-second axis for native deriv/predict_linear; bump CI CH substrate to 26.5 (#1260)
- **cli:** use cerberus migrate form in verify repro, classify hint, and migration docs (#1253)
- **migrate:** final audit batch — gate soundness, creds leak, preview fidelity, polish (#1249)
- **migrate:** gate + rulegraph honesty, CLI UX, inventory tests (#1247)
- **migrate:** verify — fix false-PASS honesty defects + correctness/security hardening (#1245)

### Changed

- **solver:** retire the route-threshold autotune loop for static config (#1273)
- **cli:** consolidate all CLIs into one cobra-based cerberus binary (#1250)

### Documentation

- **migration-testing:** pin Gherkin/godog as the Layer-14 scenario language (#1265)
- **cli:** finish CLI-consolidation sweep in migration-testing + router-rules (#1254)
- **migration-testing:** pin the verify-tier comparator as internal/migrateverify (#1251)
- **migration:** reconcile the migration playbook to the shipped CLI + promote in README (#1248)
- **migration:** scheduled end-to-end scenario plan for all migration user-stories (#1246)
- **migration:** add pre-cutover migration playbook (#1235)
- **readme:** center architecture diagram as a convergent hub (#1228)
- **readme:** redraw architecture diagram as a hub around ClickHouse (#1227)

## [v1.11.1] — 2026-07-17

### Fixed

- **chsql:** window-prune the compare root-lookup scan for root-scoped selections (#1223)

## [v1.11.0] — 2026-07-16

### Added

- **solver:** register VectorJoin as slice-invariant so step-aligned ratio joins route through the sharded path; fail-close instant joins on route A (#1215)

### Fixed

- **prom:** don't re-shift native rate offset output (double-shift); sync docs/comments (#1217)
- **promql:** report range-mode offset output on the unshifted grid, not t-offset (#1216)
- **chsql:** push compare() root-lookup bound below GROUP BY, not above it (#1214)
- **e2e:** reconcile the Traces-Drilldown undefined-groupBy init race (#1209)

### Changed

- **chsql:** dedupe SELECT-passthrough loops and offset-unshift frag (#1219)
- **solver:** drop dead ScanFrom/spineReach; share offset-reanchor IR helper (#1218)

### CI

- auto-tidy test/oracle on dependabot go.mod bumps (#1212)

### Documentation

- remove goreportcard badge from README (#1210)

## [v1.10.0] — 2026-07-04

### Added

- **tempo:** extend the structural two-phase split to the gRPC Search path (#1201)
- **tempo:** admit union `&>>`/`&<<` into the structural two-phase seam (#1198)
- **tempo:** route `!>>` through two-phase + default-on structural-two-phase toggle (#1197)
- **tempo:** route `>> | select(...)` through the structural two-phase seam (#1195)
- **autotune:** expose loop state via /info/autotune + per-pod metrics (#1193)
- **solver:** self-driving autotune loop lowering thresholds toward observed OOM line (#1190)

### Fixed

- **tempo:** bound the wide-projection drain with a fail-closed byte budget (#1200)
- **e2e:** warm the stack before compose-smoke's zero-tolerance sweep (#1196)

### Documentation

- **tempo:** record the deliberate no-density-gate decision + pin phase-A narrowness (#1199)
- **autotune:** correct stale certify/off-policy language and OOM-population wording (#1191)

## [v1.9.1] — 2026-07-03

### Fixed

- **schema:** widen proj_metric_metadata with IsMonotonic to keep routing (#1186)
- **chsql:** pass timeSeries*ToGrid family whole-second DateTime, not DateTime64 (#1185)
- **chart:** chMaxMemory reaches split heads + int64 all numeric emitters + guard split ingress (#1182)

## [chart 0.10.1] — 2026-07-02

### Fixed

- **chart:** chMaxMemory reaches split heads + int64 all numeric emitters + guard split ingress (#1182)

## [v1.9.0] — 2026-07-02

### Added

- **traceql:** two-phase structural search to bound the wide projection (#1166)

### Fixed

- **prom:** exp-histogram support on the real OTel-CH exporter schema (#1171)
- **traces:** window-bound every otel_traces scan + memory-bound compare and structural (#1163)

### Changed

- split phase4-traceql into three memory-balanced matrix entries

### CI

- **mutation:** rebalance traceql split into four RE2-safe package-scoped legs (#1178)
- **mutation:** run phase4-traceql at workers=1 to fit the runner budget (#1177)

### Documentation

- rewrite README to be human-first (plain intro, lighter 1.0 disclaimer, progressive depth) (#1162)
- **operations:** recommend ClickHouse 26.6+ for parallel recursive CTEs on structural-join (#1160)

## [v1.8.4] — 2026-06-29

### Fixed

- **traceql:** enforce resource-bound invariant on every spans scan (traces drilldown OOM) (#1154)

## [v1.8.3] — 2026-06-29

### Added

- **engine:** nested-subquery anchor product (GAP-C) + plan-node bound registry (#1120)
- **engine:** reject subqueries whose anchor grid busts the sample budget (GAP-2) (#1115)
- **chart:** bwc mode — bundled production ClickHouse on object storage (S3/GCS/Azure), no operator (#1106)

### Fixed

- **license:** de-AGPL audit cleanup (#1136)
- **logql:** clean-room Apache LogQL parser (remove AGPL pkg/logql/syntax) (#1130)
- **traceql:** clean-room Apache TraceQL parser (remove AGPL pkg/traceql) (#1131)
- **traceql:** numeric-coerce attribute-vs-attribute ordering comparisons (#1127)
- **chclient:** enforce the drain budget — 0 no longer disables it + cap line-peek bytes (#1123)
- **tempo:** push /api/search limit into spanset-aggregation as server-side ORDER BY+LIMIT (#1122)
- **traceql:** window spanset-aggregation searches (GAP-3) via generic leaf recurse (#1121)
- **chclient:** bound metadata drains with the per-query sample budget (GAP-A) (#1119)
- **api/loki:** clamp metadata-peek line_limit to bound the result drain (#1111)

### Performance

- **chsql:** memory-bounded fused emit for instant reducer-over-subquery (GAP-2) (#1116)
- **promql:** bound instant-subquery inner scan to the eval window (GAP-2 axis-1) (#1114)
- **traceql:** fold the search window into every compound search shape (GAP-3) (#1113)
- **engine:** spill GROUP BY + sort to disk on every query, not just compare() (#1112)
- **traceql:** bound structure-tab row source to the search trace limit (#1109) (#1110)

### Changed

- **chsql:** single-source the extrapolation arithmetic (audit M1) (#1118)

### CI

- **chdb:** disable async preemption to kill the purego SIGABRT flake (#1133)

## [chart-v0.9.0] — 2026-06-27

Chart-only release (appVersion stays 1.8.2 — no binary/image change).

### Added

- **chart:** bwc mode — bundled production ClickHouse on object storage (S3/GCS/Azure), no operator (#1106)

## [v1.8.2] — 2026-06-27

### Fixed

- **prom:** bound metadata enumeration to retention + cover always-unbounded metricMetaSQL (#1104)

### Performance

- **prom:** per-series projection (proj_series) retires the metrics enumeration tier + curated projection registry (#1107)
- **prom:** serve windowless metric-name enumeration from an aggregating projection (#1105)

## [v1.8.1] — 2026-06-26

### Added

- **optimizer:** fail-closed scan-time-bound invariant for instant windowed scans (#1100)

### Fixed

- **release:** preflight ignores empty check-suites (e.g. GitGuardian) in the CI wait (#1097)

### Performance

- **chsql:** bound instant windowed-array scans to the eval window (#1098)

### Documentation

- swap CI/mutation badges for Ask DeepWiki in README (#1099)

## [v1.8.0] — 2026-06-26

### Added

- **chopt:** auto-enable native time-series aggregates on capable servers (#1091)

### Fixed

- **chsql:** dedup duplicate-timestamp samples in row-path rate/increase/delta (#1092)
- **chopt:** ts_grid capability probe falsely disabled native aggregates on healthy servers (#1094)

## [v1.7.1] — 2026-06-26

### Fixed

- **tempo:** bound windowless tag/attribute discovery to recent window (#1089)
- **prom:** push request window into no-match metadata discovery scans (#1088)

## [v1.7.0] — 2026-06-25

### Added

- **api:** add /info metadata + optimization fingerprint endpoint (#1082)
- **schema:** configurable storage_policy + MergeTree settings on auto-created tables (#1081)

### Fixed

- **chclient:** re-key query_id on columnar row-path fallback to avoid CH 216 (#1086)
- **release:** maintenance preflight waits for CI to finish instead of snapshotting (#1083)
- **traceql:** push time bound into compare scan + root leg, not above the join (#1080)
- **chopt:** probe CH version over the default connection so a missing otel DB no longer pins 24.8 (#1079)

## [v1.6.1] — 2026-06-25

### Added

- **chopt:** composable auto token in CERBERUS_CH_OPTIMIZATIONS (#1076)
- **optcorpus:** capture cerberus-side rejections in the router corpus (#1065)
- **routerrules:** detection-fidelity benchmark + degradation sweep (#1063)
- **routerrules:** concrete 5-rule ruleset + harness + chDB-parity CI fix (#1062)
- **routerrules:** generic router-rules catalog + offline analysis engine (#1060)

### Fixed

- **release:** maintenance preflight excludes de-gated informational lanes (#1077)
- **routerrules:** gate route_a_memory_near_cap on the configured cap, not the corpus p95 (#1066)
- **e2e:** reconcile Traces-Drilldown init-race 400 when both bodies are lost (#1070)
- **routerrules:** wrap integer CH columns to match Go scan types (strict clickhouse-go) (#1064)
- **traceql:** bound compare() query memory to avoid 2GiB ClickHouse OOM (#1059)

### CI

- **lint:** exclude .claude worktrees from golangci-lint scan (#1071)
- **release:** auto-retire the out-of-window release line on a new minor (active EOL) (#1072)

### Documentation

- theme-aware README hero via <picture> (#1074)
- **readme:** branded hero banner + regrouped badges (#1073)
- forbid "pre-existing" as an escape hatch for leaving bugs unfixed (#1069)
- **release:** define the maintenance support-window / EOL policy (latest 3 minor lines) (#1068)
- **coverage:** reframe PromQL start()/end() rejection as permanent parity (#1061)

## [v1.6.0] — 2026-06-25

### Added

- **optcorpus:** capture cerberus-side rejections in the router corpus (#1065)
- **routerrules:** detection-fidelity benchmark + degradation sweep (#1063)
- **routerrules:** concrete 5-rule ruleset + harness + chDB-parity CI fix (#1062)
- **routerrules:** generic router-rules catalog + offline analysis engine (#1060)

### Fixed

- **routerrules:** gate route_a_memory_near_cap on the configured cap, not the corpus p95 (#1066)
- **e2e:** reconcile Traces-Drilldown init-race 400 when both bodies are lost (#1070)
- **routerrules:** wrap integer CH columns to match Go scan types (strict clickhouse-go) (#1064)
- **traceql:** bound compare() query memory to avoid 2GiB ClickHouse OOM (#1059)

### CI

- **lint:** exclude .claude worktrees from golangci-lint scan (#1071)
- **release:** auto-retire the out-of-window release line on a new minor (active EOL) (#1072)

### Documentation

- theme-aware README hero via <picture> (#1074)
- **readme:** branded hero banner + regrouped badges (#1073)
- forbid "pre-existing" as an escape hatch for leaving bugs unfixed (#1069)
- **release:** define the maintenance support-window / EOL policy (latest 3 minor lines) (#1068)
- **coverage:** reframe PromQL start()/end() rejection as permanent parity (#1061)

## [v1.5.0] — 2026-06-24

### Added

- **optcorpus:** record routing decision + cost-grid for route A/B calibration (stage 0) (#1053)

### Fixed

- remediate verified audit findings (#1046)
- **promql:** pass TimeUnix through scalar-wrapped rate arm in range joins (#1045)
- **api:** harden Loki/Tempo HTTP surface against POST + DoS vectors (#1049)
- **chart:** per-head PDB + auto-derived GOMEMLIMIT for split mode (#1040)
- **e2e:** re-provision Grafana after split-mode datasource rewrite (#1037)

### Performance

- **chsql:** push inner-scan time bound on range query lowerings (#1048)

### CI

- **release:** support maintenance-line (release/X.Y.x) hotfix publishing (#1054)
- **pr-label:** self-healing backfill + shared mapping (#1051)
- **mutation:** skip gremlins matrix on non-release PRs (aggregator passes through) (#1052)
- **release:** publish on merge of a validated release PR, not on raw tag (#1044)
- **release:** make opening a release PR label-triggered (#1039)
- **e2e:** isolate split_isolation in its own dashboard shard (#1038)
- **e2e:** run the FULL matrix (split + crawl) on release PRs (#1036)

## [v1.4.0] — 2026-06-22

### Added

- **chart:** split mode — isolated per-head deployments (no proxy) (#1031)
- **api:** O(output) drain counter + falsifiable bounds-drain regression harness (#1030)
- **config:** add CERBERUS_ENABLED_HEADS per-head toggle (#1029)

### Fixed

- **test:** thread a time window into the TraceQL property harness (#1032)
- **config:** default-on per-query sample budget at 5M (#1028)
- **tempo:** bound /api/search drain with SQL trace-limit + window pushdown (#1027)

## [v1.3.0] — 2026-06-19

### Added

- **config:** accept humanized byte sizes (2Gi) for memory caps, BWC-preserving (#1017)

### Fixed

- **telemetry:** apply CERBERUS_LOG_LEVEL to the OTLP slog bridge (stop debug leaking to otel_logs) (#1018)

### CI

- **release:** make release tooling backport-aware (maintenance lines + :latest guard) (#1019)

## [v1.2.0] — 2026-06-19

### Added

- **chclient:** surface ch-go telemetry on cerberus's own telemetry (#1007)

### Fixed

- **loki:** tail drops overflow rows when a poll window exceeds the limit (#1011)
- **release:** gate strictly on main HEAD fully settled green (#1008)

### Documentation

- collapse native-upstream roadmap into a single note (uses-today + positioning) (#1014)
- **roadmap:** mark 5A external-table push DEFERRED — no qualifying call-site (#1010)
- native-CH roadmap execution addendum (code-now + ambitious chase) (#1009)

### Dependencies

- bump `github.com/ClickHouse/ch-go` 0.71 → 0.72, which exposes the client-side query telemetry surfaced in #1007 (#1005)

## [v1.1.0] — 2026-06-19

### Added

- **ci:** manual prepare-release workflow + generator (#1003)
- **chopt:** generate opt feature table from registry + drift gate (#998)
- **config:** generate docs/configuration.md from viper config + CI drift gate (#1000)
- **promql:** adopt native timeSeriesChangesToGrid/ResetsToGrid (25.9) (#990)
- **chclient:** columnar query_range matrix decode via ch-go (flag-gated) (#983)

### Fixed

- **e2e:** gate showcase probes on seed-fixture signal to kill unless-panel flake (#993)
- **e2e:** stop the false-positive DiskPressure breadcrumb mislabelling (#992)
- **test:** serialize chDB engine access to stop SIGABRT in result.Free (#984)

### Performance

- **solver:** share immutable off-spine in plan slicing (copy-on-write) (#988)

### Changed

- **chopt:** adopt columnar decode as a CH_OPTIMIZATIONS feature, drop standalone env (#989)
- **promql:** pure polymorphic range-lowering dispatch (no nil-check) (#986)

### CI

- **forbid-skip:** assert-from-source doc-count gate; fix forbid-skip 6->5 + layer 12->13 drift (#997)
- add internal/external link + doc-to-code reference gates (#999)
- **clickhouse:** central versions.yaml SoT + version-sync gate (#995)
- **e2e:** cache Playwright chromium across e2e shards (#994)
- **forbid-skip:** drop the wording-tests vocabulary scan, keep the five behavioural checks (#991)
- **e2e:** free runner disk before the stack to stop DiskPressure evictions (#981)

### Documentation

- **changelog:** restructure pre-1.1.0 — backfill v1.0.1/v1.0.2, stage [Unreleased] (#1004)
- fix configuration.md anchor links broken by generator (#1000) (#1001)
- sync docs to code ahead of v1.1.0 (feature table, COW, dead links, counts) (#996)
- native-ClickHouse roadmap + staged timeSeriesIncreaseToGrid contribution (#982)

## [v1.0.2] — 2026-06-18

### Added

- **ClickHouse-optimization suite + auto-picker.** A cohesive optimization
  layer driven by two knobs: `CERBERUS_CH_OPTIMIZATIONS` (`auto` | `off` |
  comma-separated feature ids, default `auto`) and
  `CERBERUS_CH_OPTIMIZATIONS_MODE` (`permissive` | `enforcing`, default
  `permissive`). At startup cerberus probes `SELECT version()` once and resolves
  an immutable enabled-set: under `auto` it enables every **stable** feature the
  server supports and never an experimental one; an explicit list honours the
  mode for unsupported features (WARN+skip vs FATAL) and a typo'd id is always
  fatal. The seeded registry: `aggregation_in_order` (24.8, stable, auto-enabled —
  stamps `optimize_aggregation_in_order=1` on sort-key-prefix GROUP BY plans),
  `condition_cache` (25.3, stable — stamps `use_query_condition_cache=1` on
  predicate-stable read paths), and `ts_grid_range` (25.6, experimental,
  explicit-only). Everything is version-safe: a feature whose floor exceeds the
  connected server is simply not enabled, so cerberus keeps emitting its
  24.8-safe SQL. See [`docs/clickhouse-optimizations.md`](docs/clickhouse-optimizations.md).
- **Async `system.query_log` performance-corpus reconciler**
  (`CERBERUS_CH_OPT_CORPUS_ENABLED`, off by default; `CERBERUS_CH_OPT_CORPUS_INTERVAL`,
  `CERBERUS_CH_OPT_CORPUS_SINK_PATH`). A bounded background reconciler joins
  recently-dispatched cerberus query_ids back to `system.query_log` for their
  server-side cost (read rows/bytes, duration, memory, ProfileEvents) and
  appends `(shape-id, opts, timings)` tuples to a durable JSONL sink an operator
  can mine. Production-only (chDB has no `system.query_log`); errors are logged,
  never fatal. The dispatch seam is non-blocking and O(1) (a single buffered
  channel send into a fixed-size circular ring), so it never serializes the
  prom/loki/tempo heads or taxes the data plane; the `system.query_log` scan is
  resource-capped (`max_execution_time`, `max_threads=1`, low `priority`,
  row/byte read limits) so it cannot starve data-plane queries.

### Deprecated

- **`CERBERUS_EXPERIMENTAL_TS_GRID_RANGE`** is soft-deprecated in favour of
  `CERBERUS_CH_OPTIMIZATIONS` (list `ts_grid_range`). It keeps working — it is
  re-routed through the optimization resolver (under `auto`: explicit `true`
  force-enables, `false` force-disables, unset has no effect; any explicit
  `CERBERUS_CH_OPTIMIZATIONS` choice — a list **or** the `off` kill-switch —
  overrides the legacy flag, so `off` stays absolute) — and emits a one-time
  startup deprecation warning.

### Changed

- **Per-query instrumentation** (query_id / `log_comment` shape id) and a
  ClickHouse settings map, plus the `aggregation_in_order` optimization. (#978)
- `histogram_quantile` phi-domain handling (+/-Inf out of range) and
  `vector(scalar)` vector-typing fixes. (#974)

## [v1.0.1] — 2026-06-18

### Added

- **Publishable cerberus Helm chart + OCI release pipeline**, exposing the full
  `CERBERUS_*` config surface, prod-HA typed values with ClickHouse co-location,
  and a chart-validate / kubeconform / helm-docs drift gate. (#962, #968)

### Fixed

- Restore integer per-head admission caps with bool aliases. (#973)
- `on()`/`ignoring()` one-to-one binop leaking non-matching labels; vector-join
  dropping operand `MetricName`/`TimeUnix` (code-47). (#971)
- Uniform boolean parsing (1/0/true/false) across all `CERBERUS_*` env vars.

## [v1.0.0] — 2026-06-17

First general-availability release. Cerberus is a drop-in Prometheus /
Loki / Tempo HTTP gateway for ClickHouse: each head parses with its
reference upstream parser, lowers to a shared plan IR, runs a rule-based
optimizer, and emits parameterised ClickHouse SQL — so Grafana, alerting,
and CLI tooling see three normal datasources speaking unmodified PromQL /
LogQL / TraceQL.

**Wire-format API stability.** The three upstream HTTP surfaces cerberus
serves are the 1.0 compatibility contract and follow semantic versioning
from here. The query languages are the upstream parsers' own, so they
track upstream. The `CERBERUS_*` configuration surface is stable;
additive changes only within 1.x.

This is a young, actively-developed project: a confident 1.0 because the
behaviour is held to reference engines by differential harnesses on every
merge — not because every edge is explored. Two areas carry honestly lower
confidence and are called out below.

### Capabilities at 1.0

- **PromQL** scored against the third-party CNCF / PromLabs
  [PromQL Compliance Tester](https://github.com/prometheus/compliance) —
  574/574 cases passing against a real Prometheus, no allow-list — plus
  subqueries, `histogram_quantile` over classic and native histograms,
  `predict_linear` / `holt_winters`, `@start()` / `@end()`,
  `group_left` / `group_right`, and the full instant + range-query surface.
- **LogQL** diffed against a real Loki on Grafana's own `pkg/logql/bench`
  corpus: pipeline stages (`| json` / `| logfmt` / `| pattern` / `| unpack`
  / `| line_format` / `| label_format` / …), metric queries, structured
  metadata, and the `/labels` / `/series` / `/index/stats` metadata surface.
- **TraceQL** diffed against a real Tempo: structural operators, nested-set
  intrinsics in `| select(...)`, set ops, `group` / `coalesce`, the metrics
  pipeline, and the `/api/search` + tag-discovery surface.
- **Coverage** ([`docs/coverage.md`](docs/coverage.md)): 226 of 228
  catalogued symbols supported across the three heads, 2 intentional
  parity rejections (bare `start()` / `end()`), **zero** wrong-rejections.
- **OpenTelemetry-native** schema (the `clickhouseexporter` table shape),
  with resource attributes projected as Prometheus labels and the
  `CERBERUS_SCHEMA_*` overrides for non-default layouts.
- **Operations**: `ReplicatedMergeTree` / `Replicated`-database schema
  bootstrap (`CERBERUS_AUTO_CREATE_SCHEMA`), per-head ClickHouse circuit
  breakers, OTLP self-telemetry export, `/readyz` / `/healthz` probes, and
  the full ClickHouse connection surface (TLS, timeouts, pool sizing).
- **Performance**: single-pass prefix-sum range aggregation, sharded
  pushdown solver, PREWHERE promotion + late materialisation, metadata
  fan-in batching, and an optional experimental native-rate path
  (`CERBERUS_EXPERIMENTAL_TS_GRID_RANGE`, off by default) — all held
  against regression by the compute-fan-out perf-guard ratchets.

### Changed since the v1.0.0-rc series

- **Metadata endpoints scan the full `[start,end]` window.** `/api/v1/series`,
  `/labels`, and `/label/<name>/values` enumerate every series/label/value
  with any sample in the requested window instead of an instant staleness
  window at `now`, fixing intermittent empty results for late-arriving
  (delta-temporality) data.
- **Instant range-vector queries anchor to `time=T`**, not ClickHouse
  wall-clock, closing an intermittent empty-window class.
- **GCP / cloud metric-name translation**: slash-containing OTel names,
  `histogram_quantile` over `sum_over_time` of delta-histogram buckets,
  aggregated-range ÷ scalar, and standalone `_sum` / `_count`-suffixed
  gauges all resolve.
- **Resource attributes as Prometheus labels** (env / namespace / pod /
  cluster) with bounded query-time memory.
- **Replicated schema**: emit explicit bare `ReplicatedMergeTree` under a
  `Replicated` database; cold-cluster boot creates the database itself
  instead of fatally exiting.
- **Full ClickHouse connection configuration** surface exposed (TLS,
  read timeout, pool limits).

### Known limitations (honest at 1.0)

- **TraceQL conformance is the lightest of the three heads.** There is no
  third-party TraceQL conformance suite; its corpus is cerberus-owned
  author-written TXTAR diffed against a real Tempo, so its breadth is
  author-bounded rather than reference-derived. Raising TraceQL's
  confidence is the top post-1.0 item. See
  [`docs/compatibility.md`](docs/compatibility.md).
- **Cerberus is a query gateway, not a store.** It runs no ingestion and
  caches nothing (only the `/readyz` TTL); bring your own ClickHouse and
  OTel pipeline.
- **Per-head circuit-breaker recovery may briefly flap** as HALF-OPEN
  probes re-converge after a ClickHouse restart ([#94]).

## [v1.0.0-rc.1]

The first published release candidate on the `v1.0.0` line — the core
slice plus the advanced-QL surface. This was an early cut: the three
heads parse → lower → execute and the differential harnesses gate every
merge, but the surface was still evolving. The `rc.2` → `rc.9`
prereleases that followed (replicated-schema bootstrap, resource-attribute
labels, the perf collapses, and the GCP / metadata query-translation
fixes) are summarised under [v1.0.0] above and listed individually on the
[releases page](https://github.com/tsouza/cerberus/releases).

### Added

- TraceQL nested-set intrinsics in `| select(...)` — the projection Grafana Traces Drilldown's "Structure" tab sends (`… | select(status, resource.service.name, name, nestedSetParent, nestedSetLeft, nestedSetRight)`) now works end-to-end instead of 422ing. A new `chplan.NestedSetAnnotate` node recomputes reference Tempo's ingest-time nested-set numbering at query time (recursive CTE over the `(TraceId, SpanId, ParentSpanId)` adjacency; DFS bounds per `assignNestedSetModelBoundsAndServiceStats` semantics: counter from 1, root parent `-1`, disconnected spans `0/0/0`, counter continues across multiple roots; sibling order is `(Timestamp, sipHash64(SpanId))` since OTel-CH does not record Tempo's ingest order). `/api/search` responses now surface user-selected attribute values inside `spanSets[].spans[].attributes` (OTLP `intValue` for nested-set intrinsics, `stringValue` otherwise, lowercased `status` / `kind` enum casing per Tempo's wire encoding) and populate the per-span `name` field when `select(name)` requests it — exactly reference Tempo's placement. Two more latent bugs on the same Drilldown path are fixed: mixed structural/plain `||` arms are now column-aligned (ClickHouse rejected the positional `UNION DISTINCT` with code 258), and structural-join wrap subqueries expose the columns `select()` can read (`StatusCode`, `SpanAttributes`, …) so `{A} >> {B} | select(status)` resolves. The PLAIN-FILTER arm gets the same plumbing: the optimizer's `ProjectionPushdown` expression walker now descends into every child-bearing `chplan.Expr` kind (`FieldAccess` sources, `Subscript`, `Lambda` bodies, the map-carrier nodes, `NestedArrayExists` values — plus the `NestedArrayExists.Column` string carrier), so `{ status = error } | select(span.http.method, resource.service.name)` no longer prunes `SpanAttributes` out of the narrowed scan (ClickHouse error 47 → HTTP 502 on the showcase "select / by / coalesce" panel).

- Sort-key-aware filter emission + `PREWHERE` promotion. The chsql emitter now fuses `Filter(Scan)` into a single `SELECT … FROM <table> [PREWHERE …] WHERE …` and partitions conjuncts into a sort-prefix bucket / skip-index bucket / rest, then promotes cheap predicates that touch no wide column into `PREWHERE` when the projection reads any wide column. ~219 existing TXTAR fixtures across `test/spec/{chsql,promql,logql,traceql,optimizer}` were re-emitted; the diff is a pure structural rewrite (one less subquery layer, predicates reordered by sort-key rank, optional `PREWHERE` split) and the rendered SQL is semantically equivalent. 29 of the re-emitted fixtures now carry a `PREWHERE` clause. New unit tests cover the predicate classifier (`prewhere_test.go`); new `test/spec/codegen/prewhere/` fixtures pin the four codegen-only behaviours (wide-column-excluded, partial-promotion, no-wide-no-promotion, sort-prefix-order).

#### Advanced QL

The advanced-QL surface: PromQL subqueries (P0 4.1–4.11), `predict_linear` / `holt_winters` / `@start()` / `@end()`, `histogram_quantile` over both classic and native (exp) histograms, `group_left` / `group_right` cardinality edges; LogQL `| unpack`, `| pattern`, `| line_format`, `| decolorize`, `| label_format` template stages with Loki template funcs, `bytes_*` alignment, `/api/v1/tail` WebSocket, `/labels`, `/label/.../values`, `/series`, `/detected_fields`, `/patterns`, `/index/stats`, `/index/volume`; TraceQL `status = error` / `kind = client` enum statics, `sum / avg / max / min` over inner attributes, link traversal + span-event queries, set ops, `group / coalesce` pipeline elements, `histogram_over_time`, MetricsPipeline lowering, Tempo `/api/search/recent`, `/api/search/tags`, `/api/search/tag/<n>/values`, `/api/metrics/query_range`. The Tempo `unsafe.Pointer` shim is retired via the [`tsouza/tempo:cerberus-accessors`](https://github.com/tsouza/tempo/tree/cerberus-accessors) fork; the OTel CH Exporter schema is the source of truth via the [`tsouza/opentelemetry-collector-contrib:cerberus-ddl`](https://github.com/tsouza/opentelemetry-collector-contrib/tree/cerberus-ddl) fork (no hand-maintained DDL).

#### PromQL

- Fold scalar-only PromQL in Go for Grafana's health probe (`1+1`-style queries). [#95]
- `chplan.RangeWindow.OuterRange` + `Identity` for subquery emit. [#98]
- Step-grid SQL emission for matrix-shape `RangeWindow`. [#101]
- Wire matrix `RangeWindow` through `chclient.Sample` shape (P0 4.4). [#104]
- Lower subquery over range-vector calls — `max_over_time(rate(m[5m])[1h:5m])` (P0 4.6). [#107]
- Pin optimizer "no mis-rewrite" on matrix `RangeWindow` (P0 4.9). [#109]
- Subquery roadmap + `Lower()` docs (P0 4.11). [#110]
- Subquery E2E + Playwright coverage (P0 4.10). [#111]
- `/api/v1/format_query` + `/api/v1/parse_query` handlers. [#114]
- `/api/v1/query_exemplars` handler. [#137]
- `group_left` / `group_right` cardinality + extra-label edges. [#144]
- `predict_linear`, `holt_winters`, `@start()` / `@end()` modifiers. [#159]
- `histogram_quantile` on classic histograms. [#170]
- `histogram_quantile` on native (exp) histograms. [#171]

#### LogQL

- Point stale "not yet supported" LogQL messages at the implemented stages. [#118]
- `| line_format` + `| decolorize` as Go-side post-process. [#124]
- Handle nil predicate from no-op stages; `line_format` / `decolorize` handler tests. [#127]
- TXTAR fixtures for `| line_format` and `| decolorize`. [#128]
- `| label_format` rename + template stages. [#130]
- Expose Loki template funcs in `| line_format` / `| label_format`. [#132]
- `/index/stats` + `/index/volume` handlers. [#141]
- `| unpack` + `| pattern` parser stages. [#142]
- `/labels`, `/label/values`, `/series`, `/detected_fields`, `/patterns` handlers. [#151]
- `bytes_*` alignment + `/api/v1/tail` WebSocket. [#157]

#### TraceQL

- Lower `status` / `kind` static literals (P0 6). [#96]
- Lower `sum` / `avg` / `max` / `min` over inner attribute (P0 7). [#99]
- `/api/search/recent` + `chplan.OrderBy` IR node. [#123]
- Cover `/api/search/recent` handler edges. [#126]
- `/api/search/tags` + `/api/search/tag/<name>/values`. [#150]
- `MetricsPipeline` lowering — `rate` / `*_over_time` → `Aggregate(Scan(traces))`. [#153]
- Set ops (`&&`, `||`, `~`) + `group` / `coalesce` pipeline elements. [#156]
- `MetricsAggregate` IR + `RangeWindow` over metric-shape input. [#160]
- `/api/metrics/query_range` handler. [#163]
- Link traversal + span-event queries. [#169]
- `histogram_over_time(attr)` lowering + emission. [#173]

#### Schema source-of-truth (plus the `tsouza/opentelemetry-collector-contrib` fork)

- Wire `tsouza/opentelemetry-collector-contrib:cerberus-ddl` via `replace`. [#154]
- Mirror upstream OTel CH Exporter columns (exp_histogram + missing classic histogram fields). [#158]
- Wrap upstream OTel CH Exporter DDL via the `schema/ddl` package. [#161]
- `CERBERUS_AUTO_CREATE_SCHEMA` env-gated startup hook. [#166]
- Refactor `harness/prometheus-compliance` to seed via `schema/ddl` package. [#167]
- Refactor `test/e2e` to seed via `schema/ddl` package + Go fixture inserts. [#168]
- Self-contained `otel-collector` + `sample-app` for real E2E data. [#172]

#### Tooling, CI, repo hygiene

- Daily Dependabot for upstream parsers + auto-merge. [#100]
- Bump Playwright deps. [#102]
- Align markdown tables for MD060 (markdownlint v0.40). [#105]
- Don't advance `:latest` on prereleases + SLSA attestation. [#112]
- Defer P0 3 (k3s otel-collector) + P0 5 (recursive `>>` / `<<`). [#113]
- Align indented table that PR #105 missed. [#117]
- Consolidate lint into one job + add `bodyclose`, `errorlint`. [#119]
- Switch `auto-merge-deps` to `workflow_run` trigger. [#120]
- Bump the github-actions group across 1 directory with 10 updates. [#121]
- SQL-builder evaluation (R6.0) recommends custom builder. [#125]
- Align CLAUDE.md + roadmap with R6.0 custom-builder choice. [#129]
- Scaffold public `chsql.Builder` + `QueryBuilder` (R6.1). [#131]
- Fuzz + perf-benchmark workflow scaffolds. [#133]
- Scaffold local Go PromQL evaluator. [#134]
- Pattern-based optimizer `Rule` API scaffold. [#135]
- Scaffold differential-testing harness. [#136]
- Port `emitScan` / `Filter` / `Project` / `Limit` to Builder (R6.2). [#138]
- Plan to fork upstream Tempo, retire `unsafe.Pointer` shims. [#139]
- Port `emitAggregate` + `emitAggFunc` to Builder (R6.3). [#140]
- Wire `tsouza/tempo:cerberus-accessors` fork via `replace` directive. [#143]
- Run dashboard E2E on merge-to-main only, drop PR trigger. [#145]
- Actually use `QueryBuilder` for R6.2 / R6.3 ports + repo audit. [#146]
- Retire `unsafe.Pointer` + reflect shims via `tsouza/tempo` accessors. [#148]
- Tighten no-raw-SQL rule to forbid `Builder.WriteSQL` clause keywords. [#149]
- `forbidigo` lint forbids `unsafe.Pointer` + `reflect.FieldByName` in `internal/traceql`, `internal/api/tempo`. [#152]
- Plan 6 scalability levers. [#155]
- Add lefthook pre-commit + commit-msg hooks (formatters only; CI owns validation). [#162]
- Drop empty `pkg/` — cerberus is a service, not a library. [#165]

#### Core slice

The seed (PR1–PR7 + admin + v0.1.0) plus M1–M4 (full PromQL / LogQL / TraceQL parsing → lowering → execution) + corpus expansion (TXTAR 122 → 166 fixtures, ~280 new unit-test sub-cases, E2E HTTP 12 → 26, Playwright 10 → 19 scenarios).

#### PromQL (M1.1 – M1.7)

- Real `RangeWindow` SQL emission via the promshim-clickhouse windowed-array idiom (`groupArray` + `arraySort` + `arrayFilter` + `arrayPopBack/Front` for counter-reset deltas). [#40]
- `BinaryExpr` lowering: scalar/vector arithmetic and pow / mod. [#41]
- Instant-vector functions: `abs`, `ceil`, `floor`, `round`, `sqrt`, `exp`, `ln`, `log2`, `log10`, `sgn`. [#42]
- Aggregation completeness: `without (...)` (new `chplan.MapWithoutKeys`), `stddev`, `stdvar`, `group`, parameterised `quantile(phi, ...)`. [#43]
- `offset` and `@` modifiers thread through `RangeWindow.Offset` / `End` plus a `Timestamp <= anchor` predicate on instant-vector queries. [#44]
- Vector matching: default + `on(...)` + `ignoring(...)` via the new `chplan.VectorJoin` (per-series argMax + INNER JOIN). [#45]
- Comparison ops + `bool` modifier (Filter shape vs `toFloat64(...)` Project). [#48]
- Clamp family and 2-arg `round(v, to_nearest)`. [#49]

#### Prom HTTP API (M2.1 – M2.7)

- Real per-step bucketing in `/api/v1/query_range` with 5-min lookback. [#50]
- Aggregate result shaping — Sample-shape Project on top of `chplan.Aggregate` so `sum by (job)` etc. flow through the existing chclient decoder. [#52]
- `/api/v1/labels`, `/api/v1/label/{name}/values`, `/api/v1/series` with UNION ALL across metric tables. [#51]
- `/api/v1/metadata` sourcing `MetricDescription` + `MetricUnit` from each table. [#53]
- `X-Prometheus-API-Version` + `X-Cerberus-CH-Millis` debug headers via a header-stamping middleware that times each CH call into a request-scoped counter; `match[]` selector support on `/labels` and `/label/.../values`. [#54]

#### LogQL (M3.1 – M3.5)

- `schema.Logs` + `chplan.LineContent`; stream selectors (`{job="api"}`) and the line-filter family (`|=` / `!=` / `|~` / `!~`) with chained-filter AND-folding and `or`-disjunction. [#55]
- Label filters (`| label="val"` / `| label=~"r"`); `BinaryLabelFilter` and `LineFilterLabelFilter` share the same `*labels.Matcher`-based lowering helper. [#58]
- Metric form: `rate({...}[5m])`, `count_over_time(...)`, `bytes_rate(...)`, `bytes_over_time(...)`. New `log_rate` emitter binds `range_seconds` via a `?` placeholder rather than Sprintf'ing it inline. [#61]
- Aggregations: `sum(rate(...))`, `avg by (job) (count_over_time(...))`, `sum without (pod) (...)`, with stddev / stdvar / group / quantile parity to PromQL. [#62]
- Loki HTTP `query` + `query_range` handlers; metric queries return Prom-style matrix/vector, log queries return Loki "streams" shape. [#63]

#### TraceQL (M4.1 – M4.5)

- `schema.Traces` + `chplan.FieldAccess` for dotted-path attribute references; SpansetFilter with intrinsic resolution (`duration`, `name`, `kind`, `status`, `statusMessage`, `parent`, scoped `trace:id` / `span:id`) and scope-prefixed paths (`resource.` → ResourceAttributes, `span.` → SpanAttributes). [#64]
- Direct structural ops `>` (parent of) and `<` (child of) via `chplan.StructuralJoin` rendering an INNER JOIN of two span subqueries on `(TraceId, ParentSpanId)`. [#65]
- `| count() > 0` aggregate + scalar-filter wrapping; reuses the M1.4 `chplan.Aggregate` shape. [#66]
- `| select(span.x, resource.y)` projection: reflects out `SelectOperation.attrs` (Tempo keeps it on an unexported field) and emits one column per requested attribute aliased to its TraceQL name. [#70]
- Tempo HTTP API: `/api/echo`, `/api/status/version`, `/api/search?q=<TraceQL>`, `/api/traces/{id}`. trace-by-id skips the parser and builds the chplan tree directly. Tempo's distinct error envelope (`{"traceID":"","spanID":"","error":true,"message":"..."}`) drives Grafana's "trace not found" UI. [#71]

#### Test corpus expansion

- TraceQL TXTAR fixtures grow from 8 to 26 — boolean `||`, regex / not-regex matchers, every intrinsic (`name`, `kind`, `statusMessage`, `parent`, scoped `trace:id` / `span:id`), span-attribute scoping variants, scalar-filter thresholds, and resource-scoped select projection. [#72]
- chsql TXTAR fixtures grow from 15 to 29 — direct tests for every chplan IR node (VectorJoin, StructuralJoin, MapWithoutKeys, LineContent variants, parameterised `quantile`, RangeWindow with `Offset` + LogQL `log_rate`, FieldAccess, FuncCall). [#74]
- Meaningful Grafana Playwright scenarios for all three datasources: LogQL streams + metric, TraceQL search + traceByID, richer PromQL (rate matrix + labels + metric names). Per-signal seed files (`otel_logs.sql`, `otel_traces.sql`). [#76]
- Cerberus-side HTTP integration tests for every shipped surface: Prom rate / labels / label-values, Loki streams + metric, Tempo echo / version / search / trace-by-id (found + not-found). [#77]

#### Engineering / CI

- Required-status checks: `check`, `lint`, `dashboard` (full-stack k3d + cerberus + Grafana + Playwright smoke). `enforce_admins: true`; `gh pr merge --admin` is forbidden. [#56, #59, #60]
- Compatibility harness drops the `pull_request` trigger initially; runs nightly + on `main` push as informational baseline. [#56]
- Hard rule established: no `fmt.Sprintf` (or string concatenation) for ClickHouse SQL going forward; existing emitter Sprintf is grandfathered until the typed-builder port replaces it. [#57]
- SQL-builder evaluation: a written security + impact + build-vs-buy analysis recommends third-party (`huandu/go-sqlbuilder` + cerberus extension layer), custom (`internal/chsql.Builder`), or defer. [#73]
- `internal/engine/` ExecutionEngine framework scoped with the same evaluation-first pattern: audit pipeline divergence across 5 callsites before any code lands; recommendation among (a) Build, (b) Partial — helpers-only extraction, (c) Defer. [#75]

### Changed

- `QueryBuilder.Limit(int64)` and Builder API refactors to thread typed clauses through the chplan emitter (R6.2 / R6.3 audit). [#138, #140, #146]
- Migrate test seeders (`harness/prometheus-compliance`, `test/e2e`) off hand-rolled `*.sql` files onto the upstream-derived `schema/ddl` package. [#167, #168]

### Security

- Bump `apache/thrift` v0.22.0 → v0.23.0 (CVE-2026-41602). [#164]

### Infrastructure

- `tsouza/tempo:cerberus-accessors` fork wired via `replace` to retire the `unsafe.Pointer` shim ([#143]); shim removed in [#148]; `forbidigo` gate added in [#152].
- `tsouza/opentelemetry-collector-contrib:cerberus-ddl` fork wired via `replace` so the OTel CH Exporter DDL is the source of truth (no hand-maintained schema). [#154]
- Lefthook pre-commit + commit-msg hooks (formatters only; CI owns validation). [#162]
- `auto-merge-deps` switched to `workflow_run` trigger; `dashboard` job moved to merge-to-main only. [#120, #145]
- Self-contained k3s deployment: per-node OTel Collector DaemonSet + gateway Deployment + sample-app `telemetrygen` for real E2E data. [#172]

### Documentation

- New **per-function / per-construct coverage matrix** ([`docs/coverage.md`](docs/coverage.md)), the user-facing answer to "does cerberus support the queries my dashboards run?". Every PromQL function / aggregation / operator / modifier, every LogQL stage / aggregation / filter, and every TraceQL intrinsic / metrics-op (228 symbols across the three heads) is listed with an honest support status — Supported, Supported (experimental), Supported (cerberus extension), or Rejected (parity with reference). The tables are generated from the `test/surface-parity/inventory.json` conformance ledger (`scripts/gen-coverage.py`), translating the ledger's machine-readable `parity-accept` / `parity-reject` / `wrong-accept` / `wrong-reject` classes into user-facing support language. Current coverage: 226 of 228 symbols supported, 2 intentional parity rejections (bare `start()` / `end()`), and **zero** wrong-rejections. Linked from the README documentation index.

- **`docs/test-strategy.md` layer map + CI-gate inventory reconciled with reality.** The map is now 12 layers (was understated at 11): added Layer 6d (the function-surface parity ledger — `test/surface-parity/` + `test/rejection-parity/` + `test/inventory/`) and Layer 12 (compute fan-out guards — the static fan-out lint, per-construct scaling harness, cardinality / scale-wall / solver-decision ratchets, and the corpus profiler). The CI-gate table now lists every job that runs — including the previously-omitted `compatibility/promql-surface`, `compatibility/prometheus-forced-route`, `perf-guards`, `perf-profile`, `startup-bench`, and `coverage` lanes — with each one's accurate required-vs-informational status (the eleven required checks are spelled out explicitly).

- **Operations: circuit-breaker blast radius documented.** [`docs/operations.md`](docs/operations.md) now spells out that the ClickHouse circuit breaker is a *single* per-`Client` breaker shared across all three API heads **and** the `/readyz` pinger, so one trip 503s every head and flips `/readyz` red (evicting the pod under Kubernetes) — an all-or-nothing, whole-replica coupling operators must tune against. The per-query wall-clock timeout (`CERBERUS_QUERY_TIMEOUT`) is cross-referenced as the separate bound for slow-but-healthy queries, closing the documented "no query deadline" gap.

- **Configuration file documented.** [`docs/configuration.md`](docs/configuration.md) gains a "Configuration file (optional)" section describing the viper loader's optional `cerberus.yaml` (probed in `.` then `/etc/cerberus`), the env > file > default precedence, and the missing-or-malformed-is-tolerated contract. The stale "there is no YAML file to load" claim in `configuration.md` and `operations.md` is corrected.

- **Native-rate parity prose reconciled** (`operations.md`). The dual-emit ULP-divergence statement now cites the test-enforced bound — at most two cells diverge, each by no more than 1 ULP (`maxDualEmitUlpDivergentCells = 2`) — and the observed pinned-fixture count (8 of 9 cells bit-identical), replacing the unverified "16/18" figure. `performance.md`'s `perf-guards` lane is corrected from "required" to its actual informational status.

### Known gaps captured at the core-slice point

Tracked at the time the core slice landed; the advanced-QL work above
delivers most of these. The remainder are honest gaps still to close:

- PromQL: `topk` / `bottomk` / `count_values` (output-shape changes).
- LogQL: `| json`, `| logfmt`, `| regexp` parser stages; `unwrap`-based ops.
- TraceQL: recursive structural ops `>>` / `<<` and sibling ops.

### Known limitations / experimental notes (RC1 posture)

RC1 is an early, experimental cut. The differential harnesses gate every
merge, but correctness, performance, and operational behaviour are still
being shaken out — **validate cerberus against your own corpus before
pointing anything real at it** (see the README warning). The
maintainer-accepted caveats specific to this candidate:

- **TraceQL conformance is the weakest of the three heads.** PromQL is
  scored against the third-party CNCF / PromLabs
  [PromQL Compliance Tester](https://github.com/prometheus/compliance) and
  LogQL against a real reference Loki seeded from Grafana's own
  `pkg/logql/bench` corpus, but **there is no third-party TraceQL
  conformance suite** to draw on. The TraceQL harness diffs against a real
  reference Tempo, yet its corpus is author-written cerberus-owned TXTAR, so
  its breadth is author-bounded rather than reference-derived. Raising
  TraceQL's confidence is the top post-RC1 improvement item. See
  [`docs/compatibility.md`](docs/compatibility.md#traceql--cerberus-owned-driver)
  for the per-head confidence table and the full reasoning.

- **Per-head circuit-breaker isolation is in place but not fully hardened
  ([#94]).** The single `chclient.Client` holds a registry of breakers —
  one per data-plane head (`prom` / `loki` / `tempo`) plus a dedicated
  `probe` breaker for `/readyz` — so one head tripping OPEN no longer 503s
  the others or evicts the pod (see
  [`docs/operations.md`](docs/operations.md#clickhouse-circuit-breaker) for
  the blast-radius contract). Full isolation and independent-recovery
  hardening is post-RC1 work: after a ClickHouse restart, recovery may
  briefly flap as the per-head HALF-OPEN probes re-converge. This is being
  improved separately and is a known experimental rough edge, not a
  blocker.

- **Not production-ready.** Cerberus remains experimental and under active
  development; the surface is evolving and breaking changes are expected.
  Do not stand it in for a running Prometheus / Loki / Tempo deployment
  without first evaluating it against your own queries and data.

## v0.1.0 — Seed (pre-release history, not tagged)

The seed series (PR1–PR7 + admin + roadmap) that predates the published
`v1.0.0-rc.*` tags:

- Module `github.com/tsouza/cerberus` on `go 1.26.2` with the `replace github.com/hashicorp/memberlist => github.com/grafana/memberlist@…` hygiene fix.
- Shared plan IR (`internal/chplan`), ClickHouse SQL emitter (`internal/chsql`), TXTAR spec runner under `test/spec/`.
- Rule-based optimizer (`internal/optimizer`) with three rules: filter fusion, constant folding, projection pushdown.
- PromQL vertical slice (`internal/promql/lower.go`) covering instant vector selectors, label matchers (eq / ne / regex), range vectors (placeholder SQL), and aggregations (`sum`, `count` with `by(…)`).
- HTTP API surface (`internal/api/prom`) for `/api/v1/query` + `/api/v1/query_range` (range_range returns a single point until full `RangeWindow` lowering lands in M1.1).
- CH client wrapper (`internal/chclient`) over `clickhouse-go/v2` with a testcontainers integration test.
- CI: two-job workflow (`check` + `lint`), commitlint relaxed for Dependabot, markdownlint, mutation testing (gremlins) on a nightly cron.
- Branch protection on `main`: required checks, linear history, no force pushes / deletions.

[v1.0.0]: https://github.com/tsouza/cerberus/releases/tag/v1.0.0
[v1.0.0-rc.1]: https://github.com/tsouza/cerberus/releases/tag/v1.0.0-rc.1
