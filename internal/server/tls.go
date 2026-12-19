package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"time"
)

// TLSListener is a bound socket with a validated server certificate.
type TLSListener struct {
	listener net.Listener
	tls      *tls.Config
}

// ListenTLS loads the PEM pair and binds addr before returning. It never
// serves cleartext. The caller must pass the listener to Serve.
func ListenTLS(ctx context.Context, addr, certFile, keyFile string) (*TLSListener, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("server: load TLS certificate and key: %w", err)
	}
	now := time.Now()
	for i, der := range cert.Certificate {
		c := cert.Leaf
		if i != 0 || c == nil {
			c, err = x509.ParseCertificate(der)
			if err != nil {
				return nil, fmt.Errorf("server: parse TLS certificate %d: %w", i+1, err)
			}
		}
		if now.Before(c.NotBefore) || now.After(c.NotAfter) {
			return nil, fmt.Errorf("server: TLS certificate %d is outside its validity period", i+1)
		}
		if len(c.ExtKeyUsage)+len(c.UnknownExtKeyUsage) > 0 &&
			!slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageAny) && !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
			return nil, fmt.Errorf("server: TLS certificate %d does not allow server authentication", i+1)
		}
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("server: bind TLS listener: %w", err)
	}
	return &TLSListener{
		listener: listener,
		tls:      &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}, nil
}

// Addr reports the bound TCP address.
func (l *TLSListener) Addr() net.Addr { return l.listener.Addr() }

// Serve runs h over TLS and closes the socket on shutdown.
func (l *TLSListener) Serve(ctx context.Context, h http.Handler, drain time.Duration, logger *slog.Logger) error {
	defer func() { _ = l.listener.Close() }()
	srv := newHTTPServer(h)
	srv.TLSConfig = l.tls
	logger.Info("listening with TLS", "addr", l.Addr().String())
	return serveUntil(ctx, srv, func() error { return srv.ServeTLS(l.listener, "", "") }, drain, logger)
}
