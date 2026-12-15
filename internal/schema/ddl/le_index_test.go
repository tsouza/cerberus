package ddl

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/schema"
)

// leIndexConn is a driver.Conn answering the stored-`le` index's reads: the
// hosts each table is on (system.tables), the hosts each carries the index
// on (system.data_skipping_indices), and the backfill mutations still
// pending (system.mutations), which it reports for the first pendingReads
// reads. It records every Exec.
type leIndexConn struct {
	driver.Conn
	hosts        map[string][]string
	indexed      map[string][]string
	pending      map[string][]string
	pendingReads int
	mutationRead int
	queryErr     error
	execErr      error
	execs        []string
}

func (c *leIndexConn) Exec(_ context.Context, query string, _ ...any) error {
	c.execs = append(c.execs, query)
	return c.execErr
}

func (c *leIndexConn) Query(_ context.Context, query string, _ ...any) (driver.Rows, error) {
	if c.queryErr != nil {
		return nil, c.queryErr
	}
	rows := &stringRows{}
	pairs := func(m map[string][]string) {
		for table, values := range m {
			for _, v := range values {
				rows.rows = append(rows.rows, []string{table, v})
			}
		}
	}
	switch {
	case strings.Contains(query, "`mutations`"):
		c.mutationRead++
		if c.mutationRead <= c.pendingReads {
			pairs(c.pending)
		}
	case strings.Contains(query, "`data_skipping_indices`") && strings.Contains(query, "hostName"):
		pairs(c.indexed)
	case strings.Contains(query, "`data_skipping_indices`"):
		for table := range c.indexed {
			rows.rows = append(rows.rows, []string{table, leIndexName})
		}
	case strings.Contains(query, "`tables`"):
		pairs(c.hosts)
	}
	return rows, nil
}

const (
	leGauge = "otel_metrics_gauge"
	leSum   = "otel_metrics_sum"
	leHist  = "otel_metrics_histogram"
)

var leAllTables = []string{leGauge, leSum, leHist}

// leOnHosts maps each of tables to the hosts given.
func leOnHosts(tables []string, hosts ...string) map[string][]string {
	m := map[string][]string{}
	for _, t := range tables {
		m[t] = hosts
	}
	return m
}

