//go:build race

package prom_test

// raceAllocAllowance is what the race detector adds to one
// /api/v1/query round trip in TestAllocs_HandleQuery_Small: its
// instrumentation allocates in net/http's per-request goroutine handoffs.
// Measured 846-852 allocations with -race against 832-833 without, on the
// same tree; the allowance covers that gap with the same margin the
// ceiling keeps over its own measurement.
const raceAllocAllowance = 30.0
