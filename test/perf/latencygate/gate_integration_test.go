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
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/testcontainers/testcontainers-go"
	tcclickhouse "github.com/testcontainers/testcontainers-go/modules/clickhouse"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/costtest"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/test/spec"
)

// The environment the gate run reads (just latency-gate).
const (
	// envImage is the ClickHouse image both builds run against.
	envImage = "LATENCY_GATE_CH_IMAGE"
	// envBaseBin and envHeadBin are the two cerberus binaries compared.
	envBaseBin = "LATENCY_GATE_BASE_BIN"
	envHeadBin = "LATENCY_GATE_HEAD_BIN"
	// envBaseRef, envBaseSHA, envHeadRef and envHeadSHA name them in the
	// report.
	envBaseRef = "LATENCY_GATE_BASE_REF"
	envBaseSHA = "LATENCY_GATE_BASE_SHA"
	envHeadRef = "LATENCY_GATE_HEAD_REF"
	envHeadSHA = "LATENCY_GATE_HEAD_SHA"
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

// gateDatabase is the database the dataset lives in and both builds read.
const gateDatabase = "latency_gate"

// The ClickHouse users the two builds connect as, so each statement in the
// query log names the build that sent it.
const (
	baseUser     = "latency_gate_base"
	headUser     = "latency_gate_head"
	gatePassword = "latency_gate"
	adminUser    = "cerberus"
)

// The measurement: every shape is run in gateWarmup + gatePairs adjacent
// pairs of one request per build, alternating which build goes first
// (costtest.ComparePaired), and the first gateWarmup pairs are discarded,
// so neither build's first request (a cold plan cache, cold marks) counts.
// An even gatePairs puts each build first in as many timed pairs as the
// other.
const (
	gatePairs  = 8
	gateWarmup = 1
)

// requestTimeout bounds one request: cerberus's own default query timeout,
// past which it gives up on the statement itself.
const requestTimeout = 2 * time.Minute

// reportReserve is how much of the go test deadline the measurement leaves
// unused: no new shape starts after it, so a slice whose shapes slowed down
// still writes the report of every shape it measured, and names the rest.
// It covers one shape's warm-up pair at the request timeout.
const reportReserve = 2 * requestTimeout

// readyTimeout bounds a build's start-up, until its /readyz answers 200.
const readyTimeout = 2 * time.Minute

// readyPoll is how often a starting build's /readyz is asked.
const readyPoll = 250 * time.Millisecond

// refusalExcerpt is how much of a refused request's body the report keeps.
const refusalExcerpt = 300

// progressEvery is how many shapes pass between two progress lines.
const progressEvery = 50

// logSettle is how long the harness waits before flushing the query log a
// second time, when a request's statements were missing from the first
// read: a statement whose result cerberus finished reading can still be
// writing its QueryFinish row.
const logSettle = time.Second

func TestLatencyGate(t *testing.T) {
	image := requireEnv(t, envImage)
	baseBin, headBin := requireEnv(t, envBaseBin), requireEnv(t, envHeadBin)
	reportPath := requireEnv(t, envReport)
	ctx := context.Background()

	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	shapes, err := Corpus(root)
	if err != nil {
		t.Fatalf("build the corpus: %v", err)
	}
	if pattern := os.Getenv(envShapes); pattern != "" {
		shapes = filterShapes(t, shapes, pattern)
	}
	shard, err := spec.ShardFromEnvNames(envShardIndex, envShardCount)
	if err != nil {
		t.Fatal(err)
	}
	shapes = spec.FilterShard(shard, shapes, func(s Shape) string { return s.ID })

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
	// of the shape. Neither build sets either of these two settings itself.
	for _, user := range []string{baseUser, headUser} {
		for _, stmt := range []string{
			"CREATE USER " + user + " IDENTIFIED BY '" + gatePassword + "' " +
				"SETTINGS enable_reads_from_query_cache = 0, enable_writes_to_query_cache = 0",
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
	for _, shape := range shapes {
		if shape.Seed == "" {
			continue
		}
		if err := dataset.LoadFixture(ctx, shape); err != nil {
			t.Fatalf("load the dataset: %v", err)
		}
		fixtures++
	}
	if slices.ContainsFunc(shapes, func(s Shape) bool { return s.Seed == "" }) {
		if err := dataset.LoadStandIns(ctx); err != nil {
			t.Fatalf("load the stand-ins: %v", err)
		}
	}
	if err := dataset.Optimize(ctx); err != nil {
		t.Fatalf("optimize the dataset: %v", err)
	}
	t.Logf("loaded %d fixtures' seeds and the stand-ins of %d sentinels in %v", fixtures, len(shapes)-fixtures, time.Since(loadStart).Round(time.Second))

	base := startBuild(ctx, t, "base", baseBin, nativeAddr, baseUser)
	head := startBuild(ctx, t, "head", headBin, nativeAddr, headUser)

	report := Report{
		Run:           os.Getenv(envRun),
		Shard:         shard.Index,
		Shards:        shard.Count,
		ClickHouse:    fmt.Sprintf("%d.%d", line.Major, line.Minor),
		ServerVersion: serverVersion,
		Base:          Build{Ref: os.Getenv(envBaseRef), SHA: os.Getenv(envBaseSHA)},
		Head:          Build{Ref: os.Getenv(envHeadRef), SHA: os.Getenv(envHeadSHA)},
		Rule:          GateRule,
		Pairs:         gatePairs,
		Warmup:        gateWarmup,
	}
	measureStart := time.Now()
	deadline, hasDeadline := t.Deadline()
	for i, shape := range shapes {
		if hasDeadline && time.Until(deadline) < reportReserve {
			for _, rest := range shapes[i:] {
				report.Unmeasured = append(report.Unmeasured, rest.ID)
			}
			t.Logf("stopped %v before the test deadline with %d shapes unmeasured", reportReserve, len(report.Unmeasured))
			break
		}
		result := measureShape(ctx, t, conn, base, head, shape)
		report.Shapes = append(report.Shapes, result)
		if result.Verdict == VerdictRegressed || result.Verdict == VerdictNewRefusal || (i+1)%progressEvery == 0 {
			t.Logf("[%d/%d, %v] %s: %s (CPU %+.1f%%, memory %+.1f%%)", i+1, len(shapes), time.Since(measureStart).Round(time.Second),
				shape.ID, result.Verdict, 100*result.CPU.Change, 100*result.Memory.Change)
		}
	}
	t.Logf("measured %d shapes in %v", len(shapes), time.Since(measureStart).Round(time.Second))
	if err := WriteReport(reportPath, report); err != nil {
		t.Fatal(err)
	}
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

// filterShapes keeps the shapes whose ID matches pattern.
func filterShapes(t *testing.T, shapes []Shape, pattern string) []Shape {
	t.Helper()
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("%s: %v", envShapes, err)
	}
	var kept []Shape
	for _, s := range shapes {
		if re.MatchString(s.ID) {
			kept = append(kept, s)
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
	cmd.Env = append(
		os.Environ(),
		"CERBERUS_CH_ADDR="+chAddr,
		"CERBERUS_CH_DATABASE="+gateDatabase,
		"CERBERUS_CH_USERNAME="+user,
		"CERBERUS_CH_PASSWORD="+gatePassword,
		"CERBERUS_HTTP_ADDR="+addr,
		"CERBERUS_LOG_LEVEL=error",
	)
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

// run is one request a build answered.
type run struct {
	status     int
	body       string
	start, end time.Time
	// The statements ClickHouse logged for the request.
	statements int
	cpuMicros  float64
	peakBytes  float64
	readRows   float64
	readBytes  float64
}

// refused reports whether the build answered with anything but success.
func (r run) refused() bool {
	return r.status < http.StatusOK || r.status >= http.StatusMultipleChoices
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

// measureShape runs shape on both builds in interleaved pairs, reads each
// request's statements back from the query log, and judges the timed pairs.
func measureShape(ctx context.Context, t *testing.T, conn driver.Conn, base, head build, shape Shape) ShapeResult {
	t.Helper()
	var baseRuns, headRuns []run
	paired := costtest.ComparePaired(gateWarmup+gatePairs, gateWarmup,
		func() time.Duration {
			dropConditionCache(ctx, t, conn)
			r := issue(ctx, t, base, shape)
			baseRuns = append(baseRuns, r)
			return r.end.Sub(r.start)
		},
		func() time.Duration {
			dropConditionCache(ctx, t, conn)
			r := issue(ctx, t, head, shape)
			headRuns = append(headRuns, r)
			return r.end.Sub(r.start)
		})
	baseRuns, headRuns = baseRuns[gateWarmup:], headRuns[gateWarmup:]
	readStatements(ctx, t, conn, base.user, baseRuns, head.user, headRuns)
	if !steadyStatements(baseRuns) || !steadyStatements(headRuns) {
		time.Sleep(logSettle)
		readStatements(ctx, t, conn, base.user, baseRuns, head.user, headRuns)
	}
	unsteady := !steadyStatements(baseRuns) || !steadyStatements(headRuns)

	cpu := Judge(field(baseRuns, func(r run) float64 { return r.cpuMicros }), field(headRuns, func(r run) float64 { return r.cpuMicros }), shape.ID+"/cpu", GateRule)
	memory := Judge(field(baseRuns, func(r run) float64 { return r.peakBytes }), field(headRuns, func(r run) float64 { return r.peakBytes }), shape.ID+"/memory", GateRule)
	baseSide, headSide := summarise(baseRuns), summarise(headRuns)
	return ShapeResult{
		ID:         shape.ID,
		Source:     shape.Source,
		Verdict:    ShapeVerdict(baseSide, headSide, cpu, memory),
		CPU:        cpu,
		Memory:     memory,
		Base:       baseSide,
		Head:       headSide,
		WallChange: paired.Ratio - 1,
		Unsteady:   unsteady,
	}
}

// statementsSQL reads the statements the two builds' users started inside a
// window, after the query log is flushed: each one's user and start, its CPU
// (user plus system time over every thread it ran on), peak memory, and rows
// and bytes read. A statement that reads no table, or only system tables, is
// a build's own housekeeping (a ping, a schema probe), not the request's.
const statementsSQL = `SELECT user, toUnixTimestamp64Micro(query_start_time_microseconds),
  ProfileEvents['UserTimeMicroseconds'] + ProfileEvents['SystemTimeMicroseconds'],
  memory_usage, read_rows, read_bytes
FROM system.query_log
WHERE user IN (?, ?) AND type != 'QueryStart' AND is_initial_query
  AND query_start_time_microseconds >= fromUnixTimestamp64Micro(?)
  AND query_start_time_microseconds <= fromUnixTimestamp64Micro(?)
  AND notEmpty(tables) AND NOT arrayAll(t -> startsWith(t, 'system.'), tables)`

// readStatements flushes the query log once and attributes every statement
// each user started to that user's run whose window holds its start.
func readStatements(ctx context.Context, t *testing.T, conn driver.Conn, baseUser string, baseRuns []run, headUser string, headRuns []run) {
	t.Helper()
	if err := conn.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatalf("flush the query log: %v", err)
	}
	from, to := baseRuns[0].start, baseRuns[0].end
	for _, runs := range [][]run{baseRuns, headRuns} {
		for i := range runs {
			from, to = minTime(from, runs[i].start), maxTime(to, runs[i].end)
			runs[i].statements, runs[i].cpuMicros, runs[i].peakBytes, runs[i].readRows, runs[i].readBytes = 0, 0, 0, 0, 0
		}
	}
	rows, err := conn.Query(ctx, statementsSQL, baseUser, headUser, from.UnixMicro(), to.UnixMicro())
	if err != nil {
		t.Fatalf("read the query log: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			user               string
			startMicros        int64
			cpu, memory        uint64
			readRows, readByts uint64
		)
		if err := rows.Scan(&user, &startMicros, &cpu, &memory, &readRows, &readByts); err != nil {
			t.Fatalf("read the query log: %v", err)
		}
		runs := baseRuns
		if user == headUser {
			runs = headRuns
		}
		started := time.UnixMicro(startMicros)
		for i := range runs {
			if !started.Before(runs[i].start.Truncate(time.Microsecond)) && !started.After(runs[i].end) {
				runs[i].statements++
				runs[i].cpuMicros += float64(cpu)
				runs[i].peakBytes = max(runs[i].peakBytes, float64(memory))
				runs[i].readRows += float64(readRows)
				runs[i].readBytes += float64(readByts)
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
		if r.statements != runs[0].statements {
			return false
		}
	}
	return true
}

// field is one measurement of every run.
func field(runs []run, f func(run) float64) []float64 {
	out := make([]float64, len(runs))
	for i, r := range runs {
		out[i] = f(r)
	}
	return out
}

// summarise reduces one side's timed runs to their medians.
func summarise(runs []run) Side {
	s := Side{Status: runs[0].status}
	for _, r := range runs {
		if r.refused() && !s.Refused {
			s.Refused, s.Status = true, r.status
			s.Error = strings.TrimSpace(r.body)
			if len(s.Error) > refusalExcerpt {
				s.Error = s.Error[:refusalExcerpt]
			}
		}
	}
	s.Statements = int(median(field(runs, func(r run) float64 { return float64(r.statements) })))
	s.CPUMicros = median(field(runs, func(r run) float64 { return r.cpuMicros }))
	s.PeakBytes = median(field(runs, func(r run) float64 { return r.peakBytes }))
	s.ReadRows = median(field(runs, func(r run) float64 { return r.readRows }))
	s.ReadBytes = median(field(runs, func(r run) float64 { return r.readBytes }))
	s.WallMillis = median(field(runs, func(r run) float64 { return float64(r.end.Sub(r.start).Microseconds()) / 1e3 }))
	return s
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
