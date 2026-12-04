package exchangecmd

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// The variables of the command key (hub ticket 42: an OpenBao reference both
// the backend and the worker point at).
const (
	// KeyEnv is the key: 32 random bytes, base64.
	KeyEnv = "SKYMAIL_EXCHANGE_COMMAND_KEY"
	// PreviousKeyEnv is the key before the last rotation; the worker tries
	// it too, so commands sealed before the rotation still open.
	PreviousKeyEnv = "SKYMAIL_EXCHANGE_COMMAND_KEY_PREVIOUS"
)

// keySize is AES-256's.
const keySize = 32

// nonceSize is GCM's standard nonce.
const nonceSize = 12

// Key is the command key. It never prints.
type Key struct {
	raw []byte
	id  string
}

// ParseKey reads a key: 32 bytes in base64 (padded or not). The error never
// quotes the value.
func ParseKey(value string) (Key, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return Key{}, errors.New("the command key is empty")
	}
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(value, "="))
	}
	if err != nil {
		return Key{}, errors.New("the command key is not base64")
	}
	if len(raw) != keySize {
		return Key{}, fmt.Errorf("the command key is %d bytes, not %d", len(raw), keySize)
	}
	sum := sha256.Sum256(raw)
	return Key{raw: raw, id: hex.EncodeToString(sum[:4])}, nil
}

// ID is the key's kid: the first 8 hex digits of its SHA-256.
func (k Key) ID() string { return k.id }

// Valid says whether k was read.
func (k Key) Valid() bool { return len(k.raw) == keySize }

// String keeps the key out of a log line.
func (k Key) String() string {
	if !k.Valid() {
		return "exchangecmd.Key{}"
	}
	return "exchangecmd.Key{kid " + k.id + "}"
}

// GoString keeps %#v from printing the key.
func (k Key) GoString() string { return k.String() }

// Fingerprint is the alias_fp of address the log lines carry instead of the
// address: HMAC-SHA256(key, "alias-fp\n" + address), its first 12 hex digits.
// Without the key it says nothing of the address.
func (k Key) Fingerprint(address string) string {
	mac := hmac.New(sha256.New, k.raw)
	mac.Write([]byte("alias-fp\n" + address))
	return hex.EncodeToString(mac.Sum(nil))[:12]
}

// SealedAlias is an address encrypted for one command.
type SealedAlias struct {
	// KID is the key's id (Key.ID).
	KID string `json:"kid"`
	// Nonce is GCM's, 12 bytes, base64url without padding.
	Nonce string `json:"nonce"`
	// Ciphertext is the address sealed with its tag, base64url without
	// padding.
	Ciphertext string `json:"ciphertext"`
}

// aad binds a ciphertext to its command: its id and its CloudEvents type.
// Moved to another command, or from an add to a remove, it does not open.
func aad(id, cloudType string) []byte { return []byte(id + "\n" + cloudType) }

// Seal encrypts address for the command id of type cloudType, with a nonce
// read from random (crypto/rand when nil).
func (k Key) Seal(random io.Reader, id, cloudType, address string) (SealedAlias, error) {
	if !k.Valid() {
		return SealedAlias{}, errors.New("no command key")
	}
	if random == nil {
		random = rand.Reader
	}
	gcm, err := newGCM(k.raw)
	if err != nil {
		return SealedAlias{}, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := io.ReadFull(random, nonce); err != nil {
		return SealedAlias{}, fmt.Errorf("nonce: %w", err)
	}
	sealed := gcm.Seal(nil, nonce, []byte(address), aad(id, cloudType))
	return SealedAlias{
		KID:        k.id,
		Nonce:      base64.RawURLEncoding.EncodeToString(nonce),
		Ciphertext: base64.RawURLEncoding.EncodeToString(sealed),
	}, nil
}

func newGCM(raw []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Keyring is the keys a worker opens commands with: the current one and,
// during a rotation, the previous one.
type Keyring struct {
	Current  Key
	Previous Key
}

// KeyringFromEnv reads KeyEnv (required) and PreviousKeyEnv (optional). The
// error names the variable, never the value.
func KeyringFromEnv(getenv func(string) string) (Keyring, error) {
	current, err := ParseKey(getenv(KeyEnv))
	if err != nil {
		return Keyring{}, fmt.Errorf("%s: %w", KeyEnv, err)
	}
	ring := Keyring{Current: current}
	if raw := strings.TrimSpace(getenv(PreviousKeyEnv)); raw != "" {
		previous, err := ParseKey(raw)
		if err != nil {
			return Keyring{}, fmt.Errorf("%s: %w", PreviousKeyEnv, err)
		}
		if previous.id != current.id {
			ring.Previous = previous
		}
	}
	return ring, nil
}

// ErrUndecryptable is every way a sealed address does not open.
var ErrUndecryptable = errors.New("the address does not open with the worker's keys")

// Open decrypts s for the command id of type cloudType with the key s names.
func (r Keyring) Open(id, cloudType string, s SealedAlias) (string, error) {
	var key Key
	switch {
	case r.Current.Valid() && s.KID == r.Current.id:
		key = r.Current
	case r.Previous.Valid() && s.KID == r.Previous.id:
		key = r.Previous
	default:
		return "", ErrUndecryptable
	}
	nonce, err := decode64(s.Nonce)
	if err != nil || len(nonce) != nonceSize {
		return "", ErrUndecryptable
	}
	sealed, err := decode64(s.Ciphertext)
	if err != nil {
		return "", ErrUndecryptable
	}
	gcm, err := newGCM(key.raw)
	if err != nil {
		return "", ErrUndecryptable
	}
	plain, err := gcm.Open(nil, nonce, sealed, aad(id, cloudType))
	if err != nil {
		return "", ErrUndecryptable
	}
	return string(plain), nil
}

// decode64 reads base64url with or without padding.
func decode64(value string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(value, "="))
}

// kidFormat is a kid: 8 lower-case hex digits.
var kidFormat = regexp.MustCompile(`^[0-9a-f]{8}$`)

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
