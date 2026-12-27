package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/nadarallen/ratelimitd/internal/service"
	"github.com/nadarallen/ratelimitd/ratelimit"
)

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// toHTTP maps domain and service errors to HTTP status codes, stable error
// codes, and safe, client-facing messages.
func toHTTP(err error) (status int, code, message string) {
	switch {
	case errors.Is(err, service.ErrUnknownPolicy):
		return http.StatusNotFound, "not_found", "unknown policy"
	case errors.Is(err, ratelimit.ErrInvalidKey):
		return http.StatusBadRequest, "invalid_argument", "invalid key"
	case errors.Is(err, ratelimit.ErrInvalidCost):
		return http.StatusBadRequest, "invalid_argument", "invalid cost"
	case errors.Is(err, ratelimit.ErrInvalidLimit):
		return http.StatusBadRequest, "invalid_argument", "invalid limit"
	case errors.Is(err, service.ErrUnavailable):
		return http.StatusServiceUnavailable, "unavailable", "rate limiter backend unavailable"
	default:
		return http.StatusInternalServerError, "internal", "internal server error"
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{
		Error: errorDetail{
			Code:    code,
			Message: message,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
