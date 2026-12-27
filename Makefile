GOPATH_BIN := $(shell go env GOPATH)/bin
export PATH := $(GOPATH_BIN):$(PATH)
PROTOC_GEN_GO_VERSION := v1.36.12
PROTOC_GEN_GO_GRPC_VERSION := v1.6.2
# Skip the race detector's 1s sleep at process exit; does not change test semantics.
export GORACE ?= atexit_sleep_ms=0

PKGS = $(shell go list ./... 2>/dev/null)

COVER_THRESHOLD ?= 80

.PHONY: vet test test-integration lint proto proto-tools cover cover-check bench check run docker loadtest

vet:
	@if [ -n "$(PKGS)" ]; then go vet ./...; fi

test:
	@if [ -n "$(PKGS)" ]; then go test -race ./...; fi

test-integration:
	@if [ -n "$(PKGS)" ]; then go test -race -tags integration ./...; fi

lint:
	@if [ -n "$(PKGS)" ]; then golangci-lint run; fi

proto:
	buf generate

proto-tools:
	go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)

cover:
	@if [ -n "$(PKGS)" ]; then go test -race -coverprofile=coverage.out ./... && go tool cover -func=coverage.out | tail -n 1; fi

cover-check:
	go test -race -coverpkg=./ratelimit,./ratelimit/algo,./ratelimit/memory,./ratelimit/redisstore -coverprofile=coverage.out ./ratelimit/...
	go tool cover -func=coverage.out | awk -v threshold="$(COVER_THRESHOLD)" '/^total:/ { pct = $$3; gsub(/%/, "", pct); printf "Total coverage: %s (threshold: %s%%)\n", $$3, threshold; if (pct + 0 < threshold + 0) { exit 1 } }'

bench:
	@if [ -n "$(PKGS)" ]; then go test -run '^$$' -bench . -benchmem ./...; fi

check: vet lint test

run:
	go run ./cmd/ratelimitd -config configs/ratelimitd.example.yaml

docker:
	docker compose up --build

loadtest:
	docker run --rm --network host --user "$$(id -u):$$(id -g)" -v "$$(pwd)/loadtest:/loadtest" grafana/k6:2.4.0 run /loadtest/k6/http.js
	docker run --rm --network host --user "$$(id -u):$$(id -g)" -v "$$(pwd)/loadtest:/loadtest" -v "$$(pwd)/api/proto:/proto:ro" grafana/k6:2.4.0 run /loadtest/k6/grpc.js
	docker run --rm --network host --user "$$(id -u):$$(id -g)" -v "$$(pwd)/loadtest:/loadtest" grafana/k6:2.4.0 run /loadtest/k6/distributed.js
