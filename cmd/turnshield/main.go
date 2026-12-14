// Command turnshield runs the OpenAI-compatible turn-cap shield.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/local/turnshield/internal/config"
	"github.com/local/turnshield/internal/server"
)

const version = "1.0.0"

func main() {
	var (
		configPath = flag.String("config", "config.json", "path to config.json")
		listen     = flag.String("listen", "", "override listen address, e.g. :8788")
		logLevel   = flag.String("log-level", "info", "debug|info|warn|error")
		showVer    = flag.Bool("version", false, "print version and exit")
		checkOnly  = flag.Bool("check", false, "validate the config and exit")
	)
	flag.Parse()

	if *showVer {
		fmt.Println("turnshield", version)
		return
	}

	level := slog.LevelInfo
	switch strings.ToLower(*logLevel) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("config error", "error", err.Error())
		os.Exit(2)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *checkOnly {
		logger.Info("config ok", "tenants", len(cfg.Tenants), "upstream", cfg.Upstream)
		return
	}

	srv := server.New(cfg, logger)
	httpServer := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		BaseContext:       func(net.Listener) context.Context { return context.Background() },
	}

	done := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		for {
			received := <-sig
			if received == syscall.SIGHUP {
				// Hot reload: tenant/keys/policy changes apply to new requests,
				// in-flight turns keep running.
				next, err := config.Load(*configPath)
				if err != nil {
					logger.Error("reload failed, keeping previous config", "error", err.Error())
					continue
				}
				if *listen != "" {
					next.Listen = *listen
				}
				srv.Reload(next)
				continue
			}
			logger.Info("shutting down", "signal", received.String())
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_ = httpServer.Shutdown(ctx)
			close(done)
			return
		}
	}()

	logger.Info("turnshield listening", "addr", cfg.Listen, "upstream", cfg.Upstream, "tenants", len(cfg.Tenants), "version", version)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server failed", "error", err.Error())
		os.Exit(1)
	}
	<-done
}
