// Command shortvideos runs the unified zero-dependency Go HTTP server for multi-platform
// short video, image gallery, live photo, AI media, and music parsing & anti-403 streaming proxy.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/server"
)

func main() {
	if err := run(); err != nil {
		os.Exit(1)
	}
}

func run() error {
	logger := buildLogger()
	slog.SetDefault(logger)

	cfg := server.ConfigFromEnv()
	httpClient := httpx.NewDefaultClient()
	reg := server.NewDefaultRegistryWithOptions(httpClient, server.RegistryOptions{
		EnableXHSBrowserAuth:    true,
		XHSSessionDir:           cfg.XHSSessionDir,
		XHSBrowserBin:           cfg.XHSBrowserBin,
		XHSBrowserProxy:         cfg.XHSBrowserProxy,
		EnableDouyinBrowserAuth: true,
		DouyinSessionDir:        cfg.DouyinSessionDir,
		DouyinBrowserBin:        cfg.DouyinBrowserBin,
		DouyinBrowserProxy:      cfg.DouyinBrowserProxy,
	})

	srv, err := server.New(server.Dependencies{
		Config:   cfg,
		Registry: reg,
		Logger:   logger,
	})
	if err != nil {
		_ = reg.Close()
		logger.Error("failed to initialize server", slog.Any("error", err))
		return err
	}
	defer func() {
		if closeErr := srv.Close(); closeErr != nil {
			logger.Warn("server resource cleanup returned error", slog.Any("error", closeErr))
		}
	}()

	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("short_videos Go server listening",
			slog.String("addr", cfg.Addr),
			slog.Int("platforms", len(reg.List())),
			slog.Bool("api_key_enabled", cfg.APIKey != ""),
			slog.Float64("rate_limit_rps", cfg.RateLimitRPS),
		)
		if listenErr := httpServer.ListenAndServe(); listenErr != nil && !errors.Is(listenErr, http.ErrServerClosed) {
			errCh <- listenErr
		}
		close(errCh)
	}()

	select {
	case listenErr := <-errCh:
		if listenErr != nil {
			logger.Error("http server terminated with error", slog.Any("error", listenErr))
			return listenErr
		}
	case <-ctx.Done():
		stop()
		logger.Info("shutdown signal received, cancelling in-flight requests and draining...")
		cancelReqs()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if shutdownErr := httpServer.Shutdown(shutdownCtx); shutdownErr != nil {
			_ = httpServer.Close()
			logger.Error("graceful shutdown failed", slog.Any("error", shutdownErr))
			return shutdownErr
		}
		logger.Info("short_videos server stopped cleanly")
	}
	return nil
}

func buildLogger() *slog.Logger {
	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOG_LEVEL"))) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{Level: level}
	format := strings.ToLower(strings.TrimSpace(os.Getenv("LOG_FORMAT")))
	if format == "text" {
		return slog.New(slog.NewTextHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, opts))
}
