package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"golang.org/x/sync/errgroup"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/server"
	"github.com/home-operations/kritika/internal/tuning"
)

// startRecovery binds the recovery listener before readiness. It has no
// routes until startPublic installs the handler backed by the store.
func startRecovery(ctx context.Context, g *errgroup.Group, cfg *configfile.ReviewRecovery, logger *slog.Logger) (*server.Switch, error) {
	if cfg == nil {
		return nil, nil
	}
	listener, err := server.ListenTLS(ctx, cfg.ListenAddr, cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("review recovery: %w", err)
	}
	handler := server.NewSwitch(http.NotFoundHandler())
	g.Go(func() error {
		p := tuning.Get().Process
		return listener.Serve(server.Lingering(ctx, p.Linger), handler, p.PublicDrain, logger.With("listener", "review-recovery"))
	})
	return handler, nil
}
