package middlewares

import (
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/oidc/oidctest"
)

const (
	subAyse  = "11111111-1111-4111-8111-111111111111"
	subDK    = "22222222-2222-4222-8222-222222222222"
	subOther = "33333333-3333-4333-8333-333333333333"
)

func claimsFor(sub string, aud any, roles ...string) map[string]any {
	r := make([]any, len(roles))
	for i, role := range roles {
		r[i] = role
	}
	claims := map[string]any{"sub": sub, "azp": "skymail", "name": "Ayşe Yılmaz", "resource_access": map[string]any{"skymail": map[string]any{"roles": r}}}
	if aud != nil {
		claims["aud"] = aud
	}
	return claims
}

// withAzp sets the token's azp; nil leaves it out.
func withAzp(claims map[string]any, azp any) map[string]any {
	if azp == nil {
		delete(claims, "azp")
	} else {
		claims["azp"] = azp
	}
	return claims
}

// with sets one claim.
func with(claims map[string]any, name string, value any) map[string]any {
	claims[name] = value
	return claims
}

func app(realmURL string) *fiber.App {
	a := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		var appErr *apperrors.AppError
		if errors.As(err, &appErr) {
			return apperrors.WriteProblem(c, appErr.Status, appErr)
		}
		return fiber.DefaultErrorHandler(c, err)
	}})
	auth := NewAuth("skymail", realmURL)
	a.Get("/v1/me", auth.Authenticate, func(c fiber.Ctx) error {
		caller, _ := CallerOf(c)
		return c.JSON(caller)
	})
	a.Get("/v1/team", auth.Authenticate, RequireAnyRole(RoleManage, RoleRead), func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})
	return a
}

func call(t *testing.T, a *fiber.App, path, bearer string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(fiber.MethodGet, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := a.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestAuthenticate(t *testing.T) {
	realm := oidctest.NewRealm(t, "e-skylab")
	other := oidctest.NewRealm(t, "e-skylab-sandbox")
	a := app(realm.URL)
	token := func(claims map[string]any) string { return realm.Token(t, claims) }

	cases := []struct {
		name   string
		bearer string
		path   string
		status int
	}{
		{"no token", "", "/v1/me", 401},
		{"not a JWT", "core-erasure", "/v1/me", 401},
		{"signed by someone else", realm.Forged(t, claimsFor(subAyse, "skymail", RoleUse)), "/v1/me", 401},
		{"another realm's token", other.Token(t, claimsFor(subAyse, "skymail", RoleUse)), "/v1/me", 401},
		{"expired", token(with(claimsFor(subAyse, "skymail", RoleUse), "exp", time.Now().Add(-time.Minute).Unix())), "/v1/me", 401},
		{"no expiry", token(with(claimsFor(subAyse, "skymail", RoleUse), "exp", oidctest.Omit)), "/v1/me", 401},
		{"an ID token", token(with(claimsFor(subAyse, "skymail", RoleUse), "typ", "ID")), "/v1/me", 401},
		{"a subject not Keycloak's", token(claimsFor("ayse", "skymail", RoleUse)), "/v1/me", 401},
		{"issued for another client", token(claimsFor(subAyse, "skynotify", RoleUse)), "/v1/me", 401},
		{"no aud at all", token(claimsFor(subAyse, nil, RoleUse)), "/v1/me", 401},
		{"another client's token", token(withAzp(claimsFor(subAyse, "skymail", RoleUse, RoleManage), "sky-app")), "/v1/me", 401},
		{"no azp at all", token(withAzp(claimsFor(subAyse, "skymail", RoleUse, RoleManage), nil)), "/v1/me", 401},
		{"SkyMail's own client", token(withAzp(claimsFor(subAyse, "skymail", RoleUse), "skymail")), "/v1/me", 200},
		// No SkyMail role gets in (any Member may have a club address,
		// ticket 35) and no further than the routes that need none.
		{"no SkyMail role", token(claimsFor(subOther, "skymail", "skynotify:access")), "/v1/me", 200},
		{"no SkyMail role, a route that needs one", token(claimsFor(subOther, "skymail", "skynotify:access")), "/v1/team", 403},
		{"no roles at all", token(claimsFor(subOther, "skymail")), "/v1/team", 403},
		{"a YK member", token(claimsFor(subAyse, []any{"account", "skymail"}, RoleUse, RoleManage)), "/v1/me", 200},
		{"YK reaches the team inbox", token(claimsFor(subAyse, "skymail", RoleUse, RoleManage)), "/v1/team", 204},
		{"use alone does not", token(claimsFor(subAyse, "skymail", RoleUse)), "/v1/team", 403},
		{"DK reads it", token(claimsFor(subDK, "skymail", RoleRead)), "/v1/team", 204},
		// The roles on another client, or the realm's, are not SkyMail's.
		{"a SkyMail role on another client", token(with(claimsFor(subAyse, "skymail"), "resource_access",
			map[string]any{"skynotify": map[string]any{"roles": []any{RoleManage}}})), "/v1/team", 403},
		{"a SkyMail role in the realm's roles", token(with(claimsFor(subAyse, "skymail"), "realm_access",
			map[string]any{"roles": []any{RoleManage}})), "/v1/team", 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := call(t, a, tc.path, tc.bearer)
			if status != tc.status {
				t.Fatalf("status %d, want %d: %s", status, tc.status, body)
			}
		})
	}
	// Every token above was judged with the keys read once.
	if got := realm.Fetches(); got != 1 {
		t.Fatalf("%d JWKS fetches", got)
	}
}

func TestAuthenticateKeepsTheCaller(t *testing.T) {
	realm := oidctest.NewRealm(t, "e-skylab")
	status, body := call(t, app(realm.URL), "/v1/me", realm.Token(t, claimsFor(subAyse, "skymail", RoleManage, "skynotify:access", RoleUse)))
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	var caller Caller
	if err := json.Unmarshal([]byte(body), &caller); err != nil {
		t.Fatal(err)
	}
	if caller.Subject != subAyse || caller.Name != "Ayşe Yılmaz" || strings.Join(caller.Roles, ",") != "skymail:use,skymail:manage" {
		t.Fatalf("caller %+v", caller)
	}
}

// ADMIN's token carries skymail:addresses alone (the club addresses, no
// mail): the caller keeps it, after SkyMail's other roles.
func TestAuthenticateKeepsTheAddressRole(t *testing.T) {
	realm := oidctest.NewRealm(t, "e-skylab")
	status, body := call(t, app(realm.URL), "/v1/me", realm.Token(t, claimsFor(subAyse, "skymail", RoleAddresses, RoleRead)))
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	var caller Caller
	if err := json.Unmarshal([]byte(body), &caller); err != nil {
		t.Fatal(err)
	}
	if strings.Join(caller.Roles, ",") != "skymail:read,skymail:addresses" {
		t.Fatalf("caller %+v", caller)
	}
}

// The name is the token's: its name claim, else given_name and family_name;
// Name alone falls back to the username, FullName (a message's From) never.
func TestAuthenticateNames(t *testing.T) {
	realm := oidctest.NewRealm(t, "e-skylab")
	cases := []struct {
		name           string
		claims         map[string]any
		want, wantFull string
	}{
		{"name", map[string]any{"name": " Ayşe Yılmaz ", "preferred_username": "ayse@example.com"}, "Ayşe Yılmaz", "Ayşe Yılmaz"},
		{"given and family", map[string]any{"name": oidctest.Omit, "given_name": "Ayşe", "family_name": "Yılmaz"}, "Ayşe Yılmaz", "Ayşe Yılmaz"},
		{"username alone", map[string]any{"name": oidctest.Omit, "preferred_username": "ayse@example.com"}, "ayse@example.com", ""},
		{"nothing", map[string]any{"name": oidctest.Omit}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims := claimsFor(subAyse, "skymail", RoleUse)
			for k, v := range tc.claims {
				claims[k] = v
			}
			// Caller.FullName is not in the JSON; read it through a route.
			var got Caller
			probe := fiber.New()
			probe.Get("/", NewAuth("skymail", realm.URL).Authenticate, func(c fiber.Ctx) error {
				got, _ = CallerOf(c)
				return nil
			})
			if status, body := call(t, probe, "/", realm.Token(t, claims)); status != 200 {
				t.Fatalf("status %d: %s", status, body)
			}
			if got.Name != tc.want || got.FullName != tc.wantFull {
				t.Fatalf("name %q, full name %q", got.Name, got.FullName)
			}
		})
	}
}

