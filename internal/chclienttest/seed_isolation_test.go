//go:build chdb

package chclienttest

import "testing"

// TestNewChDB_DropsSeededTablesWhenTestEnds pins cross-test isolation on
// chdb-go's process-wide catalog: a table one test seeds is gone once that
// test ends, so a later test that reads every metric table it finds cannot
// meet a leftover of another schema.
func TestNewChDB_DropsSeededTablesWhenTestEnds(t *testing.T) {
	const table = "seed_isolation_probe"
	exists := func(t *testing.T, c *Client) bool {
		t.Helper()
		var n uint8
		if err := c.db.QueryRow("EXISTS TABLE " + table).Scan(&n); err != nil {
			t.Fatalf("EXISTS TABLE %s: %v", table, err)
		}
		return n == 1
	}
	t.Run("seeds", func(t *testing.T) {
		c := NewChDB(t)
		c.Seed(t, "CREATE TABLE "+table+" (MetricName String) ENGINE = Memory;")
		if !exists(t, c) {
			t.Fatalf("%s is missing right after its seed", table)
		}
	})
	t.Run("runs later", func(t *testing.T) {
		if exists(t, NewChDB(t)) {
			t.Fatalf("%s outlived the test that seeded it", table)
		}
	})
}
