// Command ratelimitd runs the rate-limiting HTTP and gRPC service.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/nadarallen/ratelimitd/internal/config"
	"github.com/nadarallen/ratelimitd/internal/server"
)

const defaultConfigPath = "configs/ratelimitd.example.yaml"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	defaultPath := os.Getenv("RATELIMITD_CONFIG")
	if defaultPath == "" {
		defaultPath = defaultConfigPath
	}

	configPath := flag.String("config", defaultPath, "path to YAML configuration file")
	flag.Parse()

	cfg, err := config.Load(*configPath, os.Getenv)
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: parseLogLevel(cfg.LogLevel),
	}))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv, err := server.New(cfg, logger)
	if err != nil {
		logger.Error("ratelimitd startup failed", "error", err)
		return err
	}

	if err := srv.Run(ctx); err != nil {
		logger.Error("ratelimitd stopped with error", "error", err)
		return err
	}
	return nil
}

func parseLogLevel(level string) slog.Level {
	switch strings.ToLower(level) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
