// Package auth provides bearer-token authentication for the HTTP and gRPC APIs.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"io"
	"net/http"
	"path"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Check reports whether header contains the configured bearer token.
func Check(header, token string) bool {
	if token == "" {
		return true
	}

	scheme, credential, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}

	got := sha256.Sum256([]byte(credential))
	want := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

// HTTPMiddleware protects normalized /v1 paths with the configured bearer token.
func HTTPMiddleware(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authValues := r.Header.Values("Authorization")
		if token != "" && r.URL != nil && isV1Path(r.URL.Path) &&
			(len(authValues) != 1 || !Check(authValues[0], token)) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "{\"error\":{\"code\":\"unauthenticated\",\"message\":\"authentication required\"}}\n")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isV1Path(requestPath string) bool {
	cleaned := path.Clean(requestPath)
	return cleaned == "/v1" || strings.HasPrefix(cleaned, "/v1/")
}

// UnaryInterceptor authenticates gRPC calls except health and reflection methods.
func UnaryInterceptor(token string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if token == "" || isExemptMethod(info.FullMethod) {
			return handler(ctx, req)
		}

		md, ok := metadata.FromIncomingContext(ctx)
		if ok {
			values := md.Get("authorization")
			if len(values) == 1 && Check(values[0], token) {
				return handler(ctx, req)
			}
		}
		return nil, status.Error(codes.Unauthenticated, "authentication required")
	}
}

func isExemptMethod(fullMethod string) bool {
	return strings.HasPrefix(fullMethod, "/grpc.health.v1.") ||
		strings.HasPrefix(fullMethod, "/grpc.reflection.")
}
