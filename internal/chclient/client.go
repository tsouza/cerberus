// Package chclient is a thin wrapper around clickhouse-go/v2 that the API
// layer uses to execute emitted SQL.
package chclient

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"maps"
	"net"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/semaphore"

	"github.com/tsouza/cerberus/internal/cerbtrace"
)

// tracer emits the `execute` pipeline-stage span on every ClickHouse
// round-trip.
var tracer = otel.Tracer("github.com/tsouza/cerberus/internal/chclient")

// OpenTelemetry semantic-conventions attribute keys for the execute
// span. cerberus uses the v1.0-vintage db.system / db.statement keys
// for compatibility with dashboards already pivoting on them.
//
// peer.service / server.address are the canonical OTel signals the
// `servicegraph` connector (and Tempo's built-in service-graph
// metrics-generator) read off client-kind spans to derive the
// caller -> callee edge. Stamping `peer.service="clickhouse"` on
// every execute span gives Grafana's Tempo Service Graph tab the
// cerberus -> clickhouse hop with no extra trace post-processing.
var (
	attrDBSystem    = attribute.Key("db.system")
	attrDBStatement = attribute.Key("db.statement")
	attrPeerService = attribute.Key("peer.service")
	attrServerAddr  = attribute.Key("server.address")
	attrNetPeerName = attribute.Key("net.peer.name")
)

// peerServiceClickHouse is the constant `peer.service` value stamped on
// every execute span. It is the logical service name the servicegraph
// connector uses as the "server" side of the edge. Constant because
// every CH host cerberus talks to is the same logical service from the
// caller's perspective — sharding / replication is below the trace's
// abstraction layer.
const peerServiceClickHouse = "clickhouse"

// defaultDialTimeout is the fallback connection-dial budget applied when
// Config.DialTimeout is left zero. It mirrors clickhouse-go's own implicit
// 5s default and is named here so both buildOptions (the driver option) and
// resolveDialTimeout (the breaker recovery-ping budget) read the same value —
// the recovery ping MUST be allowed at least one full fresh dial.
const defaultDialTimeout = 5 * time.Second

// resolveDialTimeout returns the effective connection-dial budget for cfg:
// the operator-set Config.DialTimeout, or defaultDialTimeout when unset. It
// is the single source of truth for the dial ceiling — buildOptions hands it
// to the driver, and the breaker recovery loop sizes its synthetic-ping
// timeout off it (see recoveryPingTimeout).
func resolveDialTimeout(cfg Config) time.Duration {
	if cfg.DialTimeout > 0 {
		return cfg.DialTimeout
	}
	return defaultDialTimeout
}

