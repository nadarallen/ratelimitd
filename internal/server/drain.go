package server

import (
	"context"
	"net/http"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// drainStreams ends streaming RPCs once draining is done. Health Watch and
// reflection streams never end by themselves (health.Server.Shutdown only
// updates their status), so GracefulStop would otherwise wait for them until
// the timeout. Unary calls are unaffected.
func drainStreams(draining context.Context) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		ctx, cancel := context.WithCancel(ss.Context())
		defer cancel()
		stop := context.AfterFunc(draining, cancel)
		defer stop()
		return handler(srv, &drainingStream{ServerStream: ss, ctx: ctx, draining: draining})
	}
}

type drainingStream struct {
	grpc.ServerStream
	ctx      context.Context
	draining context.Context
}

func (s *drainingStream) Context() context.Context { return s.ctx }

// RecvMsg also returns when draining starts. The abandoned receive ends when
// the handler returns and gRPC closes the stream.
func (s *drainingStream) RecvMsg(m any) error {
	res := make(chan error, 1)
	go func() { res <- s.ServerStream.RecvMsg(m) }()
	select {
	case err := <-res:
		return err
	case <-s.draining.Done():
		return status.Error(codes.Unavailable, "server shutting down")
	}
}

// inflight tracks running HTTP handlers, which http.Server.Close does not wait
// for.
type inflight struct {
	mu     sync.Mutex
	n      int
	closed bool
	idle   chan struct{}
}

func newInflight() *inflight { return &inflight{idle: make(chan struct{})} }

func (f *inflight) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		f.n++
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.n--
			if f.closed && f.n == 0 {
				close(f.idle)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// close rejects new requests and returns a channel that is closed once no
// handler is running. Call it once.
func (f *inflight) close() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	if f.n == 0 {
		close(f.idle)
	}
	return f.idle
}
