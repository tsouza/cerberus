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
	"github.com/tsouza/cerberus/test/containertest"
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
// A user holding only SELECT on the database is refused the read until it
// holds replicaReadGrants: on this 26.8 server REMOTE alone is still refused
// (ClickHouse 26.3 and later also want SHOW COLUMNS on system.one). A refused
// read, and a database that does not exist yet, leave the fleet incomplete.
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
		// The test creates a least-privilege user.
		testcontainers.WithEnv(map[string]string{"CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT": "1"}),
	)
	containertest.Cleanup(t, container)
	if err != nil {
		t.Fatalf("start clickhouse: %v", err)
	}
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
	admin, err := chclient.New(bootstrapClickHouseConfig(chCfg, replicaProbeApplyPool))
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
	fleet := nestedColumnTTLFleet(quietLogger(), cfg, fixedOnly, liveReplicaBuilds(chCfg, replicaProbeApplyPool))(ctx)
	if fleet.Complete {
		t.Fatalf("fleet before the database exists = %+v; want incomplete", fleet)
	}

	for _, stmt := range []string{
		"CREATE DATABASE " + database + " ENGINE = Replicated('/clickhouse/databases/" + database + "', '{shard}', '{replica}')",
		"CREATE USER reader IDENTIFIED BY 'reader'",
		"GRANT SELECT ON " + database + ".* TO reader",
	} {
		if err := admin.Conn().Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	fleet = nestedColumnTTLFleet(quietLogger(), cfg, fixedOnly, liveReplicaBuilds(chCfg, replicaProbeApplyPool))(ctx)
	unsafe, ok := chopt.NestedColumnTTLUnsafeBuild(fleet.Versions)
	if !fleet.Complete || !ok || !strings.HasPrefix(unsafe.String(), "26.8.47.") {
		t.Fatalf("fleet with the Replicated database = %+v; want it complete and holding the replica's pre-fix 26.8.47 build", fleet)
	}

	reader := chCfg
	reader.Username, reader.Password = "reader", "reader"
	readAs := liveReplicaBuilds(reader, replicaProbeApplyPool)
	refusedFor := func(stage, grant string) {
		t.Helper()
		_, err := readAs(ctx, database)
		if err == nil || !strings.Contains(err.Error(), "497") || !strings.Contains(err.Error(), grant) {
			t.Fatalf("replica read %s: err = %v; want ACCESS_DENIED (code 497) naming %s", stage, err, grant)
		}
		if fleet := nestedColumnTTLFleet(quietLogger(), cfg, fixedOnly, readAs)(ctx); fleet.Complete {
			t.Fatalf("fleet read %s = %+v; want incomplete", stage, fleet)
		}
	}
	grant := func(stmt string) {
		t.Helper()
		if err := admin.Conn().Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	refusedFor("with SELECT on the database alone", "READ ON REMOTE")
	grant("GRANT REMOTE ON *.* TO reader")
	refusedFor("with REMOTE alone", "SHOW COLUMNS ON system.one")
	grant("GRANT SHOW COLUMNS ON system.one TO reader")
	fleet = nestedColumnTTLFleet(quietLogger(), cfg, fixedOnly, readAs)(ctx)
	if _, ok := chopt.NestedColumnTTLUnsafeBuild(fleet.Versions); !fleet.Complete || !ok {
		t.Fatalf("fleet read after %s = %+v; want it complete and holding the replica's pre-fix build", replicaReadGrants, fleet)
	}
}
