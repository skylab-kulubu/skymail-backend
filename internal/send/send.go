// Package send sends a person's new message from info@ as their club
// address (SPEC §7.1, ADR-0100 decision 7, ticket 15): a JSON draft with
// an explicit from and SkyMail's send UUID, its attachments, then send,
// through Graph. No MIME.
//
// Who sends from what: a person sends only from their own active club
// address; From, Sender and Reply-To are SkyMail's to write, never the
// client's (from is checked against the caller's address, the display name
// is the caller's own, and nothing else of the headers is taken). From the
// team's mailbox (ticket 18) a YK member sends as info@ (the default) or
// from their own active address; nothing else.
//
// Limits per person (SPEC §7.1, settings): messages a minute, recipients a
// rolling 24 hours, recipients a message, bytes in 5 minutes, one send at a
// time. The mailbox's own limits (ticket 40), everyone's sends together:
// messages a minute, bytes in 5 minutes, recipients in 24 hours (Exchange's
// recipient rate limit of a mailbox), recipients outside the club's domain
// in 24 hours (the tenant's TERRL, shared with SkyNotify). Bytes are what
// goes to Graph (Outgoing: an attachment under 3 MB in base64). A send is
// recorded (sends) before Graph is asked, under the mailbox's lock, with the
// client's Idempotency-Key: the same request again answers the first send
// and never sends a second time.
//
// The reader checks every send afterwards: it finds the sent copy by the
// send UUID (only a sent copy has it) and compares its from with the
// address asked for; another one is the alarm and state from_mismatch.
//
// Nothing here logs or records content: no subject, body, recipient address
// or file name; counts, sizes, the send UUID, Graph's status and error code.
package send

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"mime"
	"net/mail"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/mailhtml"
)

// The bounds of one message.
const (
	// MaxMessageSize bounds a message: its attachments and its body
	// (SPEC §7.1: 25 MB).
	MaxMessageSize = 25 << 20
	// MaxBody bounds the body, HTML or text.
	MaxBody = 1 << 20
	// MaxDraftBody bounds a saved draft's body: the text and a reply's
	// quote (maxQuote and its header lines).
	MaxDraftBody = MaxBody + maxQuote + 64<<10
	// MaxSubject bounds the subject, in characters.
	MaxSubject = 1000
	// MaxName bounds a recipient's display name, in characters.
	MaxName = 256
	// MaxAddress bounds an address (RFC 5321: a path of 256 octets with
	// its angle brackets).
	MaxAddress = 254
	// MaxAttachments bounds the attachments of one message.
	MaxAttachments = 25
	// MaxFileName bounds an attachment's name, in bytes.
	MaxFileName = 255
	// MaxOutgoingSize bounds what one message sends Graph (Outgoing): its
	// MaxMessageSize in attachments under DirectAttachmentLimit, each
	// base64 (4 bytes for every 3, a file's last group padded).
	MaxOutgoingSize = 4 * ((MaxMessageSize + 2*MaxAttachments + 2) / 3)
)

// Body content types.
const (
	ContentHTML = "html"
	ContentText = "text"
)

// Message is what a person sends: the JSON of POST /v1/me/messages (the
// message part of a multipart request). Nothing else is taken: an unknown
// field (reply_to, sender, headers …) is refused.
type Message struct {
	// From is the caller's own active club address, written out: any
	// other is refused (403 mail.from_not_allowed).
	From string      `json:"from" example:"kagan.kivanc@yildizskylab.com"`
	To   []Recipient `json:"to"`
	Cc   []Recipient `json:"cc"`
	Bcc  []Recipient `json:"bcc"`
	// Subject: no line breaks or control characters, at most 1000
	// characters.
	Subject string `json:"subject" example:"Sponsorluk görüşmesi"`
	Body    Body   `json:"body"`
	// Importance: low, normal (default) or high.
	Importance string `json:"importance,omitempty" enums:"low,normal,high"`
}

