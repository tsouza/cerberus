package prom

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/api/attrmap"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	promparser "github.com/prometheus/prometheus/promql/parser"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
)

// maxMetricCandidatesPerQuery bounds how many matcher variants the
// fan-in batched metadata endpoints (/api/v1/series, /api/v1/labels,
// /api/v1/label/<name>/values) fold into a single combined ClickHouse
// query (task #71).
//
// Why a cap: the fan-in batching collapses the H×matcher variant
// fan-out into ONE combined UNION-ALL query (N round-trips → 1). Each
// variant lowers to a full Sample-projecting / matched-row SELECT — a
// multi-line statement with its own PREWHERE / WHERE / window clauses.
// The metrics-explorer "every published metric" probe (and the
// home/drilldown bulk load) send hundreds-to-thousands of match[]
// selectors at once; each fans out to its classic-histogram companions.
// UNION-ALL'ing that many full SELECTs blows the rendered SQL text past ClickHouse's
// `max_query_size` (256KB default) — the exact failure that 502'd the
// first un-bounded fan-in attempt (PR #790) at byte position 262124.
//
// The cap chunks the variant set into ⌈N/cap⌉ combined queries, each well
// under the 256KB ceiling, merged through the same Go dedup the single-
// query path uses. Typical requests (a handful of variants) stay one
// round-trip — the win is preserved; only pathologically broad requests
// fan to a few bounded queries, still ≪ the per-variant round-trip count.
//
// Sizing: a lowered matcher SELECT on the default OTel schema renders to
// ~1KB now that internal/promql/lower.go::metricNamePredicate emits the
// candidate set as a flat parameterized `MetricName IN (?,…)` (PR #795)
// rather than the old inline OR-chain (~3KB/arm — the per-arm blowup that
// actually killed #790). 128 arms × ~1KB ≈ 130KB of arm text plus
// UNION-ALL glue — comfortably under the 256KB ceiling even when arms run
// ~50% wider on a custom schema. The rendered-size guard below
// (maxRenderedQueryBytes) is the belt-and-suspenders: it re-checks each
// built chunk's actual byte length and splits further if a pathological
// schema still breaches the budget, so correctness never depends on the
// arm-count heuristic alone.
const maxMetricCandidatesPerQuery = 128

// maxRenderedQueryBytes is the byte budget the rendered-size guard
// enforces on every combined query the batched endpoints build. It sits
// below ClickHouse's default `max_query_size` (256KB / 262144 bytes) with
// headroom for wider custom schemas: a combined query whose BOUND size
// (placeholder SQL with every `?` replaced by its inlined arg literal —
// see boundQueryBytes) exceeds this budget is split further (down to a
// single arm) so no query ever approaches the CH ceiling for ANY request,
// however broad.
//
// This is the guard the first fan-in attempt (PR #790) lacked: it relied
// on the arm-count cap alone, and a wide-schema / heavily-underscored
// probe rendered arms fat enough to cross 256KB even under the cap. The
// guard makes the bound unconditional — correctness over the perf win:
// a pathologically broad request degrades to a few bounded queries (still
// ≪ N round-trips), never a 502.
//
// The budget is measured against the BOUND query size, not the compact
// placeholder SQL: clickhouse-go/v2 inlines positional args client-side
// (no native bound-param channel), so the bytes CH's max_query_size counts
// are the literal-substituted query. Measuring `len(placeholderSQL)` alone
// — as the original #71 guard did — undercounted the wire size by the
// entire arg-literal payload, which is exactly how the #799 502 on
// `otelcol_process_runtime_total_sys_memory_bytes` slipped past the guard
// in CI yet 502'd against real clickhouse-server in compose-smoke.
const maxRenderedQueryBytes = 200 * 1024

// chunkMatcherVariants splits the matcher-variant slice into chunks of at
// most maxMetricCandidatesPerQuery so each combined query the batched
// endpoints build starts well under ClickHouse's max_query_size. A slice
// at or below the cap returns a single chunk (the typical one-round-trip
// case); only an over-cap set fans into ⌈len/cap⌉ chunks. The
// rendered-size guard (buildBoundedChunkSQL) may split any of these chunks
// further at build time. Returns nil for an empty input so callers
// short-circuit without issuing a query.
func chunkMatcherVariants(variants []string) [][]string {
	if len(variants) == 0 {
		return nil
	}
	if len(variants) <= maxMetricCandidatesPerQuery {
		return [][]string{variants}
	}
	chunks := make([][]string, 0, (len(variants)+maxMetricCandidatesPerQuery-1)/maxMetricCandidatesPerQuery)
	for i := 0; i < len(variants); i += maxMetricCandidatesPerQuery {
		end := min(i+maxMetricCandidatesPerQuery, len(variants))
		chunks = append(chunks, variants[i:end])
	}
	return chunks
}

// renderedSQLBytes returns the byte length of the statement `combine`
// produces for the given matcher-subquery arms — measured as the size
// ClickHouse actually PARSES, not the size of the placeholder SQL.
//
// chDB-lenient-vs-prod-strict gap (the #799 502): clickhouse-go/v2 speaks
// the native protocol, which has no server-side bound-parameter channel —
// the driver substitutes every positional `?` with its rendered literal
// CLIENT-SIDE before the query reaches the server (lib/column bind path).
// So the bytes CH parses, and the bytes its `max_query_size` (256KB)
// ceiling counts, are the placeholder SQL with every `?` REPLACED by its
// argument literal — not the compact `?`-carrying string `combine`
// returns. A heavily-underscored gauge metric like
// `otelcol_process_runtime_total_sys_memory_bytes` fans out to a 2^6
// dotted-candidate × histogram-companion arm set, and each arm binds its
// candidate powerset as `MetricName IN (?,…)`; the placeholder SQL stays
// ~1KB/arm (the args ride the `[]any` channel, invisible to a `len(sql)`
// probe), but once the driver inlines ~thousands of candidate string
// literals the wire query crosses 256KB at parse position ~262142 and CH
// rejects it with code 62 "Max query size exceeded" — a 502 the old
// `len(sql)` guard could never see because it measured the wrong string.
// chDB masks this entirely (its bind path tolerates the oversize), which
// is why only the real-clickhouse-server compose-smoke reproduced it.
//
// We add the per-arg inlined-literal cost so the guard measures the bound
// query the driver transmits, and buildBoundedChunkSQL splits on the real
// figure.
func renderedSQLBytes(arms []chsql.Frag, combine func([]chsql.Frag) (string, []any, int)) int {
	sql, args, _ := combine(arms)
	return boundQueryBytes(sql, args)
}

// boundQueryBytes estimates the byte length of the query ClickHouse parses
// after clickhouse-go/v2 inlines the positional args client-side: the
// placeholder SQL plus, for each `?`, the extra bytes its rendered literal
// occupies beyond the single `?` it replaces. The estimate is a safe
// over-approximation (it never undercounts the wire size), so the
// rendered-size guard errs toward smaller, safer chunks rather than
// shipping an oversize query CH would 502 on.
func boundQueryBytes(sql string, args []any) int {
	total := len(sql)
	for _, a := range args {
		// Each arg replaces one `?` (1 byte) with its rendered literal.
		total += argLiteralBytes(a) - 1
	}
	return total
}

// argLiteralBytes returns an upper bound on the byte length of the literal
// clickhouse-go/v2 renders for one bound arg. String args dominate the
// series/metadata fan-out (metric-name + label-key candidates); they render
// as `'<value>'` with each quote/backslash byte-doubled by escaping, so the
// worst case is `2*len + 2` (every byte escaped, plus the surrounding
// quotes). Non-string args (ints, the empty-string sentinel, time bounds)
// are bounded by a small constant — generous enough that no realistic
// numeric/temporal literal undercounts.
func argLiteralBytes(a any) int {
	if s, ok := a.(string); ok {
		return 2*len(s) + 2
	}
	const nonStringLiteralBudget = 40
	return nonStringLiteralBudget
}

// buildBoundedChunkSQL renders the matcher-variant arms of ONE arm-cap
// chunk into one or more (sql, args) combined statements, each guaranteed
// under maxRenderedQueryBytes — the rendered-size guard (task #71
// redesign). `combine` takes a slice of matcher-subquery arm Frags and
// returns the combined statement (the per-endpoint projection over the
// UNION-ALL of those arms).
//
// The common case — a chunk whose rendered SQL fits the budget — returns
// exactly one statement (one round-trip). Only a chunk that still renders
// oversize (a pathologically wide custom schema where even ≤cap arms blow
// the budget) is split: the arms are halved recursively until each
// sub-chunk fits, or down to a single arm (which is emitted as-is even if
// it alone exceeds the budget — a single matcher SELECT can't be split
// further, and CH will surface its own max_query_size error rather than
// cerberus silently dropping it). Correctness over the perf win: the
// caller's Go dedup folds the overlapping sub-chunk results safely.
func buildBoundedChunkSQL(arms []chsql.Frag, combine func([]chsql.Frag) (string, []any, int)) []renderedQuery {
	if len(arms) == 0 {
		return nil
	}
	if len(arms) == 1 || renderedSQLBytes(arms, combine) <= maxRenderedQueryBytes {
		sql, args, physicalScans := combine(arms)
		return []renderedQuery{{sql: sql, args: args, physicalScans: physicalScans}}
	}
	mid := len(arms) / 2
	left := buildBoundedChunkSQL(arms[:mid], combine)
	right := buildBoundedChunkSQL(arms[mid:], combine)
	return append(left, right...)
}

// renderedQuery is one combined (sql, args) statement the batched
// endpoints execute. buildBoundedChunkSQL returns a slice of these so the
// caller runs each as its own round-trip and merges the results.
// physicalScans is the statement's physical-table scan count — one per
// matcher arm's merge() member — which the caller stamps as the
// data-shard fan-out weight (chclient.WithDataShardFanoutMultiplier): a
// chunk of up to maxMetricCandidatesPerQuery arms is the widest statement
// this head dispatches, and charging it as one scan would let several of
// them admit concurrently on a multi-data-shard deployment.
type renderedQuery struct {
	sql           string
	args          []any
	physicalScans int
}

// handleLabels implements GET /api/v1/labels — distinct label names across
// all metric tables, plus the synthetic `__name__` for the metric-name
// dimension. Optional `match[]` selectors narrow the result to labels of
// the matched series only.
// parseMetadataWindow extracts the optional `start` / `end` parameters
// shared by the metadata endpoints (/series, /labels, /label/<name>/values).
// r.ParseForm must already have run. Both bounds are optional; an absent
// one returns zero-time, which promql.LowerMetadataRange treats as "no
// bound on that side" (whole-table scan, matching reference Prometheus's
// min/max-retention default). A malformed value is the 400 bad_data
// upstream's parseTimeParam answers, in the parameter's envelope. The
// returned [start,end] is the closed window a metadata enumeration scans —
// it must NOT be collapsed to an instant staleness window at `end`, which
// silently drops any series/label/value whose only sample sits earlier in
// the window.
func parseMetadataWindow(r *http.Request) (start, end time.Time, err error) {
	start, err = parseTimeParam(r, "start", time.Time{})
	if err != nil {
		return time.Time{}, time.Time{}, invalidParamError(err, "start")
	}
	end, err = parseTimeParam(r, "end", time.Time{})
	if err != nil {
		return time.Time{}, time.Time{}, invalidParamError(err, "end")
	}
	return start, end, nil
}

// defaultMetadataLookback bounds the absent-window metadata-discovery scan
// when the operator has not stated the deployment's retention.
//
// Reference Prometheus answers a windowless /api/v1/label/<l>/values,
// /labels and /series over the ENTIRE queryable range (web/api/v1/api.go
// defaults start to MinTime and end to MaxTime) — every name / value /
// series still inside retention. Grafana's metric / label pickers send no
// start/end under the common "On dashboard load" variable refresh, so
// without a default the discovery arms enumerate every metric name / label
// key ever written (the prod full-column scan this bound targets).
//
// What the bound buys differs per arm, and mostly it is not partition
// pruning. A windowless request is nowAnchored, and the three
// now-anchored arms (metricNamesSQL, unionLabelNamesSQL,
// unionLabelValuesSQL) emit no WHERE at all: the horizon rides as
// `GROUP BY <series keys> HAVING max(TimeUnix) >= start`, an aggregate
// predicate ClickHouse serves from the proj_series aggregating projection
// instead of the fact table. `end` is unused there: a request without one
// has no upper bound (Prometheus reads a missing end as its maximum time), so
// a sample at any time at or after start counts, future-dated ones included.
// The one exception is the resource-label
// arm (unionResourceLabelNamesSQL), which has no now-anchored form and
// takes the derived [start,end] as a literal WHERE — that arm, and the
// !nowAnchored path where a request supplies its own finite range, are
// the only places the bound turns into MergeTree partition pruning.
//
// The horizon is a SCAN BOUND, and any scan bound below the deployment's
// real retention omits names / values / series that reference Prometheus
// would return — a metric quiet for longer than the bound disappears from
// Grafana's pickers. Cerberus cannot discover the real retention: nothing
// it can read proves what ClickHouse physically holds (CERBERUS_SCHEMA_TTL
// is a no-op unless auto-create is on, and its DDL is CREATE TABLE IF NOT
// EXISTS, so it never reaches a table an OTel collector already created).
// So this constant is a judgement call, and 14d is where the line sits:
// long enough to cover a metric idle across a deploy freeze or a
// low-traffic environment's weekend, short enough that the projection read
// stays bounded. A SHORTER fallback (1h/6h/24h) prunes harder but starts
// dropping ordinarily-quiet metrics.
// An operator whose retention exceeds 14d states it via
// CERBERUS_PROM_METADATA_LOOKBACK, which is the only way to make the
// answer complete with respect to what ClickHouse actually holds.
const defaultMetadataLookback = 14 * 24 * time.Hour

