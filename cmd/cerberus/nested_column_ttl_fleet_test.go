package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/config"
)

var (
	fixedNestedTTLBuild   = chopt.Version{Major: 26, Minor: 8, Patch: 55, Build: 16}
	unfixedNestedTTLBuild = chopt.Version{Major: 26, Minor: 8, Patch: 40, Build: 7}
)

// markerFleet is a fleet func that reports one recognisable fleet and counts
// its calls.
func markerFleet(calls *int) func(context.Context) chopt.Fleet {
	return func(context.Context) chopt.Fleet {
		*calls++
		return chopt.Fleet{Versions: []chopt.Version{unfixedNestedTTLBuild}, Complete: true}
	}
}

// TestSchemaApplyConfig_CarriesTheFleet pins the apply's wiring: the DDL
// config the auto-create hook applies judges the traces Events/Links column
// TTL against the fleet it was given. Without it every fleet reads as
// unknown, and the apply removes the TTL and refuses the knob everywhere.
func TestSchemaApplyConfig_CarriesTheFleet(t *testing.T) {
	t.Parallel()
	var calls int
	applyCfg, err := schemaApplyConfig(config.Config{}, markerFleet(&calls))
	if err != nil {
		t.Fatalf("schemaApplyConfig: %v", err)
	}
	if applyCfg.Fleet == nil {
		t.Fatal("schema apply config carries no fleet; the column TTL guard would judge every fleet unknown")
	}
	if got := applyCfg.Fleet(context.Background()); calls != 1 || !slices.Equal(got.Versions, []chopt.Version{unfixedNestedTTLBuild}) {
		t.Fatalf("schema apply fleet = %+v after %d calls; want the given fleet", got, calls)
	}
}

// TestPreflightRequirements_CarriesTheFleetWhenTheTTLIsSet pins the boot
// check's wiring: with the TTL requested the requirements carry the fleet,
// so a fleet holding an unfixed build fails boot; with the knob at zero the
// fleet is never read, so no reading it costs reaches that deployment.
func TestPreflightRequirements_CarriesTheFleetWhenTheTTLIsSet(t *testing.T) {
	t.Parallel()
	cfg := config.Config{AutoCreateSchema: true}
	cfg.SchemaProvisioning.TracesEventsLinksTTL = time.Hour
	var calls int
	req := preflightRequirements(context.Background(), cfg, markerFleet(&calls))
	if calls != 1 || !slices.Equal(req.Fleet.Versions, []chopt.Version{unfixedNestedTTLBuild}) || !req.Fleet.Complete {
		t.Fatalf("requirements fleet = %+v after %d calls; want the given fleet", req.Fleet, calls)
	}

	cfg.SchemaProvisioning.TracesEventsLinksTTL = 0
	calls = 0
	req = preflightRequirements(context.Background(), cfg, markerFleet(&calls))
	if calls != 0 || req.Fleet.Versions != nil {
		t.Fatalf("knob at zero: the fleet was read %d times (%+v); want none", calls, req.Fleet)
	}
}

