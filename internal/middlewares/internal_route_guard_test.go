package middlewares

import (
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func TestInternalRouteGuardHidesRoutesFromTheIngress(t *testing.T) {
	a := fiber.New()
	a.Get("/v1/metrics", InternalRouteGuard(), func(c fiber.Ctx) error { return c.SendString("ok") })
	for header, want := range map[string]int{"": 200, "X-Forwarded-For": 404, "Forwarded": 404, "X-Real-Ip": 404, "X-Forwarded-Host": 404} {
		req := httptest.NewRequest(fiber.MethodGet, "/v1/metrics", nil)
		if header != "" {
			req.Header.Set(header, "x")
		}
		resp, err := a.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("%q: status %d, want %d", header, resp.StatusCode, want)
		}
	}
}
