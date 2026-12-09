package chplan

// SearchTraceLimit bounds a Tempo /api/search row source to the N newest
// traces, pushing the request's `limit` into SQL so the handler drains only
// those traces' spans instead of every matching row.
//
// It exists because /api/search groups spans into per-trace summaries in Go
// and only then truncates to `limit` (see internal/api/tempo/handler.go
// toTraceSummaries / TruncateSummaries): for a wide window the full match set
// is buffered first, OOMing the process before the limit ever bites. The
// emitter ranks traces by start time (min span Timestamp), descending, with a
// TraceId-ascending tie-break — exactly sortSummariesStartDesc's order — and
// keeps the top TraceLimit, so the SQL-selected set equals the set
// TruncateSummaries would have kept (no wire-shape change, just a bounded
// drain).
//
// The node wraps the lowered plain-search row source — a bare Scan (`{}`) or
// Filter(Scan) (`{ <matchers> }`), with the request time window folded into
// the predicate. Its trace-ID and timestamp input drivers are the uniquely
// named RoleTraceID and RoleTimestamp columns in Input.RowType; they are not
// properties of this pass-through node. The emitter rejects an open or
// ambiguous input schema, a missing or unnamed driver, and TraceLimit <= 0.
// Lowering only constructs the node with a closed schema and a positive limit.
//
// Rank, when set, is the row source the traces are ranked over, and Input is
// then the row source drained for the ranked traces: Rank reads the matching
// spans inside the request window and Input the same matching spans over the
// window widened by the maximum trace duration, so the window chooses the
// traces and each chosen trace returns its matching spans outside the window
// too. Rank carries the same closed schema and driver columns as Input. A nil
// Rank ranks over Input itself.
//
// Complement, set only beside a Rank, is the matching spans over the widened
// window again, with every predicate the ranking applies: when fewer than
// TraceLimit traces have a matching span inside the request window, the
// newest traces of Complement that overlap the request window (Overlap) take
// the remaining places, and Input returns their matching spans too. The
// choice is ChosenTraces' (Choice).
//
// L1 (fat-trace): the node bounds the trace COUNT, not the spans-per-trace.
// A single trace with millions of matched spans still drains every matched
// span into the handler's per-trace SpanSet. This per-trace span fan-out is
// intentionally uncapped per the Matched parity contract: SpanSet.Matched is
// the uncapped total matched-span count, which the tempo compatibility differ
// (compatibility/tempo/driver/differ.go compareSpanSets) asserts byte-exact
// against reference Tempo — an SQL `LIMIT k BY TraceId` would cap the rows the
// handler sees and so cap Matched, breaking that parity. Process memory for a
// pathological fat trace is instead bounded by chclient.MaxQuerySamples (the
// query.maxSamples knob): crossing it aborts the row drain with a 422
// TooManySamplesError rather than growing the heap without limit. The fix is
// the same row-drain backstop a wide fat result set leans on — not a distinct
// unbounded path — so the trace-count bound deliberately leaves it alone.
type SearchTraceLimit struct {
	Input      Node
	Rank       Node
	TraceLimit int64
	Complement Node
	Overlap    TraceOverlap
}

func (*SearchTraceLimit) planNode() {}

// Children returns Input, followed by Rank and Complement when they are set.
func (n *SearchTraceLimit) Children() []Node {
	out := []Node{n.Input}
	if n.Rank != nil {
		out = append(out, n.Rank)
	}
	if n.Complement != nil {
		out = append(out, n.Complement)
	}
	return out
}

// Choice is the ChosenTraces the node restricts Input to: the TraceLimit
// newest traces of RankSource, complemented from Complement when it is set.
// traceID and timestamp are the drivers' physical names, which the emitter
// reads off Input's row schema.
func (n *SearchTraceLimit) Choice(traceID, timestamp string) *ChosenTraces {
	overlap := n.Overlap
	overlap.TraceIDColumn = traceID
	return &ChosenTraces{
		Rank:            n.RankSource(),
		Complement:      n.Complement,
		TraceLimit:      n.TraceLimit,
		Overlap:         overlap,
		TimestampColumn: timestamp,
	}
}

// RankSource is the row source the traces are ranked over: Rank when set,
// Input otherwise.
func (n *SearchTraceLimit) RankSource() Node {
	if n.Rank != nil {
		return n.Rank
	}
	return n.Input
}

func (n *SearchTraceLimit) Equal(other Node) bool {
	o, ok := other.(*SearchTraceLimit)
	if !ok {
		return false
	}
	if (n.Rank == nil) != (o.Rank == nil) || (n.Rank != nil && !n.Rank.Equal(o.Rank)) {
		return false
	}
	if (n.Complement == nil) != (o.Complement == nil) || (n.Complement != nil && !n.Complement.Equal(o.Complement)) {
		return false
	}
	return n.TraceLimit == o.TraceLimit && n.Overlap == o.Overlap &&
		n.Input.Equal(o.Input)
}
