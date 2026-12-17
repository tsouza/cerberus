package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"strconv"
	"strings"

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
		chains := verifiedClientChains(r.TLS, roots)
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
	if roots == nil || state == nil || len(state.PeerCertificates) == 0 {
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
