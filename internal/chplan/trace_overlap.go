package chplan

import "slices"

// TraceOverlap is the question a windowed TraceQL search asks of a trace to
// decide whether it evaluates it: does the trace's extent overlap the
// statement window? Reference Tempo fetches every trace whose start is at or
// before the window's end and whose end is at or after the window's start,
// then evaluates the query over all of its spans. A trace's start is the
// earliest start of its spans and its end the latest end (start plus
// duration) of its spans.
//
// The extent is read from the spans themselves over the trace window, W
// widened by the configured maximum trace duration on both sides: a trace no
// longer than that duration which overlaps W lies wholly inside it. Reading
// the end from each span's own duration finds a trace whose spans all start
// before W but one of which ends inside it.
//
// Every bound is a unix-nanosecond instant, both ends inclusive; 0 leaves
// that side unbounded.
type TraceOverlap struct {
	SpansTable      string
	TraceIDColumn   string
	TimestampColumn string
	DurationColumn  string
	// WindowStartNano and WindowEndNano bound the statement window W a trace
	// must overlap.
	WindowStartNano, WindowEndNano int64
	// TraceStartNano and TraceEndNano bound the trace window W+ a trace's
	// extent is read over.
	TraceStartNano, TraceEndNano int64
}

// The aliases TraceOverlap.Of gives each trace's earliest span start and
// latest span end.
const (
	traceOverlapStartAlias = "_cerb_trace_start_ns"
	traceOverlapEndAlias   = "_cerb_trace_end_ns"
)

// Of is the membership test `TraceId IN (...)` of the traces of candidates
// whose extent overlaps W: candidates is a row source carrying its trace ids
// in candidateTraceID, and only its traces' extents are read, from the spans
// table over W+.
//
//	TraceId IN (SELECT TraceId FROM <spans>
//	            WHERE <W+> AND TraceId IN (SELECT TraceId FROM <candidates>)
//	            GROUP BY TraceId
//	            HAVING min(start) <= <W end> AND max(start + duration) >= <W start>)
//
// A trace with a span starting inside W always overlaps it; the question
// matters for a trace none of whose spans starts there. Each of alsoRead is
// conjoined into the spans read's condition.
func (o TraceOverlap) Of(candidates Node, candidateTraceID string, alsoRead ...Expr) *InSubquery {
	return o.among(&InSubquery{Left: &ColumnRef{Name: o.TraceIDColumn}, Subquery: &Project{
		Input:       candidates,
		Projections: []Projection{{Expr: &ColumnRef{Name: candidateTraceID}}},
	}}, alsoRead...)
}

// among is Of over the traces candidates, a predicate on the spans table's
// trace-id column, selects.
func (o TraceOverlap) among(candidates Expr, alsoRead ...Expr) *InSubquery {
	traceID := func() Expr { return &ColumnRef{Name: o.TraceIDColumn} }
	spanStart := func() Expr {
		return &FuncCall{Fn: FnToUnixNanos, Args: []Expr{&ColumnRef{Name: o.TimestampColumn}}}
	}
	spanEnd := &Binary{
		Op:    OpAdd,
		Left:  spanStart(),
		Right: &FuncCall{Fn: FnToInt64, Args: []Expr{&ColumnRef{Name: o.DurationColumn}}},
	}
	read := &Filter{
		Input: &Scan{
			Table:   o.SpansTable,
			Columns: []string{o.TraceIDColumn, o.TimestampColumn, o.DurationColumn},
			Roles: []Column{
				{Name: o.TraceIDColumn, Role: RoleTraceID},
				{Name: o.TimestampColumn, Role: RoleTimestamp},
			},
		},
		Predicate: conjoinScanPred(
			nanoWindow(o.TraceStartNano, o.TraceEndNano, o.TimestampColumn),
			candidates,
		),
	}
	for _, e := range alsoRead {
		read.Predicate = conjoinScanPred(read.Predicate, e)
	}
	var having Expr
	if o.WindowEndNano != 0 {
		having = &Binary{Op: OpLe, Left: &ColumnRef{Name: traceOverlapStartAlias}, Right: &LitInt{V: o.WindowEndNano}}
	}
	if o.WindowStartNano != 0 {
		having = conjoinScanPred(having, &Binary{Op: OpGe, Left: &ColumnRef{Name: traceOverlapEndAlias}, Right: &LitInt{V: o.WindowStartNano}})
	}
	extents := &Aggregate{
		Input:          read,
		GroupBy:        []Expr{traceID()},
		GroupByAliases: []string{o.TraceIDColumn},
		AggFuncs: []AggFunc{
			{Fn: FnMin, Args: []Expr{spanStart()}, Alias: traceOverlapStartAlias},
			{Fn: FnMax, Args: []Expr{spanEnd}, Alias: traceOverlapEndAlias},
		},
		Having: having,
	}
	return &InSubquery{Left: traceID(), Subquery: &Project{
		Input:       extents,
		Projections: []Projection{{Expr: traceID()}},
	}}
}

// InWindow is `TimestampColumn` inside W: a span starting there belongs to a
// trace that overlaps W. Nil when W is unbounded on both sides.
func (o TraceOverlap) InWindow() Expr {
	return nanoWindow(o.WindowStartNano, o.WindowEndNano, o.TimestampColumn)
}

