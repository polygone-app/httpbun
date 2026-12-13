package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sharat87/httpbun/server/spec"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(t *testing.T, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// leaf is a certificate signed by ca, as PEM cert and key, for a server (127.0.0.1) or a client.
func (ca testCA) leaf(t *testing.T, name string, serial int64) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func TestMutualTLS(t *testing.T) {
	dir := t.TempDir()
	ca := newCA(t, "cluster-ca")
	serverCert, serverKey := ca.leaf(t, "fake-llm", 2)
	s := spec.Spec{
		TLSCertFile:     filepath.Join(dir, "tls.crt"),
		TLSKeyFile:      filepath.Join(dir, "tls.key"),
		TLSClientCAFile: filepath.Join(dir, "ca.crt"),
	}
	write(t, s.TLSCertFile, serverCert)
	write(t, s.TLSKeyFile, serverKey)
	write(t, s.TLSClientCAFile, ca.pem)

	config, err := TLSConfig(s)
	require.NoError(t, err)
	ts := httptest.NewUnstartedServer(New(spec.Spec{}))
	ts.TLS = config
	ts.StartTLS()
	defer ts.Close()

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	client := func(certificates ...tls.Certificate) *http.Client {
		return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: certificates},
		}}
	}
	served := func(c *http.Client) (*x509.Certificate, error) {
		resp, err := c.Get(ts.URL + "/health")
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.TLS.PeerCertificates[0], nil
	}

	_, err = served(client())
	assert.Error(t, err, "a client without a certificate fails the handshake")

	other := newCA(t, "other-ca")
	otherCert, otherKey := other.leaf(t, "stranger", 3)
	stranger, err := tls.X509KeyPair(otherCert, otherKey)
	require.NoError(t, err)
	_, err = served(client(stranger))
	assert.Error(t, err, "a certificate from another CA fails the handshake")

	clientCert, clientKey := ca.leaf(t, "agentgateway", 4)
	gateway, err := tls.X509KeyPair(clientCert, clientKey)
	require.NoError(t, err)
	leaf, err := served(client(gateway))
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(2), leaf.SerialNumber)

	// A rotated leaf is served on the next handshake, with no restart.
	rotatedCert, rotatedKey := ca.leaf(t, "fake-llm", 5)
	write(t, s.TLSCertFile, rotatedCert)
	write(t, s.TLSKeyFile, rotatedKey)
	leaf, err = served(client(gateway))
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(5), leaf.SerialNumber)
}

func TestTLSConfigRefusesBadFiles(t *testing.T) {
	dir := t.TempDir()
	ca := newCA(t, "cluster-ca")
	cert, key := ca.leaf(t, "fake-llm", 2)
	s := spec.Spec{TLSCertFile: filepath.Join(dir, "tls.crt"), TLSKeyFile: filepath.Join(dir, "tls.key"), TLSClientCAFile: filepath.Join(dir, "ca.crt")}
	write(t, s.TLSCertFile, cert)
	write(t, s.TLSKeyFile, key)
	write(t, s.TLSClientCAFile, []byte("not a certificate"))
	_, err := TLSConfig(s)
	assert.ErrorContains(t, err, "no certificate")
}

func TestHealthHandler(t *testing.T) {
	ts := httptest.NewServer(HealthHandler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/healthz")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp2, err := http.Get(ts.URL + "/get")
	require.NoError(t, err)
	defer resp2.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp2.StatusCode, "the health listener serves nothing else")
}

func TestOpenRefusesMissingScripts(t *testing.T) {
	_, err := Open(spec.Spec{LLMScripts: filepath.Join(t.TempDir(), "missing")})
	assert.Error(t, err)
	_, err = Open(spec.Spec{LLMScripts: "../routes/llm/fake/testdata/scripts"})
	assert.NoError(t, err)
}

// A half TLS configuration must not fall back to plain http, with no client auth.
func TestOpenRefusesHalfTLS(t *testing.T) {
	for name, s := range map[string]spec.Spec{
		"client CA, no cert":  {TLSClientCAFile: "/ca.crt"},
		"cert, no key":        {TLSCertFile: "/tls.crt"},
		"key, no cert":        {TLSKeyFile: "/tls.key"},
		"CA and key, no cert": {TLSClientCAFile: "/ca.crt", TLSKeyFile: "/tls.key"},
	} {
		_, err := Open(s)
		assert.Error(t, err, name)
	}
	_, err := Open(spec.Spec{TLSCertFile: "/tls.crt", TLSKeyFile: "/tls.key", TLSClientCAFile: "/ca.crt"})
	assert.NoError(t, err, "the files are read by TLSConfig, at start")
}

func TestOpenRefusesUnknownLogFormat(t *testing.T) {
	for _, format := range []string{"", "text", "json"} {
		_, err := Open(spec.Spec{LogFormat: format})
		assert.NoError(t, err, format)
	}
	for _, format := range []string{"JSON", "logfmt", "jsonl"} {
		_, err := Open(spec.Spec{LogFormat: format})
		assert.Error(t, err, format)
	}
}

// Fake mode echoes nothing: /any and the any-hosts serve the request's headers.
func TestOpenRefusesEchoModesInFakeMode(t *testing.T) {
	scripts := "../routes/llm/fake/testdata/scripts"
	_, err := Open(spec.Spec{LLMScripts: scripts, RootIsAny: true})
	assert.Error(t, err)
	_, err = Open(spec.Spec{LLMScripts: scripts, AnyHosts: []string{"any.example.com"}})
	assert.Error(t, err)
}
