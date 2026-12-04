package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSearch is Keycloak's token endpoint and core's GET /v1/members, as
// docs/club-members.md describes it: answer is what it sends back.
type fakeSearch struct {
	mu         sync.Mutex
	server     *httptest.Server
	status     int
	retryAfter string
	answer     string
	asked      []string
}

func newFakeSearch(t *testing.T) *fakeSearch {
	f := &fakeSearch{status: http.StatusOK}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/realms/e-skylab/protocol/openid-connect/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token-1", "expires_in": 300})
		case SearchPath:
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer token-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.asked = append(f.asked, r.URL.RawQuery)
			if f.retryAfter != "" {
				w.Header().Set("Retry-After", f.retryAfter)
			}
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, f.answer)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeSearch) client(t *testing.T) *Client {
	t.Helper()
	names, err := FromEnv(func(key string) string {
		switch key {
		case "CORE_URL":
			return f.server.URL
		case "KEYCLOAK_SERVICE_CLIENT_SECRET":
			return "secret"
		}
		return ""
	}, f.server.URL+"/realms/e-skylab")
	if err != nil || names == nil {
		t.Fatalf("names: %v %v", names, err)
	}
	return names.Client()
}

// The search goes to core with the service account's token, q and limit in
// the query (encoded), and comes back as core's rows; nothing is kept.
func TestSearch(t *testing.T) {
	f := newFakeSearch(t)
	f.answer = `{"members":[{"sub":"` + kagan + `","firstName":"Kağan","lastName":"Kıvanç","yk":true,"schoolEmail":"k***@std.yildiz.edu.tr"},` +
		`{"sub":"` + ayse + `","firstName":"Ayşe","lastName":"Işık","yk":false}]}`
	c := f.client(t)
	got, err := c.Search(context.Background(), "Kağan & co", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (Found{Sub: kagan, FirstName: "Kağan", LastName: "Kıvanç", YK: true, SchoolEmail: "k***@std.yildiz.edu.tr"}) || got[1].SchoolEmail != "" || got[1].Sub != ayse || got[1].YK {
		t.Fatalf("%+v", got)
	}
	if len(f.asked) != 1 || f.asked[0] != "limit=5&q=Ka%C4%9Fan+%26+co" {
		t.Fatalf("asked %v", f.asked)
	}
	if _, err := c.Search(context.Background(), "Kağan", 5); err != nil {
		t.Fatal(err)
	}
	if len(f.asked) != 2 {
		t.Fatalf("a search was answered from memory: %v", f.asked)
	}
}

// Anything but core's contract is no answer, and the error carries neither
// the search nor a person: a refusal keeps its status, code and
// Retry-After.
func TestSearchFailures(t *testing.T) {
	f := newFakeSearch(t)
	c := f.client(t)
	for _, limit := range []int{0, MaxSearch + 1} {
		if _, err := c.Search(context.Background(), "Kağan", limit); err == nil {
			t.Fatalf("limit %d asked", limit)
		}
	}
	if len(f.asked) != 0 {
		t.Fatalf("a bad limit reached core: %v", f.asked)
	}

	f.status, f.retryAfter, f.answer = http.StatusTooManyRequests, "12", `{"code":"members_rate_limited"}`
	_, err := c.Search(context.Background(), "Kağan", 5)
	var refused *StatusError
	if !errors.As(err, &refused) || refused.Status != 429 || refused.Code != "members_rate_limited" || refused.RetryAfter != 12*time.Second {
		t.Fatalf("429: %v", err)
	}
	f.retryAfter = ""
	for name, c2 := range map[string]struct {
		status int
		answer string
	}{
		"not json":                  {200, `members`},
		"no members":                {200, `{}`},
		"not a subject":             {200, `{"members":[{"sub":"Kagan","firstName":"K","lastName":"K"}]}`},
		"more than asked":           {200, `{"members":[{"sub":"` + kagan + `"},{"sub":"` + ayse + `"},{"sub":"` + gone + `"}]}`},
		"school e-mail in full":     {200, `{"members":[{"sub":"` + kagan + `","firstName":"K","lastName":"K","schoolEmail":"kagan@std.yildiz.edu.tr"}]}`},
		"school e-mail half masked": {200, `{"members":[{"sub":"` + kagan + `","firstName":"K","lastName":"K","schoolEmail":"ka***@std.yildiz.edu.tr"}]}`},
		"free text code":            {503, `{"code":"Kağan is down"}`},
	} {
		f.status, f.answer = c2.status, c2.answer
		_, err := c.Search(context.Background(), "Kağan", 2)
		if err == nil {
			t.Fatalf("%s: answered", name)
		}
		for _, leak := range []string{"Kağan", kagan, "kagan@"} {
			if strings.Contains(err.Error(), leak) {
				t.Fatalf("%s: the error carries %q: %v", name, leak, err)
			}
		}
	}
}