// TestNestedColumnTTLFleet pins which fleet the column TTL verdict judges.
// Only a Replicated database with no CERBERUS_SCHEMA_CLUSTER adds its own
// replicas to the fleet in force, since the fleet probe does not enumerate
// them; a failed read of them leaves the fleet incomplete. Every other
// deployment judges the fleet in force and issues no read.
func TestNestedColumnTTLFleet(t *testing.T) {
	t.Parallel()
	base := chopt.Fleet{Versions: []chopt.Version{fixedNestedTTLBuild}, Complete: true}
	cases := []struct {
		name         string
		replicated   bool
		cluster      string
		base         chopt.Fleet
		replicas     []chopt.Version
		replicaErr   error
		wantRead     bool
		wantVersions []chopt.Version
		wantComplete bool
	}{
		{"single node", false, "", base, nil, nil, false, base.Versions, true},
		{"cluster", false, "c1", base, nil, nil, false, base.Versions, true},
		{"Replicated database under a cluster", true, "c1", base, nil, nil, false, base.Versions, true},
		{
			"Replicated database alone", true, "", base,
			[]chopt.Version{unfixedNestedTTLBuild},
			nil, true,
			[]chopt.Version{fixedNestedTTLBuild, unfixedNestedTTLBuild},
			true,
		},
		{
			"Replicated database alone, read refused", true, "", base, nil, errors.New("code 497: ACCESS_DENIED"), true,
			base.Versions, false,
		},
		{
			"Replicated database alone, incomplete probe", true, "",
			chopt.Fleet{Versions: base.Versions},
			[]chopt.Version{fixedNestedTTLBuild},
			nil, true,
			[]chopt.Version{fixedNestedTTLBuild, fixedNestedTTLBuild},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var cfg config.Config
			cfg.ClickHouse.Database = "otel"
			cfg.SchemaProvisioning.DatabaseReplicated = tc.replicated
			cfg.SchemaProvisioning.Cluster = tc.cluster
			var readFor []string
			read := func(_ context.Context, database string) ([]chopt.Version, error) {
				readFor = append(readFor, database)
				return tc.replicas, tc.replicaErr
			}
			got := nestedColumnTTLFleet(quietLogger(), cfg, func() chopt.Fleet { return tc.base }, read)(context.Background())
			if wantReads := map[bool][]string{true: {"otel"}, false: nil}[tc.wantRead]; !slices.Equal(readFor, wantReads) {
				t.Errorf("replica reads = %q; want %q", readFor, wantReads)
			}
			if !slices.Equal(got.Versions, tc.wantVersions) || got.Complete != tc.wantComplete {
				t.Errorf("fleet = %+v; want builds %v, complete %v", got, tc.wantVersions, tc.wantComplete)
			}
		})
	}
}

// TestNestedColumnTTLFleets_ReadsTheReplicas pins the boot composition: both
// fleets run() hands the apply and the requirements check add the Replicated
// database's replica read to the fleet in force. The read here goes to an
// address nothing listens on, so a fleet that reads the replicas comes back
// incomplete over a complete fleet in force; one that skips the read comes
// back complete.
func TestNestedColumnTTLFleets_ReadsTheReplicas(t *testing.T) {
	t.Parallel()
	const refusedAddr = "127.0.0.1:1"
	var cfg config.Config
	cfg.ClickHouse = chclient.Config{Addr: refusedAddr, Database: "otel", DialTimeout: time.Second}
	cfg.SchemaProvisioning.DatabaseReplicated = true
	live := newCHOptLive(chOptResolution{FleetBuilds: []chopt.Version{fixedNestedTTLBuild}})
	if !live.fleet().Complete {
		t.Fatalf("fleet in force = %+v; want complete", live.fleet())
	}
	apply, preflight := nestedColumnTTLFleets(quietLogger(), cfg, live)
	for name, fleet := range map[string]func(context.Context) chopt.Fleet{"apply": apply, "preflight": preflight} {
		got := fleet(t.Context())
		if got.Complete || !slices.Equal(got.Versions, []chopt.Version{fixedNestedTTLBuild}) {
			t.Errorf("%s fleet = %+v; want the fleet in force, incomplete because the replica read failed", name, got)
		}
	}
}

// TestNestedColumnTTLFleet_WarnsOncePerDistinctFailure pins the warning's
// rate limit: a failure repeated on every apply retry is logged once, a
// different failure is logged again, and a success re-arms the warning.
func TestNestedColumnTTLFleet_WarnsOncePerDistinctFailure(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	cfg.ClickHouse.Database = "otel"
	cfg.SchemaProvisioning.DatabaseReplicated = true
	denied, missing := errors.New("code 497: ACCESS_DENIED"), errors.New("code 701: CLUSTER_DOESNT_EXIST")
	results := []error{denied, denied, denied, missing, missing, nil, missing}
	const wantWarnings = 3
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	next := 0
	read := func(context.Context, string) ([]chopt.Version, error) {
		err := results[next]
		next++
		return nil, err
	}
	fleet := nestedColumnTTLFleet(logger, cfg, func() chopt.Fleet { return chopt.Fleet{Complete: true} }, read)
	for range results {
		fleet(t.Context())
	}
	if got := strings.Count(buf.String(), replicaReadGrants); got != wantWarnings {
		t.Errorf("warnings = %d; want %d (denied, missing, then missing again after a success):\n%s", got, wantWarnings, buf.String())
	}
}
