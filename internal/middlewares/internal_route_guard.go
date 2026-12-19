// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/middlewares/internal_route_guard.go dosyasından kopyalanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package middlewares

import (
	"strings"

	"github.com/gofiber/fiber/v3"
)

// InternalRouteGuard keeps a route to callers inside the container: a
// connection that does not come from 127.0.0.1 or ::1 gets a bare 404
// (ADR-0016). Traefik adds forwarding headers to everything it passes on, so a
// request that carries one came through the public ingress and gets the same
// 404. On /v1/metrics, which asks for no token (it is registered before the
// /v1 group's Authenticate), this guard is the application's only boundary;
// the backend also gets no public route of its own (README, "Dağıtım"). An
// internal caller must not set these headers.
func InternalRouteGuard() fiber.Handler {
	return func(c fiber.Ctx) error {
		if cameThroughIngress(c) || !fromLoopback(c) {
			c.Status(fiber.StatusNotFound)
			return nil
		}
		return c.Next()
	}
}

// fromLoopback reports whether the connection itself comes from 127.0.0.1
// or ::1. It reads the socket's peer, never a header, so a caller elsewhere
// on the network cannot claim it.
func fromLoopback(c fiber.Ctx) bool {
	return c.RequestCtx().RemoteIP().IsLoopback()
}

func cameThroughIngress(c fiber.Ctx) bool {
	for name := range c.GetReqHeaders() {
		name = strings.ToLower(name)
		if strings.HasPrefix(name, "x-forwarded-") || name == "forwarded" || name == "x-real-ip" {
			return true
		}
	}
	return false
}