// startExecuteSpan opens an `execute` span carrying the standard
// db.system + db.statement semantic-conventions attributes plus the
// cerberus.sql_length counter. The span is opened as SpanKindClient
// with peer.service + server.address so the OTel-Collector
// `servicegraph` connector picks up the cerberus -> clickhouse edge.
// Returns the derived context and span.
func startExecuteSpan(ctx context.Context, sql, addr string) (context.Context, trace.Span) {
	stmt := cerbtrace.Truncate(sql, cerbtrace.MaxStatementLen)
	attrs := []attribute.KeyValue{
		attrDBSystem.String("clickhouse"),
		attrDBStatement.String(stmt),
		attrPeerService.String(peerServiceClickHouse),
		cerbtrace.AttrSQLLength.Int(len(sql)),
	}
	if addr != "" {
		// server.address is the modern semconv key; net.peer.name is the
		// pre-v1.21 alias still consumed by older dashboards. Stamp both
		// so neither generation breaks.
		attrs = append(
			attrs,
			attrServerAddr.String(addr),
			attrNetPeerName.String(addr),
		)
	}
	return tracer.Start(
		ctx, cerbtrace.SpanExecute,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
}

// Config describes a single ClickHouse connection.
type Config struct {
	Addr     string // host:port, e.g. "clickhouse:9000"; the canonical endpoint stamped on execute spans
	Database string
	Username string
	Password string

	// Addrs is the full ClickHouse endpoint list when more than one host is
	// configured (CERBERUS_CH_ADDR accepts a comma-separated list). When
	// non-empty it is the authoritative Addr slice handed to the driver; the
	// scalar Addr field is then Addrs[0] and is used only for the execute-span
	// server.address attribute + startup logging (one logical CH service from
	// the caller's view — sharding / replication is below the trace's
	// abstraction). When empty the driver dials the single Addr. clickhouse-go
	// applies ConnOpenStrategy across the slice (see ConnOpenStrategy below).
	Addrs []string

	// Protocol selects the ClickHouse wire protocol: clickhouse.Native (the
	// default, host:port 9000) or clickhouse.HTTP (8123). The native protocol
	// is the cerberus default and the only one the chaos / e2e lanes exercise;
	// HTTP is offered for environments that can only egress 8123 (some managed
	// CH offerings, restrictive proxies). The HTTP-only knobs (HTTPHeaders,
	// HTTPURLPath, HTTPMaxConnsPerHost, HTTPProxyURL) are inert under Native —
	// internal/config rejects setting them with Protocol=native so a
	// silently-ignored value can never ship.
	Protocol clickhouse.Protocol

	// ConnOpenStrategy controls how the driver picks a host from Addrs:
	// clickhouse.ConnOpenInOrder (the default — try hosts in listed order,
	// falling through to the next on failure) or clickhouse.ConnOpenRoundRobin
	// (rotate per connection). It is meaningful only with a multi-host Addrs; a
	// round-robin strategy with a single address is benign but pointless
	// (internal/config notes it, not rejects it).
	ConnOpenStrategy clickhouse.ConnOpenStrategy

	// TLS, when non-nil, makes the driver dial ClickHouse over TLS. cerberus
	// builds it (crypto/tls + crypto/x509) only when CERBERUS_CH_TLS_ENABLED is
	// true, populating the CA pool / client cert (mTLS) / ServerName /
	// InsecureSkipVerify from the CERBERUS_CH_TLS_* knobs. A nil TLS (the
	// default) dials plaintext, byte-unchanged from before this knob existed.
	TLS *tls.Config

	// ReadTimeout caps how long a single socket read may block waiting for data
	// from ClickHouse. When zero, buildOptions DERIVES it from QueryTimeout (the
	// per-query wall-clock budget) so a stale half-open socket to a force-killed
	// pod cannot block much past the query budget — the deterministic
	// restart-recovery ceiling. A positive ReadTimeout overrides that derivation
	// (the first-class CERBERUS_CH_READ_TIMEOUT knob); internal/config enforces
	// ReadTimeout >= QueryTimeout so a socket read shorter than the query budget
	// can never kill a legitimate long query. Either way the ceiling is no
	// earlier than BackstopTimeout(QueryTimeout) (socketReadTimeout). clickhouse-go has NO native
	// write-timeout knob, so there is no symmetric WriteTimeout field.
	ReadTimeout time.Duration

	// Compression configures wire compression for the CH connection. nil (the
	// default) sends data uncompressed, byte-unchanged from before this knob.
	// cerberus builds it from CERBERUS_CH_COMPRESSION (none|lz4|zstd) +
	// CERBERUS_CH_COMPRESSION_LEVEL. Under the native protocol the driver honours
	// the level only for the lz4hc path; the level is still validated against the
	// method's documented range so a typo fails fast.
	Compression *clickhouse.Compression

	// BlockBufferSize is the driver's per-connection block buffer count
	// (clickhouse.Options.BlockBufferSize, default 2). Valid range 1..255 (uint8).
	// 0 leaves the driver default. Raising it can improve throughput on wide
	// result sets at the cost of memory.
	BlockBufferSize uint8

	// MaxCompressionBuffer caps the driver's compression buffer in bytes
	// (clickhouse.Options.MaxCompressionBuffer, default 10485760 = 10 MiB). 0
	// leaves the driver default; a positive value must be > 0.
	MaxCompressionBuffer int

	// FreeBufOnConnRelease, when true, makes the driver drop its preserved
	// memory buffer after each query (clickhouse.Options.FreeBufOnConnRelease) —
	// trades buffer-reuse throughput for a lower steady-state memory footprint.
	// Default false (driver default).
	FreeBufOnConnRelease bool

	// Debug enables clickhouse-go's legacy stdout debug logging
	// (clickhouse.Options.Debug). Default false. Noisy; for local diagnosis only.
	Debug bool

	// HTTPHeaders are extra headers attached to every HTTP-protocol request
	// (clickhouse.Options.HttpHeaders). Only consulted under Protocol=HTTP;
	// internal/config rejects setting them under Native.
	HTTPHeaders map[string]string

	// HTTPURLPath is an extra URL path prefix for HTTP-protocol requests
	// (clickhouse.Options.HttpUrlPath). HTTP-only (see HTTPHeaders).
	HTTPURLPath string

	// HTTPMaxConnsPerHost bounds the underlying http.Transport's per-host
	// connection count (clickhouse.Options.HttpMaxConnsPerHost). 0 leaves the
	// driver default. HTTP-only (see HTTPHeaders).
	HTTPMaxConnsPerHost int

	// HTTPProxyURL routes HTTP-protocol requests through an HTTP proxy
	// (clickhouse.Options.HTTPProxyURL). nil dials directly. HTTP-only
	// (see HTTPHeaders).
	HTTPProxyURL *url.URL

	// DialTimeout caps the initial connection dial. Zero falls back to 5s.
	DialTimeout time.Duration

	// PoolName names this client's connection pool in the pool-census gauges
	// (cerberus_ch_conn_open / _idle). The gauges are process-wide while pools
	// are not — cmd/cerberus keeps bootstrap pools open alongside the serving
	// one — so each concurrently-live pool needs its own name or their samples
	// collapse onto one series and one silently wins. Empty means
	// DefaultPoolName.
	PoolName string

	// MaxOpenConns caps the total number of pooled connections (busy +
	// idle) the driver will hold open to ClickHouse. clickhouse-go's
	// implicit default is MaxIdleConns+5 (≈10); cerberus makes it
	// explicit and configurable so the sharded-pushdown solver can raise
	// the ceiling for fan-out without silently inheriting the driver
	// default. When a query needs a connection and all MaxOpenConns are
	// in use, the acquire blocks up to DialTimeout and then fails with
	// clickhouse.ErrAcquireConnTimeout — a local pool-sizing signal, not
	// a CH-health failure (the breaker treats it neutrally; see
	// breaker.record). Zero falls back to defaultMaxOpenConns.
	MaxOpenConns int

	// MaxIdleConns caps the number of idle connections kept warm in the
	// pool for reuse. clickhouse-go's implicit default is 5; cerberus
	// makes it explicit. Zero falls back to defaultMaxIdleConns.
	MaxIdleConns int

	// ConnMaxLifetime caps how long a single pooled connection may live
	// before the driver recycles it. clickhouse-go's implicit default is
	// 1h; cerberus makes it explicit. Zero falls back to
	// defaultConnMaxLifetime. It is an age-eviction backstop for a stale
	// conn to a restarted backend (see KeepAliveEnabled for the primary
	// dead-peer detection mechanism).
	ConnMaxLifetime time.Duration

	// KeepAliveEnabled turns on TCP keepalive on every CH connection's
	// socket (via the New() DialContext dialer). It is the ROOT-CAUSE fix
	// for slow breaker recovery after a ClickHouse restart: clickhouse-go
	// (v2.46.0) has no idle-health knob, and a force-killed pod often
	// leaves the socket ESTABLISHED with no FIN/RST, so the driver's cheap
	// per-acquire socket check passes the dead conn through as healthy and
	// the next query blocks on a read until ReadTimeout (300s) — surfacing
	// as context.DeadlineExceeded, which is NOT a broken-conn error and so
	// is neither fast-retried nor evicted. With keepalive on, the kernel
	// probes the idle socket and, after KeepAliveProbes unanswered probes,
	// declares the peer dead; the blocked read then returns ECONNRESET fast
	// — which isBrokenConnError classifies, so withTransportRetry evicts +
	// redials. Keepalive probes fire ONLY on IDLE sockets, so a long
	// streaming query is never interrupted. Default false on a bare Config
	// (tests); internal/config always supplies the production true default.
	KeepAliveEnabled bool

	// KeepAliveIdle is how long a connection stays idle before the kernel
	// sends the first keepalive probe. Only consulted when KeepAliveEnabled.
	KeepAliveIdle time.Duration

	// KeepAliveInterval is the gap between successive keepalive probes once
	// probing has started. Only consulted when KeepAliveEnabled.
	KeepAliveInterval time.Duration

	// KeepAliveProbes is the number of unanswered keepalive probes after
	// which the socket is declared dead. Idle + Interval*Probes is the
	// worst-case dead-peer detection window. Only consulted when
	// KeepAliveEnabled.
	KeepAliveProbes int

	// MaxQuerySamples caps the number of Sample rows a single query may
	// load into memory. When a cursor drain crosses the budget,
	// iteration aborts and Cursor.Err() returns a *TooManySamplesError
	// (errors.Is ErrTooManySamples). 0 disables the budget. Mirrors
	// upstream Prometheus's --query.max-samples knob; cmd/cerberus
	// wires it from CERBERUS_QUERY_MAX_SAMPLES.
	MaxQuerySamples int64

	// BreakerThreshold is the number of consecutive CH-health failures
	// (within BreakerWindow) that trip the circuit breaker from CLOSED to
	// OPEN. 0 falls back to the breaker default (5). cmd/cerberus wires it
	// from CERBERUS_CH_BREAKER_THRESHOLD; see breaker.go for the state
	// machine. The defaults are the production-safe breaker constants, so
	// out-of-the-box behaviour is sensible without any tuning.
	BreakerThreshold int

	// BreakerWindow is the rolling window over which BreakerThreshold
	// consecutive failures must occur to trip the breaker. 0 falls back to
	// the breaker default (10s). cmd/cerberus wires it from
	// CERBERUS_CH_BREAKER_WINDOW.
	BreakerWindow time.Duration

	// BreakerOpenInterval is the OPEN-state backoff: after it elapses the
	// breaker admits a single HALF-OPEN probe. 0 falls back to the breaker
	// default (5s). cmd/cerberus wires it from
	// CERBERUS_CH_BREAKER_OPEN_INTERVAL.
	BreakerOpenInterval time.Duration

	// BreakerDisabled, when true, turns the circuit breaker into a no-op:
	// every call is admitted and the breaker can never trip, so a saturated
	// or dead CH surfaces as ordinary dial/query errors rather than
	// ErrCircuitOpen. Default false (breaker enabled). cmd/cerberus wires
	// it from CERBERUS_CH_BREAKER_ENABLED (enabled=false → disabled=true).
	BreakerDisabled bool

	// MaxQueryMemoryBytes caps ClickHouse's server-side memory use for
	// a single data-plane query: it is stamped as the per-query
	// `max_memory_usage` setting on every read-path query (QueryCursor
	// / Query / QueryStrings / QueryTimestampedLines / QueryMetricMeta
	// / QueryIndexStats / QueryIndexVolume / QueryExemplars /
	// QueryLabelSets). DDL / DML through Exec is exempt — schema
	// creation legitimately has different memory needs than the query
	// path. 0 = don't set the setting (ClickHouse server defaults
	// apply). cmd/cerberus wires it from CERBERUS_CH_QUERY_MAX_MEMORY.
	//
	// MaxQuerySamples bounds cerberus-process memory (rows drained
	// into Go); this bounds ClickHouse-process memory (the working set
	// the server materialises while evaluating the SQL). The k3d
	// dashboard run 27277793810 showed why both are needed: a 24h/15s
	// matrix query stayed under the sample budget client-side but blew
	// ClickHouse's server-total cap mid-stream (code 241), 502-ing the
	// panel. A query crossing this cap gets a *MemoryLimitError
	// rejection (errors.Is ErrMemoryLimitExceeded), classified by the
	// API heads as resource-exhausted, not internal.
	MaxQueryMemoryBytes int64

	// DataShardCount is the number of ClickHouse DATA shards behind this
	// deployment's `Distributed` tables — internal/chopt.ClusterTopology.
	// DataShardCount, the single source of truth (cerberus issue #3081),
	// threaded here so THIS client can apportion MaxQueryMemoryBytes by it
	// (cerberus issue #3122). 0 or 1 (the default) is an EXACT no-op: every
	// deployment that predates this field, and every single-data-shard
	// deployment, stamps max_memory_usage unchanged.
	//
	// A `Distributed`-engine read fans a SINGLE logical statement this
	// Client dispatches ("route A" — internal/solver/executor.go's own
	// terminology for the unrouted path) out across every one of
	// DataShardCount's independent data-shard nodes, each of which
	// enforces max_memory_usage against its OWN local working set. Once
	// DataShardCount > 1, stamping the RAW configured cap on that single
	// statement lets aggregate cluster-wide memory exposure scale with
	// DataShardCount for a request the solver never split at all — the
	// exact amplification internal/solver/executor.go's own kEff x
	// DataShardCount apportionment exists to close for a K-shard
	// fan-out (cerberus issue #3081), just one level up: a solver K-shard
	// fan-out ALSO reaches this same Distributed engine on every shard it
	// dispatches, so apportioning the base cap here is what a K=1 (never
	// routed) request needs, and is exactly what the solver's own
	// perShardMemoryBytes formula already assumes when it uses kEff=1 for
	// an unsplit statement (see querySettings and
	// chclient.ApportionMemoryBytes).
	DataShardCount int

	// DataShardFanoutCapOverride, when non-nil, replaces MaxOpenConns as
	// NewDataShardFanoutGate's resolved cap (cerberus issues #3081, #3128).
	// Nil (the default) means "the same size as this Client's own
	// connection pool" — reusing MaxOpenConns as the natural default rather
	// than inventing a new bare constant (invariant 13). See
	// NewDataShardFanoutGate's own doc for the full derivation.
	DataShardFanoutCapOverride *int64

	// QueryTimeout caps the server-side wall-clock duration of a
	// single data-plane query: it is stamped as the per-query
	// `max_execution_time` setting (with `timeout_overflow_mode=throw`)
	// on every read-path query, so a pathological query is ABORTED by
	// ClickHouse with TIMEOUT_EXCEEDED (code 159) instead of holding a
	// pooled connection + admit slot for its full unbounded duration.
	// DDL / DML through Exec is exempt — schema creation legitimately
	// takes longer than the query path. 0 = don't set the setting
	// (ClickHouse server defaults apply). cmd/cerberus wires it from
	// CERBERUS_QUERY_TIMEOUT (a duration string, e.g. "2m"; 0 disables).
	//
	// This is the wall-clock sibling of MaxQueryMemoryBytes: that bounds
	// the working set the server materialises, this bounds how long it
	// may run. A query crossing this cap gets a *QueryTimeoutError
	// rejection (errors.Is ErrQueryTimeout), classified by the API heads
	// as a head-idiomatic timeout (prom 503 errorType=timeout), not a
	// 5xx — CH is healthy when it enforces a cap. The standard
	// Prometheus ?timeout= query param min's with this default per
	// request (see WithQueryTimeout).
	QueryTimeout time.Duration

	// ColumnarMatrixDecode, when true, routes QueryCursor's `query_range`
	// matrix shape — the four-column (MetricName, Attributes Map(String,
	// String), TimeUnix, Value) projection the prom matrix pivot drains —
	// through a dedicated ch-go (low-level) decode path instead of the
	// per-row driver.Rows.Scan path. The columnar path reads each block's
	// Attributes Map sub-columns (proto.ColMap Keys/Values, exported by
	// ch-go but UNREACHABLE via clickhouse-go/v2's public API) as typed
	// slices and builds each series' label map ONCE per contiguous run
	// rather than once per row, eliminating the per-row reflect.MakeMap +
	// boxed SetMapIndex the row path pays on every sample even though the
	// cursor interns and discards all but the first per series (~47x faster
	// / ~38,000x fewer allocs on a 1M-row matrix in the GO/NO-GO measurement
	// that motivated this path).
	//
	// Default false: the row path is byte-unchanged when this is off, and
	// the columnar path produces BYTE-IDENTICAL Samples (same interning,
	// same SeriesID order, same budget-exceeded *TooManySamplesError) when
	// on — see the integration parity test. Any non-matrix QueryCursor shape
	// (the five-column Loki log-stream projection, metadata endpoints) falls
	// back to the row path even when the flag is set; the flag selects the
	// columnar decode ONLY for the exact matrix projection.
	//
	// This is the chclient's own source-agnostic knob. In production it is NOT
	// populated from an env var: cmd/cerberus leaves it false at New and calls
	// Client.UseColumnarMatrixDecode after the chopt EnabledSet resolves
	// columnar_result_decode (see internal/chopt). Setting it true here directly
	// is the construction path the parity test uses.
	ColumnarMatrixDecode bool
}

// Client is a stateless wrapper over a clickhouse-go/v2 connection pool.
//
// Every CH-touching method (Ping, Exec, Query, QueryCursor, QueryStrings,
// QueryMetricMeta, QueryIndexStats, QueryIndexVolume, QueryLabelSets) is
// guarded by a circuit breaker (see breaker.go). When CH goes dark the
// breaker trips after a short failure budget and methods return
// [ErrCircuitOpen] without dialling — the handler layer maps that into
// HTTP 503 with a `Retry-After` header sized from the tripped breaker's own
// recovery interval ([RetryAfterSeconds]) so clients back off for exactly as
// long as the circuit stays shut, instead of stacking inner-stage retries
// against a dead upstream.
//
// PER-HEAD ISOLATION (#94). A single *Client holds a registry of N
// breakers, one per [Head] (prom / loki / tempo / probe), all sharing the
// ONE driver.Conn pool. The data heads each get a distinct breaker via
// [Client.ForHead]: a query storm that trips the prom head's breaker
// fast-fails ONLY prom queries — loki and tempo keep their own CLOSED
// breakers and serve normally, and the readiness probe runs through its own
// HeadProbe breaker so /readyz stays GREEN. The shared driver.Conn means
// this isolates the 503-CASCADE + pod-eviction blast radius, NOT pool / CH
// server-side saturation (a fan-out that saturates CH can still slow the
// other heads — pool-acquire-timeouts are breaker-neutral by design) and NOT
// memory-cap (code-241) storms (those count as breaker SUCCESS). The breaker
// `br` field selected by a Client view determines which head's breaker its
// methods gate on; the bare *Client returned by [New] uses an unscoped
// breaker so direct (non-ForHead) callers — schema preflight, tests —
// behave exactly as a single-breaker Client did.
type Client struct {
	conn driver.Conn
	addr string // CH addr (host:port) — stamped on execute spans as server.address

	// protocol is Config.Protocol: the wire protocol conn speaks. It decides
	// whether a dispatch's actuals can be observed from the connection itself
	// (deliversProgressPackets).
	protocol clickhouse.Protocol

	// br is the breaker the CH-touching methods on THIS view gate on. New
	// sets it to an unscoped breaker; ForHead returns a shallow copy of the
	// Client with br swapped for that head's registry entry. A pointer (not
	// an embedded value) so a ForHead copy shares the SAME *breaker the
	// registry holds — the copy is a lightweight view over the shared pool +
	// the head's own breaker, never a second breaker.
	br *breaker

	// breakers is the immutable per-head breaker registry, built once in
	// buildBreakers and never mutated afterward (so concurrent reads need no
	// mutex; each *breaker keeps its own mu). Shared by every ForHead view
	// of this Client so a head's breaker state is consistent across views.
	breakers map[Head]*breaker

	// maxSamples is Config.MaxQuerySamples, threaded into every cursor
	// QueryCursor opens (and therefore into Query, which drains a
	// cursor). 0 = unlimited.
	maxSamples int64
	// maxMemory is Config.MaxQueryMemoryBytes — the per-query
	// `max_memory_usage` ClickHouse setting applied to every data-plane
	// query via queryContext. 0 = setting not sent.
	maxMemory int64
	// dataShardCount is Config.DataShardCount, verbatim (0 for a bare
	// Config, matching every construction path including the test-only
	// newWithConn seam). ApportionMemoryBytes floors it to 1 at the one
	// place it is consumed (querySettings), so no path here needs its own
	// floor. Used ONLY to apportion maxMemory (cerberus issue #3122) —
	// every other DataShardCount-gated behavior in this package (the
	// distributed-query pins in distributed_query_settings.go) is
	// unconditional and does not need the integer value itself.
	dataShardCount int64
	// dataShardFanoutGate / dataShardFanoutCap are the data-shard fan-out
	// admission gate (cerberus issues #3081, #3128, epic #3074) and its
	// resolved size — see fanout_gate.go's own package doc for the full
	// history and rationale. dataShardFanoutGate is nil (structurally
	// inert) whenever Config.DataShardCount <= 1, matching every
	// deployment that predates this mechanism. Shared, by pointer, across
	// every ForHead view of this Client (the shallow copy in ForHead
	// copies the pointer, not the semaphore), so the SAME budget bounds
	// every head's dispatches together — the resource it bounds
	// (ClickHouse's own per-shard statement count) is cluster-wide, not
	// per-head.
	dataShardFanoutGate *semaphore.Weighted
	dataShardFanoutCap  int64
	// queryTimeout is Config.QueryTimeout as a time.Duration —
	// the per-query `max_execution_time` ClickHouse setting applied to
	// every data-plane query via queryContext (overridable per-request,
	// min'd, via WithQueryTimeout). 0 = setting not sent.
	queryTimeout time.Duration

	// serverTZ is the ClickHouse server's time zone, which a quota
	// refusal's interval end is printed in (wrapQuota). Resolved on first
	// need and shared by pointer across every ForHead view.
	serverTZ *serverTimezone

	// cursorDecoder is the cursor-decode strategy resolved ONCE at boot and
	// ALWAYS non-nil — QueryCursor dispatches to it with no branch. The default
	// is the concrete rowDecoder (the clickhouse-go/v2 row path). When the
	// columnar matrix decode is enabled the Client swaps in a columnarDecoder
	// that owns a SECOND ch-go dial (lazily established on first use) for the
	// `query_range` matrix shape and embeds the rowDecoder as its fallback for
	// every other shape. The decision lands either at construction
	// (Config.ColumnarMatrixDecode set — the parity-test path) or via
	// UseColumnarMatrixDecode at boot (the production path, after the chopt
	// resolve); the dispatch site never sees it. Shared across ForHead views
	// (the columnar strategy's lazily-dialled pool is guarded by its own mutex
	// so the views share one ch-go connection).
	cursorDecoder cursorDecoder

	// unregisterPoolGauges tears down this Client's pool-census callback. The
	// gauges are process-wide but a pool is not, so the callback must die with
	// the conn it reads — otherwise a closed bootstrap client keeps reporting a
	// dead pool under the same attribute set as the serving one. Idempotent and
	// shared by ForHead views (it is a sync.OnceFunc, copied by pointer).
	unregisterPoolGauges func()

	// recovery owns the background breaker-recovery goroutine (see
	// recoveryLoop). It is non-nil ONLY on the root Client that New created
	// and started the loop on; the lightweight ForHead views are shallow
	// copies that SHARE this pointer but never start a second loop — the one
	// loop already drives every per-head breaker in the shared registry. A
	// nil pointer (the test-only newWithConn seam, or a bare struct literal)
	// means "no background recovery" and Close skips the join. Sharing the
	// pointer also makes Close idempotent + view-safe: whichever Client calls
	// Close first stops the single loop exactly once via recovery.stop.
	recovery *recoveryLoop

	// conditionCacheDisabled forces use_query_condition_cache=0 onto every
	// data-plane query; see SetQueryConditionCacheDisabled. A pointer so every
	// ForHead view shares the one switch the capability re-probe flips.
	conditionCacheDisabled *atomic.Bool

	// rejections reports every query a node rejects for an unknown setting
	// or function (see SetUnknownNameHook). A pointer so every ForHead view
	// shares the one hook cmd/cerberus installs.
	rejections *rejectionReporter
}

// buildBreakers constructs the per-head breaker registry shared by all of a
// Client's ForHead views, plus the unscoped default breaker the bare Client
// gates on. Both New and the test-only newWithConn route through here so
// neither can ship a Client with a nil breaker (a nil br nil-derefs on the
// first allow()). The telemetry set is built once and SHARED across every
// breaker — one instrument pair, N head-labelled streams — so the zero-init
// pass in newBreakerMetrics seeds all four heads from a single construction.
//
// Every head breaker inherits the same #95 tuning + disable config: per-head
// disable / per-head thresholds are a future map-population detail, not a
// structural change. metrics may be nil (the no-telemetry path) — the default
// breaker and each head breaker then record nothing.
func buildBreakers(
	disabled bool,
	threshold int,
	window, openInterval time.Duration,
	metrics *breakerMetrics,
) (def *breaker, registry map[Head]*breaker) {
	mk := func(h Head) *breaker {
		th := threshold
		// The readiness probe breaker trips on a tighter default budget so a
		// total-CH outage flips /readyz red inside the k8s readinessProbe
		// eviction window — the probe ping stream is low-rate (TTL-coalesced),
		// so the looser data-head budget would trip too slowly. An explicit
		// operator override (threshold != 0) wins for every head, including
		// probe; this only fills the zero-value default.
		if h == HeadProbe && th == 0 {
			th = probeBreakerThreshold
		}
		return &breaker{
			disabled:     disabled,
			threshold:    th,
			window:       window,
			openInterval: openInterval,
			head:         h,
			metrics:      metrics,
		}
	}
	registry = make(map[Head]*breaker, len(allHeads))
	observed := make([]*breaker, 0, len(allHeads))
	for _, h := range allHeads {
		br := mk(h)
		registry[h] = br
		observed = append(observed, br)
	}
	// The default (unscoped) breaker fronts a bare *Client used without
	// ForHead — schema preflight, tests, the startup ping. It carries no
	// head label so it never pollutes a per-head series; direct callers see
	// a single unscoped breaker. It is deliberately left
	// OUT of the observed set so the state gauge emits exactly one series per
	// real head (no head="" sample).
	def = mk("")
	// Register the observable-gauge callback now that the live per-head
	// breakers exist (they post-date newBreakerMetrics). The callback reads
	// each breaker's CURRENT state every collection interval, so the gauge
	// always reflects reality and can never report a stale half-open after a
	// breaker has closed. A nil metrics set (the no-telemetry path) makes this
	// a no-op.
	metrics.registerStateCallback(observed...)
	return def, registry
}

// ForHead returns a lightweight Client VIEW that gates its CH-touching
// methods on the breaker for head h while sharing this Client's ONE
// connection pool (and the rest of its config). It is the seam that isolates
// a head's fast-fail blast radius (#94): cmd/cerberus hands each API head its
// own ForHead view, so prom.New(client.ForHead(HeadProm)), loki.New(...
// HeadLoki ...), tempo.New(... HeadTempo ...), and health.New(Pinger:
// client.ForHead(HeadProbe)) each get a DISTINCT breaker over the SAME pool.
//
// The returned *Client satisfies every head's narrow Querier interface
// unchanged (same method set as the parent) — no interface churn. An unknown
// head is a wiring bug: ForHead panics rather than minting a garbage-keyed
// breaker, so a typo can never silently route a head to a nil / shared
// breaker at request time.
func (c *Client) ForHead(h Head) *Client {
	br, ok := c.breakers[h]
	if !ok {
		panic("chclient: ForHead: unknown head " + string(h))
	}
	view := *c // shallow copy: shares conn + breakers registry + config
	view.br = br
	return &view
}

// dialContext builds the clickhouse.Options.DialContext function: a
// net.Dialer that applies the dial timeout plus the per-Config TCP
// keepalive policy. When cfg.KeepAliveEnabled is false the dialer still
// dials (KeepAliveConfig.Enable:false) so DialContext behaviour is
// uniform — keepalive is simply not armed. The network is forced to
// "tcp" because the CH native protocol is always TCP; the driver passes
// the configured host:port as addr.
// A successful dial is also the one observable moment of connection churn:
// the pool mints a connection only when it has none warm to hand back, so
// counting dials here (m.recordDial) measures the cost of every connection
// destroyer at once — cancelled queries, abandoned cursor teardowns, and the
// driver's own age eviction — none of which cerberus can observe directly.
func dialContext(dial time.Duration, cfg Config, m *connMetrics) func(context.Context, string) (net.Conn, error) {
	d := &net.Dialer{
		Timeout: dial,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   cfg.KeepAliveEnabled,
			Idle:     cfg.KeepAliveIdle,
			Interval: cfg.KeepAliveInterval,
			Count:    cfg.KeepAliveProbes,
		},
	}
	// clickhouse-go skips its TLS dial when a custom native dialer is set.
	// net/http performs its own handshake after DialContext returns.
	connect := d.DialContext
	if cfg.Protocol == clickhouse.Native && cfg.TLS != nil {
		connect = (&tls.Dialer{NetDialer: d, Config: cfg.TLS}).DialContext
	}
	return func(ctx context.Context, addr string) (net.Conn, error) {
		conn, err := connect(ctx, "tcp", addr)
		if err != nil {
			// A failed dial mints no connection, so it is not churn — it is a
			// connectivity failure the breaker already owns.
			return nil, err
		}
		m.recordDial()
		return conn, nil
	}
}