// Recipient is a name and an address.
type Recipient struct {
	Name    string `json:"name,omitempty" example:"Ayşe Yılmaz"`
	Address string `json:"address" example:"ayse@example.com"`
}

// Body is the message's body: html (made safe on the server with the
// allow-list of the reading pane) or text; at most 1 MB.
type Body struct {
	ContentType string `json:"content_type" enums:"html,text" example:"html"`
	Content     string `json:"content" example:"<p>Merhaba</p>"`
}

// File is an attachment as it came.
type File struct {
	Name        string
	ContentType string
	Data        []byte
}

// Prepared is a message checked and made ready for Graph.
type Prepared struct {
	From        string
	To, Cc, Bcc []graph.Recipient
	Subject     string
	Body        graph.ItemBody
	Importance  string
	Files       []File
	Recipients  int
	External    int // outside the club's domain (info@ and the club addresses are the mailbox's own)
	// Size is the message's: its body, subject and attachments as they
	// came (MaxMessageSize; the record's size_bytes).
	Size          int64
	AttachmentSum int64
	// Outgoing is what the send uploads to Graph, as Graph counts it (its
	// 150 MB of 5 minutes is the requests' bodies): the body and subject,
	// an attachment under DirectAttachmentLimit in base64 (in the JSON of
	// one request), a larger one as it is (an upload session's bytes).
	// The bytes of 5 minutes count this.
	Outgoing int64
	// Hash is what the request asked for: a key used again for another
	// message is refused by it.
	Hash []byte
	// origin is the message a reply or a forward answers (For).
	origin string
	// carried is how many of the original's attachments a forward carries
	// (Carry), or a saved draft has.
	carried int
	// uploaded is what of Size was uploaded before the send (a saved
	// draft's): counted against the bytes then.
	uploaded int64
	// asMailbox: sent as info@ itself, from the team's mailbox (ticket
	// 18): no club address is checked, and the send is written to the
	// audit log (teamKind and teamMessage say what it was).
	asMailbox   bool
	teamKind    string
	teamMessage int64
	// teamDraft is the team's draft sent (ticket 41), for the audit log.
	teamDraft int64
	// draftRevision is the saved draft's revision sent: it is marked the
	// send's only while it is still that one.
	draftRevision int
	// quote is what the saved draft's send puts below its body (ticket 24,
	// QuoteDraft).
	quote *draftQuote
}

// AsMailbox says p is sent as info@ itself (from the team's mailbox).
func (p Prepared) AsMailbox() bool { return p.asMailbox }

// Team marks a send from the team's mailbox for the audit log (ticket 18):
// kind (new, reply, reply_all, forward) and, for a reply or a forward, the
// message of the index it answers. Only a send as info@ itself is logged
// (one from the caller's own address is theirs).
func (p Prepared) Team(kind string, messageID int64) Prepared {
	p.teamKind, p.teamMessage = kind, messageID
	return p
}

