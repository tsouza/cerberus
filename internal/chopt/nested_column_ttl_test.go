package chopt

import "testing"

// TestNestedColumnTTLSafe pins the fix boundary on every release line: the
// last released build before each line's backport, the first released build
// with it, the lines that never received it, and the lines past the fix.
// Every non-vendor build named here was probed on its published
// clickhouse/clickhouse-server tag with a column TTL on one subcolumn of a
// Nested column in a Wide part.
func TestNestedColumnTTLSafe(t *testing.T) {
	cases := []struct {
		build string
		safe  bool
	}{
		{"24.8.14.39", false},
		{"25.3.14.14", false},
		{"25.9.7.56", false},
		{"25.12.11.4", false},
		{"26.3.71.3", false},
		{"26.3.72.6", true},
		{"26.3.77.6", true},
		{"26.4.1.1", false},
		{"26.7.38.18", false},
		{"26.8.40.7", false},
		{"26.8.47.5", false},
		{"26.8.48.11", true},
		{"26.8.55.16", true},
		{"26.9.39.7", false},
		{"26.9.40.9", true},
		{"26.10.11.12", false},
		{"26.10.12.13", true},
		{"26.11.1.2942", false},
		{"26.11.2.4", true},
		{"26.12.1.1", true},
		{"27.1.1.1", true},
		// A vendor build's patch numbers are not upstream's, so it is judged
		// by its line: a line that received a backport is refused, a line
		// past the fix is not.
		{"26.8.60.10001.altinitystable", false},
		{"26.3.80.10001.altinitystable", false},
		{"26.12.1.10001.altinitystable", true},
	}
	for _, tc := range cases {
		server, ok := ParseVersion(tc.build)
		if !ok {
			t.Fatalf("ParseVersion(%q) failed", tc.build)
		}
		if got := NestedColumnTTLSafe(server); got != tc.safe {
			t.Errorf("NestedColumnTTLSafe(%s) = %v; want %v", tc.build, got, tc.safe)
		}
	}
}

// TestNestedColumnTTLFixedVersions pins the operator-facing list a refusal
// names, so a boundary edit shows up in the message too.
func TestNestedColumnTTLFixedVersions(t *testing.T) {
	const want = "26.3.72.6+, 26.8.48.11+, 26.9.40.9+, 26.10.12.13+, 26.11.2.4+, or any 26.12+ build"
	if got := NestedColumnTTLFixedVersions(); got != want {
		t.Errorf("NestedColumnTTLFixedVersions() = %q; want %q", got, want)
	}
}