// New opens a connection pool to ClickHouse. Construction is lazy:
// clickhouse.Open only validates options and never dials, so New
// succeeds even when ClickHouse is unreachable — the first Ping/Query
// performs the actual dial. That is deliberate: a cerberus replica that
// boots while ClickHouse is saturated or still starting (e.g. an HPA
// scale-up during a load burst — CI run 27272406583) must come up
// "started but unready" and let /readyz gate traffic, not exit(1) and
// crash-loop on `dial tcp …:9000: connect: connection refused`.
//
// Fail-fast is preserved for misconfiguration that can never succeed:
// clickhouse.Open's option validation errors are returned as-is.
// Connectivity validation belongs to the caller (cmd/cerberus does a
// best-effort startup Ping demoted to a WARN log) and to the readiness
// probe (internal/api/health pings via this Client).
//
// The returned Client is safe for concurrent use.
func New(cfg Config) (*Client, error) {
	conn, err := clickhouse.Open(buildOptions(cfg))
	if err != nil {
		return nil, fmt.Errorf("chclient: open: %w", err)
	}
	return assembleClientFromConn(cfg, conn, connTelemetry()), nil
}

// buildOptions translates a Config into the clickhouse.Options that New
// passes to clickhouse.Open. It is factored out of New so the option
// mapping — pool sizing, the keepalive dialer, and the ReadTimeout ceiling —
// is unit-testable without a live ClickHouse (clickhouse.Open is lazy and
// never dials, but it also doesn't expose the resolved Options back to us).
func buildOptions(cfg Config) *clickhouse.Options {
	dial := resolveDialTimeout(cfg)
	// Addrs (multi-host) is authoritative when present; otherwise dial the
	// single scalar Addr — byte-unchanged from before the multi-host knob.
	addrs := cfg.Addrs
	if len(addrs) == 0 {
		addrs = []string{cfg.Addr}
	}
	opts := &clickhouse.Options{
		Addr: addrs,
		Auth: clickhouse.Auth{
			Database: cfg.Database,
			Username: cfg.Username,
			Password: cfg.Password,
		},
		Protocol:         cfg.Protocol,
		ConnOpenStrategy: cfg.ConnOpenStrategy,
		DialTimeout:      dial,
		// DialContext routes every CH connection through a net.Dialer so we
		// can put TCP keepalive on the socket — the root-cause fix for slow
		// breaker recovery after a CH restart (see Config.KeepAliveEnabled).
		// Keepalive probes fire ONLY on idle sockets, so a long streaming
		// query is never interrupted. When keepalive is disabled we still
		// dial through the same net.Dialer (Enable:false) so DialContext
		// behaviour is uniform — only the keepalive policy changes.
		DialContext: dialContext(dial, cfg, connTelemetry()),
	}
	// TLS / compression / buffer / HTTP knobs are left at the driver's
	// zero-value default unless an operator set them — every unset knob keeps
	// cerberus byte-identical to its pre-knob behaviour. internal/config does
	// the cross-setting validation (TLS-enabled iff sub-knobs set, HTTP knobs
	// require Protocol=HTTP, etc.) so by the time a Config reaches buildOptions
	// the fields are already coherent.
	if cfg.TLS != nil {
		opts.TLS = cfg.TLS
	}
	if cfg.Compression != nil {
		opts.Compression = cfg.Compression
	}
	if cfg.BlockBufferSize > 0 {
		opts.BlockBufferSize = cfg.BlockBufferSize
	}
	if cfg.MaxCompressionBuffer > 0 {
		opts.MaxCompressionBuffer = cfg.MaxCompressionBuffer
	}
	if cfg.FreeBufOnConnRelease {
		opts.FreeBufOnConnRelease = true
	}
	if cfg.Debug {
		// opts.Debug is the documented CERBERUS_CH_DEBUG surface — the legacy
		// stdout debug toggle is the only zero-dep knob clickhouse-go exposes
		// without wiring a custom slog.Logger, which cerberus deliberately does
		// not (Logger is on the non-exposable list).
		opts.Debug = true //nolint:staticcheck // SA1019: legacy Debug is the exposed CERBERUS_CH_DEBUG knob
	}
	if len(cfg.HTTPHeaders) > 0 {
		opts.HttpHeaders = cfg.HTTPHeaders
	}
	if cfg.HTTPURLPath != "" {
		opts.HttpUrlPath = cfg.HTTPURLPath
	}
	if cfg.HTTPMaxConnsPerHost > 0 {
		opts.HttpMaxConnsPerHost = cfg.HTTPMaxConnsPerHost
	}
	if cfg.HTTPProxyURL != nil {
		opts.HTTPProxyURL = cfg.HTTPProxyURL
	}
	// Pool sizing is explicit and configurable (#81). A zero field is
	// left unset so clickhouse-go's own default applies — that keeps the
	// non-sharded path behaviour-compatible for callers (notably tests)
	// that build a bare Config. cmd/cerberus always supplies positive
	// values derived once in internal/config, so the production pool is
	// never implicit.
	if cfg.MaxOpenConns > 0 {
		opts.MaxOpenConns = cfg.MaxOpenConns
	}
	if cfg.MaxIdleConns > 0 {
		opts.MaxIdleConns = cfg.MaxIdleConns
	}
	if cfg.ConnMaxLifetime > 0 {
		opts.ConnMaxLifetime = cfg.ConnMaxLifetime
	}
	// ReadTimeout caps how long a single socket read may block waiting for
	// data from ClickHouse. clickhouse-go's native read does NOT reliably
	// honour the request ctx deadline at the socket layer; when unset the
	// driver falls back to its own 300s default (clickhouse_options.go).
	// We tie ReadTimeout to the per-query wall-clock budget (QueryTimeout =
	// CERBERUS_QUERY_TIMEOUT, stamped as max_execution_time): the longest
	// legitimate single read is the wait for a query's first block, which
	// max_execution_time already bounds, so the query budget's context
	// backstop (BackstopTimeout(QueryTimeout), a grace past the cap) is the
	// tight upper bound — never shorter than any healthy read, and never
	// earlier than the backstop that reports a stalled call as a timeout.
	//
	// It ALSO bounds the failure mode that made breaker recovery flaky after
	// a CH restart: a force-killed pod leaves a half-open socket (ESTABLISHED,
	// no FIN/RST). A pooled conn handed to a recovery query blocks on a READ
	// that, without ReadTimeout, hangs for the driver's full 300s — so the
	// breaker only re-closes ~300s after the kill (CI chaos run 27513891381:
	// kill→CLOSED took 339s). With ReadTimeout derived from QueryTimeout the
	// stale read fails in ~QueryTimeout regardless of whether TCP keepalive fired,
	// making recovery deterministic. The keepalive dialer is complementary —
	// it detects the dead peer faster when the kernel probes fire; ReadTimeout
	// is the hard ceiling when they don't.
	//
	// Zero is left unset (driver default applies) so a bare Config — notably
	// the ones tests build — keeps the driver's out-of-the-box behaviour.
	//
	// An explicit Config.ReadTimeout (CERBERUS_CH_READ_TIMEOUT) is first-class
	// and OVERRIDES the QueryTimeout derivation: an operator who wants a
	// socket-read ceiling decoupled from the query budget sets it directly.
	// It is raised to the backstop when set below it (socketReadTimeout).
	if rt := socketReadTimeout(cfg); rt > 0 {
		opts.ReadTimeout = rt
	}
	return opts
}

