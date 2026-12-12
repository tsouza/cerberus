//go:build chdb

package promql

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/api/format"
	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// TestWireNameExpr_ChDB_MatchesWireMetricName holds the series name a
// stored-spelling merge keys by ([wireNameExpr]) to the name the wire
// spells a stored name as ([format.WireMetricName]) over every valid UTF-8
// name of the regex wire corpus, so two such names are merged exactly when
// the wire spells them alike. A name holding an invalid UTF-8 byte is keyed
// by itself.
func TestWireNameExpr_ChDB_MatchesWireMetricName(t *testing.T) {
	names := regexWireCorpus()
	values := make([]string, len(names))
	for i, n := range names {
		values[i] = "(unhex('" + hex.EncodeToString([]byte(n)) + "'))"
	}
	c := chclienttest.NewChDB(t)
	c.Seed(t, "CREATE TABLE wire_names (MetricName String) ENGINE = Memory;\n"+
		"INSERT INTO wire_names VALUES "+strings.Join(values, ", ")+";")
	b := &chsql.Builder{}
	if err := b.Expr(wireNameExpr(&chplan.ColumnRef{Name: "MetricName"})); err != nil {
		t.Fatal(err)
	}
	expr, args, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := c.QueryStrings(context.Background(),
		"SELECT concat(hex(MetricName), ':', hex(toString("+expr+"))) FROM wire_names", args...)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(names) {
		t.Fatalf("read %d names, want %d", len(rows), len(names))
	}
	for _, row := range rows {
		storedHex, wireHex, _ := strings.Cut(row, ":")
		stored, err := hex.DecodeString(storedHex)
		if err != nil {
			t.Fatal(err)
		}
		got, err := hex.DecodeString(wireHex)
		if err != nil {
			t.Fatal(err)
		}
		want := string(stored)
		if utf8.Valid(stored) {
			want = format.WireMetricName(want)
		}
		if string(got) != want {
			t.Errorf("stored %q: merge key %q, want %q", stored, got, want)
		}
	}
}
