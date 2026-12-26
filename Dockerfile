FROM golang:1.27.5-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH
# grpcnotrace drops golang.org/x/net/trace and html/template; the service never enables gRPC tracing.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -tags=grpcnotrace -trimpath -ldflags="-s -w" -o /out/ratelimitd ./cmd/ratelimitd

FROM gcr.io/distroless/static-debian13:nonroot

COPY --from=builder /out/ratelimitd /usr/local/bin/ratelimitd
COPY configs/ratelimitd.example.yaml /etc/ratelimitd/config.yaml

ENV RATELIMITD_CONFIG=/etc/ratelimitd/config.yaml

EXPOSE 8080 9090

USER nonroot:nonroot

ENTRYPOINT ["/usr/local/bin/ratelimitd"]
