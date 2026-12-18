//go:build chdb

package perf

import (
	"regexp"
	"strings"
	"testing"
)

func TestZZExp(t *testing.T) {
	db := openScaleWallDB(t)
	seedGuardCostGauges(t, db)
	rel := loadReleaseStatements(t)[2]
	cur, args := guardCostCountSQL(t, rel.Query, rel.Range)
	release, rargs := releaseCountSQL(rel)
	variants := map[string]string{"cur": cur}
	_ = regexp.QuoteMeta("")
	noOr := strings.Replace(cur, " OR (L.`_join_mark` = R.`_join_dup`)", "", 1)
	variants["noOr"] = noOr
	i := strings.LastIndex(cur, " WHERE throwIf(L.")
	j := strings.Index(cur[i:], ") = 0")
	variants["noWhere"] = cur[:i] + cur[i+j+len(") = 0"):]
	variants["noOrNoWhere"] = strings.Replace(variants["noWhere"], " OR (L.`_join_mark` = R.`_join_dup`)", "", 1)
	for name, v := range variants {
		var n int64
		if err := db.QueryRow(v, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, v)
		}
		w := compareQueryWalls(t, db, release, rargs, v, args)
		t.Logf("%-12s %.2fx pairs %.2f", name, w.Ratio, w.PairRatios)
	}
}
