package ratelimit

import "errors"

var (
	// ErrInvalidLimit indicates a Limit configuration failed validation.
	ErrInvalidLimit = errors.New("ratelimit: invalid limit")
	// ErrInvalidCost indicates a request cost is less than 1 or exceeds the limit capacity.
	ErrInvalidCost = errors.New("ratelimit: invalid cost")
	// ErrInvalidKey indicates a rate-limit key is empty or exceeds MaxKeyLen bytes.
	ErrInvalidKey = errors.New("ratelimit: invalid key")
	// ErrCapacity indicates an in-memory store has reached its configured MaxKeys cap.
	ErrCapacity = errors.New("ratelimit: store at capacity")
	// ErrBackend indicates an underlying storage backend failure or closed store.
	ErrBackend = errors.New("ratelimit: backend error")
)
