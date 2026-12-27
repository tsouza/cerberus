//go:build integration

package chserver

import (
	"context"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/testcontainers/testcontainers-go"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/schema"
	"github.com/tsouza/cerberus/internal/schema/ddl"
	"github.com/tsouza/cerberus/internal/testsql"
	"github.com/tsouza/cerberus/internal/xcerb"
	"github.com/tsouza/cerberus/test/spec"
)

// kernelQuantileBuilds are the builds the kernel answers queries on here: the
// oldest line that runs it, and the supported LTS line.
var kernelQuantileBuilds = []string{
	"clickhouse/clickhouse-server:26.6.8.7-alpine",
	"clickhouse/clickhouse-server:26.8.36.3-alpine",
}

// codeWasmError is ClickHouse's WASM_ERROR: a WebAssembly function trapped, or
// ran out of fuel or of its memory.
const codeWasmError = 770

// startKernelServer boots image with WebAssembly functions on and this build's
// kernels installed.
func startKernelServer(ctx context.Context, t *testing.T, image string) *server {
	t.Helper()
	s := startServer(ctx, t, image, testcontainers.WithFiles(testcontainers.ContainerFile{
		HostFilePath:      webAssemblyConfig,
		ContainerFilePath: "/etc/clickhouse-server/config.d/webassembly.xml",
		FileMode:          configFileMode,
	}))
	s.installModule(ctx, t, "xcerb", xcerb.Module())
	s.createKernel(ctx, t, xcerb.HistogramQuantile, "xcerb", xcerb.Digest())
	return s
}

// kernelSet resolves selection on s as cmd/cerberus does: against the server's
// build and the verdicts its own canaries gave user.
func (s *server) kernelSet(ctx context.Context, t *testing.T, user, selection string) chopt.EnabledSet {
	t.Helper()
	pass := chclient.ProbeFleet(ctx, chclient.Config{Addr: s.addr, Database: serverDB, Username: user, Password: adminPassword},
		"", nil, xcerb.HistogramQuantile.Canary(nil))
	set, _, err := chopt.Resolve(chopt.Config{
		Optimizations: selection,
		Capability:    s.admin.ProbeTSGridCapability(ctx),
		NativeKernels: map[string]chopt.Capability{
			chopt.FeatureXCerbHistogramQuantile: chclient.NewFleetMemory().Observe(pass).Capability(chopt.FeatureXCerbHistogramQuantile),
		},
	}, s.version)
	if err != nil {
		t.Fatalf("%s: resolve %q: %v", s.image, selection, err)
	}
	return set
}

// kernelMux mounts the production Prometheus handler over s for set, wired as
// cmd/cerberus wires it, through client.
func kernelMux(client *chclient.Client, metrics schema.Metrics, set chopt.EnabledSet) *http.ServeMux {
	handler := prom.New(client, metrics, nil)
	handler.Engine.SetSettings(choptwire.SettingsRules(set, metrics, schema.DefaultOTelTraces(), schema.DefaultOTelLogs()))
	handler.SetLowerers(choptwire.RangeLowerers(set))
	handler.ResourceBounds = promql.DefaultResourceBounds()
	mux := http.NewServeMux()
	handler.Mount(mux)
	return mux
}

// get serves path and returns the status and the body.
func get(ctx context.Context, mux http.Handler, path string) (int, string) {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
	return rec.Code, rec.Body.String()
}

