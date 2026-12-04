//go:build integration

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/config"
)

// replicaReadServerConfig is a single-node server with an embedded Keeper and
// the {shard} / {replica} macros a Replicated database needs.
const replicaReadServerConfig = `<clickhouse>
    <keeper_server>
        <tcp_port>9181</tcp_port>
        <server_id>1</server_id>
        <log_storage_path>/var/lib/clickhouse/coordination/log</log_storage_path>
        <snapshot_storage_path>/var/lib/clickhouse/coordination/snapshots</snapshot_storage_path>
        <coordination_settings>
            <operation_timeout_ms>60000</operation_timeout_ms>
            <session_timeout_ms>30000</session_timeout_ms>
        </coordination_settings>
        <raft_configuration>
            <server><id>1</id><hostname>localhost</hostname><port>9234</port></server>
        </raft_configuration>
    </keeper_server>
    <zookeeper><node><host>localhost</host><port>9181</port></node></zookeeper>
    <macros><shard>01</shard><replica>replica1</replica></macros>
</clickhouse>
`

// TestNestedColumnTTLFleet_ReadsReplicatedDatabaseReplicas proves the
// Replicated-database read against a real server without the Nested column
// TTL fix: the database's own name reads back the build of its replica, so a
// fleet in force that holds only fixed builds still yields the unfixed one.
// A user without the REMOTE grant, and a database that does not exist yet,
// leave the fleet incomplete instead.
func TestNestedColumnTTLFleet_ReadsReplicatedDatabaseReplicas(t *testing.T) {
	const (
		startTimeout = 5 * time.Minute
		dialTimeout  = 10 * time.Second
		database     = "otel"
	)
	ctx, cancel := context.WithTimeout(t.Context(), startTimeout)
	defer cancel()
	cfgPath := filepath.Join(t.TempDir(), "replicated.xml")
	if err := os.WriteFile(cfgPath, []byte(replicaReadServerConfig), 0o644); err != nil {
		t.Fatalf("write server config: %v", err)
	}
	container, err := tcclickhouse.Run(
		ctx,
		"clickhouse/clickhouse-server:26.8.47.5-alpine",
		tcclickhouse.WithUsername("cerberus"),
		tcclickhouse.WithPassword("cerberus"),
		tcclickhouse.WithDatabase("default"),
		tcclickhouse.WithConfigFile(cfgPath),
		// The test creates a user without the REMOTE grant.
		testcontainers.WithEnv(map[string]string{"CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT": "1"}),
	)
	if err != nil {
		t.Fatalf("start clickhouse: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("host: %v", err)
	}
	port, err := container.MappedPort(ctx, "9000/tcp")
	if err != nil {
		t.Fatalf("port: %v", err)
	}
	chCfg := chclient.Config{
		Addr:        fmt.Sprintf("%s:%s", host, port.Port()),
		Database:    database,
		Username:    "cerberus",
		Password:    "cerberus",
		DialTimeout: dialTimeout,
	}
	admin, err := chclient.New(bootstrapClickHouseConfig(chCfg, replicaProbePool))
	if err != nil {
		t.Fatalf("chclient.New: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	var cfg config.Config
	cfg.ClickHouse.Database = database
	cfg.SchemaProvisioning.DatabaseReplicated = true
	fixedOnly := func() chopt.Fleet {
		return chopt.Fleet{Versions: []chopt.Version{{Major: 26, Minor: 12}}, Complete: true}
	}

	// Before the database exists its name names no cluster.
	fleet := nestedColumnTTLFleet(quietLogger(), cfg, fixedOnly, liveReplicaBuilds(chCfg))(ctx)
	if fleet.Complete {
		t.Fatalf("fleet before the database exists = %+v; want incomplete", fleet)
	}

	for _, stmt := range []string{
		"CREATE DATABASE " + database + " ENGINE = Replicated('/clickhouse/databases/" + database + "', '{shard}', '{replica}')",
		"CREATE USER no_remote IDENTIFIED BY 'no_remote'",
		"GRANT SELECT ON *.* TO no_remote",
	} {
		if err := admin.Conn().Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	fleet = nestedColumnTTLFleet(quietLogger(), cfg, fixedOnly, liveReplicaBuilds(chCfg))(ctx)
	unsafe, ok := chopt.NestedColumnTTLUnsafeBuild(fleet.Versions)
	if !fleet.Complete || !ok || !strings.HasPrefix(unsafe.String(), "26.8.47.") {
		t.Fatalf("fleet with the Replicated database = %+v; want it complete and holding the replica's pre-fix 26.8.47 build", fleet)
	}

	noRemote := chCfg
	noRemote.Username, noRemote.Password = "no_remote", "no_remote"
	if _, err := liveReplicaBuilds(noRemote)(ctx, database); err == nil || !strings.Contains(err.Error(), "497") {
		t.Fatalf("replica read without the REMOTE grant: err = %v; want ACCESS_DENIED (code 497)", err)
	}
	fleet = nestedColumnTTLFleet(quietLogger(), cfg, fixedOnly, liveReplicaBuilds(noRemote))(ctx)
	if fleet.Complete {
		t.Fatalf("fleet read without the REMOTE grant = %+v; want incomplete", fleet)
	}
	if err := admin.Conn().Exec(ctx, "GRANT REMOTE ON *.* TO no_remote"); err != nil {
		t.Fatalf("grant REMOTE: %v", err)
	}
	if builds, err := liveReplicaBuilds(noRemote)(ctx, database); err != nil || len(builds) != 1 {
		t.Fatalf("replica read after %s: builds %v, err %v; want the one replica", replicaReadGrant, builds, err)
	}
}
