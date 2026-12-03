package send

import (
	"html"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/mailhtml"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// Replying and forwarding (SPEC §7.1, ticket 16): only a message the sender
// sees (the caller checks its access row), through Graph's createReply,
// createReplyAll or createForward with from written out (D2), Exchange
// writing In-Reply-To and References. The draft is then set as SkyMail
// says: the recipients, the subject, the sender's text with the original
// quoted below it through the allow-list, the send UUID. Only the sender's
// attachments go: whatever Graph put on the draft is taken off, and a
// forward's attachments are read from info@ and added again, checked as new
// ones are. The limits, the Idempotency-Key and the from check are a new
// message's.

// ResponseMessage is what a person sends as a reply, a reply to all or a
// forward: the JSON of POST /v1/me/messages/{id}/reply|reply-all|forward
// (the message part of a multipart request, its files the attachments
// parts). A field left out takes its default (GET
// /v1/me/messages/{id}/compose): from the caller's own address; to and cc
// the original's sender (its Reply-To when it has one), for a reply to all
// its To and Cc too, without the caller's own address and info@; none for
// a forward; the subject "RE: …" or "FW: …"; the original quoted. An empty
// list is a list: "cc": [] sends without Cc. Nothing else is taken.
type ResponseMessage struct {
	// From is the caller's own active club address (the default).
	From    string       `json:"from,omitempty" example:"kagan.kivanc@yildizskylab.com"`
	To      *[]Recipient `json:"to,omitempty"`
	Cc      *[]Recipient `json:"cc,omitempty"`
	Bcc     *[]Recipient `json:"bcc,omitempty"`
	Subject *string      `json:"subject,omitempty" example:"RE: Sponsorluk görüşmesi"`
	// Body is the sender's own text; the original goes below it.
	Body       Body   `json:"body"`
	Importance string `json:"importance,omitempty" enums:"low,normal,high"`
	// Quote: the original, made safe on the server, goes below the text
	// (default true).
	Quote *bool `json:"quote,omitempty"`
	// OriginalAttachments (a forward only): the ids of the original's
	// attachments to carry (GET /v1/me/messages/{id}: attachments[].id);
	// left out, every one but the inline images.
	OriginalAttachments *[]string `json:"original_attachments,omitempty"`
}

// Compose is what a reply, a reply to all or a forward of a message is
// sent with unless its request says otherwise (GET
// /v1/me/messages/{id}/compose).
type Compose struct {
	From    string      `json:"from" example:"kagan.kivanc@yildizskylab.com"`
	To      []Recipient `json:"to"`
	Cc      []Recipient `json:"cc"`
	Subject string      `json:"subject" example:"RE: Sponsorluk görüşmesi"`
	// Attachments are the original's attachments a forward carries (none
	// for a reply).
	Attachments []CarriedAttachment `json:"attachments"`
}

// CarriedAttachment is one of the original's attachments a forward may
// carry.
type CarriedAttachment struct {
	ID          string `json:"id"`
	Name        string `json:"name" example:"rapor.pdf"`
	ContentType string `json:"content_type" example:"application/pdf"`
	Size        int64  `json:"size" example:"48213"`
}

// Response is a reply, a reply to all or a forward of a message.
type Response struct {
	// Kind is graph.Reply, graph.ReplyAll or graph.Forward.
	Kind string
	// Original is the message's immutable id in info@.
	Original string
	// Quote: the original goes below the sender's text, made safe.
	Quote bool
	// Carried are the original's attachments a forward carries again
	// (Carry): read from info@ and added as new ones are, after the same
	// checks.
	Carried []graph.Attachment
}

// ErrOriginalGone is a message to answer that info@ no longer has.
var ErrOriginalGone = apperrors.New("mail.original_gone",
	"İleti artık kutuda yok; yanıtlanamaz ya da iletilemez.", fiber.StatusConflict)

// Defaults are what a reply (kind graph.Reply), a reply to all
// (graph.ReplyAll) or a forward (graph.Forward) of o is sent to, from own:
// the original's sender (its Reply-To when it has one; the original's To
// when the sender is own, a reply to one's own message), for a reply to
// all its To and Cc too; nobody for a forward. own and the mailbox (info@)
// are left out, plus tags and all; so is an address SkyMail would not send
// to. The subject is the original's with "RE: " or "FW: " before it
// (unless it has one already).
func Defaults(kind string, o graph.Message, own, mailbox string) (to, cc []Recipient, subject string) {
	if o.Subject != nil {
		subject = *o.Subject
	}
	if kind == graph.Forward {
		return []Recipient{}, []Recipient{}, prefixed(subject, "FW: ", "fw:", "fwd:")
	}
	seen := map[string]bool{
		strings.ToLower(own):     true,
		strings.ToLower(mailbox): true,
	}
	keep := func(lists ...[]graph.Recipient) []Recipient {
		out := []Recipient{}
		for _, list := range lists {
			for _, r := range list {
				address, ok := Address(r.EmailAddress.Address)
				key := reader.ClubAddress(mailbox, strings.ToLower(address))
				if !ok || seen[key] {
					continue
				}
				seen[key] = true
				name := strings.TrimSpace(r.EmailAddress.Name)
				if !headerText(name) || utf8.RuneCountInString(name) > MaxName {
					name = ""
				}
				out = append(out, Recipient{Name: name, Address: address})
			}
		}
		return out
	}
	sender := o.ReplyTo
	if len(sender) == 0 && o.From != nil {
		sender = []graph.Recipient{*o.From}
	}
	subject = prefixed(subject, "RE: ", "re:")
	if kind == graph.ReplyAll {
		to = keep(sender, o.ToRecipients)
		return to, keep(o.CcRecipients), subject
	}
	if to = keep(sender); len(to) == 0 {
		// The sender's own message: to whom it went.
		to = keep(o.ToRecipients)
	}
	return to, []Recipient{}, subject
}

// prefixed is subject with prefix before it, unless it starts with one of
// already (case aside), at most MaxSubject characters.
func prefixed(subject, prefix string, already ...string) string {
	subject = strings.TrimSpace(subject)
	lower := strings.ToLower(subject)
	for _, a := range already {
		if strings.HasPrefix(lower, a) {
			return subject
		}
	}
	out := prefix + subject
	if utf8.RuneCountInString(out) > MaxSubject {
		out = string([]rune(out)[:MaxSubject])
	}
	return out
}

// Merge is m's message: what it says, its defaults (d) for what it leaves
// out.
func (m ResponseMessage) Merge(d Compose) Message {
	out := Message{From: m.From, Subject: d.Subject, Body: m.Body, Importance: m.Importance,
		To: d.To, Cc: d.Cc, Bcc: []Recipient{}}
	if out.From == "" {
		out.From = d.From
	}
	if m.To != nil {
		out.To = *m.To
	}
	if m.Cc != nil {
		out.Cc = *m.Cc
	}
	if m.Bcc != nil {
		out.Bcc = *m.Bcc
	}
	if m.Subject != nil {
		out.Subject = *m.Subject
	}
	return out
}

// Carryable are the original's attachments a forward may carry: its file
// attachments but the inline images (all is their list without content).
func Carryable(all []graph.Attachment) []CarriedAttachment {
	out := []CarriedAttachment{}
	for _, a := range all {
		if !file(a) || a.IsInline {
			continue
		}
		name, _ := FileName(a.Name)
		out = append(out, CarriedAttachment{ID: a.ID, Name: name, ContentType: ContentType(a.ContentType, name), Size: a.Size})
	}
	return out
}

func file(a graph.Attachment) bool {
	return a.ODataType == "" || a.ODataType == graph.FileAttachmentType
}

// Carry chooses what a forward carries of the original's attachments (all,
// their list without content): the ones ids names, or with ids nil every
// one Carryable lists. Each is checked by its name as a new attachment is
// (400 mail.attachment_blocked, mail.bad_attachment; params.attachment_id),
// its content when it is read again; with p's own they count against the
// message's size and number. p is answered with their sizes.
func Carry(p Prepared, all []graph.Attachment, ids *[]string) (Prepared, []graph.Attachment, error) {
	var chosen []graph.Attachment
	if ids == nil {
		for _, c := range Carryable(all) {
			for _, a := range all {
				if a.ID == c.ID {
					chosen = append(chosen, a)
				}
			}
		}
	} else {
		seen := map[string]bool{}
		for _, id := range *ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			found := false
			for _, a := range all {
				if a.ID == id && file(a) {
					chosen, found = append(chosen, a), true
					break
				}
			}
			if !found {
				return p, nil, ErrBadAttachment.WithParams(map[string]any{"attachment_id": id})
			}
		}
	}
	if len(p.Files)+len(chosen) > MaxAttachments {
		return p, nil, ErrTooManyAttachments.WithParams(map[string]any{"limit": MaxAttachments})
	}
	out := make([]graph.Attachment, 0, len(chosen))
	for _, a := range chosen {
		name, ok := FileName(a.Name)
		if !ok {
			return p, nil, ErrBadAttachment.WithParams(map[string]any{"attachment_id": a.ID})
		}
		if Blocked(name, nil) {
			return p, nil, ErrAttachmentBlocked.WithParams(map[string]any{"attachment_id": a.ID})
		}
		p.AttachmentSum += a.Size
		p.Size += a.Size
		if p.Size > MaxMessageSize {
			return p, nil, ErrTooLarge.WithParams(map[string]any{"limit_bytes": MaxMessageSize})
		}
		out = append(out, graph.Attachment{ID: a.ID, Name: name, ContentType: ContentType(a.ContentType, name), Size: a.Size})
	}
	p.carried = len(out)
	return p, out, nil
}

