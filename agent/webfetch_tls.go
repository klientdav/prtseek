package agent

import (
	"crypto/tls"
	"crypto/x509"
	"os"
)

// tlsConfigWithPool builds a TLS config that trusts the given roots plus the
// system pool.
func tlsConfigWithPool(pool *x509.CertPool) *tls.Config {
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

// loadCA reads a PEM CA bundle and merges it with the system roots. Returns nil
// when the file is unreadable or holds no certificates — the caller then leaves
// TLSClientConfig nil and uses system roots, which is the safe default.
//
// Unlike the SDK (which silently degraded and produced an opaque
// "certificate signed by unknown authority"), a missing CA here means the fetch
// tool simply won't use the MITM proxy's trust — but because fetchClient only
// attaches the CA on the proxied path, and the retry path is direct, TLS still
// succeeds on the retry rather than failing outright.
func loadCA(path string) *x509.CertPool {
	if path == "" {
		return nil
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil
	}
	return pool
}
