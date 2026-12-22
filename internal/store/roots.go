package store

import (
	"crypto/x509"
	"sync"

	"golang.org/x/crypto/x509roots/fallback/bundle"
)

var systemAndBundledRoots = sync.OnceValue(func() *x509.CertPool {
	system, err := x509.SystemCertPool()
	if err != nil {
		system = x509.NewCertPool()
	}
	return withBundledRoots(system)
})

// withBundledRoots adds the public root certificates to those of the system,
// because the machine used in an emergency restore may lack them. Go's own
// fallback isn't enough: it applies only when the system has no certificate at
// all, and the Debian PostgreSQL image has a self-signed dummy.
func withBundledRoots(system *x509.CertPool) *x509.CertPool {
	pool := system.Clone()
	for root := range bundle.Roots() {
		cert, err := x509.ParseCertificate(root.Certificate)
		if err != nil {
			continue
		}
		if root.Constraint == nil {
			pool.AddCert(cert)
		} else {
			pool.AddCertWithConstraint(cert, root.Constraint)
		}
	}
	return pool
}
