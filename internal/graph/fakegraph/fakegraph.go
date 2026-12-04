// Package fakegraph is an in-memory info@ mailbox that answers Microsoft
// Graph's mail API as SkyMail uses it (SKYMAIL_GRAPH=fake; SPEC §3.5,
// ADR-0100 decision 10). The sandbox and every test run against it; the real
// mailbox is production's alone.
//
// It speaks HTTP through an in-process transport (Client), so the real
// graph.Client code runs against it, and it keeps the behaviour the tenant
// trial found (SPEC §2):
//
//   - the mailbox's aliases may send (from = alias); any other from is
//     ErrorSendAsDenied;
//   - a reply or forward created without a from goes out from the mailbox
//     itself (D2), with a new conversationId and In-Reply-To set (D2);
//   - a message sent to the mailbox or one of its aliases is delivered back
//     into its Inbox: the alias stays in To/Cc, a Bcc leaves no address in
//     any header, only X-MS-Exchange-Organization-Recipient-P2-Type: Bcc (D3);
//   - the sent copy keeps SkyMail's extended properties (the send UUID); the
//     delivered copy has none of them.
//
// Drafts, attachments (at most 3 MB each directly; an upload session for
// 3–150 MB), sendMail, send, createReply, createReplyAll and createForward
// work as in Graph, as do the list query the reader makes and its
// $select/$expand/$top/$skip. Deliver puts a message from outside in the
// mailbox; FailNext makes the next requests fail (429, 503 …);
// DeliveryDelay orders a send's sent and delivered copies.
package fakegraph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
)

// Host is the fake's host name; BaseURL its Graph root.
const (
	Host    = "graph.fake.invalid"
	BaseURL = "https://" + Host + "/v1.0"
)

// Graph's size limits the fake keeps.
const (
	// MaxDirectAttachment is the largest attachment added in one request.
	MaxDirectAttachment = 3 << 20
	// MaxUploadAttachment is the largest an upload session takes.
	MaxUploadAttachment = 150 << 20
	// MaxMessage is the largest message sent.
	MaxMessage = 25 << 20
	// maxRequest bounds a JSON request body (Graph's 4 MB).
	maxRequest = 4 << 20
)

var wellKnown = []string{graph.FolderInbox, graph.FolderSentItems, graph.FolderDrafts, graph.FolderOutbox, graph.FolderJunk, graph.FolderDeleted, graph.FolderArchive}

// FolderID is the id the fake gives a well-known folder.
func FolderID(name string) string { return "fake-folder-" + name }

// Server is the fake mailbox. Make it with New.
type Server struct {
	mu       sync.Mutex
	mailbox  string
	domain   string
	aliases  map[string]bool
	now      func() time.Time
	seq      int
	items    map[string]*item
	uploads  map[string]*upload
	failures []failure
	requests []Request
	// delay is how long after its sent copy a send's delivered copy is
	// received.
	delay time.Duration
	// ignoreFrom: sends go out from the mailbox whatever their from says.
	ignoreFrom bool
	// attachmentPage: a message's attachment list comes in pages of this
	// many (0: one page).
	attachmentPage int
	// folders are the folders added beyond the well-known ones (AddFolder);
	// unsized the folders that answer no size (Unsized).
	folders []*folder
	unsized map[string]bool
	// listNoSizes: folder lists do not expand the size property (each
	// folder's own GET still does). listRejectsExpand: a folder list asked
	// to $expand is refused (400), as Graph may for a collection.
	listNoSizes       bool
	listRejectsExpand bool
	// graphLikeIDs: new attachments get ids as Graph's are, base64 with
	// "+", "/" and "=" in them.
	graphLikeIDs bool
}

// folder is a folder AddFolder made: its parent (empty: the top level),
// whether it is hidden, and the bytes it holds beyond its messages.
type folder struct {
	id, name, parent string
	hidden, search   bool
	extra            int64
}

// AddFolder adds a folder under parent (a FolderID or AddFolder's id;
// empty: the top level) holding extra bytes beyond its messages, and
// answers its id. A hidden one is listed only with includeHiddenFolders.
func (s *Server) AddFolder(parent, name string, hidden bool, extra int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := "fake-folder-x" + strconv.Itoa(len(s.folders)+1)
	s.folders = append(s.folders, &folder{id: id, name: name, parent: parent, hidden: hidden, extra: extra})
	return id
}

// AddSearchFolder adds a search folder (mailSearchFolder) under parent: a
// view of other folders' messages, which answers a size (theirs) too.
func (s *Server) AddSearchFolder(parent, name string, size int64) string {
	id := s.AddFolder(parent, name, false, size)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.folders[len(s.folders)-1].search = true
	return id
}

// ListNoSizes makes folder lists answer without the size property, as a
// Graph that expands it only on a folder's own GET would.
func (s *Server) ListNoSizes(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listNoSizes = on
}

// ListRejectsExpand makes a folder list asked to $expand answer 400.
func (s *Server) ListRejectsExpand(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listRejectsExpand = on
}

// sizeProperty is folder f's PidTagMessageSizeExtended as Graph answers an
// $expand of it (the tag in lower case, no leading zero); nil when f
// answers none or expand does not ask for it.
func (s *Server) sizeProperty(f *folder, expand string) []map[string]string {
	if !strings.Contains(expand, "singleValueExtendedProperties") || !strings.Contains(expand, graph.FolderSizeProperty) || s.unsized[f.id] {
		return nil
	}
	return []map[string]string{{"id": "Long 0xe08", "value": strconv.FormatInt(s.folderBytes(f), 10)}}
}

// Unsized makes folder id answer without its size (PidTagMessageSizeExtended).
func (s *Server) Unsized(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unsized == nil {
		s.unsized = map[string]bool{}
	}
	s.unsized[id] = true
}

// allFolders are the well-known folders (top level) and the added ones.
func (s *Server) allFolders() []*folder {
	out := make([]*folder, 0, len(wellKnown)+len(s.folders))
	for _, name := range wellKnown {
		out = append(out, &folder{id: FolderID(name), name: name})
	}
	return append(out, s.folders...)
}

// folderBytes is what folder f holds: its messages (subject, body and
// attachments) and its extra bytes.
func (s *Server) folderBytes(f *folder) int64 {
	n := f.extra
	for _, it := range s.items {
		if it.msg.ParentFolderID != f.id {
			continue
		}
		if it.msg.Subject != nil {
			n += int64(len(*it.msg.Subject))
		}
		if it.msg.Body != nil {
			n += int64(len(it.msg.Body.Content))
		}
		for _, a := range it.attachments {
			n += int64(len(a.ContentBytes))
		}
	}
	return n
}