// Errors of sending. The messages are the composer's, in Turkish.
var (
	ErrBadMessage = apperrors.New("mail.bad_message",
		"İleti okunamadı: gövde {\"from\", \"to\", \"cc\", \"bcc\", \"subject\", \"body\": {\"content_type\": \"html|text\", \"content\"}, \"importance\"} biçiminde olmalı.", fiber.StatusBadRequest)
	ErrFromNotAllowed = apperrors.New("mail.from_not_allowed",
		"Yalnız kendi kulüp adresinden gönderebilirsin.", fiber.StatusForbidden)
	// ErrTeamFromNotAllowed is ErrFromNotAllowed from the team's mailbox.
	ErrTeamFromNotAllowed = apperrors.New("mail.from_not_allowed",
		"Ekip kutusundan yalnız info@ ya da kendi kulüp adresinden gönderebilirsin.", fiber.StatusForbidden)
	ErrNoRecipients = apperrors.New("mail.no_recipients",
		"En az bir alıcı gerekli.", fiber.StatusBadRequest)
	ErrBadRecipient = apperrors.New("mail.bad_recipient",
		"Geçersiz alıcı adresi.", fiber.StatusBadRequest)
	ErrTooManyRecipients = apperrors.New("mail.too_many_recipients",
		"Bir iletide alıcı sayısı sınırı aşıldı.", fiber.StatusBadRequest)
	ErrBadSubject = apperrors.New("mail.bad_subject",
		"Konu satır sonu ya da denetim karakteri içeremez, en çok 1000 karakter olabilir.", fiber.StatusBadRequest)
	ErrTooLarge = apperrors.New("mail.too_large",
		"İleti eklerle birlikte en çok 25 MB olabilir.", fiber.StatusRequestEntityTooLarge)
	ErrBodyTooLarge = apperrors.New("mail.body_too_large",
		"İletinin gövdesi en çok 1 MB olabilir.", fiber.StatusRequestEntityTooLarge)
	ErrTooManyAttachments = apperrors.New("mail.too_many_attachments",
		"Bir iletide en çok 25 ek olabilir.", fiber.StatusBadRequest)
	ErrAttachmentBlocked = apperrors.New("mail.attachment_blocked",
		"Bu tür dosya ek olarak gönderilemez.", fiber.StatusBadRequest)
	ErrBadAttachment = apperrors.New("mail.bad_attachment",
		"Ekin adı okunamadı ya da çok uzun.", fiber.StatusBadRequest)
)

// Prepare checks m and files for a send from own (the caller's active club
// address) and makes them ready: addresses checked and deduplicated (To
// before Cc before Bcc), the subject and names free of line breaks and
// control characters, the HTML body through the allow-list, the
// attachments' names, types and sizes checked.
func Prepare(m Message, files []File, own string, limits Limits) (Prepared, error) {
	return prepare(m, files, own, "", limits, false)
}

// PrepareTeam checks m and files for a send from the team's mailbox
// (ticket 18, SPEC §7.1): from is mailbox (info@, also when m leaves it
// out) or own, the caller's active club address ("" when they have none);
// anything else is ErrTeamFromNotAllowed.
func PrepareTeam(m Message, files []File, own, mailbox string, limits Limits) (Prepared, error) {
	return prepare(m, files, own, mailbox, limits, false)
}

// PrepareDraft checks m as Prepare does for a draft being saved (ticket 17):
// it may have no recipient yet.
func PrepareDraft(m Message, own string, limits Limits) (Prepared, error) {
	return prepare(m, nil, own, "", limits, true)
}

// PrepareTeamDraft checks m as PrepareTeam does for a team's draft being
// saved (ticket 41): from info@ (also when m leaves it out) or own; it may
// have no recipient yet.
func PrepareTeamDraft(m Message, own, mailbox string, limits Limits) (Prepared, error) {
	return prepare(m, nil, own, mailbox, limits, true)
}

