package clubemail_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/clubemail"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestConfigFromEnv(t *testing.T) {
	cfg, err := clubemail.ConfigFromEnv(env(nil))
	if err != nil || cfg.Mode != clubemail.ModeOff || cfg.MaxChanges != nil {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	for _, mode := range []string{"off", "dry-run", "on", " on "} {
		cfg, err := clubemail.ConfigFromEnv(env(map[string]string{"SKYMAIL_CLUB_EMAIL_SYNC": mode}))
		if err != nil || string(cfg.Mode) != strings.TrimSpace(mode) {
			t.Fatalf("%q: %+v %v", mode, cfg, err)
		}
	}
	if _, err := clubemail.ConfigFromEnv(env(map[string]string{"SKYMAIL_CLUB_EMAIL_SYNC": "yes"})); err == nil {
		t.Fatal("yes is not a mode")
	}
	for _, raw := range []string{"-1", "x", "1.5"} {
		if _, err := clubemail.ConfigFromEnv(env(map[string]string{"SKYMAIL_CLUB_EMAIL_MAX_CHANGES": raw})); err == nil {
			t.Fatalf("%q", raw)
		}
	}
	cfg, err = clubemail.ConfigFromEnv(env(map[string]string{"SKYMAIL_CLUB_EMAIL_MAX_CHANGES": "40"}))
	if err != nil || cfg.ChangeLimit(1000) != 40 {
		t.Fatalf("max changes: %+v %v", cfg, err)
	}
	// max(5, 10% of the people compared).
	for compared, limit := range map[int]int{0: 5, 49: 5, 60: 6, 300: 30} {
		if got := (clubemail.Config{}).ChangeLimit(compared); got != limit {
			t.Fatalf("%d compared: %d, want %d", compared, got, limit)
		}
	}
}

