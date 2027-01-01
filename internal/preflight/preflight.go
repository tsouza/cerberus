// Package preflight implements cerberus's boot-time requirements check.
//
// Cerberus assumes (a) a ClickHouse server new enough for the SQL it
// emits and (b) a target schema with the OTel-CH default shape. Neither
// was historically validated at boot, so a too-old server or a divergent
// schema only surfaced later as an opaque query-time error. The preflight
// closes that gap with three gates run after the schema-create step:
//
//   - Gate 1 (version): the connected server's version() is compared
//     against a config-derived minimum — the minimum supported version, raised
//     to the native-rate floor when the experimental native-rate path is
//     enabled (computed as max-of-applicable-minimums so future knobs can
//     raise it).
//   - Gate 2 (schema shape): the configured tables are introspected via
//     system.columns and validated to carry the essential columns the
//     emitters require, with the attribute-map columns typed
//     Map(String, String) — except logs' and traces' attribute maps, which
//     may alternatively be typed JSON (cerberus issue #2777: the upstream
//     OTel exporter's `json:true` schema variant). A JSON-typed attribute
//     map there boots with a WARNING rather than a FATAL and, for BOTH
//     signals, also RESOLVES a chsql.AttrStrategies the query emitters
//     actually render against for per-key lookups and comparisons
//     (Result.Strategies — internal/engine threads the queried signal's
//     onto the emit context per request; see
//     tableReq.jsonAttrMapCompat). Logs shipped this in cerberus issue
//     #2777's original PR; traces shipped it in the #3062 follow-up.
//     Metrics attribute maps carry series identity and stay Map-only per
//     the issue's own scoping — see tableReq.jsonAttrMapCompat.
//   - Gate 3 (storage tiering): when a storage policy or a tiering volume is
//     configured, the policy's volumes are read from system.storage_policies
//     and the configuration is checked for being ACCEPTED BUT INERT — a
//     multi-volume hot/cold policy with no `TTL … TO VOLUME` rule to tier into
//     it, a tiering volume the policy does not have, or a policy the server
//     does not define. Storage layout is a cost property, not a correctness
//     one, so every finding here is a WARNING (see checkStoragePolicy).
//
// All three gates are validated against the active, override-resolved config —
// never hardcoded names.
//
// # Fatal vs transient: the absent-schema race
//
// Cerberus is a drop-in query gateway frequently deployed ALONGSIDE its
// ingestion pipeline (an otel-collector that owns schema creation as
// telemetry first flows). On a cold cluster cerberus can legitimately boot
// BEFORE any table exists. Crash-looping in that window is wrong — it is a
// transient startup race, not a misconfiguration — so the preflight
// classifies its findings into two buckets:
//
//   - FATAL — a too-old / unreadable / unparseable server version, or a
//     table that EXISTS but whose SHAPE is wrong (a missing essential
//     column, an attribute map typed something other than
//     Map(String, String) — or, for metrics, something other than
//     Map(String, String) even when it is JSON, since JSON attribute maps
//     are only tolerated on logs/traces). These never self-heal, so they
//     fail startup fast with an aggregated diff (every unmet requirement at
//     once).
//   - TRANSIENT — any of (a) the configured tables are ENTIRELY ABSENT
//     (system.columns reports zero rows for them): the schema has not been
//     provisioned yet; (b) the configured DATABASE does not exist yet — the
//     connection carries it as the session default (Auth.Database), so even a
//     database-independent probe like SELECT version() fails with
//     UNKNOWN_DATABASE (code 81, "Database <name> does not exist") until an
//     external writer or the auto-create hook creates it; or (c) ClickHouse is
//     ENTIRELY UNREACHABLE at boot (the version / introspection probes fail with
//     a transport / dial / connection-refused error — cerberus started before
//     ClickHouse accepted connections). None is a misconfiguration: all heal on
//     their own. This does NOT fail startup; cerberus boots but reports NOT
//     READY on /readyz with a precise reason, and an external re-probe flips
//     it ready once the server appears (and the database + schema exist) — no
//     restart.
//
// Run returns a Result that carries the buckets separately. The caller
// turns the fatal bucket into a non-zero exit and feeds the absent /
// unreachable buckets into the readiness machinery.
package preflight

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/schema"
)

// chopt.Version is the canonical major.minor ClickHouse version (parse +
// compare); preflight reuses it rather than re-implementing the gate, so the
// auto-picker and the preflight floor agree on what a server string means.
// Patch and build suffixes are dropped: cerberus's SQL-surface requirements
// track feature availability, which lands at minor-version granularity.

// minCHBase is the oldest ClickHouse the requirements check starts against:
// the minimum supported version. Every feature above it is gated behind
// internal/chopt's registry (auto-selected only once the probed server
// satisfies the feature's own MinVersion).
var minCHBase = chopt.MinSupportedVersion()

// minCHNativeRate is the ClickHouse floor at which the native
// timeSeriesRateToGrid family is Prometheus-correct. The aggregates first
// shipped in v25.6.0 but used a CLOSED membership window until v25.9 (PR
// #86588 made it left-open / right-closed to match PromQL's range selector);
// below 25.9 the native path diverges from the fan-out on grid-aligned data,
// so 25.9 is the floor the native path requires. It only applies when the
// experimental native-rate path is enabled; the effective requirement is
// max(minCHBase, minCHNativeRate), which the base wins while it is the newer.
var minCHNativeRate = chopt.Version{Major: 25, Minor: 9}

// defectiveCHLines maps a ClickHouse minor line to the symptom an operator
// running it will see. These are versions ABOVE the floor whose SQL cerberus
// emits correctly but whose SERVER mis-executes it — an upstream regression,
// not a cerberus requirement — so they are reported as WARNINGS: the rest of
// the gateway is healthy and refusing to boot would cost far more than the
// degraded surface. The version gate is the only place that already reads
// version(), so the check rides along with it rather than re-probing.
//
// Keyed by major.minor because that is the granularity a regression lands and
// is fixed at (the whole line is affected until the next minor). Each entry is
// removed once no supported deployment can still be on it.
var defectiveCHLines = map[chopt.Version]string{
	{Major: 26, Minor: 5}: "the top-K prefilter behind `ORDER BY … LIMIT n` mis-types its input " +
		"(`__topKFilter` / server error 53) when an attribute map is both filtered on and projected, " +
		"which fails every /loki/api/v1/detected_fields request (Logs Drilldown renders \"Fields: 0\"); " +
		"fixed in ClickHouse 26.6 — 26.4 and earlier are unaffected",
}

// defectNote renders the operator-facing warning for a known-defective server
// line, naming the version actually connected to (not just the line) so the
// log line is self-contained. Returns "" when got sits on no defective line.
func defectNote(raw string, got chopt.Version) string {
	// The map is keyed by line, so the probed build's patch and build are
	// dropped before the lookup.
	symptom, bad := defectiveCHLines[chopt.Version{Major: got.Major, Minor: got.Minor}]
	if !bad {
		return ""
	}
	return fmt.Sprintf("clickhouse %s is a known-defective line for cerberus: %s", raw, symptom)
}

// attrMapType is the ClickHouse type the OTel-CH attribute-map columns
// (Attributes / ResourceAttributes / ScopeAttributes) must carry. Stored
// canonical (no spaces); the deployed type read from system.columns is
// normalised the same way before comparison.
const attrMapType = "Map(String,String)"

// isJSONAttrType reports whether a deployed attribute-map column's type is
// ClickHouse's JSON type: bare "JSON", or parameterised with typed path
// hints / SKIP clauses / max_dynamic_paths (e.g.
// "JSON(max_dynamic_paths=100, `service.name` String)") — system.columns
// reports either shape verbatim, so this matches on the "JSON" / "JSON("
// prefix rather than an exact string. cerberus issue #2777 phase 1: the
// upstream OTel exporter's `json:true` schema variant types the attribute
// columns this way instead of Map(String,String). Recognising the shape
// here is detection only: it lets a tableReq.jsonAttrMapCompat table boot
// instead of FATALing and feeds the column into Result.Strategies; the SQL rendering decision itself is chsql's
// (AttrStrategyJSON), never this function's.
func isJSONAttrType(deployedType string) bool {
	s := strings.TrimSpace(deployedType)
	return s == "JSON" || strings.HasPrefix(s, "JSON(")
}

