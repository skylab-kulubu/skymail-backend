package clubemail_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeKeycloak is Keycloak's token endpoint and the sky-club-email API as
// e-skylab-keycloak docs/sky-club-email-api.md describes them, on the
// realm e-skylab: the Club e-mails of the accounts, the five-slot ownership
// check reduced to other accounts' Club e-mails (taken), the conditional
// deletion and the keyset list.
type fakeKeycloak struct {
	server *httptest.Server
	mu     sync.Mutex
	// values are each account's Club e-mails.
	values map[string][]string
	// taken are addresses on other slots of some account (a personal
	// e-mail, say): a write of them is 409 address_taken.
	taken map[string]bool
	// next answers the next API requests with these first: "409
	// address_taken", "429 rate_limited 30" (status, code, Retry-After);
	// "lost" carries the request out and answers 502, as an answer lost on
	// the way back.
	next []string
	// requests are the API requests, "PUT sub", "PUT sub check", "DELETE
	// sub", "GET after".
	requests []string
	// tokens counts the tokens given.
	tokens int
	// before runs before a request of its method is answered, outside
	// the lock (a transition in SkyMail while Keycloak answers).
	before map[string]func()
}

const apiPrefix = "/realms/e-skylab/sky-club-email/v1/users"

func newFakeKeycloak(t *testing.T) *fakeKeycloak {
	f := &fakeKeycloak{values: map[string][]string{}, taken: map[string]bool{}, before: map[string]func(){}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeKeycloak) realmURL() string { return f.server.URL + "/realms/e-skylab" }

func problem(w http.ResponseWriter, status int, code, retryAfter string) {
	w.Header().Set("Content-Type", "application/problem+json")
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "tag:yildizskylab.com,2026:sky-club-email:" + code, "code": code, "status": status})
}

func (f *fakeKeycloak) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/realms/e-skylab/protocol/openid-connect/token" {
		_ = r.ParseForm()
		if r.PostForm.Get("grant_type") != "client_credentials" || r.PostForm.Get("client_id") != "skymail-service" || r.PostForm.Get("client_secret") != "s1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.tokens++
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "service-token", "expires_in": 300})
		return
	}
	if !strings.HasPrefix(r.URL.Path, apiPrefix) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Header.Get("Authorization") != "Bearer service-token" {
		problem(w, 401, "invalid_token", "")
		return
	}
	if hook := f.hook(r.Method); hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	sub := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, apiPrefix), "/")
	switch r.Method {
	case http.MethodPut:
		line := "PUT " + sub
		if r.URL.Query().Get("check") == "true" {
			line += " check"
		}
		f.requests = append(f.requests, line)
	case http.MethodDelete:
		f.requests = append(f.requests, "DELETE "+sub)
	case http.MethodGet:
		f.requests = append(f.requests, "GET "+r.URL.Query().Get("after"))
	}
	lost := false
	if len(f.next) > 0 && f.next[0] == "lost" {
		f.next, lost = f.next[1:], true
	}
	if len(f.next) > 0 && !lost {
		answer := f.next[0]
		f.next = f.next[1:]
		parts := strings.Fields(answer)
		status, _ := strconv.Atoi(parts[0])
		code, retry := "", ""
		if len(parts) > 1 {
			code = parts[1]
		}
		if len(parts) > 2 {
			retry = parts[2]
		}
		if code == "" {
			w.WriteHeader(status)
			return
		}
		problem(w, status, code, retry)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || body["address"] == "" {
			problem(w, 400, "invalid_request", "")
			return
		}
		address := strings.ToLower(body["address"])
		if f.taken[address] {
			problem(w, 409, "address_taken", "")
			return
		}
		for other, values := range f.values {
			if other != sub && slices.Contains(values, address) {
				problem(w, 409, "address_taken", "")
				return
			}
		}
		if r.URL.Query().Get("check") != "true" {
			f.values[sub] = []string{address}
		}
		if lost {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		address := strings.ToLower(r.URL.Query().Get("address"))
		values := f.values[sub]
		switch {
		case len(values) == 0:
		case len(values) == 1 && values[0] == address:
			delete(f.values, sub)
		default:
			problem(w, 409, "club_email_changed", "")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		after := r.URL.Query().Get("after")
		max, err := strconv.Atoi(r.URL.Query().Get("max"))
		if err != nil || max < 1 || max > 500 {
			problem(w, 400, "invalid_request", "")
			return
		}
		subs := make([]string, 0, len(f.values))
		for s := range f.values {
			if s > after {
				subs = append(subs, s)
			}
		}
		slices.Sort(subs)
		page := []map[string]string{}
		for _, s := range subs[:min(max, len(subs))] {
			for _, v := range f.values[s] {
				page = append(page, map[string]string{"sub": s, "address": v})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeKeycloak) hook(method string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.before[method]
}

func (f *fakeKeycloak) onNext(method string, do func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before[method] = func() {
		f.mu.Lock()
		delete(f.before, method)
		f.mu.Unlock()
		do()
	}
}

func (f *fakeKeycloak) answer(next ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = append(f.next, next...)
}

func (f *fakeKeycloak) set(sub string, values ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(values) == 0 {
		delete(f.values, sub)
		return
	}
	f.values[sub] = values
}

func (f *fakeKeycloak) valuesOf(sub string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.values[sub])
}

// took are the API requests since the last call.
func (f *fakeKeycloak) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.requests
	f.requests = nil
	return out
}
