package schema

import (
	"slices"
	"sync/atomic"
)

// BucketBoundLabel is the label a Prometheus classic-histogram bucket series
// carries its upper bound in.
const BucketBoundLabel = "le"

// LeIndex records which metrics tables the stored-`le` skip index serves. The
// index, idx_attr_le (internal/schema/ddl), is a set index over
//
//	if(mapContainsKey(Attributes, 'le') OR mapContainsKey(ResourceAttributes, 'le'), MetricName, '')
//
// and serves a table once it exists there and no MATERIALIZE INDEX of it is
// pending: from then on `<expression> IN (<names>)` reads no row of a metric
// whose rows carry no `le`. The PromQL read path asks it whether a
// plain-named selector's rows carry `le` only over tables it serves.
//
// The zero value, and a nil *LeIndex, serve no table and have none pending.
// Its methods are safe for concurrent use: the schema apply's follow-up
// stores the tables as their backfills finish while queries read them.
type LeIndex struct {
	state atomic.Pointer[leIndexState]
}

// leIndexState is one snapshot of a LeIndex.
type leIndexState struct {
	served, pending []string
}

// Serves reports whether the index serves table.
func (x *LeIndex) Serves(table string) bool {
	if x == nil {
		return false
	}
	state := x.state.Load()
	return state != nil && slices.Contains(state.served, table)
}

// Pending returns the tables the index is added to but does not serve yet;
// empty, never nil, when there are none.
func (x *LeIndex) Pending() []string {
	if x == nil {
		return []string{}
	}
	state := x.state.Load()
	if state == nil || len(state.pending) == 0 {
		return []string{}
	}
	return slices.Clone(state.pending)
}

// Store records the tables the index serves and those still pending.
func (x *LeIndex) Store(served, pending []string) {
	x.state.Store(&leIndexState{served: slices.Clone(served), pending: slices.Clone(pending)})
}
