package httperr

import (
	"errors"
	"strings"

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
	// series per key.
	RefusalManyToManyMatch
)

// Refusal is a classified ClickHouse refusal.
type Refusal struct {
	// Kind is what was refused.
	Kind RefusalKind
	// Limit is ClickHouse's own sentence naming the limit that fired and
	// its value (RefusalReadLimit only).
	Limit string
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
	if msg, ok := chclient.GuardExceptionMessage(err); ok && strings.HasPrefix(msg, chplan.ManyToManyMatchMessage) {
		return Refusal{Kind: RefusalManyToManyMatch}, true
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
