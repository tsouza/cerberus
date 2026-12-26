package httperr_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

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
			name: "code 201 is a quota",
			err:  fmt.Errorf("engine: execute: chclient: rows.Err: %w", testQuota),
			want: httperr.Refusal{Kind: httperr.RefusalQuota, Quota: testQuota},
			ok:   true,
		},
		{
			name: "the vector join's uniqueness guard",
			err: fmt.Errorf("engine: execute: chclient: query: %w", &chclient.ThrowIfError{
				Message: chplan.ManyToManyMatchMessage + ": while executing 'FUNCTION throwIf(...)'",
				Cause:   &clickhouse.Exception{Code: 395, Message: chplan.ManyToManyMatchMessage},
			}),
			want: httperr.Refusal{Kind: httperr.RefusalManyToManyMatch, Side: httperr.MatchSideRight},
			ok:   true,
		},
		{
			name: "the vector join's uniqueness guard on the left operand",
			err: fmt.Errorf("engine: execute: chclient: query: %w", &chclient.ThrowIfError{
				Message: chplan.ManyToManyMatchLeftMessage + ": while executing 'FUNCTION throwIf(...)'",
				Cause:   &clickhouse.Exception{Code: 395, Message: chplan.ManyToManyMatchLeftMessage},
			}),
			want: httperr.Refusal{Kind: httperr.RefusalManyToManyMatch, Side: httperr.MatchSideLeft},
			ok:   true,
		},
		{
			name: "the group_x join's many-side guard",
			err: fmt.Errorf("engine: execute: chclient: query: %w", &chclient.ThrowIfError{
				Message: chplan.GroupingLabelsMessage + ": while executing 'FUNCTION throwIf(...)'",
				Cause:   &clickhouse.Exception{Code: 395, Message: chplan.GroupingLabelsMessage},
			}),
			want: httperr.Refusal{Kind: httperr.RefusalGroupingLabels},
			ok:   true,
		},
		{
			name: "the one-to-one join's left-side guard",
			err: fmt.Errorf("engine: execute: chclient: query: %w", &chclient.ThrowIfError{
				Message: chplan.MultipleMatchesMessage + ": while executing 'FUNCTION throwIf(...)'",
				Cause:   &clickhouse.Exception{Code: 395, Message: chplan.MultipleMatchesMessage},
			}),
			want: httperr.Refusal{Kind: httperr.RefusalMultipleMatches},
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

// testQuota is a quota refusal (code 201) whose interval ends at
// testQuotaEnd.
var testQuota = &chclient.QuotaError{
	Resource: "read_bytes = 1046544/100",
	Interval: "3600s",
	End:      testQuotaEnd,
	Cause:    &clickhouse.Exception{Code: 201, Name: "QUOTA_EXCEEDED", Message: "Quota for user `qtest` for 3600s has been exceeded"},
}

var testQuotaEnd = time.Date(2026, 12, 12, 23, 0, 0, 0, time.UTC)

// TestQuotaMessageAndRetryAfter pins the shared client-facing text of a
// quota refusal — the class, the resource over its limit and the interval,
// never the user — and its Retry-After, the seconds to the interval's end.
func TestQuotaMessageAndRetryAfter(t *testing.T) {
	t.Parallel()
	r := httperr.Refusal{Kind: httperr.RefusalQuota, Quota: testQuota}
	const want = "query processing exceeded a quota: ClickHouse refused the query: read_bytes = 1046544/100 in an interval of 3600s"
	if got := httperr.QuotaMessage(r); got != want {
		t.Fatalf("QuotaMessage = %q; want %q", got, want)
	}
	if got := httperr.QuotaRetryAfterSeconds(r, testQuotaEnd.Add(-10*time.Minute)); got != 600 {
		t.Fatalf("QuotaRetryAfterSeconds = %d; want 600", got)
	}
	unparsed := httperr.Refusal{Kind: httperr.RefusalQuota, Quota: &chclient.QuotaError{Resource: "QUOTA_EXCEEDED (code 201)"}}
	if got := httperr.QuotaMessage(unparsed); got != "query processing exceeded a quota: ClickHouse refused the query: QUOTA_EXCEEDED (code 201)" {
		t.Fatalf("QuotaMessage of an unparsed refusal = %q", got)
	}
	if got := httperr.QuotaRetryAfterSeconds(unparsed, testQuotaEnd); got != 0 {
		t.Fatalf("QuotaRetryAfterSeconds of a refusal with no end = %d; want 0", got)
	}
}
