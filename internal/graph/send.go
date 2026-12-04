package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Sending from info@ (SPEC §7.1, ADR-0100 decision 7): a JSON draft with an
// explicit from and SkyMail's send UUID, its attachments, then send. No
// MIME: Graph writes the headers from the JSON.
//
// Only a throttle (429) is tried again here: Graph did not take the
// request. After a 5xx or a lost connection a POST may have been done, and
// a second one would leave a second draft or send the message twice.

// DirectAttachmentLimit: an attachment smaller than this is added in one
// request (its base64 fits Graph's 4 MB request); one this size or larger
// goes through an upload session, which takes 3 to 150 MB.
const DirectAttachmentLimit = 3 << 20

// UploadChunk is the size of one piece of an upload session: a multiple of
// 320 KiB, as Graph asks, under its 60 MiB.
const UploadChunk = 10 * 320 << 10

// uploadHosts are the hosts an upload session's URL may point at besides
// Graph itself: Exchange's, where Graph sends the pieces.
var uploadHosts = []string{"outlook.office.com", "outlook.office365.com"}

// ErrForeignUpload is an upload URL off Graph's and Exchange's hosts: no
// piece of an attachment goes anywhere else.
var ErrForeignUpload = errors.New("graph: an upload URL that is not Graph's")

// Refused says Graph answered err with a client error (4xx): it did not
// do what it was asked. Any other failure (5xx, a timeout, a lost
// connection) leaves it unknown whether a POST was done.
func Refused(err error) bool {
	var refused *Error
	return errors.As(err, &refused) && refused.Status >= 400 && refused.Status < 500 && refused.Status != http.StatusRequestTimeout
}

// SendAsDenied says Graph refused to send from the address: Exchange does
// not have it as the mailbox's alias (yet).
func SendAsDenied(err error) bool {
	var refused *Error
	return errors.As(err, &refused) && refused.Code == "ErrorSendAsDenied"
}

// CreateDraft writes m as a new draft in the mailbox's Drafts and answers
// its id. m names its from explicitly (D2: without it Graph sends as the
// mailbox).
func (c *Client) CreateDraft(ctx context.Context, mailbox string, m Message) (string, error) {
	// <, > and & as they are, not \u003c: an HTML body is not six times
	// longer against Graph's 4 MB request.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return "", err
	}
	payload := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	raw, err := c.do(ctx, http.MethodPost, c.user(mailbox)+"/messages", payload, MaxBody, "", retryThrottled)
	if err != nil {
		return "", err
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" {
		return "", errors.New("graph: a draft without an id")
	}
	return created.ID, nil
}

// AddAttachment adds a file smaller than DirectAttachmentLimit to the draft
// id.
func (c *Client) AddAttachment(ctx context.Context, mailbox, id string, a Attachment) error {
	if len(a.ContentBytes) >= DirectAttachmentLimit {
		return ErrTooLarge
	}
	a.ODataType = FileAttachmentType
	a.ID, a.Size, a.ContentID = "", 0, ""
	payload, err := json.Marshal(a)
	if err != nil {
		return err
	}
	// Graph answers the attachment with its content: not read.
	_, err = c.do(ctx, http.MethodPost, c.attachmentsLink(mailbox, id), payload, discard, "", retryThrottled)
	return err
}

