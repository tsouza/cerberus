package tempo

import (
	"net/http"
	"runtime/debug"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tsouza/cerberus/internal/schema"
)

// tempoDefaultSizeCapMessage is reference Tempo's refusal text at its default
// max_query_expression_size_bytes (131072), as its query frontend's
// queryValidatorWare words it. Written out rather than derived from
// QueryExpressionTooLargeError so a drift in either the text or the default
// fails here.
const tempoDefaultSizeCapMessage = "TraceQL expression exceeds the configured maximum size of 131072 bytes, " +
	"reduce the query expression size or contact your system administrator"

// sizeCapQuery returns a well-formed TraceQL metrics query exactly n bytes
// long: an equality on a string attribute whose literal pads the query to n,
// piped into rate(). Every surface parses it, so its length alone decides
// whether the cap refuses it.
func sizeCapQuery(t *testing.T, n int) string {
	t.Helper()
	const head, tail = `{ .pad = "`, `" } | rate()`
	pad := n - len(head) - len(tail)
	if pad < 0 {
		t.Fatalf("sizeCapQuery(%d): shorter than the query's fixed text", n)
	}
	q := head + strings.Repeat("x", pad) + tail
	if len(q) != n {
		t.Fatalf("sizeCapQuery(%d) built %d bytes", n, len(q))
	}
	return q
}

// multibyteSizeCapQuery is sizeCapQuery padded with a two-byte rune
// instead of `x`: n bytes long but about half as many runes.
func multibyteSizeCapQuery(t *testing.T, n int) string {
	t.Helper()
	const head, tail, twoByteRune = `{ .pad = "`, `" } | rate()`, "é"
	pad := n - len(head) - len(tail)
	q := head + strings.Repeat(twoByteRune, pad/len(twoByteRune)) + strings.Repeat("x", pad%len(twoByteRune)) + tail
	if len(q) != n {
		t.Fatalf("multibyteSizeCapQuery(%d) built %d bytes", n, len(q))
	}
	return q
}

// shortQueryBytes is the length of the control query the at-limit outcome is
// compared with: far below any cap, so it shows what a surface answers for
// the query shape itself.
const shortQueryBytes = 64

// TestQueryExpressionSizeCap pins reference Tempo's query-size cap on every
// surface that parses a client's TraceQL: a query one byte longer than 128
// KiB answers 400 with Tempo's message, also when its bytes are two-byte
// runes, and a query of exactly 128 KiB answers what the same query shape
// answers far below the cap.
func TestQueryExpressionSizeCap(t *testing.T) {
	t.Parallel()

	maxBytes := schema.DefaultMaxQueryExpressionSizeBytes
	over := sizeCapQuery(t, maxBytes+1)
	// Over the cap in bytes, under it in runes: Tempo measures bytes.
	overMultibyte := multibyteSizeCapQuery(t, maxBytes+1)
	if runes := utf8.RuneCountInString(overMultibyte); runes > maxBytes {
		t.Fatalf("the two-byte-rune query has %d runes; want at most %d", runes, maxBytes)
	}
	atLimit := sizeCapQuery(t, maxBytes)
	short := sizeCapQuery(t, shortQueryBytes)
	for _, ep := range parseSurfaces(t) {
		t.Run(ep.name, func(t *testing.T) {
			t.Parallel()
			status, msg := ep.invoke(t, newPipelineHandler(), over)
			if status != http.StatusBadRequest || msg != tempoDefaultSizeCapMessage {
				t.Errorf("128 KiB + 1 byte: got %d %q; want %d %q", status, msg, http.StatusBadRequest, tempoDefaultSizeCapMessage)
			}
			status, msg = ep.invoke(t, newPipelineHandler(), overMultibyte)
			if status != http.StatusBadRequest || msg != tempoDefaultSizeCapMessage {
				t.Errorf("128 KiB + 1 byte of two-byte runes: got %d %q; want %d %q", status, msg, http.StatusBadRequest, tempoDefaultSizeCapMessage)
			}
			wantStatus, wantMsg := ep.invoke(t, newPipelineHandler(), short)
			if wantStatus != http.StatusOK {
				t.Fatalf("control query answered %d %q; want 200", wantStatus, wantMsg)
			}
			if status, msg := ep.invoke(t, newPipelineHandler(), atLimit); status != wantStatus || msg != wantMsg {
				t.Errorf("exactly 128 KiB: got %d %q; want the control query's %d %q", status, msg, wantStatus, wantMsg)
			}
		})
	}
}

// TestQueryExpressionSizeCapFollowsSchema pins that every surface reads the
// cap from the traces schema the handler was built with, which is where
// CERBERUS_TEMPO_MAX_QUERY_EXPRESSION_SIZE_BYTES lands, and that the message
// names the configured maximum.
func TestQueryExpressionSizeCapFollowsSchema(t *testing.T) {
	t.Parallel()

	const maxBytes = 1000
	const want = "TraceQL expression exceeds the configured maximum size of 1000 bytes, " +
		"reduce the query expression size or contact your system administrator"
	s := schema.DefaultOTelTraces()
	s.MaxQueryExpressionSizeBytes = maxBytes
	over := sizeCapQuery(t, maxBytes+1)
	atLimit := sizeCapQuery(t, maxBytes)
	for _, ep := range parseSurfaces(t) {
		t.Run(ep.name, func(t *testing.T) {
			t.Parallel()
			h := New(pipelineStubQuerier{}, s, "v1.0.0-test", nil)
			if status, msg := ep.invoke(t, h, over); status != http.StatusBadRequest || msg != want {
				t.Errorf("%d bytes: got %d %q; want %d %q", maxBytes+1, status, msg, http.StatusBadRequest, want)
			}
			if status, msg := ep.invoke(t, h, atLimit); status != http.StatusOK {
				t.Errorf("%d bytes: got %d %q; want 200", maxBytes, status, msg)
			}
		})
	}
}

// TestDeepestQueryUnderCapAnswersParseError drives the deepest nesting the
// cap admits — 128 KiB of `(` — through every surface and asserts each
// answers the parse error reference Tempo answers (400) rather than
// overflowing the goroutine stack, which would kill the test process. The
// surfaces run one after another, and each subtest hands its memory back
// before the next starts: a parse grows its goroutine's stack in
// proportion to the nesting depth, to a few hundred MiB here, and a dead
// goroutine's stack stays resident until a collection frees it.
func TestDeepestQueryUnderCapAnswersParseError(t *testing.T) {
	parens := strings.Repeat("(", schema.DefaultMaxQueryExpressionSizeBytes)
	for _, ep := range parseSurfaces(t) {
		t.Run(ep.name, func(t *testing.T) {
			t.Cleanup(debug.FreeOSMemory)
			status, msg := ep.invoke(t, newPipelineHandler(), parens)
			if status != http.StatusBadRequest {
				t.Errorf("status: got %d want %d (msg=%.200s)", status, http.StatusBadRequest, msg)
			}
			if msg == tempoDefaultSizeCapMessage {
				t.Errorf("a query of exactly the maximum size was refused by the cap")
			}
		})
	}
}
