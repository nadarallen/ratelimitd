package grpcapi

import (
	"context"
	"log/slog"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// UnaryRecover turns a panic in a unary handler into an Internal status. Only
// the method name is logged: the request and the panic value may hold keys or
// tokens.
func UnaryRecover(logger *slog.Logger) grpc.UnaryServerInterceptor {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			// recover returns non-nil for panic(nil) too since Go 1.21.
			if recover() != nil {
				logger.Error("grpc handler panic recovered", "method", info.FullMethod)
				resp, err = nil, status.Error(codes.Internal, "internal server error")
			}
		}()
		return handler(ctx, req)
	}
}

// StreamRecover turns a panic in a stream handler into an Internal status. Only
// the method name is logged: stream messages and the panic value may hold keys
// or tokens.
func StreamRecover(logger *slog.Logger) grpc.StreamServerInterceptor {
	if logger == nil {
		logger = slog.Default()
	}
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		defer func() {
			if recover() != nil {
				logger.Error("grpc stream panic recovered", "method", info.FullMethod)
				err = status.Error(codes.Internal, "internal server error")
			}
		}()
		return handler(srv, ss)
	}
}