// Requirements is the active, override-resolved configuration the
// preflight validates against. Every name comes from the resolved schema
// structs, so CERBERUS_SCHEMA_* overrides are respected automatically.
type Requirements struct {
	// Addr is the configured ClickHouse address, or addresses, named in a
	// version finding.
	Addr string

	// MinVersion replaces the minimum supported version as the oldest server
	// the version gate accepts. cmd/cerberus leaves it zero; a test that runs
	// the emitted SQL on an older server sets it to that server's line.
	MinVersion chopt.Version

	// Database is the configured ClickHouse database the tables live in
	// (CERBERUS_CH_DATABASE). system.columns is filtered by it.
	Database string

	// NativeRateEnabled mirrors CERBERUS_EXPERIMENTAL_TS_GRID_RANGE. When
	// true the version floor is raised to max(base, native-rate floor).
	NativeRateEnabled bool

	// Metrics / Logs / Traces are the active schema shapes (defaults with
	// CERBERUS_SCHEMA_* overrides applied). The schema gate validates the
	// essential columns of each.
	Metrics schema.Metrics
	Logs    schema.Logs
	Traces  schema.Traces

	// StoragePolicy mirrors CERBERUS_SCHEMA_STORAGE_POLICY — the MergeTree
	// storage_policy cerberus puts on the tables it auto-creates. Empty means
	// none is configured, so those tables carry the server's `default` policy.
	StoragePolicy string

	// TierVolume mirrors CERBERUS_SCHEMA_TIER_VOLUME — the volume the emitted
	// `TTL … TO VOLUME` rule moves aged parts to. Empty means no tiering rule
	// is configured. Gate 3 reads both fields together (see
	// checkStoragePolicy): a policy with volumes to tier into and no rule to
	// do it is the inert configuration the gate exists to surface.
	TierVolume string

	// Signals reports which of the three telemetry signals this cerberus
	// process actually SERVES, so requiredTables only contributes a
	// signal's tables when its bit is set (#1949). Without it, a
	// Loki-only deployment (CERBERUS_ENABLED_HEADS=loki) was validated
	// and gated on otel_metrics_*/otel_traces existing, which they never
	// will — /readyz never went ready even though the served head was
	// fully functional, and every boot paid the introspection cost of
	// two signals it never reads.
	//
	// The zero value (Signals{}) is treated as "every signal required" —
	// see effectiveSignals — so every existing caller that predates this
	// field (including the many tests in this package that build a bare
	// Requirements{}) keeps validating all three signals exactly as
	// before. cmd/cerberus's runRequirementsCheck is the only caller that
	// derives a real, narrowed value, from cfg.EnabledHeads; because that
	// set defaults to all three heads (config.defaultEnabledHeads), an
	// unconfigured deployment resolves to the same all-three Signals the
	// zero value already produces — this field only ever narrows what an
	// operator explicitly narrowed via CERBERUS_ENABLED_HEADS.
	Signals Signals

	// NestedColumnTTL reports that the schema auto-create installs the
	// traces Events/Links column TTL (a non-zero
	// CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL with
	// CERBERUS_AUTO_CREATE_SCHEMA). The check then fails when Fleet holds a
	// build without the Nested column TTL fix (chopt.NestedColumnTTLSafe),
	// where the schema apply refuses the TTL for good, and warns when Fleet
	// is not complete, where the apply refuses it until a probe reads every
	// server.
	NestedColumnTTL bool

	// Fleet is the build of every ClickHouse server the deployment's fleet
	// probe reached: the same reading the schema apply judges the traces
	// Events/Links column TTL against, so the boot check and the apply
	// reach one verdict.
	Fleet chopt.Fleet
}

// Signals is the per-telemetry-type on/off switch requiredTables consults.
// A Head maps 1:1 onto a Signal (prom -> Metrics, loki -> Logs,
// tempo -> Traces); cmd/cerberus is the only place that performs that
// mapping, from the resolved cfg.EnabledHeads.
type Signals struct {
	Metrics bool
	Logs    bool
	Traces  bool
}

// effectiveSignals resolves the zero value of Requirements.Signals to
// "every signal required" — see the field's own doc for why that keeps
// every pre-#1949 caller (a bare Requirements{} with Signals unset)
// behaviourally unchanged.
func (r Requirements) effectiveSignals() Signals {
	if r.Signals == (Signals{}) {
		return Signals{Metrics: true, Logs: true, Traces: true}
	}
	return r.Signals
}

// minVersion computes the effective version floor: the base minimum,
// raised to the native-rate floor when that path is enabled. Encoded as
// max-of-applicable-minimums (not a baked single number) so a future knob
// whose floor exceeds the base raises the requirement generically.
func (r Requirements) minVersion() chopt.Version {
	min := minCHBase
	if r.MinVersion != (chopt.Version{}) {
		min = r.MinVersion
	}
	if r.NativeRateEnabled {
		if minCHNativeRate.AtLeast(min) {
			min = minCHNativeRate
		}
	}
	return min
}

// Querier is the narrow ClickHouse read surface the preflight needs:
// a single-string scalar query (for version()) and a (name, type)
// pair query (for system.columns). *chclient.Client satisfies it; tests
// supply a stub so no live ClickHouse is required.
type Querier interface {
	QueryStrings(ctx context.Context, sql string, args ...any) ([]string, error)
	QueryNameTypePairs(ctx context.Context, sql string, args ...any) ([]chclient.NameTypePair, error)
}

