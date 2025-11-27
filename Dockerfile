# Multi-stage build for openbao-backup-bot

FROM golang:1.24 AS builder
WORKDIR /app

# Cache deps
COPY go.mod go.sum ./
RUN go mod download

# Copy source
COPY . ./

# Build static binary
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ENV CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH}
RUN go build -o /out/openbao-backup-bot ./

FROM alpine:3.20 AS runtime
RUN apk add --no-cache ca-certificates tzdata && adduser -D -H -u 10001 appuser
WORKDIR /app

# Copy binary
COPY --from=builder /out/openbao-backup-bot /usr/local/bin/openbao-backup-bot

# Default location for config; override by mounting or passing a different path arg
ENV CONFIG_PATH=/app/config.yaml

USER appuser

# If you need local kubectl (when remote_host.use_ssh=false), extend this image to include kubectl

ENTRYPOINT ["/usr/local/bin/openbao-backup-bot"]
CMD ["/app/config.yaml"]



