//go:build chdb

// chDB-backed proof that a windowed search evaluates each trace it reads
// whole, as reference Tempo evaluates every trace it fetches: a structural
// relation reads its partner spans, its root walk and its closure over the
// request window widened by the maximum trace duration (#4312), and a
// nested-set search numbers each chosen trace over that window and returns
// every matching span of it there (#4313), as does a search ending in by() or
// coalesce() (#4687).
package tempo_test

import (
	"testing"

	"github.com/tsouza/cerberus/internal/schema"
)

// The request windows the cases search, in Unix seconds. lateWindow,
// [2026-05-01 11:00:35, 12:00:00], holds the commit span a5 alone of trace
// d1's spans (drainSeed); drainWindowStart / drainWindowEnd are drainWindow,
// [10:00:00, 11:00:00].
const (
	lateWindowStart  = "1777633235"
	lateWindowEnd    = "1777636800"
	drainWindowStart = "1777629600"
	drainWindowEnd   = "1777633200"
)

// TestSearch_WindowPartners_ChDB pins reference Tempo's answer for each
// search shape whose partner spans, root or numbering lie outside the request
// window, over drainSeed with the default maximum trace duration.
//
// In lateWindow d1's commit span a5 has its ancestors a1 to a3 before the
// window: a positive relation finds them and returns a5, a negated one finds
// them and returns nothing, and a union relation returns both of its sides'
// spans of the chosen trace. In drainWindow the nested-set searches return
// every db span of each chosen trace, a5 at 11:00:40 too, numbered over the
// whole trace: d1 is a1 [1,10] ⟶ a2 [2,7] ⟶ a3 [3,6] ⟶ a5 [4,5], with a4
// [8,9] under a1, and d3 is c1 ⟶ c2 ⟶ c3.
func TestSearch_WindowPartners_ChDB(t *testing.T) {
	srv := newDrainChDBServer(t, schema.DefaultMaxTraceDuration)
	for _, tc := range []struct {
		issue, query, start, end, want string
	}{
		{
			"4312", `{ name = "pay" } >> { name = "commit" }`, lateWindowStart, lateWindowEnd,
			"001: [] 0a5(commit){} m=1",
		},
		{
			"4312", `{ name = "query" } > { name = "commit" }`, lateWindowStart, lateWindowEnd,
			"001: [] 0a5(commit){} m=1",
		},
		{"4312", `{ name = "pay" } !>> { name = "commit" }`, lateWindowStart, lateWindowEnd, ""},
		{"4312", `{ } !>> { name = "commit" }`, lateWindowStart, lateWindowEnd, ""},
		{
			"4312", `{ name = "pay" } &>> { name = "commit" }`, lateWindowStart, lateWindowEnd,
			"001: [] 0a2(pay){} 0a5(commit){} m=2",
		},
		{
			"4313", `{ resource.service.name = "db" } | select(nestedSetParent)`, drainWindowStart, drainWindowEnd,
			"001: [] 0a3{nestedSetParent=i:2,service.name=s:db} 0a5{nestedSetParent=i:3,service.name=s:db} m=2\n" +
				"003: [] 0c3{nestedSetParent=i:2,service.name=s:db} m=1",
		},
		{
			"4313", `{ nestedSetParent < 0 } &>> { resource.service.name = "db" } | select(nestedSetParent)`, drainWindowStart, drainWindowEnd,
			"001: [] 0a1{nestedSetParent=i:-1} 0a3{nestedSetParent=i:2,service.name=s:db} 0a5{nestedSetParent=i:3,service.name=s:db} m=3\n" +
				"003: [] 0c1{nestedSetParent=i:-1} 0c3{nestedSetParent=i:2,service.name=s:db} m=2",
		},
		// The Drilldown structure tab: its BoundedTraceScope gate chooses
		// the traces, and its plan reads them over the widened window.
		{
			"4313", `({ nestedSetParent < 0 } &>> { resource.service.name = "db" }) || ({ nestedSetParent < 0 }) | select(nestedSetParent)`, drainWindowStart, drainWindowEnd,
			"001: [] 0a1{nestedSetParent=i:-1} 0a3{nestedSetParent=i:2,service.name=s:db} 0a5{nestedSetParent=i:3,service.name=s:db} m=3\n" +
				"003: [] 0c1{nestedSetParent=i:-1} 0c3{nestedSetParent=i:2,service.name=s:db} m=2",
		},
		// A search ending in by() or coalesce() regroups its matching spans:
		// each chosen trace returns the spansets of every matching span over
		// the widened window.
		{
			"4687", `{ resource.service.name = "db" } | by(name)`, drainWindowStart, drainWindowEnd,
			"001: [by(name)=s:commit] 0a5(commit){service.name=s:db} m=1 | [by(name)=s:query] 0a3(query){service.name=s:db} m=1\n" +
				"003: [by(name)=s:query] 0c3(query){service.name=s:db} m=1",
		},
		{
			"4687", `{ resource.service.name = "db" } | coalesce()`, drainWindowStart, drainWindowEnd,
			"001: [] 0a3{service.name=s:db} 0a5{service.name=s:db} m=2\n" +
				"003: [] 0c3{service.name=s:db} m=1",
		},
		{
			"4687", `{ resource.service.name = "db" } | by(nestedSetParent)`, drainWindowStart, drainWindowEnd,
			"001: [by(nestedSetParent)=i:2] 0a3{nestedSetParent=i:2,service.name=s:db} m=1 | [by(nestedSetParent)=i:3] 0a5{nestedSetParent=i:3,service.name=s:db} m=1\n" +
				"003: [by(nestedSetParent)=i:2] 0c3{nestedSetParent=i:2,service.name=s:db} m=1",
		},
	} {
		t.Run(tc.issue+"/"+tc.query, func(t *testing.T) {
			if got := renderSearchWindow(t, srv, tc.query, tc.start, tc.end); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}
