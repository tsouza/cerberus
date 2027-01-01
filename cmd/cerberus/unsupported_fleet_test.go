package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/config"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// Builds of a fleet that mixes a supported node with two nodes on a line
// below chopt.MinSupportedVersion.
var (
	unsupportedFleetBuild = chopt.Version{Major: 25, Minor: 8, Patch: 16, Build: 32}
	supportedFleetBuild   = chopt.Version{Major: 26, Minor: 8, Patch: 36, Build: 3}
	floorFleetBuild       = chopt.Version{Major: chopt.MinSupportedMajor, Minor: chopt.MinSupportedMinor, Patch: 17, Build: 56}
)

// unsupportedNodesMetric is the gauge reportUnsupportedFleet records.
const unsupportedNodesMetric = "cerberus_clickhouse_unsupported_nodes"

// syncBuffer is a bytes.Buffer safe for the re-probe goroutine to log into
// while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// unsupportedWarnings decodes every JSON log line in logs that warns of a
// server below the minimum supported version.
func unsupportedWarnings(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.Lines(logs) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if msg, _ := rec["msg"].(string); rec["level"] == "WARN" && strings.Contains(msg, "below the minimum supported version") {
			out = append(out, rec)
		}
	}
	return out
}

// unsupportedNodesGauge collects reader and returns the gauge's value, with
// ok=false when no value was recorded.
func unsupportedNodesGauge(t *testing.T, reader *sdkmetric.ManualReader) (int64, bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != unsupportedNodesMetric {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			if !ok || len(g.DataPoints) != 1 {
				t.Fatalf("%s: want one int64 gauge point, got %#v", unsupportedNodesMetric, m.Data)
			}
			return g.DataPoints[0].Value, true
		}
	}
	return 0, false
}

// installManualReader installs a MeterProvider whose metrics the test
// collects, and restores the no-op provider when it ends.
func installManualReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	telemetry.Install(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { telemetry.Install(nil) })
	return reader
}

