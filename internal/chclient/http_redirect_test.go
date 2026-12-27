package chclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// TestHTTPProtocol_RedirectIsRefusedOnce pins what an operator behind a
// redirecting HTTP endpoint sees over CERBERUS_CH_PROTOCOL=http: the typed
// driver error naming the cause, on the first attempt, with nothing sent to
// the redirect target.
func TestHTTPProtocol_RedirectIsRefusedOnce(t *testing.T) {
	var targetHits, frontHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits.Add(1) }))
	t.Cleanup(target.Close)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		frontHits.Add(1)
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(front.Close)

	c, err := New(Config{Protocol: clickhouse.HTTP, Addr: strings.TrimPrefix(front.URL, "http://")})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	if err := c.Ping(context.Background()); !errors.Is(err, clickhouse.ErrHTTPRedirectNotAllowed) {
		t.Errorf("Ping error = %v, want one that wraps %v", err, clickhouse.ErrHTTPRedirectNotAllowed)
	}
	if got := frontHits.Load(); got != 1 {
		t.Errorf("configured endpoint got %d requests, want 1", got)
	}
	if got := targetHits.Load(); got != 0 {
		t.Errorf("redirect target got %d requests, want 0", got)
	}
}
