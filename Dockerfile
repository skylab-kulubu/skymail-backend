# Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb Dockerfile dosyasından uyarlanmıştır.
# Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

# Build stage
FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# The migrations and the API document are embedded in the binary.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o skymail-backend ./cmd/skymail-backend

# Final stage: pinned by tag and digest (Dependabot's docker updates move both).
FROM alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk add --no-cache ca-certificates tzdata && adduser -S -D -H skymail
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
