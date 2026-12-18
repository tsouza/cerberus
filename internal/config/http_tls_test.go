package config

import (
	"crypto/tls"
	"fmt"
	"testing"
)

func TestHTTPServerTLS(t *testing.T) {
	clearAllEnv(t)
	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPServer.TLS != nil {
		t.Fatal("unexpected TLS config on default listener")
	}
	ca, cert, key := genTestPKI(t)
	dir := t.TempDir()
	certFile := writeFile(t, dir, "server.crt", cert)
	keyFile := writeFile(t, dir, "server.key", key)
	caFile := writeFile(t, dir, "clients.crt", ca)
	writeConfigFile(t, fmt.Sprintf("http:\n  tls:\n    enabled: true\n    certFile: %q\n    keyFile: %q\n    clientCAFile: %q\n", certFile, keyFile, caFile))
	cfg, err = FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.HTTPServer.TLS
	if c == nil || c.ClientAuth != tls.RequestClientCert || c.ClientCAs == nil || len(c.Certificates) != 1 || c.MinVersion != tls.VersionTLS13 {
		t.Fatal("incomplete HTTP TLS configuration")
	}
	if cfg.ClickHouse.TLS != nil {
		t.Fatal("HTTP settings leaked into ClickHouse client")
	}
	_, _, otherKey := genTestPKI(t)
	t.Setenv(envHTTPTLSKeyFile, writeFile(t, dir, "mismatch.key", otherKey))
	if _, err = FromEnv(); err == nil {
		t.Fatal("mismatched server key accepted")
	}
	t.Setenv(envHTTPTLSKeyFile, keyFile)
	t.Setenv(envHTTPTLSClientCAFile, keyFile)
	if _, err = FromEnv(); err == nil {
		t.Fatal("non-CA environment override accepted")
	}
}

func TestHTTPServerTLSRejectsPartialConfig(t *testing.T) {
	for _, env := range []string{"CERBERUS_HTTP_TLS_ENABLED", "CERBERUS_HTTP_TLS_CERT_FILE", "CERBERUS_HTTP_TLS_KEY_FILE", "CERBERUS_HTTP_TLS_CLIENT_CA_FILE"} {
		t.Run(env, func(t *testing.T) {
			clearAllEnv(t)
			t.Setenv(env, "true")
			if _, err := FromEnv(); err == nil {
				t.Fatal("incomplete configuration accepted")
			}
		})
	}
}
