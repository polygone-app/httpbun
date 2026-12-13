package server

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"github.com/sharat87/httpbun/server/spec"
)

// TLSConfig serves the spec's certificate and, with a client CA, requires a client certificate that chains to it
// (ADR 0070: every in-cluster hop is mTLS). The files are re-read on each handshake, so a rotated certificate is served
// with no restart. They are read once here too, so a bad file fails the start.
func TLSConfig(s spec.Spec) (*tls.Config, error) {
	load := func() (*tls.Config, error) {
		cert, err := tls.LoadX509KeyPair(s.TLSCertFile, s.TLSKeyFile)
		if err != nil {
			return nil, err
		}
		config := &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{"h2", "http/1.1"},
		}
		if s.TLSClientCAFile != "" {
			pem, err := os.ReadFile(s.TLSClientCAFile)
			if err != nil {
				return nil, err
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("no certificate in %s", s.TLSClientCAFile)
			}
			config.ClientCAs = pool
			config.ClientAuth = tls.RequireAndVerifyClientCert
		}
		return config, nil
	}
	if _, err := load(); err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return load()
		},
	}, nil
}
