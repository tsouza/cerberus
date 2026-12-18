package regression

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// `ch-server-safety-shard (rest)` (strict-scan.yml) was cancelled at its job
// timeout with every test passing (#4400). The leg pulls about a dozen pinned
// ClickHouse images from the ghcr.io mirror through `_pull-retry`'s bounded
// pool, then runs test/chserver. The pulls usually take about 2 minutes; on a slow registry
// they took 9 to 13.5, and with the job's one budget shared between the two,
// a slow pull spent the time the tests needed.
//
// The shard therefore pulls in a step of its own (`just ch-server-safety-pull`),
// under a step budget, and runs the tests in the next step, under another:
// `just --no-deps ch-server-safety-integration`, whose one dependency is that
// pull, so a local `just ch-server-safety-integration` still pulls first. These
// tests pin the properties that make the split hold:
//
//   - the pull and the tests are separate steps, pull first; the test step
//     skips the recipe's dependencies, the pull is its only dependency, and its
//     own body pulls nothing, so a pull can only spend the pull step's budget;
//   - the pull step's budget holds the slowest pull phase measured;
//   - the test step's budget leaves `go test -timeout` room to fire first and
//     its goroutine dump room to reach the log (abortReportingMargin,
//     go_test_timeout_budget_test.go), so a hanging test is still stopped by a
//     bound and reported as a failure; and
//   - the job's budget holds the setup steps and both step budgets end to end,
//     so neither step is cut short by the job.
const (
	chServerSafetyWorkflowPath = ".github/workflows/strict-scan.yml"
	chServerSafetyShardJobID   = "ch-server-safety-shard"
	chServerSafetyPullRecipe   = "ch-server-safety-pull"
	chServerSafetyTestRecipe   = "ch-server-safety-integration"

	// justNoDepsFlag makes just run a recipe without its dependencies.
	justNoDepsFlag = "--no-deps"

	// imagePullRecipe is the recipe every image pull in the Justfiles goes
	// through (justfile_pull_retry_test.go).
	imagePullRecipe = "_pull-retry"

	// slowestShardPullPhase is the longest pull phase measured on the shard:
	// 13.5 minutes from the first `docker pull` to `go test`, strict-scan run
	// 49790784632, attempt 1. Healthy pull phases take 1.3 to 2.8 minutes.
	slowestShardPullPhase = 13*time.Minute + 30*time.Second

	// shardSetupAllowance is the time the shard's steps before the pulls may
	// take: the checkout, the disk reclaim, Go, just and the registry login.
	// They took 3 to 7 minutes in the runs measured.
	shardSetupAllowance = 10 * time.Minute
)

// shardStepRe matches a step that invokes one of the two shard recipes,
// capturing just's flags and the recipe name.
var shardStepRe = regexp.MustCompile(`\bjust\s+((?:-\S+\s+)*)(` + regexp.QuoteMeta(chServerSafetyPullRecipe) + `|` +
	regexp.QuoteMeta(chServerSafetyTestRecipe) + `)(?:\s|$)`)

// stepBudget reads a step's or job's `timeout-minutes`, failing when it is
// absent or not a literal number of minutes.
func stepBudget(t *testing.T, where string, v any) time.Duration {
	t.Helper()
	m, ok := v.(int)
	if !ok || m <= 0 {
		t.Fatalf("%s: timeout-minutes = %v; want a positive literal number of minutes", where, v)
	}
	return time.Duration(m) * time.Minute
}