// For is p answering r: its hash says so (the same text to another
// message, as another kind or with other attachments carried is another
// request).
func (p Prepared) For(r Response) Prepared {
	var b strings.Builder
	b.WriteString(r.Kind + " " + r.Original + " quote=" + strconv.FormatBool(r.Quote))
	for _, a := range r.Carried {
		b.WriteString(" " + a.ID)
	}
	p.origin = b.String()
	p.Hash = p.hash()
	return p
}

// maxQuote bounds the original quoted below a reply or a forward, made
// safe: Graph takes 4 MB a request. A longer one is left out, and a line
// says so.
const maxQuote = 2 << 20

// Quoted is the body of a reply or a forward: the sender's text (made safe
// already), then the original as Exchange quoted it in the draft (its
// header lines and the original's body), through the allow-list of an
// outgoing body: no script, event, form or frame; no cid:, data: or
// relative image (the original's inline images are not carried).
func Quoted(text graph.ItemBody, draft *graph.ItemBody) graph.ItemBody {
	own := text.Content
	if !strings.EqualFold(text.ContentType, ContentHTML) {
		own = plainHTML(text.Content)
	}
	quote := ""
	if draft != nil && draft.Content != "" {
		if strings.EqualFold(draft.ContentType, ContentHTML) {
			quote = mailhtml.Sanitize(draft.Content, mailhtml.Options{Outgoing: true}).HTML
		} else {
			quote = plainHTML(draft.Content)
		}
	}
	if len(quote) > maxQuote {
		quote = "<p>(Önceki ileti çok uzun olduğu için alıntılanmadı.)</p>"
	}
	return graph.ItemBody{ContentType: ContentHTML, Content: own + quote}
}

// plainHTML is plain text as HTML, its lines kept.
func plainHTML(text string) string {
	return `<div style="white-space: pre-wrap">` + html.EscapeString(text) + `</div>`
}
