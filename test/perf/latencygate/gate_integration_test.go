//go:build integration

package latencygate

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/testcontainers/testcontainers-go"
	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/test/perf/nightly"
	"github.com/tsouza/cerberus/test/spec"
)

// The environment the gate run reads (just latency-gate).
const (
	// envImage is the ClickHouse image every build runs against.
	envImage = "LATENCY_GATE_CH_IMAGE"
	// envBaseBin, envMergeBaseBin and envHeadBin are the cerberus binaries
	// compared: the previous release, the merge base and the head.
	envBaseBin      = "LATENCY_GATE_BASE_BIN"
	envMergeBaseBin = "LATENCY_GATE_MERGE_BASE_BIN"
	envHeadBin      = "LATENCY_GATE_HEAD_BIN"
	// The refs and SHAs that name them in the report.
	envBaseRef      = "LATENCY_GATE_BASE_REF"
	envBaseSHA      = "LATENCY_GATE_BASE_SHA"
	envMergeBaseRef = "LATENCY_GATE_MERGE_BASE_REF"
	envMergeBaseSHA = "LATENCY_GATE_MERGE_BASE_SHA"
	envHeadRef      = "LATENCY_GATE_HEAD_REF"
	envHeadSHA      = "LATENCY_GATE_HEAD_SHA"
	// envReport is the path the report is written to, and envRun the
	// workflow run it names.
	envReport = "LATENCY_GATE_REPORT"
	envRun    = "LATENCY_GATE_RUN"
	// envShapes, when set, is a regular expression a shape's ID must match
	// to be measured: a narrowed local run.
	envShapes = "LATENCY_GATE_SHAPES"
	// envShardIndex and envShardCount, when set, pick the slice of the
	// corpus this run measures (spec.ShardFromEnvNames: 1-based, a shape
	// held by the hash of its ID).
	envShardIndex = "LATENCY_GATE_SHARD_INDEX"
	envShardCount = "LATENCY_GATE_SHARD_COUNT"
)

// readyTimeout bounds a build's start-up, until its /readyz answers 200.
const readyTimeout = 2 * time.Minute

// readyPoll is how often a starting build's /readyz is asked.
const readyPoll = 250 * time.Millisecond

// progressEvery is how many shapes pass between two progress lines.
const progressEvery = 50

// logSettle is how long the harness waits before flushing the query log a
// second time, when a request's statements were missing from the first
// read: a statement whose result cerberus finished reading can still be
// writing its QueryFinish row.
const logSettle = time.Second