// UploadAttachment adds a file of DirectAttachmentLimit up to MaxAttachment
// bytes to the draft id through an upload session: the session first, then the file in
// UploadChunk pieces to the session's URL, which carries its own
// authorization (no token goes there).
func (c *Client) UploadAttachment(ctx context.Context, mailbox, id string, a Attachment) error {
	size := int64(len(a.ContentBytes))
	if size > MaxAttachment {
		return ErrTooLarge
	}
	payload, err := json.Marshal(map[string]any{"AttachmentItem": map[string]any{
		"attachmentType": "file",
		"name":           a.Name,
		"size":           size,
		"contentType":    a.ContentType,
	}})
	if err != nil {
		return err
	}
	raw, err := c.do(ctx, http.MethodPost, c.attachmentsLink(mailbox, id)+"/createUploadSession", payload, maxMeta, "", retryThrottled)
	if err != nil {
		return err
	}
	var session struct {
		UploadURL string `json:"uploadUrl"`
	}
	if err := json.Unmarshal(raw, &session); err != nil || session.UploadURL == "" {
		return errors.New("graph: an upload session without a URL")
	}
	if !c.uploadURL(session.UploadURL) {
		return ErrForeignUpload
	}
	for start := int64(0); start < size; start += UploadChunk {
		end := min(start+UploadChunk, size)
		if err := c.putPiece(ctx, session.UploadURL, a.ContentBytes[start:end], start, size); err != nil {
			return err
		}
	}
	return nil
}

// uploadURL says link may be given an attachment's pieces: https, on
// Graph's host or Exchange's.
func (c *Client) uploadURL(link string) bool {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" {
		return false
	}
	base, err := url.Parse(c.base)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Host)
	if host == strings.ToLower(base.Host) {
		return true
	}
	for _, h := range uploadHosts {
		if host == h {
			return true
		}
	}
	return false
}

// putPiece sends one piece of an upload, again only after a throttle.
func (c *Client) putPiece(ctx context.Context, link string, piece []byte, start, total int64) error {
	for attempt := 1; ; attempt++ {
		err := c.putOnce(ctx, link, piece, start, total)
		if err == nil {
			return nil
		}
		var refused *Error
		if !errors.As(err, &refused) || refused.Status != http.StatusTooManyRequests || attempt >= maxAttempts {
			return err
		}
		wait := time.Duration(1<<(attempt-1)) * time.Second
		if refused.RetryAfter > 0 {
			wait = refused.RetryAfter
		}
		if wait > maxRetryWait {
			return err
		}
		if err := c.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

func (c *Client) putOnce(ctx context.Context, link string, piece []byte, start, total int64) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, link, bytes.NewReader(piece))
	if err != nil {
		return errors.New("graph: a link that is not a URL")
	}
	req.ContentLength = int64(len(piece))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(start+int64(len(piece))-1, 10)+"/"+strconv.FormatInt(total, 10))
	// A redirect is not followed: the piece goes only where uploadURL
	// allowed (a 3xx is an answer like any other refusal).
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		// Without the URL: it carries the session's authorization.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("graph: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 == 2 {
		return nil
	}
	return refusal(resp, raw)
}

// SendDraft sends the draft id. A Refused error says it was not sent; any
// other error leaves it unknown.
func (c *Client) SendDraft(ctx context.Context, mailbox, id string) error {
	_, err := c.do(ctx, http.MethodPost, c.user(mailbox)+"/messages/"+url.PathEscape(id)+"/send", nil, maxMeta, "", retryThrottled)
	return err
}