// metadataLookback is the effective absent-window horizon: the configured
// [Handler.MetadataLookback] when set, otherwise [defaultMetadataLookback].
func (h *Handler) metadataLookback() time.Duration {
	if h.MetadataLookback > 0 {
		return h.MetadataLookback
	}
	return defaultMetadataLookback
}

// boundMetadataWindow applies the retention-horizon lookback when a
// metadata request carries NO window (both bounds zero) — the Grafana
// variable-query case. A request that supplies either bound is honored
// verbatim: a one-sided window stays deliberately open-ended, matching
// reference Prometheus's MinTime/MaxTime default and the matched-path
// semantics in promql.wrapMetadataFullRange. Both the no-match arms
// (metadataWindowPred) and the matched path (promql.LowerMetadataRange)
// consume the returned [start,end], so wiring this once at the handler
// covers every discovery shape.
func (h *Handler) boundMetadataWindow(start, end time.Time) (time.Time, time.Time) {
	if start.IsZero() && end.IsZero() {
		end = time.Now().UTC()
		start = end.Add(-h.metadataLookback())
	}
	return start, end
}

func (h *Handler) handleLabels(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, ErrBadData, err)
		return
	}
	matchers := r.Form["match[]"]

	startT, endT, err := parseMetadataWindow(r)
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}
	// nowAnchored mirrors handleLabelValues: with no explicit upper bound the
	// effective window ends "now", so the label-name fan-out routes onto the
	// proj_series projection via the aggregate-only HAVING bound. A
	// user-supplied finite [start,end] keeps the exact WHERE-bounded scan.
	nowAnchored := endT.IsZero()
	startT, endT = h.boundMetadataWindow(startT, endT)

	ctx, cancel := h.metadataContext(r)
	defer cancel()
	var names []string
	if len(matchers) == 0 {
		names, err = h.fetchLabelNames(ctx, startT, endT, nowAnchored)
	} else {
		names, err = h.fetchLabelNamesMatched(ctx, matchers, startT, endT, nowAnchored)
	}
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}

	// Wire-format contract: Prometheus emits `"data":[]` (not null) when
	// the result set is empty. JSON-marshalling a nil []string yields
	// `null`, which Grafana's discovery probes reject.
	if names == nil {
		names = []string{}
	}
	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data:   names,
	})
}

// handleLabelValues implements GET /api/v1/label/<name>/values.
//
// For the synthetic `__name__` label we union the `MetricName` column
// across metric tables. For other labels we read `Attributes[<name>]` and
// drop the empty-string sentinel.
//
// Optional `start` / `end` parameters bound the closed [start,end] window
// the `match[]` enumeration scans (promql.LowerMetadataRange). A value is
// returned if it appears on any series with a sample ANYWHERE in that
// window — not just within a staleness lookback at `end`. Without the
// bounds the scan covers the whole table. (Reference Prometheus matches
// label values over the full [start,end] metadata range; an instant
// staleness window would drop a value whose only sample sits early in the
// range — the rc.9 /series window-drop bug, same class.)
func (h *Handler) handleLabelValues(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New("missing label name"))
		return
	}
	if !format.IsPromLabelName(name) {
		writeError(w, http.StatusBadRequest, ErrBadData,
			fmt.Errorf("invalid label name %q", name))
		return
	}
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, ErrBadData, err)
		return
	}
	matchers := r.Form["match[]"]

	// `start` / `end` are optional on label/values; when present they bound
	// the closed [start,end] window the matcher enumeration scans (see
	// parseMetadataWindow + promql.LowerMetadataRange). Missing values fall
	// through as zero-time (no bound on that side — whole-table scan).
	startT, endT, err := parseMetadataWindow(r)
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}
	// nowAnchored is true when the request supplies no explicit upper bound,
	// so the effective window's end is "now or open" — the case where the
	// metric-name enumeration can answer exactly from the max(TimeUnix)
	// aggregating projection (max(TimeUnix) >= start ⇔ a sample exists at or
	// after start, the window having no upper bound). A user-supplied finite
	// end stays on the exact WHERE-bounded scan.
	nowAnchored := endT.IsZero()
	startT, endT = h.boundMetadataWindow(startT, endT)

	ctx, cancel := h.metadataContext(r)
	defer cancel()
	var values []string
	if len(matchers) == 0 {
		values, err = h.fetchLabelValues(ctx, name, startT, endT, nowAnchored)
	} else {
		values, err = h.fetchLabelValuesMatched(ctx, name, matchers, startT, endT, nowAnchored)
	}
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}

	// Wire-format contract: Prometheus emits `"data":[]` (not null) when
	// no values match. JSON-marshalling a nil []string yields `null`,
	// which Grafana's label/values probe rejects.
	if values == nil {
		values = []string{}
	}
	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data:   values,
	})
}

// MetricMetaEntry is one entry in the per-metric metadata array Prometheus
// emits from /api/v1/metadata. Cerberus typically emits one entry per
// metric; a name that appears under multiple types (e.g. a sum-table
// metric written with both IsMonotonic values) yields one entry per
// type, matching the Prometheus wire format's per-metric entry slice.
type MetricMetaEntry struct {
	Type string `json:"type"`
	Help string `json:"help"`
	Unit string `json:"unit"`
}

// handleMetadata implements GET /api/v1/metadata — per-metric type / help /
// unit, sourced from the OTel `MetricDescription` and `MetricUnit` columns.
// Type is derived from the source table — gauge / counter / histogram —
// with the sum table further split on `IsMonotonic`: per the
// OTel→Prometheus compatibility spec a non-monotonic Sum (UpDownCounter)
// maps to Prom type "gauge", not "counter".
//
// The `metric` query parameter names a key of the unfiltered answer
// ([metadataFamilyKey]) and restricts the result to the entry under that
// key, empty when there is none; `limit` caps the number of metrics
// returned (per Prom convention).
func (h *Handler) handleMetadata(w http.ResponseWriter, r *http.Request) {
	metricName := r.URL.Query().Get("metric")
	limitStr := r.URL.Query().Get("limit")

	// /api/v1/metadata takes no time params (upstream Prometheus accepts
	// only `metric` + `limit`), so it would otherwise GROUP BY MetricName
	// over every partition on every call. Bound it to the same default
	// retention-horizon window the discovery handlers use so the per-table
	// metadata fan-out partition-prunes too.
	startT, endT := h.boundMetadataWindow(time.Time{}, time.Time{})
	// /api/v1/metadata supplies no explicit end, so its window always ends
	// "now" — the now-anchored case that routes onto proj_metric_metadata via
	// the aggregate-only HAVING bound (see metricMetaSQL).
	ctx, cancel := h.metadataContext(r)
	defer cancel()
	rows, err := h.fetchMetricMeta(ctx, metricName, startT, endT, true)
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}

	// Group by family key; each family gets a slice of entries. A filtered
	// request reads every stored name its key can stand for, so only the
	// rows keyed by the requested name answer it.
	grouped := make(map[string][]MetricMetaEntry, len(rows))
	for _, row := range rows {
		name := metadataFamilyKey(row, h.Schema)
		if metricName != "" && name != metricName {
			continue
		}
		grouped[name] = append(grouped[name], MetricMetaEntry{
			Type: row.Type,
			Help: row.Description,
			Unit: row.Unit,
		})
	}

	if limitStr != "" {
		limit, err := parseLimit(limitStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, ErrBadData, err)
			return
		}
		grouped = truncateMetadata(grouped, limit)
	}

	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data:   grouped,
	})
}

// metadataFamilyKey returns the key /api/v1/metadata answers the family of
// row under: the wire spelling of its stored name ([format.WireMetricName]),
// so OTel-dotted metric names (`http.server.duration`) surface as the
// underscored form `/api/v1/label/__name__/values` advertises, and for a
// classic histogram the spelling of its companion series less the suffix
// ([wireHistogramBase]).
func metadataFamilyKey(row chclient.MetricMetaRow, s schema.Metrics) string {
	if row.Type == string(model.MetricTypeHistogram) {
		return wireHistogramBase(row.Name, s)
	}
	return format.WireMetricName(row.Name)
}

// metricMetaSpec is one (table, reported type) arm of the metadata
// fan-out. A non-nil monotonic narrows the arm to rows whose
// IsMonotonic column matches — the sum table holds both OTel
// monotonic Sums (Prom counters) and non-monotonic Sums /
// UpDownCounters, which the OTel→Prometheus compatibility spec maps
// to Prom type "gauge".
type metricMetaSpec struct {
	table     string
	kind      string
	monotonic *bool
}

func (h *Handler) fetchMetricMeta(ctx context.Context, metricName string, start, end time.Time, nowAnchored bool) ([]chclient.MetricMetaRow, error) {
	monotonic, nonMonotonic := true, false
	specs := []metricMetaSpec{
		{table: h.Schema.GaugeTable, kind: "gauge"},
	}
	if h.Schema.IsMonotonicColumn != "" {
		// Split the sum table by monotonicity: monotonic Sums are Prom
		// counters; non-monotonic Sums (OTel UpDownCounters — queue
		// depths, in-flight gauges, pool sizes) are Prom gauges.
		// Reporting them as counters makes consumers like Grafana's
		// Metrics Drilldown wrap them in rate(), which renders a
		// meaningless flat-0 preview.
		specs = append(
			specs,
			metricMetaSpec{table: h.Schema.SumTable, kind: "counter", monotonic: &monotonic},
			metricMetaSpec{table: h.Schema.SumTable, kind: "gauge", monotonic: &nonMonotonic},
		)
	} else {
		// Fallback for schema overrides whose sum table has no
		// IsMonotonic column: without the discriminator every sum-table
		// metric reports as counter (the pre-split behaviour).
		specs = append(specs, metricMetaSpec{table: h.Schema.SumTable, kind: "counter"})
	}
	specs = append(specs, metricMetaSpec{table: h.Schema.HistogramTable, kind: "histogram"})

	var out []chclient.MetricMetaRow
	for _, spec := range specs {
		sql, args, physicalScans := h.metricMetaSQL(ctx, spec.table, metricName, spec.monotonic, start, end, nowAnchored)
		// Engine bypass: one table per spec today, counted so a widened
		// statement can never under-charge the data-shard fan-out gate.
		rows, err := h.Client.QueryMetricMeta(chclient.WithDataShardFanoutMultiplier(ctx, physicalScans), sql, spec.kind, args...)
		if err != nil {
			return nil, classifyMetadataError(err)
		}
		out = append(out, rows...)
	}
	return out, nil
}

// monotonicPred builds the IsMonotonic filter Frag for metricMetaSQL's
// counter/gauge split, and whether it belongs in HAVING or WHERE.
//
// nowAnchored selects an aggregate-only `any(IsMonotonic)` predicate
// (monotonicity is invariant per metric name, the same assumption
// any(MetricDescription)/any(MetricUnit) already lean on). proj_metric_metadata
// carries this aggregate for the sum table (see internal/schema/ddl's
// isMonotonicColumn widening), so this HAVING routes to the projection the
// same way the max(TimeUnix) HAVING in metricMetaSQL does. A raw WHERE
// IsMonotonic predicate would NOT route — ClickHouse cannot serve a raw
// column filter from an aggregating projection that doesn't carry the raw
// column — and falls back to full-scanning the fact table: confirmed on a
// live deployment via EXPLAIN, 262130/262130 granules with WHERE vs 128/128
// with this HAVING form.
//
// !nowAnchored already commits to a WHERE-bounded scan rather than the
// projection (see metricMetaSQL), so a bare boolean-column predicate there
// costs nothing extra.
func monotonicPred(col string, monotonic, nowAnchored bool) (pred chsql.Frag, useHaving bool) {
	if nowAnchored {
		pred = chsql.Call("any", chsql.Col(col))
	} else {
		pred = chsql.Col(col)
	}
	if !monotonic {
		pred = chsql.Not(pred)
	}
	return pred, nowAnchored
}