// kernelStatements counts the statements of user's that called the kernel since
// from, by the exception code each ended with, 0 for the ones it answered. A
// statement refused over a setting is not logged, so it is not counted.
func (s *server) kernelStatements(ctx context.Context, t *testing.T, user string, from time.Time) map[int32]uint64 {
	t.Helper()
	s.flushLogs(ctx, t)
	rows, err := s.admin.Conn().Query(ctx, `SELECT exception_code, count() FROM system.query_log
WHERE type != 'QueryStart' AND user = ? AND event_time_microseconds >= fromUnixTimestamp64Micro(?)
  AND position(query, ?) > 0 AND position(query, 'query_log') = 0
GROUP BY exception_code`, user, from.UnixMicro(), xcerb.HistogramQuantile.Function()+"(")
	if err != nil {
		t.Fatalf("%s: query_log: %v", s.image, err)
	}
	defer func() { _ = rows.Close() }()
	counts := map[int32]uint64{}
	for rows.Next() {
		var code int32
		var n uint64
		if err := rows.Scan(&code, &n); err != nil {
			t.Fatal(err)
		}
		counts[code] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return counts
}

// fixtureDB is the database each fixture seeds afresh.
const fixtureDB = "fixture"

// kernelSelections pair each selection the fixtures run under with one that
// adds the kernel's feature: to no other optimization, to what auto picks on
// the build, and to the native quantile aggregate, which the kernel replaces.
var kernelSelections = []struct{ generated, kernel string }{
	{"off", chopt.FeatureXCerbHistogramQuantile},
	{chopt.SelectionAuto, chopt.SelectionAuto + "," + chopt.FeatureXCerbHistogramQuantile},
	{chopt.SelectionAuto, chopt.SelectionAuto + "," + chopt.FeatureQuantilePromHistogram + "," + chopt.FeatureXCerbHistogramQuantile},
}

// constrainedUser creates the user name with settings, its settings profile's
// values and constraints, and returns name.
func (s *server) constrainedUser(ctx context.Context, t *testing.T, name, settings string) string {
	t.Helper()
	s.exec(ctx, t, "CREATE USER "+name+" IDENTIFIED BY '"+adminPassword+"' SETTINGS "+settings)
	s.exec(ctx, t, "GRANT SELECT ON *.* TO "+name)
	return name
}

// TestNativeKernelQuantile_EveryFixture runs every PromQL fixture whose plan
// holds a classic quantile the kernel answers through the production handler
// with the generated SQL, with the kernel, and with the kernel for a user the
// server refuses it to, whose statements the engine answers with the fallback.
// All three must give one answer byte for byte. The kernel answers most of the
// statements it is not refused; the rest hold ladders the guard refuses.
func TestNativeKernelQuantile_EveryFixture(t *testing.T) {
	ctx := context.Background()
	for _, image := range kernelQuantileBuilds {
		t.Run(strings.TrimPrefix(image, "clickhouse/clickhouse-server:"), func(t *testing.T) {
			s := startKernelServer(ctx, t, image)
			s.exec(ctx, t, "CREATE DATABASE "+fixtureDB)
			client := s.client(t, adminUser, adminPassword, chclient.Config{Database: fixtureDB})
			refusedUser := s.constrainedUser(ctx, t, "refused", chclient.SettingWebAssemblyMaxFuel+" = 1 CONST")
			refused := s.client(t, refusedUser, adminPassword, chclient.Config{Database: fixtureDB})
			type pair struct {
				name              string
				generated, kernel chopt.EnabledSet
			}
			var pairs []pair
			for _, selection := range kernelSelections {
				p := pair{selection.kernel, s.kernelSet(ctx, t, adminUser, selection.generated), s.kernelSet(ctx, t, adminUser, selection.kernel)}
				if !p.kernel.Has(chopt.FeatureXCerbHistogramQuantile) {
					t.Fatalf("%s: the kernel did not pass its self-check", image)
				}
				pairs = append(pairs, p)
			}
			start, fixtures := time.Now(), 0
			spec.Walk(t, filepath.Join("..", "spec", "promql"), func(t *testing.T, c *spec.Case) {
				path, metrics, ok := kernelFixture(t, c)
				if !ok {
					return
				}
				fixtures++
				seed, _ := c.Section("seed")
				s.exec(ctx, t, "DROP DATABASE "+fixtureDB+" SYNC")
				s.exec(ctx, t, "CREATE DATABASE "+fixtureDB)
				for _, stmt := range testsql.BackfillMetricsColumns(testsql.SplitStatements(seed)) {
					if strings.TrimSpace(stmt) == "" {
						continue
					}
					if err := client.Exec(ctx, stmt); err != nil {
						t.Fatalf("seed: %v\n%s", err, stmt)
					}
				}
				for _, p := range pairs {
					wantCode, want := get(ctx, kernelMux(client, metrics, p.generated), path)
					if wantCode != http.StatusOK {
						t.Fatalf("%s: generated SQL: HTTP %d: %s", p.name, wantCode, want)
					}
					for answeredBy, c := range map[string]*chclient.Client{"kernel": client, "fallback": refused} {
						if code, body := get(ctx, kernelMux(c, metrics, p.kernel), path); code != wantCode || body != want {
							t.Errorf("%s: %s HTTP %d\n%s\nwant\n%s", p.name, answeredBy, code, body, want)
						}
					}
				}
			})
			counts := s.kernelStatements(ctx, t, adminUser, start)
			t.Logf("%s: %d fixtures; statements with the kernel by exception code: %v", image, fixtures, counts)
			for code := range counts {
				if code != 0 && code != codeThrowIf {
					t.Errorf("%s: %d statement(s) with the kernel failed with code %d", image, counts[code], code)
				}
			}
			if ran := s.kernelStatements(ctx, t, refusedUser, start); len(ran) != 0 {
				t.Errorf("%s: the kernel ran for the user it is refused to: %v", image, ran)
			}
			if counts[0] <= counts[codeThrowIf] {
				t.Errorf("%s: the kernel answered %d statement(s) and the guard refused %d", image, counts[0], counts[codeThrowIf])
			}
		})
	}
}

// codeThrowIf is ClickHouse's FUNCTION_THROW_IF_VALUE_IS_NON_ZERO, what the
// kernel's input guard fails a statement with.
const codeThrowIf = 395

// kernelFixture returns the API path that evaluates c's query as the fixture
// does and the schema it lowers over, and whether the kernel answers a
// quantile of it.
func kernelFixture(t *testing.T, c *spec.Case) (string, schema.Metrics, bool) {
	t.Helper()
	metrics := spec.FixtureMetrics()
	query, ok := c.Section("query.promql")
	seed, seeded := c.Section("seed")
	if !ok || !seeded || strings.TrimSpace(seed) == "" {
		return "", metrics, false
	}
	query = strings.TrimSpace(query)
	if labels, ok := c.Section("resource_labels"); ok {
		metrics.PromResourceLabels = strings.Fields(labels)
	}
	expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	from, to, step := spec.FixtureEvalInstant, spec.FixtureEvalInstant, time.Duration(0)
	if strings.Contains(query, "@ start()") || strings.Contains(query, "@ end()") {
		from, to = spec.PromQLAtEnd, spec.PromQLAtEnd
	} else if section, ok := c.Section("range_step"); ok {
		from, to = c.PromQLRangeWindow()
		if step, err = time.ParseDuration(strings.TrimSpace(section)); err != nil {
			t.Fatalf("range_step %q: %v", section, err)
		}
	}
	plan, err := promql.LowerAtRangeOpts(context.Background(), expr, metrics, from, to, step, promql.LowerOpts{
		Lowerers: promql.RangeLowerers{QuantileRankWalk: promql.KernelQuantileRankWalkLowerer{
			Function: xcerb.HistogramQuantile.Function(), Fallback: promql.FanoutQuantileRankWalkLowerer{},
		}},
	})
	if err != nil || !chplan.HasNativeKernel(plan) {
		return "", metrics, false
	}
	seconds := func(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }
	if step == 0 {
		return "/api/v1/query?" + url.Values{"query": {query}, "time": {seconds(to)}}.Encode(), metrics, true
	}
	return "/api/v1/query_range?" + url.Values{
		"query": {query}, "start": {seconds(from)}, "end": {seconds(to)},
		"step": {strconv.FormatFloat(step.Seconds(), 'g', -1, 64)},
	}.Encode(), metrics, true
}

// kernelLadder is one cumulative ladder and the bounds beside it.
type kernelLadder struct{ counts, bounds []float64 }

// kernelRungCap is the longest ladder the kernel's guard admits.
const kernelRungCap = 2000

// kernelLadders are ladders the kernel's guard admits: empty ones, the lone
// +Inf rung, repeated and non-finite bounds, dips, rungs within Prometheus's
// relative tolerance of the one below, negative, NaN and infinite rungs, and
// all of those at random up to the longest ladder admitted.
func kernelLadders(r *rand.Rand) []kernelLadder {
	nan, inf := math.NaN(), math.Inf(1)
	ladders := []kernelLadder{
		{nil, nil},
		{nil, []float64{1, 2}},
		{[]float64{4}, nil},
		{[]float64{0}, nil},
		{[]float64{0, 0, 0}, []float64{1, 2}},
		{[]float64{1, 2, 2, 5}, []float64{-1, 0, 1}},
		{[]float64{3, 5, 6}, []float64{-2, -1}},
		{[]float64{1, 2, 3, 4}, []float64{1, 1, 1}},
		{[]float64{1, 2, 3, 4, 5}, []float64{1, 1, 2, 2}},
		{[]float64{1, 2, 3}, []float64{1, inf}},
		{[]float64{1, 2, 3, 4}, []float64{1, inf, inf}},
		{[]float64{1, 2, 3}, []float64{-inf, 1}},
		{[]float64{1, 2, 3}, []float64{nan, 1}},
		{[]float64{1, 2, 3}, []float64{1, nan}},
		{[]float64{nan, 2, 3}, []float64{1, 2}},
		{[]float64{1, nan, 3}, []float64{1, 2}},
		{[]float64{1, 2, nan}, []float64{1, 2}},
		{[]float64{nan, nan, nan}, []float64{1, 2}},
		{[]float64{1, 2, inf}, []float64{1, 2}},
		{[]float64{-inf, 2, 3}, []float64{1, 2}},
		{[]float64{-1, -3, -2}, []float64{1, 2}},
		{[]float64{math.Copysign(0, -1), 0, 1}, []float64{1, 2}},
		{[]float64{1e13, 1e13 + 1, 1e13 + 12, 1e13 + 25, 1e13 + 26}, []float64{1, 2, 3, 4}},
		{[]float64{5, 3, 4, 4, 9}, []float64{1, 2, 3, 4}},
	}
	const (
		short, long       = 3000, 60
		shortRungs        = 12
		nearRecordBase    = 1e13
		smallStep, oddsOf = 7, 40
	)
	for i := range short + long {
		finite := r.IntN(shortRungs)
		if i >= short {
			finite = kernelRungCap - 1 - r.IntN(3)*r.IntN(kernelRungCap/3)
		}
		l := kernelLadder{}
		bound, rung := float64(r.IntN(3)-1), float64(r.IntN(2))*nearRecordBase
		signed := r.IntN(3) == 0
		for j := range finite + 1 {
			if j < finite {
				if r.IntN(5) != 0 {
					bound += float64(1+r.IntN(3)) / 2
				}
				l.bounds = append(l.bounds, bound)
			}
			switch r.IntN(6) {
			case 0:
				rung += float64(r.IntN(smallStep*oddsOf)) / 3
			case 1:
				rung -= float64(r.IntN(smallStep))
			default:
				rung += float64(r.IntN(smallStep))
			}
			value := rung
			if !signed {
				value = max(value, 0)
			} else if r.IntN(oddsOf) == 0 {
				value = nan
			}
			l.counts = append(l.counts, value)
		}
		ladders = append(ladders, l)
	}
	return ladders
}

// refusedLadders are the ladders the guard keeps from the kernel: past the
// rung cap, and any that holds neither no count nor one more than bounds.
func refusedLadders() map[string]kernelLadder {
	rungs := func(counts, bounds int) kernelLadder {
		l := kernelLadder{}
		for i := range counts {
			l.counts = append(l.counts, float64(i+1))
		}
		for i := range bounds {
			l.bounds = append(l.bounds, float64(i+1))
		}
		return l
	}
	return map[string]kernelLadder{
		"past the rung cap": rungs(kernelRungCap+1, kernelRungCap),
		"no +Inf rung":      rungs(3, 3),
		"short":             rungs(1, 3),
		"long":              rungs(6, 3),
		"counts alone":      rungs(2, 0),
	}
}

// kernelPhis are the levels every ladder is asked for: histogram_quantiles
// admits ten.
var kernelPhis = []float64{0, 0.01, 0.5, 0.9, 0.99, 1, -1, 2, math.NaN(), 1.0 / 3}

// ladderQuantiles is a plan that reads kernelPhis off every row of table.
func ladderQuantiles(table, kernel string) *chplan.HistogramQuantiles {
	levels := make([]chplan.HistogramQuantileLevel, len(kernelPhis))
	for i, phi := range kernelPhis {
		levels[i] = chplan.HistogramQuantileLevel{Phi: phi, Label: strconv.Itoa(i)}
	}
	return &chplan.HistogramQuantiles{
		Histogram: &chplan.HistogramQuantile{
			Input: &chplan.Scan{Table: table, Columns: []string{"labels", "counts", "bounds"}, Roles: []chplan.Column{
				{Name: "labels", Role: chplan.RoleAttributes},
				{Name: "counts", Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldBucketCounts},
				{Name: "bounds", Role: chplan.RoleHistogramField, HistogramField: chplan.HistogramFieldExplicitBounds},
			}},
			BucketCountsSigned: true,
			GroupBy:            []chplan.Expr{&chplan.ColumnRef{Name: "labels"}},
			GroupByAliases:     []string{"labels"},
			AttributesColumn:   "labels",
			NativeKernel:       kernel,
		},
		LabelName: "q",
		Levels:    levels,
	}
}

// seedLadders fills table with ladders, each row labelled with its index.
func (s *server) seedLadders(ctx context.Context, t *testing.T, table string, ladders []kernelLadder) {
	t.Helper()
	s.exec(ctx, t, "CREATE OR REPLACE TABLE "+table+
		" (labels Map(String, String), counts Array(Float64), bounds Array(Float64)) ENGINE = MergeTree ORDER BY tuple()")
	batch, err := s.admin.Conn().PrepareBatch(ctx, "INSERT INTO "+table)
	if err != nil {
		t.Fatal(err)
	}
	for i, l := range ladders {
		if err := batch.Append(map[string]string{"id": strconv.Itoa(i)}, l.counts, l.bounds); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatal(err)
	}
}

// kernelBounds are the settings a statement that calls the kernel runs under.
var kernelBounds = clickhouse.Settings{
	chclient.SettingWebAssemblyMaxInputBlockSize: chplan.NativeKernelMaxBlockRows,
	chclient.SettingWebAssemblyMaxFuel:           chplan.NativeKernelMaxFuel,
}

// ladderAnswers runs plan and returns each (ladder, level)'s answer.
func (s *server) ladderAnswers(ctx context.Context, t *testing.T, plan chplan.Node, settings clickhouse.Settings) (map[[2]string]float64, error) {
	t.Helper()
	sql, args, err := chsql.Emit(ctx, plan)
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	rows, err := s.admin.Conn().Query(clickhouse.Context(ctx, clickhouse.WithSettings(settings)), sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	answers := map[[2]string]float64{}
	for rows.Next() {
		var labels map[string]string
		var value float64
		if err := rows.Scan(&labels, &value); err != nil {
			t.Fatal(err)
		}
		answers[[2]string{labels["id"], labels["q"]}] = value
	}
	return answers, rows.Err()
}

// TestNativeKernelQuantile_Ladders compares the kernel with the generated SQL
// over ladders of every kind the guard admits, bit for bit, and requires the
// guard to refuse every other kind.
func TestNativeKernelQuantile_Ladders(t *testing.T) {
	ctx := context.Background()
	const seed = 4948
	ladders := kernelLadders(rand.New(rand.NewPCG(seed, seed)))
	for _, image := range kernelQuantileBuilds {
		t.Run(strings.TrimPrefix(image, "clickhouse/clickhouse-server:"), func(t *testing.T) {
			s := startKernelServer(ctx, t, image)
			s.seedLadders(ctx, t, "ladders", ladders)
			want, err := s.ladderAnswers(ctx, t, ladderQuantiles("ladders", ""), nil)
			if err != nil {
				t.Fatalf("generated SQL: %v", err)
			}
			got, err := s.ladderAnswers(ctx, t, ladderQuantiles("ladders", xcerb.HistogramQuantile.Function()), kernelBounds)
			if err != nil {
				t.Fatalf("kernel: %v", err)
			}
			if len(want) != len(ladders)*len(kernelPhis) || len(got) != len(want) {
				t.Fatalf("%d and %d answers; want %d", len(got), len(want), len(ladders)*len(kernelPhis))
			}
			differences := 0
			for key, w := range want {
				g := got[key]
				if math.Float64bits(g) == math.Float64bits(w) || (math.IsNaN(g) && math.IsNaN(w)) {
					continue
				}
				if differences++; differences <= 5 {
					id, _ := strconv.Atoi(key[0])
					level, _ := strconv.Atoi(key[1])
					t.Errorf("phi %v: kernel %v, generated SQL %v\n%s", kernelPhis[level], g, w, describeLadder(ladders[id]))
				}
			}
			t.Logf("%s: %d of %d answers differ", image, differences, len(want))

			for name, l := range refusedLadders() {
				s.seedLadders(ctx, t, "refused", []kernelLadder{l})
				_, err := s.ladderAnswers(ctx, t, ladderQuantiles("refused", xcerb.HistogramQuantile.Function()), kernelBounds)
				message, ok := chclient.ThrowIfMessage(err)
				if !ok || !strings.Contains(message, chplan.NativeKernelInputMessage) {
					t.Errorf("%s: err = %v; want the guard's refusal", name, err)
				}
			}
		})
	}
}

// describeLadder prints a ladder's shape and its head.
func describeLadder(l kernelLadder) string {
	const shown = 14
	return fmt.Sprintf("%d counts %v, %d bounds %v",
		len(l.counts), l.counts[:min(shown, len(l.counts))], len(l.bounds), l.bounds[:min(shown, len(l.bounds))])
}

// TestNativeKernelQuantile_LargestCall: the most the bounds let one call of the
// kernel hold, NativeKernelMaxBlockRows ladders at the rung cap and every level
// histogram_quantiles admits, runs within them, in blocks the server fills far
// past that. Without the bounds the same statement traps, so each is needed.
func TestNativeKernelQuantile_LargestCall(t *testing.T) {
	ctx := context.Background()
	const rows = 8 * chplan.NativeKernelMaxBlockRows
	for _, image := range kernelQuantileBuilds {
		t.Run(strings.TrimPrefix(image, "clickhouse/clickhouse-server:"), func(t *testing.T) {
			s := startKernelServer(ctx, t, image)
			s.exec(ctx, t, fmt.Sprintf(`CREATE TABLE largest ENGINE = MergeTree ORDER BY tuple() AS SELECT
  map('id', toString(number)) AS labels, arrayMap(i -> 1e13 + 9 * i + number %% 7, range(%d)) AS counts, arrayMap(i -> toFloat64(i), range(%d)) AS bounds
FROM numbers(%d)`, kernelRungCap, kernelRungCap-1, rows))
			plan := ladderQuantiles("largest", xcerb.HistogramQuantile.Function())
			run := func(drop string, more clickhouse.Settings) error {
				settings := clickhouse.Settings{"max_threads": 1, "max_block_size": rows, "preferred_block_size_bytes": 0}
				for name, value := range kernelBounds {
					if name != drop {
						settings[name] = value
					}
				}
				for name, value := range more {
					settings[name] = value
				}
				answers, err := s.ladderAnswers(ctx, t, plan, settings)
				if want := rows * len(kernelPhis); err == nil && len(answers) != want {
					t.Errorf("%d answers; want %d", len(answers), want)
				}
				return err
			}
			if err := run("", nil); err != nil {
				t.Errorf("within the bounds: %v", err)
			}
			if err := run("", clickhouse.Settings{chclient.SettingWebAssemblyMaxFuel: chplan.NativeKernelMaxFuel / 2}); err != nil {
				t.Errorf("at half the fuel: %v; want the bound to leave twice what the largest call takes", err)
			}
			for _, name := range slices.Sorted(maps.Keys(kernelBounds)) {
				if err := run(name, nil); exceptionCode(err) != codeWasmError {
					t.Errorf("without %s: err = %v; want WASM_ERROR", name, err)
				}
			}
		})
	}
}

// TestNativeKernelQuantile_ServerStates takes a server through what can happen
// under a running cerberus whose set still selects the kernel. The answer is
// the generated SQL's in every state: the kernel installed, a profile that pins
// either bound of its calls, a function of the same name with another
// signature, and the function gone, which also asks for a new probe. A probe in
// any state but the first selects no kernel.
func TestNativeKernelQuantile_ServerStates(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC)
	paths := make([]string, 0, 2)
	const query = `histogram_quantile(0.9, sum by (le) (rate(latency_bucket[5m])))`
	paths = append(paths, "/api/v1/query?"+url.Values{"query": {query}, "time": {strconv.FormatInt(at.Unix(), 10)}}.Encode(),
		"/api/v1/query_range?"+url.Values{
			"query": {query}, "step": {"15"},
			"start": {strconv.FormatInt(at.Add(-time.Minute).Unix(), 10)}, "end": {strconv.FormatInt(at.Unix(), 10)},
		}.Encode())
	for _, image := range kernelQuantileBuilds {
		t.Run(strings.TrimPrefix(image, "clickhouse/clickhouse-server:"), func(t *testing.T) {
			s := startKernelServer(ctx, t, image)
			if err := ddl.Apply(ctx, s.admin.Conn(), []ddl.Signal{ddl.Metrics}); err != nil {
				t.Fatalf("%s: apply DDL: %v", s.image, err)
			}
			s.exec(ctx, t, `INSERT INTO otel_metrics_histogram (MetricName, Attributes, TimeUnix, BucketCounts, ExplicitBounds)
SELECT 'latency', map('pod', toString(number % 50)), toDateTime64('2026-01-01 00:00:00', 9) + toIntervalSecond(15 * intDiv(number, 50)),
  arrayMap(i -> toUInt64(intDiv(number, 50) * (i + number % 3)), range(1, 13)), arrayMap(i -> i / 10, range(1, 12))
FROM numbers(50 * 41)`)

			const selection = chopt.SelectionAuto + "," + chopt.FeatureXCerbHistogramQuantile
			set := s.kernelSet(ctx, t, adminUser, selection)
			if !set.Has(chopt.FeatureXCerbHistogramQuantile) {
				t.Fatal("the kernel did not pass its self-check")
			}
			requireNoKernel := func(state, user string) {
				t.Helper()
				if s.kernelSet(ctx, t, user, selection).Has(chopt.FeatureXCerbHistogramQuantile) {
					t.Errorf("%s: a probe still selects the kernel", state)
				}
			}
			client := s.client(t, adminUser, adminPassword, chclient.Config{})
			var probes atomic.Int64
			client.SetUnknownNameHook(func(chclient.UnknownNameRejection) { probes.Add(1) })
			with := kernelMux(client, schema.DefaultOTelMetrics(), set)
			without := kernelMux(client, schema.DefaultOTelMetrics(), s.kernelSet(ctx, t, adminUser, chopt.SelectionAuto))

			want := make([]string, len(paths))
			for i, path := range paths {
				code, body := get(ctx, without, path)
				if code != http.StatusOK || !strings.Contains(body, `"value`) {
					t.Fatalf("GET %s without the kernel: HTTP %d %s", path, code, body)
				}
				want[i] = body
			}
			// require serves every path to user and holds the statements that
			// called the kernel to want, as kernelStatements counts them.
			require := func(state, user string, mux http.Handler, wantStatements map[int32]uint64) {
				t.Helper()
				from := time.Now()
				for i, path := range paths {
					if status, body := get(ctx, mux, path); status != http.StatusOK || body != want[i] {
						t.Errorf("%s: GET %s: HTTP %d\n%s\nwant\n%s", state, path, status, body, want[i])
					}
				}
				if counts := s.kernelStatements(ctx, t, user, from); !maps.Equal(counts, wantStatements) {
					t.Errorf("%s: statements with the kernel by exception code = %v; want %v", state, counts, wantStatements)
				}
			}
			each := func(code int32) map[int32]uint64 { return map[int32]uint64{code: uint64(len(paths))} }

			function := xcerb.HistogramQuantile.Function()
			require("installed", adminUser, with, each(0))
			for user, pinned := range map[string]string{
				"pinned_fuel": chclient.SettingWebAssemblyMaxFuel + " = 100000 CONST",
				"pinned_rows": chclient.SettingWebAssemblyMaxInputBlockSize + " = 65536 CONST",
			} {
				s.constrainedUser(ctx, t, user, pinned)
				require(user, user, kernelMux(s.client(t, user, adminPassword, chclient.Config{}), schema.DefaultOTelMetrics(), set), nil)
				requireNoKernel(user, user)
			}
			s.exec(ctx, t, "DROP FUNCTION "+function)
			s.exec(ctx, t, "CREATE FUNCTION "+function+" LANGUAGE WASM FROM 'xcerb' :: '"+xcerb.HistogramQuantile.Export()+"' "+
				"ARGUMENTS (phis Array(Float64), counts Array(Float64)) RETURNS Array(Float64) "+
				"ABI BUFFERED_V1 DETERMINISTIC SETTINGS serialization_format = 'RowBinary'")
			require("another signature", adminUser, with, each(codeArgumentsDoNotMatch))
			requireNoKernel("another signature", adminUser)
			s.exec(ctx, t, "DROP FUNCTION "+function)
			if probes.Load() != 0 {
				t.Errorf("%d probe(s) asked for before a name was unknown", probes.Load())
			}
			require("dropped", adminUser, with, each(codeUnknownFunction))
			if got := probes.Load(); got != int64(len(paths)) {
				t.Errorf("%d probe(s) asked for by %d statement(s) over an unknown function", got, len(paths))
			}
			requireNoKernel("dropped", adminUser)
		})
	}
}

// codeArgumentsDoNotMatch is ClickHouse's NUMBER_OF_ARGUMENTS_DOESNT_MATCH.
const codeArgumentsDoNotMatch = 42
