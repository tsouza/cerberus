package engine_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
	"github.com/tsouza/cerberus/internal/engine"
	"github.com/tsouza/cerberus/internal/optimizer"
	"github.com/tsouza/cerberus/internal/promql"
	"github.com/tsouza/cerberus/internal/routememo"
	"github.com/tsouza/cerberus/internal/solver"
)

// kernelFunction is the native kernel the plans of these tests call.
const kernelFunction = "xCerbHistogramQuantile_test"

// kernelQuery is a query the kernel answers.
const kernelQuery = `histogram_quantile(0.9, sum by (le) (rate(` + adaptiveClassicMetric + `[5m])))`

// pluralKernelQuery is kernelQuery at two levels.
const pluralKernelQuery = `histogram_quantiles(sum by (le) (rate(` + adaptiveClassicMetric + `[5m])), "q", 0.5, 0.9)`

// kernelLowerers lower classic quantiles to the kernel.
func kernelLowerers() promql.RangeLowerers {
	return promql.RangeLowerers{QuantileRankWalk: promql.KernelQuantileRankWalkLowerer{
		Function: kernelFunction, Fallback: promql.FanoutQuantileRankWalkLowerer{},
	}}
}

// kernelLang lowers kernelQuery to the kernel, with meta.
func kernelLang(t *testing.T, rangeQuery bool, meta engine.Meta) *fakeLang {
	t.Helper()
	return langOf(t, kernelQuery, rangeQuery, meta)
}

// langOf lowers query to the kernel, with meta.
func langOf(t *testing.T, query string, rangeQuery bool, meta engine.Meta) *fakeLang {
	t.Helper()
	plan := lowerPromQLWith(t, kernelLowerers(), query, rangeQuery)
	if !chplan.HasNativeKernel(plan) {
		t.Fatal("the plan calls no kernel")
	}
	return &fakeLang{name: "promql", parseFn: func(context.Context, string) (chplan.Node, engine.Meta, error) {
		return plan, meta, nil
	}}
}

// kernelClient is a ClickHouse whose statements that call the kernel fail with
// kernelErr, when they open or after a row, and whose others answer one row or
// fail with sqlErr.
type kernelClient struct {
	kernelErr, sqlErr error
	midDrain          bool

	mu  sync.Mutex
	ran kernelStatements
}

// kernelStatements are the statements a kernelClient ran.
type kernelStatements struct {
	// kernel are the settings of the statements that call the kernel.
	kernel []map[string]any
	// generated are the statements that do not, settings and charged what each
	// ran under.
	generated []string
	settings  []map[string]any
	charged   []*chclient.DrainByteBudget
}

// statements are the statements c has run so far. A shard that a failed
// sibling cancelled can still be sending its own after the query returned.
func (c *kernelClient) statements() kernelStatements {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ran
}

// kernelClientValue is the value of the one row a statement answers.
const kernelClientValue = 42

func (c *kernelClient) dispatch(ctx context.Context, sql string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	settings := chclient.QuerySettingsFromContext(ctx)
	if strings.Contains(sql, kernelFunction) {
		c.ran.kernel = append(c.ran.kernel, settings)
		return c.kernelErr
	}
	c.ran.settings = append(c.ran.settings, settings)
	c.ran.generated = append(c.ran.generated, sql)
	c.ran.charged = append(c.ran.charged, chclient.DrainByteBudgetFromContext(ctx))
	return c.sqlErr
}

func (c *kernelClient) Query(ctx context.Context, sql string, _ ...any) ([]chclient.Sample, error) {
	if err := c.dispatch(ctx, sql); err != nil {
		return nil, err
	}
	return []chclient.Sample{{Value: kernelClientValue}}, nil
}

func (c *kernelClient) QueryCursor(ctx context.Context, sql string, _ ...any) (chclient.Cursor, error) {
	err := c.dispatch(ctx, sql)
	if err != nil && !c.midDrain {
		return nil, err
	}
	return &kernelCursor{err: err}, nil
}

func (*kernelClient) MaxQueryMemoryBytes() int64 { return 0 }

// kernelCursor streams one row and then reports err.
type kernelCursor struct {
	drainErrCursor
	read bool
	err  error
}