// metricMetaSQL builds the per-table metadata SQL. The result columns are
// (MetricName, MetricDescription, MetricUnit), ordered by MetricName. When
// metricName is empty we list all distinct metrics; otherwise we filter to
// the stored names a `__name__` equality on metricName selects
// ([promql.MetricNameEqualityFilter]). Those hold every stored name of the
// family keyed metricName ([metadataFamilyKey]). An equality selects every
// stored name the wire spells as its value ([format.WireMetricName]). A
// classic-histogram base is keyed by the spelling of its companions less
// the suffix, and the equality candidates of a companion that end in the
// suffix are, less it, equality candidates of the key, so the equality
// selects the base too. The filter can also hold stored names keyed by
// another spelling — metricName itself, or a base whose companions the
// wire spells as stored — whose rows handleMetadata drops. A non-nil
// monotonic adds a `IsMonotonic` / `NOT IsMonotonic` predicate (combined
// via AND with the metric-name filter when both are present).
//
// The window is applied in one of two shapes, picked by nowAnchored (mirroring
// metricNamesSQL):
//
//   - nowAnchored (the /api/v1/metadata listing, which takes no time params, so
//     its window always ends "now"): the bound is an aggregate-only
//     `HAVING max(TimeUnix) >= <start>`. The window has no upper bound, so the
//     metric-NAME set this returns is exact — a name passes iff it has a
//     sample at or after start, future-dated ones included. The description/unit pick
//     is the honest caveat: unlike the WHERE-bounded form, this `GROUP BY
//     MetricName` carries no time filter (the HAVING gates which names pass, not
//     which rows the aggregate sees), so any(MetricDescription) / any(MetricUnit)
//     draw from the metric's ALL-TIME rows rather than just the window's. For a
//     metric whose description/unit is constant (the overwhelmingly common case)
//     the pick is identical either way; for one whose metadata varied over time
//     the arbitrary pick can differ from the windowed form's. This is not new
//     nondeterminism — any() was already an arbitrary pick on main — only its
//     row pool widened from the window to all-time (arguably more correct for
//     metric-level metadata). The payoff: the pure `GROUP BY MetricName` +
//     aggregate HAVING routes to the proj_metric_metadata aggregating
//     projection — turning the whole-table group into a tiny projection read.
//     The sum table's monotonic filter uses the same aggregate-only shape —
//     `HAVING any(IsMonotonic) [= | != ...]` rather than a raw WHERE — so it
//     ALSO routes to the projection (see monotonicPred); proj_metric_metadata carries
//     any(IsMonotonic) for exactly that reason. A raw WHERE metric-name
//     filter still keeps that one arm off the projection (there is no
//     per-name projection key to serve an exact-match lookup from), so only
//     the metricName == "" shape routes — but that is the hot, unfiltered
//     Grafana listing call this optimization targets. (Before the
//     any(IsMonotonic) widening, a raw WHERE IsMonotonic here silently fell
//     back to a full scan of the fact table — confirmed on a live deployment
//     via EXPLAIN: 262130/262130 granules vs 128/128 once routed.)
//   - !nowAnchored (a user-supplied finite [start,end]): the closed
//     WHERE-bounded window is kept (a historical window cannot be answered
//     exactly from per-name max alone), and partition pruning bounds the scan.
func (h *Handler) metricMetaSQL(ctx context.Context, table, metricName string, monotonic *bool, start, end time.Time, nowAnchored bool) (string, []any, int) {
	nameCol := h.Schema.MetricNameColumn
	descCol := h.Schema.MetricDescriptionColumn
	unitCol := h.Schema.MetricUnitColumn

	anyCall := func(col string) chsql.Frag {
		return chsql.Call("any", chsql.Col(col))
	}

	sb := chsql.NewQuery().
		Select(chsql.Col(nameCol), anyCall(descCol), anyCall(unitCol)).
		From(chsql.PhysicalTable(table)).
		GroupBy(chsql.Col(nameCol))

	if nowAnchored {
		if since := h.metadataSincePred(ctx, start); since != nil {
			sb.Having(since)
		}
	} else if pred := h.metadataWindowPred(ctx, start, end); pred != nil {
		sb.Where(pred)
	}

	if monotonic != nil {
		pred, useHaving := monotonicPred(h.Schema.IsMonotonicColumn, *monotonic, nowAnchored)
		if useHaving {
			sb.Having(pred)
		} else {
			sb.Where(pred)
		}
	}

	if metricName != "" {
		// A now-anchored window has no upper bound, so the name resolution
		// behind a name holding U+FFFD reads none either.
		resolutionEnd := end
		if nowAnchored {
			resolutionEnd = time.Time{}
		}
		filter := promql.MetricNameEqualityFilter(metricName, []string{table}, h.Schema, start, resolutionEnd)
		sb.Where(chsql.UnderSchemaStrategies(h.metricsStrategies(ctx), func(b *chsql.Builder) { _ = b.Expr(filter) }))
	}
	sb.OrderBy(chsql.Col(nameCol), false)
	return sb.BuildCounted()
}

// parseLimit decodes the `limit` query parameter — a positive integer.
func parseLimit(raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, errors.New("'limit' must be a non-negative integer")
	}
	return n, nil
}

// truncateMetadata trims the metadata map to at most `limit` metric keys
// (in alphabetic order to make the truncation deterministic).
func truncateMetadata(in map[string][]MetricMetaEntry, limit int) map[string][]MetricMetaEntry {
	if limit <= 0 || len(in) <= limit {
		return in
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string][]MetricMetaEntry, limit)
	for _, k := range keys[:limit] {
		out[k] = in[k]
	}
	return out
}

// handleSeries implements GET /api/v1/series. Each matcher in `match[]`
// is expected to be a single VectorSelector; the union of distinct label
// sets across all matchers is returned (Prom convention: each entry
// includes the synthetic `__name__` label).
func (h *Handler) handleSeries(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, ErrBadData, err)
		return
	}
	matchers := append([]string(nil), r.Form["match[]"]...)
	if len(matchers) == 0 {
		writeError(w, http.StatusBadRequest, ErrBadData, errors.New("no match[] parameter provided"))
		return
	}

	// Grafana's `label_values(metric, label)` template vars and panel
	// series probes pass the dashboard time range as start/end. Honour it
	// as the closed enumeration window — evaluating /series at wall-clock
	// `now` with a 5m staleness window (the pre-fix behaviour) silently
	// dropped any series whose newest sample was older than 5m (late
	// delta-temporality ingestion), so the env dropdown flapped empty.
	startT, endT, err := parseMetadataWindow(r)
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}
	// nowAnchored mirrors handleLabels / handleLabelValues: with no explicit
	// upper bound the effective window ends "now", so any name enumeration the
	// matcher fan-out needs can answer from the max(TimeUnix) aggregating
	// projection instead of a WHERE-bounded scan.
	nowAnchored := endT.IsZero()
	startT, endT = h.boundMetadataWindow(startT, endT)

	// Upstream's series parses every selector before it reads anything, and
	// answers a bad one in the `match[]` parameter's envelope.
	for _, m := range matchers {
		if _, err := h.parseMatchSelector(r.Context(), m); err != nil {
			h.respondError(r.Context(), w, invalidParamError(err, "match[]"))
			return
		}
	}

	// Matcher fan-out — `expandBareHistogramMatcher` (classic-histogram
	// companion variants). The dotted-storage candidates a Prom-grammar
	// name could be stored under are NOT expanded here: they are resolved
	// one level down, inside the lowering, by the predicate-level
	// `__name__` fan-out (internal/promql.metricNamePredicate), which
	// renders the whole candidate set as a single flat `MetricName IN (?,…)`
	// on each arm. See [expandSeriesMatchers] for why the matcher-string
	// layer is the wrong place to spend it.
	//
	// Fan-in batching (task #71): the H (and matcher) variant set is
	// collapsed into ONE combined CH round-trip instead of one round-trip
	// per variant. Each variant lowers to a Sample-projecting SELECT; the
	// arms are UNION-ALL'd into a single query whose row stream the Go
	// dedup below folds into distinct label sets — same series returned,
	// N round-trips → 1. Pathologically broad probes chunk into ⌈N/K⌉
	// bounded queries (still ≪ N); see fetchSeries.
	ctx, cancel := h.metadataContext(r)
	defer cancel()
	variants, err := h.expandMetadataMatchers(ctx, matchers, startT, endT, nowAnchored)
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}
	sets, err := runKnowingAbsentTables(ctx, h, func(ctx context.Context) ([]map[string]string, error) {
		return h.fetchSeries(ctx, variants, startT, endT)
	})
	if err != nil {
		h.respondError(r.Context(), w, err)
		return
	}

	seen := make(map[string]map[string]string)
	for _, lset := range sets {
		key := format.CanonicalKey(lset)
		if _, ok := seen[key]; !ok {
			seen[key] = lset
		}
	}

	out := make([]map[string]string, 0, len(seen))
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, seen[k])
	}

	writeJSON(w, http.StatusOK, Response{
		Status: "success",
		Data:   out,
	})
}

// fetchLabelNames unions the Attributes-map keys across the metric tables
// and prepends `__name__`. The returned slice is sorted + normalised to
// Prom's `[a-zA-Z_][a-zA-Z0-9_]*` label-name grammar — OTel telemetry
// stores dotted keys (`service.name`, `http.request.method`) that PromQL
// grammar forbids in identifier position; without the rewrite, panels
// doing `sum by (service_name)` silently produce empty matrices.
func (h *Handler) fetchLabelNames(ctx context.Context, start, end time.Time, nowAnchored bool) ([]string, error) {
	names, err := timeCH(ctx, func() ([]string, error) {
		return h.queryStringsDegradingUnknownTable(ctx, h.metricTables(), func(tables []string) (string, []any, int) {
			sql, physicalScans := h.unionLabelNamesSQL(ctx, tables, start, end, nowAnchored)
			return sql, nil, physicalScans
		})
	})
	if err != nil {
		return nil, classifyMetadataError(err)
	}
	collected := append([]string{model.MetricNameLabel}, names...)
	if h.resourceArmActive() {
		resNames, err := h.fetchResourceLabelNames(ctx, start, end)
		if err != nil {
			return nil, err
		}
		collected = append(collected, resNames...)
	}
	out := format.NormalizeLabelNames(collected)
	sort.Strings(out)
	return out, nil
}

// fetchResourceLabelNames returns the sanitized Prom label names for the
// allowlisted ResourceAttributes keys present across the metric tables.
// Each raw (dotted) resource key is intersected with the allowlist (nil
// allowlist = every key) and emitted in its dot->underscore sanitized form
// (the wire spelling operators see in Grafana). The caller folds these into
// the /labels listing alongside the Attributes keys + __name__.
func (h *Handler) fetchResourceLabelNames(ctx context.Context, start, end time.Time) ([]string, error) {
	resNames, err := timeCH(ctx, func() ([]string, error) {
		return h.queryStringsDegradingUnknownTable(ctx, h.metricTables(), func(tables []string) (string, []any, int) {
			sql, physicalScans := h.unionResourceLabelNamesSQL(ctx, tables, start, end)
			return sql, nil, physicalScans
		})
	})
	if err != nil {
		return nil, classifyMetadataError(err)
	}
	allow := h.resourceAllowSet()
	out := make([]string, 0, len(resNames))
	for _, k := range resNames {
		if allow != nil {
			if _, ok := allow[k]; !ok {
				continue
			}
		}
		// Skip keys already backed by a dedicated top-level column
		// (service.name → ServiceName): the dedicated path surfaces them,
		// so promoting them via the resource arm too would double-list the
		// label and diverge from reference Prometheus.
		if promql.DedicatedResourceLabelExcluded(h.Schema, k) {
			continue
		}
		out = append(out, format.OTelToPromLabel(k))
	}
	return out, nil
}

func (h *Handler) fetchLabelValues(ctx context.Context, name string, start, end time.Time, nowAnchored bool) ([]string, error) {
	if name == model.MetricNameLabel {
		return h.fetchMetricNameValues(ctx, start, end, nowAnchored)
	}
	values, err := timeCH(ctx, func() ([]string, error) {
		return h.queryStringsDegradingUnknownTable(ctx, h.metricTables(), func(tables []string) (string, []any, int) {
			return h.unionLabelValuesSQL(ctx, tables, name, start, end, nowAnchored)
		})
	})
	if err != nil {
		return nil, classifyMetadataError(err)
	}
	sort.Strings(values)
	return values, nil
}

