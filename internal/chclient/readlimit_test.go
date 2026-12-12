package chclient

import (
	"errors"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// TestWrapReadLimit pins the classification of ClickHouse's two read-limit
// refusals: TOO_MANY_ROWS (158) and TOO_MANY_BYTES (307) each become a
// *ReadLimitError naming the limit in ClickHouse's own words, without the
// code envelope or the processor trailer, and stay reachable as the typed
// exception.
func TestWrapReadLimit(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		ex        *clickhouse.Exception
		wantLimit string
	}{
		{
			name: "158 TOO_MANY_ROWS from max_rows_to_read",
			ex: &clickhouse.Exception{
				Code:    158,
				Name:    "TOO_MANY_ROWS",
				Message: "Limit for rows (controlled by 'max_rows_to_read' setting) exceeded, max rows: 600.00 thousand, current rows: 1.00 million",
			},
			wantLimit: "Limit for rows (controlled by 'max_rows_to_read' setting) exceeded, max rows: 600.00 thousand, current rows: 1.00 million",
		},
		{
			name: "307 TOO_MANY_BYTES from max_bytes_to_read, processor trailer cut",
			ex: &clickhouse.Exception{
				Code:    307,
				Name:    "TOO_MANY_BYTES",
				Message: "Limit for rows or bytes to read exceeded, max bytes: 95.37 MiB, current bytes: 389.60 MiB: While executing MergeTreeSelect(pool: ReadPool, algorithm: Thread)",
			},
			wantLimit: "Limit for rows or bytes to read exceeded, max bytes: 95.37 MiB, current bytes: 389.60 MiB",
		},
		{
			name: "158 with the engine's text envelope kept in the message (ch-go)",
			ex: &clickhouse.Exception{
				Code:    158,
				Name:    "TOO_MANY_ROWS",
				Message: "Code: 158. DB::Exception: Limit for rows (controlled by 'max_rows_to_read' setting) exceeded, max rows: 10.00, current rows: 1.00 million",
			},
			wantLimit: "Limit for rows (controlled by 'max_rows_to_read' setting) exceeded, max rows: 10.00, current rows: 1.00 million",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := wrapReadLimit(tc.ex)
			var rl *ReadLimitError
			if !errors.As(got, &rl) {
				t.Fatalf("wrapReadLimit returned %T (%v); want *ReadLimitError", got, got)
			}
			if rl.Limit != tc.wantLimit {
				t.Errorf("Limit = %q; want %q", rl.Limit, tc.wantLimit)
			}
			if !errors.Is(got, ErrReadLimitExceeded) {
				t.Error("errors.Is(got, ErrReadLimitExceeded) = false; want true")
			}
			var ex *clickhouse.Exception
			if !errors.As(got, &ex) || ex.Code != tc.ex.Code {
				t.Errorf("underlying *clickhouse.Exception not reachable (ex=%v)", ex)
			}
		})
	}
}

// TestWrapReadLimit_PassThrough: nil, untyped errors and every other code
// pass through unchanged, so the classification is the two typed codes
// only — a memory-limit abort (241) and a result-size limit (396, which
// ClickHouse raises for the result, not the read) are not read limits.
func TestWrapReadLimit_PassThrough(t *testing.T) {
	t.Parallel()

	if got := wrapReadLimit(nil); got != nil {
		t.Errorf("wrapReadLimit(nil) = %v; want nil", got)
	}
	plain := errors.New("Limit for rows (controlled by 'max_rows_to_read' setting) exceeded")
	if got := wrapReadLimit(plain); got != plain {
		t.Errorf("plain error rewritten to %v; want pass-through (no string matching)", got)
	}
	for _, code := range []int32{241, 396, 60} {
		ex := &clickhouse.Exception{Code: code, Message: "Limit for result exceeded"}
		if errors.Is(wrapReadLimit(ex), ErrReadLimitExceeded) {
			t.Errorf("code %d classified as a read limit; want only 158 and 307", code)
		}
	}
}

// TestClassifyDriverErr_ReadLimit: the open-time wrap site every data-plane
// query method routes its errors through classifies both codes.
func TestClassifyDriverErr_ReadLimit(t *testing.T) {
	t.Parallel()

	c := &Client{}
	for _, code := range []int32{chCodeTooManyRows, chCodeTooManyBytes} {
		err := c.classifyDriverErr(t.Context(), &clickhouse.Exception{Code: code, Message: "Limit for rows exceeded"})
		if !errors.Is(err, ErrReadLimitExceeded) {
			t.Errorf("classifyDriverErr(code %d) = %v; want a read-limit refusal", code, err)
		}
	}
}

// TestCursor_MidStreamReadLimit: ClickHouse checks a read limit while it
// reads, so the refusal can arrive after streaming began, through
// rows.Err(). The drain-time wrap site classifies it as the open-time one
// does.
func TestCursor_MidStreamReadLimit(t *testing.T) {
	t.Parallel()

	for _, code := range []int32{chCodeTooManyRows, chCodeTooManyBytes} {
		cursor := &rowsCursor{rows: &errRows{err: &clickhouse.Exception{Code: code, Message: "Limit for rows or bytes to read exceeded, max bytes: 10.00 B, current bytes: 511.01 KiB"}}}
		if cursor.Next() {
			t.Fatal("Next() = true; want immediate termination")
		}
		var rl *ReadLimitError
		if !errors.As(cursor.Err(), &rl) {
			t.Errorf("code %d: cursor.Err() = %v; want a *ReadLimitError", code, cursor.Err())
		}
	}
}
