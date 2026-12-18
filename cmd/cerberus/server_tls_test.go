package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/tsouza/cerberus/internal/config"
)

func testHTTPIdentity(t *testing.T, usage x509.ExtKeyUsage, issuer *tls.Certificate, adjust ...func(*x509.Certificate)) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	parent, signer := tmpl, key
	if issuer == nil {
		tmpl.IsCA = true
		tmpl.KeyUsage |= x509.KeyUsageCertSign
	} else {
		tmpl.SerialNumber = big.NewInt(int64(usage) + 1)
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{usage}
		tmpl.DNSNames = []string{"cerberus.test"}
		parent = issuer.Leaf
		signer = issuer.PrivateKey.(*ecdsa.PrivateKey)
	}
	for _, f := range adjust {
		f(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

func TestInboundMTLS(t *testing.T) {
	ca := testHTTPIdentity(t, x509.ExtKeyUsageAny, nil)
	other := testHTTPIdentity(t, x509.ExtKeyUsageAny, nil)
	server := testHTTPIdentity(t, x509.ExtKeyUsageServerAuth, &ca)
	client := testHTTPIdentity(t, x509.ExtKeyUsageClientAuth, &ca)
	untrusted := testHTTPIdentity(t, x509.ExtKeyUsageClientAuth, &other)
	expired := testHTTPIdentity(t, x509.ExtKeyUsageClientAuth, &ca, func(c *x509.Certificate) {
		// Inside the issuing CA's validity, so only the leaf's own expiry rejects it.
		c.NotBefore = time.Now().Add(-time.Hour / 2)
		c.NotAfter = time.Now().Add(-time.Minute)
	})
	// The pool holds only the root: a client chain through an intermediate it
	// presents itself must verify, and the same leaf without it must not.
	intermediate := testHTTPIdentity(t, x509.ExtKeyUsageClientAuth, &ca, func(c *x509.Certificate) {
		c.IsCA = true
		c.KeyUsage |= x509.KeyUsageCertSign
	})
	viaIntermediate := testHTTPIdentity(t, x509.ExtKeyUsageClientAuth, &intermediate)
	leafOnly := viaIntermediate
	viaIntermediate.Certificate = append(viaIntermediate.Certificate[:1:1], intermediate.Certificate[0])
	// Chain building tries every presented certificate as an issuer, so a
	// list past the cap is refused before verification even when a valid
	// chain sits inside it.
	padded := viaIntermediate
	padded.Certificate = append([][]byte{}, viaIntermediate.Certificate...)
	for len(padded.Certificate) <= maxPresentedClientCerts {
		padded.Certificate = append(padded.Certificate, other.Certificate[0])
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.Leaf)
	listener := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	healthpb.RegisterHealthServer(gs, health.NewServer())
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && r.URL.Path != "/readyz" && len(r.TLS.VerifiedChains) == 0 {
			t.Error("protected handler reached without a verified identity")
		}
		w.WriteHeader(http.StatusOK)
	})
	cfg := config.HTTPServerConfig{TLS: &tls.Config{
		Certificates: []tls.Certificate{server},
		ClientCAs:    roots,
		ClientAuth:   tls.RequestClientCert,
		MinVersion:   tls.VersionTLS13,
	}}
	srv := buildDualStackServer("", cfg, mux, gs)
	require.NotNil(t, srv.TLSConfig)
	require.True(t, srv.Protocols.HTTP2())
	require.False(t, srv.Protocols.UnencryptedHTTP2())
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(listener, "", "") }()
	t.Cleanup(func() {
		_ = srv.Close()
		gs.Stop()
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	dial := func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }
	tlsFor := func(id *tls.Certificate) *tls.Config {
		c := &tls.Config{RootCAs: roots, ServerName: "cerberus.test", MinVersion: tls.VersionTLS13}
		if id != nil {
			c.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return id, nil }
		}
		return c
	}
	for _, tc := range []struct {
		name string
		id   *tls.Certificate
		ok   bool
	}{
		{"missing", nil, false},
		{"untrusted", &untrusted, false},
		{"wrong EKU", &server, false},
		{"expired", &expired, false},
		{"intermediate withheld", &leafOnly, false},
		{"valid", &client, true},
		{"valid through intermediate", &viaIntermediate, true},
		{"padded past the chain cap", &padded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &http.Transport{
				TLSClientConfig:   tlsFor(tc.id),
				ForceAttemptHTTP2: true,
				DialContext:       func(ctx context.Context, _, addr string) (net.Conn, error) { return dial(ctx, addr) },
			}
			hc := &http.Client{Transport: tr, Timeout: 5 * time.Second}
			defer hc.CloseIdleConnections()
			// Every path below shares one HTTP/2 connection: its chain is
			// verified once, not once per request.
			var verifications atomic.Int32
			verify := verifyClientChains
			verifyClientChains = func(state *tls.ConnectionState, roots *x509.CertPool) [][]*x509.Certificate {
				verifications.Add(1)
				return verify(state, roots)
			}
			defer func() { verifyClientChains = verify }()
			for _, path := range []string{
				"/healthz", "/readyz", "/api/v1/query", "/loki/api/v1/query_range",
				"/loki/api/v1/tail", "/api/search", "/api/v2/traces/abc",
				"/info", "/metrics", "/debug/pprof/", "/healthz/extra",
			} {
				resp, err := hc.Get("https://cerberus.test" + path)
				require.NoError(t, err, path)
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				require.NoError(t, err)
				require.Equal(t, 2, resp.ProtoMajor)
				if tc.ok || path == "/healthz" || path == "/readyz" {
					require.Equal(t, http.StatusOK, resp.StatusCode, path)
					continue
				}
				require.Equal(t, http.StatusUnauthorized, resp.StatusCode, path)
				var envelope map[string]any
				require.NoError(t, json.Unmarshal(body, &envelope))
				if path == "/api/search" || path == "/api/v2/traces/abc" {
					require.Equal(t, true, envelope["error"])
					require.NotEmpty(t, envelope["message"])
				} else {
					require.Equal(t, "error", envelope["status"])
				}
			}
			require.LessOrEqual(t, verifications.Load(), int32(1))
			if tc.ok {
				require.Equal(t, int32(1), verifications.Load())
			}
			conn, err := grpc.NewClient(
				"passthrough:///cerberus.test",
				grpc.WithContextDialer(dial),
				grpc.WithTransportCredentials(credentials.NewTLS(tlsFor(tc.id))),
			)
			require.NoError(t, err)
			defer conn.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Equal(t, codes.Unauthenticated, status.Code(err))
			}
		})
	}
}

