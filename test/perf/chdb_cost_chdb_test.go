//go:build chdb

package perf

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/chdb-io/chdb-go/chdb"
)

// The peak-memory search of chdbCostPeak: the least max_memory_usage, to
// within a chdbCostPeakPrecision-th, between chdbCostMinPeak and
// chdbCostMaxPeak under which a statement runs.
const (
	chdbCostMinPeak       = 1 << 16
	chdbCostMaxPeak       = 4 << 30
	chdbCostPeakPrecision = 200
)

// chdbCostRun runs stmt in sess and returns its answer in JSON.
func chdbCostRun(sess *chdb.Session, stmt string) (string, error) {
	res, err := sess.Query(stmt, "JSON")
	if err != nil {
		return "", err
	}
	if e := res.Error(); e != nil {
		return "", e
	}
	return res.String(), nil
}

// chdbCostSettings runs a statement with its granule filters computed afresh
// and every allocation of its threads counted against max_memory_usage =
// bytes (none when bytes is 0) as it is made, rather than in the
// max_untracked_memory steps a thread otherwise batches them in.
func chdbCostSettings(bytes int64) string {
	settings := " SETTINGS use_query_condition_cache = 0, max_untracked_memory = 0"
	if bytes > 0 {
		settings += ", max_memory_usage = " + strconv.FormatInt(bytes, 10)
	}
	return settings
}

// chdbCostTimed runs statement once per call, records the rows it read in
// rows and returns its wall time, as ClickHouse reports both.
func chdbCostTimed(t *testing.T, sess *chdb.Session, statement string, rows *uint64) func() time.Duration {
	return func() time.Duration {
		out, err := chdbCostRun(sess, statement+chdbCostSettings(0))
		if err != nil {
			t.Fatalf("run: %.300v", err)
		}
		var answer struct {
			Statistics struct {
				Elapsed  float64 `json:"elapsed"`
				RowsRead uint64  `json:"rows_read"`
			} `json:"statistics"`
		}
		if err := json.Unmarshal([]byte(out), &answer); err != nil {
			t.Fatalf("decode: %v", err)
		}
		*rows = answer.Statistics.RowsRead
		return time.Duration(answer.Statistics.Elapsed * float64(time.Second))
	}
}

// chdbCostPeak is the least max_memory_usage, to within a
// chdbCostPeakPrecision-th, under which statement runs.
func chdbCostPeak(t *testing.T, sess *chdb.Session, statement string) int64 {
	t.Helper()
	within := func(bytes int64) error {
		_, err := chdbCostRun(sess, statement+chdbCostSettings(bytes))
		return err
	}
	lo, hi := int64(chdbCostMinPeak), int64(chdbCostMaxPeak)
	if err := within(hi); err != nil {
		t.Fatalf("run: %.300v", err)
	}
	for hi-lo > hi/chdbCostPeakPrecision {
		mid := lo + (hi-lo)/2
		if within(mid) != nil {
			lo = mid
		} else {
			hi = mid
		}
	}
	return hi
}
