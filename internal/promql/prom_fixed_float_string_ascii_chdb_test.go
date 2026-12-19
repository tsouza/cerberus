//go:build chdb

package promql

import (
	"database/sql"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/chsql"
)

// pffASCIISeed seeds the random bit patterns
// TestPromFixedFloatStringIsASCII renders.
const pffASCIISeed = 4947

// pffASCIIRandomValues is how many random bit patterns it renders besides
// the special values.
const pffASCIIRandomValues = 4096

// TestPromFixedFloatStringIsASCII runs the 'f' formatter of a bucket bound
// ([promFixedFloatBoundStringExpr]) over every special Float64 and
// thousands of random bit patterns in chDB, and pins that each rendering is ASCII and is
// Go's strconv.FormatFloat(v, 'f', -1, 64). A regex over a classic bucket's
// `le` matches this rendering with no invalid-UTF-8 guard, because chsql
// proves it ASCII from its structure (asciiByConstruction); this is the same
// claim checked on the values themselves.
func TestPromFixedFloatStringIsASCII(t *testing.T) {
	t.Parallel()

	values := []float64{
		0, math.Copysign(0, -1), 1, -1, math.NaN(), math.Inf(1), math.Inf(-1),
		math.MaxFloat64, -math.MaxFloat64, math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64,
		0x1p-1022, 1e-7, 1e-8, 9.999999999999999e-8, 1e21, 1e22, 1.2345e22, 123456789012345680000,
		0.1, 2.5, 5e-324, 1.7976931348623157e308,
	}
	r := rand.New(rand.NewPCG(pffASCIISeed, pffASCIISeed))
	for range pffASCIIRandomValues {
		values = append(values, math.Float64frombits(r.Uint64()))
	}

	db, err := sql.Open("chdb", "")
	if err != nil {
		t.Fatalf("open chdb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	bits := make([]string, len(values))
	for i, v := range values {
		bits[i] = strconv.FormatUint(math.Float64bits(v), 10)
	}
	b := chsql.NewBuilder()
	if err := b.Expr(promFixedFloatBoundStringExpr(&chplan.FuncCall{
		Fn: chplan.FnReinterpretAsFloat64, Args: []chplan.Expr{&chplan.BareIdent{Name: "bits"}},
	})); err != nil {
		t.Fatalf("emit: %v", err)
	}
	rendered, args, err := b.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	rows, err := db.Query("SELECT bits, "+rendered+" FROM (SELECT arrayJoin(["+strings.Join(bits, ",")+"]) AS bits)", args...)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	seen := 0
	for rows.Next() {
		var (
			pattern uint64
			got     string
		)
		if err := rows.Scan(&pattern, &got); err != nil {
			t.Fatalf("scan: %v", err)
		}
		seen++
		v := math.Float64frombits(pattern)
		for i := 0; i < len(got); i++ {
			if got[i] >= utf8.RuneSelf {
				t.Errorf("%v (bits %#x) renders %q, with the non-ASCII byte %#x at %d", v, pattern, got, got[i], i)
				break
			}
		}
		if want := strconv.FormatFloat(v, 'f', -1, 64); got != want {
			t.Errorf("%v (bits %#x) renders %q, want Go's %q", v, pattern, got, want)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if seen != len(values) {
		t.Fatalf("rendered %d values, want %d", seen, len(values))
	}
}
