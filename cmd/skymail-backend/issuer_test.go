package main

import (
	"context"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/oidc/oidctest"
)

// readyzOf is /readyz of an app whose readiness has the token issuer check
// against realm, as main builds it.
func readyzOf(t *testing.T, realmURL string) func() int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	readiness := health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1, Gate: middlewares.StartIssuerCheck(ctx, realmURL)})
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", realmURL),
		Readiness:      readiness,
		TrustedProxies: []string{"127.0.0.0/8"},
	})
	return func() int {
		status, _ := get(t, app, "/readyz")
		return status
	}
}

// KEYCLOAK_REALM_URL not the realm's issuer (OpenID Connect Discovery §4.3):
// every token would be refused, so the task is not ready.
func TestReadyzRedWhenTheRealmNamesAnotherIssuer(t *testing.T) {
	realm := oidctest.NewRealm(t, "e-skylab")
	realm.PublishIssuer("https://e.yildizskylab.com/realms/e-skylab")
	readyz := readyzOf(t, realm.URL)
	deadline := time.Now().Add(5 * time.Second)
	for readyz() != 503 {
		if time.Now().After(deadline) {
			t.Fatal("/readyz stayed ready with another issuer published")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The realm's own issuer, or a realm that does not answer at start (asked
// again in the background), leaves the task ready.
func TestReadyzWithTheRealmsIssuerOrTheRealmDown(t *testing.T) {
	matching := oidctest.NewRealm(t, "e-skylab")
	down := oidctest.NewRealm(t, "e-skylab")
	down.SetDown(true)
	for name, realmURL := range map[string]string{"matching": matching.URL, "down": down.URL, "unreachable": "http://127.0.0.1:1/realms/e-skylab"} {
		t.Run(name, func(t *testing.T) {
			readyz := readyzOf(t, realmURL)
			for i := 0; i < 20; i++ {
				if status := readyz(); status != 204 {
					t.Fatalf("status %d", status)
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}
