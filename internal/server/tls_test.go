package server

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTLSListenerRejectsPlaintextAndShutsDown(t *testing.T) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(fixture.Close)
	pair := fixture.TLS.Certificates[0]
	pkcs8, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	for path, pemBlock := range map[string]pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: pair.Certificate[0]},
		keyFile:  {Type: "PRIVATE KEY", Bytes: pkcs8},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(&pemBlock), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const loopback = "127.0.0.1:0"
	testBadTLSCredentials(t, loopback, certFile, keyFile, pair)
	listener, err := ListenTLS(ctx, loopback, certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int64
	done := make(chan error, 1)
	go func() {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusNoContent)
		})
		done <- listener.Serve(ctx, h, time.Second, slog.New(slog.DiscardHandler))
	}()
	literalAddr := listener.Addr().String()
	if _, err := ListenTLS(ctx, literalAddr, certFile, keyFile); err == nil || !strings.Contains(err.Error(), "bind TLS listener") {
		t.Errorf("ListenTLS on a busy address returned %v", err)
	}
	for _, tt := range []struct {
		url  string
		want int
	}{{"http://" + literalAddr, http.StatusBadRequest}, {"https://" + literalAddr, http.StatusNoContent}} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tt.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := fixture.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tt.want {
			t.Errorf("%s returned %d, want %d", tt.url, resp.StatusCode, tt.want)
		}
	}
	if hits := requests.Load(); hits != 1 {
		t.Errorf("handler saw %d requests, want the TLS request alone", hits)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TLS listener did not shut down")
	}
}

func testBadTLSCredentials(t *testing.T, addr, certFile, keyFile string, pair tls.Certificate) {
	t.Helper()
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	signer := pair.PrivateKey.(crypto.Signer)
	clientCert, err := x509.CreateCertificate(rand.Reader, template, template, signer.Public(), signer)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := func(der []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}) }
	clientPath, chainPath := filepath.Join(t.TempDir(), "client.crt"), filepath.Join(t.TempDir(), "chain.crt")
	for path, data := range map[string][]byte{
		clientPath: certPEM(clientCert),
		chainPath:  append(certPEM(pair.Certificate[0]), certPEM([]byte("not DER"))...),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct{ name, cert, key, want string }{
		{"missing key", certFile, filepath.Join(t.TempDir(), "missing.key"), "load TLS"},
		{"invalid key", certFile, certFile, "load TLS"},
		{"client-only certificate", clientPath, keyFile, "does not allow server authentication"},
		{"unreadable chain certificate", chainPath, keyFile, "parse TLS certificate 2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ListenTLS(t.Context(), addr, tt.cert, tt.key); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ListenTLS returned %v, want %q", err, tt.want)
			}
		})
	}
}