// prepare is Prepare, and PrepareTeam when mailbox is the team's (info@).
func prepare(m Message, files []File, own, mailbox string, limits Limits, draft bool) (Prepared, error) {
	var p Prepared
	from := strings.ToLower(strings.TrimSpace(m.From))
	mailbox = strings.ToLower(mailbox)
	notAllowed := ErrFromNotAllowed
	if mailbox != "" {
		notAllowed = ErrTeamFromNotAllowed
		if from == "" {
			from = mailbox
		}
	}
	if from == "" {
		return p, ErrBadMessage
	}
	if mailbox != "" && from == mailbox {
		p.From, p.asMailbox = from, true
	} else {
		// Never info@ or a function name from a person's send, whatever
		// the address table says (info@ is the team's).
		if local, domain, _ := strings.Cut(from, "@"); from == addresses.Mailbox ||
			(domain == addresses.Domain && slices.Contains(addresses.Reserved, strings.SplitN(local, "+", 2)[0])) {
			return p, notAllowed
		}
		// Written out, as it is: no plus tag, no other address, no display
		// name in it.
		if own == "" || from != strings.ToLower(own) {
			return p, notAllowed
		}
		p.From = from
	}

	seen := map[string]bool{}
	var err error
	if p.To, err = recipients(m.To, seen); err != nil {
		return p, err
	}
	if p.Cc, err = recipients(m.Cc, seen); err != nil {
		return p, err
	}
	if p.Bcc, err = recipients(m.Bcc, seen); err != nil {
		return p, err
	}
	p.Recipients = len(seen)
	for address := range seen {
		if _, domain, _ := strings.Cut(address, "@"); domain != addresses.Domain {
			p.External++
		}
	}
	if p.Recipients == 0 && !draft {
		return p, ErrNoRecipients
	}
	if p.Recipients > limits.RecipientsPerMessage {
		return p, ErrTooManyRecipients.WithParams(map[string]any{"limit": limits.RecipientsPerMessage})
	}

	if !headerText(m.Subject) || utf8.RuneCountInString(m.Subject) > MaxSubject {
		return p, ErrBadSubject
	}
	p.Subject = strings.TrimSpace(m.Subject)

	switch m.Importance {
	case "", "normal":
		p.Importance = "normal"
	case "low", "high":
		p.Importance = m.Importance
	default:
		return p, ErrBadMessage
	}

	content := strings.ReplaceAll(m.Body.Content, "\x00", "")
	limit := MaxBody
	if draft {
		// A reply's draft made before ticket 24 has the original quoted in
		// its body.
		limit = MaxDraftBody
	}
	if len(content) > limit {
		return p, ErrBodyTooLarge.WithParams(map[string]any{"limit_bytes": limit})
	}
	switch m.Body.ContentType {
	case "", ContentHTML:
		// The reading pane's allow-list: no script, event, form, frame;
		// links only http, https, mailto; images only remote http(s).
		p.Body = graph.ItemBody{ContentType: "html", Content: mailhtml.Sanitize(content, mailhtml.Options{Outgoing: true}).HTML}
	case ContentText:
		p.Body = graph.ItemBody{ContentType: "text", Content: content}
	default:
		return p, ErrBadMessage
	}

	if len(files) > MaxAttachments {
		return p, ErrTooManyAttachments.WithParams(map[string]any{"limit": MaxAttachments})
	}
	p.Size = int64(len(p.Body.Content) + len(p.Subject))
	p.Outgoing = p.Size
	for i, f := range files {
		name, ok := FileName(f.Name)
		if !ok {
			return p, ErrBadAttachment.WithParams(map[string]any{"index": i})
		}
		if Blocked(name, f.Data) {
			return p, ErrAttachmentBlocked.WithParams(map[string]any{"index": i})
		}
		p.AttachmentSum += int64(len(f.Data))
		p.Size += int64(len(f.Data))
		p.Outgoing += outgoing(len(f.Data))
		if p.Size > MaxMessageSize {
			return p, ErrTooLarge.WithParams(map[string]any{"limit_bytes": MaxMessageSize})
		}
		p.Files = append(p.Files, File{Name: name, ContentType: ContentType(f.ContentType, name), Data: f.Data})
	}
	p.Hash = p.hash()
	return p, nil
}

// outgoing is what an attachment of n bytes uploads to Graph: base64 (4
// bytes for every 3, the last group padded) under DirectAttachmentLimit, in
// the JSON of one request; as it is from there, through an upload session.
func outgoing(n int) int64 {
	if n < graph.DirectAttachmentLimit {
		return 4 * int64((n+2)/3)
	}
	return int64(n)
}

// recipients checks list and adds each new address to seen: an address
// already in an earlier list (or twice in this one) is left out.
func recipients(list []Recipient, seen map[string]bool) ([]graph.Recipient, error) {
	out := []graph.Recipient{}
	for _, r := range list {
		address, ok := Address(r.Address)
		if !ok {
			return nil, ErrBadRecipient
		}
		name := strings.TrimSpace(r.Name)
		if !headerText(name) || utf8.RuneCountInString(name) > MaxName {
			return nil, ErrBadRecipient
		}
		key := strings.ToLower(address)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, graph.Recipient{EmailAddress: graph.EmailAddress{Name: name, Address: address}})
	}
	return out, nil
}

