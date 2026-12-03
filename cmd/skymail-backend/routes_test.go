package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/imageproxy"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
	"github.com/valyala/fasthttp"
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

func TestMetricsCarryTheReader(t *testing.T) {
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", "http://127.0.0.1:1/realms/e-skylab"),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		ReaderMetrics:  reader.NewMetrics(reader.ModeOn),
	})
	status, body := get(t, app, "/v1/metrics")
	if status != 200 || !strings.Contains(body, `skymail_reader_reconciliations_total{mode="on"} 0`) || !strings.Contains(body, "skymail_ready 1") {
		t.Fatalf("%d %s", status, body)
	}
}

func TestGraphClientChoice(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(k string) string { return values[k] }
	}
	if c, err := newGraphClient("fake", reader.ModeOn, env(nil)); err != nil || c == nil {
		t.Fatalf("fake: %v %v", c, err)
	}
	// Real Graph with the reader off needs no certificate yet.
	if c, err := newGraphClient("graph", reader.ModeOff, env(nil)); err != nil || c != nil {
		t.Fatalf("graph, reader off: %v %v", c, err)
	}
	// With the reader on, a missing certificate stops startup, naming the
	// variable, never a value.
	_, err := newGraphClient("graph", reader.ModeDryRun, env(map[string]string{"GRAPH_TENANT_ID": "tenant.example", "GRAPH_CLIENT_ID": "x"}))
	if err == nil || !strings.Contains(err.Error(), "GRAPH_CLIENT_KEY is required") {
		t.Fatalf("graph, reader dry-run, no key: %v", err)
	}
}

func TestReaderMode(t *testing.T) {
	for raw, want := range map[string]reader.Mode{"": reader.ModeOff, "off": reader.ModeOff, " on ": reader.ModeOn, "dry-run": reader.ModeDryRun} {
		if got, err := reader.ModeFromEnv(func(string) string { return raw }); err != nil || got != want {
			t.Fatalf("%q: %q %v", raw, got, err)
		}
	}
	if _, err := reader.ModeFromEnv(func(string) string { return "yes" }); err == nil {
		t.Fatal("an unknown mode was accepted")
	}
}

// A 5xx line names the route, never the person, message or attachment in
// the path (SPEC §10: no personal data in the logs).
func TestServerErrorLogNamesTheRouteNotThePath(t *testing.T) {
	var logs bytes.Buffer
	saved := log.Logger
	log.Logger = zerolog.New(&logs)
	t.Cleanup(func() { log.Logger = saved })

	// A database nobody answers: every query fails, the handler's 500.
	pool, err := pgxpool.New(context.Background(), "postgres://skymail:x@127.0.0.1:1/skymail?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Mail: handlers.NewMail(mail.NewStore(pool), fakegraph.New(addresses.Mailbox).Graph(), addresses.Mailbox,
			imageproxy.New(), time.Now),
	})
	c := client{t: t, app: app}
	for path, route := range map[string]string{
		"/v1/people/" + subUse + "/messages/4242":                    "/v1/people/:sub/messages/:id",
		"/v1/people/" + subUse + "/messages/4242/attachments/AAMkEk": "/v1/people/:sub/messages/:id/attachments/:aid",
	} {
		logs.Reset()
		if status, body := c.do(fiber.MethodGet, path, subDK, ""); status != fiber.StatusInternalServerError {
			t.Fatalf("%s: %d %s", path, status, body)
		}
		line := logs.String()
		if !strings.Contains(line, `"route":"`+route+`"`) || !strings.Contains(line, `"method":"GET"`) {
			t.Fatalf("%s: the line lacks the route or the method: %s", path, line)
		}
		for _, personal := range []string{subUse, "4242", "AAMkEk"} {
			if strings.Contains(line, personal) {
				t.Fatalf("%s: the line names %s: %s", path, personal, line)
			}
		}
	}

	// No route (Fiber's own errors, before routing): "unmatched".
	logs.Reset()
	ctx := app.AcquireCtx(&fasthttp.RequestCtx{})
	ctx.Request().SetRequestURI("/v1/people/" + subUse + "/messages/4242")
	_ = errorHandler(ctx, errors.New("boom"))
	app.ReleaseCtx(ctx)
	if line := logs.String(); !strings.Contains(line, `"route":"unmatched"`) || strings.Contains(line, subUse) {
		t.Fatalf("no route: %s", line)
	}
}
