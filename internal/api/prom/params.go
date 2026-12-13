package prom

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/tsouza/cerberus/internal/api/format"
)

// The request parameters of the Prometheus API are read and refused the way
// upstream web/api/v1 (api.go in the pinned tsouza/prometheus fork) reads and
// refuses them: in its order, with its texts, and wrapped in its
// `invalid parameter "<name>": ` envelope wherever it wraps them.

// invalidParamError is upstream's invalidParamError: a 400 bad_data whose
// text names the parameter, `invalid parameter "<name>": <err>`.
func invalidParamError(err error, parameter string) *apiError {
	return &apiError{
		Kind:   ErrBadData,
		Err:    fmt.Errorf("invalid parameter %q: %w", parameter, err),
		Status: http.StatusBadRequest,
	}
}

// badDataError is a 400 bad_data carrying err's text unwrapped.
func badDataError(err error) *apiError {
	return &apiError{Kind: ErrBadData, Err: err, Status: http.StatusBadRequest}
}

// parseLimitParam is upstream's parseLimitParam: an absent `limit` is 0, no
// limit; anything else must be a non-negative base-10 int, and the strconv
// error is the text of one that is not.
func parseLimitParam(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, err
	}
	if limit < 0 {
		return 0, errors.New("limit must be non-negative")
	}
	return limit, nil
}

// parseTimeParam is upstream's parseTimeParam: an absent parameter is def,
// and a malformed one names itself, `invalid time value for '<name>': …`.
func parseTimeParam(r *http.Request, name string, def time.Time) (time.Time, error) {
	raw := r.FormValue(name)
	if raw == "" {
		return def, nil
	}
	t, err := format.ParseTimeProm(raw, def)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid time value for '%s': %w", name, err)
	}
	return t, nil
}

// parseRequiredTime is upstream's parseTime for a parameter with no default
// (query_range's `start` and `end`): an absent value is as unparseable as a
// malformed one.
func parseRequiredTime(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, format.InvalidTimestampError(raw)
	}
	return format.ParseTimeProm(raw, time.Time{})
}

// parseLookbackDelta is upstream's extractQueryOpts reading of
// `lookback_delta`: absent is 0, and a malformed value is refused with
// `error parsing lookback delta duration: …`, a 400 bad_data the caller
// does not wrap in the parameter envelope. A value at or below zero selects
// the default window, as the reference engine's newQuery does.
func parseLookbackDelta(r *http.Request) (time.Duration, error) {
	raw := r.FormValue("lookback_delta")
	if raw == "" {
		return 0, nil
	}
	d, err := format.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("error parsing lookback delta duration: %w", err)
	}
	return d, nil
}