func TestLatencyGate(t *testing.T) {
	image := requireEnv(t, envImage)
	baseBin, mergeBaseBin, headBin := requireEnv(t, envBaseBin), requireEnv(t, envMergeBaseBin), requireEnv(t, envHeadBin)
	reportPath := requireEnv(t, envReport)
	ctx := context.Background()

	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	shapes, unmeasurable, err := Corpus(root)
	if err != nil {
		t.Fatalf("build the corpus: %v", err)
	}
	if pattern := os.Getenv(envShapes); pattern != "" {
		shapes = filterIDs(t, shapes, pattern, func(s Shape) string { return s.ID })
		unmeasurable = filterIDs(t, unmeasurable, pattern, func(u Unmeasurable) string { return u.ID })
	}
	shard, err := spec.ShardFromEnvNames(envShardIndex, envShardCount)
	if err != nil {
		t.Fatal(err)
	}
	shapes = spec.FilterShard(shard, shapes, func(s Shape) string { return s.ID })
	// Each unmeasurable fixture is named by the one slice that would have
	// measured it.
	unmeasurable = spec.FilterShard(shard, unmeasurable, func(u Unmeasurable) string { return u.ID })

	container, err := tcclickhouse.Run(ctx, image,
		tcclickhouse.WithUsername(adminUser), tcclickhouse.WithPassword(adminUser), tcclickhouse.WithDatabase(gateDatabase),
		testcontainers.WithEnv(map[string]string{"CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT": "1"}))
	if err != nil {
		t.Fatalf("start ClickHouse: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	nativeAddr := mappedAddr(ctx, t, container, "9000/tcp")
	httpAddr := mappedAddr(ctx, t, container, "8123/tcp")

	admin, err := chclient.New(chclient.Config{Addr: nativeAddr, Database: gateDatabase, Username: adminUser, Password: adminUser, BreakerDisabled: true})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	conn := admin.Conn()
	var serverVersion string
	if err := conn.QueryRow(ctx, "SELECT version()").Scan(&serverVersion); err != nil {
		t.Fatalf("read the server version: %v", err)
	}
	line, ok := chopt.ParseVersion(serverVersion)
	if !ok {
		t.Fatalf("unparseable server version %q", serverVersion)
	}
	if err := ddl.ApplyWithConfig(ctx, conn, ddl.Config{Database: gateDatabase}, []ddl.Signal{ddl.Metrics, ddl.Logs, ddl.Traces}); err != nil {
		t.Fatalf("apply the DDL: %v", err)
	}
	// Each build's user reads nothing from ClickHouse's query cache and
	// writes nothing into it: the result_cache feature stamps
	// use_query_cache=1 on a closed window, which every gate window is, and a
	// timed request served from the cache would measure the cache instead
	// of the shape. Its statements are logged whole (loggedQueryBytes).
	// Neither build sets any of these settings itself.
	for _, user := range gateUsers {
		for _, stmt := range []string{
			"CREATE USER " + user + " IDENTIFIED BY '" + gatePassword + "' " +
				fmt.Sprintf("SETTINGS enable_reads_from_query_cache = 0, enable_writes_to_query_cache = 0, log_queries_cut_to_length = %d", loggedQueryBytes),
			"GRANT CURRENT GRANTS ON *.* TO " + user,
		} {
			if err := conn.Exec(ctx, stmt); err != nil {
				t.Fatalf("create user %s: %v", user, err)
			}
		}
	}

	dataset := Dataset{Conn: conn, Database: gateDatabase, HTTPURL: "http://" + httpAddr, User: adminUser, Password: adminUser}
	loadStart := time.Now()
	fixtures := 0
	loaded := shapes[:0]
	for _, shape := range shapes {
		if shape.Seed != "" {
			if err := dataset.LoadFixture(ctx, shape); err != nil {
				unmeasurable = append(unmeasurable, Unmeasurable{ID: shape.ID, Reason: err.Error()})
				continue
			}
			fixtures++
		}
		loaded = append(loaded, shape)
	}
	shapes = loaded
	if slices.ContainsFunc(shapes, func(s Shape) bool { return s.Seed == "" }) {
		if err := dataset.LoadStandIns(ctx); err != nil {
			t.Fatalf("load the stand-ins: %v", err)
		}
	}
	if err := dataset.Optimize(ctx); err != nil {
		t.Fatalf("optimize the dataset: %v", err)
	}
	t.Logf("loaded %d fixtures' seeds and the stand-ins of %d sentinels in %v", fixtures, len(shapes)-fixtures, time.Since(loadStart).Round(time.Second))

	builds := []build{
		startBuild(ctx, t, "base", baseBin, nativeAddr, baseUser),
		startBuild(ctx, t, "merge-base", mergeBaseBin, nativeAddr, mergeBaseUser),
		startBuild(ctx, t, "head", headBin, nativeAddr, headUser),
	}
	clickhouseLine := fmt.Sprintf("%d.%d", line.Major, line.Minor)

	report := Report{
		Run:           os.Getenv(envRun),
		Shard:         shard.Index,
		Shards:        shard.Count,
		ClickHouse:    clickhouseLine,
		ServerVersion: serverVersion,
		Base:          Build{Ref: os.Getenv(envBaseRef), SHA: os.Getenv(envBaseSHA)},
		MergeBase:     Build{Ref: os.Getenv(envMergeBaseRef), SHA: os.Getenv(envMergeBaseSHA)},
		Head:          Build{Ref: os.Getenv(envHeadRef), SHA: os.Getenv(envHeadSHA)},
		Rule:          GateRule,
		Pairs:         gatePairs,
		Warmup:        gateWarmup,
		Unmeasurable:  unmeasurable,
	}
	measureStart := time.Now()
	// stopAt is when the last pair may start: reportReserve before the test
	// deadline, so the report of every shape measured whole is written.
	var stopAt time.Time
	if deadline, ok := t.Deadline(); ok {
		stopAt = deadline.Add(-reportReserve)
	}
	for i, shape := range shapes {
		result, measured := measureShape(ctx, t, conn, clickhouseLine, builds, shape, stopAt)
		if !measured {
			for _, rest := range shapes[i:] {
				report.Unmeasured = append(report.Unmeasured, rest.ID)
			}
			t.Logf("stopped %v before the test deadline with %d shapes unmeasured", reportReserve, len(report.Unmeasured))
			break
		}
		report.Shapes = append(report.Shapes, result)
		if result.Fails || (i+1)%progressEvery == 0 {
			t.Logf("[%d/%d, %v] %s: %s against the merge base (CPU %+.1f%%, memory %+.1f%%), %s against the release", i+1, len(shapes),
				time.Since(measureStart).Round(time.Second), shape.ID, result.MergeBase.Verdict, 100*result.MergeBase.CPU.Change,
				100*result.MergeBase.Memory.Change, result.Verdict)
		}
	}
	t.Logf("measured %d shapes in %v", len(report.Shapes), time.Since(measureStart).Round(time.Second))
	if err := WriteReport(reportPath, report); err != nil {
		t.Fatal(err)
	}
	if n := queryCacheReads(ctx, t, conn); n > 0 {
		t.Errorf("%d statements the builds sent were served from ClickHouse's query cache: the report measures the cache for them, not their shapes", n)
	}
}

// gateUsers are the builds' ClickHouse users, in the order of a round:
// the previous release, the merge base, the head.
var gateUsers = []string{baseUser, mergeBaseUser, headUser}

// queryCacheReadsSQL counts the statements any build's user had served from
// ClickHouse's query cache.
const queryCacheReadsSQL = `SELECT count() FROM system.query_log
WHERE has(?, user) AND type = 'QueryFinish' AND query_cache_usage = 'Read'`

// queryCacheReads is how many statements of the run, warm-up included, read
// their result from the query cache, after the query log is flushed. Each
// build's user is created with the cache off, so it must be none: a request
// served from the cache would measure the cache instead of the shape.
func queryCacheReads(ctx context.Context, t *testing.T, conn driver.Conn) uint64 {
	t.Helper()
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush the query log: %v", err)
	}
	var n uint64
	if err := conn.QueryRow(ctx, queryCacheReadsSQL, gateUsers).Scan(&n); err != nil {
		t.Fatalf("count the query-cache reads: %v", err)
	}
	return n
}

// dropConditionCache empties ClickHouse's query condition cache before a
// request: cerberus stamps use_query_condition_cache=1, so a request after
// the first would skip the granules an earlier one ruled out, and a filter
// whose cost changed would be measured warm. Neither build can be told not
// to stamp it.
func dropConditionCache(ctx context.Context, t *testing.T, conn driver.Conn) {
	t.Helper()
	if err := conn.Exec(ctx, "SYSTEM DROP QUERY CONDITION CACHE"); err != nil {
		t.Fatalf("drop the query condition cache: %v", err)
	}
}

// requireEnv reads a variable the run cannot do without.
func requireEnv(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is unset — run the gate through `just latency-gate`", name)
	}
	return v
}

