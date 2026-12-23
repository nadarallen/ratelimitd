// Package grpcapi implements the ratelimitd gRPC API.
package grpcapi

import (
	"context"
	"strings"
	"unicode/utf8"

	ratelimitdv1 "github.com/nadarallen/ratelimitd/gen/ratelimitd/v1"
	"github.com/nadarallen/ratelimitd/internal/service"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

type rateLimitServer struct {
	ratelimitdv1.UnimplementedRateLimitServiceServer
	checker *service.Checker
}

// Register adds the rate-limit service to s.
func Register(s *grpc.Server, c *service.Checker) {
	ratelimitdv1.RegisterRateLimitServiceServer(s, &rateLimitServer{checker: c})
}

func (s *rateLimitServer) Check(ctx context.Context, req *ratelimitdv1.CheckRequest) (*ratelimitdv1.CheckResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if !utf8.ValidString(req.GetKey()) || strings.ContainsRune(req.GetKey(), utf8.RuneError) {
		return nil, status.Error(codes.InvalidArgument, "invalid key")
	}

	result, err := s.checker.Check(ctx, service.CheckRequest{
		Policy: req.GetPolicy(),
		Key:    req.GetKey(),
		Cost:   req.GetCost(),
	})
	if err != nil {
		return nil, toStatus(err)
	}

	return &ratelimitdv1.CheckResponse{
		Allowed:    result.Allowed,
		Limit:      result.Limit,
		Remaining:  result.Remaining,
		RetryAfter: durationpb.New(result.RetryAfter),
		ResetAfter: durationpb.New(result.ResetAfter),
		Degraded:   result.Degraded,
	}, nil
}

// UnaryAuth is intentionally a no-op until bearer-token auth is implemented in M5.3.
func UnaryAuth(_ string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return handler(ctx, req)
	}
}