// DeleteDraft deletes the draft id for good (a draft deleted, or one
// SkyMail could not finish or send): Graph's permanentDelete (v1.0,
// Mail.ReadWrite) puts it in Recoverable Items' purges, out of every
// client's reach, where a plain DELETE would move it to Deleted Items for
// anyone opening info@ in Outlook. Asking again is safe: one that is gone
// already is not an error. Only drafts are deleted: SkyMail deletes no
// message (ADR-0100).
func (c *Client) DeleteDraft(ctx context.Context, mailbox, id string) error {
	_, err := c.do(ctx, http.MethodPost, c.user(mailbox)+"/messages/"+url.PathEscape(id)+"/permanentDelete", nil, maxMeta, "", retryIdempotent)
	var refused *Error
	if errors.As(err, &refused) && refused.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// The ways to answer a message: Graph's createReply, createReplyAll and
// createForward (SPEC §7.1, ticket 16).
const (
	Reply    = "createReply"
	ReplyAll = "createReplyAll"
	Forward  = "createForward"
)

// ErrNotAResponse is a way to answer that is not Reply, ReplyAll or Forward.
var ErrNotAResponse = errors.New("graph: not a way to answer a message")

// originalSelect is what a reply or a forward is made from (the quote's
// header lines included; never bccRecipients).
const originalSelect = "subject,from,replyTo,toRecipients,ccRecipients,sentDateTime"

// Original is what a reply or a forward of the message id is made from:
// its subject, From, Reply-To, To, Cc and when it was sent. ErrGone when it
// is no longer in the mailbox.
func (c *Client) Original(ctx context.Context, mailbox, id string) (Message, error) {
	raw, err := c.get(ctx, c.user(mailbox)+"/messages/"+url.PathEscape(id)+"?$select="+originalSelect, maxMeta, "")
	if err != nil {
		return Message{}, err
	}
	var m Message
	if err := json.Unmarshal(raw, &m); err != nil {
		return Message{}, errors.New("graph: a message that is not JSON")
	}
	return m, nil
}

// ErrDraftUnread is a reply's or a forward's draft Graph made but whose id
// was not read from its answer: the draft is in Drafts, and nobody knows
// which it is.
var ErrDraftUnread = errors.New("graph: the new draft's id was not read")

// CreateResponse writes a draft answering the message id (Reply, ReplyAll
// or Forward) from from, written out (D2: without it the draft goes out as
// the mailbox), and answers the draft's id. Exchange writes In-Reply-To and
// References; a forward carries the original's attachments, a reply its
// inline ones. Graph answers with the whole draft (the original quoted in
// it); only its id is read, as it comes, the rest never held: an answer
// that breaks off before the id is ErrDraftUnread (the draft may be there).
func (c *Client) CreateResponse(ctx context.Context, mailbox, id, kind string, from Recipient) (string, error) {
	switch kind {
	case Reply, ReplyAll, Forward:
	default:
		return "", ErrNotAResponse
	}
	payload, err := json.Marshal(map[string]any{"message": map[string]any{"from": from}})
	if err != nil {
		return "", err
	}
	link := c.user(mailbox) + "/messages/" + url.PathEscape(id) + "/" + kind
	var draftID string
	err = c.retrying(ctx, retryThrottled, func() (string, error) {
		resp, cancel, token, err := c.send(ctx, http.MethodPost, link, payload, "", "application/json", requestTimeout)
		if err != nil {
			return token, err
		}
		defer cancel()
		defer resp.Body.Close()
		draftID, err = firstID(io.LimitReader(resp.Body, MaxBody))
		return token, err
	})
	return draftID, err
}

// firstID reads a JSON object as it comes up to its "id" (a string), the
// values before it skipped, never held whole. Anything else (no id, not
// JSON, a read that breaks off) is ErrDraftUnread.
func firstID(r io.Reader) (string, error) {
	dec := json.NewDecoder(r)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", ErrDraftUnread
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return "", ErrDraftUnread
		}
		if key, _ := t.(string); key == "id" {
			var id string
			if err := dec.Decode(&id); err != nil || id == "" {
				return "", ErrDraftUnread
			}
			return id, nil
		}
		if err := skipValue(dec); err != nil {
			return "", ErrDraftUnread
		}
	}
	return "", ErrDraftUnread
}

// skipValue reads one JSON value token by token.
func skipValue(dec *json.Decoder) error {
	depth := 0
	for {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		switch t {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return nil
		}
	}
}

// DraftChange is what a draft is set to. Every field is written, an empty
// list too (none of the recipients Graph put on the draft stays unless it
// is here), but the body when there is none (a save that does not change
// it).
type DraftChange struct {
	ToRecipients                  []Recipient        `json:"toRecipients"`
	CcRecipients                  []Recipient        `json:"ccRecipients"`
	BccRecipients                 []Recipient        `json:"bccRecipients"`
	Subject                       string             `json:"subject"`
	Body                          *ItemBody          `json:"body,omitempty"`
	Importance                    string             `json:"importance"`
	SingleValueExtendedProperties []ExtendedProperty `json:"singleValueExtendedProperties"`
}