// bootResolution runs the boot resolution against fleet under the auto
// selection with a JSON logger writing to logs. requirementsCheck is
// CERBERUS_REQUIREMENTS_CHECK.
func bootResolution(t *testing.T, fleet chclient.FleetVersions, logs *syncBuffer, requirementsCheck bool) (chOptResolution, config.Config, error) {
	t.Helper()
	cfg := config.Config{RequirementsCheck: requirementsCheck, CHOptimizations: chopt.SelectionAuto, CHOptimizationsMode: chopt.Permissive, Schema: schema.DefaultOTelMetrics()}
	cfg.ClickHouse.Addr = unreachableAddr(t)
	cfg.ClickHouse.DialTimeout = 100 * time.Millisecond
	client, err := chclient.New(chclient.Config{Addr: cfg.ClickHouse.Addr, Database: "otel"})
	if err != nil {
		t.Fatalf("chclient.New: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	bootCfg := cfg
	res, err := resolveCHOptimizations(context.Background(), logger, client, &bootCfg, func(context.Context) chclient.FleetVersions { return fleet })
	return res, cfg, err
}

// TestBoot_UnsupportedServerRefuses pins boot's verdict on a fleet holding any
// server below the minimum supported version: it fails, and the error names
// the minimum, every old build and the address each was read at, and no
// supported server. The last supported line starts.
func TestBoot_UnsupportedServerRefuses(t *testing.T) {
	const oldAddr, newAddr = "ch-old:9000", "ch-new:9000"
	lastUnsupported := chopt.Version{Major: chopt.MinSupportedMajor, Minor: chopt.MinSupportedMinor - 1, Patch: 99, Build: 1}
	vendor, ok := chopt.ParseVersion("25.8.16.10002.altinitystable")
	if !ok || !vendor.Vendor {
		t.Fatalf("premise: a vendor version string parses as one, got %+v, %v", vendor, ok)
	}
	for _, tc := range []struct {
		name  string
		fleet chclient.FleetVersions
		want  []string
	}{
		{"the only server", chclient.FleetVersions{
			Versions: []chopt.Version{unsupportedFleetBuild}, Complete: true,
			Addrs: map[chopt.Version][]string{unsupportedFleetBuild: {oldAddr}},
		}, []string{unsupportedFleetBuild.String(), oldAddr}},
		{"one line below the minimum", chclient.FleetVersions{
			Versions: []chopt.Version{lastUnsupported}, Complete: true,
			Addrs: map[chopt.Version][]string{lastUnsupported: {oldAddr}},
		}, []string{lastUnsupported.String(), oldAddr}},
		{"one of a mixed fleet", chclient.FleetVersions{
			Versions: []chopt.Version{unsupportedFleetBuild, supportedFleetBuild, supportedFleetBuild}, Complete: true,
			Addrs: map[chopt.Version][]string{unsupportedFleetBuild: {oldAddr}, supportedFleetBuild: {newAddr}},
		}, []string{unsupportedFleetBuild.String(), oldAddr}},
		{"in a pass that missed another server", chclient.FleetVersions{
			Versions: []chopt.Version{unsupportedFleetBuild},
			Addrs:    map[chopt.Version][]string{unsupportedFleetBuild: {oldAddr}},
		}, []string{unsupportedFleetBuild.String(), oldAddr}},
		{"a vendor build", chclient.FleetVersions{
			Versions: []chopt.Version{vendor}, Complete: true,
			Addrs: map[chopt.Version][]string{vendor: {oldAddr}},
		}, []string{vendor.String(), oldAddr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs syncBuffer
			_, _, err := bootResolution(t, tc.fleet, &logs, true)
			if err == nil {
				t.Fatal("boot started against a server below the minimum supported version")
			}
			for _, want := range append(tc.want, "minimum supported version "+chopt.MinSupportedVersion().String()) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
			for _, supported := range []string{newAddr, supportedFleetBuild.String()} {
				if strings.Contains(err.Error(), supported) {
					t.Errorf("error %q blames the supported server %q", err, supported)
				}
			}
		})
	}
}

// TestBoot_UnreadFleetStarts pins that a boot pass that read no server refuses
// nothing: cerberus starts on the fallback version and re-probes.
func TestBoot_UnreadFleetStarts(t *testing.T) {
	var logs syncBuffer
	res, _, err := bootResolution(t, chclient.FleetVersions{}, &logs, true)
	if err != nil {
		t.Fatalf("an unreachable fleet must not fail boot: %v", err)
	}
	if !res.VersionFallback || res.ResolvedVersion != probeFallbackVersion {
		t.Errorf("boot resolved against %s (fallback %v); want the fallback %s", res.ResolvedVersion, res.VersionFallback, probeFallbackVersion)
	}
}

// TestBoot_RequirementsCheckOffWarnsOnUnsupportedServer pins that
// CERBERUS_REQUIREMENTS_CHECK=false, which turns every boot gate off, starts
// against an old server: it warns once per build, counts the nodes on the
// gauge and in /info, and resolves against the oldest node.
func TestBoot_RequirementsCheckOffWarnsOnUnsupportedServer(t *testing.T) {
	reader := installManualReader(t)
	fleet := chclient.FleetVersions{
		Versions: []chopt.Version{supportedFleetBuild, unsupportedFleetBuild, unsupportedFleetBuild},
		Addrs:    map[chopt.Version][]string{unsupportedFleetBuild: {"ch-a:9000", "ch-b:9000"}},
		Complete: true,
	}
	var logs syncBuffer
	res, _, err := bootResolution(t, fleet, &logs, false)
	if err != nil {
		t.Fatalf("boot with the requirements check off: %v", err)
	}
	if res.VersionFallback || res.ResolvedVersion != unsupportedFleetBuild {
		t.Errorf("boot resolved against %s (fallback %v); want the oldest node, %s", res.ResolvedVersion, res.VersionFallback, unsupportedFleetBuild)
	}
	warns := unsupportedWarnings(t, logs.String())
	if len(warns) != 1 {
		t.Fatalf("want one unsupported-version WARN for the one unsupported build, got %d:\n%s", len(warns), logs.String())
	}
	w := warns[0]
	if w["server_version"] != unsupportedFleetBuild.String() || w["minimum_supported_version"] != chopt.MinSupportedVersion().String() ||
		w["nodes"] != float64(2) || w["addresses"] != "ch-a:9000,ch-b:9000" {
		t.Errorf("warning attributes = %v; want server_version %s, the minimum, nodes 2 and both addresses", w, unsupportedFleetBuild)
	}
	if got, ok := unsupportedNodesGauge(t, reader); !ok || got != 2 {
		t.Errorf("%s = %d (recorded %v); want 2", unsupportedNodesMetric, got, ok)
	}
	state := newCHOptLive(res).infoState()
	if state.UnsupportedNodes != 2 || state.MinimumSupportedVersion != chopt.MinSupportedVersion().String() {
		t.Errorf("/info state reports %d unsupported nodes below %q; want 2 below the minimum", state.UnsupportedNodes, state.MinimumSupportedVersion)
	}
}

// TestBoot_SupportedFleetDoesNotWarn pins the other side: a fleet whose oldest
// node is on the minimum supported line logs no unsupported-version WARN and
// records a zero gauge.
func TestBoot_SupportedFleetDoesNotWarn(t *testing.T) {
	reader := installManualReader(t)
	fleet := chclient.FleetVersions{Versions: []chopt.Version{supportedFleetBuild, floorFleetBuild}, Complete: true}
	var logs syncBuffer
	res, _, err := bootResolution(t, fleet, &logs, true)
	if err != nil {
		t.Fatalf("boot against a fleet at or above 26.3: %v", err)
	}

	if warns := unsupportedWarnings(t, logs.String()); len(warns) != 0 {
		t.Errorf("a fleet at or above 26.3 must not warn, got %v", warns)
	}
	if got, ok := unsupportedNodesGauge(t, reader); !ok || got != 0 {
		t.Errorf("%s = %d (recorded %v); want a recorded 0", unsupportedNodesMetric, got, ok)
	}
	if res.UnsupportedNodes != 0 {
		t.Errorf("resolution reports %d unsupported nodes; want 0", res.UnsupportedNodes)
	}
}

// TestReprobe_UnsupportedNodeJoinsWarns pins the re-probe: a node below the
// minimum supported version joining a supported fleet after boot, or replacing
// one of its servers, never stops the running process: it is warned of,
// counted on the gauge and in the live resolution /info reads.
func TestReprobe_UnsupportedNodeJoinsWarns(t *testing.T) {
	reader := installManualReader(t)
	var bootLogs syncBuffer
	boot, cfg, err := bootResolution(t, chclient.FleetVersions{Versions: []chopt.Version{supportedFleetBuild}, Complete: true}, &bootLogs, true)
	if err != nil {
		t.Fatalf("boot against a supported fleet: %v", err)
	}
	if boot.UnsupportedNodes != 0 {
		t.Fatalf("premise: the supported boot fleet reports %d unsupported nodes", boot.UnsupportedNodes)
	}

	live := newCHOptLive(boot)
	joined := chclient.FleetVersions{Versions: []chopt.Version{supportedFleetBuild, unsupportedFleetBuild}, Complete: true}
	probe := func(context.Context) chclient.FleetVersions { return joined }
	var logs syncBuffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		reprobeCHOptimizations(ctx, slog.New(slog.NewJSONHandler(&logs, nil)), cfg, live, chOptConsumers{}, testReprobeTiming, nil, "", probe)
	}()
	deadline := time.Now().Add(20 * time.Second)
	for live.get().UnsupportedNodes != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the live resolution never counted the unsupported node that joined")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	if got := live.get().ResolvedVersion; got != unsupportedFleetBuild {
		t.Errorf("re-probe resolved against %s; want the oldest node, %s, as for any fleet", got, unsupportedFleetBuild)
	}
	warns := unsupportedWarnings(t, logs.String())
	if len(warns) == 0 {
		t.Fatalf("the re-probe logged no unsupported-version WARN:\n%s", logs.String())
	}
	if w := warns[0]; w["server_version"] != unsupportedFleetBuild.String() || w["nodes"] != float64(1) {
		t.Errorf("warning attributes = %v; want server_version %s, nodes 1", w, unsupportedFleetBuild)
	}
	if got, ok := unsupportedNodesGauge(t, reader); !ok || got != 1 {
		t.Errorf("%s = %d (recorded %v); want 1", unsupportedNodesMetric, got, ok)
	}
}