// listFolders answers the folders under parent (empty: the top level),
// hidden ones only with includeHiddenFolders=true, $top at a time with a
// next link ($skiptoken: how many were answered before).
func (s *Server) listFolders(w http.ResponseWriter, r *http.Request, parent string) {
	q := r.URL.Query()
	if s.listRejectsExpand && q.Get("$expand") != "" {
		graphError(w, http.StatusBadRequest, "BadRequest", "Query option 'Expand' is not allowed.")
		return
	}
	hidden := q.Get("includeHiddenFolders") == "true"
	all := s.allFolders()
	var list []map[string]any
	for _, f := range all {
		if f.parent != parent || (f.hidden && !hidden) {
			continue
		}
		children := 0
		for _, c := range all {
			if c.parent == f.id && (!c.hidden || hidden) {
				children++
			}
		}
		entry := map[string]any{"id": f.id, "displayName": f.name, "childFolderCount": children, "isHidden": f.hidden}
		if f.search {
			entry["@odata.type"] = "#microsoft.graph.mailSearchFolder"
		}
		if p := s.sizeProperty(f, q.Get("$expand")); p != nil && !s.listNoSizes {
			entry["singleValueExtendedProperties"] = p
		}
		list = append(list, entry)
	}
	skip, _ := strconv.Atoi(q.Get("$skiptoken"))
	top, err := strconv.Atoi(q.Get("$top"))
	if err != nil || top <= 0 {
		top = 10 // Graph's default page of folders
	}
	page := list[min(skip, len(list)):min(skip+top, len(list))]
	out := map[string]any{"value": page}
	if skip+top < len(list) {
		next := r.URL.Query()
		next.Set("$skiptoken", strconv.Itoa(skip+top))
		out["@odata.nextLink"] = BaseURL + strings.TrimPrefix(r.URL.EscapedPath(), "/v1.0") + "?" + next.Encode()
	}
	writeJSON(w, http.StatusOK, out)
}

type item struct {
	seq         int
	msg         graph.Message
	attachments []graph.Attachment
}

type upload struct {
	messageID string
	att       graph.Attachment
	data      []byte
	total     int64
}

type failure struct {
	status     int
	code       string
	retryAfter string
	// suffix: only a request whose path ends with it fails ("": any).
	suffix string
}

// Request is a request the fake served, for tests.
type Request struct {
	Method string
	Path   string
	Query  url.Values
	// Prefer are the request's preferences, one by one.
	Prefer  []string
	HasAuth bool
	// Body is a JSON request's body (not an upload's pieces).
	Body []byte
}

// Option changes a Server.
type Option func(*Server)

// WithClock reads the time from now.
func WithClock(now func() time.Time) Option { return func(s *Server) { s.now = now } }

// WithAliases makes only these addresses aliases of the mailbox; without
// it, every address on the mailbox's domain is one (the sandbox: no alias
// wizard runs against the fake).
func WithAliases(aliases ...string) Option {
	return func(s *Server) {
		s.aliases = map[string]bool{}
		for _, a := range aliases {
			s.aliases[strings.ToLower(a)] = true
		}
	}
}

