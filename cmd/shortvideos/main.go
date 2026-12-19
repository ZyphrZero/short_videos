// Command shortvideos runs the unified zero-dependency Go HTTP server for multi-platform
// short video, image gallery, live photo, AI media, and music parsing & anti-403 streaming proxy.
package main

import (
	"context"
	"errors"
	"log/slog"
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
	logger := buildLogger()
	slog.SetDefault(logger)

	cfg := server.ConfigFromEnv()
	httpClient := httpx.NewDefaultClient()
	reg := server.NewDefaultRegistryWithOptions(httpClient, server.RegistryOptions{
		EnableXHSBrowserAuth: true,
		XHSSessionDir:        cfg.XHSSessionDir,
		XHSBrowserBin:        cfg.XHSBrowserBin,
		XHSBrowserProxy:      cfg.XHSBrowserProxy,
	})

	srv, err := server.New(server.Dependencies{
		Config:   cfg,
		Registry: reg,
		Logger:   logger,
	})
	if err != nil {
		logger.Error("failed to initialize server", slog.Any("error", err))
		os.Exit(1)
	}
	defer func() {
		_ = srv.Close()
	}()

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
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
			os.Exit(1)
		}
	case <-ctx.Done():
		stop()
		logger.Info("shutdown signal received, draining active requests...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if shutdownErr := httpServer.Shutdown(shutdownCtx); shutdownErr != nil {
			logger.Error("graceful shutdown failed", slog.Any("error", shutdownErr))
			os.Exit(1)
		}
		logger.Info("short_videos server stopped cleanly")
	}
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
