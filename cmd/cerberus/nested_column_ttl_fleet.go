package main

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/config"
)

// replicaBuildsReader reads the build of every replica of a Replicated
// database, through clusterAllReplicas on the database's own name.
type replicaBuildsReader func(ctx context.Context, database string) ([]chopt.Version, error)

// nestedColumnTTLFleets returns the fleet funcs the schema apply and the boot
// requirements check judge the traces Events/Links column TTL against: each
// is nestedColumnTTLFleet over the fleet in force (live) and the live
// Replicated-database replica read, the two reads on pools of their own
// (bootstrapClickHouseConfig), since the check can run while an apply retry
// is mid-read.
func nestedColumnTTLFleets(logger *slog.Logger, cfg config.Config, live *chOptLive) (apply, preflight func(context.Context) chopt.Fleet) {
	return nestedColumnTTLFleet(logger, cfg, live.fleet, liveReplicaBuilds(cfg.ClickHouse, replicaProbeApplyPool)),
		nestedColumnTTLFleet(logger, cfg, live.fleet, liveReplicaBuilds(cfg.ClickHouse, replicaProbePreflightPool))
}

// nestedColumnTTLFleet is the fleet the traces Events/Links column TTL
// verdict judges: the fleet in force (live), plus — for a Replicated database
// created without CERBERUS_SCHEMA_CLUSTER, whose hosts run the traces DDL but
// which the fleet probe does not enumerate — that database's replicas, read
// by readReplicas. A failed read leaves the fleet incomplete, which the
// verdict treats as unknown. The failure is logged with the grants the read
// needs once per distinct error, not on every apply retry.
//
// Only the verdict reads the replicas, and only when it is called: the apply
// and the check call it when TracesEventsLinks is set or the traces table
// carries the column TTL, so no other deployment issues the read.
func nestedColumnTTLFleet(logger *slog.Logger, cfg config.Config, live func() chopt.Fleet, readReplicas replicaBuildsReader) func(context.Context) chopt.Fleet {
	var (
		mu         sync.Mutex
		lastWarned string
	)
	return func(ctx context.Context) chopt.Fleet {
		fleet := live()
		if !cfg.SchemaProvisioning.DatabaseReplicated || cfg.SchemaProvisioning.Cluster != "" {
			return fleet
		}
		builds, err := readReplicas(ctx, cfg.ClickHouse.Database)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			if msg := err.Error(); msg != lastWarned {
				lastWarned = msg
				logger.Warn(
					"could not read the build of every replica of the Replicated database for the traces "+
						"Events/Links column TTL; the schema apply removes that TTL and refuses "+
						"CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL until it can. The read runs clusterAllReplicas, "+
						"which needs "+replicaReadGrants,
					"database", cfg.ClickHouse.Database, "err", err,
				)
			}
			fleet.Complete = false
			return fleet
		}
		lastWarned = ""
		fleet.Versions = append(slices.Clone(fleet.Versions), builds...)
		return fleet
	}
}

// replicaReadGrants are the ClickHouse grants clusterAllReplicas over
// system.one needs beyond the database's own: REMOTE on every line, and from
// 26.3 on SHOW COLUMNS on system.one as well (SELECT on it implies it). Each
// was verified with a user holding only SELECT on the database: 24.8, 25.9,
// 25.10, 25.12 and 26.2 read with REMOTE alone; 26.3, 26.8 and 26.10 refuse
// it without SHOW COLUMNS (code 497). Both statements are accepted on every
// line.
const replicaReadGrants = "GRANT REMOTE ON *.* TO <cerberus user> and, on ClickHouse 26.3 and later, " +
	"GRANT SHOW COLUMNS ON system.one TO <cerberus user>"

// liveReplicaBuilds reads a Replicated database's replica builds over a
// short-lived connection on pool, bound to the always-present `default`
// database, since the configured one may not exist yet
// (bootstrapClickHouseConfig).
func liveReplicaBuilds(chCfg chclient.Config, pool string) replicaBuildsReader {
	return func(ctx context.Context, database string) ([]chopt.Version, error) {
		c, err := chclient.New(bootstrapClickHouseConfig(chCfg, pool))
		if err != nil {
			return nil, fmt.Errorf("open the replica probe connection: %w", err)
		}
		defer func() { _ = c.Close() }()
		nodes, err := c.ProbeClusterNodes(ctx, database)
		if err != nil {
			return nil, err
		}
		builds := make([]chopt.Version, 0, len(nodes))
		for _, n := range nodes {
			builds = append(builds, n.Version)
		}
		return builds, nil
	}
}
