package core

import (
	"context"
	"testing"
	"time"
)

// A name is kept NamesTTL and no longer: past it, it leaves memory at the
// next list whether or not that list names the person. Forget drops a
// person at once (their account is being erased); the next list asks core
// again.
func TestNamesExpireAndForget(t *testing.T) {
	ctx := context.Background()
	f := newFakeCore(t)
	c := &clock{t: time.Now()}
	secret := "s1"
	names := newNames(t, f, c, &secret)

	names.Of(ctx, []string{ayse, kagan})
	kept := func() map[string]bool {
		names.mu.Lock()
		defer names.mu.Unlock()
		out := map[string]bool{}
		for sub := range names.kept {
			out[sub] = true
		}
		return out
	}
	if k := kept(); !k[ayse] || !k[kagan] {
		t.Fatalf("not kept: %v", k)
	}

	names.Forget(kagan)
	if k := kept(); k[kagan] || !k[ayse] {
		t.Fatalf("after Forget: %v", k)
	}
	if got := names.Of(ctx, []string{kagan}); got[kagan] != "Kağan Kıvanç" {
		t.Fatalf("asked again: %q", got)
	}
	if _, resolves := f.counts(); resolves != 2 {
		t.Fatalf("core asked %d times, want 2 (the forgotten person again)", resolves)
	}

	// Past NamesTTL a list of someone else drops both.
	c.t = c.t.Add(NamesTTL + time.Second)
	names.Of(ctx, []string{plain})
	if k := kept(); k[ayse] || k[kagan] || !k[plain] {
		t.Fatalf("expired names kept: %v", k)
	}

	var none *Names
	none.Forget(ayse)
}
