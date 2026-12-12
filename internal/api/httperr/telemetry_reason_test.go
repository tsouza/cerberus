package httperr_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/tsouza/cerberus/internal/api/httperr"
	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/telemetry"
)

// TelemetryReason exists to survive the step that destroys a sentinel: a
// head restating the failure in its upstream's wording. Every case below
// is a shape that reaches a real respondError.
func TestTelemetryReason(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil is not a failure", nil, ""},
		{
			"a ClickHouse max_execution_time abort is a timeout",
			&chclient.QueryTimeoutError{Timeout: 0},
			telemetry.ReasonTimeout,
		},
		{
			"a wrapped deadline is a timeout",
			fmt.Errorf("engine: execute: %w", context.DeadlineExceeded),
			telemetry.ReasonTimeout,
		},
		{
			// Still NOT a timeout — nothing ran out of time — but no longer
			// unclassified either. Left as "" it fell back to the status, and
			// the heads answer a cancellation with different statuses (Tempo
			// 499, prom/loki 503), so the same event read bad_request on one
			// head and backend_unavailable on the others (cerberus issue
			// #3197).
			"a client hang-up is its own reason, not a timeout",
			fmt.Errorf("engine: execute: %w", context.Canceled),
			telemetry.ReasonCanceled,
		},
		{
			"a bare client hang-up classifies the same as a wrapped one",
			context.Canceled,
			telemetry.ReasonCanceled,
		},
		{
			"the sample budget is a capacity refusal",
			&chclient.TooManySamplesError{Limit: 5},
			telemetry.ReasonResourceExhausted,
		},
		{
			"the drain-byte budget is a capacity refusal",
			&chclient.DrainByteBudgetError{Limit: 1 << 20},
			telemetry.ReasonResourceExhausted,
		},
		{
			"a ClickHouse memory-limit abort is a capacity refusal",
			&chclient.MemoryLimitError{Limit: 1 << 30},
			telemetry.ReasonResourceExhausted,
		},
		{
			"a ClickHouse read-limit refusal is a capacity refusal",
			fmt.Errorf("engine: execute: chclient: rows.Err: %w", &chclient.ReadLimitError{Limit: "Limit for rows (controlled by 'max_rows_to_read' setting) exceeded"}),
			telemetry.ReasonResourceExhausted,
		},
		{
			"an open circuit breaker keeps the status-derived reason",
			chclient.ErrCircuitOpen,
			"",
		},
		{
			"an ordinary error keeps the status-derived reason",
			errors.New("boom"),
			"",
		},
		{
			// The shape that motivated the Reason field: a head's own
			// rejection constructor replaces the sentinel-bearing error
			// with upstream's wording, so nothing downstream could
			// recover the class from the error alone.
			"a restated rejection is classified from its recorded Reason",
			&httperr.Error{
				Status: http.StatusServiceUnavailable,
				Kind:   "timeout",
				Err:    errors.New("query timed out after 2m"),
				Reason: telemetry.ReasonTimeout,
			},
			telemetry.ReasonTimeout,
		},
		{
			"a restated rejection that recorded no Reason falls back to its cause",
			&httperr.Error{
				Status: http.StatusUnprocessableEntity,
				Kind:   "execution",
				Err:    &chclient.TooManySamplesError{Limit: 5},
			},
			telemetry.ReasonResourceExhausted,
		},
		{
			// Proves the fallback is real rather than incidental: an
			// Error whose cause carries no sentinel and no Reason must
			// leave the status-derived classification alone.
			"a restated rejection with neither is left to its status",
			&httperr.Error{
				Status: http.StatusUnprocessableEntity,
				Kind:   "execution",
				Err:    errors.New("vector cannot contain metrics with the same labelset"),
			},
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := httperr.TelemetryReason(tc.err); got != tc.want {
				t.Fatalf("TelemetryReason(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}