func (c *kernelCursor) Next() bool {
	first := !c.read
	c.read = true
	return first
}
func (c *kernelCursor) Sample() chclient.Sample { return chclient.Sample{Value: kernelClientValue} }
func (c *kernelCursor) Err() error              { return c.err }

// kernelFailures are the errors ClickHouse fails a statement with when the
// kernel it calls does not answer, as chclient returns them.
var kernelFailures = map[string]error{
	"unknown function": &chclient.UnknownNameError{Kind: "function", Name: kernelFunction, Cause: &clickhouse.Exception{Code: 46}},
	"another signature": fmt.Errorf("chclient: query: %w",
		&clickhouse.Exception{Code: 43, Message: "Illegal type Array(UInt8) of argument"}),
	"module gone": &clickhouse.Exception{Code: 674, Message: "WebAssembly function 'x' not found in []"},
	"refused bound": &clickhouse.Exception{
		Code: 452, Message: "Setting " + chclient.SettingWebAssemblyMaxFuel + " should not be changed.",
	},
	"trap or no fuel":   &clickhouse.Exception{Code: 770, Message: "wasm trap: all fuel consumed by WebAssembly"},
	"ladder not in use": &chclient.ThrowIfError{Message: chplan.NativeKernelInputMessage + ": while executing 'FUNCTION throwIf'", Cause: &clickhouse.Exception{Code: 395}},
}

// otherFailures are errors the kernel has no part in.
var otherFailures = map[string]error{
	"memory limit": &chclient.MemoryLimitError{Limit: 1, Cause: &clickhouse.Exception{Code: 241}},
	"other guard":  &chclient.ThrowIfError{Message: chplan.HistogramMergeBudgetMessage, Cause: &clickhouse.Exception{Code: 395}},
	"timeout":      &clickhouse.Exception{Code: 159},
	"transport":    errors.New("connection reset"),
}

// kernelRoute is one way a statement reaches ClickHouse.
type kernelRoute struct {
	name     string
	routed   bool
	midDrain bool
	// run answers kernelQuery as a head does and returns the values it read.
	run func(ctx context.Context, t *testing.T, e *engine.Engine) ([]float64, error)
}

func runEager(rangeQuery bool) func(context.Context, *testing.T, *engine.Engine) ([]float64, error) {
	return func(ctx context.Context, t *testing.T, e *engine.Engine) ([]float64, error) {
		result, err := e.Query(ctx, kernelLang(t, rangeQuery, engine.Meta{IsMetric: true}), kernelQuery)
		if err != nil {
			return nil, err
		}
		return sampleValues(result.Samples), nil
	}
}

// runCursor drains the cursor as the query_range handler does: a failed drain
// drops its rows and asks the result's Retry, and so on for the one it hands
// back.
func runCursor(ctx context.Context, t *testing.T, e *engine.Engine) ([]float64, error) {
	return drainCursor(ctx, e, kernelLang(t, true, engine.Meta{IsMetric: true}))
}

// drainCursor is runCursor over kernelQuery as lang lowers it.
func drainCursor(ctx context.Context, e *engine.Engine, lang engine.Lang) ([]float64, error) {
	result, err := e.QueryCursor(ctx, lang, kernelQuery)
	if err != nil {
		return nil, err
	}
	for {
		var samples []chclient.Sample
		for result.Cursor.Next() {
			samples = append(samples, result.Cursor.Sample())
		}
		err := result.Cursor.Err()
		if err == nil {
			return sampleValues(samples), nil
		}
		if result.Retry == nil {
			return nil, err
		}
		next, retried := result.Retry(context.Background(), err)
		if !retried {
			return nil, err
		}
		result = next
	}
}

func sampleValues(samples []chclient.Sample) []float64 {
	values := make([]float64, len(samples))
	for i, s := range samples {
		values[i] = s.Value
	}
	return values
}

var kernelRoutes = []kernelRoute{
	{name: "eager", run: runEager(false)},
	{name: "eager routed", routed: true, run: runEager(true)},
	{name: "eager routed mid-drain", routed: true, midDrain: true, run: runEager(true)},
	{name: "cursor", run: runCursor},
	{name: "cursor mid-drain", midDrain: true, run: runCursor},
	{name: "cursor routed", routed: true, run: runCursor},
	{name: "cursor routed mid-drain", routed: true, midDrain: true, run: runCursor},
}

