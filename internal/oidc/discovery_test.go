package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// discoveryRealm answers the discovery document with issuer, or status when
// set; asked counts the requests.
type discoveryRealm struct {
	server *httptest.Server
	mu     sync.Mutex
	issuer string
	status int
	asked  int
}

func newDiscoveryRealm(t *testing.T) *discoveryRealm {
	t.Helper()
	d := &discoveryRealm{}
	d.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != testRealm+"/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		d.mu.Lock()
		d.asked++
		status, issuer := d.status, d.issuer
		d.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer})
	}))
	t.Cleanup(d.server.Close)
	d.issuer = d.server.URL + testRealm
	return d
}

func (d *discoveryRealm) set(status int, issuer string) {
	d.mu.Lock()
	d.status, d.issuer = status, issuer
	d.mu.Unlock()
}

func (d *discoveryRealm) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.asked
}

func quickCheck(issuer string) *IssuerCheck {
	c := NewIssuerCheck(Config{Issuer: issuer})
	c.wait = func(int) time.Duration { return time.Millisecond }
	return c
}

func TestIssuerCheckMatches(t *testing.T) {
	d := newDiscoveryRealm(t)
	c := quickCheck(d.server.URL + testRealm + "/")
	var heard []error
	c.Run(context.Background(), func(err error) { heard = append(heard, err) })
	if c.Err() != nil || len(heard) != 0 || d.count() != 1 {
		t.Fatalf("err %v, heard %v, asked %d", c.Err(), heard, d.count())
	}
}

// The realm names another issuer (another host, scheme, realm or a trailing
// slash): a configuration error, reported and kept until it matches again.
func TestIssuerCheckMismatch(t *testing.T) {
	d := newDiscoveryRealm(t)
	configured := d.server.URL + testRealm
	for _, published := range []string{
		"https://e.yildizskylab.com/realms/e-skylab",
		strings.Replace(configured, "http://", "https://", 1),
		configured + "/",
		d.server.URL + "/realms/e-skylab-sandbox",
	} {
		t.Run(published, func(t *testing.T) {
			d.set(0, published)
			c := quickCheck(configured)
			var heard []error
			c.Run(context.Background(), func(err error) { heard = append(heard, err) })
			if !errors.Is(c.Err(), ErrIssuerMismatch) || len(heard) != 1 || !errors.Is(heard[0], ErrIssuerMismatch) {
				t.Fatalf("err %v, heard %v", c.Err(), heard)
			}
			if !strings.Contains(c.Err().Error(), published) || !strings.Contains(c.Err().Error(), configured) {
				t.Fatalf("the error names neither issuer: %v", c.Err())
			}
		})
	}
	// Fixed (Keycloak's hostname set back): a new check clears it.
	d.set(0, configured)
	c := quickCheck(configured)
	d.set(0, "https://other/realms/x")
	_ = c.Check(context.Background())
	d.set(0, configured)
	if err := c.Check(context.Background()); err != nil || c.Err() != nil {
		t.Fatalf("after the fix: %v, %v", err, c.Err())
	}
}

// A realm down at start blocks nothing: Err stays nil (ready) while Run asks
// again, and the answer once it is up decides.
func TestIssuerCheckRetriesWhileTheRealmIsDown(t *testing.T) {
	d := newDiscoveryRealm(t)
	configured := d.issuer
	d.set(http.StatusBadGateway, configured)
	c := quickCheck(configured)
	var mu sync.Mutex
	var heard []error
	done := make(chan struct{})
	go func() {
		c.Run(context.Background(), func(err error) {
			mu.Lock()
			heard = append(heard, err)
			mu.Unlock()
		})
		close(done)
	}()
	for d.count() < 3 {
		time.Sleep(time.Millisecond)
	}
	if c.Err() != nil {
		t.Fatalf("not ready while the realm is down: %v", c.Err())
	}
	d.set(0, "https://other.example/realms/e-skylab")
	<-done
	mu.Lock()
	defer mu.Unlock()
	if !errors.Is(c.Err(), ErrIssuerMismatch) || len(heard) < 3 || errors.Is(heard[0], ErrIssuerMismatch) {
		t.Fatalf("err %v, heard %v", c.Err(), heard)
	}
}

// Unreadable answers are retried, never taken as a mismatch.
func TestIssuerCheckUnreadableAnswers(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"html":      func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"no issuer": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"jwks_uri":"x"}`)) },
		"404":       http.NotFound,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)
			c := quickCheck(server.URL + testRealm)
			if err := c.Check(context.Background()); err == nil || errors.Is(err, ErrIssuerMismatch) || c.Err() != nil {
				t.Fatalf("err %v, kept %v", err, c.Err())
			}
		})
	}
}

// Run ends with its context while the realm is down.
func TestIssuerCheckStopsWithItsContext(t *testing.T) {
	d := newDiscoveryRealm(t)
	c := NewIssuerCheck(Config{Issuer: d.issuer})
	d.set(http.StatusServiceUnavailable, d.issuer)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Run(ctx, nil)
		close(done)
	}()
	for d.count() < 1 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not end with its context")
	}
	if c.Err() != nil {
		t.Fatalf("err %v", c.Err())
	}
}

func TestIssuerBackoff(t *testing.T) {
	for attempt, want := range map[int]time.Duration{0: time.Second, 1: 2 * time.Second, 5: 32 * time.Second, 6: time.Minute, 50: time.Minute} {
		if got := issuerBackoff(attempt); got != want {
			t.Fatalf("attempt %d: %s, want %s", attempt, got, want)
		}
	}
	if (*IssuerCheck)(nil).Err() != nil {
		t.Fatal("a nil check is no error")
	}
}
