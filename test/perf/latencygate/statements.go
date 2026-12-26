package latencygate

import (
	"maps"
	"slices"

	chproto "github.com/ClickHouse/ch-go/proto"
)

// loggedQueryBytes is how much of a statement's text ClickHouse logs for the
// builds' users (log_queries_cut_to_length): its default max_query_size,
// past which it parses no statement, so every statement is logged whole and
// two that differ anywhere are read as different.
const loggedQueryBytes = 256 << 10

// statement is one statement a build sent, as ClickHouse logged it: its text
// and every setting it ran under that is not ClickHouse's default, the
// build's own and its user's. A build sends the same ones for the same
// request on every run: a shape fixes its evaluation times, and the query id
// is not part of either.
type statement struct {
	query    string
	settings map[string]string
	// exceptionCode is ClickHouse's error code when it stopped the
	// statement, 0 when the statement finished.
	exceptionCode int32
}

// sends reports whether two statements are the same text under the same
// settings.
func (s statement) sends(other statement) bool {
	return s.query == other.query && maps.Equal(s.settings, other.settings)
}

// resourceLimitCodes are the errors ClickHouse stops a statement with when it
// runs into its memory or its time limit, which one statement can do on one
// run and not on the next. Every other code is left out: cerberus's SQL raises
// some itself (395, throwIf), and a build that gives up on a statement is
// logged under any of several (394, 735, 236, 210).
var resourceLimitCodes = []chproto.Error{chproto.ErrMemoryLimitExceeded, chproto.ErrTimeoutExceeded}

// finished reports whether ClickHouse ran the statement to its end.
func (s statement) finished() bool { return s.exceptionCode == 0 }

// stoppedByLimit reports whether ClickHouse stopped the statement at its
// memory or time limit.
func (s statement) stoppedByLimit() bool {
	return slices.Contains(resourceLimitCodes, chproto.Error(s.exceptionCode))
}

// answeredWhole reports whether the build answered the request and ClickHouse
// ran every statement of it to its end.
func (r run) answeredWhole() bool {
	return !r.refused() && !slices.ContainsFunc(r.sent, func(s statement) bool { return !s.finished() })
}

// refusedAtLimit reports whether the build refused the request and ClickHouse
// had stopped one of its statements at a limit.
func (r run) refusedAtLimit() bool {
	return r.refused() && slices.ContainsFunc(r.sent, statement.stoppedByLimit)
}

// sameWork reports whether the head had ClickHouse do the base's own work, so
// that what differs between their runs is ClickHouse's noise. Every run of
// both builds sent the same statements under the same settings, in any order:
// the order concurrent statements are logged in is not the build's. The base
// answered every request, over statements that all finished: how far an
// unfinished one ran is not in its text. So did the head, except on a request
// where ClickHouse stopped one of those statements at a limit. Runs with no
// logged statement show nothing, so they are not the same.
func sameWork(base, head []run) bool {
	want := base[0].sent
	if len(want) == 0 {
		return false
	}
	for _, r := range base {
		if !sendsEach(r.sent, want) || !r.answeredWhole() {
			return false
		}
	}
	for _, r := range head {
		if !sendsEach(r.sent, want) || !r.answeredWhole() && !r.refusedAtLimit() {
			return false
		}
	}
	return true
}

// sendsEach reports whether sent is a reordering of want.
func sendsEach(sent, want []statement) bool {
	if len(sent) != len(want) {
		return false
	}
	left := slices.Clone(want)
	for _, s := range sent {
		i := slices.IndexFunc(left, s.sends)
		if i < 0 {
			return false
		}
		left = slices.Delete(left, i, i+1)
	}
	return true
}
