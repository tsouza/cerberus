package chclient

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// ClickHouse's server error codes for a query that crossed an operator-set
// read limit (ErrorCodes.cpp): TOO_MANY_ROWS (158), raised by
// `max_rows_to_read` / `max_rows_to_read_leaf` and the row limits of the
// same family (`max_rows_to_group_by` with `group_by_overflow_mode =
// 'throw'`), and TOO_MANY_BYTES (307), raised by `max_bytes_to_read` /
// `max_bytes_to_read_leaf`. Cerberus stamps none of these settings; they
// come from the ClickHouse user's settings profile.
const (
	chCodeTooManyRows  = 158
	chCodeTooManyBytes = 307
)

// ErrReadLimitExceeded is the sentinel matched (via errors.Is) when
// ClickHouse refused a data-plane query for crossing a read limit (code
// 158 or 307). It is the read-side sibling of [ErrMemoryLimitExceeded]: a
// per-query resource refusal, not a transport failure — ClickHouse is
// healthy when it enforces a limit, so these errors are breaker-neutral,
// and the API heads answer them as the query asking for too much.
//
// The concrete error is *ReadLimitError, which wraps this sentinel and
// carries the limit ClickHouse named.
var ErrReadLimitExceeded = errors.New("query read limit exceeded")

// ReadLimitError is the concrete error chclient surfaces when ClickHouse
// refuses a data-plane query with code 158 or 307. It wraps
// [ErrReadLimitExceeded] (errors.Is matches) and the underlying
// *clickhouse.Exception (errors.As still reaches it).
type ReadLimitError struct {
	// Limit is ClickHouse's own sentence naming the limit that fired and
	// its value, e.g. "Limit for rows (controlled by 'max_rows_to_read'
	// setting) exceeded, max rows: 600.00 thousand, current rows: 1.00
	// million" — the exception message without the code envelope or the
	// "While executing …" trailer, which name only ClickHouse's own
	// operators.
	Limit string
	// Cause is the underlying ClickHouse error.
	Cause error
}

func (e *ReadLimitError) Error() string {
	return "chclient: query read limit exceeded: " + e.Limit
}

// Unwrap exposes both the sentinel (for errors.Is) and the underlying
// ClickHouse exception (for errors.As against *clickhouse.Exception).
func (e *ReadLimitError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrReadLimitExceeded}
	}
	return []error{ErrReadLimitExceeded, e.Cause}
}

// readLimitExecutionTrailer is where ClickHouse's "While executing
// <operator>" trailer begins on an exception raised inside a processor.
const readLimitExecutionTrailer = ": While executing "

// wrapReadLimit converts a raw driver error into a *ReadLimitError when
// (and only when) the error chain carries a ClickHouse exception with
// code 158 or 307. Every other error passes through untouched. Detection
// is typed — errors.As against *clickhouse.Exception, never string
// matching — as wrapMemoryLimit's is.
func wrapReadLimit(err error) error {
	if err == nil {
		return nil
	}
	var ex *clickhouse.Exception
	if !errors.As(err, &ex) || (ex.Code != chCodeTooManyRows && ex.Code != chCodeTooManyBytes) {
		return err
	}
	// ch-go can retain the engine's text envelope inside the typed
	// Message field; the native dial supplies the message without it.
	msg := strings.TrimPrefix(ex.Message, guardExceptionEnvelopePrefix(ex.Code))
	limit, _, _ := strings.Cut(msg, readLimitExecutionTrailer)
	if limit == "" {
		limit = fmt.Sprintf("%s (code %d)", ex.Name, ex.Code)
	}
	return &ReadLimitError{Limit: limit, Cause: err}
}
