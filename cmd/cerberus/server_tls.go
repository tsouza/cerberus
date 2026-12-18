package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/tsouza/cerberus/internal/api/httperr"
	"github.com/tsouza/cerberus/internal/api/loki"
	"github.com/tsouza/cerberus/internal/api/prom"
	"github.com/tsouza/cerberus/internal/api/tempo"
)

func listenAndServe(srv *http.Server) error {
	if srv.TLSConfig == nil {
		return srv.ListenAndServe()
	}
	// The loader already validated the key pair. Do not reopen files at bind time.
	return srv.ListenAndServeTLS("", "")
}

func isGRPCRequest(r *http.Request) bool {
	return r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}

// maxPresentedClientCerts bounds the certificates a client may present: its
// leaf and the intermediates that chain it to the client CA. x509 chain
// building tries every presented certificate as a candidate issuer, so an
// unbounded list lets a client with no trusted credential spend up to x509's
// own signature-check ceiling of server CPU on one verification.
const maxPresentedClientCerts = 4

// verifyClientChains is verifiedClientChains, held in a variable so a test can
// count how often a connection's chain is verified.
var verifyClientChains = verifiedClientChains

type clientIdentityKey struct{}

// clientIdentity holds one TLS connection's verified client chains. A TLS 1.3
// connection cannot change its peer certificates, so the chain is verified on
// the connection's first protected request and every later request re-checks
// only the certificates' validity windows.
type clientIdentity struct {
	once   sync.Once
	chains [][]*x509.Certificate
}

// withClientIdentity is the TLS listener's http.Server.ConnContext: it gives
// each accepted connection its own clientIdentity.
func withClientIdentity(ctx context.Context, _ net.Conn) context.Context {
	return context.WithValue(ctx, clientIdentityKey{}, new(clientIdentity))
}

// RequestClientCert lets kubelet reach the two HTTPS probes. Verify all
// other requests here, before dispatch to either HTTP or gRPC. This also
// checks certificate expiry on long-lived HTTP/2 connections.
func requireClientCert(roots *x509.CertPool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probe := (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			(r.URL.EscapedPath() == "/healthz" || r.URL.EscapedPath() == "/readyz")
		if probe && !isGRPCRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		id, ok := r.Context().Value(clientIdentityKey{}).(*clientIdentity)
		if !ok {
			rejectClient(w, r)
			return
		}
		id.once.Do(func() { id.chains = verifyClientChains(r.TLS, roots) })
		chains := currentChains(id.chains, time.Now())
		if len(chains) == 0 {
			rejectClient(w, r)
			return
		}
		// ConnectionState can be shared by concurrent requests. Expose verified
		// identity to downstream handlers without mutating the shared state.
		state := *r.TLS
		state.VerifiedChains = chains
		r = r.WithContext(r.Context())
		r.TLS = &state
		next.ServeHTTP(w, r)
	})
}

func verifiedClientChains(state *tls.ConnectionState, roots *x509.CertPool) [][]*x509.Certificate {
	if roots == nil || state == nil || len(state.PeerCertificates) == 0 ||
		len(state.PeerCertificates) > maxPresentedClientCerts {
		return nil
	}
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	chains, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		return nil
	}
	return chains
}

// currentChains keeps the chains whose every certificate is valid at now.
func currentChains(chains [][]*x509.Certificate, now time.Time) [][]*x509.Certificate {
	var current [][]*x509.Certificate
	for _, chain := range chains {
		valid := true
		for _, cert := range chain {
			if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
				valid = false
				break
			}
		}
		if valid {
			current = append(current, chain)
		}
	}
	return current
}

func rejectClient(w http.ResponseWriter, r *http.Request) {
	const message = "a trusted client certificate is required"
	const kind = "unauthorized"
	if isGRPCRequest(r) {
		// gRPC trailers-only response.
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", strconv.Itoa(int(codes.Unauthenticated)))
		w.Header().Set("Grpc-Message", message)
		w.WriteHeader(http.StatusOK)
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/loki/"):
		httperr.WriteJSON(w, http.StatusUnauthorized, loki.Response{Status: "error", ErrorType: kind, Error: message})
	case strings.HasPrefix(r.URL.Path, "/api/") && !strings.HasPrefix(r.URL.Path, "/api/v1/"):
		httperr.WriteJSON(w, http.StatusUnauthorized, tempo.ErrorResponse{Error: true, Message: message})
	default:
		httperr.WriteJSON(w, http.StatusUnauthorized, prom.Response{Status: "error", ErrorType: kind, Error: message})
	}
}