// New is an empty mailbox (mailbox is its primary address).
func New(mailbox string, opts ...Option) *Server {
	mailbox = strings.ToLower(mailbox)
	_, domain, _ := strings.Cut(mailbox, "@")
	s := &Server{
		mailbox: mailbox,
		domain:  domain,
		now:     time.Now,
		items:   map[string]*item{},
		uploads: map[string]*upload{},
		delay:   time.Second,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Client is an http.Client that reaches the fake in-process; any other host
// does not answer.
func (s *Server) Client() *http.Client { return &http.Client{Transport: transport{s}} }

// Graph is a graph.Client of the fake.
func (s *Server) Graph(opts ...graph.Option) *graph.Client {
	return graph.NewClient(BaseURL, graph.StaticToken("fake"), s.Client(), opts...)
}

type transport struct{ s *Server }

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != Host {
		return nil, fmt.Errorf("fakegraph: no route to host")
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	t.s.ServeHTTP(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

// FailNext makes the next count requests fail with status and Graph's error
// code, with a Retry-After header when retryAfter is not "".
func (s *Server) FailNext(count, status int, code, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for range count {
		s.failures = append(s.failures, failure{status: status, code: code, retryAfter: retryAfter})
	}
}

// FailNextOn is FailNext for the next count requests whose path ends with
// suffix (such as "/send" or "/createUploadSession"); the others pass.
func (s *Server) FailNextOn(suffix string, count, status int, code, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for range count {
		s.failures = append(s.failures, failure{status: status, code: code, retryAfter: retryAfter, suffix: suffix})
	}
}

// DeliveryDelay sets how long after its sent copy a send's delivered copy
// is received: a second unless set. Graph does not order the two copies.
// At 0 both have the same second and the delivered copy is listed first;
// below 0 the delivered copy is received before the sent copy.
func (s *Server) DeliveryDelay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delay = d.Truncate(time.Second)
}

// PageAttachments lists a message's attachments n at a time, the next page
// behind @odata.nextLink, as Graph may (0: all in one page).
func (s *Server) PageAttachments(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attachmentPage = n
}

// GraphLikeAttachmentIDs gives the attachments added from now on ids as
// Graph's are: base64, "+", "/" and "=" in them (a route that takes one in
// its path gets it percent-encoded).
func (s *Server) GraphLikeAttachmentIDs(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.graphLikeIDs = on
}

// IgnoreFrom makes sends go out from the mailbox itself whatever their
// from says, as Graph would if Microsoft changed what sending as an alias
// does (undocumented; the reader's check of every send catches it).
func (s *Server) IgnoreFrom(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ignoreFrom = on
}

// Requests are the requests served so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// IsAlias says whether address may be sent from: the mailbox or an alias.
func (s *Server) IsAlias(address string) bool {
	address = strings.ToLower(strings.TrimSpace(address))
	if address == s.mailbox {
		return true
	}
	if s.aliases != nil {
		return s.aliases[address]
	}
	return strings.HasSuffix(address, "@"+s.domain)
}

// Inbound is a message from outside that Deliver puts in the mailbox.
type Inbound struct {
	From    graph.EmailAddress
	To, Cc  []graph.EmailAddress
	ReplyTo []graph.EmailAddress
	// Bcc: the mailbox was a Bcc recipient; only the P2-Type header says so.
	Bcc               bool
	Subject           string
	HTML              string
	InternetMessageID string
	InReplyTo         string
	References        []string
	// SCL is Exchange's spam confidence level; nil leaves it out.
	SCL         *int
	Importance  string
	Attachments []graph.Attachment
	// Folder is a well-known folder: inbox, or junkemail when SCL is 5 or
	// more.
	Folder     string
	ReceivedAt time.Time
	// Properties are extended properties the delivered message carries
	// besides the ones above: a forged one, for tests.
	Properties []graph.ExtendedProperty
}

// Deliver puts a message from outside in the mailbox and returns its id.
func (s *Server) Deliver(in Inbound) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := in.ReceivedAt
	if at.IsZero() {
		at = s.now()
	}
	at = at.UTC().Truncate(time.Second)
	folder := in.Folder
	if folder == "" {
		folder = graph.FolderInbox
		if in.SCL != nil && *in.SCL >= 5 {
			folder = graph.FolderJunk
		}
	}
	mid := in.InternetMessageID
	if mid == "" {
		mid = newMessageID()
	}
	m := graph.Message{
		InternetMessageID: mid,
		ReceivedDateTime:  &at,
		SentDateTime:      &at,
		IsDraft:           ptr(false),
		ParentFolderID:    FolderID(folder),
		ConversationID:    uuid.NewString(),
		Subject:           ptr(in.Subject),
		From:              &graph.Recipient{EmailAddress: in.From},
		Sender:            &graph.Recipient{EmailAddress: in.From},
		ToRecipients:      recipients(in.To),
		CcRecipients:      recipients(in.Cc),
		ReplyTo:           recipients(in.ReplyTo),
		Body:              &graph.ItemBody{ContentType: "html", Content: in.HTML},
		BodyPreview:       preview(graph.HTMLText(in.HTML)),
		Importance:        importance(in.Importance),
		HasAttachments:    ptr(len(in.Attachments) > 0),
		IsRead:            ptr(false),
	}
	headers := []graph.Header{{Name: "Message-ID", Value: mid}}
	if in.InReplyTo != "" {
		headers = append(headers, graph.Header{Name: graph.HeaderInReplyTo, Value: in.InReplyTo})
		m.SingleValueExtendedProperties = append(m.SingleValueExtendedProperties, graph.ExtendedProperty{ID: graph.InReplyToProperty, Value: in.InReplyTo})
	}
	if len(in.References) > 0 {
		refs := strings.Join(in.References, " ")
		headers = append(headers, graph.Header{Name: graph.HeaderReferences, Value: refs})
		m.SingleValueExtendedProperties = append(m.SingleValueExtendedProperties, graph.ExtendedProperty{ID: graph.ReferencesProperty, Value: refs})
	}
	if in.Bcc {
		headers = append(headers, graph.Header{Name: graph.HeaderP2Type, Value: "Bcc"})
	}
	if in.SCL != nil {
		headers = append(headers, graph.Header{Name: graph.HeaderSCL, Value: strconv.Itoa(*in.SCL)})
		m.SingleValueExtendedProperties = append(m.SingleValueExtendedProperties, graph.ExtendedProperty{ID: graph.SCLProperty, Value: strconv.Itoa(*in.SCL)})
	}
	m.InternetMessageHeaders = headers
	m.SingleValueExtendedProperties = append(m.SingleValueExtendedProperties, in.Properties...)
	return s.add(m, s.attachmentsOf(in.Attachments))
}

// Remove takes an item out of the mailbox, as someone deleting it for good
// in Outlook; false when there is none.
func (s *Server) Remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return false
	}
	delete(s.items, id)
	return true
}

// Move puts an item in another well-known folder; its id stays (immutable
// ids).
func (s *Server) Move(id, folder string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if ok {
		it.msg.ParentFolderID = FolderID(folder)
	}
	return ok
}

// Change changes the item id as someone else would (Outlook on info@, or
// Exchange): fn gets its message.
func (s *Server) Change(id string, fn func(*graph.Message)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if ok {
		fn(&it.msg)
	}
	return ok
}

// Message is an item as stored, attachments included.
func (s *Server) Message(id string) (graph.Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[id]
	if !ok {
		return graph.Message{}, false
	}
	m := it.msg
	m.Attachments = slices.Clone(it.attachments)
	return m, true
}

// Messages are every item, in the order they came.
func (s *Server) Messages() []graph.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*item, 0, len(s.items))
	for _, it := range s.items {
		list = append(list, it)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].seq < list[j].seq })
	out := make([]graph.Message, len(list))
	for i, it := range list {
		out[i] = it.msg
		out[i].Attachments = slices.Clone(it.attachments)
	}
	return out
}

// add stores m under a new id; s.mu is held.
func (s *Server) add(m graph.Message, attachments []graph.Attachment) string {
	s.seq++
	m.ID = fmt.Sprintf("fake-item-%06d", s.seq)
	s.items[m.ID] = &item{seq: s.seq, msg: m, attachments: attachments}
	return m.ID
}

