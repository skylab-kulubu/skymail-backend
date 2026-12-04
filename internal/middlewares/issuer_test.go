package middlewares

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/oidc"
	"github.com/skylab-kulubu/skymail-backend/internal/oidc/oidctest"
)

// syncBuffer is a log sink the check's goroutine and the test share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A realm publishing another issuer closes readiness's gate and writes one
// error line naming both issuers; its own issuer keeps the gate open.
func TestStartIssuerCheck(t *testing.T) {
	var logs syncBuffer
	previous := log.Logger
	log.Logger = zerolog.New(&logs)
	t.Cleanup(func() { log.Logger = previous })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	realm := oidctest.NewRealm(t, "e-skylab")
	matching := StartIssuerCheck(ctx, realm.URL+"/")
	time.Sleep(200 * time.Millisecond)
	if matching() != nil || logs.String() != "" {
		t.Fatalf("matching issuer: %v (%s)", matching(), logs.String())
	}

	other := oidctest.NewRealm(t, "e-skylab")
	other.PublishIssuer("https://e.yildizskylab.com/realms/e-skylab")
	gate := StartIssuerCheck(ctx, other.URL)
	if !waitFor(func() bool { return gate() != nil }, 5*time.Second) {
		t.Fatal("the gate stayed open with another issuer published")
	}
	if !errors.Is(gate(), oidc.ErrIssuerMismatch) {
		t.Fatalf("gate %v", gate())
	}
	line := logs.String()
	if strings.Count(line, IssuerMismatchEvent) != 1 || !strings.Contains(line, `"level":"error"`) ||
		!strings.Contains(line, other.URL) || !strings.Contains(line, "https://e.yildizskylab.com/realms/e-skylab") {
		t.Fatalf("log %s", line)
	}
}

// waitFor polls cond until it holds or within passes.
func waitFor(cond func() bool, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}