// assembleClientFromConn wires the per-head breaker registry around an
// already-opened driver conn and returns the production *Client. It is the
// shared tail of New, factored out so option-building (buildOptions) and
// breaker/Client assembly read as two distinct concerns.
//
// m is the connection-lifecycle instrument set the assembled Client reports
// its pool census through — connTelemetry() in production, a reader-backed set
// in the test that asserts the census is actually wired to a real Client and
// actually dropped on Close.
func assembleClientFromConn(cfg Config, conn driver.Conn, m *connMetrics) *Client {
	// Per-head breaker registry sharing one telemetry set (tuning +
	// disable config flows to every head). Zero tuning fields resolve to
	// the GA defaults inside each breaker (resolveThreshold / resolveWindow /
	// resolveOpenInterval), so a bare Config — notably the ones tests build —
	// gets the production-safe defaults. The telemetry set
	// is wired off the global MeterProvider and zero-initialised at
	// construction for all four heads so a healthy replica exports a flat
	// closed/0 series per head instead of "No data" — see breaker_metrics.go.
	def, registry := buildBreakers(
		cfg.BreakerDisabled,
		cfg.BreakerThreshold,
		cfg.BreakerWindow,
		cfg.BreakerOpenInterval,
		newGlobalBreakerMetrics(),
	)
	dataShardFanoutGate, dataShardFanoutCap := NewDataShardFanoutGate(cfg)
	c := &Client{
		conn:                conn,
		addr:                cfg.Addr,
		protocol:            cfg.Protocol,
		br:                  def,
		breakers:            registry,
		maxSamples:          cfg.MaxQuerySamples,
		maxMemory:           cfg.MaxQueryMemoryBytes,
		dataShardCount:      int64(cfg.DataShardCount),
		dataShardFanoutGate: dataShardFanoutGate,
		dataShardFanoutCap:  dataShardFanoutCap,
		queryTimeout:        cfg.QueryTimeout,
		serverTZ:            &serverTimezone{},

		conditionCacheDisabled: new(atomic.Bool),
		rejections:             newGlobalRejectionReporter(),
	}
	// Resolve the cursor-decode strategy ONCE, here at construction. The
	// default is the concrete row path; when Config.ColumnarMatrixDecode is set
	// the columnar strategy wraps the row path as its fallback and owns a second
	// ch-go dial mapped 1:1 off the same Config (TLS / auth / addr / dial
	// timeout), established lazily on first matrix query so a flag-on replica
	// that never serves a matrix query opens no extra socket. QueryCursor then
	// dispatches to c.cursorDecoder with no branch.
	//
	// In production the source of this decision is the resolved chopt
	// EnabledSet, not a per-knob env var: cmd/cerberus passes
	// Config.ColumnarMatrixDecode=false here (the version probe the EnabledSet
	// resolves against needs this very client) and then calls
	// UseColumnarMatrixDecode at boot, after the resolve, before any handler
	// serves. The construction-time branch remains the path the parity test
	// exercises (it builds a Client with the field set directly).
	c.cursorDecoder = newCursorDecoder(cfg)
	// Pool census. The driver keeps the authoritative open/idle counts and
	// exposes them via Stats(); the callback reads them live on every
	// collection interval so the exported level tracks the real pool rather
	// than a snapshot taken at construction.
	c.unregisterPoolGauges = m.registerPoolGauges(resolvePoolName(cfg), conn.Stats)
	// Start the active background breaker-recovery loop on the ROOT Client
	// (ForHead views are shallow copies that share — never restart — it).
	// The tick cadence is the breaker's own resolved OPEN-state backoff, so
	// the loop probes at exactly the rhythm the breaker would admit a probe
	// on; the per-probe budget is recoveryPingTimeout (≥ the dial timeout) so
	// a synthetic ping can complete a fresh dial or evict a stale conn
	// instead of deadline-exceeding under a too-short caller ctx. See
	// breaker_recovery.go for the full rationale (traffic-starved replica
	// stuck OPEN ~5min in the ch-pod-kill chaos scenario).
	c.recovery = startRecoveryLoop(
		conn,
		breakerList(def, registry),
		def.resolveOpenInterval(),
		recoveryPingTimeout(cfg),
	)
	return c
}

// querySettings returns the per-query ClickHouse settings map applied
// to every data-plane query. It always carries at least the six
// distributed-query pins below (cerberus issues #3078, #3086, #3118,
// #3148), so it is never nil. It carries:
//
//   - `skip_unavailable_shards=0` +
//     `fallback_to_stale_replicas_for_distributed_queries=0` —
//     UNCONDITIONAL, version-safe, fail-loud pins for Distributed-engine
//     queries (see distributed_query_settings.go for the full citation);
//     harmless no-ops against a single-shard/non-Distributed deployment.
//   - `load_balancing=first_or_random` + `load_balancing_first_offset=0` —
//     UNCONDITIONAL, version-safe pins that make ClickHouse's own
//     remote-shard replica selection deterministic (cerberus issue #3086 —
//     see distributed_query_settings.go for the full citation and its
//     documented read-concentration trade-off); likewise a no-op against a
//     single-shard/non-Distributed deployment.
//   - `use_hedged_requests=0` — UNCONDITIONAL pin that keeps a merely SLOW
//     offset-0 replica from being raced and replaced mid-request by
//     ClickHouse's hedged-request path, which would otherwise move the
//     load_balancing pin above without recording a single connection error
//     (cerberus issue #3148 — see distributed_query_settings.go); likewise
//     a no-op against a single-shard/non-Distributed deployment.
//   - `distributed_product_mode=global` — UNCONDITIONAL, version-safe pin
//     that rewrites any self-referencing JOIN/IN subquery against the SAME
//     Distributed table (TraceQL's structural-child/sibling/descendant
//     operators, `select(nestedSet*)`, `| compare(...)`) into a GLOBAL
//     JOIN/IN instead of erroring with CH code 288 ("Double-distributed
//     IN/JOIN subqueries is denied") — cerberus issue #3118. See
//     distributed_query_settings.go for the full citation and why `global`,
//     not `local` or `allow`, is the only remedy that stays correct under
//     cerberus's default (`rand()`) data-shard sharding key; likewise a
//     no-op against a single-shard/non-Distributed deployment.
//   - `max_memory_usage` — ClickHouse's per-query memory cap, from
//     Config.MaxQueryMemoryBytes (when > 0), apportioned by
//     Config.DataShardCount (cerberus issue #3122 — a no-op divide-by-1
//     whenever DataShardCount is 0 or 1). A `Distributed`-engine read fans
//     this SAME statement out across every data shard, each enforcing the
//     stamped cap against its own local working set, so leaving it
//     unapportioned here would let cluster-wide exposure scale with
//     DataShardCount for every query this Client dispatches that the
//     solver never split (internal/solver/executor.go's "route A") —
//     exactly the amplification the solver's OWN kEff x DataShardCount
//     apportionment closes for a K-shard fan-out. See
//     chclient.ApportionMemoryBytes, the helper both call sites share.
//   - `max_execution_time` + `timeout_overflow_mode=throw` — the
//     per-query wall-clock cap from Config.QueryTimeout (when the
//     effective timeout, after any per-request WithQueryTimeout override,
//     is > 0). `throw` aborts an over-long query with TIMEOUT_EXCEEDED
//     (code 159) rather than returning partial results.
//   - the per-request settings map attached by WithQuerySetting — every
//     plan-shape-gated setting the engine stamps for THIS query
//     (SettingExperimentalTSGridAggregate=1 when the plan has a
//     chplan.RangeWindowGridNative node; optimize_aggregation_in_order=1 when
//     the GROUP BY is a sorting-key prefix; ...). Merged into the SAME map
//     as max_memory_usage, never via a second independent
//     clickhouse.WithSettings wrap — a second wrap REPLACES rather than
//     unions the settings map (clickhouse-go context.go:
//     `c.settings = maps.Clone(q.settings)`), which would silently drop
//     the memory cap. Merging here keeps every knob on the one map. The
//     distributed-read pins above are copied over it last, so a per-request
//     setting of the same name never changes one.
//
// Kept as its own method (rather than inlined into queryContext) so
// tests can assert the settings content directly — the driver stores
// QueryOptions under an unexported context key with no public getter.
func (c *Client) querySettings(ctx context.Context) clickhouse.Settings {
	perQuery := querySettingsFromContext(ctx)
	timeout := c.effectiveQueryTimeout(ctx)
	blockSize := maxBlockSizeFromContext(ctx)
	// skip_unavailable_shards=0, fallback_to_stale_replicas_for_distributed_queries=0,
	// load_balancing=first_or_random, load_balancing_first_offset=0,
	// use_hedged_requests=0 and distributed_product_mode=global are all
	// pinned UNCONDITIONALLY (cerberus issues #3078, #3086, #3148 and
	// #3118 — see
	// distributed_query_settings.go for the full citation of each
	// setting's documented behavior and why its stamped value is correct
	// for a correctness-focused gateway), so the returned map is never
	// empty.
	pins := clickhouse.Settings{
		settingSkipUnavailableShards:                        0,
		settingFallbackToStaleReplicasForDistributedQueries: 0,
		settingLoadBalancing:                                loadBalancingFirstOrRandom,
		settingLoadBalancingFirstOffset:                     0,
		settingUseHedgedRequests:                            0,
		settingDistributedProductMode:                       distributedProductModeGlobal,
	}
	s := clickhouse.Settings{}
	if c.maxMemory > 0 {
		s["max_memory_usage"] = ApportionMemoryBytes(c.maxMemory, c.dataShardCount)
	}
	if timeout > 0 {
		// ClickHouse's max_execution_time is a Float64 in seconds; send
		// the effective timeout as seconds so a sub-second ?timeout=
		// override (or a non-integer config) is honoured exactly rather
		// than truncated to whole seconds.
		s[settingMaxExecutionTime] = timeout.Seconds()
		s[settingTimeoutOverflowMode] = timeoutOverflowModeThrow
	}
	// Plan-shape-gated per-request settings ride on top of the client-wide
	// caps. They are merged last so a future shape-gated override of a cap
	// is intentional and visible here, not accidental.
	maps.Copy(s, perQuery)
	if c.QueryConditionCacheDisabled() {
		// Applied after the per-query settings: the override exists because
		// the server build is known to return wrong results through the
		// cache, so nothing may re-enable it for a single query.
		s[SettingUseQueryConditionCache] = 0
	}
	if blockSize > 0 {
		// Per-request override (WithMaxBlockSize) — only ever set by the
		// chaos_sleep build so its injected sleepEachRow source is read as
		// small blocks and max_execution_time can abort it mid-scan. Applied
		// AFTER perQuery so it would win a same-key collision, but in
		// practice nothing else stamps this same "max_block_size" key
		// through the generic perQuery map — the sorted-slab memory bound
		// (internal/engine.applySortedSlabOverTimeMemoryBound) stamps it
		// through its OWN local const (see settingMaxBlockSize's own doc),
		// which is the identical string but a different Go declaration.
		s[settingMaxBlockSize] = blockSize
	}
	// The distributed-read pins are applied last: they are fixed, so no
	// per-request setting of the same name may change them.
	maps.Copy(s, pins)
	return s
}