// TestSchemaApply_UnsupportedServerIsWrittenNothing pins that the version is
// judged before every schema apply, the background retry's included: a server
// below the minimum supported version that appears after boot receives no
// statement and the schema stays pending, until the server is upgraded.
func TestSchemaApply_UnsupportedServerIsWrittenNothing(t *testing.T) {
	const addr = "ch-old:9000"
	old := chclient.FleetVersions{
		Versions: []chopt.Version{unsupportedFleetBuild}, Complete: true,
		Addrs: map[chopt.Version][]string{unsupportedFleetBuild: {addr}},
	}
	supported := chclient.FleetVersions{Versions: []chopt.Version{supportedFleetBuild}, Complete: true}
	for _, tc := range []struct {
		name              string
		fleet             chclient.FleetVersions
		requirementsCheck bool
		wantWritten       bool
	}{
		{"unsupported", old, true, false},
		{"no version read", chclient.FleetVersions{}, true, false},
		{"supported", supported, true, true},
		{"unsupported with the requirements check off", old, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var statements atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				statements.Add(1)
				http.Error(w, "refused", http.StatusInternalServerError)
			}))
			defer server.Close()
			cfg, err := config.FromEnv()
			if err != nil {
				t.Fatalf("config.FromEnv: %v", err)
			}
			cfg.RequirementsCheck, cfg.AutoCreateSchema, cfg.AutoCreateDatabase = tc.requirementsCheck, true, true
			cfg.ClickHouse.Addr, cfg.ClickHouse.Addrs = strings.TrimPrefix(server.URL, "http://"), nil
			cfg.ClickHouse.Protocol = clickhouse.HTTP
			client, err := chclient.New(cfg.ClickHouse)
			if err != nil {
				t.Fatalf("chclient.New: %v", err)
			}
			defer func() { _ = client.Close() }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var logs syncBuffer
			ready, _, err := startSchemaApply(ctx, slog.New(slog.NewJSONHandler(&logs, nil)), client, cfg,
				func(context.Context) chopt.Fleet { return chopt.Fleet{} },
				func(context.Context) chclient.FleetVersions { return tc.fleet })
			if err != nil {
				t.Fatalf("startSchemaApply: %v", err)
			}
			if ready() {
				t.Error("the schema reads ready though no apply succeeded")
			}
			if got := statements.Load() > 0; got != tc.wantWritten {
				t.Errorf("the server received %d statements, want any: %v", statements.Load(), tc.wantWritten)
			}
			if tc.name == "unsupported" && !strings.Contains(logs.String(), addr) {
				t.Errorf("the log does not name the refused server %s: %s", addr, logs.String())
			}
		})
	}
}
