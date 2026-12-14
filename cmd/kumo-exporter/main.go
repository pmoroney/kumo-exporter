package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/collector"
	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/config"
	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/kumo"
	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/metrics"
)

func main() {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr())
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to listen: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, nil, ln); err != nil {
		fmt.Fprintf(os.Stderr, "runtime error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Config, logger *slog.Logger, ln net.Listener) error {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	logger.Info("starting kumo-exporter", "config", cfg)

	// 1. Wiring
	auth, err := kumo.NewAuthManager(kumo.AuthConfig{
		BaseURL:    cfg.BaseURL,
		Username:   cfg.Username,
		Password:   cfg.Password,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
		Now:        time.Now,
	})
	if err != nil {
		return fmt.Errorf("auth manager: %w", err)
	}

	client := kumo.NewClient(auth)

	sockClient, err := kumo.NewSocketClient(kumo.SocketConfig{
		SocketURL:  cfg.SocketURL,
		Tokens:     auth,
		HTTPClient: &http.Client{Timeout: 0},
		Now:        time.Now,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("socket client: %w", err)
	}

	coll, err := collector.New(client, func(ctx context.Context, userID string, serials []string) (collector.SocketSession, error) {
		return sockClient.Connect(ctx, userID, serials)
	}, collector.Config{
		RefreshInterval: cfg.RefreshInterval,
		InitialBackoff:  collector.DefaultInitialBackoff,
		MaxBackoff:      collector.DefaultMaxBackoff,
		Now:             time.Now,
		Logger:          logger,
	})
	if err != nil {
		return fmt.Errorf("collector: %w", err)
	}

	// 2. HTTP Server setup
	handler := metrics.NewHandler(coll)
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Start HTTP server immediately
	srvErrCh := make(chan error, 1)
	go func() {
		logger.Info("starting metrics server", "addr", ln.Addr().String())
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			srvErrCh <- err
		} else {
			srvErrCh <- nil
		}
	}()

	// 3. Collector lifecycle
	collCtx, cancelColl := context.WithCancel(ctx)
	defer cancelColl()

	collErrCh := make(chan error, 1)
	go func() {
		if err := coll.Run(collCtx); err != nil {
			collErrCh <- err
		} else {
			collErrCh <- nil
		}
	}()

	// 4. Graceful shutdown
	var finalErr error
	var collDone, srvDone bool
	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err := <-collErrCh:
		collDone = true
		if err != nil {
			finalErr = fmt.Errorf("collector failed: %w", err)
		}
	case err := <-srvErrCh:
		srvDone = true
		if err != nil {
			finalErr = fmt.Errorf("metrics server failed: %w", err)
		}
	}

	cancelColl()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("http server shutdown error", "error", err)
		srv.Close()
	}

	// Wait for both to exit
	for !collDone || !srvDone {
		select {
		case <-collErrCh:
			collDone = true
		case <-srvErrCh:
			srvDone = true
		case <-shutdownCtx.Done():
			logger.Warn("timeout waiting for goroutines to exit")
			return finalErr
		}
	}

	if ctx.Err() != nil {
		return nil
	}
	return finalErr
}
