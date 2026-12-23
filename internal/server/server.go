// Package server wires configuration, storage backends, service checking, and
// transport listeners with graceful shutdown.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/nadarallen/ratelimitd/internal/config"
	"github.com/nadarallen/ratelimitd/internal/httpapi"
	"github.com/nadarallen/ratelimitd/internal/service"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
	"github.com/nadarallen/ratelimitd/ratelimit/redisstore"
)

const (
	httpReadHeaderTimeout = 5 * time.Second
	httpReadTimeout       = 10 * time.Second
	httpWriteTimeout      = 10 * time.Second
	httpIdleTimeout       = 60 * time.Second
)

// Server hosts the ratelimitd HTTP listener (and future gRPC listener in M4).
type Server struct {
	cfg         *config.Config
	logger      *slog.Logger
	limiter     ratelimit.Limiter
	checker     *service.Checker
	ready       httpapi.ReadyFunc
	httpServer  *http.Server
	httpLn      net.Listener
	closeClient func() error
}

// New validates cfg, initializes the configured backend, constructs the
// service checker and HTTP handler, and binds the HTTP listener.
func New(cfg *config.Config, logger *slog.Logger) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	// TODO(M5.3): remove this guard once bearer-token auth middleware is wired.
	if cfg.Server.APIToken != "" {
		return nil, errors.New("server: API token auth is not implemented until M5.3; unset RATELIMITD_API_TOKEN")
	}
	if logger == nil {
		logger = slog.Default()
	}

	limits, err := cfg.Limits()
	if err != nil {
		return nil, err
	}

	limiter, ready, closeClient, err := buildBackend(cfg)
	if err != nil {
		return nil, err
	}

	srv, err := newWithLimiter(cfg, limits, logger, limiter, ready, closeClient)
	if err != nil {
		_ = limiter.Close()
		if closeClient != nil {
			_ = closeClient()
		}
		return nil, err
	}
	return srv, nil
}

func buildBackend(cfg *config.Config) (ratelimit.Limiter, httpapi.ReadyFunc, func() error, error) {
	switch cfg.Backend.Type {
	case "memory":
		store := memory.New(memory.Options{
			MaxKeys: cfg.Backend.Memory.MaxKeys,
		})
		return store, func(context.Context) error { return nil }, nil, nil
	case "redis":
		rdb := redis.NewClient(&redis.Options{
			Addr:     cfg.Backend.Redis.Addr,
			Password: cfg.Backend.Redis.Password,
			DB:       cfg.Backend.Redis.DB,
			// A retried Lua script can charge the bucket twice if Redis executed
			// it before the connection dropped; fail fast so fail-open/closed applies.
			MaxRetries:            -1,
			DialTimeout:           time.Second,
			DialerRetries:         1,
			ContextTimeoutEnabled: true,
		})
		store, err := redisstore.New(redisstore.Options{
			Client:    rdb,
			KeyPrefix: cfg.Backend.Redis.KeyPrefix,
			Timeout:   cfg.Backend.Redis.Timeout,
		})
		if err != nil {
			_ = rdb.Close()
			return nil, nil, nil, err
		}
		return store, store.Ping, rdb.Close, nil
	default:
		return nil, nil, nil, fmt.Errorf("server: unsupported backend %q", cfg.Backend.Type)
	}
}

func newWithLimiter(
	cfg *config.Config,
	limits map[string]ratelimit.Limit,
	logger *slog.Logger,
	limiter ratelimit.Limiter,
	ready httpapi.ReadyFunc,
	closeClient func() error,
) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	checker := service.NewChecker(limits, limiter, cfg.OnBackendError == "allow")

	// M4: construct and bind the gRPC server using checker and ready alongside HTTP.
	httpHandler := httpapi.NewHandler(checker, ready, httpapi.Options{
		Token:  cfg.Server.APIToken,
		Logger: logger,
	})

	httpLn, err := net.Listen("tcp", cfg.Server.HTTPAddr)
	if err != nil {
		return nil, fmt.Errorf("server: listen http %q: %w", cfg.Server.HTTPAddr, err)
	}

	httpServer := &http.Server{
		Handler:           httpHandler,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
	}

	return &Server{
		cfg:         cfg,
		logger:      logger,
		limiter:     limiter,
		checker:     checker,
		ready:       ready,
		httpServer:  httpServer,
		httpLn:      httpLn,
		closeClient: closeClient,
	}, nil
}

// HTTPAddr returns the bound address of the HTTP listener.
func (s *Server) HTTPAddr() string {
	return s.httpLn.Addr().String()
}

// Run serves HTTP traffic until ctx is cancelled, then gracefully drains
// in-flight requests and closes the backend.
func (s *Server) Run(ctx context.Context) error {
	s.logger.Info("ratelimitd starting",
		"http_addr", s.HTTPAddr(),
		"backend", s.cfg.Backend.Type,
		"policies", len(s.cfg.Policies),
		// TODO(M5.3): restore s.cfg.Server.APIToken != "" once auth is implemented.
		"auth_enabled", false,
	)

	// M4: start gRPC listener goroutine here alongside HTTP.
	errCh := make(chan error, 1)
	go func() {
		if err := s.httpServer.Serve(s.httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		_ = s.closeBackend()
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.Server.ShutdownTimeout)
	defer cancel()

	var errs []error
	if err := s.httpServer.Shutdown(shutdownCtx); err != nil {
		errs = append(errs, err)
		if closeErr := s.httpServer.Close(); closeErr != nil {
			errs = append(errs, closeErr)
		}
	}
	if err := s.closeBackend(); err != nil {
		errs = append(errs, err)
	}
	if err := <-errCh; err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Server) closeBackend() error {
	var errs []error
	if s.limiter != nil {
		if err := s.limiter.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.closeClient != nil {
		if err := s.closeClient(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
