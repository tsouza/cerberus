package config

import (
	"crypto/tls"
	"fmt"

	"github.com/spf13/viper"
)

func setHTTPTLSDefaults(v *viper.Viper) {
	v.SetDefault(envHTTPTLSEnabled, false)
	v.SetDefault(envHTTPTLSCertFile, "")
	v.SetDefault(envHTTPTLSKeyFile, "")
	v.SetDefault(envHTTPTLSClientCAFile, "")
}

// httpTLSFromEnv loads the inbound trust bundle separately from the outbound
// ClickHouse client. A partial configuration must never start a plaintext API.
func httpTLSFromEnv(v *viper.Viper) (*tls.Config, error) {
	enabled, err := getBool(v, envHTTPTLSEnabled)
	if err != nil {
		return nil, err
	}
	cert := getString(v, envHTTPTLSCertFile)
	key := getString(v, envHTTPTLSKeyFile)
	ca := getString(v, envHTTPTLSClientCAFile)
	if !enabled {
		if cert != "" || key != "" || ca != "" {
			return nil, fmt.Errorf("HTTP TLS files require %s=true", envHTTPTLSEnabled)
		}
		return nil, nil
	}
	if cert == "" || key == "" || ca == "" {
		return nil, fmt.Errorf("%s requires %s, %s and %s", envHTTPTLSEnabled, envHTTPTLSCertFile, envHTTPTLSKeyFile, envHTTPTLSClientCAFile)
	}
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, fmt.Errorf("load HTTP server key pair: %w", err)
	}
	roots, err := loadCAPool(ca)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envHTTPTLSClientCAFile, err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pair},
		ClientCAs:    roots,
		// The HTTP dispatcher verifies the chain before serving protected routes.
		// Rejecting clients here would also reject certificate-free kubelet probes.
		ClientAuth: tls.RequestClientCert,
	}, nil
}