// fetchMetricNameValues assembles `/api/v1/label/__name__/values` so
// that every advertised name is actually queryable — the catalog's
// invariant against the query surface (`/api/v1/query` with
// `{__name__="<advertised>"}` must return the metric's series).
//
// Two table groups feed the catalog with different name shapes:
//
//   - Gauge + sum tables store one wire-visible series per row; their
//     MetricNames surface under their wire spelling
//     ([normalizeMetricValues], [format.WireMetricName]), so dotted OTel
//     names like `k8s.node.cpu.usage` advertise as `k8s_node_cpu_usage` —
//     the selector lowering's MetricName candidate fan-out in
//     [internal/promql] resolves the underscored alias back to the dotted
//     storage rows — and a name no candidate reaches advertises as stored.
//
//   - The classic-histogram table stores ONE row per histogram sample
//     under the BARE base name, but the PromQL surface exposes that
//     row only as the three companion series `<base>_bucket` /
//     `<base>_count` / `<base>_sum` — a bare `{__name__="<base>"}`
//     selector routes to the gauge/sum tables (see
//     [schema.Metrics.TablesFor]) and returns empty. Reference
//     Prometheus behaves the same way: a classic histogram's
//     `__name__` values contain ONLY the suffixed forms, never the
//     bare family name. So each histogram-table base name expands to
//     exactly the three companion names and the bare name is dropped.
//
// The exponential-histogram and summary tables stay out of the catalog.
// The summary table has no lowering at all, and advertising names the
// query surface can't serve is exactly the bug this function's split
// shape exists to prevent. The query surface does serve an exponential
// histogram under its own name — a pinned selector and a regex `__name__`
// selector both read it — so leaving those names out of the catalog is a
// gap, which #4766 tracks.
func (h *Handler) fetchMetricNameValues(ctx context.Context, start, end time.Time, nowAnchored bool) ([]string, error) {
	bareTables, histogramTable := h.catalogNameTables()
	var values []string
	if len(bareTables) > 0 {
		bare, err := timeCH(ctx, func() ([]string, error) {
			return h.queryStringsDegradingUnknownTable(ctx, bareTables, func(tables []string) (string, []any, int) {
				return h.metricNamesSQL(ctx, tables, start, end, nowAnchored, nil)
			})
		})
		if err != nil {
			return nil, classifyMetadataError(err)
		}
		// Metric-name values take their wire spelling
		// ([format.WireMetricName]): OTel may store dotted forms
		// (`http.server.duration`) that advertise in the Prometheus
		// grammar.
		values = normalizeMetricValues(bare)
	}
	if histogramTable != "" {
		bases, err := h.histogramBaseNames(ctx, start, end, nowAnchored, nil)
		if err != nil {
			return nil, err
		}
		for _, base := range bases {
			values = append(values, wireSyntheticNames(base, h.Schema)...)
		}
	}
	// Cross-group dedupe: a sum-table counter that already carries a
	// companion-shaped name (`http_server_request_duration_count` from
	// the OTel-hostmetrics emitters) collides with the histogram
	// expansion of its base name; both spellings denote the same wire
	// series set, so one entry survives.
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out, nil
}

// histogramBaseNames enumerates the classic-histogram BASE names carrying data
// in [start,end], as stored. It is the one place
// the "which histogram families exist" question is answered: the `__name__`
// catalog expands these into the synthetic companion names it advertises, and
// the metadata matcher fan-out resolves unpinned `__name__` matchers against
// the same set, so the names a client can discover and the names a matcher can
// select are the same set by construction.
//
// The enumeration inherits the endpoint's bounded window — the request's own
// [start,end], or the default retention horizon when it supplied none (see
// boundMetadataWindow) — so it partition-prunes exactly like every other
// metadata arm. It returns nil when no distinct histogram table is configured.
//
// A finite window whose end is not in the past is enumerated with
// [Handler.metricNamesUpToEndSQL], which reads the newest sample per name
// from the metric tables' max(TimeUnix) projections and rechecks against the
// raw rows only the names whose newest sample lies after end. Grafana
// forwards the dashboard range on every metadata call and rounds its end up
// to the next snap boundary, so a relative range such as `now-30d .. now`
// arrives with an end at or after the server's wall clock and nowAnchored
// false. A sample after such an end is one a producer timestamped ahead of
// the server's clock, so the recheck's name set is usually empty. A window
// that ends in the past keeps the WHERE-bounded DISTINCT, where nearly every
// live name has a sample after end and the recheck would cover them all; a
// non-nil filter ([promql.HistogramBaseNameFilter], the names a matcher
// fan-out classifies) narrows it to the rows it keeps, so the MetricName key
// prunes the read to those names.
// Both shapes return exactly the names with a sample in [start, end] — with a
// filter, every one of them whose wire spelling the fan-out can ask about.
func (h *Handler) histogramBaseNames(ctx context.Context, start, end time.Time, nowAnchored bool, filter chplan.Expr) ([]string, error) {
	_, histogramTable := h.catalogNameTables()
	if histogramTable == "" {
		return nil, nil
	}
	upToEnd := !nowAnchored && windowEndsAtOrAfterNow(end)
	names, err := timeCH(ctx, func() ([]string, error) {
		return h.queryStringsDegradingUnknownTable(ctx, []string{histogramTable}, func(tables []string) (string, []any, int) {
			if upToEnd {
				return h.metricNamesUpToEndSQL(ctx, tables, start, end)
			}
			return h.metricNamesSQL(ctx, tables, start, end, nowAnchored, filter)
		})
	})
	if err != nil {
		return nil, classifyMetadataError(err)
	}
	return names, nil
}

// wireSyntheticNames returns the wire spellings ([format.WireMetricName]) of
// the synthetic series names the selector lowering serves off the
// classic-histogram row stored under base ([promql.HistogramSyntheticNames]).
// Each is the spelling of the whole synthetic name, the one a response
// carries for the row's companion series: a companion suffix adds a
// separator, which can take a stored base past the candidates' cap.
func wireSyntheticNames(base string, s schema.Metrics) []string {
	names := promql.HistogramSyntheticNames(base, s)
	for i, n := range names {
		names[i] = format.WireMetricName(n)
	}
	return names
}

// wireHistogramBase returns the spelling of the family whose classic
// histogram is stored under base: the wire spelling of its companion
// series ([wireSyntheticNames]) less the companion suffix. A companion
// suffix adds a separator, which can take a stored base past the
// candidates' cap, so a base is spelled the way its companions are, which
// is not always [format.WireMetricName] of the base alone
// (`q.w.e.r.t.y.u`, whose companions are spelled as stored). Every suffix
// adds the same one separator, so the first companion decides.
func wireHistogramBase(base string, s schema.Metrics) string {
	for _, name := range promql.HistogramSyntheticNames(base, s) {
		suffix := strings.TrimPrefix(name, base)
		return strings.TrimSuffix(format.WireMetricName(name), suffix)
	}
	return format.WireMetricName(base)
}

// windowEndsAtOrAfterNow reports whether a finite metadata window's upper
// bound is at or after the current wall clock. A sample can still lie after
// such an end — its producer sets its timestamp — but only one stamped ahead
// of the server's clock. A zero end is not finite and reports false; callers
// treat that case through their own nowAnchored flag.
func windowEndsAtOrAfterNow(end time.Time) bool {
	return !end.IsZero() && !end.Before(time.Now())
}

// catalogNameTables partitions the configured metric tables into the
// bare-name group (gauge + sum — names advertise verbatim) and the
// histogram table (names advertise as the three companion suffixes).
// Empty table names are skipped; duplicate configurations collapse —
// in particular, a deployment that points SumTable at the histogram
// table keeps that table in the bare group (matching the lowering's
// single-arm fallback for that degenerate config) and disables the
// suffix expansion rather than advertising the same physical rows
// twice.
func (h *Handler) catalogNameTables() (bareTables []string, histogramTable string) {
	inBare := map[string]struct{}{}
	for _, t := range []string{h.Schema.GaugeTable, h.Schema.SumTable} {
		if t == "" {
			continue
		}
		if _, dup := inBare[t]; dup {
			continue
		}
		inBare[t] = struct{}{}
		bareTables = append(bareTables, t)
	}
	if t := h.Schema.HistogramTable; t != "" {
		if _, dup := inBare[t]; !dup {
			histogramTable = t
		}
	}
	return bareTables, histogramTable
}

// fetchLabelNamesMatched returns the distinct label names of series
// matching any of the given match[] selectors: the names the matched rows
// carry and `__name__` when any row matched, and no names at all when none
// did. The statement that reads the names decides which: a matched row
// with no label but its name answers `__name__` (promql.
// LowerMetadataLabelNames), so its answer is empty exactly when nothing
// matched, and whether anything matched costs no round trip of its own.
// Names pass through Prom-grammar normalisation before dedupe; see
// `format.NormalizeLabelNames` for the collision policy.
//
// Each input matcher fans out through expandBareHistogramMatcher: a
// bare classic-histogram base name (no `_bucket` / `_count` / `_sum`
// / `_total` suffix) also visits its three Prom-companion variants
// against the histogram table. Without the fan-out, Grafana's Metrics
// Explorer — which surfaces the bare base name from cerberus's
// `__name__` listing and queries `match[]=<base>` for the labels chip
// — would see only `__name__` and render "Unable to fetch labels".
// Non-histogram inputs short-circuit through the no-op (single-element)
// return of the expander.
func (h *Handler) fetchLabelNamesMatched(
	ctx context.Context, matchers []string, start, end time.Time, nowAnchored bool,
) ([]string, error) {
	// Fan-in batching (task #71): the variant fan-out across all matchers
	// collapses into ONE combined query (chunked under CH's max_query_size
	// when broad). Each variant lowers to its inner matcher SELECT; the
	// arms UNION-ALL into the FROM source of a single
	// `SELECT DISTINCT arrayJoin(Attributes.keys)` — N round-trips → 1
	// (⌈N/K⌉ for a pathologically broad probe), same distinct key set the
	// per-arm loop collected. start/end bound the closed metadata window
	// each variant scans (zero = whole table).
	variants, err := h.expandMetadataMatchers(ctx, matchers, start, end, nowAnchored)
	if err != nil {
		return nil, err
	}
	keys, err := runKnowingAbsentTables(ctx, h, func(ctx context.Context) ([]string, error) {
		return h.labelKeysForMatchers(ctx, variants, start, end)
	})
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	out := format.NormalizeLabelNames(append([]string{model.MetricNameLabel}, keys...))
	sort.Strings(out)
	return out, nil
}

