package main

import (
	"strings"
	"testing"

	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/pilot"
)

func pilotApp(t *testing.T, list string) client {
	t.Helper()
	gate, err := pilot.FromEnv(func(k string) string {
		if k == pilot.EnvSubjects {
			return list
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	return client{t: t, app: newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Pilot:          gate,
	})}
}

// The pilot (hub ticket 26): with SKYMAIL_PILOT_SUBS set, /v1 answers only
// the listed people, whatever their roles; the others get 403 pilot.closed
// (the front end's "no access" page). A token is still checked first.
// Unset, everyone with a token gets in. /v1/metrics says how many it lets in.
func TestPilotLetsOnlyItsPeopleIntoV1(t *testing.T) {
	c := pilotApp(t, subYK+","+subDK)
	for sub, want := range map[string]int{subYK: 200, subDK: 200, subUse: 403, subNoRole: 403, subMember: 403, "": 401} {
		status, body := c.do("GET", "/v1/me", sub, "")
		if status != want {
			t.Errorf("as %q: %d %s, want %d", sub, status, body, want)
		}
		if status == 403 && !strings.Contains(body, "pilot.closed") {
			t.Errorf("as %q: %s", sub, body)
		}
	}
	// A token the realm never signed never reaches the gate.
	if status, body := c.do("GET", "/v1/me", "9f0e1d2c-0000-4000-8000-00000000f0f0", ""); status != 401 {
		t.Errorf("forged: %d %s", status, body)
	}
	if status, body := c.do("GET", "/v1/metrics", "", ""); status != 200 ||
		!strings.Contains(body, "skymail_pilot_subjects 2\n") || !strings.Contains(body, "skymail_pilot_refused_total 3\n") {
		t.Fatalf("metrics: %d %s", status, body)
	}

	open := pilotApp(t, "")
	for _, sub := range []string{subYK, subUse, subNoRole} {
		if status, body := open.do("GET", "/v1/me", sub, ""); status != 200 {
			t.Errorf("no pilot, as %s: %d %s", sub, status, body)
		}
	}
	if status, body := open.do("GET", "/v1/metrics", "", ""); status != 200 || !strings.Contains(body, "skymail_pilot_subjects 0\n") {
		t.Fatalf("no pilot, metrics: %d %s", status, body)
	}
}