// filterIDs keeps the items whose ID matches pattern.
func filterIDs[T any](t *testing.T, items []T, pattern string, id func(T) string) []T {
	t.Helper()
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("%s: %v", envShapes, err)
	}
	var kept []T
	for _, item := range items {
		if re.MatchString(id(item)) {
			kept = append(kept, item)
		}
	}
	return kept
}

// mappedAddr is the host address a container port is published on.
func mappedAddr(ctx context.Context, t *testing.T, container *tcclickhouse.ClickHouseContainer, port string) string {
	t.Helper()
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("container host: %v", err)
	}
	mapped, err := container.MappedPort(ctx, port)
	if err != nil {
		t.Fatalf("container port %s: %v", port, err)
	}
	return net.JoinHostPort(host, mapped.Port())
}

// build is one running cerberus.
type build struct {
	name string
	user string
	url  string
}

// startBuild starts binary as a cerberus serving every head on a free local
// port, reading the gate's database as user, and waits until it is ready.
func startBuild(ctx context.Context, t *testing.T, name, binary, chAddr, user string) build {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	cmd := exec.CommandContext(ctx, binary) //nolint:gosec // the build the gate recipe names
	cmd.Env = append(os.Environ(), buildEnv(chAddr, user, gatePassword, addr)...)
	logPath := filepath.Join(t.TempDir(), name+".log")
	logFile, err := os.Create(logPath) //nolint:gosec // a file under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the %s build: %v", name, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = logFile.Close()
	})

	b := build{name: name, user: user, url: "http://" + addr}
	deadline := time.Now().Add(readyTimeout)
	for {
		resp, err := http.Get(b.url + "/readyz") //nolint:noctx // a local readiness poll
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return b
			}
		}
		if time.Now().After(deadline) {
			out, _ := os.ReadFile(logPath) //nolint:gosec // the build's own log
			t.Fatalf("the %s build is not ready after %v:\n%s", name, readyTimeout, out)
		}
		time.Sleep(readyPoll)
	}
}