// draftSelect is what a saved draft is sent with, and whether it is still
// a draft.
const draftSelect = "isDraft,from,toRecipients,ccRecipients,bccRecipients,subject,importance"

// DraftState is the item id as info@ has it now: whether it is a draft,
// its from, recipients, subject and importance (ticket 17: a saved draft
// is sent as Graph has it, and deleted only while it is a draft). ErrGone
// when it is not there.
func (c *Client) DraftState(ctx context.Context, mailbox, id string) (Message, error) {
	raw, err := c.get(ctx, c.user(mailbox)+"/messages/"+url.PathEscape(id)+"?$select="+draftSelect, maxMeta, "")
	if err != nil {
		return Message{}, err
	}
	var m Message
	if err := json.Unmarshal(raw, &m); err != nil {
		return Message{}, errors.New("graph: a message that is not JSON")
	}
	return m, nil
}

// SetSendID writes the send UUID on the draft id (a draft saved earlier,
// sent now), nothing else.
func (c *Client) SetSendID(ctx context.Context, mailbox, id, sendID string) error {
	payload, err := json.Marshal(map[string]any{"singleValueExtendedProperties": []ExtendedProperty{{ID: SendIDProperty, Value: sendID}}})
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPatch, c.user(mailbox)+"/messages/"+url.PathEscape(id), payload, discard, "", retryIdempotent)
	return err
}

// MaxJSONRequest bounds the JSON SkyMail sends Graph in one request:
// Graph takes 4 MB a request, its headers (the token) included; a larger
// one is refused (413).
const MaxJSONRequest = 4_000_000 - 64<<10

// SetBody sets the draft id's body, nothing else (ticket 24: a saved
// draft's quote goes below its body just before it is sent, and comes off
// again when the send fails). A PATCH: tried again as a GET is.
func (c *Client) SetBody(ctx context.Context, mailbox, id string, body ItemBody) error {
	payload, err := bodyPayload(body)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPatch, c.user(mailbox)+"/messages/"+url.PathEscape(id), payload, discard, "", retryIdempotent)
	return err
}

// BodyRequestSize is the size of SetBody's request for body, as Graph
// counts it against MaxJSONRequest.
func BodyRequestSize(body ItemBody) int {
	payload, _ := bodyPayload(body)
	return len(payload)
}

func bodyPayload(body ItemBody) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]ItemBody{"body": body}); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// UpdateDraft sets the draft id to d (a PATCH: the same again changes
// nothing more, so it is tried again as a GET is). Graph answers with the
// whole message, which is not read. The extended properties d does not
// name (In-Reply-To, References) stay.
func (c *Client) UpdateDraft(ctx context.Context, mailbox, id string, d DraftChange) error {
	for _, list := range []*[]Recipient{&d.ToRecipients, &d.CcRecipients, &d.BccRecipients} {
		if *list == nil {
			*list = []Recipient{}
		}
	}
	if d.SingleValueExtendedProperties == nil {
		d.SingleValueExtendedProperties = []ExtendedProperty{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(d); err != nil {
		return err
	}
	payload := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	_, err := c.do(ctx, http.MethodPatch, c.user(mailbox)+"/messages/"+url.PathEscape(id), payload, discard, "", retryIdempotent)
	return err
}

// DeleteAttachment takes the attachment off the draft messageID; one that
// is gone already is not an error.
func (c *Client) DeleteAttachment(ctx context.Context, mailbox, messageID, attachmentID string) error {
	_, err := c.do(ctx, http.MethodDelete, c.attachmentsLink(mailbox, messageID)+"/"+url.PathEscape(attachmentID), nil, maxMeta, "", retryIdempotent)
	var refused *Error
	if errors.As(err, &refused) && refused.Status == http.StatusNotFound {
		return nil
	}
	return err
}
