package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	ayse  = "22222222-2222-4222-8222-222222222222"
	kagan = "11111111-1111-4111-8111-111111111111"
	gone  = "66666666-6666-4666-8666-666666666666"
	going = "77777777-7777-4777-8777-777777777777"
	plain = "88888888-8888-4888-8888-888888888888"
)

// fakeCore is Keycloak's token endpoint and core's resolve route, as
// docs/club-members.md describes them.
type fakeCore struct {
	t      *testing.T
	server *httptest.Server
	mu     sync.Mutex
	// tokens and resolves count the requests; asked are the subjects of
	// every resolve.
	tokens, resolves int
	asked            [][]string
	secrets          []string
	// refuse answers resolve with this status (and Retry-After) when set.
	refuse     int
	retryAfter string
	// short drops the last result: an answer off the contract.
	short bool
}

func newFakeCore(t *testing.T) *fakeCore {
	f := &fakeCore{t: t}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeCore) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/realms/e-skylab/protocol/openid-connect/token":
		_ = r.ParseForm()
		if r.PostForm.Get("grant_type") != "client_credentials" || r.PostForm.Get("client_id") != "skymail-service" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.tokens++
		f.secrets = append(f.secrets, r.PostForm.Get("client_secret"))
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token-" + string(rune('0'+f.tokens)), "expires_in": 300})
	case ResolvePath:
		f.resolves++
		if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer token-") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.refuse != 0 {
			if f.retryAfter != "" {
				w.Header().Set("Retry-After", f.retryAfter)
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(f.refuse)
			_, _ = io.WriteString(w, `{"code":"members_directory_unavailable"}`)
			return
		}
		var body struct{ Subs []string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Subs) == 0 || len(body.Subs) > MaxResolve {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.asked = append(f.asked, body.Subs)
		results := []map[string]any{}
		for _, sub := range body.Subs {
			switch sub {
			case ayse:
				results = append(results, map[string]any{"sub": sub, "found": true, "member": true, "yk": true, "enabled": true, "firstName": "Ayşe", "lastName": "Yılmaz"})
			case kagan:
				results = append(results, map[string]any{"sub": sub, "found": true, "member": true, "enabled": false, "firstName": " Kağan ", "lastName": "Kıvanç"})
			case going:
				results = append(results, map[string]any{"sub": sub, "found": true, "erasing": true})
			case plain:
				results = append(results, map[string]any{"sub": sub, "found": true, "enabled": true})
			default:
				results = append(results, map[string]any{"sub": sub, "found": false})
			}
		}
		if f.short {
			results = results[:len(results)-1]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeCore) counts() (tokens, resolves int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens, f.resolves
}

func (f *fakeCore) set(refuse int, retryAfter string, short bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse, f.retryAfter, f.short = refuse, retryAfter, short
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newNames(t *testing.T, f *fakeCore, c *clock, secret *string) *Names {
	t.Helper()
	names, err := FromEnv(func(key string) string {
		switch key {
		case "CORE_URL":
			return f.server.URL
		case "KEYCLOAK_SERVICE_CLIENT_SECRET":
			return *secret
		}
		return ""
	}, f.server.URL+"/realms/e-skylab", WithClock(c.now))
	if err != nil || names == nil {
		t.Fatalf("names: %v %v", names, err)
	}
	return names
}

func TestNames(t *testing.T) {
	ctx := context.Background()

	t.Run("a name for a Member or YK; none for an erased, erasing or other person", func(t *testing.T) {
		f := newFakeCore(t)
		secret := "s1"
		names := newNames(t, f, &clock{t: time.Now()}, &secret)
		// Not core's spelling of a subject: not asked (core would refuse the
		// whole question).
		got := names.Of(ctx, []string{ayse, kagan, gone, going, plain, ayse, strings.ToUpper(ayse), "x"})
		want := map[string]string{ayse: "Ayşe Yılmaz", kagan: "Kağan Kıvanç"}
		if len(got) != len(want) || got[ayse] != want[ayse] || got[kagan] != want[kagan] {
			t.Fatalf("names %q", got)
		}
		// Each person asked once.
		if len(f.asked) != 1 || len(f.asked[0]) != 5 {
			t.Fatalf("asked %q", f.asked)
		}
	})

	t.Run("kept for ten minutes, names and their absence; one token while it lives; the secret read for each token", func(t *testing.T) {
		f := newFakeCore(t)
		c := &clock{t: time.Now()}
		secret := "s1"
		names := newNames(t, f, c, &secret)
		names.Of(ctx, []string{ayse, gone})
		// A new person a minute later: core is asked about them alone, with
		// the same token.
		c.t = c.t.Add(time.Minute)
		names.Of(ctx, []string{ayse, gone, kagan})
		if tokens, resolves := f.counts(); tokens != 1 || resolves != 2 || len(f.asked[1]) != 1 || f.asked[1][0] != kagan {
			t.Fatalf("tokens %d, resolves %d, asked %q", tokens, resolves, f.asked)
		}
		c.t = c.t.Add(8 * time.Minute)
		if got := names.Of(ctx, []string{ayse, gone, kagan}); got[ayse] != "Ayşe Yılmaz" || got[kagan] != "Kağan Kıvanç" || len(got) != 2 {
			t.Fatalf("cached %q", got)
		}
		if _, resolves := f.counts(); resolves != 2 {
			t.Fatalf("resolves %d", resolves)
		}
		// Ten minutes on: asked again; the token (300 s) is gone, the
		// rotated secret is sent.
		c.t = c.t.Add(90 * time.Second)
		secret = "s2"
		names.Of(ctx, []string{ayse})
		if tokens, resolves := f.counts(); tokens != 2 || resolves != 3 || f.secrets[1] != "s2" {
			t.Fatalf("tokens %d, resolves %d, secrets %d", tokens, resolves, len(f.secrets))
		}
	})

	t.Run("more than a hundred people: asked a hundred at a time", func(t *testing.T) {
		f := newFakeCore(t)
		secret := "s1"
		names := newNames(t, f, &clock{t: time.Now()}, &secret)
		subs := []string{ayse}
		for i := 0; i < 150; i++ {
			subs = append(subs, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1))
		}
		if got := names.Of(ctx, subs); got[ayse] != "Ayşe Yılmaz" {
			t.Fatalf("names %q", got)
		}
		if len(f.asked) != 2 || len(f.asked[0]) != 100 || len(f.asked[1]) != 51 {
			t.Fatalf("batches %d", len(f.asked))
		}
	})

	t.Run("core refuses (503, 429) or answers off the contract: no names, and core is left alone for its Retry-After", func(t *testing.T) {
		f := newFakeCore(t)
		c := &clock{t: time.Now()}
		secret := "s1"
		names := newNames(t, f, c, &secret)
		f.set(http.StatusServiceUnavailable, "30", false)
		if got := names.Of(ctx, []string{ayse}); len(got) != 0 {
			t.Fatalf("names %q", got)
		}
		c.t = c.t.Add(20 * time.Second)
		names.Of(ctx, []string{ayse})
		if _, resolves := f.counts(); resolves != 1 {
			t.Fatalf("core asked %d times within its Retry-After", resolves)
		}
		f.set(http.StatusTooManyRequests, "120", false)
		c.t = c.t.Add(11 * time.Second)
		names.Of(ctx, []string{ayse})
		c.t = c.t.Add(time.Minute)
		names.Of(ctx, []string{ayse})
		if _, resolves := f.counts(); resolves != 2 {
			t.Fatalf("core asked %d times within its 429's Retry-After", resolves)
		}
		// Back, but answering one result short: nothing is believed.
		f.set(0, "", true)
		c.t = c.t.Add(2 * time.Minute)
		if got := names.Of(ctx, []string{ayse, kagan}); len(got) != 0 {
			t.Fatalf("a short answer gave %q", got)
		}
		f.set(0, "", false)
		c.t = c.t.Add(2 * time.Minute)
		if got := names.Of(ctx, []string{ayse}); got[ayse] != "Ayşe Yılmaz" {
			t.Fatalf("back: %q", got)
		}
	})

	t.Run("core not reachable: no names, at once", func(t *testing.T) {
		f := newFakeCore(t)
		secret := "s1"
		names := newNames(t, f, &clock{t: time.Now()}, &secret)
		f.server.Close()
		if got := names.Of(ctx, []string{ayse}); len(got) != 0 {
			t.Fatalf("names %q", got)
		}
	})
}

func TestFromEnv(t *testing.T) {
	env := map[string]string{}
	value := func(key string) string { return env[key] }
	if n, err := FromEnv(value, "https://e.example/realms/e-skylab"); n != nil || err != nil {
		t.Fatalf("no CORE_URL: %v %v", n, err)
	}
	env["CORE_URL"] = "http://core-backend:8080"
	if _, err := FromEnv(value, "https://e.example/realms/e-skylab"); err == nil || !strings.Contains(err.Error(), "KEYCLOAK_SERVICE_CLIENT_SECRET") {
		t.Fatalf("no secret: %v", err)
	}
	env["KEYCLOAK_SERVICE_CLIENT_SECRET"] = "x"
	env["CORE_URL"] = "core-backend:8080"
	if _, err := FromEnv(value, "https://e.example/realms/e-skylab"); err == nil || strings.Contains(err.Error(), "x") {
		t.Fatalf("a bad CORE_URL: %v", err)
	}
	env["CORE_URL"] = "http://core-backend:8080"
	if n, err := FromEnv(value, "https://e.example/realms/e-skylab"); n == nil || err != nil {
		t.Fatalf("configured: %v %v", n, err)
	}
}

// A redirect from the token endpoint or core is not followed: the secret
// and the token go to the configured address only.
func TestRedirectsAreNotFollowed(t *testing.T) {
	var mu sync.Mutex
	elsewhere := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		elsewhere++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "x", "expires_in": 300, "results": []any{}})
	}))
	t.Cleanup(other.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	env := map[string]string{"CORE_URL": redirect.URL, "KEYCLOAK_SERVICE_CLIENT_SECRET": "s1"}
	names, err := FromEnv(func(key string) string { return env[key] }, redirect.URL+"/realms/e-skylab")
	if err != nil {
		t.Fatal(err)
	}
	if got := names.Of(context.Background(), []string{ayse}); len(got) != 0 {
		t.Fatalf("names %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if elsewhere != 0 {
		t.Fatalf("the redirect was followed %d times", elsewhere)
	}
}

func TestResolveRequiresExplicitFound(t *testing.T) {
	const sub = "5f7c2a8e-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		fields string
		ok     bool
	}{
		{``, false},
		{`,"found":null`, false},
		{`,"found":true,"found":false`, false},
		{`,"Found":false`, false},
		{`,"found":true,"erasing":true,"member":true`, false},
		{`,"found":true,"erasing":true,"enabled":true`, false},
		{`,"found":false,"firstName":"bad"`, false},
		{`,"found":false,"sub":"bad"`, false},
		{`,"found":true,"erasing":false,"erasing":true`, false},
		{`,"found":false,"enabled":true`, false},
		{`,"found":true,"Found":false`, false},
		{`,"found":true,"erasing":false,"Erasing":true`, false},
		{`,"found":true,"erasing":null`, false},
		{`,"found":false,"erasing":true`, false},
		{`,"found":false`, true},
		{`,"found":true,"enabled":true,"memberSince":"2026-12-19","teams":null`, true},
		{`,"found":true,"erasing":true`, true},
		{`,"found":true,"enabled":true`, true},
	} {
		raw := `{"results":[{"sub":"` + sub + `"` + tc.fields + `}]}`
		answer, err := readResolved(strings.NewReader(raw), []string{sub})
		if (err == nil) != tc.ok || err != nil && strings.Contains(err.Error(), sub) {
			t.Fatal("unexpected member resolution")
		}
		if tc.ok && (len(answer) != 1 || answer[0].Found != strings.Contains(tc.fields, `"found":true`) || answer[0].Erasing != strings.Contains(tc.fields, `"erasing":true`)) {
			t.Fatal("lost member status")
		}
		if _, err := readResolved(strings.NewReader(raw+" {}"), []string{sub}); err == nil {
			t.Fatal("trailing data accepted")
		}
	}
}