// Result is the outcome of a preflight pass, splitting findings by how the
// caller must react to them.
//
//   - Fatal is the aggregated, non-self-healing failure: a bad server
//     version or a wrong-shape table. When non-nil the caller exits
//     non-zero. It already carries the "requirements check failed:" header
//     and one bullet per unmet requirement.
//   - AbsentTables names every configured table that is ENTIRELY absent
//     (not yet provisioned). It is empty when no table is missing. A
//     non-empty AbsentTables with a nil Fatal is the transient "schema not
//     yet provisioned" state: the caller boots NOT READY and re-probes
//     rather than exiting.
//   - Unreachable is set when a probe failed with a transport / dial /
//     connection-refused error, i.e. ClickHouse is not yet accepting
//     connections. Like AbsentTables this is transient (it self-heals once
//     the server appears), so a Result with Unreachable set and a nil Fatal
//     is the "boot ahead of ClickHouse" race: the caller boots NOT READY and
//     re-probes rather than exiting. UnreachableErr carries the underlying
//     transport error for the /readyz reason + logs.
//   - Warnings carries non-fatal findings the operator should act on but that
//     must not stop the gateway — a connected server sitting on a
//     known-defective ClickHouse line (see defectiveCHLines), or an inert
//     storage-tiering configuration (see checkStoragePolicy). A warning never
//     gates readiness and never coexists exclusively: a Result can carry both
//     Warnings and a Fatal, and the caller logs the warnings either way.
//   - DatabaseAbsent is set when ClickHouse is reachable but the configured
//     database does not exist yet (UNKNOWN_DATABASE / code 81). Because the
//     connection carries the database as its session default, even SELECT
//     version() fails with this code, so the version gate surfaces it FIRST and
//     short-circuits here. Like AbsentTables this is transient — the database
//     self-heals once an external writer (the collector) or the auto-create
//     hook creates it — so a Result with DatabaseAbsent set and a nil Fatal is
//     the cold-cluster "database not yet provisioned" race: the caller boots NOT
//     READY and re-probes rather than exiting. DatabaseAbsentErr carries the
//     underlying UNKNOWN_DATABASE error for the /readyz reason + logs.
//
// The buckets are independent. A pass can report several (e.g. an old server
// AND an absent table) — the Fatal bucket still wins (the caller exits),
// because a too-old server never heals on its own. An unreachable server, or a
// not-yet-created database, short-circuits the shape gate (it cannot be
// introspected) so neither ever coexists with a Fatal wrong-shape finding.
type Result struct {
	Fatal             error
	Warnings          []string
	AbsentTables      []string
	Unreachable       bool
	UnreachableErr    error
	DatabaseAbsent    bool
	DatabaseAbsentErr error

	// Strategies are the chsql.SchemaStrategies, per signal, that the
	// deployed column types resolve to:
	//
	//   - Logs.Attrs / Traces.Attrs map each attribute-map column
	//     system.columns reports as ClickHouse's JSON type to
	//     chsql.AttrStrategyJSON (cerberus issue #2777, traces #3062); every
	//     column reporting the expected Map(String,String) is absent, which
	//     reads as AttrStrategyMap. A bare-column-name map is never shared
	//     across signals (chsql.AttrStrategies's doc).
	//   - Metrics.MetricsTimestamp is the precision of the metrics timestamp
	//     columns (resolveMetricsTimestamp). A column of a non-timestamp
	//     type, or columns of different precisions, are Fatal instead.
	//   - SortingKeyPrefixes maps each introspected table of the signal to
	//     the bare-column prefix of the sorting key system.tables reports for
	//     it (probeSortingKey).
	//   - TableShapes maps each configured table of the signal to its
	//     chsql.TableShape: the sort columns of the key system.tables reports
	//     for it, or the provisioned key's where none was read.
	//
	// The zero value — no table introspected — renders the default schema.
	// cmd/cerberus is the only intended consumer: it stores them in the
	// chsql.SchemaStrategiesCell every head loads per request, both from the
	// boot check and from each schema re-probe.
	Strategies chsql.ResolvedSchemaStrategies

	// StaleMarkerFlagsMissing names the metric tables that exist but lack
	// the configured schema.Metrics.FlagsColumn; each also carries a
	// warning.
	StaleMarkerFlagsMissing []string
	// StaleMarkerFlagsPresent reports that every metric table was
	// introspected and carries FlagsColumn — the only finding on which
	// ResolveStaleMarkerFlags lets the read path reference the column. An
	// absent table, a table without the column, or a schema declaring none
	// leaves it false.
	StaleMarkerFlagsPresent bool
}

// AttrStrategies is preflight's own alias for chsql.AttrStrategies —
// declared here (rather than importing chsql.AttrStrategies inline at
// every use) purely so Result's field docs above read as preflight
// vocabulary; the underlying type is identical and assignment-compatible.
type AttrStrategies = chsql.AttrStrategies

// attrStrategiesFor turns the JSON-typed attribute-column names one
// table's boot probe found into an AttrStrategies map, or nil when cols is
// empty — nil is AttrStrategies's own "every column is Map" default (see
// chsql.AttrStrategies.Lookup), so a table with no JSON columns detected
// resolves to exactly the same nil Result field a preflight run before
// cerberus issue #2777 would have left zero-valued.
func attrStrategiesFor(cols []string) AttrStrategies {
	if len(cols) == 0 {
		return nil
	}
	out := make(AttrStrategies, len(cols))
	for _, c := range cols {
		out[c] = chsql.AttrStrategyJSON
	}
	return out
}

// SchemaProvisioned reports whether the schema is fully present (whatever
// its shape) AND ClickHouse was reachable enough to confirm it: no
// configured table missing and no transport failure. The readiness wiring
// consults this to decide whether to gate /readyz on a not-yet-ready
// backend (an unreachable server can't have a confirmed-present schema).
func (r Result) SchemaProvisioned() bool {
	return len(r.AbsentTables) == 0 && !r.Unreachable && !r.DatabaseAbsent
}

// UnreachableReason renders a precise /readyz body reason for the
// transport-failure case, e.g. "clickhouse not reachable: dial tcp
// clickhouse:9000: connect: connection refused". Returns "" when the server
// was reachable.
func (r Result) UnreachableReason() string {
	if !r.Unreachable {
		return ""
	}
	if r.UnreachableErr != nil {
		return fmt.Sprintf("clickhouse not reachable: %v", r.UnreachableErr)
	}
	return "clickhouse not reachable"
}

// DatabaseAbsentReason renders a precise /readyz body reason for the
// not-yet-created-database case, naming the configured database, e.g.
// `database "otel" not yet provisioned: ...`. Returns "" when the database
// exists. The database name is carried so the reason is self-contained even
// though the underlying error already embeds it.
func (r Result) DatabaseAbsentReason(database string) string {
	if !r.DatabaseAbsent {
		return ""
	}
	if r.DatabaseAbsentErr != nil {
		return fmt.Sprintf("database %q not yet provisioned: %v", database, r.DatabaseAbsentErr)
	}
	return fmt.Sprintf("database %q not yet provisioned", database)
}

// AbsentReason renders the absent-tables list into a single precise reason
// string for the /readyz body, e.g. "schema not yet provisioned: tables
// otel_logs, otel_traces absent". Returns "" when nothing is absent.
func (r Result) AbsentReason() string {
	if len(r.AbsentTables) == 0 {
		return ""
	}
	noun := "table"
	if len(r.AbsentTables) > 1 {
		noun = "tables"
	}
	return fmt.Sprintf("schema not yet provisioned: %s %s absent", noun, strings.Join(r.AbsentTables, ", "))
}

// RunIfEnabled is the ON/OFF gate around Run. When enabled is false every
// gate is bypassed entirely and q is never touched (the caller logs the
// disabled line) and an all-clear Result is returned; when true it
// delegates to Run. Keeping the knob check here makes the disabled path
// unit-testable without standing up cmd wiring.
func RunIfEnabled(ctx context.Context, enabled bool, q Querier, req Requirements) Result {
	if !enabled {
		return Result{}
	}
	return Run(ctx, q, req)
}