// fetchLabelValuesMatched returns the distinct values of <name> across
// series matching any of the given match[] selectors. The start/end pair
// is forwarded to matcherSQL via labelValuesForMatchers so the lowering's
// LWR anchor reflects the request window when present.
//
// As with fetchLabelNamesMatched, each matcher fans out through
// expandBareHistogramMatcher so the bare-base-name shape (which
// otherwise lowers to a gauge-table scan and returns empty for any
// histogram metric) also visits the three classic-histogram companion
// variants. See expandBareHistogramMatcher for the rationale.
func (h *Handler) fetchLabelValuesMatched(
	ctx context.Context, name string, matchers []string, start, end time.Time, nowAnchored bool,
) ([]string, error) {
	// Fan-in batching (task #71): the variant fan-out across all matchers
	// collapses into ONE combined query (chunked under CH's max_query_size
	// when broad). Each variant's matched-row subquery is a UNION-ALL arm
	// of the shared scan; the per-name value projection (the `__name__` /
	// single-candidate / multi-candidate shapes) runs once over that union
	// — N round-trips → 1 (⌈N/K⌉ for a pathologically broad probe).
	variants, err := h.expandMetadataMatchers(ctx, matchers, start, end, nowAnchored)
	if err != nil {
		return nil, err
	}
	vals, err := runKnowingAbsentTables(ctx, h, func(ctx context.Context) ([]string, error) {
		return h.labelValuesForMatchers(ctx, name, variants, start, end)
	})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, v := range vals {
		if v != "" {
			seen[v] = true
		}
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	if name == model.MetricNameLabel {
		// The matcher subquery projects the STORED MetricName, which may
		// be OTel-dotted (`k8s.node.cpu.usage`) — the selector lowering's
		// candidate fan-out matches those rows from an underscored-alias
		// matcher. Normalise so the matched values surface in the same
		// Prom grammar the unmatched catalog emits; without this the
		// dotted storage spelling leaks to the wire and the client gets a
		// name the selector position can't reference.
		out = normalizeMetricValues(out)
	}
	sort.Strings(out)
	return out, nil
}

// matcherArms lowers each match[] selector variant to its inner matcher
// SELECT and wraps it as a parenthesised subquery Frag — the per-variant
// UNION-ALL arm shared by the batched label-keys / label-values builders.
// start/end anchor the matcher lowering's LWR window (zero-time falls back
// to the lowering default).
func (h *Handler) matcherArms(
	ctx context.Context, matchers []string, start, end time.Time,
	lowerCatalog func(context.Context, promparser.Expr, schema.Metrics, time.Time, time.Time) (chplan.Node, error),
) ([]chsql.Frag, error) {
	arms := make([]chsql.Frag, 0, len(matchers))
	for _, m := range matchers {
		innerSQL, args, physicalScans, err := h.catalogMatcherSQL(ctx, m, start, end, lowerCatalog)
		if errors.Is(err, promql.ErrReadsNoTable) {
			// The variant reads only metric tables that do not exist: it
			// matches no series.
			continue
		}
		if err != nil {
			return nil, err
		}
		arms = append(arms, matcherSubqueryFrag(innerSQL, args, physicalScans))
	}
	return arms, nil
}

// labelKeysForMatchers lowers each match[] selector variant to a plan
// that already projects its label NAMES (promql.LowerMetadataLabelNames),
// UNION-ALLs those single-column subqueries into one scan, and dedupes
// them with an outer `SELECT DISTINCT name` in a single CH round-trip
// (task #71).
//
// The names come back in their storage spelling; the caller
// (fetchLabelNamesMatched) folds them through the Prom label-name grammar
// as it already does for every other name source.
//
// Bounded-batch-or-fallback: the variants are arm-capped into ⌈N/K⌉
// chunks (chunkMatcherVariants); the rendered-size guard
// (buildBoundedChunkSQL) then splits any chunk whose combined SQL still
// breaches maxRenderedQueryBytes. The caller re-dedupes via
// format.NormalizeLabelNames, so the per-query key sets can overlap
// safely. An empty variant list yields no keys (and no query).
func (h *Handler) labelKeysForMatchers(ctx context.Context, matchers []string, start, end time.Time) ([]string, error) {
	if len(matchers) == 0 {
		return nil, nil
	}
	combine := func(arms []chsql.Frag) (string, []any, int) {
		return chsql.NewQuery().
			Select(chsql.As(distinctIdent(promql.MetadataNameColumn), "")).
			From(chsql.Paren(chsql.UnionAll(arms...))).
			OrderBy(chsql.Col(promql.MetadataNameColumn), false).
			BuildCounted()
	}
	var all []string
	for _, chunk := range chunkMatcherVariants(matchers) {
		arms, err := h.matcherArms(ctx, chunk, start, end, promql.LowerMetadataLabelNames)
		if err != nil {
			return nil, err
		}
		for _, q := range buildBoundedChunkSQL(arms, combine) {
			keys, err := timeCH(ctx, func() ([]string, error) {
				return h.Client.QueryStrings(chclient.WithDataShardFanoutMultiplier(ctx, q.physicalScans), q.sql, q.args...)
			})
			if err != nil {
				return nil, err
			}
			all = append(all, keys...)
		}
	}
	return all, nil
}

// labelValuesForMatchers lowers each match[] selector variant to a plan
// that already projects the requested label's VALUE
// (promql.LowerMetadataLabelValues), UNION-ALLs those single-column
// subqueries into one shared scan, and dedupes them with an outer
// `SELECT DISTINCT value` in a single CH round-trip (task #71).
//
// The label is known before the plan is built, so resolving it at the
// leaf is strictly less work than any shape that carries whole rows up:
// the scan emits one string per row, the dedupe is a hash set over that
// one column, and no stage in between has to build, rename, or group by a
// map. The candidate fan-out that used to sit in the combine — one full
// copy of the matched-row scan per candidate storage spelling — collapses
// into the leaf expression's candidate chain, so the scan happens once.
//
// start/end bound the closed metadata window (zero-time falls back to the
// lowering default).
//
// Bounded-batch-or-fallback: as with labelKeysForMatchers the variants are
// arm-capped into ⌈N/K⌉ chunks and the rendered-size guard splits any
// chunk that still breaches maxRenderedQueryBytes. The caller re-dedupes
// via its `seen` map, so per-query value sets can overlap safely. An empty
// variant list yields no values (and no query).
func (h *Handler) labelValuesForMatchers(ctx context.Context, name string, matchers []string, start, end time.Time) ([]string, error) {
	if len(matchers) == 0 {
		return nil, nil
	}
	combine := labelValueCombine()
	lowerCatalog := func(
		ctx context.Context, expr promparser.Expr, s schema.Metrics, start, end time.Time,
	) (chplan.Node, error) {
		return promql.LowerMetadataLabelValues(ctx, expr, s, start, end, name)
	}
	var all []string
	for _, chunk := range chunkMatcherVariants(matchers) {
		arms, err := h.matcherArms(ctx, chunk, start, end, lowerCatalog)
		if err != nil {
			return nil, err
		}
		for _, q := range buildBoundedChunkSQL(arms, combine) {
			vals, err := timeCH(ctx, func() ([]string, error) {
				return h.Client.QueryStrings(chclient.WithDataShardFanoutMultiplier(ctx, q.physicalScans), q.sql, q.args...)
			})
			if err != nil {
				return nil, err
			}
			all = append(all, vals...)
		}
	}
	return all, nil
}

// labelValueCombine returns the combine closure that dedupes the
// single-column value arms promql.LowerMetadataLabelValues produces.
//
// It is label-agnostic: which storage key(s) a Prom label resolves to,
// which dedicated column backs it, and how the resource map folds in are
// all settled inside the arm, so the combine is one `SELECT DISTINCT
// value` over the UNION-ALL. The empty-string sentinel CH returns for an
// absent map key is dropped by the caller's `seen` filter, matching Prom's
// "an absent label has no value" contract.
func labelValueCombine() func([]chsql.Frag) (string, []any, int) {
	return func(arms []chsql.Frag) (string, []any, int) {
		return chsql.NewQuery().
			Select(chsql.As(distinctIdent(promql.MetadataValueColumn), "")).
			From(chsql.Paren(chsql.UnionAll(arms...))).
			OrderBy(chsql.Col(promql.MetadataValueColumn), false).
			BuildCounted()
	}
}

// catalogMatcherSQL lowers one matcher variant for a catalog endpoint.
// `lowerCatalog` picks the lowering: nil means the Sample-shaped
// metadata lowering (/series), otherwise it is one of the single-column
// catalog lowerings, which resolve the wanted column at the leaf instead
// of rebuilding and grouping by each row's whole label map.
func (h *Handler) catalogMatcherSQL(
	ctx context.Context, matcher string, start, end time.Time,
	lowerCatalog func(context.Context, promparser.Expr, schema.Metrics, time.Time, time.Time) (chplan.Node, error),
) (sql string, args []any, physicalScans int, err error) {
	expr, err := h.parseMatchSelector(ctx, matcher)
	if err != nil {
		return "", nil, 0, &apiError{Kind: ErrBadData, Err: err, Status: http.StatusBadRequest}
	}
	lower := lowerCatalog
	if lower == nil {
		lower = promql.LowerMetadataRange
	}
	plan, err := lower(ctx, expr, h.Schema, start, end)
	if errors.Is(err, promql.ErrReadsNoTable) {
		return "", nil, 0, err
	}
	if err != nil {
		return "", nil, 0, &apiError{Kind: ErrBadData, Err: err, Status: http.StatusBadRequest}
	}
	plan = h.Optimizer.Run(ctx, plan)
	sql, args, physicalScans, err = chsql.EmitCounted(chsql.WithSchemaStrategies(ctx, h.metricsStrategies(ctx)), plan)
	if err != nil {
		return "", nil, 0, &apiError{Kind: ErrInternal, Err: err, Status: http.StatusInternalServerError}
	}
	return sql, args, physicalScans, nil
}

// expandSeriesMatchers fans every input match[] selector out through
// [expandBareHistogramMatcher] and flattens the result into one
// deduplicated list of matcher strings. The flattened list is the
// candidate set the combined /api/v1/series query UNION-ALLs into a single
// scan — collapsing the former H×matcher round-trip fan-out (task #71).
//
// Why there is no matcher-string fan-out over the dotted-storage
// candidates here. A Prom-grammar name (`http_server_request_body_size`)
// may be stored under any of its OTel-dotted re-expansions
// (`http.server.request.body.size`), and the metadata surface must match
// all of them — but that resolution belongs to the PREDICATE, not to the
// matcher string. `internal/promql.metricNamePredicate` already renders
// the full [format.PromLabelToOTelCandidates] set of one `__name__`
// equality as a single flat `MetricName IN (?,…)` — one column reference
// plus N placeholders, on every arm this function emits, including the
// histogram companions (whose arm reads the stored bases of the companion
// names that equality selects). Re-expanding the same candidate set into the matcher STRING
// as well multiplied the arm count by the candidate count (a 4-underscore
// histogram name: 104 arms instead of 4) while adding no reachable stored
// name, and every one of those arms is a full Sample-projecting SELECT
// UNION-ALL'd into the combined query. That is precisely the rendered-SQL
// pressure that twice pushed the metadata query past ClickHouse's 256KB
// `max_query_size` (code 62) — see the incident notes on
// maxMetricCandidatesPerQuery and internal/promql.metricNamePredicateOn.
//
// What the retired layer reached and this one does not is exactly the set
// of spellings that needed BOTH layers to compose — it dotted the name
// first, so the second layer then expanded a name that was already partly
// rewritten. Two families fall out of that:
//
//   - Non-contiguous separator mixes (`http.server/request.body.size`).
//     The outer layer produced the zone form `http.server/request_body_size`
//     and the predicate re-expanded its leftover underscores.
//     [format.PromLabelToOTelCandidates] enumerates the dot powerset and the
//     contiguous dot/slash/underscore zone forms, and documents arbitrary
//     interleavings as unsupported.
//   - Past `maxRewritableUnderscores`, contiguous zone forms of a COMPANION
//     name. A base at the cap keeps its full expansion, but `<base>_count`
//     is one underscore over and degenerates to `{self, all-dots,
//     all-slashes}`, so the literal-name companion arm no longer reaches a
//     stored `<dotted base>_count`. The retired layer reached it by dotting
//     the base before appending the suffix. The histogram arms do not
//     reach it either: they read the stored bases whose companion the
//     equality's own candidates hold ([format.MetricNameEqualityCandidates]),
//     so a stored `<dotted base>_count` past the cap is a name no
//     equality on `<base>_count` selects, on any arm.
//
// Neither family was ever reachable from the PromQL query path, which has
// only ever had this single layer — so the string-level layer made /series
// advertise series that no query could fetch. Retiring it makes the
// metadata surface and the query path answer with exactly the same set.
// Both families are pinned, in both directions, by
// internal/api/prom/handler_chdb_series_storage_spelling_test.go.
func expandSeriesMatchers(
	parser promparser.Parser,
	matchers []string,
	s schema.Metrics,
	histogramBases map[string]struct{},
) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(matchers))
	for _, m := range matchers {
		variants := []string{m}
		if base, ok := bareHistogramBaseName(parser, m); ok {
			if _, isHistogram := histogramBases[base]; isHistogram {
				variants = expandBareHistogramMatcher(parser, m, s)
			}
		}
		for _, variant := range variants {
			if _, dup := seen[variant]; dup {
				continue
			}
			seen[variant] = struct{}{}
			out = append(out, variant)
		}
	}
	return out
}

// expandMetadataMatchers is the single matcher fan-out every matched metadata
// surface (/series, /labels, /label/<name>/values) runs. It layers the
// catalogue-gated classic-histogram companion expansion (see
// [expandSeriesMatchers]) with unpinned-name resolution: a `__name__` matcher
// that is NOT pinned to an equality — a regex or a
// negated regex — cannot be resolved against the stored MetricName column,
// because the histogram-derived names it speaks about exist only as synthetic
// companions of a stored base name (see regex_name_histogram.go).
//
// The base names present in the window are enumerated once whenever resolution
// needs them — for an unpinned selector, or for a bare equality-pinned name that
// might be a classic-histogram base. This is the same enumeration the `__name__`
// catalog answers from, so both surfaces agree on which families exist. A bare
// pinned name expands to its synthetic companions only when that set contains
// the base; ordinary gauges and counters keep one matcher variant instead of
// paying for the histogram bucket/count/sum arms. Already-suffixed equality
// matchers need no enumeration because their table routing is explicit.
//
// Only the caller's own matchers are classified, never the expanded variants:
// the two expansions above fire exclusively on equality-pinned names, so a
// derived variant is pinned by construction and re-examining it would buy an
// extra parse per variant for a decision that cannot change.
//
// start/end/nowAnchored are the request's bounded metadata window; the
// enumeration is scanned under exactly the bound the rest of the endpoint uses.
func (h *Handler) expandMetadataMatchers(
	ctx context.Context, matchers []string, start, end time.Time, nowAnchored bool,
) ([]string, error) {
	type unpinned struct {
		nameMatchers []*labels.Matcher
		other        []*labels.Matcher
	}
	var needResolution []unpinned
	var pinnedBases []string
	for _, matcher := range matchers {
		if base, ok := bareHistogramBaseName(h.parser, matcher); ok {
			pinnedBases = append(pinnedBases, base)
		}
		nameMatchers, other, ok := unpinnedMetricNameMatchers(h.parser, matcher)
		if !ok {
			continue
		}
		needResolution = append(needResolution, unpinned{nameMatchers: nameMatchers, other: other})
	}

	var bases []string
	if len(pinnedBases) > 0 || len(needResolution) > 0 {
		unpinnedNames := make([][]*labels.Matcher, len(needResolution))
		for i, u := range needResolution {
			unpinnedNames[i] = u.nameMatchers
		}
		filter := promql.HistogramBaseNameFilter(pinnedBases, unpinnedNames, h.Schema, start, end)
		var err error
		bases, err = h.histogramBaseNames(ctx, start, end, nowAnchored, filter)
		if err != nil {
			return nil, err
		}
	}
	histogramBases := make(map[string]struct{}, len(bases))
	for _, base := range bases {
		histogramBases[wireHistogramBase(base, h.Schema)] = struct{}{}
	}
	variants := expandSeriesMatchers(h.parser, matchers, h.Schema, histogramBases)

	if len(needResolution) == 0 {
		return variants, nil
	}
	if len(bases) == 0 {
		return variants, nil
	}

	seen := make(map[string]struct{}, len(variants))
	for _, v := range variants {
		seen[v] = struct{}{}
	}
	for _, u := range needResolution {
		for _, variant := range histogramSyntheticVariants(u.nameMatchers, u.other, bases, h.Schema) {
			if _, dup := seen[variant]; dup {
				continue
			}
			seen[variant] = struct{}{}
			variants = append(variants, variant)
		}
	}
	return variants, nil
}