// issue sends shape's request to b.
func issue(ctx context.Context, t *testing.T, b build, shape Shape) run {
	t.Helper()
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, b.url+shape.Path+"?"+shape.Params.Encode(), nil)
	if err != nil {
		t.Fatalf("%s: %v", shape.ID, err)
	}
	r := run{start: time.Now()}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.end = time.Now()
		r.status = http.StatusGatewayTimeout
		r.body = err.Error()
		return r
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	r.end = time.Now()
	r.status = resp.StatusCode
	if r.refused() {
		r.body = string(body)
	}
	return r
}

// measureShape runs shape on every build in interleaved rounds, reads each
// request's statements back from the query log, and judges the head's timed
// runs against each base's. A build that refuses stops being asked
// (measureRounds), and its comparison is the refusal. measured is false when
// the shape's rounds could not all start before stopAt.
func measureShape(ctx context.Context, t *testing.T, conn driver.Conn, line string, builds []build, shape Shape, stopAt time.Time) (result ShapeResult, measured bool) {
	t.Helper()
	requests := make([]func() run, len(builds))
	for i, b := range builds {
		requests[i] = func() run {
			dropConditionCache(ctx, t, conn)
			return issue(ctx, t, b, shape)
		}
	}
	runs, outcome := measureRounds(gateWarmup, gatePairs, stopAt, time.Now, requests)
	if outcome == roundsOutOfTime {
		return ShapeResult{}, false
	}
	readStatements(ctx, t, conn, builds, runs)
	if !allSteady(runs) {
		time.Sleep(logSettle)
		readStatements(ctx, t, conn, builds, runs)
	}
	result = shapeResult(shape, line, runs[0], runs[1], runs[2], outcome)
	result.Unsteady = !allSteady(runs)
	return result, true
}

