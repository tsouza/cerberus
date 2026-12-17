package chclient

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"
)

// Use distinct self-signed test identities, pinned directly by the peer.
func nativeTestIdentity(t *testing.T, usage x509.ExtKeyUsage) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, roots
}

// clickhouse-go hands the native socket straight to its wire handshake.
// The HTTP transport, in contrast, wraps the socket in TLS itself.
func TestClickHouseDialTransport(t *testing.T) {
	server, roots := nativeTestIdentity(t, x509.ExtKeyUsageServerAuth)
	client, clients := nativeTestIdentity(t, x509.ExtKeyUsageClientAuth)
	basic := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	mutual := basic.Clone()
	mutual.Certificates = []tls.Certificate{client}
	wrongName := basic.Clone()
	wrongName.ServerName = "wrong.invalid"
	for _, tc := range []struct {
		name                           string
		protocol                       clickhouse.Protocol
		config                         *tls.Config
		wantTLS, requireClient, reject bool
	}{
		{"plain", clickhouse.Native, nil, false, false, false},
		{"TLS", clickhouse.Native, basic, true, false, false},
		{"mTLS", clickhouse.Native, mutual, true, true, false},
		{"untrusted server name", clickhouse.Native, wrongName, true, false, true},
		{"HTTP transport owns TLS", clickhouse.HTTP, mutual, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer ln.Close()
			done := make(chan error, 1)
			go func() {
				raw, err := ln.Accept()
				if err != nil {
					done <- err
					return
				}
				defer raw.Close()
				_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
				var peer net.Conn = raw
				if tc.wantTLS {
					cfg := &tls.Config{Certificates: []tls.Certificate{server}, MinVersion: tls.VersionTLS12}
					if tc.requireClient {
						cfg.ClientAuth = tls.RequireAndVerifyClientCert
						cfg.ClientCAs = clients
					}
					peer = tls.Server(raw, cfg)
				}
				_, err = io.ReadFull(peer, make([]byte, 1))
				done <- err
			}()
			opts := buildOptions(Config{Protocol: tc.protocol, TLS: tc.config, KeepAliveEnabled: true, DialTimeout: 5 * time.Second})
			conn, err := opts.DialContext(t.Context(), ln.Addr().String())
			if tc.reject {
				if conn != nil {
					conn.Close()
				}
				require.ErrorAs(t, err, new(x509.HostnameError))
				require.Error(t, <-done)
				return
			}
			require.NoError(t, err)
			_, err = conn.Write([]byte{1})
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			require.NoError(t, <-done)
		})
	}
}