// Address is raw as an address SkyMail sends to: a bare addr-spec (no
// display name, no angle brackets, no group, no comment), nothing that
// could break a header line, at most MaxAddress bytes with a local part of
// at most 64. The domain is lower-cased.
func Address(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > MaxAddress || !headerText(raw) || strings.ContainsAny(raw, " <>,;:\"()[]\\") {
		return "", false
	}
	parsed, err := mail.ParseAddress(raw)
	if err != nil || parsed.Name != "" || parsed.Address != raw {
		return "", false
	}
	local, domain, ok := strings.Cut(raw, "@")
	if !ok || local == "" || len(local) > 64 || domain == "" || !strings.Contains(domain, ".") ||
		strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return "", false
	}
	return local + "@" + strings.ToLower(domain), true
}

// headerText says s may go in a header: valid UTF-8 without line breaks or
// other control characters (C0, DEL, C1) or the Unicode line and paragraph
// separators. Graph writes the headers; this keeps a header from ever
// being split, whatever writes it.
func headerText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return false
		}
	}
	return true
}

// FileName is an attachment's name as SkyMail sends it: its last path
// part, without format characters (the bidirectional controls that make
// "fatura\u202efdp.exe" read as "fatura.pdf", zero-width ones) or control
// characters, without the dots and spaces Windows drops at its end, a
// colon made "_" (an NTFS stream name: "rapor.pdf:x.exe" is
// "rapor.pdf_x.exe", whose extension is what is checked); ok is false when
// nothing is left or it is longer than MaxFileName bytes.
func FileName(raw string) (string, bool) {
	if i := strings.LastIndexAny(raw, `/\`); i >= 0 {
		raw = raw[i+1:]
	}
	clean := strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.Is(unicode.Cf, r) || unicode.IsControl(r) || r == ' ' || r == ' ' {
			return -1
		}
		return r
	}, raw)
	clean = strings.ReplaceAll(clean, ":", "_")
	clean = strings.TrimRight(strings.TrimSpace(clean), ". ")
	if clean == "" || len(clean) > MaxFileName {
		return "", false
	}
	return clean, true
}

// ContentType is the type an attachment is sent with: the one it came
// with when it reads as a media type (its parameters dropped) and is not
// a container (multipart/*, message/*: a file sent as one would be read as
// parts or a message of its own), else the one its name's extension says,
// else application/octet-stream.
func ContentType(declared, name string) string {
	if t, _, err := mime.ParseMediaType(declared); err == nil && strings.Count(t, "/") == 1 &&
		!strings.HasPrefix(t, "multipart/") && !strings.HasPrefix(t, "message/") {
		return strings.ToLower(t)
	}
	if t, _, err := mime.ParseMediaType(mime.TypeByExtension(strings.ToLower(path.Ext(name)))); err == nil && t != "" {
		return t
	}
	return "application/octet-stream"
}

// hash is what p asks for, without its display name: the same request
// again has the same hash.
func (p Prepared) hash() []byte {
	type file struct {
		Name, ContentType string
		Size              int
		Sum               [32]byte
	}
	files := make([]file, len(p.Files))
	for i, f := range p.Files {
		files[i] = file{Name: f.Name, ContentType: f.ContentType, Size: len(f.Data), Sum: sha256.Sum256(f.Data)}
	}
	raw, _ := json.Marshal(struct {
		From        string
		To, Cc, Bcc []graph.Recipient
		Subject     string
		Body        graph.ItemBody
		Importance  string
		Files       []file
	}{p.From, p.To, p.Cc, p.Bcc, p.Subject, p.Body, p.Importance, files})
	if p.origin != "" {
		// A new message's hash is as it was.
		raw = append(append(raw, 0), p.origin...)
	}
	sum := sha256.Sum256(raw)
	return sum[:]
}

// ValidKey says key may be an Idempotency-Key: 1 to 255 visible ASCII
// characters.
func ValidKey(key string) bool {
	if key == "" || len(key) > 255 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// Limits are a person's sending limits (SPEC §7.1) and the mailbox's
// (ticket 40); every send counts, info@'s included (ticket 18).
type Limits struct {
	// MessagesPerMinute: send requests in any 60 seconds.
	MessagesPerMinute int
	// RecipientsPerDay: recipients in any 24 hours (rolling, as
	// Exchange's recipient rate limit).
	RecipientsPerDay int
	// RecipientsPerMessage: To, Cc and Bcc of one message.
	RecipientsPerMessage int
	// BytesPerFiveMinutes: what a person's sends upload to the mailbox
	// (bodies and attachments as they go, Prepared.Outgoing) in any 5
	// minutes, failed tries too (Graph counts the upload): a share of the
	// mailbox's.
	BytesPerFiveMinutes int64
	// Mailbox are info@'s own, everyone's sends together.
	Mailbox MailboxLimits
}

// MailboxLimits are the limits of info@ itself (SPEC §7.1, D5): below
// Exchange's and Graph's, which would hold every sender at once (and the
// tenant's, which would hold SkyNotify's mailboxes too).
type MailboxLimits struct {
	// MessagesPerMinute: sends Graph is asked to take in any 60 seconds
	// (Exchange: 30 a mailbox; Outlook's sends from info@ count there too).
	MessagesPerMinute int
	// RecipientsPerDay: recipients in any 24 hours, the club's own
	// addresses too (Exchange's recipient rate limit: 10 000 a mailbox,
	// inside the tenant or out; Outlook's sends from info@ count there too).
	// SkyNotify sends from mailboxes of its own: not a share of this.
	RecipientsPerDay int
	// ExternalRecipientsPerDay: recipients outside the club's domain in
	// any 24 hours: SkyMail's share of the tenant's 10 000 (TERRL; over it
	// no mailbox of the tenant sends out for a day), SkyNotify's 9 000 and
	// Outlook's sends from info@ left to them.
	ExternalRecipientsPerDay int
	// BytesPerFiveMinutes: bodies and attachments uploaded to the mailbox
	// in any 5 minutes, as they go (Prepared.Outgoing; Graph: 150 MB a
	// mailbox, which counts the requests' bodies whole, the JSON around
	// them and Outlook's sends from info@ too: kept MaxMailboxMB or below).
	BytesPerFiveMinutes int64
}

// DefaultLimits are SPEC §7.1's and ticket 40's.
func DefaultLimits() Limits {
	return Limits{MessagesPerMinute: 10, RecipientsPerDay: 300, RecipientsPerMessage: 100, BytesPerFiveMinutes: 50 << 20,
		Mailbox: MailboxLimits{MessagesPerMinute: 25, RecipientsPerDay: 8000, ExternalRecipientsPerDay: 800, BytesPerFiveMinutes: 120 << 20}}
}

// The bounds of the MB settings: at least one message as it goes
// (MaxOutgoingSize, 34 MB), at most MaxMailboxMB: 10 MB below Graph's 150
// for what the bytes do not count (the JSON of the requests: recipients,
// fields; Outlook's sends from info@).
const (
	MinMB        = (MaxOutgoingSize + 1<<20 - 1) >> 20
	MaxMailboxMB = 140
)

// The variables the limits are read from.
const (
	EnvMessagesPerMinute               = "SKYMAIL_SEND_MESSAGES_PER_MINUTE"
	EnvRecipientsPerDay                = "SKYMAIL_SEND_RECIPIENTS_PER_DAY"
	EnvRecipientsPerMessage            = "SKYMAIL_SEND_RECIPIENTS_PER_MESSAGE"
	EnvMBPerFiveMinutes                = "SKYMAIL_SEND_MB_PER_5_MINUTES"
	EnvMailboxMessagesPerMinute        = "SKYMAIL_SEND_MAILBOX_MESSAGES_PER_MINUTE"
	EnvMailboxRecipientsPerDay         = "SKYMAIL_SEND_MAILBOX_RECIPIENTS_PER_DAY"
	EnvMailboxExternalRecipientsPerDay = "SKYMAIL_SEND_MAILBOX_EXTERNAL_RECIPIENTS_PER_DAY"
	EnvMailboxMBPerFiveMinutes         = "SKYMAIL_SEND_MAILBOX_MB_PER_5_MINUTES"
)

// LimitsFromEnv reads the limits; an unset variable keeps its default, one
// that is not a whole number in range stops startup. The upper bounds are
// Exchange's and Graph's for a mailbox (30 messages a minute, 10 000
// recipients a day, 500 a message, under 150 MB of uploads in 5 minutes:
// MaxMailboxMB): a person's limit is a share of them, never more than the
// mailbox's. The bytes take at least one message of 25 MB as it goes
// (MinMB).
func LimitsFromEnv(getenv func(string) string) (Limits, error) {
	l := DefaultLimits()
	personMB, mailboxMB := int(l.BytesPerFiveMinutes>>20), int(l.Mailbox.BytesPerFiveMinutes>>20)
	for _, v := range []struct {
		name     string
		min, max int
		into     *int
	}{
		{EnvMessagesPerMinute, 1, 30, &l.MessagesPerMinute},
		{EnvRecipientsPerDay, 1, 10000, &l.RecipientsPerDay},
		{EnvRecipientsPerMessage, 1, 500, &l.RecipientsPerMessage},
		{EnvMBPerFiveMinutes, MinMB, MaxMailboxMB, &personMB},
		{EnvMailboxMessagesPerMinute, 1, 30, &l.Mailbox.MessagesPerMinute},
		{EnvMailboxRecipientsPerDay, 1, 10000, &l.Mailbox.RecipientsPerDay},
		{EnvMailboxExternalRecipientsPerDay, 1, 10000, &l.Mailbox.ExternalRecipientsPerDay},
		{EnvMailboxMBPerFiveMinutes, MinMB, MaxMailboxMB, &mailboxMB},
	} {
		raw := strings.TrimSpace(getenv(v.name))
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < v.min || n > v.max {
			return l, fmt.Errorf("%s must be a whole number from %d to %d, not %q", v.name, v.min, v.max, raw)
		}
		*v.into = n
	}
	l.BytesPerFiveMinutes, l.Mailbox.BytesPerFiveMinutes = int64(personMB)<<20, int64(mailboxMB)<<20
	switch {
	case l.RecipientsPerMessage > l.RecipientsPerDay:
		return l, fmt.Errorf("%s (%d) is more than %s (%d)", EnvRecipientsPerMessage, l.RecipientsPerMessage, EnvRecipientsPerDay, l.RecipientsPerDay)
	case l.RecipientsPerMessage > l.Mailbox.ExternalRecipientsPerDay:
		return l, fmt.Errorf("%s (%d) is more than %s (%d)", EnvRecipientsPerMessage, l.RecipientsPerMessage, EnvMailboxExternalRecipientsPerDay, l.Mailbox.ExternalRecipientsPerDay)
	case l.RecipientsPerDay > l.Mailbox.RecipientsPerDay:
		return l, fmt.Errorf("%s (%d) is more than %s (%d)", EnvRecipientsPerDay, l.RecipientsPerDay, EnvMailboxRecipientsPerDay, l.Mailbox.RecipientsPerDay)
	case l.Mailbox.ExternalRecipientsPerDay > l.Mailbox.RecipientsPerDay:
		return l, fmt.Errorf("%s (%d) is more than %s (%d)", EnvMailboxExternalRecipientsPerDay, l.Mailbox.ExternalRecipientsPerDay, EnvMailboxRecipientsPerDay, l.Mailbox.RecipientsPerDay)
	case personMB > mailboxMB:
		return l, fmt.Errorf("%s (%d) is more than %s (%d)", EnvMBPerFiveMinutes, personMB, EnvMailboxMBPerFiveMinutes, mailboxMB)
	}
	return l, nil
}