// queryIDKeyType keys the per-dispatch ClickHouse query_id on a context, so
// the unique id is computed ONCE per dispatch (in queryContext) and the SAME
// value is read by everything that needs it (the CH WithQueryID stamp here,
// and any out-of-band reader that later joins system.query_log back to the
// dispatch). A counter-derived id is non-deterministic, so it MUST be cached
// rather than recomputed — see queryIDFromContext.
type queryIDKeyType struct{}

var queryIDKey = queryIDKeyType{}

// queryIDCounter is a process-global monotonic sequence mixed into every
// per-dispatch query_id. It guarantees two concurrent CH queries issued under
// the SAME trace (a Grafana dashboard fanning out one trace across many
// panels, a vector-join / fan-out PromQL dispatching several CH queries) never
// collide on the same query_id — which ClickHouse rejects with code 216
// ("Query with id = X is already running").
var queryIDCounter atomic.Uint64

// queryContext derives the context every data-plane query runs under:
// the caller's ctx plus the per-query ClickHouse settings from
// querySettings and a per-dispatch ClickHouse query_id derived from the
// active trace. clickhouse.Context merges per-option with any QueryOptions
// already on ctx (e.g. the progress callback installed by
// WithProgressFor), so stacking is safe and the existing options are
// preserved.
//
// The returned context also hides its own Deadline() from anything reading
// it downstream — see hiddenDeadlineContext for why: clickhouse-go/v2
// otherwise derives its OWN `max_execution_time` from ctx's Deadline() and
// silently overwrites whatever this method just computed, which structurally
// prevents ClickHouse's clean server-side timeout abort from ever winning
// the race against the caller's own ctx cancellation.
//
// The query_id is computed ONCE here, stored on the returned context, and
// reused by queryIDFromContext, so the value stamped via WithQueryID is the
// exact same value any later reader observes — a non-deterministic
// counter-derived id MUST be cached, never recomputed.
//
// Exec (DDL / DML) deliberately does NOT go through this — see
// Config.MaxQueryMemoryBytes.
func (c *Client) queryContext(ctx context.Context) context.Context {
	// querySettings always returns a non-nil, non-empty map (cerberus issues
	// #3078 and #3086's unconditional distributed-query pins ride on EVERY
	// data-plane query — see its own doc), so unlike queryID below there is
	// no "nothing to apply" case left to short-circuit here.
	s := c.querySettings(ctx)
	queryID, ctx := ensureQueryID(ctx)
	// Claim this dispatch's query_id for the progress-packet path, so the
	// system.query_log poller takes a set difference against it instead of
	// recording the SAME physical query a second time (cerberus issue #3184,
	// actuals.Tracker.MarkPacketObserved). This is the one seam that sees both
	// the minted id and the capture intent, and every data-plane dispatch
	// passes through it — route A's single statement and each of route B's K
	// shard statements alike. Inert unless actuals capture is armed on ctx.
	//
	// A transport that streams no progress packets gives the packet path
	// nothing to observe: it would record zero rows and zero bytes on the
	// read histograms and an actuals observation of zero rows and zero memory,
	// and its claim would make the poller refuse the query-log row that
	// carries the real totals. There the recorder stands down for this
	// dispatch — no claim, no histogram sample, no observation — and the query
	// log is the actuals source.
	if !c.deliversProgressPackets() {
		standDownProgressRecorder(ctx)
	} else if intent, ok := actualsIntentFromContext(ctx); ok {
		intent.tracker.MarkPacketObserved(queryID)
	}
	ctx = hiddenDeadlineContext(ctx)
	opts := make([]clickhouse.QueryOption, 0, 2)
	if resultCacheStamped(s) {
		// This dispatch is one the engine's result-cache rule marked
		// eligible (SettingUseQueryCache=1 on the settings map just
		// wrapped above): wire the ProfileEvents observer so the real
		// server-reported QueryCacheHits/QueryCacheMisses counters (not
		// merely cerberus's own eligibility count) feed ResultCacheStats,
		// the /info hit-rate signal (issue #2781). Scoped to exactly the
		// queries that carry the setting, mirroring how WithTSGridSetting
		// rides only the queries that need it.
		opts = append(opts, clickhouse.WithProfileEvents(observeResultCacheProfileEvents))
	}
	if queryID != "" {
		opts = append(opts, clickhouse.WithQueryID(queryID))
	}
	return withDriverSettings(ctx, s, opts...)
}

// driverSettingsKeyType keys, on a context, the settings withDriverSettings
// handed clickhouse-go.
type driverSettingsKeyType struct{}

// withDriverSettings hands s to clickhouse-go as the statement's settings,
// together with opts, and records s on the context too: clickhouse-go keeps
// its options under an unexported key with no getter, so
// driverSettingsFromContext is the only way to read back what a statement
// opened under ctx sends. Every settings map cerberus gives the row path goes
// through here.
func withDriverSettings(ctx context.Context, s clickhouse.Settings, opts ...clickhouse.QueryOption) context.Context {
	ctx = clickhouse.Context(ctx, append([]clickhouse.QueryOption{clickhouse.WithSettings(s)}, opts...)...)
	return context.WithValue(ctx, driverSettingsKeyType{}, s)
}

// driverSettingsFromContext returns the settings a statement opened under ctx
// sends, as withDriverSettings handed them to clickhouse-go, or nil.
func driverSettingsFromContext(ctx context.Context) clickhouse.Settings {
	s, _ := ctx.Value(driverSettingsKeyType{}).(clickhouse.Settings)
	return s
}

// deliversProgressPackets reports whether c's transport streams the Progress
// and ProfileEvents packets the actuals packet path observes a dispatch
// through (progress.go). The native protocol does; over HTTP clickhouse-go
// delivers neither, so a dispatch's progress callback never fires and its
// ProfileEvents callback never sees a peak — test/querylog measures both
// against a real server.
func (c *Client) deliversProgressPackets() bool {
	return c.protocol == clickhouse.Native
}

// ensureQueryID returns the per-dispatch ClickHouse query_id for ctx,
// generating and caching it on the context if absent. It is the single
// generation seam: queryContext calls it once per dispatch so the stamped id
// and any later reader (queryIDFromContext) agree on one value.
//
// The id has the form "<traceID>-<spanID>-<counter>" so the trace id stays a
// greppable PREFIX in query_log.query_id (operators can still
// `WHERE query_id LIKE '<traceID>%'` or split on '-' to recover the trace),
// while the span id + process-global counter make it UNIQUE per dispatch:
//   - the counter disambiguates concurrent dispatches within one process, so
//     a single trace fanning out many CH queries never collides (no code 216);
//   - the span id disambiguates two cerberus replicas that share a trace and
//     could otherwise pick the same counter value.
//
// With no valid trace on ctx (the default CERBERUS_OTLP_ENDPOINT="" boots
// the no-op tracer; tests and non-instrumented callers too) mintQueryID
// substitutes random trace/span components, so an id is ALWAYS minted and
// cached — never left for the driver to self-generate. acquireDataShardFanout's
// cancellation path targets `KILL QUERY WHERE query_id = ?` at this id
// (fanout_gate.go), and it must exist in every deployment, not only a
// traced one.
func ensureQueryID(ctx context.Context) (string, context.Context) {
	if id, ok := ctx.Value(queryIDKey).(string); ok {
		return id, ctx
	}
	id := mintQueryID(ctx)
	return id, withQueryID(ctx, id)
}

// mintQueryID derives a NEW per-dispatch query_id from ctx's trace WITHOUT
// reading or writing the ctx cache. It is the single place the id's shape is
// built, shared by every seam that needs one (ensureQueryID, freshQueryID, and
// the exported MintQueryID the routed fan-out pre-mints its per-shard ids
// with), so the "<traceID>-<spanID>-<counter>" form cannot drift between
// them. Without a valid trace on ctx the trace and span components are
// random (the same widths, so query_log consumers that group by the 32-hex
// prefix keep working; two untraced dispatches never share a prefix): an id
// is minted unconditionally because the cancellation KILL QUERY needs one to
// target and the process-wide counter alone would not be unique across
// cerberus replicas.
func mintQueryID(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	var traceID, spanID string
	if sc.HasTraceID() {
		traceID, spanID = sc.TraceID().String(), sc.SpanID().String()
	} else {
		traceID, spanID = randomHex(untracedTraceIDBytes), randomHex(untracedSpanIDBytes)
	}
	return traceID + "-" + spanID + "-" + strconv.FormatUint(queryIDCounter.Add(1), 10)
}

// untracedTraceIDBytes / untracedSpanIDBytes are the W3C trace-context
// widths (16- and 8-byte ids) mintQueryID substitutes random bytes for when
// ctx carries no trace, so an untraced query_id has exactly the shape a
// traced one has.
const (
	untracedTraceIDBytes = 16
	untracedSpanIDBytes  = 8
)

// randomHex returns n cryptographically random bytes as lowercase hex.
// crypto/rand.Read on a supported platform does not fail; a failure here
// would mean the process cannot mint unique ids at all, so it is surfaced
// as a panic rather than degraded into a colliding constant.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("chclient: crypto/rand unavailable for query_id: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// withQueryID caches id as ctx's per-dispatch query_id, so queryContext stamps
// exactly that value on the ClickHouse query and queryIDFromContext reads it
// back.
func withQueryID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, queryIDKey, id)
}

// queryIDFromContext returns the per-dispatch ClickHouse query_id stamped on
// ctx by queryContext, or "" when none was stamped (an un-instrumented
// dispatch, or a ctx that never flowed through queryContext). It is the read
// side of the cache: it returns the EXACT value that was stamped via
// WithQueryID, so a reader joining system.query_log by query_id observes the
// same id ClickHouse recorded.
func queryIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(queryIDKey).(string)
	return id
}

// freshQueryID mints a NEW per-dispatch query_id for ctx and re-stamps it onto
// the returned context, OVERWRITING any id ensureQueryID previously cached. It
// exists for the one case where a single logical query drives a SECOND physical
// ClickHouse execution under the same ctx: the columnar matrix decode's row-path
// fallback. The columnar attempt already dispatched the cached id to the server;
// reusing that same id for the fallback collides with the still-running columnar
// query on a slow backend and ClickHouse rejects the fallback with code 216
// (QUERY_WITH_SAME_ID_IS_ALREADY_RUNNING). A fresh counter value keeps the
// fallback's id unique while preserving the "<traceID>-<spanID>-<counter>" shape
// (the trace id stays a greppable prefix). When no valid trace is present the id
// is minted with random trace/span components (mintQueryID), matching
// ensureQueryID.
//
// A routed request's shard statement keeps its shard identity across the
// re-key (ShardQueryIDParts.redispatchID): the fallback is still that shard of
// that request, and a query-log reader folds the request's shard rows by that
// identity (shard_query_id.go).
func freshQueryID(ctx context.Context) (string, context.Context) {
	var id string
	if shard, ok := ParseShardQueryID(queryIDFromContext(ctx)); ok {
		id = shard.redispatchID()
	} else {
		id = mintQueryID(ctx)
	}
	return id, withQueryID(ctx, id)
}

// EnsureQueryID is the exported single-source-of-truth seam for the
// per-dispatch ClickHouse query_id. It returns the id for ctx (generating and
// caching it on the returned context if absent) so the engine can fix ONE id
// at the dispatch seam — BEFORE the corpus reconciler records it and BEFORE
// the chclient query path stamps it via WithQueryID — and have both observe
// the same value. The returned context MUST be the one threaded into the
// chclient dispatch (queryContext reads the cached id rather than minting a
// second one); the corpus reconciler then reads the identical id via
// QueryIDFromContext.
//
// The id has the form "<traceID>-<spanID>-<counter>": the trace id is a
// greppable prefix (operators join system.query_log on `LIKE '<traceID>-%'`)
// and the span id + process-global counter make it unique per CH dispatch, so
// the many concurrent queries a single trace fans out never collide on one
// query_id (which ClickHouse rejects with code 216). When no valid trace is
// present the id is minted with random trace/span components (mintQueryID).
func EnsureQueryID(ctx context.Context) (string, context.Context) {
	return ensureQueryID(ctx)
}

