package middlewares

import (
	"net"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

func TestInternalRouteGuardHidesRoutesFromTheIngress(t *testing.T) {
	a := fiber.New()
	a.Get("/v1/metrics", InternalRouteGuard(), func(c fiber.Ctx) error { return c.SendString("ok") })
	for header, want := range map[string]int{"": 200, "X-Forwarded-For": 404, "Forwarded": 404, "X-Real-Ip": 404, "X-Forwarded-Host": 404} {
		ctx := fromPeer("127.0.0.1")
		if header != "" {
			ctx.Request.Header.Set(header, "x")
		}
		a.Handler()(ctx)
		if got := ctx.Response.StatusCode(); got != want {
			t.Fatalf("%q: status %d, want %d", header, got, want)
		}
	}
}

// Only a connection from the container's own loopback reaches the route; a
// caller elsewhere on the Docker network gets a bare 404 without sending any
// header.
func TestInternalRouteGuardAnswersOnlyTheLoopback(t *testing.T) {
	a := fiber.New()
	a.Get("/v1/metrics", InternalRouteGuard(), func(c fiber.Ctx) error { return c.SendString("ok") })
	for peer, want := range map[string]int{"127.0.0.1": 200, "::1": 200, "10.0.1.15": 404, "172.18.0.4": 404, "fd00::4": 404} {
		ctx := fromPeer(peer)
		a.Handler()(ctx)
		if got := ctx.Response.StatusCode(); got != want {
			t.Errorf("%s: status %d, want %d", peer, got, want)
		}
	}
	// app.Test's connection has no loopback peer either.
	resp, err := a.Test(httptest.NewRequest(fiber.MethodGet, "/v1/metrics", nil))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 404 {
		t.Fatalf("no loopback peer: status %d", resp.StatusCode)
	}
}

// fromPeer is a GET /v1/metrics as the connection from peer delivers it.
func fromPeer(peer string) *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.Header.SetMethod(fiber.MethodGet)
	req.SetRequestURI("/v1/metrics")
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.ParseIP(peer), Port: 41000}, nil)
	return ctx
}