func TestFromEnv(t *testing.T) {
	const public = "https://e.example/realms/e-skylab"
	if _, err := clubemail.FromEnv(env(map[string]string{"KEYCLOAK_SERVICE_CLIENT_SECRET": "s1"}), "https://e.example/"); err == nil {
		t.Fatal("a realm URL without its realm")
	}
	if _, err := clubemail.FromEnv(env(map[string]string{"KEYCLOAK_SERVICE_CLIENT_SECRET": "s1"}), public); err == nil || !strings.Contains(err.Error(), "KEYCLOAK_INTERNAL_URL") {
		t.Fatalf("no internal URL: %v", err)
	}
	if _, err := clubemail.FromEnv(env(map[string]string{"KEYCLOAK_INTERNAL_URL": "http://keycloak:8080"}), public); err == nil || !strings.Contains(err.Error(), "KEYCLOAK_SERVICE_CLIENT_SECRET") {
		t.Fatalf("no secret: %v", err)
	}
	for _, bad := range []string{"keycloak:8080", "http://u:p@keycloak:8080", "http://keycloak:8080/realms/e-skylab", "http://keycloak:8080/admin", "http://keycloak:8080?x=1"} {
		_, err := clubemail.FromEnv(env(map[string]string{"KEYCLOAK_SERVICE_CLIENT_SECRET": "s1", "KEYCLOAK_INTERNAL_URL": bad}), public)
		if err == nil || !strings.Contains(err.Error(), "KEYCLOAK_INTERNAL_URL") || strings.Contains(err.Error(), "keycloak:8080") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	// KEYCLOAK_INTERNAL_URL: the token and the API inside the Docker
	// network, the public address never asked.
	f := newFakeKeycloak(t)
	c, err := clubemail.FromEnv(env(map[string]string{"KEYCLOAK_SERVICE_CLIENT_SECRET": "s1", "KEYCLOAK_INTERNAL_URL": f.server.URL + "/"}), public)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Put(context.Background(), "p1", "a.b@yildizskylab.com", false); err != nil {
		t.Fatal(err)
	}
	if got := f.valuesOf("p1"); len(got) != 1 || got[0] != "a.b@yildizskylab.com" {
		t.Fatalf("values %q", got)
	}
	if err := c.Delete(context.Background(), "p1", "A.B@yildizskylab.com"); err != nil || len(f.valuesOf("p1")) != 0 {
		t.Fatalf("delete: %v %q", err, f.valuesOf("p1"))
	}
}

func TestClient(t *testing.T) {
	f := newFakeKeycloak(t)
	c, err := clubemail.FromEnv(env(map[string]string{"KEYCLOAK_SERVICE_CLIENT_SECRET": "s1", "KEYCLOAK_INTERNAL_URL": f.server.URL}), "https://e.example/realms/e-skylab")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	class := func(err error) (string, int, time.Duration) {
		var e *clubemail.Error
		if !errors.As(err, &e) {
			t.Fatalf("not an *Error: %v", err)
		}
		if strings.Contains(err.Error(), "@") {
			t.Fatalf("the error names an address: %v", err)
		}
		return e.Class, e.Status, e.RetryAfter
	}

	t.Run("check writes nothing", func(t *testing.T) {
		if err := c.Put(ctx, "p2", "c.d@yildizskylab.com", true); err != nil {
			t.Fatal(err)
		}
		if got := f.valuesOf("p2"); len(got) != 0 || !slicesEqual(f.took(), []string{"PUT p2 check"}) {
			t.Fatalf("check wrote %q", got)
		}
	})

	t.Run("Keycloak's problem code is the class, with its Retry-After", func(t *testing.T) {
		f.answer("409 address_taken", "503 ownership_unavailable 5", "429 rate_limited 30", "418", "500", "422 Not-A-Code")
		for _, want := range []struct {
			class  string
			status int
			retry  time.Duration
		}{
			{"address_taken", 409, 0}, {"ownership_unavailable", 503, 5 * time.Second}, {"rate_limited", 429, 30 * time.Second},
			{"http_418", 418, 0}, {"server_error", 500, 0}, {"http_422", 422, 0},
		} {
			got, status, retry := class(c.Put(ctx, "p3", "e.f@yildizskylab.com", false))
			if got != want.class || status != want.status || retry != want.retry {
				t.Fatalf("%s %d %s, want %+v", got, status, retry, want)
			}
		}
		f.answer("409 club_email_changed")
		if got, _, _ := class(c.Delete(ctx, "p3", "e.f@yildizskylab.com")); got != "club_email_changed" {
			t.Fatalf("delete: %s", got)
		}
	})

	t.Run("401 forgets the token: the next request asks for a new one", func(t *testing.T) {
		before := f.tokens
		f.answer("401 invalid_token")
		if got, _, _ := class(c.Put(ctx, "p3", "e.f@yildizskylab.com", false)); got != "invalid_token" {
			t.Fatal(got)
		}
		if err := c.Put(ctx, "p3", "e.f@yildizskylab.com", false); err != nil || f.tokens != before+1 {
			t.Fatalf("%v, %d tokens after %d", err, f.tokens, before)
		}
	})

	t.Run("the list: pages by sub, every value of an account", func(t *testing.T) {
		f.set("p3")
		f.set("a1", "x@yildizskylab.com")
		f.set("a2", "y@yildizskylab.com", "z@yildizskylab.com")
		f.took()
		page, err := c.List(ctx, "", 1)
		if err != nil || len(page) != 1 || page[0] != (clubemail.Entry{Sub: "a1", Address: "x@yildizskylab.com"}) {
			t.Fatalf("first: %+v %v", page, err)
		}
		page, err = c.List(ctx, "a1", 1)
		if err != nil || len(page) != 2 {
			t.Fatalf("second: %+v %v", page, err)
		}
		if got := f.took(); !slicesEqual(got, []string{"GET ", "GET a1"}) {
			t.Fatalf("requests %q", got)
		}
	})

	t.Run("no answer: network", func(t *testing.T) {
		dead := newFakeKeycloak(t)
		d, err := clubemail.FromEnv(env(map[string]string{"KEYCLOAK_SERVICE_CLIENT_SECRET": "s1", "KEYCLOAK_INTERNAL_URL": dead.server.URL}), "https://e.example/realms/e-skylab")
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Put(ctx, "p4", "g.h@yildizskylab.com", false); err != nil {
			t.Fatal(err)
		}
		dead.server.Close()
		// The token is kept; the API does not answer.
		if got, status, _ := class(d.Put(ctx, "p4", "g.h@yildizskylab.com", false)); got != clubemail.ClassNetwork || status != 0 {
			t.Fatalf("%s %d", got, status)
		}
	})
}

func slicesEqual(a, b []string) bool {
	return strings.Join(a, "|") == strings.Join(b, "|")
}