// QueryIDFromContext is the exported read side of the per-dispatch query_id:
// it returns the same ClickHouse query_id queryContext stamps onto a
// dispatched query, or "" when none has been fixed on ctx. The id is the
// per-dispatch "<traceID>-<spanID>-<counter>" minted by EnsureQueryID — read
// it ONLY on a ctx that has already flowed through EnsureQueryID (the engine
// dispatch seam), so the async query_log performance-corpus reconciler records
// the exact join key it later matches against system.query_log.query_id. It is
// observational and never an error path.
func QueryIDFromContext(ctx context.Context) string {
	return queryIDFromContext(ctx)
}

// MintQueryID returns a NEW per-dispatch ClickHouse query_id derived from ctx's
// trace, without caching it on ctx. It is the seam for a caller that must fix
// SEVERAL ids up front for several physical CH queries — the solver's routed
// fan-out, which pre-mints one id per shard before any shard context exists so
// the corpus can record the whole fan-out at the dispatch seam. EnsureQueryID
// cannot serve that case: it caches ONE id on the parent context, and every
// shard context descends from that parent, so all K shards would inherit the
// same query_id — which ClickHouse rejects with code 216.
//
// Pair it with WithQueryID on each per-shard context. When no valid trace is
// present the id is minted with random trace/span components, matching
// EnsureQueryID.
func MintQueryID(ctx context.Context) string {
	return mintQueryID(ctx)
}

// WithQueryID fixes id as ctx's per-dispatch ClickHouse query_id, so the query
// dispatched on the returned context is stamped with exactly that value and
// QueryIDFromContext reads it back. It is the stamping half of the MintQueryID
// seam (the routed fan-out mints K ids, then stamps one onto each shard's own
// context). An empty id returns ctx unchanged.
func WithQueryID(ctx context.Context, id string) context.Context {
	return withQueryID(ctx, id)
}

// Conn returns the underlying clickhouse-go/v2 driver connection. It is
// exposed so packages that need the raw driver — notably
// internal/schema/ddl, which calls driver.Conn.Exec on the upstream OTel
// exporter DDL templates — can share the same pool the API layer uses,
// instead of opening a second connection. Callers should treat the
// returned connection as read-only (do not close it; rely on Client.Close).
func (c *Client) Conn() driver.Conn {
	return c.conn
}

// newWithConn returns a *Client wrapping the supplied driver.Conn. It is
// a test-only seam used by the chaos / failure-mode tests in this package
// to drive the cursor / Exec / Query paths against a fault-injecting fake
// driver.Conn without standing up a real ClickHouse server.
//
// Production callers MUST use New, which goes through clickhouse.Open's
// option validation. This constructor bypasses it — it is unexported and
// intentionally narrow.
//
// It deliberately does NOT start the background breaker-recovery loop: the
// chaos / failure-mode tests drive recovery synchronously via an injected
// clock (newBreakerTestClient) plus real request traffic, and most of them
// never call Close — starting a goroutine here would leak it. The recovery
// loop itself is exercised by its own dedicated constructor
// (newRecoveryTestClient) whose tests always Close. c.recovery stays nil, so
// Close on a newWithConn Client is a plain conn.Close.
//
//nolint:revive // test-only seam; production code must use New.
func newWithConn(conn driver.Conn) *Client {
	// Route through buildBreakers so the test seam gets the SAME per-head
	// registry + a non-nil default breaker production New does — otherwise
	// br is nil and the first allow() nil-derefs in the chaos / integration
	// tests. nil metrics = the no-telemetry path (these tests assert breaker
	// state via currentState(), not via the metric label).
	def, registry := buildBreakers(false, 0, 0, 0, nil)
	c := &Client{
		conn: conn, br: def, breakers: registry,
		serverTZ:               &serverTimezone{},
		conditionCacheDisabled: new(atomic.Bool),
		rejections:             newRejectionReporter(nil),
	}
	// The cursor-decode strategy is ALWAYS non-nil — the row path is the
	// default, matching production New with the columnar flag off. QueryCursor
	// dispatches to it unconditionally, so the seam must wire it too.
	c.cursorDecoder = rowDecoder{}
	return c
}

