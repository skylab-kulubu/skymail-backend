package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
	"github.com/skylab-kulubu/skymail-backend/internal/mailboxsize"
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

// scrape reads /v1/metrics as a caller inside the container does: over a real
// connection from 127.0.0.1, the only peer the route answers (app.Test's
// connection has none).
func scrape(t *testing.T, app *fiber.App, headers ...string) (int, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &fasthttp.Server{Handler: app.Handler()}
	go server.Serve(listener) // Shutdown below ends it
	defer server.Shutdown()
	req, err := http.NewRequest(fiber.MethodGet, "http://"+listener.Addr().String()+"/v1/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Close = true
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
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

func TestMetricsOnlyFromInsideTheContainer(t *testing.T) {
	app, _ := testApp(&fakeDB{})
	status, body := scrape(t, app)
	if status != 200 || !strings.Contains(body, "skymail_ready 1") || !strings.Contains(body, "skymail_up 1") {
		t.Fatalf("internal: %d %s", status, body)
	}
	if status, _ := scrape(t, app, "X-Forwarded-For", "203.0.113.9"); status != 404 {
		t.Fatalf("through the ingress: %d", status)
	}
	// app.Test's connection has no loopback peer, as a caller elsewhere on
	// the Docker network.
	if status, _ := get(t, app, "/v1/metrics"); status != 404 {
		t.Fatalf("from the network: %d", status)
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
		// info@'s size (ticket 20): no measurement yet, the threshold and
		// the runs all the same.
		MailboxSizeMetrics: mailboxsize.NewMetrics(nil, "info@yildizskylab.com", 80),
	})
	status, body := scrape(t, app)
	if status != 200 || !strings.Contains(body, `skymail_reader_reconciliations_total{mode="on"} 0`) || !strings.Contains(body, "skymail_ready 1") ||
		!strings.Contains(body, "skymail_mailbox_size_alert_ratio 0.8\n") || !strings.Contains(body, `skymail_mailbox_size_runs_total{result="ok"} 0`) {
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

// Only the routes that take a message with its attachments read a large
// body (ticket 40); every other one is refused over 1 MB, unread.
func TestBodyLimitsByRoute(t *testing.T) {
	app, _ := testApp(&fakeDB{})
	// post answers the status, or 413 when the server refused the body
	// for its size (app.Test answers that as the error).
	post := func(path string, size int) int {
		t.Helper()
		req := httptest.NewRequest(fiber.MethodPost, path, bytes.NewReader(bytes.Repeat([]byte("a"), size)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
		if errors.Is(err, fasthttp.ErrBodyTooLarge) {
			return 413
		}
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	for _, c := range []struct {
		path string
		size int
		want int
	}{
		// No token: 401 means the body was taken.
		{"/v1/me/messages/batch", handlers.MaxRequest, 401},
		{"/v1/me/messages/batch", handlers.MaxRequest + 1, 413},
		{"/v1/addresses", 2 << 20, 413},
		{"/v1/me/messages", 20 << 20, 401},
		{"/v1/me/messages?x=1", 20 << 20, 401},
		{"/v1/me/messages", handlers.MaxSendRequest, 401},
		{"/v1/me/messages", handlers.MaxSendRequest + 1, 413},
		// A reply, a reply to all and a forward take attachments too.
		{"/v1/me/messages/42/reply", 20 << 20, 401},
		{"/v1/me/messages/42/reply-all", 20 << 20, 401},
		{"/v1/me/messages/42/forward", handlers.MaxSendRequest + 1, 413},
		{"/v1/me/messages/42/forward", 20 << 20, 401},
		// A draft's JSON (a 1 MB body escaped) and its attachments.
		{"/v1/me/drafts", 4 << 20, 401},
		{"/v1/me/drafts", handlers.MaxDraftRequest + 1, 413},
		{"/v1/me/drafts/7/attachments", 20 << 20, 401},
		{"/v1/me/drafts/7/send", 2 << 20, 413},
		// The team's drafts, as a person's (ticket 41).
		{"/v1/team/drafts", 4 << 20, 401},
		{"/v1/team/drafts", handlers.MaxDraftRequest + 1, 413},
		{"/v1/team/drafts/7/attachments", 20 << 20, 401},
		{"/v1/team/drafts/7/send", 2 << 20, 413},
		// Written otherwise than its route: the small limit.
		{"/v1/me/messages/", 2 << 20, 413},
		{"/v1/me/messages/42/read", 2 << 20, 413},
	} {
		if got := post(c.path, c.size); got != c.want {
			t.Errorf("%s, %d bytes: %d, want %d", c.path, c.size, got, c.want)
		}
	}
	if !matches("/v1/me/drafts/:id/attachments", "/v1/me/drafts/7/attachments") || matches("/v1/me/drafts/:id/attachments", "/v1/me/drafts//attachments") {
		t.Error("a :name segment matches any one segment, not none")
	}

	// On the wire: a length over the limit is refused on the headers,
	// before a byte of the body; a chunked body while it is read.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	defer func() { _ = app.Shutdown() }()
	wire := func(path, framing string, body []byte) (int, string) {
		t.Helper()
		conn, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		go func() {
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: skymail\r\nContent-Type: application/json\r\n%s\r\n\r\n", path, framing)
			// The server may answer and close before all of it is written.
			for len(body) > 0 {
				n := min(len(body), 64<<10)
				if _, err := fmt.Fprintf(conn, "%x\r\n%s\r\n", n, body[:n]); err != nil {
					return
				}
				body = body[n:]
			}
			_, _ = io.WriteString(conn, "0\r\n\r\n")
		}()
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type") + " " + string(raw)
	}
	if status, body := wire("/v1/me/messages/batch", fmt.Sprintf("Content-Length: %d", 2<<20), nil); status != 413 || !strings.Contains(body, "application/problem+json") {
		t.Errorf("a length over the limit: %d %s", status, body)
	}
	chunked := "Transfer-Encoding: chunked"
	if status, body := wire("/v1/me/messages/batch", chunked, bytes.Repeat([]byte("a"), 2<<20)); status != 413 {
		t.Errorf("a chunked body over the limit: %d %s", status, body)
	}
	if status, body := wire("/v1/me/messages", chunked, bytes.Repeat([]byte("a"), 20<<20)); status != 401 {
		t.Errorf("a chunked message: %d %s", status, body)
	}
	if status, body := wire("/v1/me/messages", chunked, bytes.Repeat([]byte("a"), handlers.MaxSendRequest+1)); status != 413 {
		t.Errorf("a chunked message over the limit: %d %s", status, body)
	}
}

// A value read from the request and kept past the handler stays the
// request's own: the next request on the same connection reuses Fiber's
// buffers, and without Immutable the first client's address would turn into
// the second's.
func TestKeptRequestValuesSurviveTheNextRequest(t *testing.T) {
	app, _ := testApp(&fakeDB{})
	var mu sync.Mutex
	var kept []string
	app.Get("/kept-ip", func(c fiber.Ctx) error {
		mu.Lock()
		kept = append(kept, c.IP())
		mu.Unlock()
		return c.SendStatus(fiber.StatusNoContent)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() { _ = app.Shutdown() })

	// One connection, so both requests go through the same buffers.
	client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}}
	for _, address := range []string{"203.0.113.7", "198.51.10.7"} {
		request, err := http.NewRequest(fiber.MethodGet, "http://"+listener.Addr().String()+"/kept-ip", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(fiber.HeaderXForwardedFor, address)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if len(kept) != 2 || kept[0] != "203.0.113.7" || kept[1] != "198.51.10.7" {
		t.Fatalf("kept addresses = %q, want [203.0.113.7 198.51.10.7]", kept)
	}
}