func (s *Server) attachmentsOf(in []graph.Attachment) []graph.Attachment {
	out := make([]graph.Attachment, 0, len(in))
	for _, a := range in {
		s.seq++
		a.ODataType = graph.FileAttachmentType
		a.ID = fmt.Sprintf("fake-attachment-%06d", s.seq)
		if s.graphLikeIDs {
			a.ID = fmt.Sprintf("AAMkAGI2+fake/attachment%06d=", s.seq)
		}
		a.Size = int64(len(a.ContentBytes))
		out = append(out, a)
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func recipients(addresses []graph.EmailAddress) []graph.Recipient {
	out := make([]graph.Recipient, len(addresses))
	for i, a := range addresses {
		out[i] = graph.Recipient{EmailAddress: a}
	}
	return out
}

func importance(v string) string {
	switch v {
	case "low", "high":
		return v
	}
	return "normal"
}

func preview(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > 255 {
		return string(r[:255])
	}
	return text
}

func newMessageID() string { return "<" + uuid.NewString() + "@fake.skymail.invalid>" }

// graphError writes Graph's error JSON. Like Graph's, the message may quote
// an address: a client must not pass it on.
func graphError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ServeHTTP answers Graph's mail API for the one mailbox.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var prefer []string
	for _, v := range r.Header.Values("Prefer") {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				prefer = append(prefer, p)
			}
		}
	}
	req := Request{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(),
		Prefer: prefer, HasAuth: r.Header.Get("Authorization") != "",
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") && r.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, maxRequest+1))
		r.Body = io.NopCloser(bytes.NewReader(raw))
		req.Body = raw
	}
	s.requests = append(s.requests, req)
	for i, f := range s.failures {
		if !strings.HasSuffix(r.URL.Path, f.suffix) {
			continue
		}
		s.failures = slices.Delete(s.failures, i, i+1)
		if f.retryAfter != "" {
			w.Header().Set("Retry-After", f.retryAfter)
		}
		graphError(w, f.status, f.code, "injected failure")
		return
	}
	if token, ok := strings.CutPrefix(r.URL.Path, "/_upload/"); ok {
		s.uploadChunk(w, r, token)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || len(r.Header.Get("Authorization")) == len("Bearer ") {
		graphError(w, http.StatusUnauthorized, "InvalidAuthenticationToken", "Access token is empty.")
		return
	}
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/v1.0/users/")
	if !ok {
		graphError(w, http.StatusBadRequest, "BadRequest", "Unsupported path.")
		return
	}
	var parts []string
	for _, p := range strings.Split(rest, "/") {
		u, err := url.PathUnescape(p)
		if err != nil {
			graphError(w, http.StatusBadRequest, "BadRequest", "Malformed path.")
			return
		}
		parts = append(parts, u)
	}
	if !strings.EqualFold(parts[0], s.mailbox) {
		// The application's RBAC scope holds only the one mailbox.
		graphError(w, http.StatusForbidden, "ErrorAccessDenied", "Access is denied. Check credentials and try again.")
		return
	}
	parts = parts[1:]
	switch {
	case len(parts) == 1 && parts[0] == "messages" && r.Method == http.MethodGet:
		s.list(w, r)
	case len(parts) == 1 && parts[0] == "messages" && r.Method == http.MethodPost:
		s.createDraft(w, r)
	case len(parts) == 1 && parts[0] == "sendMail" && r.Method == http.MethodPost:
		s.sendMail(w, r)
	case len(parts) == 1 && parts[0] == "mailFolders" && r.Method == http.MethodGet:
		s.listFolders(w, r, "")
	case len(parts) == 3 && parts[0] == "mailFolders" && parts[2] == "childFolders" && r.Method == http.MethodGet:
		s.listFolders(w, r, s.folderID(parts[1]))
	case len(parts) == 2 && parts[0] == "mailFolders" && r.Method == http.MethodGet:
		s.folder(w, r, parts[1])
	case len(parts) >= 2 && parts[0] == "messages":
		s.message(w, r, parts[1], parts[2:])
	default:
		graphError(w, http.StatusBadRequest, "BadRequest", "Unsupported request.")
	}
}

// folderID is the id of the folder name names (a well-known name or an
// id); "" when there is none.
func (s *Server) folderID(name string) string {
	for _, known := range wellKnown {
		if strings.EqualFold(name, known) {
			return FolderID(known)
		}
	}
	for _, f := range s.allFolders() {
		if f.id == name {
			return f.id
		}
	}
	return ""
}

