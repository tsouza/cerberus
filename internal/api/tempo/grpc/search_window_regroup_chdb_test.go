//go:build chdb

// chDB-backed gRPC counterpart of the tempo package's
// TestSearch_WindowPartners_ChDB rows for #4687: a windowed search ending in
// by() or coalesce() chooses its traces from their matching spans inside the
// request window and returns, for each chosen trace, the spansets of every
// matching span over the window widened by the maximum trace duration, as
// reference Tempo returns them for a trace that overlaps the window.
package grpc_test

import (
	"context"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/chclienttest"
)

// regroupWindowSeed holds two traces around [2026-05-01 10:00, 11:00]: d1
// with a db span a3 (query) inside the window and a db span a5 (commit) at
// 11:00:40 after it, and d3 wholly inside it with one db span c3 (query).
const regroupWindowSeed = stageEnvelopeDDL + `
INSERT INTO otel_traces VALUES
    (toDateTime64('2026-05-01 10:59:00', 9), 'd1000000000000000000000000000001', '00000000000000a1', '',                 'checkout', 'Server',   'frontend', map('service.name', 'frontend'), map(), 1, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 10:59:30', 9), 'd1000000000000000000000000000001', '00000000000000a2', '00000000000000a1', 'pay',      'Internal', 'backend',  map('service.name', 'backend'),  map(), 1, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 10:59:50', 9), 'd1000000000000000000000000000001', '00000000000000a3', '00000000000000a2', 'query',    'Client',   'db',       map('service.name', 'db'),       map(), 1, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 11:00:40', 9), 'd1000000000000000000000000000001', '00000000000000a5', '00000000000000a3', 'commit',   'Client',   'db',       map('service.name', 'db'),       map(), 1, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 10:10:00', 9), 'd3000000000000000000000000000003', '00000000000000c1', '',                 'checkout', 'Server',   'frontend', map('service.name', 'frontend'), map(), 1, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 10:10:10', 9), 'd3000000000000000000000000000003', '00000000000000c2', '00000000000000c1', 'pay',      'Internal', 'backend',  map('service.name', 'backend'),  map(), 1, 'Unset', '', '', ''),
    (toDateTime64('2026-05-01 10:10:20', 9), 'd3000000000000000000000000000003', '00000000000000c3', '00000000000000c2', 'query',    'Client',   'db',       map('service.name', 'db'),       map(), 1, 'Unset', '', '', '');`

func TestSearchWindowRegroupDrain_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, regroupWindowSeed)
	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)
	start := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	for _, tc := range []struct{ query, want string }{
		{
			`{ resource.service.name = "db" } | by(name)`,
			"001: [by(name)=s:commit] 0a5(commit){service.name=s:db} m=1 | [by(name)=s:query] 0a3(query){service.name=s:db} m=1\n" +
				"003: [by(name)=s:query] 0c3(query){service.name=s:db} m=1",
		},
		{
			`{ resource.service.name = "db" } | coalesce()`,
			"001: [] 0a3{service.name=s:db} 0a5{service.name=s:db} m=2\n" +
				"003: [] 0c3{service.name=s:db} m=1",
		},
		{
			`{ resource.service.name = "db" } | by(nestedSetParent)`,
			"001: [by(nestedSetParent)=i:2] 0a3{nestedSetParent=i:2,service.name=s:db} m=1 | [by(nestedSetParent)=i:3] 0a5{nestedSetParent=i:3,service.name=s:db} m=1\n" +
				"003: [by(nestedSetParent)=i:2] 0c3{nestedSetParent=i:2,service.name=s:db} m=1",
		},
	} {
		t.Run(tc.query, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if got := grpcRenderSearchWindow(ctx, t, client, tc.query, start, end); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}
