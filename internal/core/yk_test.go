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
)

// fakeYK is Keycloak's token endpoint and core's GET /v1/members/yk:
// pages answers by the after it is asked with.
type fakeYK struct {
	mu     sync.Mutex
	server *httptest.Server
	status int
	pages  map[string]string
	asked  []string
}

func newFakeYK(t *testing.T) *fakeYK {
	f := &fakeYK{status: http.StatusOK, pages: map[string]string{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/realms/e-skylab/protocol/openid-connect/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token-1", "expires_in": 300})
		case YKPath:
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer token-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.asked = append(f.asked, r.URL.RawQuery)
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, f.pages[r.URL.Query().Get("after")])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeYK) client(t *testing.T) *Client {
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

// Every page is read, after the last one's next, with the service
// account's token; nothing is kept.
func TestYK(t *testing.T) {
	f := newFakeYK(t)
	first, second := ayse, kagan
	if first > second {
		first, second = second, first
	}
	f.pages[""] = `{"members":[{"sub":"` + first + `","firstName":"Bir","lastName":"İnci","enabled":true}],"next":"` + first + `"}`
	f.pages[first] = `{"members":[{"sub":"` + second + `","firstName":"İki","lastName":"Kapalı","enabled":false}],"next":null}`
	c := f.client(t)
	got, err := c.YK(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (YKMember{Sub: first, FirstName: "Bir", LastName: "İnci", Enabled: true}) || got[1].Sub != second || got[1].Enabled {
		t.Fatalf("%+v", got)
	}
	if len(f.asked) != 2 || f.asked[0] != "limit=200" || f.asked[1] != "after="+first+"&limit=200" {
		t.Fatalf("asked %v", f.asked)
	}
	if _, err := c.YK(context.Background()); err != nil || len(f.asked) != 4 {
		t.Fatalf("answered from memory: %v %v", err, f.asked)
	}
}

// Anything but core's contract is no answer, and the error names nobody.
func TestYKFailures(t *testing.T) {
	first, second := ayse, kagan
	if first > second {
		first, second = second, first
	}
	for name, pages := range map[string]map[string]string{
		"not json":      {"": `members`},
		"no members":    {"": `{}`},
		"not a subject": {"": `{"members":[{"sub":"Kagan","firstName":"K","lastName":"K"}],"next":null}`},
		"out of order":  {"": `{"members":[{"sub":"` + second + `"},{"sub":"` + first + `"}],"next":null}`},
		"bad next":      {"": `{"members":[{"sub":"` + first + `"}],"next":"Kagan"}`},
		"next behind":   {"": `{"members":[{"sub":"` + second + `"}],"next":"` + first + `"}`},
		"endless":       {"": `{"members":[],"next":"` + first + `"}`, first: `{"members":[],"next":"` + first + `"}`},
	} {
		f := newFakeYK(t)
		f.pages = pages
		_, err := f.client(t).YK(context.Background())
		if err == nil {
			t.Fatalf("%s: answered", name)
		}
		for _, leak := range []string{"Kagan", first, second} {
			if strings.Contains(err.Error(), leak) {
				t.Fatalf("%s: the error carries %q: %v", name, leak, err)
			}
		}
	}
	f := newFakeYK(t)
	f.status = http.StatusServiceUnavailable
	f.pages[""] = `{"code":"members_directory_unavailable"}`
	_, err := f.client(t).YK(context.Background())
	var refused *StatusError
	if !errors.As(err, &refused) || refused.Status != 503 || refused.Code != "members_directory_unavailable" {
		t.Fatalf("503: %v", err)
	}
}
