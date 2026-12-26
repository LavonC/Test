# Multi-stage Dockerfile for UniCompute Cloud Coordinator
FROM golang:1.27-alpine AS builder

WORKDIR /app

# Install build dependencies
RUN apk add --no-cache git ca-certificates

# Cache dependencies
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Compile static binary for Linux
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -ldflags="-w -s" -o /unicompute-coordinator ./cmd/unicompute-coordinator

# Minimal runtime image
FROM alpine:3.19

RUN apk --no-cache add ca-certificates tzdata

WORKDIR /app
COPY --from=builder /unicompute-coordinator /app/unicompute-coordinator

# Create unprivileged application user and data directory
RUN adduser -D unicompute && mkdir -p /var/lib/unicompute && chown unicompute:unicompute /var/lib/unicompute
USER unicompute

# Expose HTTP/WSS signaling port (8080), TURN UDP port (3478), and TURN relay port range (49152-49252)
EXPOSE 8080/tcp
EXPOSE 3478/udp
EXPOSE 49152-49252/udp

# Environment defaults
ENV UNICOMPUTE_LISTEN="0.0.0.0:8080" \
    UNICOMPUTE_REALM="unicompute.edu"

ENTRYPOINT ["/app/unicompute-coordinator"]
