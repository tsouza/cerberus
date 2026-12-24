package httperr

import (
	"errors"
	"strings"
	"time"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
)

// RefusalKind names a query ClickHouse refused while executing it for a
// reason that is a property of the query and the deployment's limits, not
// a fault of ClickHouse or of cerberus. Every head classifies such a
// refusal through [ClassifyRefusal], so the three cannot disagree about
// which refusals there are; each head renders the kind in its own wire
// format and, where its reference backend has its own words for the
// case, in those words.
type RefusalKind int

const (
	// RefusalNone is the zero value: err is not a classified refusal.
	RefusalNone RefusalKind = iota
	// RefusalReadLimit is an operator-set ClickHouse read limit refusing
	// the query (chclient.ReadLimitError: codes 158 TOO_MANY_ROWS and 307
	// TOO_MANY_BYTES, from the ClickHouse user's settings profile). It is
	// the same class as a memory-limit abort (code 241): the query asked
	// for more than the deployment allows, and ClickHouse is healthy.
	RefusalReadLimit
	// RefusalManyToManyMatch is the vector join's uniqueness guard
	// (chplan.ManyToManyMatchMessage): a vector-vector binary operation
	// whose matching key is not unique on the side that must carry one
	// series per key. Refusal.Side names that side.
	RefusalManyToManyMatch
	// RefusalQuota is a quota of the ClickHouse user refusing the query
	// (chclient.QuotaError: code 201 QUOTA_EXCEEDED). Unlike a read limit
	// it is time-windowed: the same query succeeds once the quota's
	// interval ends, so every head answers it as "too many requests, retry
	// after the interval": HTTP 429 with Retry-After, gRPC
	// ResourceExhausted.
	RefusalQuota
	// RefusalMultipleMatches is the one-to-one vector join's left-side
	// guard (chplan.MultipleMatchesMessage): two series of the left
	// operand match one series of the right.
	RefusalMultipleMatches
	// RefusalGroupingLabels is the group_left / group_right join's "many"
	// side guard (chplan.GroupingLabelsMessage): two series of the "many"
	// operand that match one series of the other produce one result label
	// set.
	RefusalGroupingLabels
)

// MatchSide is an operand of a vector-vector binary operation.
type MatchSide int

const (
	// MatchSideNone is the zero value: the refusal names no operand.
	MatchSideNone MatchSide = iota
	// MatchSideLeft is the left operand.
	MatchSideLeft
	// MatchSideRight is the right operand.
	MatchSideRight
)

// Refusal is a classified ClickHouse refusal.
type Refusal struct {
	// Kind is what was refused.
	Kind RefusalKind
	// Limit is ClickHouse's own sentence naming the limit that fired and
	// its value (RefusalReadLimit only).
	Limit string
	// Quota is the quota that fired (RefusalQuota only).
	Quota *chclient.QuotaError
	// Side is the operand holding the duplicate series
	// (RefusalManyToManyMatch only).
	Side MatchSide
}

// ClassifyRefusal reports which refusal err is, if it is one. Detection is
// typed: a read limit by its chclient sentinel, a guard by the message of
// the guard exception ClickHouse raised (chclient.GuardExceptionMessage),
// never by text that appears only in the failing SQL.
func ClassifyRefusal(err error) (Refusal, bool) {
	var rl *chclient.ReadLimitError
	if errors.As(err, &rl) {
		return Refusal{Kind: RefusalReadLimit, Limit: rl.Limit}, true
	}
	var qe *chclient.QuotaError
	if errors.As(err, &qe) {
		return Refusal{Kind: RefusalQuota, Quota: qe}, true
	}
	if msg, ok := chclient.GuardExceptionMessage(err); ok {
		switch {
		// Before the right side's message, which is its prefix.
		case strings.HasPrefix(msg, chplan.ManyToManyMatchLeftMessage):
			return Refusal{Kind: RefusalManyToManyMatch, Side: MatchSideLeft}, true
		case strings.HasPrefix(msg, chplan.ManyToManyMatchMessage):
			return Refusal{Kind: RefusalManyToManyMatch, Side: MatchSideRight}, true
		case strings.HasPrefix(msg, chplan.MultipleMatchesMessage):
			return Refusal{Kind: RefusalMultipleMatches}, true
		case strings.HasPrefix(msg, chplan.GroupingLabelsMessage):
			return Refusal{Kind: RefusalGroupingLabels}, true
		}
	}
	return Refusal{}, false
}

// readLimitMessagePrefix opens the client-facing text of a read-limit
// refusal on the heads whose envelope carries a restated error.
const readLimitMessagePrefix = "query processing would read too much data: ClickHouse refused the query: "

// ReadLimitMessage is the client-facing text of a [RefusalReadLimit]: one
// sentence naming the class, followed by ClickHouse's own sentence naming
// the limit that fired. The Prometheus and Loki heads restate a classified
// error in their `error` field and share these words; the Tempo head's
// `message` renders the error chain, whose chclient.ReadLimitError carries
// the same ClickHouse sentence.
func ReadLimitMessage(r Refusal) string {
	return readLimitMessagePrefix + r.Limit
}

// quotaMessagePrefix opens the client-facing text of a quota refusal on the
// heads whose envelope carries a restated error.
const quotaMessagePrefix = "query processing exceeded a quota: ClickHouse refused the query: "

// QuotaMessage is the client-facing text of a [RefusalQuota]: one sentence
// naming the class, followed by the resource that crossed its limit, its
// usage and the limit, and the quota interval, in ClickHouse's words. The
// ClickHouse user the exception names is never repeated.
func QuotaMessage(r Refusal) string {
	if r.Quota.Interval == "" {
		return quotaMessagePrefix + r.Quota.Resource
	}
	return quotaMessagePrefix + r.Quota.Resource + " in an interval of " + r.Quota.Interval
}

// QuotaRetryAfterSeconds is the Retry-After of a [RefusalQuota] answered at
// now: the seconds until the quota's interval ends, zero when ClickHouse's
// message gives no end the server's time zone places.
func QuotaRetryAfterSeconds(r Refusal, now time.Time) int {
	return chclient.RetryAfterUntil(r.Quota.End, now)
}