// engine returns the engine that serves route from client.
func (route kernelRoute) engine(t *testing.T, client *kernelClient) *engine.Engine {
	t.Helper()
	client.midDrain = route.midDrain
	e := &engine.Engine{Optimizer: optimizer.Default(), Client: client}
	if route.routed {
		cfg := solver.DefaultConfig()
		cfg.Mode = solver.ModeSharded
		if err := cfg.Validate(); err != nil {
			t.Fatalf("solver config: %v", err)
		}
		e.Solver = solver.New(cfg, engine.ChsqlEmitter{}, solver.ExecDeps{Client: client})
	}
	return e
}

// drainBudget is the byte budget kernel tests run requests under.
const drainBudget = 1 << 20

// TestNativeKernel_FailureIsAnsweredByTheGeneratedSQL: on every route, a
// kernel that does not answer costs the query nothing but the attempt. The
// generated SQL runs once, without the kernel's settings and under a drain
// budget no row of the failed attempt was charged to, and its rows alone are
// the answer.
func TestNativeKernel_FailureIsAnsweredByTheGeneratedSQL(t *testing.T) {
	t.Parallel()
	for _, route := range kernelRoutes {
		for name, failure := range kernelFailures {
			t.Run(route.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				client := &kernelClient{kernelErr: failure}
				budget := chclient.NewDrainByteBudget(drainBudget)
				values, err := route.run(chclient.WithDrainByteBudget(context.Background(), budget), t, route.engine(t, client))
				if err != nil {
					t.Fatalf("err = %v; want the generated SQL's answer", err)
				}
				ran := client.statements()
				if len(ran.kernel) == 0 {
					t.Fatal("the kernel was not called")
				}
				if len(ran.settings) == 0 || (len(ran.settings) == 1) == route.routed {
					t.Fatalf("%d generated statement(s) ran, routed = %v", len(ran.settings), route.routed)
				}
				if len(values) != len(ran.settings) || slices.ContainsFunc(values, func(v float64) bool { return v != kernelClientValue }) {
					t.Errorf("answer = %v; want one row of each of the %d generated statement(s)", values, len(ran.settings))
				}
				for i, settings := range ran.settings {
					for _, name := range []string{chclient.SettingWebAssemblyMaxInputBlockSize, chclient.SettingWebAssemblyMaxFuel} {
						if _, stamped := settings[name]; stamped {
							t.Errorf("a statement that calls no kernel carries %s", name)
						}
					}
					if b := ran.charged[i]; b == nil || b == budget {
						t.Errorf("the generated statement runs under budget %p; want a fresh one", b)
					}
				}
			})
		}
	}
}

// TestNativeKernel_AnswersWithinItsBounds: a kernel that answers is the whole
// query, and every statement that calls it carries the bounds of one call.
func TestNativeKernel_AnswersWithinItsBounds(t *testing.T) {
	t.Parallel()
	for _, route := range kernelRoutes {
		t.Run(route.name, func(t *testing.T) {
			t.Parallel()
			client := &kernelClient{}
			if _, err := route.run(context.Background(), t, route.engine(t, client)); err != nil {
				t.Fatal(err)
			}
			ran := client.statements()
			if len(ran.kernel) == 0 || len(ran.settings) != 0 {
				t.Fatalf("%d statement(s) called the kernel and %d did not", len(ran.kernel), len(ran.settings))
			}
			for _, settings := range ran.kernel {
				if got := settings[chclient.SettingWebAssemblyMaxInputBlockSize]; got != chplan.NativeKernelMaxBlockRows {
					t.Errorf("%s = %v; want %d", chclient.SettingWebAssemblyMaxInputBlockSize, got, chplan.NativeKernelMaxBlockRows)
				}
				if got := settings[chclient.SettingWebAssemblyMaxFuel]; got != chplan.NativeKernelMaxFuel {
					t.Errorf("%s = %v; want %d", chclient.SettingWebAssemblyMaxFuel, got, chplan.NativeKernelMaxFuel)
				}
			}
		})
	}
}

