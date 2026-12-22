package store

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/crypto/x509roots/fallback/bundle"
)

func TestCertificateErrorsAreNotRetried(t *testing.T) {
	srv := httptest.NewTLSServer(nil) // signed by nobody we know
	defer srv.Close()
	st := NewS3(S3Config{Endpoint: srv.URL, Region: "auto", Bucket: "b", PathStyle: true, AccessKeyID: "a", SecretAccessKey: "b"})
	start := time.Now()
	_, err := st.Stat(t.Context(), "x")
	var ce *tls.CertificateVerificationError
	if !errors.As(err, &ce) {
		t.Errorf("got %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("gave up only after %s", d)
	}
}

// A system store with only a dummy certificate, as in the Debian PostgreSQL
// image, must not hide the bundled ones, and a private authority must stay.
func TestBundledRootsAreAdded(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	system := x509.NewCertPool()
	system.AddCert(srv.Certificate())
	pool := withBundledRoots(system)

	if _, err := srv.Certificate().Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Errorf("the system's own certificate is gone: %v", err)
	}
	checked := 0
	for root := range bundle.Roots() {
		if root.Constraint != nil {
			continue
		}
		cert, err := x509.ParseCertificate(root.Certificate)
		if err != nil {
			t.Fatal(err)
		}
		opts := x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}, CurrentTime: cert.NotBefore.Add(time.Hour)}
		if _, err := cert.Verify(opts); err != nil {
			t.Errorf("%s: %v", cert.Subject, err)
		}
		checked++
	}
	if checked < 50 {
		t.Errorf("only %d bundled certificates", checked)
	}
}
