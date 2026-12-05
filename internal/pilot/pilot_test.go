package pilot_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/pilot"
)

const (
	yusuf   = "5f7c2a8e-0000-4000-8000-000000000001"
	ykOne   = "5f7c2a8e-0000-4000-8000-000000000002"
	another = "5f7c2a8e-0000-4000-8000-000000000003"
)

func env(v string) func(string) string {
	return func(k string) string {
		if k == pilot.EnvSubjects {
			return v
		}
		return ""
	}
}

// app is /v1/me behind the gate, the caller put where middlewares.Auth puts
// it (its Locals key) for sub; "" leaves no caller.
func app(gate *pilot.Gate, sub string) *fiber.App {
	a := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		var appErr *apperrors.AppError
		if errors.As(err, &appErr) {
			return c.Status(appErr.Status).SendString(appErr.Code)
		}
		return c.SendStatus(http.StatusInternalServerError)
	}})
	a.Get("/v1/me", func(c fiber.Ctx) error {
		if sub != "" {
			c.Locals("skymail_caller", middlewares.Caller{Subject: sub})
		}
		return c.Next()
	}, gate.Check, func(c fiber.Ctx) error { return c.SendString("handler") })
	return a
}

func call(t *testing.T, a *fiber.App) (int, string, string) {
	t.Helper()
	resp, err := a.Test(httptest.NewRequest(fiber.MethodGet, "/v1/me", nil))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header.Get(fiber.HeaderCacheControl)
}

func TestUnsetIsNoGate(t *testing.T) {
	for _, v := range []string{"", "  ", "\t"} {
		g, err := pilot.FromEnv(env(v))
		if err != nil || g != nil {
			t.Fatalf("%q: gate %v, err %v", v, g, err)
		}
		if status, body, _ := call(t, app(g, another)); status != 200 || body != "handler" {
			t.Fatalf("%q: %d %s", v, status, body)
		}
	}
}

func TestOnlyTheListedPeopleGetIn(t *testing.T) {
	g, err := pilot.FromEnv(env(" " + yusuf + " , " + strings.ToUpper(ykOne) + "," + yusuf))
	if err != nil {
		t.Fatal(err)
	}
	if g.Size() != 2 {
		t.Fatalf("size %d", g.Size())
	}
	for _, sub := range []string{yusuf, ykOne, strings.ToUpper(yusuf)} {
		if status, body, _ := call(t, app(g, sub)); status != 200 || body != "handler" {
			t.Errorf("%s: %d %s", sub, status, body)
		}
	}
	status, body, cache := call(t, app(g, another))
	if status != 403 || body != "pilot.closed" || cache != "no-store" {
		t.Fatalf("outside the pilot: %d %s %q", status, body, cache)
	}
	if status, body, _ := call(t, app(g, "")); status != 401 || body != "server.unauthorized" {
		t.Fatalf("no caller: %d %s", status, body)
	}
	m := g.Prometheus()
	if !strings.Contains(m, "skymail_pilot_subjects 2\n") || !strings.Contains(m, "skymail_pilot_refused_total 1\n") {
		t.Fatalf("metrics:\n%s", m)
	}
}

func TestABadListStopsStartupWithoutQuotingIt(t *testing.T) {
	many := make([]string, pilot.MaxSubjects+1)
	for i := range many {
		many[i] = "5f7c2a8e-0000-4000-8000-0000000001" + string(rune('0'+i/10)) + string(rune('0'+i%10))
	}
	for _, v := range []string{"yusuf@yildizskylab.com", yusuf + ",", yusuf + ",,", ",", "{" + yusuf + "}", strings.ReplaceAll(yusuf, "-", ""), strings.Join(many, ",")} {
		g, err := pilot.FromEnv(env(v))
		if err == nil || g != nil {
			t.Errorf("%q accepted", v)
			continue
		}
		if strings.Contains(err.Error(), "yusuf") || strings.Contains(err.Error(), yusuf) {
			t.Errorf("the error quotes the value: %v", err)
		}
	}
}

func TestMetricsWithoutAGate(t *testing.T) {
	var g *pilot.Gate
	m := g.Prometheus()
	if !strings.Contains(m, "skymail_pilot_subjects 0\n") || !strings.Contains(m, "skymail_pilot_refused_total 0\n") {
		t.Fatalf("metrics:\n%s", m)
	}
}
