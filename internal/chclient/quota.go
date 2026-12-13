package chclient

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// chCodeQuotaExceeded is ClickHouse's QUOTA_EXCEEDED (ErrorCodes.cpp): a
// quota (`CREATE QUOTA … FOR INTERVAL … MAX <resource> = …`) of the
// ClickHouse user refused the query because the interval's usage of one
// resource crossed its limit. Cerberus creates no quota; one comes from
// the deployment's access control.
const chCodeQuotaExceeded = 201

// ErrQuotaExceeded is the sentinel matched (via errors.Is) when ClickHouse
// refused a data-plane query with code 201. It is a refusal, not a
// transport failure: ClickHouse is healthy when it enforces a quota, so the
// error is breaker-neutral, and the same query succeeds once the quota's
// interval ends.
//
// The concrete error is *QuotaError, which wraps this sentinel.
var ErrQuotaExceeded = errors.New("query quota exceeded")

// QuotaError is the concrete error chclient surfaces when ClickHouse refuses
// a data-plane query with code 201. It names the quota resource that fired
// and never the ClickHouse user the exception text names.
type QuotaError struct {
	// Resource is ClickHouse's own words for the resource that crossed its
	// limit, its usage and the limit, e.g. "read_bytes = 1046544/100"; the
	// exception's name and code when the message does not parse.
	Resource string
	// Interval is the quota interval's length as ClickHouse prints it
	// ("3600s"), empty when the message does not parse.
	Interval string
	// End is the instant the interval ends and the quota resets; zero when
	// the message gives no end or the server's time zone is unknown.
	End time.Time
	// Cause is the underlying ClickHouse error.
	Cause error
}

func (e *QuotaError) Error() string {
	if e.Interval == "" {
		return "chclient: query quota exceeded: " + e.Resource
	}
	return "chclient: query quota exceeded: " + e.Resource + " in an interval of " + e.Interval
}

// Unwrap exposes both the sentinel (for errors.Is) and the underlying
// ClickHouse exception (for errors.As against *clickhouse.Exception).
func (e *QuotaError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrQuotaExceeded}
	}
	return []error{ErrQuotaExceeded, e.Cause}
}

// quotaMessageRE reads ClickHouse's QUOTA_EXCEEDED message (EnabledQuota.cpp):
//
//	Quota for user `<user>` for <interval> has been exceeded: <resource> = <used>/<max>. Interval will end at <YYYY-MM-DD hh:mm:ss>. Name of quota template: `<quota>`.
//
// The user name is a back-quoted identifier, read past and dropped. The end
// is a wall-clock time in the server's time zone.
var quotaMessageRE = regexp.MustCompile("^Quota for user `(?:[^`\\\\]|\\\\.)*` for (\\S+) has been exceeded: (.+?)\\. Interval will end at (\\d{4}-\\d{2}-\\d{2} \\d{2}:\\d{2}:\\d{2})\\.")

// quotaEndLayout is the layout of the interval end in quotaMessageRE.
const quotaEndLayout = "2006-01-02 15:04:05"

// wrapQuota converts a raw driver error into a *QuotaError when (and only
// when) the error chain carries a ClickHouse exception with code 201. Every
// other error passes through untouched. Detection is typed, as
// wrapReadLimit's is; serverLocation, called only for a quota refusal,
// returns the server's time zone, which the interval end is printed in (nil
// when unknown).
func wrapQuota(err error, serverLocation func() *time.Location) error {
	if err == nil {
		return nil
	}
	var ex *clickhouse.Exception
	if !errors.As(err, &ex) || ex.Code != chCodeQuotaExceeded {
		return err
	}
	msg := strings.TrimPrefix(ex.Message, guardExceptionEnvelopePrefix(ex.Code))
	m := quotaMessageRE.FindStringSubmatch(msg)
	if m == nil {
		return &QuotaError{Resource: fmt.Sprintf("%s (code %d)", ex.Name, ex.Code), Cause: err}
	}
	qe := &QuotaError{Interval: m[1], Resource: m[2], Cause: err}
	if loc := serverLocation(); loc != nil {
		if end, perr := time.ParseInLocation(quotaEndLayout, m[3], loc); perr == nil {
			qe.End = end
		}
	}
	return qe
}

// serverTimezone is the ClickHouse server's time zone, read once from a
// connection's handshake the first time a quota refusal needs it. Shared by
// pointer across every ForHead view of a Client.
type serverTimezone struct {
	once sync.Once
	loc  *time.Location
}

// serverLocation returns the ClickHouse server's time zone (serverTZ), nil
// when no connection reports one.
func (c *Client) serverLocation() *time.Location {
	if c.serverTZ == nil {
		return nil
	}
	return c.serverTZ.location(c)
}

// location returns the server's time zone, nil when no connection reports
// one.
func (tz *serverTimezone) location(c *Client) *time.Location {
	tz.once.Do(func() {
		if c.conn == nil {
			return
		}
		if v, err := c.conn.ServerVersion(); err == nil && v != nil {
			tz.loc = v.Timezone
		}
	})
	return tz.loc
}

// RetryAfterUntil is the Retry-After a client waiting for end should honour:
// the whole seconds from now until end, rounded up, and at least one; zero
// when end is unknown.
func RetryAfterUntil(end, now time.Time) int {
	if end.IsZero() {
		return 0
	}
	d := end.Sub(now)
	if d <= 0 {
		return 1
	}
	return int((d + time.Second - 1) / time.Second)
}
