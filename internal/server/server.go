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
	"sort"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	ratelimitdv1 "github.com/nadarallen/ratelimitd/gen/ratelimitd/v1"
	"github.com/nadarallen/ratelimitd/internal/config"
	"github.com/nadarallen/ratelimitd/internal/grpcapi"
	"github.com/nadarallen/ratelimitd/internal/httpapi"
	"github.com/nadarallen/ratelimitd/internal/metrics"
	"github.com/nadarallen/ratelimitd/internal/service"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"github.com/nadarallen/ratelimitd/ratelimit/memory"
	"github.com/nadarallen/ratelimitd/ratelimit/redisstore"
	"google.golang.org/grpc"
	grpc_health "google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
)

const (
	httpReadHeaderTimeout = 5 * time.Second
	httpReadTimeout       = 10 * time.Second
	httpWriteTimeout      = 10 * time.Second
	httpIdleTimeout       = 60 * time.Second
	healthCheckTimeout    = 200 * time.Millisecond
	healthCheckInterval   = time.Second
	// streamDrainDelay lets Watch clients receive NOT_SERVING before their
	// stream is ended.
	streamDrainDelay = 100 * time.Millisecond
	// handlerJoinTimeout bounds the wait for handlers after a forced stop.
	handlerJoinTimeout = 500 * time.Millisecond

	// gRPC abuse limits. Not configurable.
	grpcMaxConcurrentStreams = 250 // per connection
	grpcMaxHeaderListSize    = http.DefaultMaxHeaderBytes
	grpcKeepaliveMinTime     = 10 * time.Second // fastest client ping allowed
)

// grpcMaxConnectionIdle is a var so tests can shorten it without waiting 5m.
var grpcMaxConnectionIdle = 5 * time.Minute

// Server hosts the ratelimitd HTTP and gRPC listeners.
type Server struct {
	cfg         *config.Config
	logger      *slog.Logger
	limiter     ratelimit.Limiter
	checker     *service.Checker
	ready       httpapi.ReadyFunc
	httpServer  *http.Server
	httpLn      net.Listener
	grpcServer  *grpc.Server
	grpcHealth  *grpc_health.Server
	grpcLn      net.Listener
	closeClient func() error

	httpInflight  *inflight
	drainingCtx   context.Context
	startDraining context.CancelFunc

	healthInterval time.Duration // healthCheckInterval, shortened in tests
}

// New validates cfg, initializes the configured backend, constructs the
// service checker and transport handlers, and binds both listeners.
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
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	if mem, ok := limiter.(*memory.Store); ok {
		m.SetMemoryKeysFunc(mem.Len)
	}
	checker := service.NewChecker(limits, limiter, cfg.OnBackendError == "allow", m)

	httpHandler := httpapi.NewHandler(checker, ready, httpapi.Options{
		Token:    cfg.Server.APIToken,
		Metrics:  m.Handler(reg),
		Observer: m,
		Logger:   logger,
	})

	httpLn, err := net.Listen("tcp", cfg.Server.HTTPAddr)
	if err != nil {
		return nil, fmt.Errorf("server: listen http %q: %w", cfg.Server.HTTPAddr, err)
	}
	grpcLn, err := net.Listen("tcp", cfg.Server.GRPCAddr)
	if err != nil {
		_ = httpLn.Close()
		return nil, fmt.Errorf("server: listen grpc %q: %w", cfg.Server.GRPCAddr, err)
	}

	httpInflight := newInflight()
	httpServer := &http.Server{
		Handler:           httpInflight.wrap(httpHandler),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
	}

	healthServer := grpc_health.NewServer()
	setHealthStatus(healthServer, healthpb.HealthCheckResponse_NOT_SERVING)
	drainingCtx, startDraining := context.WithCancel(context.Background())
	grpcServer := grpc.NewServer(
		grpc.MaxRecvMsgSize(4096),
		grpc.MaxConcurrentStreams(grpcMaxConcurrentStreams),
		grpc.MaxHeaderListSize(grpcMaxHeaderListSize),
		grpc.KeepaliveParams(keepalive.ServerParameters{MaxConnectionIdle: grpcMaxConnectionIdle}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             grpcKeepaliveMinTime,
			PermitWithoutStream: true,
		}),
		grpc.ChainUnaryInterceptor(
			grpcapi.UnaryMetrics(m),
			grpcapi.UnaryRecover(logger),
			grpcapi.UnaryAuth(cfg.Server.APIToken),
		),
		grpc.ChainStreamInterceptor(
			grpcapi.StreamRecover(logger),
			drainStreams(drainingCtx),
		),
	)
	grpcapi.Register(grpcServer, checker)
	healthpb.RegisterHealthServer(grpcServer, healthServer)
	reflection.Register(grpcServer)

	return &Server{
		cfg:         cfg,
		logger:      logger,
		limiter:     limiter,
		checker:     checker,
		ready:       ready,
		httpServer:  httpServer,
		httpLn:      httpLn,
		grpcServer:  grpcServer,
		grpcHealth:  healthServer,
		grpcLn:      grpcLn,
		closeClient: closeClient,

		httpInflight:  httpInflight,
		drainingCtx:   drainingCtx,
		startDraining: startDraining,

		healthInterval: healthCheckInterval,
	}, nil
}

