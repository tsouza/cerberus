package chclient

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// quotaExceptionMessage is ClickHouse 26.8's QUOTA_EXCEEDED text, verbatim
// from a server refusing a query of the user `qtest` under quota `q2`.
const quotaExceptionMessage = "Quota for user `qtest` for 3600s has been exceeded: read_bytes = 1046544/100. Interval will end at 2026-12-12 23:00:00. Name of quota template: `q2`."

// TestWrapQuota_ReadsTheResourceIntervalAndEnd pins wrapQuota on
// ClickHouse's own message: the resource and its usage over the limit, the
// interval, the end placed in the server's time zone, and never the user.
func TestWrapQuota_ReadsTheResourceIntervalAndEnd(t *testing.T) {
	t.Parallel()
	saoPaulo, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		message string
		loc     *time.Location
		end     time.Time
	}{
		{"utc", quotaExceptionMessage, time.UTC, time.Date(2026, 12, 12, 23, 0, 0, 0, time.UTC)},
		{"server zone", quotaExceptionMessage, saoPaulo, time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC)},
		{"zone unknown", quotaExceptionMessage, nil, time.Time{}},
		{"envelope", "Code: 201. DB::Exception: " + quotaExceptionMessage, time.UTC, time.Date(2026, 12, 12, 23, 0, 0, 0, time.UTC)},
		{"backquote in the user name", strings.Replace(quotaExceptionMessage, "`qtest`", "`q\\`test for 1s has been exceeded: x`", 1), time.UTC, time.Date(2026, 12, 12, 23, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := fmt.Errorf("query: %w", &clickhouse.Exception{Code: chCodeQuotaExceeded, Name: "QUOTA_EXCEEDED", Message: tc.message})
			var qe *QuotaError
			if !errors.As(wrapQuota(raw, func() *time.Location { return tc.loc }), &qe) {
				t.Fatal("a code-201 exception is not a *QuotaError")
			}
			if qe.Resource != "read_bytes = 1046544/100" || qe.Interval != "3600s" || !qe.End.Equal(tc.end) {
				t.Fatalf("QuotaError = %+v; want read_bytes = 1046544/100 over 3600s ending %s", qe, tc.end)
			}
			if strings.Contains(qe.Error(), "test") || strings.Contains(SafeMessage(qe), "test") {
				t.Fatalf("the refusal %q names the ClickHouse user", qe.Error())
			}
			if !errors.Is(qe, ErrQuotaExceeded) {
				t.Fatal("errors.Is(err, ErrQuotaExceeded) = false")
			}
		})
	}
}

// TestWrapQuota_UnparsedMessageNamesTheCodeOnly pins that a QUOTA_EXCEEDED
// whose text does not parse is still a *QuotaError, named by the
// exception's name and code alone, and that other codes pass through.
func TestWrapQuota_UnparsedMessageNamesTheCodeOnly(t *testing.T) {
	t.Parallel()
	never := func() *time.Location { t.Fatal("the server zone was read for an unparsed message"); return nil }
	var qe *QuotaError
	err := wrapQuota(&clickhouse.Exception{Code: chCodeQuotaExceeded, Name: "QUOTA_EXCEEDED", Message: "user `secret` is out of quota"}, never)
	if !errors.As(err, &qe) || qe.Resource != "QUOTA_EXCEEDED (code 201)" || strings.Contains(qe.Error(), "secret") || !qe.End.IsZero() {
		t.Fatalf("wrapQuota = %v; want a *QuotaError naming QUOTA_EXCEEDED (code 201) only", err)
	}
	other := &clickhouse.Exception{Code: chCodeTooManyRows}
	if got := wrapQuota(other, never); got != error(other) {
		t.Fatalf("wrapQuota changed a code-158 exception to %v", got)
	}
}

// TestRetryAfterUntil pins the Retry-After a quota end gives: whole seconds
// rounded up, at least one, none when the end is unknown.
func TestRetryAfterUntil(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 12, 22, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		end  time.Time
		want int
	}{
		{time.Time{}, 0},
		{now.Add(time.Hour), 3600},
		{now.Add(1500 * time.Millisecond), 2},
		{now.Add(-time.Second), 1},
	} {
		if got := RetryAfterUntil(tc.end, now); got != tc.want {
			t.Errorf("RetryAfterUntil(%s) = %d, want %d", tc.end, got, tc.want)
		}
	}
}
