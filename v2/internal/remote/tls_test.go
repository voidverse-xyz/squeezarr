package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Issue a fresh loopback certificate without touching the machine's trust
// store or writing any keys to disk.
func loopbackTLS(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	site := httptest.NewUnstartedServer(handler)
	site.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	site.StartTLS()
	t.Cleanup(site.Close)
	return site
}

func TestStrictWorkerTLS(t *testing.T) {
	l := newLab(t, func(c *PoolConfig) { c.AllowInsecure = false })
	var requests atomic.Int32
	site := loopbackTLS(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		l.pool.ServeHTTP(w, req)
	}))
	l.cfg.URL = "wss" + strings.TrimPrefix(site.URL, "https") + Path
	l.cfg.AllowInsecure = false

	// The default client must reject an unknown issuer. A trusted issuer
	// alone must not bypass hostname verification.
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	trusted := site.Client().Transport.(*http.Transport)
	mismatch := trusted.Clone()
	mismatch.TLSClientConfig.ServerName = "wrong.invalid"
	for _, transport := range []http.RoundTripper{nil, mismatch} {
		r := l.instance(t)
		r.transport = transport
		if err := r.connect(ctx); !errors.Is(err, ErrUnavailable) || ctx.Err() != nil {
			t.Fatalf("unverified endpoint did not fail promptly: %v", err)
		}
	}
	if requests.Load() != 0 || len(l.pool.Workers()) != 0 {
		t.Fatal("an unverified endpoint received the worker credential")
	}

	r := l.instance(t)
	r.transport = trusted
	done := make(chan error, 1)
	go func() { done <- r.connect(ctx) }()
	waitFor(t, func() bool { return len(l.pool.Workers()) == 1 })
	if requests.Load() != 1 {
		t.Fatal("expected one verified enrollment")
	}
	out, err := l.pool.Encode(ctx, l.cfg.ID, l.job(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TLS worker did not stop")
	}
	l.checkClean(t)
}