// folder answers one folder; asked to expand the size property
// (singleValueExtendedProperties, Long 0x0E08), with its size.
func (s *Server) folder(w http.ResponseWriter, r *http.Request, name string) {
	id := s.folderID(name)
	for _, f := range s.allFolders() {
		if f.id != id || id == "" {
			continue
		}
		out := map[string]any{"id": f.id, "displayName": f.name}
		if p := s.sizeProperty(f, r.URL.Query().Get("$expand")); p != nil {
			out["singleValueExtendedProperties"] = p
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The specified object was not found in the store.")
}

func (s *Server) message(w http.ResponseWriter, r *http.Request, id string, rest []string) {
	it, ok := s.items[id]
	if !ok {
		graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The specified object was not found in the store.")
		return
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		out, err := s.render(it, r)
		if err != nil {
			graphError(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	case len(rest) == 0 && r.Method == http.MethodPatch:
		s.patch(w, r, it)
	case len(rest) == 0 && r.Method == http.MethodDelete:
		// Someone deleting it in Outlook (the tests): gone. SkyMail deletes
		// only drafts, with permanentDelete.
		delete(s.items, id)
		w.WriteHeader(http.StatusNoContent)
	case len(rest) == 1 && rest[0] == "permanentDelete" && r.Method == http.MethodPost:
		// Recoverable Items' purges: out of the mailbox's folders.
		delete(s.items, id)
		w.WriteHeader(http.StatusNoContent)
	case len(rest) == 1 && rest[0] == "send" && r.Method == http.MethodPost:
		if !it.msg.Draft() {
			graphError(w, http.StatusBadRequest, "ErrorInvalidOperation", "Only a draft can be sent.")
			return
		}
		if status, code := s.deliver(it.msg, it.attachments, true); status != 0 {
			graphError(w, status, code, "The message was not sent.")
			return
		}
		delete(s.items, id)
		w.WriteHeader(http.StatusAccepted)
	case len(rest) == 1 && (rest[0] == "createReply" || rest[0] == "createReplyAll" || rest[0] == "createForward") && r.Method == http.MethodPost:
		s.createResponse(w, r, it, rest[0])
	case len(rest) == 1 && rest[0] == "attachments" && r.Method == http.MethodGet:
		list := make([]graph.Attachment, len(it.attachments))
		for i, a := range it.attachments {
			a.ContentBytes = nil
			list[i] = a
		}
		body := map[string]any{"value": list}
		if n := s.attachmentPage; n > 0 {
			skip, _ := strconv.Atoi(r.URL.Query().Get("$skip"))
			skip = min(max(skip, 0), len(list))
			body["value"] = list[skip:min(skip+n, len(list))]
			if skip+n < len(list) {
				next := *r.URL
				nq := next.Query()
				nq.Set("$skip", strconv.Itoa(skip+n))
				next.RawQuery = nq.Encode()
				body["@odata.nextLink"] = next.String()
			}
		}
		writeJSON(w, http.StatusOK, body)
	case len(rest) == 1 && rest[0] == "attachments" && r.Method == http.MethodPost:
		s.addAttachment(w, r, it)
	case len(rest) == 2 && rest[0] == "attachments" && rest[1] == "createUploadSession" && r.Method == http.MethodPost:
		s.createUploadSession(w, r, it)
	case len(rest) == 2 && rest[0] == "attachments" && r.Method == http.MethodDelete:
		if !it.msg.Draft() {
			graphError(w, http.StatusBadRequest, "ErrorInvalidOperation", "Attachments are taken off drafts.")
			return
		}
		n := len(it.attachments)
		it.attachments = slices.DeleteFunc(it.attachments, func(a graph.Attachment) bool { return a.ID == rest[1] })
		if len(it.attachments) == n {
			graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The attachment was not found.")
			return
		}
		it.msg.HasAttachments = ptr(len(it.attachments) > 0)
		w.WriteHeader(http.StatusNoContent)
	case len(rest) >= 2 && rest[0] == "attachments" && r.Method == http.MethodGet:
		for _, a := range it.attachments {
			if a.ID != rest[1] {
				continue
			}
			if len(rest) == 3 && rest[2] == "$value" {
				w.Header().Set("Content-Type", a.ContentType)
				_, _ = w.Write(a.ContentBytes)
				return
			}
			writeJSON(w, http.StatusOK, a)
			return
		}
		graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The attachment was not found.")
	default:
		graphError(w, http.StatusBadRequest, "BadRequest", "Unsupported request.")
	}
}

var (
	filterPattern = regexp.MustCompile(`^receivedDateTime ge (\S+)$`)
	orderPattern  = regexp.MustCompile(`^receivedDateTime( (asc|desc))?$`)
	expandPattern = regexp.MustCompile(`^singleValueExtendedProperties\(\$filter=(id eq '[^']*'(?: or id eq '[^']*')*)\)$`)
	expandID      = regexp.MustCompile(`id eq '([^']*)'`)
)

// list answers GET /messages: every folder, drafts included, as Graph.
func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var since *time.Time
	if f := q.Get("$filter"); f != "" {
		m := filterPattern.FindStringSubmatch(f)
		if m == nil {
			graphError(w, http.StatusBadRequest, "ErrorInvalidUrlQueryFilter", "The fake reads only receivedDateTime ge <time>.")
			return
		}
		t, err := time.Parse(time.RFC3339, m[1])
		if err != nil {
			graphError(w, http.StatusBadRequest, "ErrorInvalidUrlQueryFilter", "A time that does not read.")
			return
		}
		since = &t
	}
	desc := false
	if o := q.Get("$orderby"); o != "" {
		m := orderPattern.FindStringSubmatch(o)
		if m == nil {
			graphError(w, http.StatusBadRequest, "ErrorInvalidProperty", "The fake orders only by receivedDateTime.")
			return
		}
		desc = m[2] == "desc"
	}
	top, skip := 10, 0
	if v := q.Get("$top"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			graphError(w, http.StatusBadRequest, "BadRequest", "$top is 1 to 1000.")
			return
		}
		top = n
	}
	if v := q.Get("$skip"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			graphError(w, http.StatusBadRequest, "BadRequest", "$skip is a count.")
			return
		}
		skip = n
	}
	var list []*item
	for _, it := range s.items {
		if since != nil && it.msg.ReceivedDateTime.Before(*since) {
			continue
		}
		list = append(list, it)
	}
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if !a.msg.ReceivedDateTime.Equal(*b.msg.ReceivedDateTime) {
			return a.msg.ReceivedDateTime.Before(*b.msg.ReceivedDateTime) != desc
		}
		return a.seq < b.seq
	})
	page := []map[string]any{}
	for i := skip; i < len(list) && i < skip+top; i++ {
		out, err := s.render(list[i], r)
		if err != nil {
			graphError(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		page = append(page, out)
	}
	body := map[string]any{"value": page}
	if skip+top < len(list) {
		next := *r.URL
		nq := next.Query()
		nq.Set("$skip", strconv.Itoa(skip+top))
		next.RawQuery = nq.Encode()
		body["@odata.nextLink"] = next.String()
	}
	writeJSON(w, http.StatusOK, body)
}

// defaultHidden are the properties Graph returns only when $select names
// them.
var defaultHidden = []string{"internetMessageHeaders", "singleValueExtendedProperties", "attachments"}

// render is an item as Graph answers it: $select, $expand of extended
// properties, and the body as text under Prefer: outlook.body-content-type="text".
func (s *Server) render(it *item, r *http.Request) (map[string]any, error) {
	m := it.msg
	q := r.URL.Query()
	if m.Body != nil && preferText(r) && strings.EqualFold(m.Body.ContentType, "html") {
		m.Body = &graph.ItemBody{ContentType: "text", Content: graph.HTMLText(m.Body.Content)}
	}
	var props []graph.ExtendedProperty
	if e := q.Get("$expand"); e != "" {
		match := expandPattern.FindStringSubmatch(e)
		if match == nil {
			return nil, fmt.Errorf("the fake expands only singleValueExtendedProperties($filter=id eq '…' or …)")
		}
		for _, want := range expandID.FindAllStringSubmatch(match[1], -1) {
			for _, p := range m.SingleValueExtendedProperties {
				if graph.SameProperty(p.ID, want[1]) {
					props = append(props, p)
				}
			}
		}
	}
	m.SingleValueExtendedProperties = nil
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var all map[string]any
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, err
	}
	out := map[string]any{"id": m.ID}
	if sel := q.Get("$select"); sel != "" {
		for _, name := range strings.Split(sel, ",") {
			name = strings.TrimSpace(name)
			if v, ok := all[name]; ok {
				out[name] = v
			} else if name == "internetMessageHeaders" || name == "bccRecipients" || name == "ccRecipients" || name == "toRecipients" {
				out[name] = []any{}
			}
		}
	} else {
		for k, v := range all {
			if !slices.Contains(defaultHidden, k) {
				out[k] = v
			}
		}
	}
	if q.Get("$expand") != "" {
		if props == nil {
			props = []graph.ExtendedProperty{}
		}
		out["singleValueExtendedProperties"] = props
	}
	return out, nil
}

func preferText(r *http.Request) bool {
	for _, v := range r.Header.Values("Prefer") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.ReplaceAll(strings.TrimSpace(part), " ", ""), `outlook.body-content-type="text"`) {
				return true
			}
		}
	}
	return false
}

// readJSON decodes a request body of at most maxRequest bytes.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	var buf bytes.Buffer
	n, _ := buf.ReadFrom(http.MaxBytesReader(w, r.Body, maxRequest+1))
	if n > maxRequest {
		graphError(w, http.StatusRequestEntityTooLarge, "RequestEntityTooLarge", "The request is larger than 4 MB.")
		return false
	}
	if n == 0 {
		return true
	}
	if err := json.Unmarshal(buf.Bytes(), v); err != nil {
		graphError(w, http.StatusBadRequest, "RequestBodyRead", "The body is not JSON.")
		return false
	}
	return true
}