// fetchSeries lowers every matcher variant to a Sample-projecting
// Scan+Filter, UNION-ALLs the arms into ONE combined query, runs it as a
// single CH round-trip, and dedupes the resulting label sets.
//
// Fan-in batching: issuing one `Client.Query` per variant would be a
// per-companion fan-out (sequential round-trips for a histogram-base
// request, ~330ms on the demo dataset). Instead each variant's lowered
// Sample-shape SELECT is a UNION-ALL arm of a single query; the Go dedup
// below folds the combined row stream into distinct label sets, so the
// returned series are identical to the per-arm result — at one
// round-trip instead of one per variant.
//
// Bounded-batch-or-fallback: the variant set is arm-capped into ⌈N/K⌉
// chunks (chunkMatcherVariants) and the rendered-size guard
// (buildBoundedChunkSQL) splits any chunk whose combined SQL still
// breaches maxRenderedQueryBytes — typical requests stay one round-trip;
// only a pathologically broad probe fans into a few bounded queries
// (still ≪ N), merged through the dedup below.
func (h *Handler) fetchSeries(ctx context.Context, matchers []string, start, end time.Time) ([]map[string]string, error) {
	if len(matchers) == 0 {
		return nil, nil
	}

	seen := make(map[string]map[string]string)
	// No labelMemo here: this loop folds samples from SEVERAL independent
	// queries (chunk × matcher-variant), each its own cursor with its OWN
	// SeriesID namespace restarting at 1. A SeriesID-keyed memo would alias
	// rows from different cursors that happen to share a per-cursor ordinal.
	// The memo also buys nothing on this path — /series emits ONE label set
	// per series, not K samples per series, and the `seen` map already dedups
	// by canonical key. So normalise directly, per row.
	for _, chunk := range chunkMatcherVariants(matchers) {
		samples, err := h.fetchSeriesChunk(ctx, chunk, start, end)
		if err != nil {
			return nil, err
		}
		for _, s := range samples {
			labels := format.NormalizeLabelMap(format.WithMetricName(s.Labels, s.MetricName))
			key := format.CanonicalKey(labels)
			if _, ok := seen[key]; !ok {
				seen[key] = labels
			}
		}
	}
	out := make([]map[string]string, 0, len(seen))
	for _, l := range seen {
		out = append(out, l)
	}
	return out, nil
}

