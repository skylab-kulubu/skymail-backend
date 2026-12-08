package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/imageproxy"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
)

// obsApp is the routes with the access lines in a buffer.
func obsApp(t *testing.T) (*fiber.App, *bytes.Buffer) {
	t.Helper()
	var lines bytes.Buffer
	// The mail routes, so a path with a person in it has its template; no
	// request gets past the token, the database is never asked.
	pool, err := pgxpool.New(context.Background(), "postgres://skymail:x@127.0.0.1:1/skymail?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", "http://127.0.0.1:1/realms/e-skylab"),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Mail: handlers.NewMail(mail.NewStore(pool), fakegraph.New(addresses.Mailbox).Graph(), addresses.Mailbox,
			imageproxy.New(), time.Now),
		HTTP: obs.NewHTTP(obs.HTTPOptions{
			Logger: slog.New(obs.NewLogHandler(&lines, obs.LogOptions{Service: "skymail-backend"})),
		}),
	})
	return app, &lines
}

func requestID(t *testing.T, app *fiber.App, path string, headers ...string) string {
	t.Helper()
	req := httptest.NewRequest(fiber.MethodGet, path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Header.Get("X-Request-Id")
}

var uuidFormat = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// The contract's §2.2: a caller's X-Request-Id is kept when it is of the
// safe form, else a new one; the answer says which.
func TestRequestIDFromTheCaller(t *testing.T) {
	app, _ := obsApp(t)
	if got := requestID(t, app, "/v1/me", "X-Request-Id", "core-7f3a.b_2"); got != "core-7f3a.b_2" {
		t.Fatalf("a valid id was not kept: %q", got)
	}
	for _, bad := range []string{"", "two words", `x"}{"level":"error`, strings.Repeat("a", 129)} {
		got := requestID(t, app, "/v1/me", "X-Request-Id", bad)
		if !uuidFormat.MatchString(got) {
			t.Fatalf("%q: answered %q, want a new id", bad, got)
		}
	}
	// The health checks get one too.
	if got := requestID(t, app, "/healthz"); !uuidFormat.MatchString(got) {
		t.Fatalf("/healthz: %q", got)
	}
}

// One access line per request, with the route's template, never its path
// or query; none for the health checks and the metrics.
func TestAccessLine(t *testing.T) {
	app, lines := obsApp(t)
	parent := "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	requestID(t, app, "/v1/people/4c2a/threads?q=someone", "X-Request-Id", "req-1", "traceparent", parent)
	requestID(t, app, "/healthz")
	requestID(t, app, "/readyz")
	requestID(t, app, "/v1/metrics")
	out := strings.TrimSpace(lines.String())
	if strings.Count(out, "\n") != 0 {
		t.Fatalf("want one line:\n%s", out)
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(out), &line); err != nil {
		t.Fatal(err)
	}
	if line["msg"] != "http request" || line["level"] != "info" || line["service"] != "skymail-backend" ||
		line["method"] != "GET" || line["route"] != "/v1/people/:sub/threads" ||
		line["status"] != float64(401) || line["request_id"] != "req-1" || line["trace_id"] != parent[3:35] {
		t.Fatalf("line: %s", out)
	}
	if _, ok := line["duration_ms"].(float64); !ok {
		t.Fatalf("no duration: %s", out)
	}
	for _, leak := range []string{"4c2a", "someone", "q="} {
		if strings.Contains(out, leak) {
			t.Fatalf("the line names %q: %s", leak, out)
		}
	}
}

// /v1/metrics carries the requests' histogram and the Go runtime's
// families; the health checks and the metrics route are not measured.
func TestMetricsCarryTheRequests(t *testing.T) {
	app, _ := obsApp(t)
	requestID(t, app, "/v1/me")
	requestID(t, app, "/healthz")
	status, body := get(t, app, "/v1/metrics")
	if status != 200 {
		t.Fatalf("%d", status)
	}
	for _, want := range []string{
		`http_server_request_duration_seconds_count{method="GET",route="/v1/me",status_code="401"} 1`,
		"http_server_active_requests",
		"go_goroutines ",
		"process_cpu_seconds_total ",
		"skymail_up 1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("no %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, `route="/healthz"`) || strings.Contains(body, `route="/v1/metrics"`) {
		t.Fatalf("a health check or the metrics measured:\n%s", body)
	}
}

// A panic is recovered after the middleware: the caller's 500 is logged at
// error and measured as a 500.
func TestPanicIsAServerError(t *testing.T) {
	app, lines := obsApp(t)
	app.Get("/boom/:id", func(fiber.Ctx) error { panic("boom") })
	req := httptest.NewRequest(fiber.MethodGet, "/boom/42", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != fiber.StatusInternalServerError {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(lines.Bytes()), &line); err != nil {
		t.Fatalf("%v: %s", err, lines.String())
	}
	if line["level"] != "error" || line["status"] != float64(500) || line["route"] != "/boom/:id" {
		t.Fatalf("line: %s", lines.String())
	}
	if _, body := get(t, app, "/v1/metrics"); !strings.Contains(body,
		`http_server_request_duration_seconds_count{method="GET",route="/boom/:id",status_code="500"} 1`) {
		t.Fatalf("no 500 in:\n%s", body)
	}
}