// TestApplyWithConfig_LeIndexMaterializeOnlyWhenAdded pins that the apply
// adds the stored-`le` index to every merge()-unioned metrics table and
// queues its backfill on exactly the tables that did not carry it.
func TestApplyWithConfig_LeIndexMaterializeOnlyWhenAdded(t *testing.T) {
	rc := &recordingConn{metricNameIndexes: map[string][]string{leGauge: {"idx_other", leIndexName}, leSum: {"idx_other"}}}
	if err := ApplyWithConfig(context.Background(), rc, Config{Database: "otel"}, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	cfg := Config{Database: "otel"}.withDefaults()
	for _, table := range leAllTables {
		if !slices.Contains(rc.execs, renderAddLeIndex(cfg, table)) {
			t.Errorf("no stored-le ADD INDEX on %s", table)
		}
	}
	var materialized []string
	for _, stmt := range rc.execs {
		for _, table := range leAllTables {
			if stmt == renderMaterializeLeIndex(cfg, table) {
				materialized = append(materialized, table)
			}
		}
	}
	if want := []string{leSum, leHist}; !slices.Equal(materialized, want) {
		t.Errorf("backfilled %v; want %v", materialized, want)
	}
}

// TestApplyWithConfig_LeIndexProbeFailureSkipsTheIndex pins that a failed
// read of whether a table carries the index leaves that table without the
// index, warns, and does not fail the apply.
func TestApplyWithConfig_LeIndexProbeFailureSkipsTheIndex(t *testing.T) {
	logs := captureWarnings(t)
	rc := &recordingConn{queryErr: errors.New("code: 210, connection refused")}
	if err := ApplyWithConfig(context.Background(), rc, Config{Database: "otel"}, []Signal{Metrics}); err != nil {
		t.Fatalf("ApplyWithConfig: %v", err)
	}
	for _, stmt := range rc.execs {
		if strings.Contains(stmt, leIndexName) {
			t.Errorf("ran %s after a failed index read", stmt)
		}
	}
	if want := "could not read whether a metrics table carries the stored-le index"; !strings.Contains(logs.String(), want) {
		t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
	}
}

// TestApplyWithConfig_LeIndexBackfillFailureFailsTheApply pins that a
// refused MATERIALIZE INDEX fails the apply, which the boot path retries.
func TestApplyWithConfig_LeIndexBackfillFailureFailsTheApply(t *testing.T) {
	rc := &recordingConn{execErr: map[string]error{"MATERIALIZE INDEX": errors.New("code: 36, bad arguments")}}
	err := ApplyWithConfig(context.Background(), rc, Config{Database: "otel"}, []Signal{Metrics})
	if err == nil || !strings.Contains(err.Error(), "queue the idx_attr_le backfill of otel_metrics_gauge") {
		t.Fatalf("ApplyWithConfig error = %v; want the refused backfill", err)
	}
}

// TestLeIndexTargets_DataSharding pins that under data sharding the index
// goes on the `_local` tables while the read path is told the wrapper names
// it scans.
func TestLeIndexTargets_DataSharding(t *testing.T) {
	cfg := Config{Database: "otel", Cluster: "c", DataShardCount: 2}.withDefaults()
	got := leIndexTargets(cfg)
	want := []leIndexTable{
		{physical: leGauge + "_local", served: leGauge},
		{physical: leSum + "_local", served: leSum},
		{physical: leHist + "_local", served: leHist},
	}
	if !slices.Equal(got, want) {
		t.Errorf("leIndexTargets = %v; want %v", got, want)
	}
}

func newLeIndexFollowUp(poll time.Duration, x *schema.LeIndex) FollowUp {
	return FollowUp{
		cfg:     Config{Database: "otel"},
		leIndex: leIndexTargets(Config{Database: "otel"}.withDefaults()),
		poll:    poll,
	}.PublishingLeIndex(x)
}

// TestFollowUpRun_LeIndexServesOnceTheBackfillFinishes pins that a table is
// published as served only once the index is on every host holding it and
// its backfill is done, and that Run returns once every table is served.
func TestFollowUpRun_LeIndexServesOnceTheBackfillFinishes(t *testing.T) {
	logs := captureWarnings(t)
	const reason = "Code: 241. DB::Exception: Memory limit exceeded"
	x := &schema.LeIndex{}
	rc := &leIndexConn{
		hosts:        leOnHosts(leAllTables, "h1", "h2"),
		indexed:      map[string][]string{leGauge: {"h1", "h2"}, leSum: {"h1", "h2"}, leHist: {"h1"}},
		pending:      map[string][]string{leSum: {reason}},
		pendingReads: 1,
	}
	f := newLeIndexFollowUp(time.Millisecond, x)
	var reports [][]string
	f.poll = 0
	step := f.stepLeIndex(context.Background(), rc, f.leIndex)
	if got := servedNames(step); !slices.Equal(got, []string{leSum, leHist}) {
		t.Errorf("waiting after the first read = %v; want sum (backfilling) and histogram (one host lacks the index)", got)
	}
	if !x.Serves(leGauge) || x.Serves(leSum) || x.Serves(leHist) {
		t.Errorf("served after the first read: gauge %v sum %v histogram %v; want gauge only",
			x.Serves(leGauge), x.Serves(leSum), x.Serves(leHist))
	}
	if got := x.Pending(); !slices.Equal(got, []string{leSum, leHist}) {
		t.Errorf("Pending = %v; want sum and histogram", got)
	}
	if !strings.Contains(logs.String(), reason) {
		t.Errorf("no warning carrying the backfill's failure; log:\n%s", logs.String())
	}
	rc.indexed[leHist] = []string{"h1", "h2"}
	f.Run(context.Background(), rc, func(pending []string) { reports = append(reports, pending) })
	for _, table := range leAllTables {
		if !x.Serves(table) {
			t.Errorf("%s not served after Run", table)
		}
	}
	if got := x.Pending(); len(got) != 0 {
		t.Errorf("Pending after Run = %v; want none", got)
	}
	if want := [][]string{nil}; !slices.EqualFunc(reports, want, slices.Equal) {
		t.Errorf("MetricName reports = %v; want only the final empty one", reports)
	}
}

// TestFollowUpRun_LeIndexReadFailureRetries pins that a failed readiness read
// publishes nothing, warns, and is retried on the next poll.
func TestFollowUpRun_LeIndexReadFailureRetries(t *testing.T) {
	logs := captureWarnings(t)
	x := &schema.LeIndex{}
	rc := &leIndexConn{queryErr: errors.New("code: 210, connection refused")}
	f := newLeIndexFollowUp(time.Millisecond, x)
	if waiting := f.stepLeIndex(context.Background(), rc, f.leIndex); len(waiting) != len(leAllTables) {
		t.Errorf("waiting after a failed read = %v; want every table", waiting)
	}
	if x.Serves(leGauge) {
		t.Error("a failed read published a served table")
	}
	if want := "could not read the state of the stored-le index"; !strings.Contains(logs.String(), want) {
		t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
	}
	rc.queryErr = nil
	rc.hosts = leOnHosts(leAllTables, "h1")
	rc.indexed = leOnHosts(leAllTables, "h1")
	f.Run(context.Background(), rc, func([]string) {})
	if !x.Serves(leSum) {
		t.Error("sum not served once the read succeeded")
	}
}

// TestFollowUpRun_LeIndexStopsWhenTheContextEnds pins that Run returns when
// its context ends while a table still waits, leaving it unserved.
func TestFollowUpRun_LeIndexStopsWhenTheContextEnds(t *testing.T) {
	x := &schema.LeIndex{}
	rc := &leIndexConn{hosts: leOnHosts(leAllTables, "h1")}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		newLeIndexFollowUp(time.Hour, x).Run(ctx, rc, func([]string) {})
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("Run did not return after its context ended")
	}
	if x.Serves(leGauge) {
		t.Error("a table with no index was published as served")
	}
}

