//go:build !race

package prom_test

// raceAllocAllowance is zero without the race detector; see race_on_test.go.
const raceAllocAllowance = 0.0