func TestInboundMTLSProbeBoundary(t *testing.T) {
	t.Parallel()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	plain := buildDualStackServer("", config.HTTPServerConfig{}, next, nil)
	require.Nil(t, plain.TLSConfig)
	require.True(t, plain.Protocols.HTTP1())
	require.True(t, plain.Protocols.UnencryptedHTTP2())
	w := httptest.NewRecorder()
	plain.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/search", nil))
	require.Equal(t, http.StatusNoContent, w.Code)

	protected := requireClientCert(x509.NewCertPool(), next)
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"HEAD", "/readyz", http.StatusNoContent},
		{"HEAD", "/healthz", http.StatusNoContent},
		{"POST", "/healthz", http.StatusUnauthorized},
		{"GET", "/readyz/", http.StatusUnauthorized},
		{"GET", "/healthz/../info", http.StatusUnauthorized},
		{"GET", "/api/v1/query", http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(tc.method, "https://cerberus.test"+tc.path, nil)
		req.Header.Set("X-Forwarded-Client-Cert", "untrusted")
		w := httptest.NewRecorder()
		protected.ServeHTTP(w, req)
		require.Equal(t, tc.want, w.Code, "%s %s", tc.method, tc.path)
	}
}

// A connection's chain is verified once, so a certificate that expires while
// the connection stays open must still be refused on its later requests.
func TestCurrentChainsRechecksValidity(t *testing.T) {
	t.Parallel()
	ca := testHTTPIdentity(t, x509.ExtKeyUsageAny, nil)
	client := testHTTPIdentity(t, x509.ExtKeyUsageClientAuth, &ca)
	chains := [][]*x509.Certificate{{client.Leaf, ca.Leaf}}
	require.Len(t, currentChains(chains, time.Now()), 1)
	require.Empty(t, currentChains(chains, client.Leaf.NotAfter.Add(time.Second)))
	require.Empty(t, currentChains(chains, client.Leaf.NotBefore.Add(-time.Second)))
}
