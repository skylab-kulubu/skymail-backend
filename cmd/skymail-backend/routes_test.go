package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
)

type fakeDB struct{ err error }

func (f *fakeDB) Ping(context.Context) error { return f.err }

func testApp(db *fakeDB) (*fiber.App, *health.Readiness) {
	readiness := health.NewReadiness(db, health.Options{MaxAge: 1})
	// The realm is never reached by these tests.
	return newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", "http://127.0.0.1:1/realms/e-skylab"),
		Readiness:      readiness,
		TrustedProxies: []string{"127.0.0.0/8"},
	}), readiness
}

func get(t *testing.T, app *fiber.App, path string, headers ...string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(fiber.MethodGet, path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestHealthzAnswersWithoutTheDatabase(t *testing.T) {
	app, _ := testApp(&fakeDB{err: errors.New("down")})
	if status, _ := get(t, app, "/healthz"); status != 204 {
		t.Fatalf("status %d", status)
	}
}

func TestReadyzFollowsTheDatabaseAndShutdown(t *testing.T) {
	db := &fakeDB{}
	app, readiness := testApp(db)
	if status, _ := get(t, app, "/readyz"); status != 204 {
		t.Fatalf("ready: %d", status)
	}
	db.err = errors.New("down")
	status, body := get(t, app, "/readyz")
	if status != 503 || !strings.Contains(body, "server.service_unavailable") {
		t.Fatalf("database down: %d %s", status, body)
	}
	db.err = nil
	readiness.Drain()
	if status, _ := get(t, app, "/readyz"); status != 503 {
		t.Fatalf("draining: %d", status)
	}
}

func TestMetricsOnlyOnTheDockerNetwork(t *testing.T) {
	app, _ := testApp(&fakeDB{})
	status, body := get(t, app, "/v1/metrics")
	if status != 200 || !strings.Contains(body, "skymail_ready 1") || !strings.Contains(body, "skymail_up 1") {
		t.Fatalf("internal: %d %s", status, body)
	}
	if status, _ := get(t, app, "/v1/metrics", "X-Forwarded-For", "203.0.113.9"); status != 404 {
		t.Fatalf("through the ingress: %d", status)
	}
}

func TestV1NeedsAToken(t *testing.T) {
	app, _ := testApp(&fakeDB{})
	status, body := get(t, app, "/v1/me")
	if status != 401 || !strings.Contains(body, "server.unauthorized") {
		t.Fatalf("%d %s", status, body)
	}
}

func TestOpenAPIDocumentIsServed(t *testing.T) {
	app, _ := testApp(&fakeDB{})
	status, body := get(t, app, "/docs/openapi.json")
	if status != 200 || !strings.Contains(body, `"/v1/me"`) || !strings.Contains(body, `"/readyz"`) {
		t.Fatalf("%d %s", status, body)
	}
}

func TestTrustedProxyRanges(t *testing.T) {
	got, err := trustedProxyRanges(func(string) string { return "" })
	if err != nil || len(got) != 6 {
		t.Fatalf("default: %v %v", got, err)
	}
	if _, err := trustedProxyRanges(func(string) string { return "10.0.0.0/8, nope" }); err == nil {
		t.Fatal("a bad entry was accepted")
	}
}

func TestHealthcheckCommand(t *testing.T) {
	var stderr bytes.Buffer
	// Nothing listens on port 1.
	if code := runHealthcheck(nil, func(string) string { return "1" }, &stderr); code != 1 || stderr.Len() == 0 {
		t.Fatalf("code %d, stderr %q", code, stderr.String())
	}
	if code := runHealthcheck([]string{"extra"}, func(string) string { return "" }, &stderr); code != 1 {
		t.Fatalf("an argument was accepted: %d", code)
	}
}
