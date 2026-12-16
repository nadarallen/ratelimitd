GOPATH_BIN := $(shell go env GOPATH)/bin
export PATH := $(GOPATH_BIN):$(PATH)

PKGS = $(shell go list ./... 2>/dev/null)

.PHONY: vet test test-integration lint proto cover bench check run docker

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

cover:
	@if [ -n "$(PKGS)" ]; then go test -race -coverprofile=coverage.out ./... && go tool cover -func=coverage.out | tail -n 1; fi

bench:
	@if [ -n "$(PKGS)" ]; then go test -run '^$$' -bench . -benchmem ./...; fi

check: vet lint test

run:
	go run ./cmd/ratelimitd -config configs/ratelimitd.example.yaml

docker:
	docker compose up --build