// HTTPAddr returns the bound address of the HTTP listener.
func (s *Server) HTTPAddr() string {
	return s.httpLn.Addr().String()
}

// GRPCAddr returns the bound address of the gRPC listener.
func (s *Server) GRPCAddr() string {
	return s.grpcLn.Addr().String()
}

// Run serves HTTP and gRPC traffic until ctx is cancelled, then gracefully
// drains in-flight requests and closes the backend.
func (s *Server) Run(ctx context.Context) error {
	policies := make([]string, 0, len(s.cfg.Policies))
	for _, policy := range s.cfg.Policies {
		policies = append(policies, policy.Name)
	}
	sort.Strings(policies)
	s.logger.Info("ratelimitd starting",
		"http_addr", s.HTTPAddr(),
		"grpc_addr", s.GRPCAddr(),
		"backend", s.cfg.Backend.Type,
		"policies", policies,
		"auth_enabled", s.cfg.Server.APIToken != "",
	)

	s.updateHealth(context.Background())
	healthCtx, cancelHealth := context.WithCancel(context.Background())
	healthDone := make(chan struct{})
	go func() {
		defer close(healthDone)
		s.monitorHealth(healthCtx)
	}()

	errCh := make(chan error, 2)
	go func() {
		if err := s.httpServer.Serve(s.httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("server: serve http: %w", err)
		}
	}()
	go func() {
		if err := s.grpcServer.Serve(s.grpcLn); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			errCh <- fmt.Errorf("server: serve grpc: %w", err)
		}
	}()

	select {
	case err := <-errCh:
		cancelHealth()
		<-healthDone
		return errors.Join(err, s.shutdown())
	case <-ctx.Done():
	}

	cancelHealth()
	<-healthDone
	return s.shutdown()
}

// shutdown marks the server NOT_SERVING, drains both transports within the
// shutdown timeout, forces whatever is left, and closes the backend once every
// handler has returned.
func (s *Server) shutdown() error {
	// NOT_SERVING on every service, and later status updates are ignored.
	s.grpcHealth.Shutdown()
	drainTimer := time.AfterFunc(streamDrainDelay, s.startDraining)
	defer drainTimer.Stop()
	defer s.startDraining()

	timeout := s.cfg.Server.ShutdownTimeout
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	httpDone := make(chan error, 1)
	go func() {
		httpDone <- s.httpServer.Shutdown(shutdownCtx)
	}()

	grpcDone := make(chan struct{})
	go func() {
		s.grpcServer.GracefulStop()
		close(grpcDone)
	}()
	grpcForced := make(chan error, 1)
	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-grpcDone:
			grpcForced <- nil
		case <-timer.C:
			s.logger.Error("grpc graceful stop timed out, forcing stop", "shutdown_timeout", timeout.String())
			s.grpcServer.Stop()
			grpcForced <- fmt.Errorf("server: grpc graceful stop: %w", context.DeadlineExceeded)
		}
	}()

	var errs []error
	if err := <-httpDone; err != nil {
		errs = append(errs, err)
		if closeErr := s.httpServer.Close(); closeErr != nil {
			errs = append(errs, closeErr)
		}
	}
	if err := <-grpcForced; err != nil {
		errs = append(errs, err)
	}

	// GracefulStop returns only after every gRPC handler has.
	join := time.NewTimer(handlerJoinTimeout)
	defer join.Stop()
	for _, done := range []<-chan struct{}{grpcDone, s.httpInflight.close()} {
		select {
		case <-done:
		case <-join.C:
			// Closing the backend under a running handler is worse than
			// leaving it to process exit.
			s.logger.Error("handlers still running after forced stop, backend left open")
			return errors.Join(append(errs, errors.New("server: handlers still running, backend not closed"))...)
		}
	}
	if err := s.closeBackend(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Server) monitorHealth(ctx context.Context) {
	ticker := time.NewTicker(s.healthInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.updateHealth(ctx)
		}
	}
}

func (s *Server) updateHealth(ctx context.Context) {
	status := healthpb.HealthCheckResponse_SERVING
	if s.ready != nil {
		pingCtx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
		if err := s.ready(pingCtx); err != nil {
			status = healthpb.HealthCheckResponse_NOT_SERVING
		}
		cancel()
	}
	setHealthStatus(s.grpcHealth, status)
}

func setHealthStatus(server *grpc_health.Server, status healthpb.HealthCheckResponse_ServingStatus) {
	server.SetServingStatus("", status)
	server.SetServingStatus(ratelimitdv1.RateLimitService_ServiceDesc.ServiceName, status)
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