// TestNativeKernel_PluralIsBounded: a histogram_quantiles statement calls the
// kernel within the same bounds.
func TestNativeKernel_PluralIsBounded(t *testing.T) {
	t.Parallel()
	client := &kernelClient{}
	e := &engine.Engine{Optimizer: optimizer.Default(), Client: client}
	if _, err := e.Query(context.Background(), langOf(t, pluralKernelQuery, false, engine.Meta{IsMetric: true}), pluralKernelQuery); err != nil {
		t.Fatal(err)
	}
	ran := client.statements()
	if len(ran.kernel) != 1 {
		t.Fatalf("%d statement(s) called the kernel; want 1", len(ran.kernel))
	}
	settings := ran.kernel[0]
	if settings[chclient.SettingWebAssemblyMaxInputBlockSize] != chplan.NativeKernelMaxBlockRows ||
		settings[chclient.SettingWebAssemblyMaxFuel] != chplan.NativeKernelMaxFuel {
		t.Errorf("settings = %v; want the kernel's bounds", settings)
	}
}

// TestNativeKernel_AnsweredFailureIsLoggedOnce: a query its generated SQL
// answered logs one warning that says why the kernel did not, and is never
// logged as a failed query. It reads the process's logger, so it is not
// parallel.
func TestNativeKernel_AnsweredFailureIsLoggedOnce(t *testing.T) {
	for _, route := range kernelRoutes {
		t.Run(route.name, func(t *testing.T) {
			logged := withCapturedDefaultLog(t)
			client := &kernelClient{kernelErr: kernelFailures["trap or no fuel"]}
			if _, err := route.run(context.Background(), t, route.engine(t, client)); err != nil {
				t.Fatal(err)
			}
			records := decodeLogRecords(t, logged)
			if failed := findQueryFailureRecords(records); len(failed) != 0 {
				t.Errorf("an answered query is logged as failed: %v", failed)
			}
			warnings := 0
			for _, r := range records {
				if r["level"] == "WARN" && strings.HasPrefix(fmt.Sprint(r["msg"]), "engine: a native kernel did not answer") {
					warnings++
					if !strings.Contains(fmt.Sprint(r["err"]), "all fuel consumed") {
						t.Errorf("the warning does not carry the cause: %v", r)
					}
				}
			}
			if warnings != 1 {
				t.Errorf("%d warning(s) about the kernel; want 1", warnings)
			}
		})
	}
}

// mapCastLang is a Lang whose statements cast a sorted map back to its type.
type mapCastLang struct{ *fakeLang }

func (mapCastLang) EmitSchemaStrategies(context.Context) chsql.SchemaStrategies {
	return chsql.SchemaStrategies{CanonicalMapTypeCast: true}
}

// TestNativeKernel_FallbackRendersUnderTheLangsStrategies: the generated SQL is
// the same statement whether the kernel fails at open, under the request's
// context, or mid-drain, under the drain's.
func TestNativeKernel_FallbackRendersUnderTheLangsStrategies(t *testing.T) {
	t.Parallel()
	generated := func(midDrain bool, wrap func(*fakeLang) engine.Lang) string {
		client := &kernelClient{kernelErr: kernelFailures["trap or no fuel"], midDrain: midDrain}
		e := &engine.Engine{Optimizer: optimizer.Default(), Client: client}
		if _, err := drainCursor(context.Background(), e, wrap(kernelLang(t, true, engine.Meta{IsMetric: true}))); err != nil {
			t.Fatal(err)
		}
		ran := client.statements()
		if len(ran.generated) != 1 {
			t.Fatalf("%d generated statement(s) ran; want 1", len(ran.generated))
		}
		return ran.generated[0]
	}
	mapCast := func(l *fakeLang) engine.Lang { return mapCastLang{l} }
	atOpen, midDrain := generated(false, mapCast), generated(true, mapCast)
	if atOpen == generated(false, func(l *fakeLang) engine.Lang { return l }) {
		t.Fatal("the statement does not depend on the strategies")
	}
	if atOpen != midDrain {
		t.Errorf("mid-drain fallback:\n%s\nwant the one at open:\n%s", midDrain, atOpen)
	}
}