// Close stops the background breaker-recovery goroutine (cancelling its ctx
// and then joining it, so the shutdown is both PROMPT and goleak-clean) and
// then releases all pooled connections. The two steps are ordered: the
// recovery loop pings through c.conn, so the conn must stay open until the
// loop has provably exited.
//
// "Prompt" is load-bearing. recovery.stop cancels the loop's root ctx BEFORE
// joining, and every synthetic recovery ping runs under a child of that ctx,
// so a shutdown that lands mid-probe aborts the in-flight ping instead of
// blocking the join for the remainder of recoveryPingTimeout (a full CH dial
// timeout). See breaker_recovery.go.
//
// It is idempotent and view-safe. c.recovery is non-nil only on the root
// Client New started the loop on; its stop() cancels an already-cancelled ctx
// and receives from an already-closed done channel, so a double Close — or a
// Close on a shared-pointer ForHead view — stops the single loop exactly once
// and joins without panicking. A nil c.recovery (the test-only newWithConn
// seam, or a bare struct literal) has no loop to stop.
func (c *Client) Close() error {
	if c.recovery != nil {
		c.recovery.stop()
	}
	// Tear down any decode-strategy-owned resources. The row strategy owns
	// none (no-op); the columnar strategy tears down its dedicated ch-go pool
	// if it was ever dialled. The strategy is always non-nil, so no branch —
	// and closing it twice, or from a ForHead view that shares the value, is a
	// no-op after the first (the pool's own mutex + nil-out guards it).
	c.cursorDecoder.close()
	// Drop the pool-census callback before the conn goes away. The gauges are
	// process-wide while the pool is not, so a callback that outlived its conn
	// would keep observing a dead pool under the same attribute set as the live
	// one. Nil on a bare struct literal (test seams) that never registered.
	if c.unregisterPoolGauges != nil {
		c.unregisterPoolGauges()
	}
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Ping verifies the underlying ClickHouse connection is reachable. It
// forwards to the clickhouse-go/v2 driver's Ping, which performs a
// lightweight round-trip on a pooled connection. The readiness probe
// (internal/api/health) uses it as the downstream-dependency check.
//
// Guarded by the circuit breaker: when the breaker is OPEN, Ping
// returns ErrCircuitOpen instantly without touching CH. That is the
// behavior /readyz depends on to report "red" within the cache TTL
// after the breaker trips — the ping IS the readiness probe, so a
// short-circuited ping is a short-circuited readiness check.
func (c *Client) Ping(ctx context.Context) error {
	if c.conn == nil {
		return fmt.Errorf("chclient: ping: nil connection")
	}
	if !c.br.allow() {
		return c.br.openErr("chclient: ping")
	}
	err := c.pingOpen(ctx)
	c.br.record(ctx, err)
	if err != nil {
		return fmt.Errorf("chclient: ping: %w", err)
	}
	return nil
}

// Sample is one row of metrics data returned by Query. It's the shape the
// /api/v1/query and /api/v1/query_range handlers expect — see api/prom.
//
// Sample is POSITIONAL: the scan binds the projection's columns by
// position, and each head's SQL is responsible for projecting them in the
// documented order. The Loki log-stream shape reuses the same positional
// scan with a different meaning for column 1 — [DecodeLogRows] decodes it
// into the named [LogRow] fields, and is the only place that mapping lives.
//
// Labels sharing contract: the cursor interns decoded label maps by
// canonical key, so every Sample belonging to the same series carries
// the SAME map instance — that is what keeps a multi-thousand-row
// matrix drain at one retained map per series instead of one per row.
// Consumers MUST treat Labels as read-only; copy before mutating
// (internal/api/format.WithMetricName / NormalizeLabelMap and the
// loki/tempo label pivots already allocate fresh output maps).
type Sample struct {
	// MetricName is the projection's first, String-typed column: the
	// metric name for a metric query. A log-stream projection binds its
	// log line here instead — see [LogRow].
	MetricName string
	Labels     map[string]string
	Timestamp  time.Time
	// Value is the projection's fourth, Float64 column: the metric value.
	// A log-stream projection has no numeric value, so it projects no
	// fourth column at all and the log-row scan binds no destination for
	// this field — it stays zero on that path, and [DecodeLogRows] has no
	// slot for it (issue #1430).
	Value float64
	// SeriesID is a stable, per-cursor identity for the interned Labels
	// map: every Sample whose Labels alias the same interned instance
	// carries the same SeriesID, assigned in first-seen order starting at
	// 1 (0 means "not interned" — the slice-backed test cursor and any
	// path that bypasses internLabels leave it zero). It lets consumers
	// memoise per-series work (the prom matrix/vector pivots normalise the
	// wire label set once per series instead of once per row) WITHOUT a
	// reflect-based map-pointer probe: the cursor already computes the
	// canonical key during interning, so handing back the dedup ordinal is
	// free. SeriesID is a SINGLE-cursor identity — two independent cursors
	// restart the numbering — so a consumer that merges rows from several
	// independent cursors into ONE memo could alias two distinct series that
	// share a per-cursor ordinal. The solver's composed shardCursor (route B)
	// is itself ONE cursor for this purpose: it re-stamps a consistent
	// cross-shard SeriesID as it concatenates the child streams, so a
	// consumer draining the composed cursor sees one coherent namespace.
	SeriesID uint32
	// Metadata carries per-row structured metadata for Loki log-stream
	// queries — the OTel-CH LogAttributes map surfaced as the third
	// element of Loki's `[ts, line, {metadata}]` value tuple. Structured
	// metadata is a log-stream concept: it is populated only on the
	// log-row layout that emits a trailing `Metadata` column, and stays
	// nil for every metric query and for the prom / tempo heads, whose
	// four-column projections leave the shared cursor's sample-shaped scan
	// path untouched.
	Metadata map[string]string
	// Histogram carries a decoded OTel exponential (native) histogram
	// value — the shape a histogram-VALUED PromQL result (`rate()`,
	// `increase()`, `sum()`, or a bare selector over a native histogram;
	// see issue #1926) must carry end to end instead of collapsing to
	// Value. Populated only when the projection emits the nine trailing
	// Histogram*Column columns chplan.HistogramProjection's emitter
	// produces (see [rowsCursor.Next]), which the bare-selector,
	// `sum()` and `rate()`/`increase()` lowerings all build. Value
	// stays bound
	// alongside it to a meaningless placeholder on a histogram row,
	// mirroring reference Prometheus's own `Sample{F: resultFloat, H:
	// resultHistogram}` contract (promql/functions.go's
	// extrapolatedRate: F is meaningless once H is set).
	Histogram *HistogramValue
}

// HistogramValue is a decoded OTel exponential (native) histogram
// sample: the (Scale, ZeroThreshold, ZeroCount, PositiveOffset,
// PositiveBucketCounts, NegativeOffset, NegativeBucketCounts) bucket
// structure plus the top-level Count/Sum fields, read off the nine
// Histogram*Column columns a chplan.HistogramProjection subquery
// publishes (see internal/chplan/histogram_projection.go). Mirrors the
// field set chplan.HistogramQuantileNative already consumes from the
// same physical schema columns, minus the quantile-only Phi.
type HistogramValue struct {
	// Count is the OTel exponential histogram's observation count. Not
	// necessarily equal to ZeroCount plus the sum of the bucket-count
	// arrays: OTLP persists it as an independent field rather than
	// deriving it, and so does cerberus's decode.
	//
	// Float64 rather than an integer because a histogram-VALUED result
	// is not always the stored histogram: `rate()` / `increase()`
	// divide the stored counts by the window and produce FRACTIONAL
	// ones, exactly as reference Prometheus's `rate()` over a native
	// histogram returns a *histogram.FloatHistogram. The nine
	// Histogram*Column output columns are pinned to this width by
	// chsql's emitter regardless of which lowering built them — see
	// internal/chsql/histogram_projection.go.
	Count float64
	// Sum is the OTel exponential histogram's stored sum of observed
	// values.
	Sum float64
	// Scale controls bucket resolution: base = 2^(2^-Scale). Higher
	// scale = finer buckets.
	Scale int32
	// ZeroThreshold is the upper edge of the zero bucket. Zero when the
	// physical schema does not persist the OTLP zero_threshold field
	// (the default OTel-CH exp-histogram DDL doesn't) — see
	// chplan.HistogramProjection's doc comment.
	ZeroThreshold float64
	// ZeroCount is the count of observations at or below ZeroThreshold.
	// Float64 for the same reason as Count.
	ZeroCount float64
	// PositiveOffset is the index of the first positive bucket.
	PositiveOffset int32
	// PositiveBucketCounts holds the per-bucket counts for positive
	// observations, starting at PositiveOffset. Float64 elements for
	// the same reason as Count.
	PositiveBucketCounts []float64
	// NegativeOffset is the index of the first negative bucket.
	NegativeOffset int32
	// NegativeBucketCounts holds the per-bucket counts for negative
	// observations, starting at NegativeOffset, mirroring
	// PositiveBucketCounts.
	NegativeBucketCounts []float64
}

// PeekBreakerState reports the circuit-breaker lifecycle phase as a stable
// string — "closed", "open", or "half-open" — WITHOUT mutating breaker
// state. In particular it never reserves a HALF-OPEN probe slot, unlike the
// internal allow() path that the data-plane methods use.
//
// It is the read-only pre-flight hook the sharded solver uses (satisfies
// solver.breakerPeeker): a routed K-shard fan-out checks this before
// emitting and fails fast when the breaker is not CLOSED, so a doomed routed
// request never burns the single recovery probe — recovery probing is left
// to lighter route-A traffic.
func (c *Client) PeekBreakerState() string {
	return c.br.peek()
}

// MaxQueryMemoryBytes returns the per-query `max_memory_usage` cap (bytes)
// this Client stamps on every data-plane query (Config.MaxQueryMemoryBytes).
// 0 means no cap is configured (the setting is not sent). Read by the engine
// so plan-shape settings rules that must stay strictly below the cap (the
// compare() external-group-by spill threshold) can size themselves relative to
// the SAME value the data-plane query path uses, never a hard-coded guess.
func (c *Client) MaxQueryMemoryBytes() int64 {
	return c.maxMemory
}

// EffectiveMaxQueryMemoryBytes is the max_memory_usage a route-A statement
// actually runs under: MaxQueryMemoryBytes apportioned by DataShardCount
// (querySettings stamps exactly this, see ApportionMemoryBytes's doc), or 0
// when no cap is configured — 0 must stay 0 because the engine reads it as
// the no-cap sentinel (spillThreshold's absolute default), never the 1-byte
// floor the apportionment clamps to. The engine sizes every cap-relative
// threshold (spill, join spill, compare bound) from THIS value, so a
// threshold can never sit at or above the limit the statement runs under
// (cerberus issue #3128 audit). The un-apportioned accessor stays for the
// solver, which apportions by kEff x DataShardCount itself.
func (c *Client) EffectiveMaxQueryMemoryBytes() int64 {
	if c.maxMemory <= 0 {
		return 0
	}
	return ApportionMemoryBytes(c.maxMemory, c.dataShardCount)
}

// MaxQuerySamples is Config.MaxQuerySamples — the per-query sample budget.
// The Client enforces it on the Go-side result drain; the engine reads it
// (via this accessor at wiring time) to also fail-close a subquery whose
// anchor grid alone would exceed it before any SQL is sent. 0 = unlimited.
func (c *Client) MaxQuerySamples() int64 {
	return c.maxSamples
}

// DataShardCount is the number of ClickHouse DATA shards every statement this
// Client dispatches fans out across — Config.DataShardCount floored at 1, the
// same D EffectiveMaxQueryMemoryBytes divides the cap by. The engine divides
// its whole-query resource-bound ceilings by it for the same reason it sizes
// its spill thresholds from the effective cap: a route-A statement runs under
// cap/D, so a guard calibrated against the whole cap has to be scaled by the
// same factor.
func (c *Client) DataShardCount() int64 {
	if c.dataShardCount < 1 {
		return 1
	}
	return c.dataShardCount
}

// DataShardFanoutCap returns the resolved size of this Client's data-shard
// fan-out admission gate (cerberus issues #3081, #3128) — NewDataShardFanoutGate's
// resolved cap, regardless of whether the gate itself was allocated
// (DataShardCount <= 1 leaves the gate nil but the cap is still resolved and
// reported, e.g. for startup logging). Exported so cmd/cerberus can log the
// value it wired without duplicating NewDataShardFanoutGate's own arithmetic.
func (c *Client) DataShardFanoutCap() int64 {
	return c.dataShardFanoutCap
}

// Exec runs sql with positional args against ClickHouse and returns any
// error. Use for DDL (CREATE TABLE, ...) and DML (INSERT, ...) that don't
// produce a result set.
//
// Guarded by the circuit breaker: when the breaker is OPEN this returns
// ErrCircuitOpen without touching CH and without opening an execute span.
func (c *Client) Exec(ctx context.Context, sql string, args ...any) error {
	if !c.br.allow() {
		return c.br.openErr("chclient: exec")
	}
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	err := c.conn.Exec(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("chclient: exec: %w", err)
	}
	return nil
}

// Query runs sql with positional args against ClickHouse and decodes each
// row into a Sample. The SQL must project MetricName, Attributes, TimeUnix,
// Value in that order — Scan binds positionally.
//
// For v0.1 the API layer ensures this projection shape via the chplan
// Project node wrapped around lowered PromQL output.
//
// Query is a thin wrapper around QueryCursor that drains the cursor into
// a slice. Callers that may return millions of rows (notably
// /api/v1/query_range) should use QueryCursor directly to keep memory
// bounded.
func (c *Client) Query(ctx context.Context, sql string, args ...any) ([]Sample, error) {
	// The eager drain stops early whenever the cursor trips a budget (the
	// per-query sample budget, the wide-projection byte budget), leaving the
	// remainder of the result set on the wire. That teardown is exactly the
	// hazard CloseCursor exists for — close on a live context so the driver can
	// release the connection, bounded so an unread remainder cannot pin a pool
	// slot — so the query runs on its OWN cancellable child of ctx and the
	// teardown owns that cancel.
	queryCtx, queryCancel := context.WithCancel(ctx)
	defer queryCancel()
	cursor, err := c.QueryCursor(queryCtx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = CloseCursor(queryCtx, cursor, queryCancel)
	}()

	var out []Sample
	for cursor.Next() {
		out = append(out, cursor.Sample())
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// flushProgress records the cerberus.clickhouse.{rows,bytes}_read
// histograms for ctx if a progressRecorder was attached via
// WithProgressFor. No-op otherwise. Wired into each synchronous
// non-cursor query method (QueryStrings, QueryMetricMeta,
// QueryLabelSets, QueryIndexStats, QueryIndexVolume); the cursor path
// flushes from the cursor's Close.
func flushProgress(ctx context.Context) {
	if rec := recorderFromContext(ctx); rec != nil {
		rec.flush()
	}
}

// drainBudgetExceeded reports the per-query sample-budget overage for a
// metadata/string drain that buffers its whole result into a Go slice. The
// matrix path bounds Go-side memory through the cursor's SampleBudget; the
// metadata drains (labels / series / label-values / metadata / index-volume)
// had no equivalent, so a high-cardinality DISTINCT over a wide window could
// buffer unbounded rows and OOM the cerberus process (all three heads) with no
// 422 net. This mirrors that budget: once a drain has buffered more rows than
// Config.MaxQuerySamples, it aborts with the same TooManySamplesError the
// matrix path raises, which maps to a Prom/Loki/Tempo resource-rejection. Pass
// len(out) after each append. maxSamples <= 0 disables the budget.
func (c *Client) drainBudgetExceeded(n int) error {
	if c.maxSamples > 0 && int64(n) > c.maxSamples {
		return &TooManySamplesError{Limit: c.maxSamples}
	}
	return nil
}

// maxLogPeekBytes hard-caps the cumulative raw-log bytes a line-peek drain
// (/loki/api/v1/detected_fields, /patterns) buffers into a Go slice before
// aborting. The row-count budget (drainBudgetExceeded) bounds how MANY rows
// a drain holds, but these endpoints are SQL-LIMIT capped at a small row
// count (maxLogPeekLineLimit, 10k) while each row's Body is an unbounded CH
// String — so a handful of multi-megabyte lines stay under the row budget
// yet still heap the process (the doc-comment on detected_fields.go notes
// the heap "scales with line SIZE x concurrency"). This is the byte-axis
// backstop: a fixed process-safety bound, not a tunable. 256 MiB sits far
// above any realistic peek (10k lines of a few KB each is tens of MB) while
// rejecting the pathological case before it OOMs the gateway.
const maxLogPeekBytes = 256 << 20

// logPeekBytesExceeded reports whether a line-peek drain has buffered more
// than maxLogPeekBytes of raw log data so far. Pass the running byte total
// after each appended row; a non-nil return aborts the drain with a
// *LogPeekBytesError, which maps to the same Loki "maximum … reached for a
// single query" 400 the sample budget uses (see classifyMetadataErr).
func logPeekBytesExceeded(buffered int64) error {
	if buffered > maxLogPeekBytes {
		return &LogPeekBytesError{Limit: maxLogPeekBytes}
	}
	return nil
}

// mapBytes sums the key + value byte lengths of an attribute map so a
// line-peek drain's byte budget accounts for the structured-metadata and
// stream-label maps it buffers alongside each Body, not just the line text.
func mapBytes(m map[string]string) int64 {
	var n int64
	for k, v := range m {
		n += int64(len(k)) + int64(len(v))
	}
	return n
}

// QueryStrings runs sql and decodes a single-string-column result into a
// flat slice. Used by metadata endpoints (/api/v1/labels, label values,
// metadata) that return a list of names.
//
// Guarded by the circuit breaker: returns ErrCircuitOpen instantly when
// the breaker is OPEN, no execute span opened.
func (c *Client) QueryStrings(ctx context.Context, sql string, args ...any) ([]string, error) {
	if !c.br.allow() {
		return nil, c.br.openErr("chclient: query")
	}
	ctx = c.queryContext(ctx)
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	defer flushProgress(ctx)
	rows, err := c.queryOpen(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("chclient: query: %w", c.classifyDriverErr(ctx, err))
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("chclient: scan: %w", err)
		}
		out = append(out, s)
		if err := c.drainBudgetExceeded(len(out)); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chclient: rows.Err: %w", c.classifyDriverErr(ctx, err))
	}
	return out, nil
}

// DetectedFieldRow is one (Body, LogAttributes, ResourceAttributes)
// tuple from the peek-window SQL backing /loki/api/v1/detected_fields.
// Line carries the raw log body the handler runs the JSON / logfmt
// detection over; Attributes carries the record-level attribute map
// (Loki's structured-metadata analogue in the OTel-CH schema);
// Resource carries the stream-identity label map (a parsed key that
// shadows a stream label is surfaced as `<key>_extracted`, mirroring
// upstream Loki — the rename itself now happens in the peek SQL).
type DetectedFieldRow struct {
	Line       string
	Attributes map[string]string
	Resource   map[string]string
	// LogfmtFields and JSONFields are the labels the LogQL query path's
	// OWN `| logfmt` / `| json` parser stages extract from this row's
	// body — evaluated by ClickHouse inside the peek SQL, with the
	// stream-label collision rename already applied.
	//
	// The handler advertises these verbatim rather than running a
	// second, Go-side extractor over Line. Cerberus's parser stages
	// lower to CH built-ins (`extractKeyValuePairs`,
	// `JSONExtractKeysAndValues`) whose key grammar differs from a
	// Loki-shaped Go decoder, so a second derivation advertises field
	// names the query path can never return (issue #1888).
	LogfmtFields map[string]string
	JSONFields   map[string]string
}

// QueryDetectedFieldRows runs sql and decodes a (String,
// Map(String,String), Map(String,String), Map(String,String),
// Map(String,String)) five-column result set into a flat slice. Used by
// /loki/api/v1/detected_fields: the handler needs both attribute maps
// for structured-metadata fields plus the two parser-stage extractions
// that define which body-parsed fields the query path can actually
// return.
//
// Guarded by the circuit breaker (see [Client] doc).
func (c *Client) QueryDetectedFieldRows(ctx context.Context, sql string, args ...any) ([]DetectedFieldRow, error) {
	if !c.br.allow() {
		return nil, c.br.openErr("chclient: query")
	}
	ctx = c.queryContext(ctx)
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	defer flushProgress(ctx)
	rows, err := c.queryOpen(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("chclient: query: %w", c.classifyDriverErr(ctx, err))
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []DetectedFieldRow
	var buffered int64
	for rows.Next() {
		var (
			line       string
			attrs      map[string]string
			resource   map[string]string
			logfmtVals map[string]string
			jsonVals   map[string]string
		)
		if err := rows.Scan(&line, &attrs, &resource, &logfmtVals, &jsonVals); err != nil {
			return nil, fmt.Errorf("chclient: scan: %w", err)
		}
		out = append(out, DetectedFieldRow{
			Line:         line,
			Attributes:   attrs,
			Resource:     resource,
			LogfmtFields: logfmtVals,
			JSONFields:   jsonVals,
		})
		buffered += int64(len(line)) + mapBytes(attrs) + mapBytes(resource) +
			mapBytes(logfmtVals) + mapBytes(jsonVals)
		if err := logPeekBytesExceeded(buffered); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chclient: rows.Err: %w", c.classifyDriverErr(ctx, err))
	}
	return out, nil
}

// TimestampedLine is one (Timestamp, Body, Severity) tuple from the
// peek-window SQL backing /loki/api/v1/patterns. The timestamp is the
// row's DateTime64 value verbatim; the body is the raw log line. The
// drain template miner consumes the (Timestamp, Body) pair via
// [drain.Miner.Train], which takes the timestamp as unix nanoseconds;
// Severity is the row's raw SeverityText, used to bucket pattern mining
// per detected level (see internal/logql.NormalizeDetectedLevel).
type TimestampedLine struct {
	Timestamp time.Time
	Body      string
	Severity  string
}

// QueryTimestampedLines runs sql and decodes a (DateTime64, String,
// String) three-column result set into a flat slice. Used by
// /loki/api/v1/patterns to feed the drain template miner — drain needs
// the line body and a timestamp to bucket per-cluster samples, and the
// handler buckets mining itself by the row's severity.
//
// Guarded by the circuit breaker (see [Client] doc).
func (c *Client) QueryTimestampedLines(ctx context.Context, sql string, args ...any) ([]TimestampedLine, error) {
	if !c.br.allow() {
		return nil, c.br.openErr("chclient: query")
	}
	ctx = c.queryContext(ctx)
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	defer flushProgress(ctx)
	rows, err := c.queryOpen(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("chclient: query: %w", c.classifyDriverErr(ctx, err))
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []TimestampedLine
	var buffered int64
	for rows.Next() {
		var ts time.Time
		var body string
		var severity string
		if err := rows.Scan(&ts, &body, &severity); err != nil {
			return nil, fmt.Errorf("chclient: scan: %w", err)
		}
		out = append(out, TimestampedLine{Timestamp: ts, Body: body, Severity: severity})
		buffered += int64(len(body))
		if err := logPeekBytesExceeded(buffered); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chclient: rows.Err: %w", c.classifyDriverErr(ctx, err))
	}
	return out, nil
}

// MetricMetaRow is one row from the metadata-discovery query — a metric
// name plus its OTel description and unit text and the cerberus-derived
// Prom-style type (gauge / counter / histogram).
type MetricMetaRow struct {
	Name        string
	Description string
	Unit        string
	Type        string
}

// QueryMetricMeta runs sql and decodes each row as a (name, description,
// unit) triple. The caller supplies the `metricType` (gauge / counter /
// histogram) since the table the row came from determines that — the SQL
// itself only returns the OTel columns.
//
// Guarded by the circuit breaker (see [Client] doc).
func (c *Client) QueryMetricMeta(ctx context.Context, sql, metricType string, args ...any) ([]MetricMetaRow, error) {
	if !c.br.allow() {
		return nil, c.br.openErr("chclient: query")
	}
	ctx = c.queryContext(ctx)
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	defer flushProgress(ctx)
	rows, err := c.queryOpen(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("chclient: query: %w", c.classifyDriverErr(ctx, err))
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []MetricMetaRow
	for rows.Next() {
		var r MetricMetaRow
		r.Type = metricType
		if err := rows.Scan(&r.Name, &r.Description, &r.Unit); err != nil {
			return nil, fmt.Errorf("chclient: scan: %w", err)
		}
		out = append(out, r)
		if err := c.drainBudgetExceeded(len(out)); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chclient: rows.Err: %w", c.classifyDriverErr(ctx, err))
	}
	return out, nil
}

// IndexStatsRow is the single aggregate row returned by the Loki
// /loki/api/v1/index/stats SQL — counts of distinct streams, log entries
// and total byte volume (sum(length(Body))) for the matched selector.
//
// Cerberus has no chunk model (it's sample-backed, not chunk-backed), so
// the chunks count is reported as 0 by the API handler — it is not part
// of this struct.
type IndexStatsRow struct {
	Streams uint64
	Entries uint64
	Bytes   uint64
}

// QueryIndexStats runs sql expecting a single row of three UInt64
// aggregates (streams, entries, bytes) and decodes it. An empty result
// set is treated as the all-zeros row.
//
// Guarded by the circuit breaker (see [Client] doc).
func (c *Client) QueryIndexStats(ctx context.Context, sql string, args ...any) (IndexStatsRow, error) {
	if !c.br.allow() {
		return IndexStatsRow{}, c.br.openErr("chclient: query")
	}
	ctx = c.queryContext(ctx)
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	defer flushProgress(ctx)
	rows, err := c.queryOpen(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return IndexStatsRow{}, fmt.Errorf("chclient: query: %w", c.classifyDriverErr(ctx, err))
	}
	defer func() {
		_ = rows.Close()
	}()

	var out IndexStatsRow
	if rows.Next() {
		if err := rows.Scan(&out.Streams, &out.Entries, &out.Bytes); err != nil {
			return IndexStatsRow{}, fmt.Errorf("chclient: scan: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return IndexStatsRow{}, fmt.Errorf("chclient: rows.Err: %w", c.classifyDriverErr(ctx, err))
	}
	return out, nil
}

// IndexVolumeRow is one grouped (label-set, bytes) tuple from the Loki
// /loki/api/v1/index/volume SQL. The label set is the GROUP BY key — by
// default the full ResourceAttributes map, or a filtered subset when the
// caller supplied `targetLabels`.
type IndexVolumeRow struct {
	Labels map[string]string
	Bytes  uint64
}

// QueryIndexVolume runs sql expecting rows of (Map(String,String),
// UInt64) and decodes them into IndexVolumeRow.
//
// Guarded by the circuit breaker (see [Client] doc).
func (c *Client) QueryIndexVolume(ctx context.Context, sql string, args ...any) ([]IndexVolumeRow, error) {
	if !c.br.allow() {
		return nil, c.br.openErr("chclient: query")
	}
	ctx = c.queryContext(ctx)
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	defer flushProgress(ctx)
	rows, err := c.queryOpen(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("chclient: query: %w", c.classifyDriverErr(ctx, err))
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []IndexVolumeRow
	for rows.Next() {
		var r IndexVolumeRow
		var labels map[string]string
		if err := rows.Scan(&labels, &r.Bytes); err != nil {
			return nil, fmt.Errorf("chclient: scan: %w", err)
		}
		r.Labels = labels
		out = append(out, r)
		if err := c.drainBudgetExceeded(len(out)); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chclient: rows.Err: %w", c.classifyDriverErr(ctx, err))
	}
	return out, nil
}

// ExemplarRow is one fanned-out exemplar tuple decoded from the SQL
// produced by chsql.EmitQueryExemplars. The eight columns project the
// per-data-point series identity (MetricName / Attributes /
// ServiceName), the per-exemplar `Exemplars.<field>` array elements
// (Timestamp / Value / TraceID / SpanID / ExemplarAttributes), and are
// scanned positionally in the order the emitter projects them.
//
// Wire-shape consumers (see [internal/api/prom.handleQueryExemplars])
// group these rows by `(MetricName, Attributes, ServiceName)` into
// ExemplarSeries; the per-exemplar columns become the inner Exemplar
// entries with `trace_id` / `span_id` merged into Labels via the
// reserved-key precedence rules documented on the PromQL exemplars
// endpoint plan.
type ExemplarRow struct {
	MetricName         string
	Attributes         map[string]string
	ServiceName        string
	Timestamp          time.Time
	Value              float64
	TraceID            string
	SpanID             string
	ExemplarAttributes map[string]string
}

// QueryExemplars runs sql expecting the eight-column row shape
// chsql.EmitQueryExemplars produces and decodes each row into an
// [ExemplarRow]. Scan binds positionally; the SQL column order is the
// emitter's contract.
//
// Guarded by the circuit breaker (see [Client] doc).
func (c *Client) QueryExemplars(ctx context.Context, sql string, args ...any) ([]ExemplarRow, error) {
	if !c.br.allow() {
		return nil, c.br.openErr("chclient: query")
	}
	ctx = c.queryContext(ctx)
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	defer flushProgress(ctx)
	rows, err := c.queryOpen(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("chclient: query: %w", c.classifyDriverErr(ctx, err))
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []ExemplarRow
	for rows.Next() {
		var r ExemplarRow
		if err := rows.Scan(
			&r.MetricName,
			&r.Attributes,
			&r.ServiceName,
			&r.Timestamp,
			&r.Value,
			&r.TraceID,
			&r.SpanID,
			&r.ExemplarAttributes,
		); err != nil {
			return nil, fmt.Errorf("chclient: scan: %w", err)
		}
		out = append(out, r)
		if err := c.drainBudgetExceeded(len(out)); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chclient: rows.Err: %w", c.classifyDriverErr(ctx, err))
	}
	return out, nil
}

// QueryLabelSets runs sql and decodes each row into a Map(String,String)
// label set. Used by /api/v1/series.
//
// Guarded by the circuit breaker (see [Client] doc).
func (c *Client) QueryLabelSets(ctx context.Context, sql string, args ...any) ([]map[string]string, error) {
	if !c.br.allow() {
		return nil, c.br.openErr("chclient: query")
	}
	ctx = c.queryContext(ctx)
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	defer flushProgress(ctx)
	rows, err := c.queryOpen(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("chclient: query: %w", c.classifyDriverErr(ctx, err))
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []map[string]string
	for rows.Next() {
		var m map[string]string
		if err := rows.Scan(&m); err != nil {
			return nil, fmt.Errorf("chclient: scan: %w", err)
		}
		out = append(out, m)
		if err := c.drainBudgetExceeded(len(out)); err != nil {
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chclient: rows.Err: %w", c.classifyDriverErr(ctx, err))
	}
	return out, nil
}

// NameTypePair is one (name, type) row decoded from a two-string-column
// result set — the shape `system.columns` returns when projected as
// (name, type). Used by the startup schema preflight to introspect the
// deployed column layout of the configured tables.
type NameTypePair struct {
	Name string
	Type string
}

// QueryNameTypePairs runs sql and decodes a two-string-column result
// (name, type) into a flat slice. Used by the startup preflight to read
// `system.columns` for the configured tables — the projection is
// (name, type) and Scan binds positionally.
//
// Guarded by the circuit breaker: returns ErrCircuitOpen instantly when
// the breaker is OPEN, no execute span opened.
func (c *Client) QueryNameTypePairs(ctx context.Context, sql string, args ...any) ([]NameTypePair, error) {
	return queryScanRows(ctx, c, sql, args, func(rows driver.Rows) (NameTypePair, error) {
		var p NameTypePair
		err := rows.Scan(&p.Name, &p.Type)
		return p, err
	})
}

// queryScanRows runs sql through the standard query pipeline (circuit
// breaker gate, execute span, breaker recording) and decodes each returned
// row via scan into a flat slice of T — the shared body behind every
// chclient method whose whole job is "run this query, Scan each row into a
// small typed struct, return the slice" (QueryNameTypePairs,
// QueryLabelCardinalities, and any future one of this shape). Extracted
// because golangci-lint's dupl check (190-token threshold, see
// .golangci.yml) flagged QueryLabelCardinalities as a near-exact clone of
// QueryNameTypePairs — the two differed only in T and the Scan call, the
// same shape constant_fold.go's foldNumeric collapses for arithmetic
// folding.
//
// Unlike QueryLabelSets/QueryTimestampedLines and friends this has no
// drainBudgetExceeded check: every current caller's result is a small,
// bounded catalog/introspection projection (one row per column, or one row
// per label key), not a row-budget-relevant data-plane result set.
func queryScanRows[T any](ctx context.Context, c *Client, sql string, args []any, scan func(driver.Rows) (T, error)) ([]T, error) {
	if !c.br.allow() {
		return nil, c.br.openErr("chclient: query")
	}
	ctx = c.queryContext(ctx)
	ctx, span := startExecuteSpan(ctx, sql, c.addr)
	defer span.End()
	defer flushProgress(ctx)
	rows, err := c.queryOpen(ctx, sql, args...)
	c.br.record(ctx, err)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("chclient: query: %w", c.classifyDriverErr(ctx, err))
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("chclient: scan: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chclient: rows.Err: %w", c.classifyDriverErr(ctx, err))
	}
	return out, nil
}