// allSteady reports whether every build's timed runs logged steady
// statement counts.
func allSteady(runs [][]run) bool {
	for _, r := range runs {
		if len(r) > gateWarmup && !steadyStatements(r[gateWarmup:]) {
			return false
		}
	}
	return true
}

// statementsSQL reads the statements the builds' users started inside a
// window, after the query log is flushed: each one's user and start, its text,
// settings and exception code, its CPU (user plus system time over every
// thread it ran on), peak memory, rows and bytes read, and its time in each
// planning phase. A statement that reads no table, or only system tables, is
// a build's own housekeeping (a ping, a schema probe), not the request's.
const statementsSQL = `SELECT user, toUnixTimestamp64Micro(query_start_time_microseconds),
  query, Settings, exception_code,
  ProfileEvents['UserTimeMicroseconds'] + ProfileEvents['SystemTimeMicroseconds'],
  memory_usage, read_rows, read_bytes, arrayMap(phase -> ProfileEvents[phase], ?)
FROM system.query_log
WHERE has(?, user) AND type != 'QueryStart' AND is_initial_query
  AND query_start_time_microseconds >= fromUnixTimestamp64Micro(?)
  AND query_start_time_microseconds <= fromUnixTimestamp64Micro(?)
  AND notEmpty(tables) AND NOT arrayAll(t -> startsWith(t, 'system.'), tables)`

// readStatements flushes the query log once and attributes every statement
// each build's user started to that build's run whose window holds its
// start. runs[i] are builds[i]'s runs, warm-up included.
func readStatements(ctx context.Context, t *testing.T, conn driver.Conn, builds []build, runs [][]run) {
	t.Helper()
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush the query log: %v", err)
	}
	var from, to time.Time
	users := make([]string, len(builds))
	byUser := map[string][]run{}
	for b := range builds {
		users[b] = builds[b].user
		byUser[builds[b].user] = runs[b]
		for i := range runs[b] {
			if from.IsZero() {
				from, to = runs[b][i].start, runs[b][i].end
			}
			from, to = minTime(from, runs[b][i].start), maxTime(to, runs[b][i].end)
			runs[b][i].sent, runs[b][i].cpuMicros, runs[b][i].peakBytes, runs[b][i].readRows, runs[b][i].readBytes = nil, 0, 0, 0, 0
			runs[b][i].planningMicros = make([]float64, len(nightly.PlanningPhases))
		}
	}
	rows, err := conn.Query(ctx, statementsSQL, nightly.PlanningPhases, users, from.UnixMicro(), to.UnixMicro())
	if err != nil {
		t.Fatalf("read the query log: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			user               string
			startMicros        int64
			sent               statement
			cpu, memory        uint64
			readRows, readByts uint64
			planning           []uint64
		)
		if err := rows.Scan(&user, &startMicros, &sent.query, &sent.settings, &sent.exceptionCode, &cpu, &memory, &readRows, &readByts, &planning); err != nil {
			t.Fatalf("read the query log: %v", err)
		}
		userRuns := byUser[user]
		started := time.UnixMicro(startMicros)
		for i := range userRuns {
			if !started.Before(userRuns[i].start.Truncate(time.Microsecond)) && !started.After(userRuns[i].end) {
				userRuns[i].sent = append(userRuns[i].sent, sent)
				userRuns[i].cpuMicros += float64(cpu)
				userRuns[i].peakBytes = max(userRuns[i].peakBytes, float64(memory))
				userRuns[i].readRows += float64(readRows)
				userRuns[i].readBytes += float64(readByts)
				for phase, micros := range planning {
					userRuns[i].planningMicros[phase] += float64(micros)
				}
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the query log: %v", err)
	}
}

// steadyStatements reports whether every run of a side logged as many
// statements as the others: a build sends the same statements for the same
// request, so a run short of them read the log before they were written.
func steadyStatements(runs []run) bool {
	for _, r := range runs[1:] {
		if len(r.sent) != len(runs[0].sent) {
			return false
		}
	}
	return true
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