// ChosenTraces is the set of traces a windowed TraceQL search answers with:
// at most TraceLimit trace ids, in one TraceIDColumn column.
//
// Rank is the search's answer rows read over the statement window W. A trace
// with a row there has a span inside W, so it overlaps W, and the newest
// TraceLimit of them are chosen first: the traces ranked by the earliest
// TimestampColumn of their rows, newest first, a tie broken by ascending
// trace id.
//
// Complement, when set, is the same search's answer rows read over the trace
// window W+. When fewer than TraceLimit traces have a row in Rank, the
// remaining places go to the newest traces of Complement whose extent
// overlaps W (Overlap) — the traces Tempo evaluates whose answer rows all lie
// outside W — ranked the same way. Every trace with a Rank row is a
// Complement trace too, so the choice is the newest of the overlapping
// traces that have an answer, those with an answer inside W first. The
// complement is computed only when Rank leaves places free.
//
// Overlapping, when set, is the membership test, on TraceIDColumn, of the
// overlapping traces Complement can answer with, read from the spans table
// alone (ConfineToOverlapping): the choice tests it in place of the extents
// of Complement's own traces, so it refers to Complement once.
//
// With no Rank, Chosen holds the trace ids already chosen, and the choice is
// the places they leave free: the newest overlapping Complement traces
// outside Chosen, up to TraceLimit - len(Chosen) of them (Rest).
type ChosenTraces struct {
	Rank       Node
	Complement Node
	Chosen     []string
	TraceLimit int64
	Overlap    TraceOverlap
	// Overlapping is nil unless ConfineToOverlapping set it.
	Overlapping Expr
	// TraceIDColumn and TimestampColumn are the columns of Rank's and
	// Complement's rows holding a row's trace id and the instant a trace is
	// ranked by.
	TraceIDColumn, TimestampColumn string
}

func (*ChosenTraces) planNode() {}

// Children returns Rank and Complement, each when it is set, in that order.
func (n *ChosenTraces) Children() []Node {
	var out []Node
	for _, c := range []Node{n.Rank, n.Complement} {
		if c != nil {
			out = append(out, c)
		}
	}
	return out
}

func (n *ChosenTraces) Equal(other Node) bool {
	o, ok := other.(*ChosenTraces)
	if !ok || n.TraceLimit != o.TraceLimit || n.Overlap != o.Overlap ||
		n.TraceIDColumn != o.TraceIDColumn || n.TimestampColumn != o.TimestampColumn ||
		!slices.Equal(n.Chosen, o.Chosen) {
		return false
	}
	if (n.Overlapping == nil) != (o.Overlapping == nil) ||
		n.Overlapping != nil && !n.Overlapping.Equal(o.Overlapping) {
		return false
	}
	return equalOptional(n.Rank, o.Rank) && equalOptional(n.Complement, o.Complement)
}

// equalOptional reports whether a and b are both unset or Equal.
func equalOptional(a, b Node) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(b)
}

// RowType is the one trace id column.
func (n *ChosenTraces) RowType() Schema {
	return Schema{Columns: []Column{{Name: n.TraceIDColumn, Role: RoleTraceID}}}
}

// Rest is the choice of the places n's Rank leaves free, once Rank chose
// first, the trace ids it chose: the newest TraceLimit - len(first) traces of
// Complement outside first that overlap W, a ChosenTraces with Chosen first
// and no Rank. n's choice is first followed by Rest's. Nil when n has no
// Complement or first fills every place.
func (n *ChosenTraces) Rest(first []string) *ChosenTraces {
	if n.Complement == nil || int64(len(first)) >= n.TraceLimit {
		return nil
	}
	return &ChosenTraces{
		Complement:      CloneNode(n.Complement),
		Chosen:          slices.Clone(first),
		TraceLimit:      n.TraceLimit,
		Overlap:         n.Overlap,
		Overlapping:     cloneExpr(n.Overlapping),
		TraceIDColumn:   n.TraceIDColumn,
		TimestampColumn: n.TimestampColumn,
	}
}

// Ranked is n without its Complement: the newest TraceLimit traces of Rank.
func (n *ChosenTraces) Ranked() *ChosenTraces {
	out := *n
	out.Complement, out.Overlapping = nil, nil
	return &out
}

// ConfineToOverlapping confines every walk of n's Complement to the traces
// it can be chosen with, and sets Overlapping to their membership test: those
// that overlap W and hold a span an operand Complement answers from matches.
// Complement's operands read W+, so without it a walk covers every trace of
// W+, however few of them overlap W. A choice whose Complement walks no trace
// (walksTraces) is left as it is: the test reads the extents of every trace
// its operand matches, where a direct relation answers from its pairs alone.
// So is one that raises evaluation errors, since a span of any overlapping
// trace may raise.
//
// It modifies the relations of Complement in place, so the caller passes a
// choice that solely owns it.
func (n *ChosenTraces) ConfineToOverlapping() {
	if n.Complement == nil || !holds(n.Complement, walksTraces) || carriesRaise(n.Complement) {
		return
	}
	w := TraceWindow{TimestampColumn: n.Overlap.TimestampColumn}
	reads := nanoWindow(n.Overlap.TraceStartNano, n.Overlap.TraceEndNano, w.TimestampColumn)
	t := &traceWindower{rows: reads, trace: reads, window: &w, confine: true}
	matching := t.answerTraces(n.Complement)
	if matching == nil {
		return
	}
	overlapping := n.Overlap.among(matching)
	stampAnswerTraces(n.Complement, overlapping)
	n.Overlapping = &InSubquery{Left: &ColumnRef{Name: n.TraceIDColumn}, Subquery: CloneNode(overlapping.Subquery)}
}
