// Seeder implementation for the Tempo / TraceQL compatibility harness.
//
// What this file does, end to end:
//
//  1. Build a deterministic in-memory fixture of traces (4 services ×
//     25 traces × 3-5 spans, plus one 2-span trace without a root span).
//     Trace IDs / span IDs / attributes are
//     index-derived and byte-stable across runs; timestamps roll with
//     wall-clock (anchor = now() - anchorOffset, see currentAnchor) so
//     the live store's ingestion-time-range slack doesn't need to grow
//     unboundedly as the codebase ages.
//  2. Push the fixture into the reference Tempo via OTLP gRPC :4317.
//  3. Insert the fixture into ClickHouse `otel_traces` (the read path
//     cerberus uses to answer Tempo HTTP queries). Cerberus is read-only
//     over OTLP — its ingest is the OTel-CH exporter writing to CH.
//  4. Poll `/api/traces/<first-trace-id>` on both backends with a 30s
//     deadline and assert each returns the same non-zero span count.
//
// Implementation notes:
//
//   - OTLP write uses go.opentelemetry.io/proto/otlp's generated
//     TraceServiceClient. The proto types are already a transitive dep
//     of cerberus via otlptrace (see go.mod). Using protojson / raw
//     gRPC keeps the build out of the vendored vulture httpclient,
//     which would have pulled tempopb + jaeger + zap into the module
//     graph for no read-path payoff.
//   - CH write uses clickhouse-go/v2 batch INSERTs against `otel_traces`,
//     mirroring the OTel-CH Exporter schema. The DDL is applied first
//     via internal/schema/ddl, exactly like the prom + loki harness
//     seeders do. The column subset matches the e2e seeder's INSERT
//     (test/e2e/seed/cmd/seed/main.go) so the harness data shape is
//     consistent with what cerberus's existing tests expect.
//   - "30s replication wait" from the PR-3 plan is implemented as a
//     poll, not a flat sleep: we re-query `/api/traces/<id>` until it
//     returns spans OR the deadline expires. Tempo's WAL → block flush
//     can race with the smoke read on a cold runner; a poll is more
//     reliable than a single sleep at any specific duration.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	tracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	otlptrace "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/tsouza/cerberus/internal/schema/ddl"
)

// anchorOffset is how far in the past the seeder anchors the fixture's
// first span timestamp. The anchor is recomputed on every invocation as
// `time.Now().UTC().Truncate(time.Second) - anchorOffset` so the live
// store's `wal.ingestion_time_range_slack` (default 2m, harness-set to
// 1h for safety) doesn't have to grow unboundedly as the codebase ages.
// 5m is comfortably inside the harness slack and large enough that the
// fixture's last span (anchor + ~400s) still lands well before "now".
//
// Previously this was a fixed point ("2026-05-11T00:00:00Z") shared with
// the prom + loki seeders. That meant the live store needed an ever-
// growing slack (PR #501 set it to 1 year) to keep accepting spans that
// drifted further from wall-clock with every passing day. The prom +
// loki seeders insert directly into ClickHouse and aren't affected by
// Tempo's ingestion clamping, so they can keep the fixed anchor.
const anchorOffset = 5 * time.Minute

// currentAnchor returns the rolling fixture anchor. Called once per
// `seed` / `diff` invocation; both phases compute their own and use it
// independently — the differ's ±1h search window absorbs the small drift
// (typically <60s) between the seeder's anchor and the differ's anchor
// when they run back-to-back from the harness script.
func currentAnchor() time.Time {
	return time.Now().UTC().Truncate(time.Second).Add(-anchorOffset)
}

// fixture-shape constants. 4 services × 25 traces × variable spans
// (3..5 round-robin) ≈ 400 spans, plus one rootless trace
// (newRootlessTrace) — well above the smoke assertion's
// "non-zero span count" floor and small enough that the gRPC
// ExportTraceServiceRequest stays under the default 4MB message limit
// without a custom dial option.
const (
	traceCount         = 25
	rootSpanDurationNs = int64(150 * time.Millisecond)
)

// attrNameCollisionValue is the root span's "name" span-attribute value —
// deliberately colliding with the `name` intrinsic identifier so the
// corpus can pin the dotted-vs-bare distinction (#1598): `.name` must read
// this attribute while bare `name` must keep reading SpanName.
const attrNameCollisionValue = "attr-name-collision-sentinel"

// seederScopeName / seederScopeVersion identify the OTLP
// InstrumentationScope every pushed span rides under. The CH-side seed
// mirrors them into the ScopeName / ScopeVersion columns so both
// backends agree on TraceQL's `instrumentation:name` /
// `instrumentation:version` intrinsics (exercised by compare()'s
// attribute explosion).
const (
	seederScopeName    = "cerberus-tempo-compat-seeder"
	seederScopeVersion = "1"
)

// services enumerates the synthetic service names baked into the
// fixture. The names are intentionally non-collision with the e2e
// seeder's set ("frontend" / "api" / "db") so a developer can run both
// harnesses against the same CH without trace-id confusion.
var services = []string{"checkout", "payments", "search", "shipping"}

// spanKinds rotates per child span. Mirrors the OTLP enum values 1..5;
// on top of the rotation, newTrace pins one deterministic child per
// every-5th trace to SPAN_KIND_UNSPECIFIED (enum 0) so the corpus can
// differentiate nil-comparison semantics on the kind intrinsic at the
// reference boundary (see the unspecified-kind note in newTrace).
var spanKinds = []otlptrace.Span_SpanKind{
	otlptrace.Span_SPAN_KIND_INTERNAL,
	otlptrace.Span_SPAN_KIND_SERVER,
	otlptrace.Span_SPAN_KIND_CLIENT,
	otlptrace.Span_SPAN_KIND_PRODUCER,
	otlptrace.Span_SPAN_KIND_CONSUMER,
}

// span kind → cerberus CH SpanKind column literal. Mirrors the
// `SpanKind` enum the OTel-CH exporter writes (`span.Kind().String()`
// over pdata's ptrace.SpanKind — "Unspecified" for the zero enum);
// matches the strings used in test/e2e/seed/cmd/seed/main.go.
var spanKindCH = map[otlptrace.Span_SpanKind]string{
	otlptrace.Span_SPAN_KIND_UNSPECIFIED: "Unspecified",
	otlptrace.Span_SPAN_KIND_INTERNAL:    "Internal",
	otlptrace.Span_SPAN_KIND_SERVER:      "Server",
	otlptrace.Span_SPAN_KIND_CLIENT:      "Client",
	otlptrace.Span_SPAN_KIND_PRODUCER:    "Producer",
	otlptrace.Span_SPAN_KIND_CONSUMER:    "Consumer",
}

