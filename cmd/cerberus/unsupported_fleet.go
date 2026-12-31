package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/config"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// reportUnsupportedFleet reads one fleet probe pass for servers below the
// minimum supported ClickHouse version. It records how many nodes fleet holds
// below it on cerberus_clickhouse_unsupported_nodes, logs one WARN per
// unsupported build naming that build, the minimum and the node count, and
// returns the count with ok=true. A pass that holds no node records and logs
// nothing and returns ok=false, so the count in force stays.
//
// It decides nothing else. Boot refuses such a fleet
// (refuseUnsupportedFleet); a running cerberus keeps serving, and its
// optimization set still resolves against the fleet's oldest build.
func reportUnsupportedFleet(ctx context.Context, logger *slog.Logger, fleet chclient.FleetVersions) (int, bool) {
	if len(fleet.Versions) == 0 {
		return 0, false
	}
	builds, perBuild := unsupportedBuilds(fleet)
	total := 0
	for _, n := range perBuild {
		total += n
	}
	telemetry.RecordClickHouseUnsupportedNodes(ctx, total)
	for _, v := range builds {
		logger.Warn(
			"clickhouse server is below the minimum supported version; cerberus does not support it, "+
				"and does not start against it with the requirements check on",
			"server_version", v.String(),
			"minimum_supported_version", chopt.MinSupportedVersion().String(),
			"nodes", perBuild[v],
			"addresses", strings.Join(fleet.Addrs[v], ","),
		)
	}
	return total, true
}

// unsupportedBuilds returns the builds of fleet below the minimum supported
// ClickHouse version, oldest first, and how many servers run each.
func unsupportedBuilds(fleet chclient.FleetVersions) ([]chopt.Version, map[chopt.Version]int) {
	perBuild := make(map[chopt.Version]int)
	for _, v := range fleet.Versions {
		if v.Unsupported() {
			perBuild[v]++
		}
	}
	builds := make([]chopt.Version, 0, len(perBuild))
	for v := range perBuild {
		builds = append(builds, v)
	}
	slices.SortFunc(builds, chopt.Version.Compare)
	return builds, perBuild
}

// refuseUnsupportedFleet is boot's verdict on the fleet its probe pass read:
// an error when any server of it is below the minimum supported ClickHouse
// version, naming that minimum and every such build with where it was read.
//
// One old server is enough, because a query can land on it: behind a load
// balancer the pass may reach only the supported replicas, and then the
// re-probe reports the old one once it is reached (reportUnsupportedFleet). A
// pass that read no version refuses nothing here: the boot resolves against
// probeFallbackVersion, and the requirements check fails it if the server
// answers with a version that cannot be read or parsed.
func refuseUnsupportedFleet(fleet chclient.FleetVersions) error {
	builds, _ := unsupportedBuilds(fleet)
	if len(builds) == 0 {
		return nil
	}
	found := make([]string, 0, len(builds))
	for _, v := range builds {
		server := "version " + v.String()
		if addrs := fleet.Addrs[v]; len(addrs) > 0 {
			server += " at " + strings.Join(addrs, ", ")
		}
		found = append(found, server)
	}
	return fmt.Errorf(
		"clickhouse server below the minimum supported version %s: found %s; upgrade every clickhouse server to %[1]s or newer",
		chopt.MinSupportedVersion(), strings.Join(found, "; "),
	)
}

// errSchemaApplyUnjudged is schemaApplyJudge's answer when its probe read no
// server.
var errSchemaApplyUnjudged = errors.New("no clickhouse server answered the version probe, so the schema is not applied")

// schemaApplyJudge returns what the auto-create hook asks before every schema
// apply: an error when a server probe reads is below the minimum supported
// version (refuseUnsupportedFleet), or when probe reads none, since the apply
// could then reach one nothing judged. The boot verdict does not cover the
// background retry, whose server appeared after it. It returns nil, no
// judgement, with the requirements check off.
func schemaApplyJudge(cfg config.Config, probe fleetProber) func(context.Context) error {
	if !cfg.RequirementsCheck {
		return nil
	}
	return func(ctx context.Context) error {
		fleet := probe(ctx)
		if len(fleet.Versions) == 0 {
			return errSchemaApplyUnjudged
		}
		return refuseUnsupportedFleet(fleet)
	}
}

// schemaApplyFleetProber reads the build of every server the fleet probe
// reaches, each pass on its own: it runs no capability canary and remembers no
// earlier pass, so a retry follows an upgrade at once.
func schemaApplyFleetProber(cfg config.Config) fleetProber {
	return func(ctx context.Context) chclient.FleetVersions {
		pass := chclient.ProbeFleet(ctx, bootstrapClickHouseConfig(cfg.ClickHouse, schemaApplyProbePool), cfg.SchemaProvisioning.Cluster, nil)
		return chclient.NewFleetMemory().Observe(pass)
	}
}
