package chopt

import (
	"strings"
	"testing"
)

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

// TestNestedColumnTTLUnsafeBuild pins that a fleet is judged build by build:
// one unfixed server makes the fleet unsafe whichever position it holds, and
// a fleet whose lowest build is fixed can still hold an unfixed newer line.
func TestNestedColumnTTLUnsafeBuild(t *testing.T) {
	cases := []struct {
		name  string
		fleet []string
		want  string
	}{
		{"empty", nil, ""},
		{"all fixed", []string{"26.8.55.16", "26.8.48.11", "26.12.1.1"}, ""},
		{"unfixed second", []string{"26.8.55.16", "26.8.40.7"}, "26.8.40.7"},
		{"unfixed first", []string{"26.8.40.7", "26.8.55.16"}, "26.8.40.7"},
		{"lowest fixed, newer line unfixed", []string{"26.3.72.6", "26.7.38.18"}, "26.7.38.18"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fleet := make([]Version, 0, len(tc.fleet))
			for _, b := range tc.fleet {
				v, ok := ParseVersion(b)
				if !ok {
					t.Fatalf("ParseVersion(%q) failed", b)
				}
				fleet = append(fleet, v)
			}
			got, unsafe := NestedColumnTTLUnsafeBuild(fleet)
			if unsafe != (tc.want != "") {
				t.Fatalf("NestedColumnTTLUnsafeBuild(%v) unsafe = %v; want %v", tc.fleet, unsafe, tc.want != "")
			}
			if unsafe && got.String() != tc.want {
				t.Errorf("NestedColumnTTLUnsafeBuild(%v) = %s; want %s", tc.fleet, got, tc.want)
			}
		})
	}
}

// TestNestedColumnTTLUnsafeReason pins the refusal wording: an upstream
// build is named plainly, and a vendor build carries the release-line note
// every known-defective-build message uses, since its patch number can sit
// above the upstream fix it is refused under.
func TestNestedColumnTTLUnsafeReason(t *testing.T) {
	upstream, _ := ParseVersion("26.8.40.7")
	const wantUpstream = "ClickHouse 26.8.40.7 lacks the Nested column TTL fix (ClickHouse#129438; fixed in " +
		"26.3.72.6+, 26.8.48.11+, 26.9.40.9+, 26.10.12.13+, 26.11.2.4+, or any 26.12+ build), and a column TTL on " +
		"Events.Attributes / Links.Attributes there wipes or shifts the other Events.* / Links.* subcolumns of the " +
		"spans it expires"
	if got := NestedColumnTTLUnsafeReason(upstream); got != wantUpstream {
		t.Errorf("NestedColumnTTLUnsafeReason(%s) =\n%q\nwant\n%q", upstream, got, wantUpstream)
	}
	vendor, _ := ParseVersion("26.8.60.10001.altinitystable")
	const wantVendorPrefix = "ClickHouse 26.8.60.10001 (a non-upstream build, judged by its release line) lacks the Nested column TTL fix"
	if got := NestedColumnTTLUnsafeReason(vendor); !strings.HasPrefix(got, wantVendorPrefix) {
		t.Errorf("NestedColumnTTLUnsafeReason(%s) = %q; want prefix %q", "26.8.60.10001.altinitystable", got, wantVendorPrefix)
	}
}