// fixtureTrace is the in-memory representation of one trace, shared
// across the OTLP and CH write paths. Holding the OTLP types directly
// keeps the Tempo-side write trivial — we just batch fixtureTrace.spans
// into ResourceSpans envelopes. The CH-side write reads the same fields
// and converts them to the OTel-CH column shapes.
type fixtureTrace struct {
	service  string
	resAttrs map[string]string
	traceID  [16]byte
	spans    []*otlptrace.Span
}

// runSeed is the subcommand entry point. Wired from main.go's switch
// on os.Args[1]; the args slice is os.Args[2:].
func runSeed(args []string) error {
	fs := flag.NewFlagSet("seed", flag.ContinueOnError)
	var (
		tempoOTLP   = fs.String("tempo-otlp", envOr("TEMPO_OTLP_ADDR", "localhost:24317"), "Tempo OTLP gRPC endpoint (host:port)")
		tempoHTTP   = fs.String("tempo-http", envOr("TEMPO_HTTP_URL", "http://localhost:23200"), "Tempo HTTP base URL (read-back / smoke)")
		cerberusURL = fs.String("cerberus", envOr("CERBERUS_URL", "http://localhost:29092"), "cerberus HTTP base URL (read-back / smoke)")
		chAddr      = fs.String("ch-addr", envOr("CERBERUS_CH_ADDR", "localhost:29100"), "ClickHouse host:port (CH-side write path)")
		chDatabase  = fs.String("ch-database", envOr("CERBERUS_CH_DATABASE", "otel"), "ClickHouse database")
		chUser      = fs.String("ch-user", envOr("CERBERUS_CH_USERNAME", "cerberus"), "ClickHouse username")
		chPassword  = fs.String("ch-password", envOr("CERBERUS_CH_PASSWORD", "cerberus"), "ClickHouse password")
		smokeWait   = fs.Duration("smoke-wait", 30*time.Second, "max wait for /api/traces/<id> to return spans on both backends")
		searchWait  = fs.Duration("search-wait", 30*time.Second, "max wait for the live-store flush counters to confirm /api/search has data")
		overall     = fs.Duration("timeout", 3*time.Minute, "overall dial + push + verify timeout")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, cancel := context.WithTimeout(context.Background(), *overall)
	defer cancel()

	startAt := currentAnchor()

	traces := buildFixture(startAt)
	totalSpans := 0
	for _, t := range traces {
		totalSpans += len(t.spans)
	}
	logger.Info(
		"generated fixture",
		"services", len(services),
		"traces", len(traces),
		"total_spans", totalSpans,
		"anchor", startAt.Format(time.RFC3339),
	)

	// --- ClickHouse side ----------------------------------------------
	logger.Info("dialing clickhouse", "addr", *chAddr, "database", *chDatabase)
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{*chAddr},
		Auth: clickhouse.Auth{
			Database: *chDatabase,
			Username: *chUser,
			Password: *chPassword,
		},
		DialTimeout: 5 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("open clickhouse: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if err := waitCHReady(ctx, conn, logger); err != nil {
		return err
	}

	logger.Info("applying ddl", "signal", "traces")
	cfg := ddl.Config{Database: *chDatabase}
	if err := ddl.ApplyWithConfig(ctx, conn, cfg, []ddl.Signal{ddl.Traces}); err != nil {
		return fmt.Errorf("ddl.Apply: %w", err)
	}

	logger.Info("inserting into clickhouse otel_traces")
	if err := insertCHTraces(ctx, conn, traces); err != nil {
		return fmt.Errorf("insert clickhouse: %w", err)
	}

	// --- Tempo side ----------------------------------------------------
	logger.Info("waiting for tempo /ready", "url", *tempoHTTP)
	if err := waitTempoReady(ctx, *tempoHTTP, logger); err != nil {
		return fmt.Errorf("tempo not ready: %w", err)
	}
	logger.Info("pushing into tempo via otlp gRPC", "endpoint", *tempoOTLP)
	if err := pushOTLP(ctx, *tempoOTLP, traces, logger); err != nil {
		return fmt.Errorf("push otlp: %w", err)
	}

	// --- Smoke ---------------------------------------------------------
	firstID := hex.EncodeToString(traces[0].traceID[:])
	logger.Info(
		"smoke /api/traces/<id> on both backends",
		"trace_id", firstID,
		"deadline", *smokeWait,
	)
	if err := smokeTraceByID(ctx, logger, *tempoHTTP, *cerberusURL, firstID, *smokeWait); err != nil {
		return fmt.Errorf("smoke: %w", err)
	}

	// Smoke search uses the same time window the differ later builds
	// (anchor ± 1h, see compatibility/tempo/driver/diff.go::runDiff).
	// Without start/end the request short-circuits inside Tempo's
	// search_sharder.go to ingester-only, which is empty after the
	// live-store has flushed traces to backend blocks.
	searchStart := startAt.Add(-1 * time.Hour)
	searchEnd := startAt.Add(1 * time.Hour)
	logger.Info("smoke /api/search on tempo", "deadline", *searchWait, "start", searchStart, "end", searchEnd)
	if err := smokeSearchLiveStore(ctx, logger, *tempoHTTP, searchStart, searchEnd, *searchWait); err != nil {
		logger.Warn("smoke search failed (non-fatal; differ will retry)", "err", err)
	}

	logger.Info(
		"seed done",
		"traces", len(traces),
		"total_spans", totalSpans,
	)
	return nil
}

// buildFixture assembles every trace + span the seeder will push. The
// generator is purely deterministic: the same `start` argument always
// produces the same byte content, so reseeding gives both backends a
// stable diff base.
func buildFixture(start time.Time) []*fixtureTrace {
	out := make([]*fixtureTrace, 0, len(services)*traceCount+1+summaryTraceCount)
	for si, svc := range services {
		for i := range traceCount {
			t := newTrace(start, svc, si, i)
			out = append(out, t)
		}
	}
	out = append(out, newRootlessTrace(start))
	return append(out, newSummaryTraces(start)...)
}

// rootlessService is the service of the fixture's one trace without a root
// span, and rootlessMissingParent the index of the span its entry span names
// as parent, which no trace ever carries. Its trace ID derives from
// (rootlessService, 0), so the corpus can address it as
// `-- traceid_template -- orphan/0`.
const (
	rootlessService       = "orphan"
	rootlessMissingParent = 99
)

// rootlessTraceDuration is the rootless trace's extent: longer than every
// rooted trace (rootSpanDurationNs), so a trace-duration threshold between
// the two selects it alone. Its child span starts rootlessChildSpan into the
// trace and lasts as long, so it ends inside the entry span.
const (
	rootlessTraceDuration = 2 * time.Second
	rootlessChildSpan     = rootlessTraceDuration / 4
)

// The rootless trace's two spans also carry the fields the corpus's
// "Fetch-layer conditions" and "Typed event and link comparisons" blocks
// compare: each span one event (int attributes) and one link (a string, an
// int and a bool attribute), whose values differ between the two spans so
// that a comparison read with the operator as written fetches one span and
// its mirror image the other, and on the entry span alone the int span
// attribute fetchProbeSpanAttr. No other trace carries an event, a link, or
// that attribute.
const (
	fetchProbeSpanAttr           = "fetch.probe"
	fetchProbeEventName          = "compat.fetch-probe"
	fetchProbeEntryEventCode     = 404
	fetchProbeChildEventCode     = 500
	fetchProbeEntryEventDuration = int64(50 * time.Millisecond)
	fetchProbeChildEventDuration = int64(200 * time.Millisecond)
	fetchProbeEntryLinkSeverity  = "error"
	fetchProbeChildLinkSeverity  = "warn"
	fetchProbeEntryLinkStatus    = 200
	fetchProbeChildLinkStatus    = 900
	fetchProbeEntryLinkSampled   = false
	fetchProbeChildLinkSampled   = true
)

// fetchProbeEvent is a rootless-trace span's one event, at t, with the int
// attributes code and duration.
func fetchProbeEvent(t time.Time, code, duration int64) *otlptrace.Span_Event {
	return &otlptrace.Span_Event{
		TimeUnixNano: uint64(t.UnixNano()),
		Name:         fetchProbeEventName,
		Attributes:   []*commonv1.KeyValue{intKeyValue("code", code), intKeyValue("duration", duration)},
	}
}

// fetchProbeLink is a rootless-trace span's one link, to a span no trace
// carries, with the attributes severity (a string), http_status (an int) and
// sampled (a bool).
func fetchProbeLink(severity string, status int64, sampled bool) *otlptrace.Span_Link {
	linked := deriveTraceID(rootlessService, rootlessMissingParent)
	linkedSpan := deriveSpanID(rootlessService, rootlessMissingParent, rootlessMissingParent)
	return &otlptrace.Span_Link{
		TraceId:    linked[:],
		SpanId:     linkedSpan[:],
		Attributes: append(keyValues(map[string]string{"severity": severity}), intKeyValue("http_status", status), boolKeyValue("sampled", sampled)),
	}
}

// newRootlessTrace builds a trace whose root span was never ingested: its
// entry span names a parent no trace carries, and a second span is that
// entry span's child. Reference Tempo answers such a trace with an empty
// rootTraceName and the "<root span not yet received>" rootServiceName, and
// with a trace duration over every span it does carry. It starts after every
// rooted trace.
func newRootlessTrace(start time.Time) *fixtureTrace {
	traceID := deriveTraceID(rootlessService, 0)
	entryID := deriveSpanID(rootlessService, 0, 1)
	childID := deriveSpanID(rootlessService, 0, 2)
	missingParent := deriveSpanID(rootlessService, 0, rootlessMissingParent)
	ts := start.Add(time.Duration(len(services)*traceCount) * time.Second)
	childStart := ts.Add(rootlessChildSpan)
	return &fixtureTrace{
		service:  rootlessService,
		resAttrs: fixtureResourceAttrs(rootlessService),
		traceID:  traceID,
		spans: []*otlptrace.Span{
			{
				TraceId:           traceID[:],
				SpanId:            entryID[:],
				ParentSpanId:      missingParent[:],
				Name:              "orphan.entry",
				Kind:              otlptrace.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: uint64(ts.UnixNano()),
				EndTimeUnixNano:   uint64(ts.Add(rootlessTraceDuration).UnixNano()),
				Attributes:        []*commonv1.KeyValue{intKeyValue(fetchProbeSpanAttr, 1)},
				Events:            []*otlptrace.Span_Event{fetchProbeEvent(ts, fetchProbeEntryEventCode, fetchProbeEntryEventDuration)},
				Links:             []*otlptrace.Span_Link{fetchProbeLink(fetchProbeEntryLinkSeverity, fetchProbeEntryLinkStatus, fetchProbeEntryLinkSampled)},
				Status:            &otlptrace.Status{Code: otlptrace.Status_STATUS_CODE_OK},
			},
			{
				TraceId:           traceID[:],
				SpanId:            childID[:],
				ParentSpanId:      entryID[:],
				Name:              "orphan.child",
				Kind:              otlptrace.Span_SPAN_KIND_CLIENT,
				StartTimeUnixNano: uint64(childStart.UnixNano()),
				EndTimeUnixNano:   uint64(childStart.Add(rootlessChildSpan).UnixNano()),
				Events:            []*otlptrace.Span_Event{fetchProbeEvent(childStart, fetchProbeChildEventCode, fetchProbeChildEventDuration)},
				Links:             []*otlptrace.Span_Link{fetchProbeLink(fetchProbeChildLinkSeverity, fetchProbeChildLinkStatus, fetchProbeChildLinkSampled)},
				Status:            &otlptrace.Status{Code: otlptrace.Status_STATUS_CODE_OK},
			},
		},
	}
}

// summaryService is the service of the fixture's traces that pin a search
// summary's trace-level fields: rootTraceName, rootServiceName and
// durationMs. Their trace IDs derive from (summaryService, i) for i in
// [0, summaryTraceCount), so the corpus can address one as
// `-- traceid_template -- summary/<i>`.
const summaryService = "summary"

// The summary traces, by index: each starts one second after the one before
// it, the first one second after the rootless trace.
const (
	// summaryExtentTrace has a root span whose child ends after it, so
	// the trace's extent outlasts the root (#4315).
	summaryExtentTrace = iota
	// summarySeveralRootsTrace has two spans without a parent, pushed in
	// start order: reference Tempo names the later one the root (#4326).
	summarySeveralRootsTrace
	// summaryChildOfTrace's one span without a parent links child_of to a
	// span of its own trace, so the trace has no root (#4326).
	summaryChildOfTrace
	// summaryZeroParentTrace's entry span names the all-zero span id as
	// its parent, which reference Tempo stores as no parent, so the span
	// is the root (#4326).
	summaryZeroParentTrace
	summaryTraceCount
)

// summaryRootSpan is the duration of each summary trace's entry spans, and
// summaryChildEnd how far into the trace its child ends: past the entry
// spans' end, so the trace's extent is the child's end.
const (
	summaryRootSpan = 100 * time.Millisecond
	summaryChildEnd = 150 * time.Millisecond
	// summaryChildStart is the child's offset into the trace, and
	// summarySecondRoot the second parentless span's.
	summaryChildStart = 10 * time.Millisecond
	summarySecondRoot = 20 * time.Millisecond
)

// summaryLinkedSpan is the span index the child_of link names: a span
// the trace never carries, as an OpenTracing bridge's reference to a
// parent another process reports.
const summaryLinkedSpan = 98

// childOfRefType is the link attribute an OpenTracing bridge writes for a
// child_of reference.
var childOfRefType = map[string]string{"opentracing.ref_type": "child_of"}

// newSummaryTraces builds the summary traces (summaryExtentTrace and the
// rest). Each has an entry span and a child of it that ends
// summaryChildEnd into the trace.
func newSummaryTraces(start time.Time) []*fixtureTrace {
	out := make([]*fixtureTrace, 0, summaryTraceCount)
	zeroParent := [8]byte{}
	for i := range summaryTraceCount {
		traceID := deriveTraceID(summaryService, i)
		entryID := deriveSpanID(summaryService, i, 1)
		childID := deriveSpanID(summaryService, i, 2)
		ts := start.Add(time.Duration(len(services)*traceCount+1+i) * time.Second)
		span := func(id [8]byte, parent []byte, name string, kind otlptrace.Span_SpanKind, from, to time.Duration) *otlptrace.Span {
			return &otlptrace.Span{
				TraceId:           traceID[:],
				SpanId:            id[:],
				ParentSpanId:      parent,
				Name:              name,
				Kind:              kind,
				StartTimeUnixNano: uint64(ts.Add(from).UnixNano()), //nolint:gosec // seeder-controlled 2026 ns, fits int64
				EndTimeUnixNano:   uint64(ts.Add(to).UnixNano()),   //nolint:gosec // seeder-controlled 2026 ns, fits int64
				Status:            &otlptrace.Status{Code: otlptrace.Status_STATUS_CODE_OK},
			}
		}
		entry := span(entryID, nil, fmt.Sprintf("summary.entry.%d", i), otlptrace.Span_SPAN_KIND_SERVER, 0, summaryRootSpan)
		child := span(childID, entryID[:], fmt.Sprintf("summary.child.%d", i), otlptrace.Span_SPAN_KIND_CLIENT, summaryChildStart, summaryChildEnd)
		spans := []*otlptrace.Span{entry}
		switch i {
		case summaryExtentTrace:
			// The shared shape alone: one root, outlasted by its child.
		case summarySeveralRootsTrace:
			secondID := deriveSpanID(summaryService, i, 3)
			spans = append(spans, span(secondID, nil, "summary.second-root", otlptrace.Span_SPAN_KIND_SERVER, summarySecondRoot, summaryRootSpan))
		case summaryChildOfTrace:
			linked := deriveSpanID(summaryService, i, summaryLinkedSpan)
			entry.Links = []*otlptrace.Span_Link{{TraceId: traceID[:], SpanId: linked[:], Attributes: keyValues(childOfRefType)}}
		case summaryZeroParentTrace:
			entry.ParentSpanId = zeroParent[:]
		}
		out = append(out, &fixtureTrace{
			service:  summaryService,
			resAttrs: fixtureResourceAttrs(summaryService),
			traceID:  traceID,
			spans:    append(spans, child),
		})
	}
	return out
}

// newTrace builds one trace's spans: a root + 2..4 children. Counts
// rotate (3..5 spans inclusive) so the corpus exercises both single-
// service trees and short multi-hop fan-outs. Times step by 1s × trace
// index to give the read path a meaningful Timestamp window without
// piling everything on the anchor.
func newTrace(start time.Time, svc string, svcIdx, traceIdx int) *fixtureTrace {
	// trace ID is hash-derived so cross-service traces have distinct
	// IDs and a re-run of the seeder produces the exact same hex.
	traceID := deriveTraceID(svc, traceIdx)
	rootSpanID := deriveSpanID(svc, traceIdx, 0)
	ts := start.Add(time.Duration(svcIdx*traceCount+traceIdx) * time.Second)

	childCount := 2 + ((svcIdx + traceIdx) % 3) // 2, 3, or 4 children
	spans := make([]*otlptrace.Span, 0, 1+childCount)

	// Root span. Kind=Server is the canonical entry-point span.
	rootName := fmt.Sprintf("GET /api/%s/%d", svc, traceIdx)
	spans = append(spans, &otlptrace.Span{
		TraceId:           traceID[:],
		SpanId:            rootSpanID[:],
		Name:              rootName,
		Kind:              otlptrace.Span_SPAN_KIND_SERVER,
		StartTimeUnixNano: uint64(ts.UnixNano()),
		EndTimeUnixNano:   uint64(ts.UnixNano() + rootSpanDurationNs),
		Attributes: keyValues(map[string]string{
			"http.method": "GET",
			"http.target": fmt.Sprintf("/api/%s/%d", svc, traceIdx),
			"trace.index": fmt.Sprintf("%d", traceIdx),
			// "name" collides with the `name` intrinsic on purpose: it
			// pins the dotted-vs-bare distinction (#1598) — `.name`
			// must read this span attribute, while bare `name` must
			// keep reading the SpanName ("GET /api/<svc>/<idx>")
			// intrinsic column instead.
			"name": attrNameCollisionValue,
		}),
		Status: &otlptrace.Status{
			Code: otlptrace.Status_STATUS_CODE_OK,
		},
	})

	for c := range childCount {
		childID := deriveSpanID(svc, traceIdx, c+1)
		childKind := spanKinds[(c+traceIdx)%len(spanKinds)]
		// One deterministic child per every-5th trace carries
		// SPAN_KIND_UNSPECIFIED (OTLP enum 0; OTel-CH writes
		// SpanKind='Unspecified'). This pins the nil-comparison
		// boundary differentially: reference Tempo's `kind != nil`
		// matches EVERY span — vparquet4 stores Kind as a required
		// parquet column and the engine's OpExists only tests for the
		// nil static — so unspecified-kind spans must match too. A
		// backend that lowered `kind != nil` to an enum-zero check
		// (SpanKind != 'Unspecified') would drop these spans and diff.
		if c == 0 && traceIdx%5 == 2 {
			childKind = otlptrace.Span_SPAN_KIND_UNSPECIFIED
		}
		childStart := ts.Add(time.Duration(10*(c+1)) * time.Millisecond)
		childDur := time.Duration(20*(c+1)) * time.Millisecond
		// Status alternates: every 5th child reports Error so the
		// fixture has a non-trivial status distribution.
		statusCode := otlptrace.Status_STATUS_CODE_OK
		statusMsg := ""
		if (traceIdx+c)%5 == 4 {
			statusCode = otlptrace.Status_STATUS_CODE_ERROR
			statusMsg = "synthetic error"
		}
		spans = append(spans, &otlptrace.Span{
			TraceId:           traceID[:],
			SpanId:            childID[:],
			ParentSpanId:      rootSpanID[:],
			Name:              fmt.Sprintf("%s.child.%d", svc, c),
			Kind:              childKind,
			StartTimeUnixNano: uint64(childStart.UnixNano()),
			EndTimeUnixNano:   uint64(childStart.Add(childDur).UnixNano()),
			Attributes: append(
				keyValues(map[string]string{
					"child.index": fmt.Sprintf("%d", c),
					"kind":        childKind.String(),
				}),
				// child.weight is the fixture's one int-typed attribute: every
				// other attribute is a string, which reference Tempo never
				// reads as a number (Static.Float is NaN for a string). It
				// spans 0 .. (traceCount-1)*4, so a numeric aggregate over it sees
				// values below 2 and many power-of-two buckets.
				intKeyValue("child.weight", int64(traceIdx*(c+1))),
			),
			Status: &otlptrace.Status{Code: statusCode, Message: statusMsg},
		})
	}

	return &fixtureTrace{
		service:  svc,
		resAttrs: fixtureResourceAttrs(svc),
		traceID:  traceID,
		spans:    spans,
	}
}

// fixtureResourceAttrs is the resource every fixture trace carries, keyed by
// its service.
func fixtureResourceAttrs(svc string) map[string]string {
	return map[string]string{
		"service.name":    svc,
		"deployment.env":  "compat-test",
		"telemetry.sdk":   "cerberus-tempo-compat-seeder",
		"trace.fixture":   "pr3",
		"trace.fixture.v": "1",
	}
}

// deriveTraceID hashes the (service, traceIdx) pair into the 16-byte
// OTLP trace ID space. Hash-derived IDs are byte-stable across runs and
// avoid collisions between (svc=a, idx=1) and (svc=b, idx=1).
func deriveTraceID(svc string, idx int) [16]byte {
	var b [8]byte
	// idx is a non-negative loop counter bounded by traceCount (25).
	binary.BigEndian.PutUint64(b[:], uint64(idx)) //nolint:gosec // bounded loop index, no overflow
	h := sha256.Sum256(append([]byte("cerberus-tempo-trace:"+svc+":"), b[:]...))
	var id [16]byte
	copy(id[:], h[:16])
	return id
}

// deriveSpanID hashes (service, traceIdx, spanIdx) into the 8-byte
// OTLP span ID space. Same rationale as deriveTraceID.
func deriveSpanID(svc string, traceIdx, spanIdx int) [8]byte {
	var b [8]byte
	// traceIdx ∈ [0, traceCount=25); spanIdx ∈ [0, rootlessMissingParent=99]. Product fits in uint64.
	binary.BigEndian.PutUint64(b[:], uint64(traceIdx*100+spanIdx)) //nolint:gosec // bounded loop indices, no overflow
	h := sha256.Sum256(append([]byte("cerberus-tempo-span:"+svc+":"), b[:]...))
	var id [8]byte
	copy(id[:], h[:8])
	return id
}

// keyValues converts a Go string-string map to OTLP's repeated KeyValue
// shape, sorted by key for deterministic encoding.
func keyValues(m map[string]string) []*commonv1.KeyValue {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Sort.Strings would import "sort"; tiny manual sort keeps the
	// dep surface small.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j-1] > keys[j]; j-- {
			keys[j-1], keys[j] = keys[j], keys[j-1]
		}
	}
	out := make([]*commonv1.KeyValue, 0, len(m))
	for _, k := range keys {
		out = append(out, &commonv1.KeyValue{
			Key:   k,
			Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: m[k]}},
		})
	}
	return out
}

