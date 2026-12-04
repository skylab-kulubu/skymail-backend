// Package hosts compares host names as DNS reads them: a message can spell
// SkyMail's or the club's own host many ways (a trailing dot, a full-width
// dot or letters, a soft hyphen), and each must be caught.
package hosts

import (
	"strings"

	"golang.org/x/net/idna"
)

// ClubDomain is the club's domain: its hosts are SkyMail's neighbours.
const ClubDomain = "yildizskylab.com"

// Canonical is host as a lookup reaches it: UTS 46 mapped to ASCII
// (full-width forms folded, soft hyphens dropped, upper case lowered), the
// trailing dot gone. ok is false when it is not a host name; whatever
// carries it is dropped.
func Canonical(host string) (string, bool) {
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", false
	}
	ascii = strings.TrimRight(strings.ToLower(ascii), ".")
	if ascii == "" {
		return "", false
	}
	return ascii, true
}

// Club says whether a canonical host is the club's domain or one of its
// hosts.
func Club(canonical string) bool {
	return canonical == ClubDomain || strings.HasSuffix(canonical, "."+ClubDomain)
}
