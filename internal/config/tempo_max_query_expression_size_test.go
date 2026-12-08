package config

import (
	"strings"
	"testing"
)

// TestFromEnv_TempoMaxQueryExpressionSize_Default confirms an unset knob
// resolves to internal/schema's default, Tempo's 128 KiB, and lands on the
// traces schema the Tempo head parses with.
func TestFromEnv_TempoMaxQueryExpressionSize_Default(t *testing.T) {
	t.Setenv(envTempoMaxQueryExprSize, "")
	cfg, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	const tempoDefault = 131072
	if cfg.Traces.MaxQueryExpressionSizeBytes != tempoDefault {
		t.Errorf("Traces.MaxQueryExpressionSizeBytes = %d; want %d", cfg.Traces.MaxQueryExpressionSizeBytes, tempoDefault)
	}
}

// TestFromEnv_TempoMaxQueryExpressionSize_Override confirms a raw byte count
// and a humanized size both reach the traces schema.
func TestFromEnv_TempoMaxQueryExpressionSize_Override(t *testing.T) {
	cases := []struct {
		val  string
		want int
	}{
		{"1000", 1000},
		{"256Ki", 256 * 1024},
		{"1Mi", 1024 * 1024},
	}
	for _, tc := range cases {
		t.Run(tc.val, func(t *testing.T) {
			t.Setenv(envTempoMaxQueryExprSize, tc.val)
			cfg, err := FromEnv()
			if err != nil {
				t.Fatalf("FromEnv(%q): %v", tc.val, err)
			}
			if cfg.Traces.MaxQueryExpressionSizeBytes != tc.want {
				t.Errorf("Traces.MaxQueryExpressionSizeBytes(%q) = %d; want %d", tc.val, cfg.Traces.MaxQueryExpressionSizeBytes, tc.want)
			}
		})
	}
}

// TestFromEnv_TempoMaxQueryExpressionSize_Rejected confirms a zero, negative
// or malformed value fails fast at startup, naming the env var: zero would
// refuse every query.
func TestFromEnv_TempoMaxQueryExpressionSize_Rejected(t *testing.T) {
	for _, val := range []string{"0", "-1", "lots"} {
		t.Run(val, func(t *testing.T) {
			t.Setenv(envTempoMaxQueryExprSize, val)
			_, err := FromEnv()
			if err == nil {
				t.Fatalf("FromEnv(%q) succeeded; want an error", val)
			}
			if !strings.Contains(err.Error(), envTempoMaxQueryExprSize) {
				t.Errorf("FromEnv(%q) error %q does not name %s", val, err, envTempoMaxQueryExprSize)
			}
		})
	}
}