// fetchSeriesChunk runs the combined Sample-projecting query (or queries,
// when the rendered-size guard splits) over a single arm-cap chunk of
// matcher variants and returns the raw samples. The caller folds the
// per-chunk samples into the cross-chunk dedup.
func (h *Handler) fetchSeriesChunk(ctx context.Context, matchers []string, start, end time.Time) ([]chclient.Sample, error) {
	// Single-matcher fast path: run the lowered Sample-shape SELECT
	// directly as the top-level statement — byte-identical to the
	// per-arm query a single variant would produce. Avoids
	// wrapping the Map-typed Attributes column in an extra `SELECT * FROM
	// (…)` boundary, which some CH drivers (chdb) refuse to cast back to
	// MAP.
	if len(matchers) == 1 {
		sql, args, physicalScans, err := h.seriesMatcherSQL(ctx, matchers[0], start, end)
		if errors.Is(err, promql.ErrReadsNoTable) {
			// The selector reads only metric tables that do not exist: it
			// matches no series.
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return h.querySamples(ctx, sql, args, physicalScans)
	}
	// Multi-matcher: UNION-ALL the per-variant Sample-shape SELECTs into
	// ONE statement. `chsql.UnionAll` emits `(arm1) UNION ALL (arm2) …` —
	// itself a valid top-level SELECT, so no outer `SELECT *` wrapper is
	// needed (and the Map column stays castable). The rendered-size guard
	// splits the arm set further if the combined SQL would breach the
	// byte budget.
	arms := make([]chsql.Frag, 0, len(matchers))
	for _, m := range matchers {
		s, a, n, err := h.seriesMatcherSQL(ctx, m, start, end)
		if errors.Is(err, promql.ErrReadsNoTable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		arms = append(arms, matcherSubqueryFrag(s, a, n))
	}
	combine := func(arms []chsql.Frag) (string, []any, int) {
		return chsql.RenderCounted(chsql.UnionAll(arms...))
	}
	var out []chclient.Sample
	for _, q := range buildBoundedChunkSQL(arms, combine) {
		samples, err := h.querySamples(ctx, q.sql, q.args, q.physicalScans)
		if err != nil {
			return nil, err
		}
		out = append(out, samples...)
	}
	return out, nil
}

// querySamples runs a Sample-projecting SELECT and maps the CH error to a
// 502 apiError. Shared by the single-matcher fast path and the
// multi-matcher UNION-ALL path in fetchSeriesChunk. physicalScans is the
// statement's own scan count, stamped as the data-shard fan-out weight
// because this dispatch bypasses the engine (renderedQuery's doc).
func (h *Handler) querySamples(ctx context.Context, sql string, args []any, physicalScans int) ([]chclient.Sample, error) {
	ctx = chclient.WithDataShardFanoutMultiplier(ctx, physicalScans)
	samples, err := timeCH(ctx, func() ([]chclient.Sample, error) {
		return h.Client.Query(ctx, sql, args...)
	})
	if err != nil {
		return nil, classifyMetadataError(err)
	}
	return samples, nil
}

// seriesMatcherSQL lowers a single /api/v1/series matcher to a SELECT that
// projects the Sample-shape columns (MetricName, Attributes, TimeUnix,
// Value) — the projection `chclient.Client.Query` binds positionally. It
// mirrors the engine instant-query path (`executeInstant` →
// `lang.ProjectSamples`): lower, apply `wrapWithSampleProjection`,
// optimize, emit. The Sample shape is what lets every variant become a
// UNION-ALL arm of the one combined query fetchSeries runs.
//
// start/end bound the closed [start,end] metadata window the matcher
// enumeration scans (promql.LowerMetadataRange) — NOT an instant
// staleness window at `end`. A zero start/end omits that bound. This is
// what makes /series return a series with any in-window sample instead of
// only series with a sample in the last 5m at wall-clock `now`.
func (h *Handler) seriesMatcherSQL(ctx context.Context, matcher string, start, end time.Time) (sql string, args []any, physicalScans int, err error) {
	expr, err := h.parseMatchSelector(ctx, matcher)
	if err != nil {
		return "", nil, 0, &apiError{Kind: ErrBadData, Err: err, Status: http.StatusBadRequest}
	}
	plan, err := promql.LowerMetadataRange(ctx, expr, h.Schema, start, end)
	if errors.Is(err, promql.ErrReadsNoTable) {
		return "", nil, 0, err
	}
	if err != nil {
		return "", nil, 0, &apiError{Kind: ErrBadData, Err: err, Status: http.StatusBadRequest}
	}
	plan, err = wrapWithSampleProjection(plan, h.Schema)
	if err != nil {
		return "", nil, 0, &apiError{Kind: ErrInternal, Err: err, Status: http.StatusInternalServerError}
	}
	plan = h.Optimizer.Run(ctx, plan)
	sql, args, physicalScans, err = chsql.EmitCounted(chsql.WithSchemaStrategies(ctx, h.metricsStrategies(ctx)), plan)
	if err != nil {
		return "", nil, 0, &apiError{Kind: ErrInternal, Err: err, Status: http.StatusInternalServerError}
	}
	return sql, args, physicalScans, nil
}

// resourceArmActive reports whether the unmatched catalog endpoints
// (/labels, /label/<name>/values) should surface OTel ResourceAttributes
// keys as Prometheus labels. The schema must name a ResourceAttributes
// column; a custom schema that clears it opts out entirely.
//
// The allowlist (Schema.PromResourceLabels) narrows WHICH keys surface but
// does NOT gate the feature on/off — an empty allowlist promotes every
// resource key (the locked promote-all default).
func (h *Handler) resourceArmActive() bool {
	return h.Schema.ResourceAttributesColumn != ""
}

// resourceAllowSet returns the allowlist as a set of ORIGINAL dotted OTel
// keys, or nil when no allowlist is configured (promote-all). Callers
// treat nil as "every key allowed".
func (h *Handler) resourceAllowSet() map[string]struct{} {
	if len(h.Schema.PromResourceLabels) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(h.Schema.PromResourceLabels))
	for _, k := range h.Schema.PromResourceLabels {
		set[k] = struct{}{}
	}
	return set
}

// resourceLabelValueArmActive reports whether a /label/<name>/values
// lookup for promLabel should emit a ResourceAttributes value arm. True
// when the resource arm is active AND either no allowlist is configured or
// at least one dot<->underscore candidate of promLabel names an
// allowlisted dotted key — mirroring the matcher-side
// promql.resourceLabelAllowed gate so the listing surface and the query
// surface agree on which labels are resource-backed.
func (h *Handler) resourceLabelValueArmActive(promLabel string) bool {
	if !h.resourceArmActive() {
		return false
	}
	// A dedicated-column-backed label (service.name → ServiceName) is
	// surfaced by the dedicated path, never the resource arm — promoting it
	// here too would double-promote and diverge from reference Prometheus.
	if promql.DedicatedResourceLabelExcluded(h.Schema, promLabel) {
		return false
	}
	allow := h.resourceAllowSet()
	if allow == nil {
		return true
	}
	for _, cand := range format.PromLabelToOTelCandidates(promLabel) {
		if _, ok := allow[cand]; ok {
			return true
		}
	}
	return false
}

// unionLabelNamesSQL builds a UNION of tables' label keys — one arm per
// entry in tables, the candidate set the caller passes in (normally
// h.metricTables(), narrowed to the tables confirmed to exist when a prior
// attempt hit UNKNOWN_TABLE; see queryStringsDegradingUnknownTable). In the
// now-anchored case each arm emits the grouped form
// `arrayJoin(mapKeys(Attributes)) ... GROUP BY MetricName, Attributes HAVING
// max(TimeUnix) >= start`, so the key fan-out routes onto the proj_series
// aggregating projection (Attributes is a grouping key, the time bound an
// aggregate predicate) — see arrayJoinMapKeysLegacyFrag's doc for why this
// ONE shape keeps the mapKeys(...) spelling rather than the <col>.keys
// subcolumn form arrayJoinMapKeysFrag uses everywhere else. A user-supplied
// finite window keeps the exact WHERE-bounded scan.
func (h *Handler) unionLabelNamesSQL(ctx context.Context, tables []string, start, end time.Time, nowAnchored bool) (sql string, physicalScans int) {
	attrsCol := h.Schema.AttributesColumn
	metricCol := h.Schema.MetricNameColumn
	pred := h.metadataWindowPred(ctx, start, end)
	nameFrag := arrayJoinMapKeysFrag(attrsCol)
	if nowAnchored {
		nameFrag = arrayJoinMapKeysLegacyFrag(attrsCol)
	}
	parts := make([]chsql.Frag, 0, len(tables))
	for _, t := range tables {
		arm := chsql.NewQuery().
			Select(chsql.As(nameFrag, "name")).
			From(chsql.PhysicalTable(t))
		if nowAnchored {
			arm = arm.GroupBy(chsql.Col(metricCol), chsql.Col(attrsCol))
			if since := h.metadataSincePred(ctx, start); since != nil {
				arm = arm.Having(since)
			}
		} else if pred != nil {
			arm = arm.Where(pred)
		}
		parts = append(parts, arm.Frag())
	}
	outer := chsql.NewQuery().
		Select(chsql.As(distinctIdent("name"), "")).
		From(chsql.Paren(chsql.UnionAll(parts...))).
		OrderBy(chsql.Col("name"), false)
	sql, _, physicalScans = outer.BuildCounted()
	return sql, physicalScans
}

// unionResourceLabelNamesSQL builds a UNION of all metric tables'
// ResourceAttributes keys — the resource-side mirror of
// [unionLabelNamesSQL]. The raw (dotted) keys are returned; the caller
// sanitizes + allowlist-filters in Go (cheaper than an N-key SQL IN over
// every row's map, and it keeps the Attributes union byte-identical so the
// promote-all default adds no churn to existing fixtures).
func (h *Handler) unionResourceLabelNamesSQL(ctx context.Context, tables []string, start, end time.Time) (sql string, physicalScans int) {
	resCol := h.Schema.ResourceAttributesColumn
	pred := h.metadataWindowPred(ctx, start, end)
	parts := make([]chsql.Frag, 0, len(tables))
	for _, t := range tables {
		arm := chsql.NewQuery().
			Select(chsql.As(arrayJoinMapKeysFrag(resCol), "name")).
			From(chsql.PhysicalTable(t))
		if pred != nil {
			arm = arm.Where(pred)
		}
		parts = append(parts, arm.Frag())
	}
	outer := chsql.NewQuery().
		Select(chsql.As(distinctIdent("name"), "")).
		From(chsql.Paren(chsql.UnionAll(parts...))).
		OrderBy(chsql.Col("name"), false)
	sql, _, physicalScans = outer.BuildCounted()
	return sql, physicalScans
}

// metadataWindowPred builds the closed `[start,end]` TimeUnix bound the
// no-`match[]` discovery arms push so a request that carries a window
// (Grafana's metric/label picker forwards the dashboard range) prunes by
// the `toDate(TimeUnix)` partition instead of streaming the whole table —
// turning the leading-key DISTINCT from an O(rows) full-column scan into
// an O(window) partition-bounded scan. A zero bound means "no bound on
// that side", so a no-bound side scans the whole table, matching
// reference Prometheus's min/max-retention default. Each bound takes the
// exact form [chplan.AtLeastBound] / [chplan.AtMostBound] gives it, the
// same forms the matched path (promql.wrapMetadataFullRange) uses: a bound
// no stored sample lies beyond is omitted, and a bound before 1900
// compares Unix nanoseconds rather than a clamped time literal. Returns
// nil when no bound remains (no WHERE emitted, the inherent exact answer
// when the caller supplies no window).
func (h *Handler) metadataWindowPred(ctx context.Context, start, end time.Time) chsql.Frag {
	ts := chsql.Col(h.Schema.TimestampColumn)
	var bounds []chsql.Frag
	if b, ok := chplan.AtLeastBound(start); ok && !start.IsZero() {
		bounds = append(bounds, chsql.TimeBound(ts, b))
	}
	if b, ok := chplan.AtMostBound(end); ok && !end.IsZero() {
		bounds = append(bounds, chsql.TimeBound(ts, b))
	}
	switch len(bounds) {
	case 0:
		return nil
	case 1:
		return chsql.UnderSchemaStrategies(h.metricsStrategies(ctx), bounds[0])
	default:
		return chsql.UnderSchemaStrategies(h.metricsStrategies(ctx), chsql.And(bounds...))
	}
}

// metadataSincePred builds the `max(TimeUnix) >= start` HAVING bound the
// now-anchored discovery arms carry: a series or name has a sample at or
// after start, in a window with no upper bound, exactly when its latest
// sample is at or after start. It
// takes the exact form [chplan.AtLeastBound] gives it, and it is nil when
// start is zero or no stored sample can lie before it.
func (h *Handler) metadataSincePred(ctx context.Context, start time.Time) chsql.Frag {
	b, ok := chplan.AtLeastBound(start)
	if !ok || start.IsZero() {
		return nil
	}
	return chsql.UnderSchemaStrategies(h.metricsStrategies(ctx), chsql.TimeBound(chsql.Call("max", chsql.Col(h.Schema.TimestampColumn)), b))
}

// metricNamesSQL returns the distinct MetricName values across the
// given tables. Callers group tables by how their names surface in the
// catalog (see fetchMetricNameValues) — the SQL shape itself is the
// same UNION-of-per-table-arms for any group size.
//
// Two arm shapes, picked by nowAnchored:
//
//   - nowAnchored (the Grafana metric-picker case: no explicit end, so the
//     window ends "now" or is open-ended): each arm is
//     `SELECT MetricName AS value FROM <t> GROUP BY MetricName
//     HAVING max(TimeUnix) >= <start>`. The window has no upper bound, so
//     max(TimeUnix) >= start ⇔ the name has a sample at or after start —
//     the same name set as `WHERE TimeUnix >= <start>` DISTINCT, future-dated
//     samples included, but the aggregate-only predicate is served from the
//     `proj_series` aggregating projection (GROUP BY MetricName, Attributes
//     carrying max(TimeUnix)) instead of full-scanning the fact table.
//     ClickHouse re-aggregates the finer (MetricName, Attributes) projection
//     to the coarser GROUP BY MetricName via max-of-maxes, so one projection
//     serves both this enumeration and the generic label_values / label-name
//     shapes. On prod this turns the ~4.2B-row / ~139 GiB windowless
//     enumeration into a sub-megabyte projection read.
//
//   - !nowAnchored (a user-supplied finite [start,end]): the exact
//     WHERE-bounded DISTINCT is kept — a closed historical window cannot be
//     answered exactly from per-name min/max alone (a name whose samples
//     straddle but skip the window would be a false positive), and the
//     request's own range is where MergeTree partition pruning already bounds
//     the scan. A non-nil filter, a predicate over the stored row, joins the
//     WHERE, so the MetricName primary key prunes the scan to the names it
//     keeps.
func (h *Handler) metricNamesSQL(ctx context.Context, tables []string, start, end time.Time, nowAnchored bool, filter chplan.Expr) (sql string, args []any, physicalScans int) {
	metricCol := h.Schema.MetricNameColumn
	parts := make([]chsql.Frag, 0, len(tables))
	if nowAnchored {
		for _, t := range tables {
			arm := chsql.NewQuery().
				Select(chsql.As(chsql.Col(metricCol), "value")).
				From(chsql.PhysicalTable(t)).
				GroupBy(chsql.Col(metricCol))
			if since := h.metadataSincePred(ctx, start); since != nil {
				arm = arm.Having(since)
			}
			parts = append(parts, arm.Frag())
		}
	} else {
		pred := h.metadataWindowPred(ctx, start, end)
		for _, t := range tables {
			arm := chsql.NewQuery().
				Select(chsql.As(distinctIdent(metricCol), "value")).
				From(chsql.PhysicalTable(t))
			if pred != nil {
				arm = arm.Where(pred)
			}
			if filter != nil {
				arm = arm.Where(func(b *chsql.Builder) { _ = b.Expr(filter) })
			}
			parts = append(parts, arm.Frag())
		}
	}
	outer := chsql.NewQuery().
		Select(chsql.As(distinctIdent("value"), "")).
		From(chsql.Paren(chsql.UnionAll(parts...))).
		OrderBy(chsql.Col("value"), false)
	return outer.BuildCounted()
}

// metricNamesUpToEndSQL returns the distinct MetricName values with a sample
// in [start, end] across the given tables, reading the per-name newest sample
// from the max(TimeUnix) aggregating projections wherever it decides the
// answer. Each table contributes two arms:
//
//   - `SELECT MetricName AS value FROM <t> GROUP BY MetricName
//     HAVING max(TimeUnix) >= <start> AND max(TimeUnix) <= <end>`: a name
//     whose newest sample lies in [start, end] has that sample in the window.
//     The predicate is aggregate-only, so the projection serves it.
//   - `SELECT DISTINCT MetricName AS value FROM <t> WHERE <start <= TimeUnix
//     <= end> AND MetricName GLOBAL IN (SELECT MetricName FROM <t> GROUP BY
//     MetricName HAVING NOT max(TimeUnix) <= <end>)`: a name whose newest
//     sample lies after end may or may not have one in the window — its
//     samples can sit after end alone, or before start and after end with
//     none between, which neither max nor min(TimeUnix) tells apart from a
//     name with a sample inside — so the WHERE-bounded DISTINCT decides it
//     over the raw rows, restricted to those names.
//
// A name whose newest sample is before start has no sample in the window and
// passes neither arm. When end is at or past the last instant a timestamp can
// hold, no sample lies after it and the first arm alone carries no upper
// bound, which is the now-anchored form of [Handler.metricNamesSQL].
func (h *Handler) metricNamesUpToEndSQL(ctx context.Context, tables []string, start, end time.Time) (sql string, args []any, physicalScans int) {
	upper, ok := chplan.AtMostBound(end)
	if !ok {
		return h.metricNamesSQL(ctx, tables, start, end, true, nil)
	}
	metricCol := h.Schema.MetricNameColumn
	strategies := h.metricsStrategies(ctx)
	newest := chsql.Call("max", chsql.Col(h.Schema.TimestampColumn))
	newestAtMostEnd := chsql.UnderSchemaStrategies(strategies, chsql.TimeBound(newest, upper))
	window := h.metadataWindowPred(ctx, start, end)
	parts := make([]chsql.Frag, 0, 2*len(tables))
	for _, t := range tables {
		decided := chsql.NewQuery().
			Select(chsql.As(chsql.Col(metricCol), "value")).
			From(chsql.PhysicalTable(t)).
			GroupBy(chsql.Col(metricCol)).
			Having(newestAtMostEnd)
		if since := h.metadataSincePred(ctx, start); since != nil {
			decided = decided.Having(since)
		}
		newerThanEnd := chsql.NewQuery().
			Select(chsql.Col(metricCol)).
			From(chsql.PhysicalTable(t)).
			GroupBy(chsql.Col(metricCol)).
			Having(chsql.Not(newestAtMostEnd))
		rechecked := chsql.NewQuery().
			Select(chsql.As(distinctIdent(metricCol), "value")).
			From(chsql.PhysicalTable(t)).
			Where(window, chsql.InSubquery(chsql.Col(metricCol), newerThanEnd.Frag()))
		parts = append(parts, decided.Frag(), rechecked.Frag())
	}
	outer := chsql.NewQuery().
		Select(chsql.As(distinctIdent("value"), "")).
		From(chsql.Paren(chsql.UnionAll(parts...))).
		OrderBy(chsql.Col("value"), false)
	return outer.BuildCounted()
}

// unionLabelValuesSQL returns the distinct Attributes[?] values across
// tables, skipping the empty-string sentinel that mapAccess yields when
// a key is absent. Returns (sql, args). Each (table × candidate) pair
// binds three args: the candidate key (SELECT MapAt), the same key
// (WHERE MapAt), and the empty-string sentinel (WHERE Lit("")). The
// candidate set comes from [format.PromLabelToOTelCandidates] so a
// user-supplied `cerberus_ql` also reaches rows that store the OTel
// dotted form `cerberus.ql`. Without the fan-out
// `/api/v1/label/cerberus_ql/values` returned `[]` because PR #657
// normalised the LISTING side but kept the per-name lookup hitting
// `Attributes['cerberus_ql']` verbatim — the storage rows wrote the
// OTel dotted sibling and the underscored Map key was absent.
//
// Mirrors the matcher-side `attributeLookup` chain in
// `internal/promql/lower.go`: both query and listing surfaces now
// resolve the same Prom-grammar → OTel-key candidates the same way.
func (h *Handler) unionLabelValuesSQL(ctx context.Context, tables []string, name string, start, end time.Time, nowAnchored bool) (string, []any, int) {
	attrsCol := h.Schema.AttributesColumn
	metricCol := h.Schema.MetricNameColumn
	candidates := labelValueCandidates(name)
	resCol := h.Schema.ResourceAttributesColumn
	resourceArm := h.resourceLabelValueArmActive(name)
	pred := h.metadataWindowPred(ctx, start, end)
	// nowAnchoredAttrsArm builds the Attributes-map arm for the windowless
	// (Grafana variable-refresh) request shape: the grouped form
	// `GROUP BY MetricName, Attributes HAVING max(TimeUnix) >= start` routes
	// the leading-key DISTINCT onto the proj_series aggregating projection
	// (Attributes is a grouping key, the time bound an aggregate predicate —
	// both materialized on the projection). The not-empty sentinel filter is
	// also a per-group predicate (Attributes[k] is constant within a
	// (MetricName, Attributes) group), so it rides in HAVING and the
	// projection still serves the read — cheap enough to repeat once per
	// candidate, unlike the non-nowAnchored shape below.
	nowAnchoredAttrsArm := func(t, k string) chsql.Frag {
		arm := chsql.NewQuery().
			Select(chsql.As(attrmap.DistinctAt(attrsCol, k), "value")).
			From(chsql.PhysicalTable(t)).
			GroupBy(chsql.Col(metricCol), chsql.Col(attrsCol)).
			Having(attrmap.NotEmpty(attrsCol, k))
		if since := h.metadataSincePred(ctx, start); since != nil {
			arm.Having(since)
		}
		return arm.Frag()
	}
	parts := make([]chsql.Frag, 0, len(tables)*(len(candidates)+1))
	for _, t := range tables {
		if nowAnchored {
			for _, k := range candidates {
				parts = append(parts, nowAnchoredAttrsArm(t, k))
			}
		} else {
			// A user-supplied finite window does NOT route onto proj_series
			// (the HAVING trick above only applies to the now-anchored
			// aggregate shape), so this arm is a plain WHERE-bounded DISTINCT
			// over the raw table — the same per-candidate-scan shape the
			// resource arm below had before issue #3168/#3169: a
			// 7-spelling candidate powerset multiplied into 7 full scans of
			// the same table for a perfectly ordinary Grafana panel bound to
			// the dashboard's own time range, not just the rare resource-arm
			// path. ONE collapsed scan per table covers every candidate.
			parts = append(parts, collapsedMapValuesArmFrag(attrsCol, t, candidates, pred))
		}
		// Resource arm: read the same candidate keys out of the
		// ResourceAttributes map so a value stored only under a resource
		// attribute (k8s.namespace.name, …) surfaces on
		// /label/<name>/values. ResourceAttributes is absent from
		// proj_series, so this arm cannot route onto the projection — by
		// design, not a regression (it is allowlist-gated and rare). ONE
		// scan per table covers every candidate (issue #3168): a per-candidate
		// scan here, like the attrs arm's non-nowAnchored shape above,
		// multiplied a 7-spelling candidate powerset into 7 full
		// unaccelerated table scans — the combination this arm's own "rare,
		// one scan" design and PromLabelToOTelCandidates' own "cheap, it's a
		// per-row coalesce" design each assumed the other wouldn't compound
		// with.
		if resourceArm {
			parts = append(parts, collapsedMapValuesArmFrag(resCol, t, candidates, pred))
		}
	}
	outer := chsql.NewQuery().
		Select(chsql.As(distinctIdent("value"), "")).
		From(chsql.Paren(chsql.UnionAll(parts...))).
		OrderBy(chsql.Col("value"), false)
	return outer.BuildCounted()
}

// labelValueCandidates returns the candidate Attributes-map keys for a
// /api/v1/label/<name>/values lookup. Names that don't carry any
// rewritable underscore (`job`, `__name__`, ...) short-circuit to the
// single-element list — keeping the SQL byte-stable for keys that never
// need dot↔underscore aliasing. Names with at least
// one rewritable underscore (`cerberus_ql`, `http_request_method`)
// expand via [format.PromLabelToOTelCandidates] so the lookup hits
// both the underscored and dotted storage forms.
func labelValueCandidates(name string) []string {
	if !format.PromLabelNeedsDottedFallback(name) {
		return []string{name}
	}
	out := format.PromLabelToOTelCandidates(name)
	if len(out) == 0 {
		return []string{name}
	}
	return out
}

// metricTables returns the configured metric-table names in a stable
// order, used for UNION construction. Delegates to schema.Metrics's own
// resolved table set (#1905) rather than re-deriving it, so this handler
// and cerberus's boot-time existence check (cmd/cerberus's
// runRequirementsCheck) always agree on which tables the metrics surface
// reads.
func (h *Handler) metricTables() []string {
	return h.Schema.ConfiguredMetricTables()
}

// queryStringsDegradingUnknownTable executes buildSQL(tables) — whose third
// result is the statement's physical-table scan count, stamped as the
// data-shard fan-out weight because this dispatch bypasses the engine — via
// h.Client.QueryStrings, where tables is the FULL candidate set a metadata
// UNION would normally read from (e.g. h.metricTables()) — every physical
// table this surface unions across, whether or not this deployment
// actually populates all of them — less the metric tables known absent
// ([Handler.absentTables]). On success it returns the result unchanged:
// the common case (every candidate exists) pays exactly the one round trip
// the surface always has.
//
// On ClickHouse's UNKNOWN_TABLE rejection (code 60 — a table this
// deployment never provisioned, most often because it does not ingest
// that signal, or one dropped externally after boot; see #1949) it looks
// up which metric tables exist ([Handler.lookUpAbsentTables], one extra
// system.tables lookup, paid ONLY on this failure path, whose finding the
// next requests read for a minute) and retries buildSQL against the
// narrowed set, so the surviving tables still answer the request instead
// of the whole UNION failing.
//
// An UNKNOWN_TABLE outcome NEVER escapes this function as an error, by
// design (belt-and-suspenders, #1949): narrowing to zero tables, the
// existence probe itself failing, narrowing finding nothing to drop (a
// race between the original rejection and the recheck), or the retried
// query hitting UNKNOWN_TABLE again (a second table vanishing between the
// probe and the retry) all degrade to an EMPTY result rather than a 502 —
// the same answer reference Prometheus gives for a label surface with no
// data. Only a non-UNKNOWN_TABLE failure (a real ClickHouse error) is
// returned to the caller.
//
// tables is never queried directly if empty (no configured tables at all —
// an edge no live deployment hits, since the schema resolvers always
// default every table name, but degrading to "no rows" rather than a
// zero-arm UNION keeps the surface correct if it ever is).
func (h *Handler) queryStringsDegradingUnknownTable(
	ctx context.Context,
	tables []string,
	buildSQL func([]string) (string, []any, int),
) ([]string, error) {
	tables = withoutTables(tables, h.absentTables(time.Now()))
	if len(tables) == 0 {
		return nil, nil
	}
	sql, args, physicalScans := buildSQL(tables)
	out, err := h.Client.QueryStrings(chclient.WithDataShardFanoutMultiplier(ctx, physicalScans), sql, args...)
	if err == nil {
		return out, nil
	}
	if !chclient.IsUnknownTable(err) {
		return nil, err
	}
	absent, probeErr := h.lookUpAbsentTables(ctx)
	existing := withoutTables(tables, absent)
	if probeErr != nil || len(existing) == 0 || len(existing) == len(tables) {
		// A probe failure, nothing left to narrow to, or nothing narrowed
		// away (a race with the recheck) — in every case the surface has
		// no reliable data to answer from, so degrade to empty rather than
		// surface the rejection as a 502.
		return nil, nil
	}
	sql, args, physicalScans = buildSQL(existing)
	out, err = h.Client.QueryStrings(chclient.WithDataShardFanoutMultiplier(ctx, physicalScans), sql, args...)
	if err == nil {
		return out, nil
	}
	if chclient.IsUnknownTable(err) {
		return nil, nil
	}
	return nil, err
}

// existingTables narrows candidates to the ones currently present in
// ClickHouse, via one system.tables lookup keyed by name and the
// connection's own default database (currentDatabase() — the same
// database context every metadata query already reads bare table names
// against). It is called only as the recovery step after a rejection
// naming an absent table ([Handler.lookUpAbsentTables]), never on the happy
// path, so a fully-provisioned deployment never pays this extra round
// trip.
func (h *Handler) existingTables(ctx context.Context, candidates []string) ([]string, error) {
	lits := make([]chsql.Frag, 0, len(candidates))
	for _, t := range candidates {
		lits = append(lits, chsql.Lit(t))
	}
	sql, args := chsql.NewQuery().
		Select(chsql.Col("name")).
		From(chsql.Qual("system", "tables")).
		Where(chsql.And(
			chsql.Eq(chsql.Col("database"), chsql.Call("currentDatabase")),
			chsql.In(chsql.Col("name"), lits...),
		)).
		Build()
	return h.Client.QueryStrings(ctx, sql, args...)
}

// arrayJoinMapKeysFrag emits `arrayJoin(<col>.keys)` — the CH idiom for
// fanning out a Map column's key set as one row per key, spelled against
// the column's virtual `.keys` subcolumn rather than mapKeys(<col>) so the
// key-only decode is explicit rather than depending on the server-side
// optimize_functions_to_subcolumns rewrite (cerberus issue #2775). Safe
// unconditionally, with no version gate, for a plain WHERE-bounded scan:
// key enumeration never consults a skip index. NOT safe under a
// `GROUP BY ..., <col>` SELECT list — use arrayJoinMapKeysLegacyFrag
// there instead; see its doc for why.
func arrayJoinMapKeysFrag(col string) chsql.Frag {
	return chsql.Call("arrayJoin", chsql.Qual(col, "keys"))
}

// arrayJoinMapKeysLegacyFrag emits `arrayJoin(mapKeys(<col>))` — kept
// verbatim (not arrayJoinMapKeysFrag's <col>.keys subcolumn spelling,
// cerberus issue #2775) for the ONE shape that needs it: a SELECT list
// under `GROUP BY ..., <col>`. ClickHouse's GROUP BY validity check
// recognizes mapKeys(<col>) as a pure function of the grouped <col> (so a
// non-aggregate SELECT expression is still legal), but does NOT extend
// that recognition through the <col>.keys subcolumn spelling — confirmed
// empirically (chDB 26.5.1.1): `SELECT arrayJoin(Attributes.keys) ...
// GROUP BY MetricName, Attributes` throws NOT_AN_AGGREGATE ("Attributes.keys
// is not under aggregate function and not in GROUP BY keys") on the exact
// query the mapKeys(...) spelling accepts unchanged. unionLabelNamesSQL's
// windowless (nowAnchored) arm is the only caller.
func arrayJoinMapKeysLegacyFrag(col string) chsql.Frag {
	return chsql.Call("arrayJoin", chsql.Call("mapKeys", chsql.Col(col)))
}

// distinctIdent emits `DISTINCT <col>` as a SELECT-list expression. The
// DISTINCT keyword is a SELECT modifier in standard SQL but ClickHouse
// (like every modern engine) accepts it inline at the head of the
// SELECT list and renders identical query plans either way. Putting it
// in the projection slot keeps it inside the typed Frag surface.
func distinctIdent(col string) chsql.Frag {
	return chsql.Distinct(chsql.Col(col))
}

// collapsedMapValuesArmFrag builds ONE scan of table t surfacing every
// candidate spelling's col values, replacing unionLabelValuesSQL's
// historical one-full-scan-per-candidate shape (cerberus issue #3168).
// The attrs arm's own non-nowAnchored branch had the identical shape, just
// gated on an explicit caller-supplied window rather than the
// resource-label allowlist — it shares this same collapsed scan. It
// renders:
//
//	SELECT arrayJoin(arrayFilter(v -> v != '', [<col>[k0], <col>[k1], …])) AS value
//	FROM t [WHERE pred]
//
// The projection is attrmap.CollapsedValues, shared with the Loki head's
// /loki/api/v1/label/<name>/values so the two cannot drift apart again (its
// doc explains why no separate not-empty predicate is needed). pred is the
// caller's window bound alone (h.metadataWindowPred), not withWindow's
// row-content filter: this arm's not-empty check already lives inside the
// SELECT.
func collapsedMapValuesArmFrag(col, t string, candidates []string, pred chsql.Frag) chsql.Frag {
	q := chsql.NewQuery().
		Select(chsql.As(attrmap.CollapsedValues(col, candidates), "value")).
		From(chsql.PhysicalTable(t))
	if pred != nil {
		q.Where(pred)
	}
	return q.Frag()
}

// matcherSubqueryFrag wraps the legacy chsql.Emit output (sql + args)
// in a parenthesised subquery Frag for use as a QueryBuilder FROM
// source. Threads through chsql.Subquery + chsql.PreRenderedSQL so the
// wrapped SQL's `?` placeholders and their bound args land in the
// outer Builder's args slice at the position the Frag emits — no
// manual splicing required on the caller side.
//
// This is the documented interop between the legacy string-typed
// chsql.Emit and the typed QueryBuilder surface. A future R6.x port
// of chsql.Emit to return a *QueryBuilder will retire this helper
// (and chsql.PreRenderedSQL).
func matcherSubqueryFrag(sql string, args []any, physicalScans int) chsql.Frag {
	return chsql.Subquery(chsql.PreRenderedSQL{SQL: sql, Args: args, PhysicalScans: physicalScans})
}

// normalizeMetricValues spells each stored name the way the wire
// advertises it ([format.WireMetricName]) and de-dupes the result.
// Collision policy: a naturally-shaped entry wins over a rewrite that
// would land on the same target. Used on `/api/v1/label/__name__/values`.
func normalizeMetricValues(in []string) []string {
	if len(in) == 0 {
		return in
	}
	natural := make(map[string]struct{}, len(in))
	for _, s := range in {
		if s != "" && s == format.WireMetricName(s) {
			natural[s] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		n := format.WireMetricName(s)
		if n == "" {
			continue
		}
		if n != s {
			if _, ok := natural[n]; ok {
				continue
			}
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out
}
