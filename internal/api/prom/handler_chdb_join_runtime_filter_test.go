//go:build chdb

package prom_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/choptwire"
	"github.com/tsouza/cerberus/internal/schema"
)

// TestJoinRuntimeFilterConditionCache_ChDB runs pairs of vector matches that
// share their left operand on one chDB session, as a production deployment on
// the substrate's build would: through the handler wired with the settings
// rules of the optimization set resolved against the session's own version.
// The substrate's build carries the join runtime-filter defect (#4788), where
// the first join's runtime filter empties the shared left read's granule and
// the condition cache would keep that verdict for the second. Every second
// query answers what the Prometheus reference answers, and no case drops the
// cache in between.
func TestJoinRuntimeFilterConditionCache_ChDB(t *testing.T) {
	seed, series := vmSeed(t)
	client := chclienttest.NewChDB(t)
	client.Seed(t, seed)
	server, version := newResolvedServer(t, client)
	if !chopt.KnownShapeDefect(chopt.ShapeDefectJoinRuntimeFilterConditionCache, version) {
		t.Fatalf("premise: the chDB substrate %s must carry the join runtime-filter defect", version)
	}

	at := vmSeedStart.Add(5 * time.Minute)
	client.Seed(t, "SYSTEM DROP QUERY CONDITION CACHE")
	for _, pair := range [][2]string{
		// The issue's reproduction, then a default match: an INNER JOIN on
		// the label set alone, whose first query matches nothing.
		{`dup_b + on(job) group_left dup_a`, `dup_b + on(job) group_left dup_c`},
		{`dup_b + dup_a`, `dup_b + dup_b`},
		{`inc_a + on(job, extra) dup_a`, `inc_a + on(job, extra) inc_a`},
	} {
		for _, expr := range pair {
			assertVectorMatchingParity(t, server.URL, series, vmQuery{expr: expr, start: at, end: at})
		}
	}
}

// newResolvedServer serves client through a prom handler wired the way a
// production deployment on the substrate's build is: with the settings
// rules of the optimization set resolved against the session's own version,
// which it returns.
func newResolvedServer(t *testing.T, client *chclienttest.Client) (*httptest.Server, chopt.Version) {
	t.Helper()
	return newResolvedServerWith(t, client, false)
}

// newResolvedServerWith is newResolvedServer, with the native lowerers the
// substrate's resolved optimizations select installed when lowered is set,
// as cmd/cerberus installs them on a server whose canary admits the
// experimental timeSeries*ToGrid family.
func newResolvedServerWith(t *testing.T, client *chclienttest.Client, lowered bool) (*httptest.Server, chopt.Version) {
	t.Helper()
	versions, err := client.QueryStrings(context.Background(), "SELECT version()")
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the substrate's version: %v %v", versions, err)
	}
	version, ok := chopt.ParseVersion(versions[0])
	if !ok {
		t.Fatalf("parse the substrate's version %q", versions[0])
	}
	cfg := chopt.Config{Optimizations: chopt.SelectionAuto, Mode: chopt.Enforcing}
	if lowered {
		// chDB runs the experimental timeSeries*ToGrid family, which the boot
		// canary confirms on a server.
		cfg.Capability = chopt.CapabilityAvailable
	}
	set, _, err := chopt.Resolve(cfg, version)
	if err != nil {
		t.Fatalf("resolve the optimizations for %s: %v", version, err)
	}
	handler := prom.New(client, schema.DefaultOTelMetrics(), nil)
	handler.Engine.SetSettings(choptwire.SettingsRules(set, schema.DefaultOTelMetrics(), schema.DefaultOTelTraces(), schema.DefaultOTelLogs()))
	if lowered {
		handler.SetLowerers(choptwire.RangeLowerers(set))
	}
	mux := http.NewServeMux()
	handler.Mount(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, version
}