// Run executes both gates against q and returns a Result splitting fatal
// (version / wrong-shape) findings from the transient absent-table set.
// The fatal bucket aggregates EVERY non-self-healing requirement so an
// operator fixes the deployment in one pass; the absent bucket lets the
// caller boot-but-wait on a not-yet-provisioned schema. Use RunIfEnabled
// for the CERBERUS_REQUIREMENTS_CHECK gate.
func Run(ctx context.Context, q Querier, req Requirements) Result {
	// Gate 1 (version) probes ClickHouse first. A transport failure here means
	// the server isn't accepting connections yet — the boot-ahead-of-ClickHouse
	// race. That's transient, not a misconfiguration, so short-circuit to an
	// Unreachable Result rather than running the shape gate against a server
	// that can't answer (and rather than mislabelling a dial error as fatal).
	// An UNKNOWN_DATABASE error here means the server IS up but the configured
	// database does not exist yet (the connection carries it as the session
	// default, so even version() fails) — equally transient, so short-circuit to
	// a DatabaseAbsent Result rather than mislabelling it a fatal version-read.
	versionProblems, warnings, unreachable, dbAbsent := checkVersion(ctx, q, req)
	if unreachable != nil {
		return Result{Unreachable: true, UnreachableErr: unreachable}
	}
	if dbAbsent != nil {
		return Result{DatabaseAbsent: true, DatabaseAbsentErr: dbAbsent}
	}
	nestedProblems, nestedWarnings := checkNestedColumnTTL(req)
	versionProblems = append(versionProblems, nestedProblems...)
	warnings = append(warnings, nestedWarnings...)

	sf, unreachable := checkSchema(ctx, q, req)
	flagsPresent := req.Metrics.FlagsColumn != "" && req.effectiveSignals().Metrics &&
		len(sf.flagsMissing) == 0 && !anyMetricTableAbsent(req.Metrics, sf.absent)
	if unreachable != nil {
		return Result{Unreachable: true, UnreachableErr: unreachable}
	}
	warnings = append(warnings, sf.warnings...)
	metricsTimestamp, timestampProblems := resolveMetricsTimestamp(sf.metricsTimestamps)

	// Gate 3 (storage tiering) reads system.storage_policies. It only runs when
	// the operator configured a storage policy or a tiering rule, so the default
	// deployment pays nothing, and it only ever WARNS — see checkStoragePolicy.
	policyWarnings, unreachable := checkStoragePolicy(ctx, q, req)
	if unreachable != nil {
		return Result{Unreachable: true, UnreachableErr: unreachable}
	}
	warnings = append(warnings, policyWarnings...)

	problems := append(append(versionProblems, sf.problems...), timestampProblems...)

	res := Result{
		Warnings:     warnings,
		AbsentTables: sf.absent,
		Strategies: chsql.ResolvedSchemaStrategies{
			Metrics: chsql.SchemaStrategies{
				MetricsTimestamp:     metricsTimestamp,
				SumTimestampTimezone: sumTimestampTimezone(req.Metrics, sf.metricsTimestamps),
				SortingKeyPrefixes: sf.sortingKeysOf(
					req.Metrics.GaugeTable, req.Metrics.SumTable, req.Metrics.HistogramTable, req.Metrics.ExpHistogramTable,
				),
				TableShapes: sf.tableShapes(
					func(cols []string) chsql.TableShape { return chsql.MetricsTableShape(req.Metrics, cols) },
					req.Metrics.GaugeTable, req.Metrics.SumTable, req.Metrics.HistogramTable,
					req.Metrics.ExpHistogramTable, req.Metrics.SummaryTable,
				),
			},
			Logs: chsql.SchemaStrategies{
				Attrs:              attrStrategiesFor(sf.jsonColsByTable[req.Logs.LogsTable]),
				SortingKeyPrefixes: sf.sortingKeysOf(req.Logs.LogsTable),
				TableShapes: sf.tableShapes(
					func(cols []string) chsql.TableShape { return chsql.LogsTableShape(req.Logs, cols) },
					req.Logs.LogsTable,
				),
			},
			Traces: chsql.SchemaStrategies{
				Attrs:              attrStrategiesFor(sf.jsonColsByTable[req.Traces.SpansTable]),
				SortingKeyPrefixes: sf.sortingKeysOf(req.Traces.SpansTable),
				TableShapes: sf.tableShapes(
					func(cols []string) chsql.TableShape { return chsql.TracesTableShape(req.Traces, cols) },
					req.Traces.SpansTable,
				),
			},
		},

		StaleMarkerFlagsMissing: sf.flagsMissing,
		StaleMarkerFlagsPresent: flagsPresent,
	}
	if len(problems) == 0 {
		return res
	}
	var b strings.Builder
	b.WriteString("requirements check failed:")
	for _, p := range problems {
		b.WriteString("\n  - ")
		b.WriteString(p)
	}
	res.Fatal = fmt.Errorf("%s", b.String())
	return res
}

// anyMetricTableAbsent reports whether absent names one of m's metric tables
// that the Flags probe covers.
func anyMetricTableAbsent(m schema.Metrics, absent []string) bool {
	for _, t := range []string{m.GaugeTable, m.SumTable, m.HistogramTable, m.ExpHistogramTable} {
		if t != "" && slices.Contains(absent, t) {
			return true
		}
	}
	return false
}

// StaleMarkerFlagsEstablishable reports whether every metric table the
// Flags probe covers either carries m.FlagsColumn or is absent — schema
// apply provisions an absent table from the collector exporter's template,
// which carries the column. It is the verdict [Run] reaches for
// StaleMarkerFlagsPresent once the schema is provisioned, taken before the
// provisioning, so the downsample tier's views — created by that
// provisioning — skip stale-marker rows exactly when the PromQL read path
// recognises them (schema.Metrics.StaleMarkerFlagsColumn). A schema naming
// no Flags column reports false.
func StaleMarkerFlagsEstablishable(ctx context.Context, q Querier, database string, m schema.Metrics) (bool, error) {
	if m.FlagsColumn == "" {
		return false, nil
	}
	for _, table := range []string{m.GaugeTable, m.SumTable, m.HistogramTable, m.ExpHistogramTable} {
		if table == "" {
			continue
		}
		sql, args := tableColumnsSQL(database, table)
		rows, err := q.QueryNameTypePairs(ctx, sql, args...)
		if err != nil {
			return false, fmt.Errorf("preflight: introspect table %s: %w", table, err)
		}
		if len(rows) == 0 {
			continue
		}
		if !slices.ContainsFunc(rows, func(r chclient.NameTypePair) bool { return r.Name == m.FlagsColumn }) {
			return false, nil
		}
	}
	return true, nil
}

// ResolveStaleMarkerFlags returns m with FlagsColumnProbed set to r's
// StaleMarkerFlagsPresent. Stale markers are recognised only when every
// table a metrics scan may cover — a merge()/UnionTables scan reads gauge
// and sum together, and the histogram arms read the histogram tables —
// was found carrying the column; on any other probe result, including a
// Result that never probed, the read path references no Flags column.
func (r Result) ResolveStaleMarkerFlags(m schema.Metrics) schema.Metrics {
	m.FlagsColumnProbed = r.StaleMarkerFlagsPresent
	return m
}

// isUnreachable reports whether err is a transport / connectivity failure
// (ClickHouse not accepting connections yet) rather than a server-side
// rejection. It prefers typed detection — a *net.OpError (dial / read / write
// at the socket layer, e.g. connect: connection refused, no route to host)
// or any net.Error reporting a timeout — over string matching, since the
// clickhouse-go/v2 driver returns the raw dial error through its connection
// acquire path (the chclient stage-prefix wrappers use %w, preserving the
// chain). The named broad-substring fallback below only catches transport
// failures the driver might wrap opaquely enough to defeat errors.As; it is
// deliberately narrow to transport phrasing so a server-side error (a too-old
// version rejection, a wrong-shape introspection result) never matches.
func isUnreachable(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return matchesTransportPhrase(err)
}

// chCodeUnknownDatabase is ClickHouse's UNKNOWN_DATABASE server error code
// (ErrorCodes.cpp: 81), raised as "Database <name> does not exist". On a cold
// cluster the configured database may not exist yet, and the connection carries
// it as the session default (Auth.Database) — so even a database-independent
// probe like SELECT version() fails with this code until an external writer
// (the collector) or the auto-create hook creates the database.
const chCodeUnknownDatabase = 81

// isDatabaseAbsent reports whether err is ClickHouse's UNKNOWN_DATABASE
// rejection (code 81). It prefers typed detection — errors.As against
// *clickhouse.Exception checking Code — mirroring the chclient memory-limit
// detector; the named broad-substring fallback only catches the case where the
// driver wraps the exception opaquely enough to defeat errors.As. The phrases
// are deliberately narrow to the UNKNOWN_DATABASE vocabulary so a successful
// query whose result data merely mentions a database name never trips it.
func isDatabaseAbsent(err error) bool {
	if err == nil {
		return false
	}
	var ex *clickhouse.Exception
	if errors.As(err, &ex) && ex.Code == chCodeUnknownDatabase {
		return true
	}
	return matchesUnknownDatabasePhrase(err)
}

// matchesUnknownDatabasePhrase is the string-matching fallback for
// isDatabaseAbsent. "unknown_database" is the distinctive code name the server
// appends; the "database … does not exist" pair covers a wrapper that drops the
// code name but keeps the message.
func matchesUnknownDatabasePhrase(err error) bool {
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "unknown_database") {
		return true
	}
	return strings.Contains(msg, "database") && strings.Contains(msg, "does not exist")
}

