package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
)

// The choice of new mail notices (ticket 19): one's own, with an active
// address and no role; daily until chosen otherwise.
func TestNotificationPreference(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c, store := fullApp(t, func() time.Time { return now })
	const path = "/v1/me/notification-preference"
	if status, body := c.do("GET", path, subPlain, ""); status != 403 || !strings.Contains(body, "mail.no_active_address") {
		t.Fatalf("no address: %d %s", status, body)
	}
	if status, body := c.do("PUT", path, subPlain, `{"mode": "off"}`); status != 403 || !strings.Contains(body, "mail.no_active_address") {
		t.Fatalf("no address, put: %d %s", status, body)
	}
	ctx := context.Background()
	member := addresses.Membership{Found: true, Member: true, Enabled: true}
	if _, err := store.AssignMember(ctx, subYK, "duz.uye@yildizskylab.com", subPlain, member, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmMember(ctx, subYK, "duz.uye@yildizskylab.com", subPlain, member, now); err != nil {
		t.Fatal(err)
	}
	if status, body := c.do("GET", path, subPlain, ""); status != 200 || body != `{"mode":"daily"}` {
		t.Fatalf("default: %d %s", status, body)
	}
	if status, body := c.do("PUT", path, subPlain, `{"mode": "instant"}`); status != 200 ||
		body != `{"mode":"instant","updated_at":"2026-12-04T10:00:00Z"}` {
		t.Fatalf("instant: %d %s", status, body)
	}
	if status, body := c.do("GET", path, subPlain, ""); status != 200 || !strings.Contains(body, `"mode":"instant"`) {
		t.Fatalf("kept: %d %s", status, body)
	}
	for _, bad := range []string{`{"mode": "weekly"}`, `{"mode": ""}`, `{}`, `{"mode": "off", "x": 1}`, `{"mode": "off"} {}`, `not json`} {
		if status, body := c.do("PUT", path, subPlain, bad); status != 400 || !strings.Contains(body, "notification_preference.bad_request") {
			t.Fatalf("%s: %d %s", bad, status, body)
		}
	}
	// Another person's is theirs: the same route answers the caller's own.
	if status, body := c.do("GET", path, subYK, ""); status != 403 {
		t.Fatalf("YK without an address: %d %s", status, body)
	}
}
