// Package graph is SkyMail's way into the info@ mailbox: Microsoft Graph's
// mail API as SkyMail uses it (SPEC §6–7, ADR-0100 decision 4–5), the client
// that speaks it and, in fakegraph, the in-memory mailbox the sandbox and
// the tests run against (SKYMAIL_GRAPH=fake).
//
// The types here are Graph's JSON as both sides write it: only the
// properties SkyMail reads or writes.
package graph

import (
	"strings"
	"time"
)

// DefaultURL is Microsoft Graph's v1.0 endpoint.
const DefaultURL = "https://graph.microsoft.com/v1.0"

// The extended properties SkyMail reads. Graph returns a property's id in
// this form; compare with SameProperty.
const (
	// SendIDProperty carries SkyMail's send UUID on every message it sends
	// (SPEC §6.1, §7.1): a named string property of SkyMail's own property
	// set. Exchange keeps it on the sent copy; the copy delivered to info@
	// through transport does not have it.
	SendIDProperty = "String {8a3c5f2e-4b71-4d9a-b6e0-91f2c7d3a845} Name SkyMailSendId"
	// InReplyToProperty and ReferencesProperty are PidTagInReplyToId and
	// PidTagInternetReferences: the In-Reply-To and References a message
	// carries, on a sent copy too, where Graph gives no headers.
	InReplyToProperty  = "String 0x1042"
	ReferencesProperty = "String 0x1039"
	// SCLProperty is PidTagContentFilterSpamConfidenceLevel, the spam
	// confidence level Exchange gave a received message.
	SCLProperty = "Integer 0x4076"
)

// ReadProperties are the extended properties the reader asks for.
var ReadProperties = []string{SendIDProperty, InReplyToProperty, ReferencesProperty, SCLProperty}

// SameProperty says whether two extended property ids name the same
// property: Graph does not keep the case of a GUID or of a hex tag.
func SameProperty(a, b string) bool {
	return strings.EqualFold(strings.Join(strings.Fields(a), " "), strings.Join(strings.Fields(b), " "))
}

// The headers the reader reads (SPEC §6.1).
const (
	HeaderInReplyTo  = "In-Reply-To"
	HeaderReferences = "References"
	// HeaderP2Type says how the mailbox was addressed; "Bcc" is the only
	// trace a Bcc leaves (SPEC D3).
	HeaderP2Type = "X-MS-Exchange-Organization-Recipient-P2-Type"
	// HeaderSCL is the spam confidence level; 5 and above is junk.
	HeaderSCL = "X-MS-Exchange-Organization-SCL"
)

// Well-known folder names (Graph's mailFolder well-known names).
const (
	FolderInbox     = "inbox"
	FolderSentItems = "sentitems"
	FolderDrafts    = "drafts"
	FolderOutbox    = "outbox"
	FolderJunk      = "junkemail"
	FolderDeleted   = "deleteditems"
	FolderArchive   = "archive"
)

// EmailAddress is a name and an address.
type EmailAddress struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

// Recipient is Graph's recipient: an address in an emailAddress.
type Recipient struct {
	EmailAddress EmailAddress `json:"emailAddress"`
}

// ItemBody is a message body: text or html.
type ItemBody struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

// Header is one internet message header.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ExtendedProperty is a single-value extended property.
type ExtendedProperty struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

// Message is a Graph message with the properties SkyMail reads or writes.
type Message struct {
	ID                            string             `json:"id,omitempty"`
	InternetMessageID             string             `json:"internetMessageId,omitempty"`
	ReceivedDateTime              *time.Time         `json:"receivedDateTime,omitempty"`
	SentDateTime                  *time.Time         `json:"sentDateTime,omitempty"`
	IsDraft                       *bool              `json:"isDraft,omitempty"`
	ParentFolderID                string             `json:"parentFolderId,omitempty"`
	ConversationID                string             `json:"conversationId,omitempty"`
	Subject                       *string            `json:"subject,omitempty"`
	From                          *Recipient         `json:"from,omitempty"`
	Sender                        *Recipient         `json:"sender,omitempty"`
	ToRecipients                  []Recipient        `json:"toRecipients,omitempty"`
	CcRecipients                  []Recipient        `json:"ccRecipients,omitempty"`
	BccRecipients                 []Recipient        `json:"bccRecipients,omitempty"`
	ReplyTo                       []Recipient        `json:"replyTo,omitempty"`
	BodyPreview                   string             `json:"bodyPreview,omitempty"`
	Body                          *ItemBody          `json:"body,omitempty"`
	HasAttachments                *bool              `json:"hasAttachments,omitempty"`
	Importance                    string             `json:"importance,omitempty"`
	IsRead                        *bool              `json:"isRead,omitempty"`
	InternetMessageHeaders        []Header           `json:"internetMessageHeaders,omitempty"`
	SingleValueExtendedProperties []ExtendedProperty `json:"singleValueExtendedProperties,omitempty"`
	Attachments                   []Attachment       `json:"attachments,omitempty"`
}

// Attachment is a file attachment (#microsoft.graph.fileAttachment).
type Attachment struct {
	ODataType    string `json:"@odata.type,omitempty"`
	ID           string `json:"id,omitempty"`
	Name         string `json:"name"`
	ContentType  string `json:"contentType,omitempty"`
	Size         int64  `json:"size,omitempty"`
	IsInline     bool   `json:"isInline,omitempty"`
	ContentID    string `json:"contentId,omitempty"`
	ContentBytes []byte `json:"contentBytes,omitempty"`
}

// FileAttachmentType is a file attachment's @odata.type.
const FileAttachmentType = "#microsoft.graph.fileAttachment"

// Header is the first value of the header called name, "" when there is
// none; header names are not case-sensitive.
func (m *Message) Header(name string) string {
	for _, h := range m.InternetMessageHeaders {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

// Property is the value of the extended property id, "" when there is none.
func (m *Message) Property(id string) string {
	for _, p := range m.SingleValueExtendedProperties {
		if SameProperty(p.ID, id) {
			return p.Value
		}
	}
	return ""
}

// Draft says whether the message is a draft.
func (m *Message) Draft() bool { return m.IsDraft != nil && *m.IsDraft }

// Addresses are the lower-cased addresses of rs, in order, each once.
func Addresses(rs []Recipient) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range rs {
		a := strings.ToLower(strings.TrimSpace(r.EmailAddress.Address))
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	return out
}

// MessageIDs reads the message ids in an In-Reply-To or References header:
// each <…>, in order, each once. A bare id with no angle brackets counts as
// one.
func MessageIDs(header string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || len(id) > 998 || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	rest := header
	for {
		start := strings.IndexByte(rest, '<')
		if start < 0 {
			break
		}
		end := strings.IndexByte(rest[start:], '>')
		if end < 0 {
			break
		}
		add(rest[start : start+end+1])
		rest = rest[start+end+1:]
	}
	if len(out) == 0 && !strings.ContainsAny(header, "<> \t") {
		add(header)
	}
	return out
}
