package middlewares

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
)

// token is an unsigned JWT: the fake Keycloak below accepts it, as the real
// one accepts a token it signed.
func token(t *testing.T, claims map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	return enc(map[string]string{"alg": "none", "typ": "JWT"}) + "." + enc(claims) + "."
}

func claimsFor(sub string, aud any, roles ...string) map[string]any {
	r := make([]any, len(roles))
	for i, role := range roles {
		r[i] = role
	}
	return map[string]any{"sub": sub, "aud": aud, "azp": "skymail", "resource_access": map[string]any{"skymail": map[string]any{"roles": r}}}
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

// keycloak answers userinfo for tokens whose sub is in live, 401 otherwise.
func keycloak(t *testing.T, live map[string]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/realms/e-skylab/protocol/openid-connect/userinfo" {
			http.NotFound(w, r)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		var claims struct{ Sub string }
		if len(parts) == 3 {
			raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
			_ = json.Unmarshal(raw, &claims)
		}
		name, ok := live[claims.Sub]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"sub": claims.Sub, "name": name})
	}))
	t.Cleanup(server.Close)
	return server
}

func app(realm string) *fiber.App {
	a := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		var appErr *apperrors.AppError
		if errors.As(err, &appErr) {
			return apperrors.WriteProblem(c, appErr.Status, appErr)
		}
		return fiber.DefaultErrorHandler(c, err)
	}})
	auth := NewAuth("skymail", realm+"/realms/e-skylab")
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
	resp, err := a.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestAuthenticate(t *testing.T) {
	kc := keycloak(t, map[string]string{"ayse": "Ayşe Yılmaz", "dk": "DK Üyesi", "other": "Başka"})
	a := app(kc.URL)

	cases := []struct {
		name   string
		bearer string
		path   string
		status int
	}{
		{"no token", "", "/v1/me", 401},
		{"not a bearer Keycloak accepts", token(t, claimsFor("gone", "skymail", RoleUse)), "/v1/me", 401},
		{"issued for another client", token(t, claimsFor("ayse", "skynotify", RoleUse)), "/v1/me", 401},
		{"no aud at all", token(t, claimsFor("ayse", nil, RoleUse)), "/v1/me", 401},
		{"another client's token", token(t, withAzp(claimsFor("ayse", "skymail", RoleUse, RoleManage), "sky-app")), "/v1/me", 401},
		{"no azp at all", token(t, withAzp(claimsFor("ayse", "skymail", RoleUse, RoleManage), nil)), "/v1/me", 401},
		{"SkyMail's own client", token(t, withAzp(claimsFor("ayse", "skymail", RoleUse), "skymail")), "/v1/me", 200},
		// No SkyMail role gets in (any Member may have a club address,
		// ticket 35) and no further than the routes that need none.
		{"no SkyMail role", token(t, claimsFor("other", "skymail", "skynotify:access")), "/v1/me", 200},
		{"no SkyMail role, a route that needs one", token(t, claimsFor("other", "skymail", "skynotify:access")), "/v1/team", 403},
		{"no roles at all", token(t, claimsFor("other", "skymail")), "/v1/team", 403},
		{"a YK member", token(t, claimsFor("ayse", []any{"account", "skymail"}, RoleUse, RoleManage)), "/v1/me", 200},
		{"YK reaches the team inbox", token(t, claimsFor("ayse", "skymail", RoleUse, RoleManage)), "/v1/team", 204},
		{"use alone does not", token(t, claimsFor("ayse", "skymail", RoleUse)), "/v1/team", 403},
		{"DK reads it", token(t, claimsFor("dk", "skymail", RoleRead)), "/v1/team", 204},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := call(t, a, tc.path, tc.bearer)
			if status != tc.status {
				t.Fatalf("status %d, want %d: %s", status, tc.status, body)
			}
		})
	}
}

func TestAuthenticateKeepsTheCaller(t *testing.T) {
	kc := keycloak(t, map[string]string{"ayse": "Ayşe Yılmaz"})
	status, body := call(t, app(kc.URL), "/v1/me", token(t, claimsFor("ayse", "skymail", RoleManage, "skynotify:access", RoleUse)))
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	var caller Caller
	if err := json.Unmarshal([]byte(body), &caller); err != nil {
		t.Fatal(err)
	}
	if caller.Subject != "ayse" || caller.Name != "Ayşe Yılmaz" || strings.Join(caller.Roles, ",") != "skymail:use,skymail:manage" {
		t.Fatalf("caller %+v", caller)
	}
}

// A token without a SkyMail role gets in with no roles: its caller is who
// they are, and the routes that need a role refuse them.
func TestAuthenticateWithoutARole(t *testing.T) {
	kc := keycloak(t, map[string]string{"uye": "Bir Üye"})
	status, body := call(t, app(kc.URL), "/v1/me", token(t, claimsFor("uye", "skymail", "skynotify:access", "skymail:other")))
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	var caller Caller
	if err := json.Unmarshal([]byte(body), &caller); err != nil {
		t.Fatal(err)
	}
	if caller.Subject != "uye" || caller.Roles == nil || len(caller.Roles) != 0 || !strings.Contains(body, `"roles":[]`) {
		t.Fatalf("caller %+v (%s)", caller, body)
	}
}

// A token whose sub is not the one userinfo answered for is refused: the
// claims read afterwards must be the accepted token's.
func TestAuthenticateRefusesASubjectUserinfoDidNotAnswerFor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"sub": "someone-else", "name": "Başka"})
	}))
	t.Cleanup(server.Close)
	status, body := call(t, app(server.URL), "/v1/me", token(t, claimsFor("ayse", "skymail", RoleUse)))
	if status != 401 {
		t.Fatalf("status %d, want 401: %s", status, body)
	}
}

func TestAuthenticateWhenKeycloakIsDown(t *testing.T) {
	kc := keycloak(t, nil)
	url := kc.URL
	kc.Close()
	status, _ := call(t, app(url), "/v1/me", token(t, claimsFor("ayse", "skymail", RoleUse)))
	if status != 503 {
		t.Fatalf("status %d, want 503", status)
	}
}
