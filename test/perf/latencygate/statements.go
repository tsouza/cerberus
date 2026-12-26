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

// sends reports whether two statements ask ClickHouse for the same work.
func (s statement) sends(other statement) bool {
	return s.query == other.query && maps.Equal(s.settings, other.settings)
}

// stoppedByClickHouse reports whether ClickHouse ended the statement itself,
// out of memory or time, rather than on the build's own cancellation.
func (s statement) stoppedByClickHouse() bool {
	return s.exceptionCode != 0 && s.exceptionCode != int32(chproto.ErrQueryWasCancelled)
}

// sameStatements reports whether every run of both builds sent the same
// statements under the same settings, in any order: the order concurrent
// statements are logged in is not the build's. Runs with no logged statement
// show nothing, so they are not the same.
func sameStatements(base, head []run) bool {
	want := base[0].sent
	if len(want) == 0 {
		return false
	}
	for _, r := range slices.Concat(base, head) {
		if !sendsEach(r.sent, want) {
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