// createDraft answers POST /messages: a draft in Drafts.
func (s *Server) createDraft(w http.ResponseWriter, r *http.Request) {
	var m graph.Message
	if !readJSON(w, r, &m) {
		return
	}
	for _, a := range m.Attachments {
		if len(a.ContentBytes) > MaxDirectAttachment {
			graphError(w, http.StatusRequestEntityTooLarge, "ErrorAttachmentSizeExceeded", "An attachment is larger than 3 MB.")
			return
		}
	}
	id := s.add(s.newDraft(m), s.attachmentsOf(m.Attachments))
	out, _ := s.render(s.items[id], r)
	writeJSON(w, http.StatusCreated, out)
}

// newDraft is m as a new draft; s.mu is held.
func (s *Server) newDraft(m graph.Message) graph.Message {
	now := s.now().UTC().Truncate(time.Second)
	d := graph.Message{
		InternetMessageID:             newMessageID(),
		ReceivedDateTime:              &now,
		IsDraft:                       ptr(true),
		ParentFolderID:                FolderID(graph.FolderDrafts),
		ConversationID:                uuid.NewString(),
		Subject:                       ptr(""),
		From:                          m.From,
		Sender:                        m.From,
		ToRecipients:                  m.ToRecipients,
		CcRecipients:                  m.CcRecipients,
		BccRecipients:                 m.BccRecipients,
		Body:                          m.Body,
		Importance:                    importance(m.Importance),
		IsRead:                        ptr(true),
		SingleValueExtendedProperties: m.SingleValueExtendedProperties,
		HasAttachments:                ptr(len(m.Attachments) > 0),
	}
	if m.Subject != nil {
		d.Subject = m.Subject
	}
	if d.Body == nil {
		d.Body = &graph.ItemBody{ContentType: "html"}
	}
	d.BodyPreview = preview(bodyText(d.Body))
	return d
}

func bodyText(b *graph.ItemBody) string {
	if b == nil {
		return ""
	}
	if strings.EqualFold(b.ContentType, "html") {
		return graph.HTMLText(b.Content)
	}
	return b.Content
}

// patch answers PATCH /messages/{id}: a draft's fields; of a message that
// is not a draft, only isRead.
func (s *Server) patch(w http.ResponseWriter, r *http.Request, it *item) {
	var fields map[string]json.RawMessage
	if !readJSON(w, r, &fields) {
		return
	}
	var m graph.Message
	raw, _ := json.Marshal(fields)
	if err := json.Unmarshal(raw, &m); err != nil {
		graphError(w, http.StatusBadRequest, "RequestBodyRead", "The body does not read.")
		return
	}
	draft := it.msg.Draft()
	for name := range fields {
		switch name {
		case "isRead":
			it.msg.IsRead = m.IsRead
		case "subject", "body", "toRecipients", "ccRecipients", "bccRecipients", "from", "importance", "singleValueExtendedProperties", "replyTo":
			if !draft {
				graphError(w, http.StatusBadRequest, "ErrorInvalidPropertyUpdateSentMessage", "Only a draft's "+name+" can be changed.")
				return
			}
		default:
			graphError(w, http.StatusBadRequest, "ErrorInvalidProperty", "The fake does not change "+name+".")
			return
		}
	}
	if draft {
		for name := range fields {
			switch name {
			case "subject":
				it.msg.Subject = m.Subject
			case "body":
				it.msg.Body = m.Body
				it.msg.BodyPreview = preview(bodyText(m.Body))
			case "toRecipients":
				it.msg.ToRecipients = m.ToRecipients
			case "ccRecipients":
				it.msg.CcRecipients = m.CcRecipients
			case "bccRecipients":
				it.msg.BccRecipients = m.BccRecipients
			case "replyTo":
				it.msg.ReplyTo = m.ReplyTo
			case "from":
				it.msg.From, it.msg.Sender = m.From, m.From
			case "importance":
				it.msg.Importance = importance(m.Importance)
			case "singleValueExtendedProperties":
				for _, p := range m.SingleValueExtendedProperties {
					it.msg.SingleValueExtendedProperties = slices.DeleteFunc(it.msg.SingleValueExtendedProperties,
						func(old graph.ExtendedProperty) bool { return graph.SameProperty(old.ID, p.ID) })
					it.msg.SingleValueExtendedProperties = append(it.msg.SingleValueExtendedProperties, p)
				}
			}
		}
	}
	out, _ := s.render(it, r)
	writeJSON(w, http.StatusOK, out)
}

