package chsql

import "testing"

func TestIdent_EscapesBackslashAndBacktick(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"a":     "`a`",
		"a`b":   "`a``b`",
		`a\`:    "`a\\\\`",
		"a\\`b": "`a\\\\``b`",
	} {
		b := NewBuilder()
		b.Ident(name)
		if got, _, _ := b.Build(); got != want {
			t.Errorf("Ident(%q) = %s, want %s", name, got, want)
		}
	}
}
