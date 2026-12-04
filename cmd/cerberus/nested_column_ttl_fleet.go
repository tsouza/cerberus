package main

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/config"
)

// replicaBuildsReader reads the build of every replica of a Replicated
// database, through clusterAllReplicas on the database's own name.
type replicaBuildsReader func(ctx context.Context, database string) ([]chopt.Version, error)

// nestedColumnTTLFleet is the fleet the traces Events/Links column TTL
// verdict judges, in the schema apply and the boot requirements check: the
// fleet in force (live), plus — for a Replicated database created without
// CERBERUS_SCHEMA_CLUSTER, whose hosts run the traces DDL but which the fleet
// probe does not enumerate — that database's replicas, read by readReplicas.
// A failed read leaves the fleet incomplete, which the verdict treats as
// unknown, and is logged with the grant the read needs.
//
// Only the verdict reads the replicas, and only when it is called: the apply
// and the check call it when TracesEventsLinks is set or the traces table
// carries the column TTL, so no other deployment issues the read.
func nestedColumnTTLFleet(logger *slog.Logger, cfg config.Config, live func() chopt.Fleet, readReplicas replicaBuildsReader) func(context.Context) chopt.Fleet {
	return func(ctx context.Context) chopt.Fleet {
		fleet := live()
		if !cfg.SchemaProvisioning.DatabaseReplicated || cfg.SchemaProvisioning.Cluster != "" {
			return fleet
		}
		builds, err := readReplicas(ctx, cfg.ClickHouse.Database)
		if err != nil {
			logger.Warn(
				"could not read the build of every replica of the Replicated database for the traces "+
					"Events/Links column TTL; the schema apply removes that TTL and refuses "+
					"CERBERUS_SCHEMA_TRACES_EVENTS_LINKS_TTL until it can. The read runs clusterAllReplicas, "+
					"which needs "+replicaReadGrant,
				"database", cfg.ClickHouse.Database, "err", err,
			)
			fleet.Complete = false
			return fleet
		}
		fleet.Versions = append(slices.Clone(fleet.Versions), builds...)
		return fleet
	}
}

// replicaReadGrant is the ClickHouse grant clusterAllReplicas needs, in the
// form every supported release accepts (26.x also spells it READ ON REMOTE).
const replicaReadGrant = "GRANT REMOTE ON *.* TO <cerberus user>"

// liveReplicaBuilds reads a Replicated database's replica builds over a
// short-lived connection bound to the always-present `default` database,
// since the configured one may not exist yet (bootstrapClickHouseConfig).
func liveReplicaBuilds(chCfg chclient.Config) replicaBuildsReader {
	return func(ctx context.Context, database string) ([]chopt.Version, error) {
		c, err := chclient.New(bootstrapClickHouseConfig(chCfg, replicaProbePool))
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