// sendMail answers POST /sendMail: the message goes at once.
func (s *Server) sendMail(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Message         graph.Message `json:"message"`
		SaveToSentItems *bool         `json:"saveToSentItems"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	for _, a := range body.Message.Attachments {
		if len(a.ContentBytes) > MaxDirectAttachment {
			graphError(w, http.StatusRequestEntityTooLarge, "ErrorAttachmentSizeExceeded", "An attachment is larger than 3 MB.")
			return
		}
	}
	m := s.newDraft(body.Message)
	save := body.SaveToSentItems == nil || *body.SaveToSentItems
	if status, code := s.deliver(m, s.attachmentsOf(body.Message.Attachments), save); status != 0 {
		graphError(w, status, code, "The message was not sent.")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// deliver sends m: its sent copy in Sent Items (save) and, when the mailbox
// or an alias is a recipient, one copy delivered to the Inbox. It returns a
// Graph status and code when Graph would refuse; s.mu is held.
func (s *Server) deliver(m graph.Message, attachments []graph.Attachment, save bool) (int, string) {
	from := s.mailbox
	if m.From != nil && m.From.EmailAddress.Address != "" {
		from = strings.ToLower(m.From.EmailAddress.Address)
	}
	if !s.IsAlias(from) {
		return http.StatusForbidden, "ErrorSendAsDenied"
	}
	if s.ignoreFrom {
		from = s.mailbox
	}
	if len(m.ToRecipients)+len(m.CcRecipients)+len(m.BccRecipients) == 0 {
		return http.StatusBadRequest, "ErrorInvalidRecipients"
	}
	var size int64
	for _, a := range attachments {
		size += a.Size
	}
	if size > MaxMessage {
		return http.StatusRequestEntityTooLarge, "ErrorMessageSizeExceeded"
	}
	now := s.now().UTC().Truncate(time.Second)
	fromRecipient := &graph.Recipient{EmailAddress: graph.EmailAddress{Address: from}}
	if m.From != nil {
		fromRecipient = &graph.Recipient{EmailAddress: graph.EmailAddress{Name: m.From.EmailAddress.Name, Address: from}}
	}
	if m.InternetMessageID == "" {
		m.InternetMessageID = newMessageID()
	}
	addSent := func() {
		if !save {
			return
		}
		sent := m
		sent.IsDraft = ptr(false)
		sent.ParentFolderID = FolderID(graph.FolderSentItems)
		sent.From, sent.Sender = fromRecipient, fromRecipient
		sent.ReceivedDateTime, sent.SentDateTime = &now, &now
		sent.IsRead = ptr(true)
		sent.HasAttachments = ptr(len(attachments) > 0)
		sent.InternetMessageHeaders = nil
		s.add(sent, slices.Clone(attachments))
	}
	inTo, inBcc := false, false
	for _, list := range [][]graph.Recipient{m.ToRecipients, m.CcRecipients} {
		for _, a := range graph.Addresses(list) {
			if s.IsAlias(a) {
				inTo = true
			}
		}
	}
	for _, a := range graph.Addresses(m.BccRecipients) {
		if s.IsAlias(a) {
			inBcc = true
		}
	}
	if !inTo && !inBcc {
		addSent()
		return 0, ""
	}
	at := now.Add(s.delay)
	in := graph.Message{
		InternetMessageID: m.InternetMessageID,
		ReceivedDateTime:  &at,
		SentDateTime:      &now,
		IsDraft:           ptr(false),
		ParentFolderID:    FolderID(graph.FolderInbox),
		ConversationID:    m.ConversationID,
		Subject:           m.Subject,
		From:              fromRecipient,
		Sender:            fromRecipient,
		ToRecipients:      m.ToRecipients,
		CcRecipients:      m.CcRecipients,
		Body:              m.Body,
		BodyPreview:       m.BodyPreview,
		Importance:        m.Importance,
		HasAttachments:    ptr(len(attachments) > 0),
		IsRead:            ptr(false),
	}
	headers := []graph.Header{{Name: "Message-ID", Value: m.InternetMessageID}}
	// Transport carries In-Reply-To and References as headers and as their
	// MAPI properties; SkyMail's own properties stay on the sent copy.
	for _, p := range m.SingleValueExtendedProperties {
		switch {
		case graph.SameProperty(p.ID, graph.InReplyToProperty):
			headers = append(headers, graph.Header{Name: graph.HeaderInReplyTo, Value: p.Value})
			in.SingleValueExtendedProperties = append(in.SingleValueExtendedProperties, p)
		case graph.SameProperty(p.ID, graph.ReferencesProperty):
			headers = append(headers, graph.Header{Name: graph.HeaderReferences, Value: p.Value})
			in.SingleValueExtendedProperties = append(in.SingleValueExtendedProperties, p)
		}
	}
	if inBcc && !inTo {
		headers = append(headers, graph.Header{Name: graph.HeaderP2Type, Value: "Bcc"})
	}
	headers = append(headers, graph.Header{Name: graph.HeaderSCL, Value: "-1"})
	in.SingleValueExtendedProperties = append(in.SingleValueExtendedProperties, graph.ExtendedProperty{ID: graph.SCLProperty, Value: "-1"})
	in.InternetMessageHeaders = headers
	if s.delay <= 0 {
		// The delivered copy first: listed before the sent copy in the
		// second they share.
		s.add(in, slices.Clone(attachments))
		addSent()
		return 0, ""
	}
	addSent()
	s.add(in, slices.Clone(attachments))
	return 0, ""
}

// createResponse answers createReply, createReplyAll and createForward: a
// draft answering it. Without a from in the body the draft goes out from
// the mailbox itself (D2).
func (s *Server) createResponse(w http.ResponseWriter, r *http.Request, it *item, kind string) {
	if it.msg.Draft() {
		graphError(w, http.StatusBadRequest, "ErrorInvalidOperation", "A draft cannot be answered.")
		return
	}
	var body struct {
		Message      graph.Message     `json:"message"`
		Comment      string            `json:"comment"`
		ToRecipients []graph.Recipient `json:"toRecipients"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	orig := it.msg
	from := body.Message.From
	if from == nil {
		from = &graph.Recipient{EmailAddress: graph.EmailAddress{Address: s.mailbox}}
	}
	self := func(a string) bool { return s.IsAlias(a) || strings.EqualFold(a, from.EmailAddress.Address) }
	notSelf := func(list []graph.Recipient) []graph.Recipient {
		var out []graph.Recipient
		for _, r := range list {
			if !self(r.EmailAddress.Address) {
				out = append(out, r)
			}
		}
		return out
	}
	subject := ""
	if orig.Subject != nil {
		subject = *orig.Subject
	}
	d := graph.Message{From: from, Body: &graph.ItemBody{ContentType: "html",
		Content: "<div>" + body.Comment + "</div><hr>" + quoteHeader(orig) + "<div>" + bodyHTML(orig.Body) + "</div>"}}
	var attachments []graph.Attachment
	switch kind {
	case "createForward":
		d.Subject = ptr("FW: " + subject)
		d.ToRecipients = append(body.ToRecipients, body.Message.ToRecipients...)
		attachments = s.attachmentsOf(it.attachments)
	default:
		d.Subject = ptr("RE: " + subject)
		// Exchange keeps the inline images the quote shows.
		for _, a := range it.attachments {
			if a.IsInline {
				attachments = append(attachments, a)
			}
		}
		attachments = s.attachmentsOf(attachments)
		to := orig.ReplyTo
		if len(to) == 0 && orig.From != nil {
			to = []graph.Recipient{*orig.From}
		}
		if kind == "createReplyAll" {
			to = append(slices.Clone(to), notSelf(orig.ToRecipients)...)
			d.CcRecipients = notSelf(orig.CcRecipients)
		}
		d.ToRecipients = to
		refs := strings.TrimSpace(orig.Property(graph.ReferencesProperty) + " " + orig.InternetMessageID)
		d.SingleValueExtendedProperties = []graph.ExtendedProperty{
			{ID: graph.InReplyToProperty, Value: orig.InternetMessageID},
			{ID: graph.ReferencesProperty, Value: refs},
		}
	}
	draft := s.newDraft(d)
	// A reply gets a conversationId of its own (D2).
	draft.ConversationID = uuid.NewString()
	draft.HasAttachments = ptr(len(attachments) > 0)
	id := s.add(draft, attachments)
	out, _ := s.render(s.items[id], r)
	writeJSON(w, http.StatusCreated, out)
}

