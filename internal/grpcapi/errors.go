package grpcapi

import (
	"context"
	"errors"

	"github.com/nadarallen/ratelimitd/internal/service"
	"github.com/nadarallen/ratelimitd/ratelimit"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func toStatus(err error) error {
	switch {
	case errors.Is(err, service.ErrUnknownPolicy):
		return status.Error(codes.NotFound, "unknown policy")
	case errors.Is(err, ratelimit.ErrInvalidKey):
		return status.Error(codes.InvalidArgument, "invalid key")
	case errors.Is(err, ratelimit.ErrInvalidCost):
		return status.Error(codes.InvalidArgument, "invalid cost")
	case errors.Is(err, ratelimit.ErrInvalidLimit):
		return status.Error(codes.InvalidArgument, "invalid limit")
	case errors.Is(err, service.ErrUnavailable):
		return status.Error(codes.Unavailable, "rate limiter backend unavailable")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "request deadline exceeded")
	default:
		return status.Error(codes.Internal, "internal server error")
	}
}
