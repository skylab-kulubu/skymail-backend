package exchangecmd

import (
	"regexp"
	"strings"
)

// localPart is a club address's part before the @ (addresses.Validate's
// rule).
var localPart = regexp.MustCompile(`^[a-z0-9]+([.-][a-z0-9]+)*$`)

// reserved are the club's function names, never a person's alias: the
// list of addresses.Reserved (a test keeps the two the same). The worker
// refuses them too, so a backend that went wrong cannot make info@ take
// postmaster@ or abuse@.
var reserved = map[string]bool{
	"info": true, "admin": true, "administrator": true, "postmaster": true, "abuse": true,
	"hostmaster": true, "webmaster": true, "noreply": true, "no-reply": true, "security": true,
	"hesap": true, "bilgi": true, "skylab": true, "duyuru": true, "yk": true, "dk": true,
	"iletisim": true, "destek": true, "privacy": true, "mail": true, "bildirim": true, "kvkk": true,
}

// ValidAlias says whether address may be an alias of a mailbox on domain:
// lower-case letters, digits, dots and hyphens (none at either end or twice
// in a row), at most 64 before the @, on domain, and not a reserved name.
func ValidAlias(address, domain string) bool {
	local, at, ok := strings.Cut(address, "@")
	return ok && domain != "" && at == domain && len(local) <= 64 && localPart.MatchString(local) && !reserved[local]
}