// A token without a SkyMail role gets in with no roles: its caller is who
// they are, and the routes that need a role refuse them.
func TestAuthenticateWithoutARole(t *testing.T) {
	realm := oidctest.NewRealm(t, "e-skylab")
	status, body := call(t, app(realm.URL), "/v1/me", realm.Token(t, claimsFor(subOther, "skymail", "skynotify:access", "skymail:other")))
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	var caller Caller
	if err := json.Unmarshal([]byte(body), &caller); err != nil {
		t.Fatal(err)
	}
	if caller.Subject != subOther || caller.Roles == nil || len(caller.Roles) != 0 || !strings.Contains(body, `"roles":[]`) {
		t.Fatalf("caller %+v (%s)", caller, body)
	}
}

// Keycloak down before SkyMail read its keys: no token can be judged (503).
func TestAuthenticateWhenKeycloakIsDown(t *testing.T) {
	realm := oidctest.NewRealm(t, "e-skylab")
	realm.SetDown(true)
	status, _ := call(t, app(realm.URL), "/v1/me", realm.Token(t, claimsFor(subAyse, "skymail", RoleUse)))
	if status != 503 {
		t.Fatalf("status %d, want 503", status)
	}
}

// Keycloak down after SkyMail read its keys: tokens signed with them still
// get in (no call per request), a forged one still does not.
func TestAuthenticateWithKeycloakDownUsesTheKeysHeld(t *testing.T) {
	realm := oidctest.NewRealm(t, "e-skylab")
	a := app(realm.URL)
	if status, body := call(t, a, "/v1/me", realm.Token(t, claimsFor(subAyse, "skymail", RoleUse))); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	realm.Close()
	if status, body := call(t, a, "/v1/team", realm.Token(t, claimsFor(subAyse, "skymail", RoleUse, RoleManage))); status != 204 {
		t.Fatalf("with Keycloak down: status %d: %s", status, body)
	}
	if status, _ := call(t, a, "/v1/me", realm.Forged(t, claimsFor(subAyse, "skymail", RoleUse))); status != 401 {
		t.Fatalf("a forged token with Keycloak down: status %d", status)
	}
}
