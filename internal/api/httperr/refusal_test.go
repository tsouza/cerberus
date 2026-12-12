package httperr_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/tsouza/cerberus/internal/api/httperr"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chplan"
)

// TestClassifyRefusal pins the refusal list every head reads: the two
// ClickHouse read-limit codes and the vector join's uniqueness guard are
// recognised from the typed errors chclient surfaces, wrapped as the
// engine wraps them; a guard literal that appears only in failing SQL, a
// different guard and a different ClickHouse code are not.
func TestClassifyRefusal(t *testing.T) {
	t.Parallel()

	const rowsLimit = "Limit for rows (controlled by 'max_rows_to_read' setting) exceeded, max rows: 600.00 thousand, current rows: 1.00 million"
	const bytesLimit = "Limit for rows or bytes to read exceeded, max bytes: 95.37 MiB, current bytes: 389.60 MiB"
	cases := []struct {
		name string
		err  error
		want httperr.Refusal
		ok   bool
	}{
		{
			name: "code 158 is a read limit naming max_rows_to_read",
			err: fmt.Errorf("engine: execute: chclient: rows.Err: %w", &chclient.ReadLimitError{
				Limit: rowsLimit,
				Cause: &clickhouse.Exception{Code: 158, Name: "TOO_MANY_ROWS", Message: rowsLimit},
			}),
			want: httperr.Refusal{Kind: httperr.RefusalReadLimit, Limit: rowsLimit},
			ok:   true,
		},
		{
			name: "code 307 is a read limit naming the byte limit",
			err: fmt.Errorf("engine: execute: chclient: query: %w", &chclient.ReadLimitError{
				Limit: bytesLimit,
				Cause: &clickhouse.Exception{Code: 307, Name: "TOO_MANY_BYTES", Message: bytesLimit},
			}),
			want: httperr.Refusal{Kind: httperr.RefusalReadLimit, Limit: bytesLimit},
			ok:   true,
		},
		{
			name: "the vector join's uniqueness guard",
			err: fmt.Errorf("engine: execute: chclient: query: %w", &chclient.ThrowIfError{
				Message: chplan.ManyToManyMatchMessage + ": while executing 'FUNCTION throwIf(...)'",
				Cause:   &clickhouse.Exception{Code: 395, Message: chplan.ManyToManyMatchMessage},
			}),
			want: httperr.Refusal{Kind: httperr.RefusalManyToManyMatch},
			ok:   true,
		},
		{
			name: "the guard literal inside a non-guard exception's SQL is not the guard",
			err: &clickhouse.Exception{
				Code:    47,
				Message: "Unknown identifier in scope SELECT throwIf(uniqExact(Attributes) > 1, '" + chplan.ManyToManyMatchMessage + "')",
			},
		},
		{
			name: "a different guard",
			err: &chclient.ThrowIfError{
				Message: chplan.DuplicateLabelsetMessage,
				Cause:   &clickhouse.Exception{Code: 395, Message: chplan.DuplicateLabelsetMessage},
			},
		},
		{
			name: "a memory-limit abort is its own class",
			err:  &chclient.MemoryLimitError{Cause: &clickhouse.Exception{Code: 241}},
		},
		{name: "an unrelated error", err: errors.New("dial tcp: connection refused")},
		{name: "nil", err: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := httperr.ClassifyRefusal(tc.err)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("ClassifyRefusal = (%+v, %v); want (%+v, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// TestReadLimitMessage pins the shared client-facing text: it names the
// class and carries ClickHouse's sentence naming the limit.
func TestReadLimitMessage(t *testing.T) {
	t.Parallel()

	const limit = "Limit for rows (controlled by 'max_rows_to_read' setting) exceeded, max rows: 10.00, current rows: 1.00 million"
	got := httperr.ReadLimitMessage(httperr.Refusal{Kind: httperr.RefusalReadLimit, Limit: limit})
	const want = "query processing would read too much data: ClickHouse refused the query: " + limit
	if got != want {
		t.Fatalf("ReadLimitMessage = %q; want %q", got, want)
	}
}