// quoteHeader is the original's header lines as Exchange writes them above
// the quote: on the sender's own copy its Bcc too.
func quoteHeader(m graph.Message) string {
	line := func(label string, list []graph.Recipient) string {
		if len(list) == 0 {
			return ""
		}
		return "<b>" + label + ":</b> " + strings.Join(graph.Addresses(list), "; ") + "<br>"
	}
	from := []graph.Recipient{}
	if m.From != nil {
		from = append(from, *m.From)
	}
	subject := ""
	if m.Subject != nil {
		subject = *m.Subject
	}
	return `<div id="divRplyFwdMsg"><font face="Calibri">` + line("From", from) + line("To", m.ToRecipients) +
		line("Cc", m.CcRecipients) + line("Bcc", m.BccRecipients) + "<b>Subject:</b> " + subject + "</font></div>"
}

func bodyHTML(b *graph.ItemBody) string {
	if b == nil {
		return ""
	}
	if strings.EqualFold(b.ContentType, "html") {
		return b.Content
	}
	return "<pre>" + b.Content + "</pre>"
}

// addAttachment answers POST /messages/{id}/attachments: a file attachment
// of at most 3 MB, to a draft.
func (s *Server) addAttachment(w http.ResponseWriter, r *http.Request, it *item) {
	if !it.msg.Draft() {
		graphError(w, http.StatusBadRequest, "ErrorInvalidOperation", "Attachments are added to drafts.")
		return
	}
	var a graph.Attachment
	if !readJSON(w, r, &a) {
		return
	}
	if a.ODataType != graph.FileAttachmentType || a.Name == "" {
		graphError(w, http.StatusBadRequest, "ErrorInvalidRequest", "A file attachment with a name.")
		return
	}
	if len(a.ContentBytes) > MaxDirectAttachment {
		graphError(w, http.StatusRequestEntityTooLarge, "ErrorAttachmentSizeExceeded", "An attachment is larger than 3 MB.")
		return
	}
	added := s.attachmentsOf([]graph.Attachment{a})[0]
	it.attachments = append(it.attachments, added)
	it.msg.HasAttachments = ptr(true)
	writeJSON(w, http.StatusCreated, added)
}

// createUploadSession answers POST …/attachments/createUploadSession: an
// attachment of 3 to 150 MB, uploaded in pieces to uploadUrl.
func (s *Server) createUploadSession(w http.ResponseWriter, r *http.Request, it *item) {
	if !it.msg.Draft() {
		graphError(w, http.StatusBadRequest, "ErrorInvalidOperation", "Attachments are added to drafts.")
		return
	}
	var body struct {
		AttachmentItem struct {
			AttachmentType string `json:"attachmentType"`
			Name           string `json:"name"`
			Size           int64  `json:"size"`
			ContentType    string `json:"contentType"`
			IsInline       bool   `json:"isInline"`
			ContentID      string `json:"contentId"`
		} `json:"AttachmentItem"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	a := body.AttachmentItem
	if a.AttachmentType != "file" || a.Name == "" {
		graphError(w, http.StatusBadRequest, "ErrorInvalidRequest", "A file attachment with a name.")
		return
	}
	if a.Size < MaxDirectAttachment {
		graphError(w, http.StatusBadRequest, "ErrorAttachmentSizeShouldNotBeLessThanMinimumSize", "An upload session is for 3 MB or more.")
		return
	}
	if a.Size > MaxUploadAttachment {
		graphError(w, http.StatusRequestEntityTooLarge, "ErrorAttachmentSizeExceeded", "An attachment is larger than 150 MB.")
		return
	}
	token := uuid.NewString()
	s.uploads[token] = &upload{messageID: it.msg.ID, total: a.Size, att: graph.Attachment{
		ODataType: graph.FileAttachmentType, Name: a.Name, ContentType: a.ContentType, IsInline: a.IsInline, ContentID: a.ContentID,
	}}
	writeJSON(w, http.StatusCreated, map[string]any{
		"uploadUrl":          "https://" + Host + "/_upload/" + token,
		"expirationDateTime": s.now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		"nextExpectedRanges": []string{"0-"},
	})
}

var contentRange = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+)$`)

// uploadChunk answers PUT uploadUrl: one piece, in order. The upload URL
// carries its own authorization; a request with an Authorization header is
// refused, as Graph's.
func (s *Server) uploadChunk(w http.ResponseWriter, r *http.Request, token string) {
	up, ok := s.uploads[token]
	if !ok || r.Method != http.MethodPut {
		graphError(w, http.StatusNotFound, "ErrorItemNotFound", "No such upload session.")
		return
	}
	if r.Header.Get("Authorization") != "" {
		graphError(w, http.StatusUnauthorized, "InvalidAuthenticationToken", "The upload URL takes no Authorization header.")
		return
	}
	m := contentRange.FindStringSubmatch(r.Header.Get("Content-Range"))
	if m == nil {
		graphError(w, http.StatusBadRequest, "InvalidContentRange", "Content-Range: bytes a-b/total.")
		return
	}
	start, _ := strconv.ParseInt(m[1], 10, 64)
	end, _ := strconv.ParseInt(m[2], 10, 64)
	total, _ := strconv.ParseInt(m[3], 10, 64)
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(http.MaxBytesReader(w, r.Body, end-start+2))
	if total != up.total || start != int64(len(up.data)) || end < start || int64(buf.Len()) != end-start+1 || end >= total {
		graphError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidContentRange", "The piece is not the next one.")
		return
	}
	up.data = append(up.data, buf.Bytes()...)
	if int64(len(up.data)) < up.total {
		writeJSON(w, http.StatusOK, map[string]any{
			"expirationDateTime": s.now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
			"nextExpectedRanges": []string{strconv.Itoa(len(up.data)) + "-"},
		})
		return
	}
	delete(s.uploads, token)
	it, ok := s.items[up.messageID]
	if !ok {
		graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The draft is gone.")
		return
	}
	up.att.ContentBytes = up.data
	added := s.attachmentsOf([]graph.Attachment{up.att})[0]
	it.attachments = append(it.attachments, added)
	it.msg.HasAttachments = ptr(true)
	w.Header().Set("Location", BaseURL+"/users/"+url.PathEscape(s.mailbox)+"/messages/"+url.PathEscape(it.msg.ID)+"/attachments/"+url.PathEscape(added.ID))
	w.WriteHeader(http.StatusCreated)
}
