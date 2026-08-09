# syntax=docker/dockerfile:1.7
FROM golang:1.23-alpine AS builder

WORKDIR /src
COPY go.mod ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build \
    -trimpath -ldflags="-s -w" \
    -o /out/deepseek-monitor .

FROM alpine:3.21 AS certificates
RUN apk add --no-cache ca-certificates

FROM scratch
COPY --from=certificates /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/deepseek-monitor /app/deepseek-monitor
COPY --chown=10001:10001 config.json /app/config/config.json
COPY --chown=10001:10001 data/.gitkeep /app/data/.gitkeep

USER 10001:10001
EXPOSE 8787
VOLUME ["/app/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/app/deepseek-monitor", "-config", "/app/config/config.json", "-healthcheck"]

ENTRYPOINT ["/app/deepseek-monitor"]
CMD ["-config", "/app/config/config.json", "-data", "/app/data"]
