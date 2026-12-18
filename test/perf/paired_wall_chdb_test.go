//go:build chdb

package perf

import (
	"database/sql"
	"testing"
	"time"

	"github.com/chdb-io/chdb-go/chdb"

	"github.com/tsouza/cerberus/internal/costtest"
)

// The pairs a wall ratio in this package is measured over: pairedWallReps
// pairs of the two statements run back to back (costtest.ComparePaired), the
// first pairedWallWarmup of them discarded so that neither statement's
// first-run costs (the first parse of its shape, cold marks) count.
const (
	pairedWallReps   = 10
	pairedWallWarmup = 1
)

// queryWall returns a costtest.ComparePaired workload that runs q over db
// once, reading its single count, and returns its wall time.
func queryWall(t *testing.T, db *sql.DB, q string, args []any) func() time.Duration {
	t.Helper()
	return func() time.Duration {
		t.Helper()
		start := time.Now()
		var c int64
		if err := db.QueryRow(q, args...).Scan(&c); err != nil {
			t.Fatalf("wall query: %v\nSQL: %s", err, q)
		}
		return time.Since(start)
	}
}

// compareQueryWalls measures after's wall time over before's, as
// pairedWallReps interleaved pairs over db.
func compareQueryWalls(t *testing.T, db *sql.DB, before string, beforeArgs []any, after string, afterArgs []any) costtest.Paired {
	t.Helper()
	return costtest.ComparePaired(pairedWallReps, pairedWallWarmup, queryWall(t, db, before, beforeArgs), queryWall(t, db, after, afterArgs))
}

// sessionWall returns a costtest.ComparePaired workload that runs stmt in
// sess once and returns the time ClickHouse reports it took.
func sessionWall(t *testing.T, sess *chdb.Session, stmt string) func() time.Duration {
	t.Helper()
	return func() time.Duration {
		t.Helper()
		res, err := sess.Query(stmt, "CSV")
		if err != nil {
			t.Fatalf("%.300s: %v", stmt, err)
		}
		if e := res.Error(); e != nil {
			t.Fatalf("%.300s: %v", stmt, e)
		}
		return time.Duration(res.Elapsed() * float64(time.Second))
	}
}

// compareSessionWalls measures after's wall time over before's, as
// pairedWallReps interleaved pairs in sess.
func compareSessionWalls(t *testing.T, sess *chdb.Session, before, after string) costtest.Paired {
	t.Helper()
	return costtest.ComparePaired(pairedWallReps, pairedWallWarmup, sessionWall(t, sess, before), sessionWall(t, sess, after))
}