// TestFollowUp_Idle pins when a follow-up has nothing to run.
func TestFollowUp_Idle(t *testing.T) {
	targets := leIndexTargets(Config{Database: "otel"}.withDefaults())
	for name, tc := range map[string]struct {
		f    FollowUp
		idle bool
	}{
		"zero":                {FollowUp{}, true},
		"index, no publisher": {FollowUp{leIndex: targets}, true},
		"index and publisher": {FollowUp{leIndex: targets}.PublishingLeIndex(&schema.LeIndex{}), false},
		"deferred ALTERs":     {FollowUp{tables: []deferredTable{{table: leSum}}}, false},
	} {
		if got := tc.f.Idle(); got != tc.idle {
			t.Errorf("%s: Idle = %v; want %v", name, got, tc.idle)
		}
	}
}

// TestFollowUpRun_DeferredLeIndexQueuesItsBackfill pins that the stored-`le`
// statements a MetricName retype deferred run as the apply runs them: the
// backfill is queued only when the deferred ADD INDEX added the index.
func TestFollowUpRun_DeferredLeIndexQueuesItsBackfill(t *testing.T) {
	cfg := Config{Database: "otel"}
	add := renderAddLeIndex(cfg, leSum)
	for name, tc := range map[string]struct {
		indexed map[string][]string
		want    []string
	}{
		"index absent":  {nil, []string{add, renderMaterializeLeIndex(cfg, leSum)}},
		"index present": {map[string][]string{leSum: {"h1"}}, []string{add}},
	} {
		t.Run(name, func(t *testing.T) {
			rc := &leIndexConn{indexed: tc.indexed}
			f := FollowUp{cfg: cfg, tables: []deferredTable{{table: leSum, statements: []string{add}}}, poll: time.Millisecond}
			f.Run(context.Background(), rc, func([]string) {})
			if !slices.Equal(rc.execs, tc.want) {
				t.Errorf("execs = %v; want %v", rc.execs, tc.want)
			}
		})
	}
}
