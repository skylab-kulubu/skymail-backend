# Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb Dockerfile dosyasından uyarlanmıştır.
# Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

# Build stage
FROM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# The migrations and the API document are embedded in the binary.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o skymail-backend ./cmd/skymail-backend

# Final stage: pinned by tag and digest (Dependabot's docker updates move both).
FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# The base image still has BusyBox 1.38.0-r9; the apk upgrade takes its security
# fix (CVE-2026-124747, 1.38.0-r12 and later). Drop it once the base image has it.
RUN apk add --no-cache ca-certificates tzdata \
 && apk upgrade --no-cache busybox busybox-binsh ssl_client \
 && adduser -S -D -H skymail
WORKDIR /app
COPY --from=builder /app/skymail-backend .
# The licence and the notice of the code copied from skynotify-backend travel with the binary.
COPY --from=builder /app/LICENSE /app/THIRD_PARTY_NOTICES.md ./
USER skymail
EXPOSE 3000
ENV APP_PORT=3000
# The container's health check: this task is not shutting down and its
# database answers (GET /readyz). No curl or wget needed.
HEALTHCHECK --interval=10s --timeout=5s --start-period=60s --start-interval=2s --retries=6 \
  CMD ["/app/skymail-backend", "healthcheck"]
# On SIGTERM it drains and stops within 25 s: give the service a stop grace
# period of 30 s.
CMD ["./skymail-backend"]
