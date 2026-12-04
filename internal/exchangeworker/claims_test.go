package exchangeworker_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
)

// TestAPIClaims reads a command's record from a stand-in of SkyMail's API
// with a client-credentials token from a stand-in of Keycloak.
func TestAPIClaims(t *testing.T) {
	id := uuid.MustParse("0193a1b2-0000-7000-8000-0000000000a1")
	var tokens, asked atomic.Int32
	keycloak := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.URL.Path != "/realms/e-skylab/protocol/openid-connect/token" || r.Form.Get("grant_type") != "client_credentials" ||
			r.Form.Get("client_id") != "skymail-exchange-worker" || r.Form.Get("client_secret") != "s3cret" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		n := tokens.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token-" + string(rune('0'+n)), "expires_in": 300})
	}))
	t.Cleanup(keycloak.Close)
	answer := http.StatusOK
	body := `{"id":"0193a1b2-0000-7000-8000-0000000000a1","operation":"add","address":"kagan.kivanc@yildizskylab.com","version":3,"state":"published"}`
	skymail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/v1/exchange-commands/"+id.String() || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer token-") {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		w.WriteHeader(answer)
		if answer == http.StatusOK {
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(skymail.Close)

	api, err := exchangeworker.APIFromEnv(func(name string) string {
		return map[string]string{
			exchangeworker.APIURLEnv:       skymail.URL + "/",
			exchangeworker.RealmURLEnv:     keycloak.URL + "/realms/e-skylab",
			exchangeworker.ClientSecretEnv: "s3cret",
		}[name]
	})
	if err != nil {
		t.Fatal(err)
	}
	claims := exchangeworker.NewAPIClaims(api, time.Now)
	ctx := context.Background()

	c, err := claims.Claim(ctx, id)
	if err != nil || c != (exchangecmd.Claim{ID: id, Operation: exchangecmd.OperationAdd, Address: "kagan.kivanc@yildizskylab.com", Version: 3}) {
		t.Fatalf("%v %v", c, err)
	}
	// The token is kept.
	if _, err := claims.Claim(ctx, id); err != nil || tokens.Load() != 1 {
		t.Fatalf("%d tokens, %v", tokens.Load(), err)
	}

	class := func(err error) string {
		var op *exchangeworker.OpError
		if !errors.As(err, &op) || op.Permanent {
			t.Fatalf("not a transient OpError: %v", err)
		}
		return op.Class
	}
	for status, want := range map[int]string{
		http.StatusForbidden:          exchangeworker.ClassAPIForbidden,
		http.StatusTooManyRequests:    exchangeworker.ClassAPIUnavailable,
		http.StatusServiceUnavailable: exchangeworker.ClassAPIUnavailable,
		http.StatusTeapot:             exchangeworker.ClassProtocol,
	} {
		answer = status
		if _, err := claims.Claim(ctx, id); class(err) != want {
			t.Fatalf("%d: %v", status, err)
		}
	}
	answer = http.StatusGone
	if _, err := claims.Claim(ctx, id); !errors.Is(err, exchangeworker.ErrClaimGone) {
		t.Fatal(err)
	}
	answer = http.StatusNotFound
	if _, err := claims.Claim(ctx, id); !errors.Is(err, exchangeworker.ErrClaimUnknown) {
		t.Fatal(err)
	}
	// 401: the token is dropped, the next call asks Keycloak again.
	answer = http.StatusUnauthorized
	if _, err := claims.Claim(ctx, id); class(err) != exchangeworker.ClassAPIUnauthorized {
		t.Fatal(err)
	}
	answer = http.StatusOK
	if _, err := claims.Claim(ctx, id); err != nil || tokens.Load() != 2 {
		t.Fatalf("%d tokens, %v", tokens.Load(), err)
	}
	// A record of another command, or one that does not read: not trusted.
	for _, bad := range []string{
		`{"id":"0193a1b2-0000-7000-8000-0000000000a2","operation":"add","address":"a@yildizskylab.com","version":3}`,
		`{"id":"0193a1b2-0000-7000-8000-0000000000a1","operation":"rename","address":"a@yildizskylab.com","version":3}`,
		`{"id":"0193a1b2-0000-7000-8000-0000000000a1","operation":"add","address":"a@yildizskylab.com","version":0}`,
		`not json`,
	} {
		body = bad
		if _, err := claims.Claim(ctx, id); class(err) != exchangeworker.ClassProtocol {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	// Keycloak refuses the secret: no request reaches SkyMail.
	wrong, _ := exchangeworker.APIFromEnv(func(name string) string {
		return map[string]string{
			exchangeworker.APIURLEnv:       skymail.URL,
			exchangeworker.RealmURLEnv:     keycloak.URL + "/realms/e-skylab",
			exchangeworker.ClientSecretEnv: "wrong",
		}[name]
	})
	before := asked.Load()
	if _, err := exchangeworker.NewAPIClaims(wrong, time.Now).Claim(ctx, id); class(err) != exchangeworker.ClassAPIUnauthorized || asked.Load() != before {
		t.Fatalf("%v, asked %d", err, asked.Load()-before)
	}
}
