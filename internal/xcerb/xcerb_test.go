package xcerb_test

import (
	"math"
	"os"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/promql"

	"github.com/tsouza/cerberus/internal/xcerb"
)

// TestManifestNamesTheEmbeddedModule: the committed manifest is the digest the
// functions are registered with, in sha256sum format.
func TestManifestNamesTheEmbeddedModule(t *testing.T) {
	t.Parallel()
	manifest, err := os.ReadFile("xcerb.wasm.sha256")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(manifest), xcerb.Digest()+"  xcerb.wasm\n"; got != want {
		t.Errorf("manifest = %q; want %q", got, want)
	}
}

// TestModuleIsACopy: a caller that writes to the module it was handed does not
// change the one the next caller installs.
func TestModuleIsACopy(t *testing.T) {
	t.Parallel()
	xcerb.Module()[0] ^= 0xff
	if got := string(xcerb.Module()[:4]); got != "\x00asm" {
		t.Errorf("module starts with %q; want the WebAssembly magic", got)
	}
}

func TestFunctionNameCarriesTheModuleDigest(t *testing.T) {
	t.Parallel()
	want := "xCerbHistogramQuantile_" + xcerb.Digest()[:12]
	if got := xcerb.HistogramQuantile.Function(); got != want {
		t.Errorf("Function() = %q; want %q", got, want)
	}
}

// TestKnownAnswersAreTheReferences: every known answer is what the pinned
// Prometheus answers, bit for bit.
func TestKnownAnswersAreTheReferences(t *testing.T) {
	t.Parallel()
	for i, a := range xcerb.HistogramQuantile.KnownAnswers() {
		phis, counts, bounds := a.Arguments[0], a.Arguments[1], a.Arguments[2]
		if len(a.Want) != len(phis) {
			t.Fatalf("row %d answers %d values for %d quantiles", i, len(a.Want), len(phis))
		}
		for j, phi := range phis {
			buckets := make(promql.Buckets, 0, len(counts))
			for b, count := range counts {
				bound := math.Inf(1)
				if b < len(bounds) {
					bound = bounds[b]
				}
				buckets = append(buckets, promql.Bucket{UpperBound: bound, Count: count})
			}
			want, _, _, _, _, _ := promql.BucketQuantile(phi, buckets)
			if math.Float64bits(a.Want[j]) != math.Float64bits(want) {
				t.Errorf("row %d, quantile %v: known answer %v (%016x); Prometheus answers %v (%016x)",
					i, phi, a.Want[j], math.Float64bits(a.Want[j]), want, math.Float64bits(want))
			}
		}
	}
}

// registered is the registration ClickHouse 26.6, 26.8 and 26.10 report for a
// function created from this module.
func registered() string {
	return "CREATE FUNCTION " + xcerb.HistogramQuantile.Function() + " LANGUAGE WASM " +
		"ARGUMENTS (phis Array(Float64), counts Array(Float64), bounds Array(Float64)) RETURNS Array(Float64) " +
		"FROM 'xcerb' :: 'xcerb_histogram_quantile' ABI BUFFERED_V1 DETERMINISTIC " +
		"SHA256_HASH '" + xcerb.Digest() + "' SETTINGS serialization_format = 'RowBinary'"
}

func TestVerifyRegistration(t *testing.T) {
	t.Parallel()
	if err := xcerb.HistogramQuantile.VerifyRegistration(registered()); err != nil {
		t.Errorf("a function of this module: %v", err)
	}
	for name, tc := range map[string]struct{ registration, want string }{
		"absent":          {"", "the server has no function"},
		"another module":  {strings.Replace(registered(), xcerb.Digest(), strings.Repeat("0", 64), 1), "without SHA256_HASH"},
		"no digest":       {strings.Replace(registered(), "SHA256_HASH '"+xcerb.Digest()+"' ", "", 1), "without SHA256_HASH"},
		"another export":  {strings.Replace(registered(), ":: 'xcerb_histogram_quantile'", ":: 'other'", 1), "without :: 'xcerb_histogram_quantile'"},
		"other types":     {strings.Replace(registered(), "phis Array(Float64)", "phis Array(Float32)", 1), "without ARGUMENTS"},
		"another result":  {strings.Replace(registered(), "RETURNS Array(Float64)", "RETURNS Float64", 1), "without ARGUMENTS"},
		"another format":  {strings.Replace(registered(), "RowBinary", "MsgPack", 1), "without serialization_format"},
		"another ABI":     {strings.Replace(registered(), "BUFFERED_V1", "ROW_DIRECT", 1), "without ABI BUFFERED_V1"},
		"nondeterminstic": {strings.Replace(registered(), "DETERMINISTIC ", "", 1), "without DETERMINISTIC"},
	} {
		if err := xcerb.HistogramQuantile.VerifyRegistration(tc.registration); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want one saying %q", name, err, tc.want)
		}
	}
}

// answered is what a server whose kernel is right answers.
func answered() string {
	rows := make([]string, 0)
	for _, a := range xcerb.HistogramQuantile.KnownAnswers() {
		rows = append(rows, a.Bits())
	}
	return strings.Join(rows, ";")
}

func TestVerifyAnswers(t *testing.T) {
	t.Parallel()
	right := answered()
	if !strings.HasPrefix(right, "0000000000000000,3FE0000000000000,") || !strings.Contains(right, "7FF8000000000001") {
		t.Fatalf("answers render as %q; want each value's 16 hex digits", right)
	}
	if err := xcerb.HistogramQuantile.VerifyAnswers(right); err != nil {
		t.Errorf("the reference's answers: %v", err)
	}
	for name, tc := range map[string]struct{ got, want string }{
		"one bit off":           {strings.Replace(right, "3FE0000000000000", "3FE0000000000001", 1), "for the known row 0"},
		"another NaN":           {strings.Replace(right, "7FF8000000000001", "7FF8000000000000", 1), "for the known row 1"},
		"negative zero":         {strings.Replace(right, "0000000000000000", "8000000000000000", 1), "for the known row 0"},
		"a missing row":         {right[strings.Index(right, ";")+1:], "of 12 known rows"},
		"nothing":               {"", "answered 1 of 12 known rows"},
		"a value for no answer": {right + "0000000000000000", "for the known row 11"},
	} {
		if err := xcerb.HistogramQuantile.VerifyAnswers(tc.got); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want one saying %q", name, err, tc.want)
		}
	}
}