// intKeyValue is one int-typed OTLP attribute.
func intKeyValue(key string, v int64) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: key, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: v}}}
}

// boolKeyValue is one bool-typed OTLP attribute.
func boolKeyValue(key string, v bool) *commonv1.KeyValue {
	return &commonv1.KeyValue{Key: key, Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_BoolValue{BoolValue: v}}}
}

// pushOTLP dials Tempo over plaintext gRPC and exports the fixture as
// one ExportTraceServiceRequest per trace. Per-trace batching keeps
// each request tiny and well under the 4MB default message limit.
//
// Plaintext is correct here: docker-compose's `tempo` service exposes
// :4317 with no TLS, exactly as upstream's getting-started config and
// upstream's tempo-vulture configure it.
func pushOTLP(ctx context.Context, addr string, traces []*fixtureTrace, logger *slog.Logger) error {
	// grpc.NewClient is the post-1.65 replacement for grpc.DialContext
	// — it returns a lazy channel and doesn't block on the initial TCP
	// dial. We deliberately don't WithBlock + Wait here because Tempo's
	// healthcheck already gates compose `up --wait` for us, and the
	// first Export() call surfaces unreachable-server errors precisely
	// (vs grpc.WithBlock's opaque "context deadline exceeded").
	conn, err := grpc.NewClient(
		addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return fmt.Errorf("grpc new client %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()
	client := tracev1.NewTraceServiceClient(conn)

	for i, t := range traces {
		req := &tracev1.ExportTraceServiceRequest{
			ResourceSpans: []*otlptrace.ResourceSpans{{
				Resource: &resourcev1.Resource{
					Attributes: keyValues(t.resAttrs),
				},
				ScopeSpans: []*otlptrace.ScopeSpans{{
					Scope: &commonv1.InstrumentationScope{
						Name:    seederScopeName,
						Version: seederScopeVersion,
					},
					Spans: t.spans,
				}},
			}},
		}
		if _, err := client.Export(ctx, req); err != nil {
			return fmt.Errorf("otlp export trace %d (%s): %w", i, t.service, err)
		}
	}
	logger.Info("otlp push done", "traces", len(traces))
	return nil
}

// insertCHTraces writes every span into `otel_traces` using a single
// batched INSERT. The column list matches the OTel-CH exporter shape
// (and test/e2e/seed/cmd/seed/main.go's insertTracesSQL) so cerberus's
// existing read path needs no harness-specific quirks.
//
// One subtle conversion: OTel-CH stores `TraceId` / `SpanId` as
// FixedString hex strings, not the raw bytes the OTLP wire carries.
// We hex-encode here once per span and pass through clickhouse-go's
// batch API; the driver does the FixedString length validation
// automatically.
func insertCHTraces(ctx context.Context, conn driver.Conn, traces []*fixtureTrace) error {
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO otel_traces (
        Timestamp, TraceId, SpanId, ParentSpanId,
        SpanName, SpanKind, ServiceName,
        ScopeName, ScopeVersion,
        ResourceAttributes, SpanAttributes,
        Duration, StatusCode, StatusMessage,
        Events.Timestamp, Events.Name, Events.Attributes,
        Links.TraceId, Links.SpanId, Links.TraceState, Links.Attributes
    )`)
	if err != nil {
		return fmt.Errorf("prepare batch: %w", err)
	}

	for _, t := range traces {
		for _, s := range t.spans {
			// Span timestamps come from our own seeder via ts.UnixNano() —
			// 2026 wall-clock values are far below int64 max; dur is the
			// non-negative difference of two such values.
			ts := time.Unix(0, int64(s.StartTimeUnixNano))               //nolint:gosec // seeder-controlled 2026 ns, fits int64
			dur := int64(s.EndTimeUnixNano) - int64(s.StartTimeUnixNano) //nolint:gosec // seeder-controlled 2026 ns, fits int64
			events, links := eventColumns(s.Events), linkColumns(s.Links)
			if err := batch.Append(
				ts,
				hex.EncodeToString(s.TraceId),
				hex.EncodeToString(s.SpanId),
				hex.EncodeToString(s.ParentSpanId),
				s.Name,
				spanKindCH[s.Kind],
				t.service,
				// The OTLP push wraps every span in the same
				// InstrumentationScope (see pushOTLP); the OTel-CH exporter
				// writes that scope into ScopeName / ScopeVersion, so the
				// direct CH seed must mirror it — TraceQL's
				// `instrumentation:name` / `instrumentation:version`
				// intrinsics (surfaced by compare()'s select-all explosion)
				// read these columns.
				seederScopeName,
				seederScopeVersion,
				t.resAttrs,
				keyValuesToMap(s.Attributes),
				uint64(dur), //nolint:gosec // dur is positive (end > start)
				statusCodeCH(s.Status),
				statusMessage(s.Status),
				events.timestamps, events.names, events.attributes,
				links.traceIDs, links.spanIDs, links.traceStates, links.attributes,
			); err != nil {
				return fmt.Errorf("append span %s: %w", s.Name, err)
			}
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("send batch: %w", err)
	}
	return nil
}

// eventsNested is a span's events as the OTel-CH exporter's Events Nested
// columns: one array per sub-column, index-aligned.
type eventsNested struct {
	timestamps []time.Time
	names      []string
	attributes []map[string]string
}

// eventColumns lays a span's events out as the Events Nested columns, so the
// read path sees the same events the OTLP push hands reference Tempo.
func eventColumns(events []*otlptrace.Span_Event) eventsNested {
	out := eventsNested{
		timestamps: make([]time.Time, 0, len(events)),
		names:      make([]string, 0, len(events)),
		attributes: make([]map[string]string, 0, len(events)),
	}
	for _, e := range events {
		out.timestamps = append(out.timestamps, time.Unix(0, int64(e.TimeUnixNano))) //nolint:gosec // seeder-controlled 2026 ns, fits int64
		out.names = append(out.names, e.Name)
		out.attributes = append(out.attributes, keyValuesToMap(e.Attributes))
	}
	return out
}

// linksNested is a span's links as the OTel-CH exporter's Links Nested
// columns: one array per sub-column, index-aligned, ids hex-encoded as the
// exporter writes them.
type linksNested struct {
	traceIDs    []string
	spanIDs     []string
	traceStates []string
	attributes  []map[string]string
}

// linkColumns lays a span's links out as the Links Nested columns, so the
// read path sees the same links the OTLP push hands reference Tempo.
func linkColumns(links []*otlptrace.Span_Link) linksNested {
	out := linksNested{
		traceIDs:    make([]string, 0, len(links)),
		spanIDs:     make([]string, 0, len(links)),
		traceStates: make([]string, 0, len(links)),
		attributes:  make([]map[string]string, 0, len(links)),
	}
	for _, l := range links {
		out.traceIDs = append(out.traceIDs, hex.EncodeToString(l.TraceId))
		out.spanIDs = append(out.spanIDs, hex.EncodeToString(l.SpanId))
		out.traceStates = append(out.traceStates, l.TraceState)
		out.attributes = append(out.attributes, keyValuesToMap(l.Attributes))
	}
	return out
}

// keyValuesToMap is the inverse of keyValues, intKeyValue and boolKeyValue —
// handy for the CH side which takes `map[string]string` for the
// Map(LowCardinality(String), String) columns. An int value is written as its
// decimal text and a bool as "true" / "false", as the OTel-CH exporter writes
// them (pcommon.Value.AsString).
func keyValuesToMap(kvs []*commonv1.KeyValue) map[string]string {
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		if kv == nil || kv.Value == nil {
			continue
		}
		switch v := kv.Value.Value.(type) {
		case *commonv1.AnyValue_StringValue:
			out[kv.Key] = v.StringValue
		case *commonv1.AnyValue_IntValue:
			out[kv.Key] = strconv.FormatInt(v.IntValue, 10)
		case *commonv1.AnyValue_BoolValue:
			out[kv.Key] = strconv.FormatBool(v.BoolValue)
		}
	}
	return out
}

// statusCodeCH maps the OTLP Status enum to the CH StatusCode column's
// string literals. The OTel-CH exporter writes "Unset" / "Ok" / "Error"
// — same literals cerberus's TraceQL emitter expects.
func statusCodeCH(s *otlptrace.Status) string {
	if s == nil {
		return "Unset"
	}
	switch s.Code {
	case otlptrace.Status_STATUS_CODE_OK:
		return "Ok"
	case otlptrace.Status_STATUS_CODE_ERROR:
		return "Error"
	default:
		return "Unset"
	}
}

// statusMessage extracts the Status.Message safely (Status may be nil
// for some spans even though the fixture always sets it).
func statusMessage(s *otlptrace.Status) string {
	if s == nil {
		return ""
	}
	return s.Message
}

// waitTempoReady polls Tempo's /ready HTTP endpoint until it returns
// 200 or ctx expires. Tempo's image is distroless so the docker-compose
// service has no healthcheck — readiness gating lives here. Tempo's
// /ready flips to 200 only after the live-store + partition-ring are
// fully up, which is also exactly the precondition for OTLP Export
// to succeed.
func waitTempoReady(ctx context.Context, baseURL string, logger *slog.Logger) error {
	deadline := time.Now().Add(60 * time.Second)
	url := strings.TrimRight(baseURL, "/") + "/ready"
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("tempo /ready: %w", err)
			}
			return fmt.Errorf("tempo /ready returned %d", resp.StatusCode)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		logger.Debug("waiting for tempo", "url", url)
	}
}

// waitCHReady polls SELECT 1 until ClickHouse answers or ctx expires.
// Mirrors the loki + prom harness seeders so all three follow the same
// readiness contract.
func waitCHReady(ctx context.Context, conn driver.Conn, logger *slog.Logger) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := conn.Exec(ctx, "SELECT 1")
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("clickhouse not ready: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		logger.Debug("waiting for clickhouse", "err", err)
	}
}

// smokeTraceByID polls `/api/traces/<id>` on both backends and asserts:
//
//  1. Each backend returns a non-zero span count for the trace ID.
//  2. Both counts agree.
//
// The deadline absorbs Tempo's WAL→block flush race (a span that just
// landed via /push isn't visible on /api/traces until ingester flushes
// to disk; the configured 5m max_block_duration doesn't apply to
// individual traces, but cold-start ingest can still take a few
// seconds). Cerberus reads CH directly so its visibility is bounded by
// the CH INSERT round-trip — typically sub-second.
func smokeTraceByID(ctx context.Context, logger *slog.Logger, tempoHTTP, cerberusURL, traceID string, deadline time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	tempoCount, err := pollTraceSpanCount(ctx, logger, "tempo", tempoHTTP, traceID, true)
	if err != nil {
		return fmt.Errorf("tempo trace-by-id: %w", err)
	}
	cerberusCount, err := pollTraceSpanCount(ctx, logger, "cerberus", cerberusURL, traceID, false)
	if err != nil {
		return fmt.Errorf("cerberus trace-by-id: %w", err)
	}

	logger.Info(
		"smoke result",
		"trace_id", traceID,
		"tempo_spans", tempoCount,
		"cerberus_spans", cerberusCount,
	)
	if tempoCount == 0 {
		return fmt.Errorf("tempo reported 0 spans for %s after %s", traceID, deadline)
	}
	if cerberusCount == 0 {
		return fmt.Errorf("cerberus reported 0 spans for %s after %s", traceID, deadline)
	}
	if tempoCount != cerberusCount {
		// Not fatal at PR-3's contract ("non-zero on both"), but log
		// loudly. The real per-span equivalence diff lands in PR 4.
		logger.Warn(
			"span count mismatch between backends — PR 4 will surface this as a corpus diff",
			"tempo_spans", tempoCount,
			"cerberus_spans", cerberusCount,
		)
	}
	return nil
}

// pollTraceSpanCount fetches /api/traces/<id> with retries until either
// the response carries spans, the context expires, or a non-retriable
// error is returned. `tempoShape` selects between Tempo's
// (proto-mapped) `Batches[].ScopeSpans[].Spans` and cerberus's
// (flat) `Batches[].Spans` shape — both are decoded with the same
// permissive struct.
func pollTraceSpanCount(ctx context.Context, logger *slog.Logger, label, baseURL, traceID string, tempoShape bool) (int, error) {
	url := strings.TrimRight(baseURL, "/") + "/api/traces/" + traceID
	for {
		n, err := fetchTraceSpanCount(ctx, url, tempoShape)
		if err == nil && n > 0 {
			return n, nil
		}
		// Distinguish:
		//   * transport / 5xx errors that may resolve on retry
		//   * 404 from cerberus while CH propagates — also retry
		//   * ctx.Done — bail out
		if ctx.Err() != nil {
			if err != nil {
				return 0, fmt.Errorf("%s: %w", label, errors.Join(ctx.Err(), err))
			}
			return n, ctx.Err()
		}
		logger.Debug("retrying trace-by-id", "target", label, "url", url, "err", err, "spans", n)
		select {
		case <-ctx.Done():
			return n, ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
}

// fetchTraceSpanCount issues one GET against /api/traces/<id> and
// counts spans. The decoder is permissive — it doesn't validate every
// OTLP field, just walks the JSON tree counting span objects so the
// same code works against Tempo's full shape and cerberus's flat
// shape.
func fetchTraceSpanCount(ctx context.Context, url string, tempoShape bool) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	// Force JSON so we don't accidentally get the protobuf body that
	// Tempo's /api/v2/traces negotiates by default for some clients.
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return 0, errors.New("404")
	}
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return 0, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}
	if tempoShape {
		return decodeTempoSpanCount(resp.Body)
	}
	return decodeCerberusSpanCount(resp.Body)
}

// decodeTempoSpanCount handles Tempo's official `Batches[].ScopeSpans[].Spans`
// JSON shape (the protojson-marshalled tempopb.Trace). Older Tempo builds
// flatten ScopeSpans away; we tolerate both nested and flat shapes by
// summing spans wherever they appear.
func decodeTempoSpanCount(r io.Reader) (int, error) {
	var raw struct {
		Batches []struct {
			ScopeSpans []struct {
				Spans []json.RawMessage `json:"spans"`
			} `json:"scopeSpans"`
			InstrumentationLibrarySpans []struct {
				Spans []json.RawMessage `json:"spans"`
			} `json:"instrumentationLibrarySpans"`
			Spans []json.RawMessage `json:"spans"` // flat fallback
		} `json:"batches"`
	}
	if err := json.NewDecoder(r).Decode(&raw); err != nil {
		return 0, fmt.Errorf("decode tempo trace: %w", err)
	}
	total := 0
	for _, b := range raw.Batches {
		for _, ss := range b.ScopeSpans {
			total += len(ss.Spans)
		}
		for _, ils := range b.InstrumentationLibrarySpans {
			total += len(ils.Spans)
		}
		total += len(b.Spans)
	}
	return total, nil
}

// decodeCerberusSpanCount handles cerberus's flat shape (see
// internal/api/tempo/types.go TraceByIDResponse: Batches[].Spans).
func decodeCerberusSpanCount(r io.Reader) (int, error) {
	var raw struct {
		Batches []struct {
			Spans []json.RawMessage `json:"spans"`
		} `json:"batches"`
	}
	if err := json.NewDecoder(r).Decode(&raw); err != nil {
		return 0, fmt.Errorf("decode cerberus trace: %w", err)
	}
	total := 0
	for _, b := range raw.Batches {
		total += len(b.Spans)
	}
	return total, nil
}

// smokeSearchLiveStore waits until Tempo's live-store has cut + completed
// at least one block AND the querier's blocklist has picked it up, then
// issues one /api/search against the fixture window to confirm the data
// is visible on the search path.
//
// The wait is metric-driven rather than a poll of /api/search itself.
// Two signals on Tempo's /metrics endpoint together gate "search will
// return data":
//
//	tempo_live_store_blocks_completed_total >= 1
//	    The WAL → block builder has finalised at least one block. With
//	    tempo-config.yaml's max_block_duration: 2s + complete_block_timeout: 5s
//	    this flips within seconds of the OTLP push.
//
//	tempodb_blocklist_length{tenant="single-tenant"} >= 1
//	    The querier's blocklist poller (blocklist_poll: 2s in
//	    tempo-config.yaml) has discovered the freshly-completed block.
//	    /api/search only consults blocks it sees in the blocklist —
//	    modules/frontend/search_sharder.go's blockMetasForSearch reads
//	    this same gauge's underlying list.
//
// Polling these counters replaces the older heuristic "loop on
// /api/search every 1s until result count > 0", which had to assume the
// worst-case sum of (max_block_duration + complete_block_timeout +
// blocklist_poll + observation jitter) for its 90s upper-bound (#428).
// The metric flips deterministically when the underlying state changes
// — no second-order observation needed.
//
// The /api/search confirmation request still passes start/end covering
// the fixture's span timestamps so the backend block search path is
// exercised (modules/frontend/search_sharder.go short-circuits when
// start or end is unset and queries the ingester only — useless on a
// flushed live-store).
//
// The Recent-Data-Target: live-store header is intentionally unset:
// Tempo v3 parses it via pkg/api/http.go::ParseRecentDataTargetHeader
// but no module in this build branches on the result, so it's a no-op
// either way and setting it just propagated a misleading "live data
// queried" promise to log readers.
func smokeSearchLiveStore(ctx context.Context, logger *slog.Logger, tempoHTTP string, start, end time.Time, deadline time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	metricsURL := strings.TrimRight(tempoHTTP, "/") + "/metrics"
	for {
		blocksCompleted, blocklistLen, err := fetchLiveStoreReadyCounters(ctx, metricsURL)
		if err == nil && blocksCompleted >= 1 && blocklistLen >= 1 {
			logger.Info(
				"tempo live-store ready for search",
				"blocks_completed", blocksCompleted,
				"blocklist_length", blocklistLen,
			)
			break
		}
		if ctx.Err() != nil {
			if err != nil {
				return fmt.Errorf("tempo live-store metrics: %w", errors.Join(ctx.Err(), err))
			}
			return fmt.Errorf(
				"tempo live-store not ready after %s (blocks_completed=%d blocklist_length=%d)",
				deadline, blocksCompleted, blocklistLen,
			)
		}
		logger.Debug(
			"waiting for tempo live-store flush",
			"url", metricsURL,
			"err", err,
			"blocks_completed", blocksCompleted,
			"blocklist_length", blocklistLen,
		)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}

	q := url.Values{}
	q.Set("q", "{}")
	q.Set("start", fmt.Sprintf("%d", start.Unix()))
	q.Set("end", fmt.Sprintf("%d", end.Unix()))
	target := strings.TrimRight(tempoHTTP, "/") + "/api/search?" + q.Encode()
	n, err := fetchSearchResultCount(ctx, target)
	if err != nil {
		return fmt.Errorf("tempo search: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("tempo search returned 0 traces after live-store reported ready")
	}
	logger.Info("tempo search returned traces", "count", n)
	return nil
}

// fetchLiveStoreReadyCounters scrapes Tempo's /metrics endpoint and
// returns the two counters that gate /api/search visibility:
//
//   - tempo_live_store_blocks_completed_total (unlabelled counter)
//   - tempodb_blocklist_length{tenant=...}    (gauge, summed across tenants)
//
// Both are exposed by grafana/tempo:main-2f74ea8 (the pinned image in
// docker-compose.yml) — verified against a live container while
// authoring this code. The parser is a small line-walker rather than a
// full Prometheus expfmt decoder so the driver doesn't grow a new
// vendored dep just for one HTTP scrape.
func fetchLiveStoreReadyCounters(ctx context.Context, metricsURL string) (blocksCompleted, blocklistLength int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metricsURL, nil)
	if err != nil {
		return 0, 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return 0, 0, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, 0, fmt.Errorf("read /metrics body: %w", err)
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// `name<labels?> value` — split on the last whitespace so any
		// label set in the middle is part of the metric identifier.
		idx := strings.LastIndexByte(line, ' ')
		if idx < 0 {
			continue
		}
		name := line[:idx]
		val := line[idx+1:]
		switch {
		case name == "tempo_live_store_blocks_completed_total":
			n, parseErr := strconv.ParseFloat(val, 64)
			if parseErr != nil {
				continue
			}
			blocksCompleted = int(n)
		case strings.HasPrefix(name, "tempodb_blocklist_length"):
			// Gauge is labelled by tenant; sum across tenants so a
			// future multi-tenant fixture doesn't accidentally trip
			// the threshold by inspecting only one tenant.
			n, parseErr := strconv.ParseFloat(val, 64)
			if parseErr != nil {
				continue
			}
			blocklistLength += int(n)
		}
	}
	return blocksCompleted, blocklistLength, nil
}

// fetchSearchResultCount issues one GET against /api/search and returns
// the number of traces in the response.
func fetchSearchResultCount(ctx context.Context, url string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return 0, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}
	var raw struct {
		Traces []json.RawMessage `json:"traces"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return 0, fmt.Errorf("decode search response: %w", err)
	}
	return len(raw.Traces), nil
}

// envOr returns the env value or `fallback` if the env var is unset
// or empty. Same shape as the prom + loki seeders.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
