//go:build chdb

package chsql

import (
	"strings"
	"testing"

	"github.com/tsouza/cerberus/internal/chsqltest"
)

// TestCheckedNativeDerivSlopeUnit_ChDB executes the check the native deriv's
// unit probe passes through over every probe answer that matters: the two
// known units come back unchanged, and anything else — the zero and infinity
// a slope of infinity or zero rounds to, NaN, or a factor of a third unit —
// fails the statement with nativeDerivSlopeUnitError rather than scaling the
// slopes by it.
func TestCheckedNativeDerivSlopeUnit_ChDB(t *testing.T) {
	db := chsqltest.OpenIsolatedChDB(t)
	check := func(factor string) (string, error) {
		source := NewQuery().Select(As(Call("toFloat64", verbatim(factor)), nativeDerivSlopeUnitAlias))
		sql, _ := Render(checkedNativeDerivSlopeUnitFrag(source.Frag()))
		var got string
		err := db.QueryRow("SELECT toString(" + sql + ")").Scan(&got)
		return got, err
	}
	for _, factor := range []string{"1", "1000"} {
		got, err := check(factor)
		if err != nil {
			t.Fatalf("factor %s: %v", factor, err)
		}
		if got != factor {
			t.Fatalf("factor %s answered %s", factor, got)
		}
	}
	for _, factor := range []string{"0", "2", "1000000", "inf", "-inf", "nan"} {
		got, err := check(factor)
		if err == nil {
			t.Fatalf("factor %s answered %s; want the statement to fail", factor, got)
		}
		if !strings.Contains(err.Error(), nativeDerivSlopeUnitError) {
			t.Fatalf("factor %s failed with %v; want %q", factor, err, nativeDerivSlopeUnitError)
		}
	}
}