// TestNativeKernel_MemoRetryFallsBackToo: route A runs out of memory while the
// kernel answers it, the route memo sends the plan again in shards, and the
// kernel fails there. The generated SQL answers the query.
func TestNativeKernel_MemoRetryFallsBackToo(t *testing.T) {
	t.Parallel()
	outOfMemory := &chclient.MemoryLimitError{Limit: 1, Cause: &clickhouse.Exception{Code: 241}}
	cfg := solver.DefaultConfig()
	cfg.Mode = solver.ModeAuto
	cfg.MinFanout = 1_000_000 // only the memo routes
	if err := cfg.Validate(); err != nil {
		t.Fatalf("solver config: %v", err)
	}
	routeA := &kernelClient{kernelErr: outOfMemory, midDrain: true}
	shards := &kernelClient{kernelErr: kernelFailures["trap or no fuel"], midDrain: true}
	e := &engine.Engine{
		Optimizer: optimizer.Default(), Client: routeA, RouteMemo: routememo.New(time.Minute),
		Solver: solver.New(cfg, engine.ChsqlEmitter{}, solver.ExecDeps{Client: shards}),
	}
	// The memo retries once enough failures agree; the ones before are the
	// query's own.
	for attempt := 1; ; attempt++ {
		values, err := runCursor(context.Background(), t, e)
		if attempt < routememo.MinCorroboratingFailures {
			if !errors.Is(err, outOfMemory) || len(shards.statements().kernel) != 0 {
				t.Fatalf("attempt %d: err = %v after %d shard(s); want route A's own", attempt, err, len(shards.statements().kernel))
			}
			continue
		}
		if err != nil || !slices.Equal(values, []float64{kernelClientValue}) {
			t.Fatalf("answer = %v, err = %v; want the generated SQL's row", values, err)
		}
		break
	}
	if len(shards.statements().kernel) == 0 {
		t.Error("the memo's retry did not run the kernel in shards")
	}
	if n := len(routeA.statements().settings) + len(shards.statements().settings); n != 1 {
		t.Errorf("%d generated statement(s) ran; want 1", n)
	}
}

// TestNativeKernel_OtherFailuresAreTheQuerys: an error the kernel has no part
// in fails the query as it does without a kernel, and the generated SQL's own
// error is the one a query that fell back to it reports.
func TestNativeKernel_OtherFailuresAreTheQuerys(t *testing.T) {
	t.Parallel()
	for _, route := range kernelRoutes {
		for name, failure := range otherFailures {
			t.Run(route.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				client := &kernelClient{kernelErr: failure}
				if _, err := route.run(context.Background(), t, route.engine(t, client)); !errors.Is(err, failure) {
					t.Errorf("err = %v; want %v", err, failure)
				}
				if len(client.statements().settings) != 0 {
					t.Error("the generated SQL ran after an error that is not the kernel's")
				}

				client = &kernelClient{kernelErr: kernelFailures["trap or no fuel"], sqlErr: failure}
				if _, err := route.run(context.Background(), t, route.engine(t, client)); !errors.Is(err, failure) {
					t.Errorf("after the fallback: err = %v; want the generated SQL's %v", err, failure)
				}
			})
		}
	}
}

// TestNativeKernel_SideStatements: the statements a request runs before its
// main one fall back like it.
func TestNativeKernel_SideStatements(t *testing.T) {
	t.Parallel()
	client := &kernelClient{kernelErr: kernelFailures["unknown function"]}
	var read []float64
	meta := engine.Meta{IsMetric: true, Guards: []engine.Guard{{
		Name:  "k",
		Plan:  lowerPromQLWith(t, kernelLowerers(), kernelQuery, false),
		Check: func(values []float64) error { read = values; return nil },
	}}}
	e := &engine.Engine{Optimizer: optimizer.Default(), Client: client}
	if _, err := e.Query(context.Background(), kernelLang(t, false, meta), kernelQuery); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(read, []float64{kernelClientValue}) {
		t.Errorf("the guard read %v; want the generated SQL's row", read)
	}
	const statements = 2 // the guard's and the query's
	ran := client.statements()
	if len(ran.kernel) != statements || len(ran.settings) != statements {
		t.Errorf("%d kernel and %d generated statement(s); want %d of each", len(ran.kernel), len(ran.settings), statements)
	}
}