func TestCHServerSafetyShardPullsUnderItsOwnBudget(t *testing.T) {
	t.Parallel()

	wf, ok := readStallWorkflows(t)[chServerSafetyWorkflowPath]
	if !ok {
		t.Fatalf("no workflow %s", chServerSafetyWorkflowPath)
	}
	job, ok := wf.Jobs[chServerSafetyShardJobID]
	if !ok {
		t.Fatalf("%s: no job %q", chServerSafetyWorkflowPath, chServerSafetyShardJobID)
	}
	where := fmt.Sprintf("%s job %q", chServerSafetyWorkflowPath, chServerSafetyShardJobID)

	stepAt := map[string]int{}
	stepFlags := map[string][]string{}
	for i, s := range job.Steps {
		m := shardStepRe.FindStringSubmatch(s.Run)
		if m == nil {
			continue
		}
		if _, dup := stepAt[m[2]]; dup {
			t.Fatalf("%s: more than one step runs `just %s`", where, m[2])
		}
		stepAt[m[2]] = i
		stepFlags[m[2]] = strings.Fields(m[1])
	}
	pullAt, pullOK := stepAt[chServerSafetyPullRecipe]
	testAt, testOK := stepAt[chServerSafetyTestRecipe]
	if !pullOK || !testOK {
		t.Fatalf("%s: want one step running `just %s` and one running `just %s`; found %v",
			where, chServerSafetyPullRecipe, chServerSafetyTestRecipe, stepAt)
	}
	if pullAt >= testAt {
		t.Errorf("%s: the pull step (%d) must run before the test step (%d)", where, pullAt, testAt)
	}
	if !slices.Contains(stepFlags[chServerSafetyTestRecipe], justNoDepsFlag) {
		t.Errorf("%s: the test step runs `just %s` without %s, so it pulls again inside the test step's budget",
			where, chServerSafetyTestRecipe, justNoDepsFlag)
	}

	d := justDump(t)
	if body := justRecipeBodyWithDeps(t, chServerSafetyPullRecipe); !strings.Contains(body, "just "+imagePullRecipe) {
		t.Errorf("recipe %s does not pull through `just %s`:\n%s", chServerSafetyPullRecipe, imagePullRecipe, body)
	}
	testRecipe := d.recipe(t, chServerSafetyTestRecipe)
	if deps := testRecipe.dependencyNames(); !slices.Equal(deps, []string{chServerSafetyPullRecipe}) {
		t.Errorf("recipe %s depends on %q; want only %s, the dependency %s skips in CI",
			chServerSafetyTestRecipe, deps, chServerSafetyPullRecipe, justNoDepsFlag)
	}
	if body := testRecipe.bodyText(t); strings.Contains(body, imagePullRecipe) {
		t.Errorf("recipe %s pulls images in its own body, so a slow pull spends the test step's budget:\n%s",
			chServerSafetyTestRecipe, body)
	}

	pullBudget := stepBudget(t, where+" pull step", job.Steps[pullAt].TimeoutMinutes)
	testBudget := stepBudget(t, where+" test step", job.Steps[testAt].TimeoutMinutes)
	jobBudget := stepBudget(t, where, job.TimeoutMinutes)

	if pullBudget < slowestShardPullPhase {
		t.Errorf("%s: the pull step's %s does not hold the slowest pull phase measured, %s",
			where, pullBudget, slowestShardPullPhase)
	}

	cmds := goTestCommands(t, chServerSafetyTestRecipe)
	if len(cmds) != 1 {
		t.Fatalf("recipe %s runs %d `go test` commands; want 1: %q", chServerSafetyTestRecipe, len(cmds), cmds)
	}
	match := goTestTimeoutRe.FindStringSubmatch(cmds[0])
	if match == nil {
		t.Fatalf("recipe %s: `go test` declares no -timeout, so a hanging test has no bound of its own: %s",
			chServerSafetyTestRecipe, cmds[0])
	}
	goTimeout, err := resolveGoTestTimeout(match[1], d.resolvedStringAssignments())
	if err != nil {
		t.Fatalf("recipe %s: %v", chServerSafetyTestRecipe, err)
	}
	if goTimeout+abortReportingMargin > testBudget {
		t.Errorf("%s: `go test -timeout %s` plus %s for the abort's goroutine dump exceeds the test step's %s, "+
			"so the step can be cut short before the dump says where a test hung", where, goTimeout, abortReportingMargin, testBudget)
	}

	if need := shardSetupAllowance + pullBudget + testBudget; jobBudget < need {
		t.Errorf("%s: the job's %s does not hold %s of setup, the pull step's %s and the test step's %s (%s), "+
			"so a slow pull can still cancel tests that pass", where, jobBudget, shardSetupAllowance, pullBudget, testBudget, need)
	}
}
