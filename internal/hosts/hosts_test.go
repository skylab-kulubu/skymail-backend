package hosts_test

import (
	"testing"

	"github.com/skylab-kulubu/skymail-backend/internal/hosts"
)

func TestCanonical(t *testing.T) {
	for raw, want := range map[string]string{
		"mail.yildizskylab.com":  "mail.yildizskylab.com",
		"MAIL.YildizSkylab.com":  "mail.yildizskylab.com",
		"mail.yildizskylab.com.": "mail.yildizskylab.com",
		"mail．yildizskylab．com":  "mail.yildizskylab.com",
		"ｍａｉｌ.yildizskylab.com":  "mail.yildizskylab.com",
		"ma­il.yildizskylab.com": "mail.yildizskylab.com",
		"bücher.example":         "xn--bcher-kva.example",
		"203.0.113.7":            "203.0.113.7",
	} {
		got, ok := hosts.Canonical(raw)
		if !ok || got != want {
			t.Errorf("Canonical(%q) = %q %v, want %q", raw, got, ok, want)
		}
	}
	for _, bad := range []string{"", ".", "a b.example", "exa\u0000mple.com"} {
		if got, ok := hosts.Canonical(bad); ok {
			t.Errorf("Canonical(%q) = %q, want refused", bad, got)
		}
	}
	for host, club := range map[string]bool{"yildizskylab.com": true, "e.yildizskylab.com": true, "notyildizskylab.com": false, "yildizskylab.com.example": false} {
		if hosts.Club(host) != club {
			t.Errorf("Club(%q) != %v", host, club)
		}
	}
}