// transportPhrases are the lower-cased substrings that mark a connectivity
// failure when the driver wraps the underlying error opaquely enough that
// errors.As on *net.OpError / net.Error no longer reaches it. Kept narrow to
// transport vocabulary so a server-side rejection never trips it.
var transportPhrases = []string{
	"connection refused",
	"connection reset",
	"no route to host",
	"network is unreachable",
	"no such host",
	"i/o timeout",
	"dial tcp",
}

// matchesTransportPhrase is the string-matching fallback for isUnreachable.
func matchesTransportPhrase(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, p := range transportPhrases {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

// checkVersion runs gate 1: it reads version() and compares the parsed
// major.minor against the effective floor. Two error classes are returned
// separately so the caller short-circuits to the matching transient state: a
// TRANSPORT error (ClickHouse not reachable) via unreachable, and an
// UNKNOWN_DATABASE error (the configured database does not exist yet — the
// connection carries it as the session default, so even version() fails) via
// dbAbsent. An unreadable-but-reachable response against an existing database
// (other server-side query error, empty result, or unparseable / too-old
// version) is a fatal problem (never a silent pass).
//
// A server that clears the floor but sits on a known-defective line (an
// upstream regression cerberus cannot emit around) yields no problem and a
// warning instead — the gateway boots, degraded on the named surface only.
func checkVersion(ctx context.Context, q Querier, req Requirements) (problems, warnings []string, unreachable, dbAbsent error) {
	min := req.minVersion()
	rateNote := "native rate disabled"
	if req.NativeRateEnabled {
		rateNote = "native rate enabled"
	}

	sql, args := chsql.NewQuery().Select(chsql.Call("version")).Build()
	rows, err := q.QueryStrings(ctx, sql, args...)
	if err != nil {
		if isUnreachable(err) {
			return nil, nil, err, nil
		}
		if isDatabaseAbsent(err) {
			return nil, nil, nil, err
		}
		return []string{fmt.Sprintf("could not read clickhouse version: %v", err)}, nil, nil, nil
	}
	if len(rows) == 0 {
		return []string{"clickhouse version query returned no rows"}, nil, nil, nil
	}
	raw := strings.TrimSpace(rows[0])
	at := ""
	if req.Addr != "" {
		at = " at " + req.Addr
	}
	got, ok := chopt.ParseVersion(raw)
	if !ok {
		return []string{fmt.Sprintf("clickhouse version %q%s is unparseable; required minimum %s (%s)", raw, at, min, rateNote)}, nil, nil, nil
	}
	if !got.AtLeast(min) {
		return []string{fmt.Sprintf("clickhouse version %s%s is below the required minimum %s (%s)", raw, at, min, rateNote)}, nil, nil, nil
	}
	if note := defectNote(raw, got); note != "" {
		return nil, []string{note}, nil, nil
	}
	return nil, nil, nil, nil
}

// checkNestedColumnTTL judges req.Fleet for the traces Events/Links column
// TTL when the auto-create installs it. A build without the Nested column TTL
// fix is fatal: the schema apply refuses the TTL for as long as that server
// runs it. A fleet the probe did not read in full only warns: the apply
// refuses the TTL until a probe reads every server, and a later probe can.
func checkNestedColumnTTL(req Requirements) (problems, warnings []string) {
	if !req.NestedColumnTTL {
		return nil, nil
	}
	if unsafe, ok := chopt.NestedColumnTTLUnsafeBuild(req.Fleet.Versions); ok {
		return []string{fmt.Sprintf(
			"CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL is set, but %s; upgrade ClickHouse or set it to 0",
			chopt.NestedColumnTTLUnsafeReason(unsafe),
		)}, nil
	}
	if !req.Fleet.Complete || len(req.Fleet.Versions) == 0 {
		return nil, []string{fmt.Sprintf(
			"CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL is set, but the build of every ClickHouse server has not "+
				"been read, and each one needs the Nested column TTL fix (%s; fixed in %s); the schema apply "+
				"refuses the traces schema until a probe reads them all",
			chopt.NestedColumnTTLDefect, chopt.NestedColumnTTLFixedVersions(),
		)}
	}
	return nil, nil
}

// defaultStoragePolicy is the policy ClickHouse applies to a MergeTree table
// that names none — the effective policy for cerberus's auto-created tables
// when CERBERUS_SCHEMA_STORAGE_POLICY is unset. A server can define volumes on
// it (the `<default>` policy in storage_configuration), so a tiering rule
// against it is legitimate and worth verifying.
const defaultStoragePolicy = "default"

// checkStoragePolicy runs gate 3: it reads the volumes of the effective
// storage policy from system.storage_policies and reports the STORAGE-TIERING
// configurations that are accepted but do nothing.
//
// A ClickHouse storage policy only declares which volumes a table MAY use.
// Parts land on the first (hot) volume and stay there until a `TTL … TO VOLUME`
// rule moves them — so naming a multi-volume hot/cold policy with no such rule
// is silently inert: everything works, nothing tiers, and the only symptom is
// that the expensive volume keeps data that should have aged onto the cheap
// one. That is precisely the shape this gate exists to make loud.
//
// Everything here is a WARNING, never a fatal. None of it affects whether
// cerberus can answer a query — a storage layout is a cost property of the
// tables, not a correctness property of the gateway — so refusing to boot would
// convert a storage-bill problem into an outage. This matches the
// known-defective-server-line precedent above: report precisely, keep serving.
//
// The gate is skipped entirely (no probe at all) unless the operator configured
// a storage policy or a tiering volume: with neither, cerberus expresses no
// intent about storage layout and has nothing to check the server against.
func checkStoragePolicy(ctx context.Context, q Querier, req Requirements) (warnings []string, unreachable error) {
	if req.StoragePolicy == "" && req.TierVolume == "" {
		return nil, nil
	}
	policy := req.StoragePolicy
	if policy == "" {
		policy = defaultStoragePolicy
	}

	// Ordered by volume_priority so the rows arrive in the order ClickHouse
	// fills them: the first row IS the hot volume new parts are written to,
	// which is what the "nothing ever moves off it" warning names.
	sql, args := chsql.NewQuery().
		Select(chsql.Col("volume_name")).
		From(chsql.Qual("system", "storage_policies")).
		Where(chsql.Eq(chsql.Col("policy_name"), chsql.Lit(policy))).
		OrderBy(chsql.Col("volume_priority"), false).
		Build()
	rows, err := q.QueryStrings(ctx, sql, args...)
	if err != nil {
		if isUnreachable(err) {
			return nil, err
		}
		return []string{fmt.Sprintf(
			"could not verify storage policy %q against system.storage_policies: %v", policy, err,
		)}, nil
	}

	volumes := distinctInOrder(rows)
	if len(volumes) == 0 {
		return []string{fmt.Sprintf(
			"storage policy %q is not defined on the connected clickhouse server; "+
				"every table cerberus auto-creates with it would be rejected", policy,
		)}, nil
	}

	if req.TierVolume == "" {
		if len(volumes) > 1 {
			warnings = append(warnings, fmt.Sprintf(
				"storage policy %q has %d volumes (%s) but no tiering rule is configured, so nothing ever "+
					"moves off the first volume (%s): parts stay there until retention deletes them. "+
					"Set CERBERUS_SCHEMA_TIER_VOLUME + CERBERUS_SCHEMA_TIER_AFTER to emit the "+
					"TTL ... TO VOLUME clause that tiers them",
				policy, len(volumes), strings.Join(volumes, ", "), volumes[0],
			))
		}
		return warnings, nil
	}

	if !slices.Contains(volumes, req.TierVolume) {
		warnings = append(warnings, fmt.Sprintf(
			"tiering volume %q (CERBERUS_SCHEMA_TIER_VOLUME) is not a volume of storage policy %q "+
				"(volumes: %s), so the TTL ... TO VOLUME clause cerberus emits would be rejected on a "+
				"table create and moves nothing on tables that already exist",
			req.TierVolume, policy, strings.Join(volumes, ", "),
		))
	}
	return warnings, nil
}

// distinctInOrder returns the distinct, non-empty members of vals in their
// original order — the volume list of a storage policy, which
// system.storage_policies reports one row per volume, read in volume_priority
// order so the first element is the volume new parts are written to.
func distinctInOrder(vals []string) []string {
	seen := make(map[string]bool, len(vals))
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// tableReq describes the shape required of one configured table: its
// resolved name, the essential columns that must exist, and the subset of
// those that must be typed Map(String, String). An empty Name disables
// the table (e.g. an override blanked it) — it contributes no checks.
type tableReq struct {
	name    string
	columns []string
	attrMap []string
	// jsonAttrMapCompat allows this table's attrMap columns to alternatively
	// be typed JSON instead of Map(String,String) — cerberus issue #2777's
	// boot-probe compat gate (the upstream OTel exporter's `json:true`
	// schema variant). Only logs and traces set this: their attribute maps
	// are per-row lookups, so a JSON-typed column there boots with a
	// WARNING rather than a FATAL, and is surfaced through
	// Result.Strategies for internal/engine
	// to actually render queries against (the chsql.Builder
	// attribute-access-strategy threading: chsql's exprMapAccess /
	// exprFieldAccess / FnMapContainsKey render hooks all have a JSON
	// branch, wired for per-key lookups — LogQL label matchers /
	// detected_level / the OTelDottedFallbackChain candidate chain; TraceQL
	// span/resource/scope attribute matchers and comparisons, cerberus
	// issue #3062, verified against real ClickHouse via chDB differentials,
	// see internal/api/tempo/attr_strategy_json_chdb_test.go). Metrics
	// attribute maps carry SERIES IDENTITY — the whole map, positionally
	// sorted, contributes to the metric's label set — and the issue itself
	// scopes metrics out ("Metrics tables stay Map"), so a JSON-typed
	// metrics attribute column stays a genuine FATAL misconfiguration;
	// requiredTables leaves this false for every metrics tableReq.
	jsonAttrMapCompat bool
	// jsonQuerySupportedGaps names, in the boot warning, the query-time
	// capability still missing against a jsonAttrMapCompat table's
	// JSON-typed attribute column. Required whenever jsonAttrMapCompat is
	// true (checkTable's message composition has no other source for this
	// text). Cerberus issues #3063 (LogQL) and #3065 (TraceQL) closed every
	// query-time gap each signal's full-map operations and ad-hoc discovery
	// query builders used to have; the one gap that remains for BOTH — a
	// table whose ingestion ever used json_type_escape_dots_in_keys=1 or
	// mixed dotted-key encodings — is signal-agnostic, so
	// logsJSONQuerySupportedGaps / tracesJSONQuerySupportedGaps below name
	// only that. Ignored when jsonAttrMapCompat is false.
	jsonQuerySupportedGaps string
	// materializedColumns is the subset of columns that must be typed a
	// SPECIFIC ClickHouse type rather than checked for mere existence —
	// the materialized span/resource attribute columns an operator opted
	// into (cerberus issue #2776). Empty unless
	// schema.Traces.MaterializedSpanAttributeColumns /
	// MaterializedResourceAttributeColumns carry entries. Each entry's
	// expected type comes from schema.MaterializedAttributeColumnKindFor
	// keyed per attribute key (cerberus issue #2869) — most columns
	// expect schema.MaterializedAttributeColumnType
	// (LowCardinality(String)), a numeric key like http.status_code
	// expects schema.NumericMaterializedAttributeColumnType
	// (Nullable(Int32)) instead.
	materializedColumns []materializedColumnCheck
	// metricsTimestampColumns names the metrics timestamp columns whose
	// deployed type this table is probed for (TimeUnix, StartTimeUnix and
	// the Nested Exemplars.TimeUnix) — see resolveMetricsTimestamp. Empty
	// for every non-metrics table. A listed column the table lacks is not
	// reported here; the required-column check owns that.
	metricsTimestampColumns []string
	// staleMarkerFlags names the metrics Flags column (schema.Metrics.
	// FlagsColumn) this table is probed for, or "" for none. It is not a
	// required column: a metric table without it boots, and
	// Result.StaleMarkerFlagsMissing names the table so the caller can read
	// every row as a sample instead of emitting SQL against a column the
	// table lacks.
	staleMarkerFlags string
}

// materializedColumnCheck pairs one materialized attribute column with
// the ClickHouse type it must report in system.columns — see
// tableReq.materializedColumns.
type materializedColumnCheck struct {
	column       string
	expectedType string
}

// logsJSONQuerySupportedGaps / tracesJSONQuerySupportedGaps name, for
// checkTable's boot-warning text, the query-time capability that remains
// UNSUPPORTED against a jsonAttrMapCompat table's JSON-typed attribute
// column — see tableReq.jsonQuerySupportedGaps. Declared as constants
// (rather than composed inline in requiredTables) so the exact sentence
// checkTable renders is reviewable in one place per signal, matching
// invariant 13's spirit for meaning-bearing literals.
const (
	logsJSONQuerySupportedGaps = "a table whose ingestion ever used " +
		"json_type_escape_dots_in_keys=1 or mixed dotted-key encodings — every rendering " +
		"targets ClickHouse's DEFAULT dot-nesting behaviour only, and no boot-time schema " +
		"check can rule out a past or mixed ingestion-time setting (tracked as cerberus " +
		"issue #3063; see docs/operations.md for the full design rationale)"
	tracesJSONQuerySupportedGaps = "a table whose ingestion ever used " +
		"json_type_escape_dots_in_keys=1 or mixed dotted-key encodings — every rendering " +
		"targets ClickHouse's DEFAULT dot-nesting behaviour only, and no boot-time schema " +
		"check can rule out a past or mixed ingestion-time setting (tracked as cerberus " +
		"issue #3065; see docs/operations.md for the full design rationale)"
)

// requiredTables resolves the active config into the per-table shape
// requirements. Only the columns the emitters actually read are listed —
// the essential keys (timestamp / value / identity columns) plus the
// attribute maps, validated against the override-resolved names.
//
// A signal contributes its tables only when req.effectiveSignals() reports
// it enabled (#1949): a process that does not serve a head never gates
// boot-time introspection, the fatal shape gate, or /readyz on that head's
// tables existing, since a deployment that never ingests that signal will
// never provision them.
func requiredTables(req Requirements) []tableReq {
	signals := req.effectiveSignals()
	var tables []tableReq

	if signals.Metrics {
		m := req.Metrics
		// Gauge + Sum share the plain-sample shape: name, timestamp, value,
		// service, and the two attribute maps. These are the columns the
		// PromQL emitter projects for a Sample. The Flags column is probed,
		// not required: see tableReq.staleMarkerFlags.
		for _, t := range []string{m.GaugeTable, m.SumTable} {
			tables = append(tables, tableReq{
				name: t,
				columns: nonEmpty(
					m.MetricNameColumn, m.TimestampColumn, m.ValueColumn,
					m.ServiceNameColumn, m.AttributesColumn, m.ResourceAttributesColumn,
				),
				staleMarkerFlags:        m.FlagsColumn,
				attrMap:                 nonEmpty(m.AttributesColumn, m.ResourceAttributesColumn, m.ScopeAttributesColumn),
				metricsTimestampColumns: metricsTimestampColumns(m),
			})
		}
		// Histogram + exp-histogram carry the decomposed observation columns
		// instead of a Value: Count / Sum live on the row keyed by the bare
		// metric name. The attribute maps still apply.
		for _, t := range []string{m.HistogramTable, m.ExpHistogramTable} {
			tables = append(tables, tableReq{
				name: t,
				columns: nonEmpty(
					m.MetricNameColumn, m.TimestampColumn, m.CountColumn, m.SumColumn,
					m.AttributesColumn, m.ResourceAttributesColumn,
				),
				staleMarkerFlags:        m.FlagsColumn,
				attrMap:                 nonEmpty(m.AttributesColumn, m.ResourceAttributesColumn, m.ScopeAttributesColumn),
				metricsTimestampColumns: metricsTimestampColumns(m),
			})
		}
	}

	if signals.Logs {
		l := req.Logs
		tables = append(tables, tableReq{
			name: l.LogsTable,
			columns: nonEmpty(
				l.TimestampColumn, l.BodyColumn, l.ServiceNameColumn,
				l.AttributesColumn, l.ResourceAttributesColumn,
			),
			attrMap:                nonEmpty(l.AttributesColumn, l.ResourceAttributesColumn, l.ScopeAttributesColumn),
			jsonAttrMapCompat:      true,
			jsonQuerySupportedGaps: logsJSONQuerySupportedGaps,
		})
	}

	if signals.Traces {
		tr := req.Traces
		// materializedChecks lists the operator-configured span + resource
		// materialized attribute columns (cerberus issue #2776, nil unless
		// CERBERUS_SCHEMA_TRACES_MATERIALIZED_ATTRS_ENABLED): essential-column
		// existence AND per-key typing (cerberus issue #2869) are both
		// validated, exactly like the attribute maps above — a
		// configured-but-missing/wrong-type column is a genuine FATAL
		// wrong-shape finding, since the operator's own config declared it
		// should exist.
		materializedChecks := materializedAttributeColumnChecks(tr.MaterializedSpanAttributeColumns, tr.MaterializedResourceAttributeColumns)
		materializedCols := make([]string, len(materializedChecks))
		for i, c := range materializedChecks {
			materializedCols[i] = c.column
		}
		tables = append(tables, tableReq{
			name: tr.SpansTable,
			columns: append(nonEmpty(
				tr.TraceIDColumn, tr.SpanIDColumn, tr.SpanNameColumn, tr.ServiceNameColumn,
				tr.DurationColumn, tr.StartTimeColumn,
				tr.AttributesColumn, tr.ResourceAttributesColumn,
			), materializedCols...),
			attrMap:                nonEmpty(tr.AttributesColumn, tr.ResourceAttributesColumn, tr.ScopeAttributesColumn),
			jsonAttrMapCompat:      true,
			jsonQuerySupportedGaps: tracesJSONQuerySupportedGaps,
			materializedColumns:    materializedChecks,
		})
	}

	return tables
}

// materializedAttributeColumnChecks returns the deployed {column: expected
// type} checks across both materialized-attribute registries (cerberus
// issue #2776), sorted by column name for deterministic iteration/testing.
// The expected type comes from schema.MaterializedAttributeColumnKindFor,
// looked up per KEY (the registries' map key, not the column name it
// resolves to) since that is what carries the numeric-vs-string typing
// decision (cerberus issue #2869).
func materializedAttributeColumnChecks(registries ...map[string]string) []materializedColumnCheck {
	byColumn := make(map[string]string)
	for _, reg := range registries {
		for key, col := range reg {
			expected := schema.MaterializedAttributeColumnType
			if schema.MaterializedAttributeColumnKindFor(key) == schema.MaterializedColumnKindNumeric {
				expected = schema.NumericMaterializedAttributeColumnType
			}
			byColumn[col] = expected
		}
	}
	cols := make([]string, 0, len(byColumn))
	for col := range byColumn {
		cols = append(cols, col)
	}
	slices.Sort(cols)
	out := make([]materializedColumnCheck, len(cols))
	for i, col := range cols {
		out[i] = materializedColumnCheck{column: col, expectedType: byColumn[col]}
	}
	return out
}

// nonEmpty returns the non-empty members of vals in order. Schema fields
// left blank (e.g. ScopeAttributes on traces, which the upstream template
// omits) are dropped so they never produce a spurious missing-column
// failure.
func nonEmpty(vals ...string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// checkSchema runs gate 2: for each configured table it reads the
// deployed (name, type) columns from system.columns and validates that
// every essential column exists, with the attribute-map columns typed
// Map(String, String) — or, on a jsonAttrMapCompat table (logs/traces),
// JSON, which is accepted with a WARNING rather than a FATAL (see
// tableReq.jsonAttrMapCompat). Distinct tables that resolve to the same
// physical name (Gauge==Sum on a collapsed schema) are introspected once.
//
// It returns four values: the FATAL wrong-shape problems (missing columns /
// wrong attribute-map types / introspection errors) for the aggregated boot
// failure, the ABSENT-table names — tables system.columns reports zero rows
// for, i.e. not yet provisioned — the boot-probe WARNINGS (a
// jsonAttrMapCompat table whose attribute map is JSON-typed), and
// jsonColsByTable, the JSON-typed attribute columns found per jsonAttrMapCompat
// table name (logs and traces) — Run resolves
// this into Result.Strategies. An
// entirely-absent table is transient (the schema race), so it lands in the
// second value and is NOT a wrong-shape problem; a table that exists but has
// the wrong columns is.
func checkSchema(ctx context.Context, q Querier, req Requirements) (f schemaFindings, unreachable error) {
	seen := map[string]bool{}
	f.jsonColsByTable = map[string][]string{}
	f.sortingKeys = map[string][]string{}
	f.sortingKeyColumns = map[string][]string{}
	for _, t := range requiredTables(req) {
		if t.name == "" || seen[t.name] {
			continue
		}
		seen[t.name] = true
		tf, unreach := checkTable(ctx, q, req.Database, t)
		if unreach != nil {
			// A transport failure mid-introspection means the server dropped
			// (or never came up): abandon the shape gate and report unreachable
			// so the caller waits rather than recording a half-introspected
			// schema as wrong-shape.
			return schemaFindings{}, unreach
		}
		f.problems = append(f.problems, tf.problems...)
		if tf.flagsMissing {
			f.flagsMissing = append(f.flagsMissing, t.name)
		}
		f.warnings = append(f.warnings, tf.warnings...)
		if tf.absent {
			f.absent = append(f.absent, t.name)
		}
		if len(tf.jsonCols) > 0 {
			f.jsonColsByTable[t.name] = append(f.jsonColsByTable[t.name], tf.jsonCols...)
		}
		f.metricsTimestamps = append(f.metricsTimestamps, tf.metricsTimestamps...)
		if tf.sortingKey.known {
			f.sortingKeys[t.name] = tf.sortingKey.prefix
		}
		if tf.sortingKey.columns != nil {
			f.sortingKeyColumns[t.name] = tf.sortingKey.columns
		}
		if tf.sortingKey.warning != "" {
			f.warnings = append(f.warnings, tf.sortingKey.warning)
		}
	}
	return f, nil
}

// sortingKeysOf returns the sorting-key prefixes the probe read for tables,
// keyed by table name, or nil when it read none of them.
func (f schemaFindings) sortingKeysOf(tables ...string) map[string][]string {
	var out map[string][]string
	for _, t := range tables {
		prefix, ok := f.sortingKeys[t]
		if !ok {
			continue
		}
		if out == nil {
			out = map[string][]string{}
		}
		out[t] = prefix
	}
	return out
}

// tableShapes returns the chsql.TableShape of each of tables, named by
// table name, that shape builds from the sort columns the probe read for it
// (nil — the provisioned key — where it read none).
func (f schemaFindings) tableShapes(shape func(sortColumns []string) chsql.TableShape, tables ...string) map[string]chsql.TableShape {
	out := make(map[string]chsql.TableShape, len(tables))
	for _, t := range tables {
		if t != "" {
			out[t] = shape(f.sortingKeyColumns[t])
		}
	}
	return out
}

// schemaFindings is what checkSchema's gate-2 pass found across every
// configured table: the FATAL wrong-shape problems, the ABSENT tables, the
// boot-probe warnings, the JSON-typed attribute columns per
// jsonAttrMapCompat table, the metric tables lacking their Flags column, the
// deployed type of every metrics timestamp column found, the sorting-key
// prefix of every table whose key the probe knows, and the sort columns of
// every table whose key it read.
type schemaFindings struct {
	problems          []string
	absent            []string
	warnings          []string
	jsonColsByTable   map[string][]string
	flagsMissing      []string
	metricsTimestamps []deployedColumn
	sortingKeys       map[string][]string
	sortingKeyColumns map[string][]string
}

// tableFindings is checkTable's verdict on one table — see schemaFindings
// for each field; absent and flagsMissing are this table's own flags.
type tableFindings struct {
	problems          []string
	warnings          []string
	jsonCols          []string
	absent            bool
	flagsMissing      bool
	metricsTimestamps []deployedColumn
	sortingKey        sortingKeyFinding
}

// tableColumnsSQL lists one table's (name, type) columns from
// system.columns; a table that does not exist lists none.
func tableColumnsSQL(database, table string) (string, []any) {
	return chsql.NewQuery().
		Select(chsql.Col("name"), chsql.Col("type")).
		From(chsql.Qual("system", "columns")).
		Where(
			chsql.Eq(chsql.Col("database"), chsql.Lit(database)),
			chsql.Eq(chsql.Col("table"), chsql.Lit(table)),
		).
		Build()
}

// checkTable introspects one table via system.columns and validates its
// shape. It returns the per-table wrong-shape problems, the boot-probe
// warnings, plus an absent flag.
//
//   - A table that reports ZERO columns is treated as absent (not yet
//     provisioned): absent=true, no wrong-shape problem. The caller turns
//     this into a transient NOT-READY state, not a boot failure.
//   - A TRANSPORT error (ClickHouse unreachable) is returned via the fourth
//     value so the caller short-circuits to the transient Unreachable state —
//     a dial failure is not a clean "table missing" signal, but it is just as
//     transient as an absent table.
//   - A non-transport query error is fatal (the introspection failed against
//     a reachable server) and is reported as a problem.
//   - Otherwise each missing column and each wrong attribute-map type is
//     reported individually so the aggregated message is complete — except a
//     JSON-typed attribute map on a jsonAttrMapCompat table (logs/traces),
//     which is a WARNING instead of a problem (cerberus issue #2777 phase 1
//     boot-probe compat; see tableReq.jsonAttrMapCompat and isJSONAttrType).
//
// flagsMissing reports a table that exists without its t.staleMarkerFlags
// column, and comes with a warning naming the consequence. A table that
// exists also has its sorting key read (probeSortingKey).
func checkTable(ctx context.Context, q Querier, database string, t tableReq) (f tableFindings, unreachable error) {
	sql, args := tableColumnsSQL(database, t.name)
	rows, err := q.QueryNameTypePairs(ctx, sql, args...)
	if err != nil {
		if isUnreachable(err) {
			return tableFindings{}, err
		}
		return tableFindings{problems: []string{fmt.Sprintf("could not introspect table %s: %v", t.name, err)}}, nil
	}
	if len(rows) == 0 {
		// Entirely absent: the schema has not been provisioned yet. This is
		// the transient startup race, not a misconfiguration — surface it as
		// absent so the caller waits (NOT READY) rather than exiting.
		return tableFindings{absent: true}, nil
	}
	problems, warnings, jsonCols, flagsMissing := checkTableColumns(t, rows)
	f = tableFindings{problems: problems, warnings: warnings, jsonCols: jsonCols, flagsMissing: flagsMissing}
	for _, col := range t.metricsTimestampColumns {
		if i := slices.IndexFunc(rows, func(r chclient.NameTypePair) bool { return r.Name == col }); i >= 0 {
			f.metricsTimestamps = append(f.metricsTimestamps, deployedColumn{table: t.name, column: col, typ: rows[i].Type})
		}
	}
	f.sortingKey, unreachable = probeSortingKey(ctx, q, database, t.name)
	if unreachable != nil {
		return tableFindings{}, unreachable
	}
	return f, nil
}

// checkTableColumns validates one introspected table's (name, type) rows
// against t — see checkTable.
func checkTableColumns(t tableReq, rows []chclient.NameTypePair) (problems, warnings, jsonCols []string, flagsMissing bool) {
	types := make(map[string]string, len(rows))
	for _, r := range rows {
		types[r.Name] = r.Type
	}

	for _, col := range t.columns {
		if _, ok := types[col]; !ok {
			problems = append(problems, fmt.Sprintf("table %s: missing required column %s", t.name, col))
		}
	}
	if t.staleMarkerFlags != "" {
		if _, ok := types[t.staleMarkerFlags]; !ok {
			flagsMissing = true
			warnings = append(warnings, fmt.Sprintf(
				"table %s has no %s column: Prometheus stale markers (OTel NoRecordedValue points) "+
					"cannot be recognised, so every metrics row is read as a sample",
				t.name, t.staleMarkerFlags,
			))
		}
	}
	for _, col := range t.attrMap {
		got, ok := types[col]
		if !ok {
			// The missing-column loop above already flagged it when the
			// column is one of the essential columns; attribute maps are
			// always in that set, so a type check on an absent column would
			// double-report. Skip — the missing-column message stands.
			continue
		}
		if normalizeType(got) == attrMapType {
			continue
		}
		if t.jsonAttrMapCompat && isJSONAttrType(got) {
			// Boot-probe compat (cerberus issue #2777): a JSON-typed
			// attribute map on logs/traces boots instead of FATALing, and
			// the column is surfaced through jsonColsByTable so the query
			// emitters render against it (Result.Strategies). Every jsonAttrMapCompat table has a
			// real, tested chsql JSON rendering path for per-key attribute
			// lookups (logs since cerberus issue #2777's original PR, traces
			// since #3062), so the warning names the KNOWN remaining gaps
			// (t.jsonQuerySupportedGaps, which differs per signal) rather
			// than claiming nothing works.
			jsonCols = append(jsonCols, col)
			warnings = append(warnings, fmt.Sprintf(
				"table %s column %s: JSON-typed attribute schema detected (cerberus issue #2777) — "+
					"per-key attribute lookups and comparisons against this column are supported. "+
					"Unsupported against this column: %s",
				t.name, col, t.jsonQuerySupportedGaps,
			))
			continue
		}
		problems = append(problems, fmt.Sprintf(
			"table %s column %s: expected %s, found %s", t.name, col, attrMapType, got,
		))
	}
	for _, chk := range t.materializedColumns {
		got, ok := types[chk.column]
		if !ok {
			// Same double-report guard as the attrMap loop above: a
			// materialized attribute column is always in t.columns too, so
			// the missing-column loop already flagged an absent one.
			continue
		}
		// A direct comparison, not normalizeType: that helper specifically
		// unwraps a LowCardinality(String) map VALUE type down to "String"
		// for the attrMapType check above, which would make a
		// LowCardinality(String) TOP-LEVEL column — one shape this check
		// expects — compare unequal to itself. Whitespace is a non-issue
		// here: neither schema.MaterializedAttributeColumnType nor
		// schema.NumericMaterializedAttributeColumnType has nested
		// comma-separated args for system.columns to space out.
		if got != chk.expectedType {
			problems = append(problems, fmt.Sprintf(
				"table %s column %s: expected %s, found %s", t.name, chk.column, chk.expectedType, got,
			))
		}
	}
	return problems, warnings, jsonCols, flagsMissing
}

// normalizeType canonicalises a ClickHouse type string for comparison:
// inner whitespace is stripped so "Map(String, String)" (the spacing
// system.columns reports) matches the canonical attrMapType. A LowCardinality
// wrapper around the map's value type is unwrapped so the OTel-CH
// Map(String, LowCardinality(String)) variant some exporters emit is
// accepted as the expected map shape.
func normalizeType(s string) string {
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "LowCardinality(String)", "String")
	return s
}
