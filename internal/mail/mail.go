// Package mail reads the index of info@ for the people who see it (SPEC
// §6.4–6.5, tickets 14 and 18): the conversations and messages of a view
// (a person's "Benim postalarım" or the team's "info@ / Sahipsiz"), the
// view's own state of each message, search, the unread counts, and the
// team's assignments.
//
// Every query goes through access, message by message: a view sees a
// message only by its own access row, never by the conversation it sits in.
// A forged References or a second copy can put someone else's message in a
// view's conversation; it stays out of the list, the conversation, the
// counts and the search. What a conversation shows (its latest message, its
// time, its counts) is worked out per view from the messages that view sees;
// threads.last_message_at, which knows every copy, is never shown.
package mail

import (
	"slices"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// The folders of "Benim postalarım" (SPEC §6.4).
const (
	FolderInbox   = "inbox"
	FolderStarred = "starred"
	FolderSent    = "sent"
	FolderDrafts  = "drafts"
	FolderArchive = "archive"
	FolderJunk    = "junk"
	FolderTrash   = "trash"
	// FolderAll is search's default: every folder but junk and the trash.
	FolderAll = "all"
)

// The team's own folders (SPEC §6.4): Open is what came to info@ or to
// nobody and is not given to anyone, archived, junk or in the trash;
// Assigned what was given to someone (and is not archived or trashed).
// The others are a person's: starred, sent (as info@), drafts, archive,
// junk, trash.
const (
	FolderOpen     = "open"
	FolderAssigned = "assigned"
)

// PersonFolders are the folders of a person's view, in the menu's order.
var PersonFolders = []string{FolderInbox, FolderStarred, FolderSent, FolderDrafts, FolderArchive, FolderJunk, FolderTrash}

// TeamFolders are the folders of the team's view, in the menu's order.
var TeamFolders = []string{FolderOpen, FolderAssigned, FolderStarred, FolderSent, FolderDrafts, FolderArchive, FolderJunk, FolderTrash}

// The team's sources (SPEC §6.4's filter): what came to info@ (or was sent
// as it, or answers it), or what came to nobody (a Bcc, a released
// address, no address).
const (
	SourceInfo    = "info"
	SourceUnowned = "unowned"
)

// The changes a view makes to its state of a message (SPEC §6.4). Each is a
// POST: nothing is changed by a GET (SPEC §6.6).
const (
	ActionRead      = "read"
	ActionUnread    = "unread"
	ActionStar      = "star"
	ActionUnstar    = "unstar"
	ActionArchive   = "archive"
	ActionUnarchive = "unarchive"
	ActionTrash     = "trash"
	ActionRestore   = "restore"
)

// Actions are every change of state, in the order the API lists them.
var Actions = []string{ActionRead, ActionUnread, ActionStar, ActionUnstar, ActionArchive, ActionUnarchive, ActionTrash, ActionRestore}

// ValidAction says whether a is one of Actions.
func ValidAction(a string) bool { return slices.Contains(Actions, a) }

// The audit log's actions for DK opening someone's mail (SPEC §4: who, when,
// which message). The target is message:<id> or thread:<id>; the details
// name the view.
const (
	AuditThreadOpened      = "mail.thread_opened"
	AuditMessageOpened     = "mail.message_opened"
	AuditAttachmentOpened  = "mail.attachment_opened"
	AuditRemoteImageOpened = "mail.remote_image_opened"
)

// The audit log's actions for DK looking through someone's mail (as
// Microsoft Purview's SearchQueryInitiated): a list and a search, with the
// folder, the filters and the text searched for. The target is the view.
const (
	AuditThreadsListed = "mail.threads_listed"
	AuditSearched      = "mail.searched"
)

// The audit log's actions of the team's mailbox (SPEC §8: who, when,
// which message): giving a message to someone and taking it back (target
// message:<id>, details the assignee's subject), giving a leaver's
// messages to a successor and taking them back (target
// reassignment:<id>, details the leaver, the successor and the messages), trashing a message (target message:<id>) and emptying the
// team's trash (target the view, details the messages).
const (
	AuditAssigned            = reader.AuditAssigned
	AuditUnassigned          = "mail.unassigned"
	AuditReassigned          = "mail.reassigned"
	AuditReassignmentRevoked = "mail.reassignment_revoked"
	AuditTeamTrashed         = "mail.team_trashed"
	AuditTeamTrashEmptied    = "mail.team_trash_emptied"
)

// Errors of the mail routes.
var (
	// ErrNotFound is a message or a conversation the view does not see: one
	// that is someone else's answers exactly as one that does not exist.
	ErrNotFound = apperrors.New("mail.not_found", "The message was not found.", 404)
	// ErrNoActiveAddress closes "Benim postalarım" to a caller without an
	// active club address (none yet, pending, or released).
	ErrNoActiveAddress = apperrors.New("mail.no_active_address", "Kulüp adresin etkin değil.", 403)
	// ErrPersonNotFound is a person SkyMail never gave an address to.
	ErrPersonNotFound = apperrors.New("mail.person_not_found", "The person has no club address.", 404)
	// ErrAssigneeNotActive is an assignment to an address that is not an
	// active club address (none, pending, released): mail is given only
	// to someone who reads it.
	ErrAssigneeNotActive = apperrors.New("mail.assignee_not_active", "Yalnız etkin bir kulüp adresine atanabilir.", 409)
	// ErrPersonStillActive is a successor asked for someone whose address
	// is still active: their mail is still theirs.
	ErrPersonStillActive = apperrors.New("mail.person_still_active",
		"Kişinin adresi hâlâ etkin; postaları ancak adres bırakılınca başkasına atanır.", 409)
)

// Scope is a view as one caller reads it.
type Scope struct {
	// View is person:<sub>, or team.
	View string
	// Own: the view's person reads it (/v1/me). Only they are shown why
	// they see a message (access.via) and the Bcc list of a message they
	// sent; DK reading their view is shown neither. Hidden messages (the
	// trash emptied) are shown to DK only, in the trash.
	Own bool
	// Team: the team's view ("info@ / Sahipsiz", ticket 18). Manager: the
	// caller is YK (skymail:manage) and acts in it, its state one for all
	// of YK; DK reads it read-only, each opening logged, hidden messages
	// (the team's trash emptied) shown in the trash.
	Team    bool
	Manager bool
	// Caller is the caller's subject in the team's view: who changes the
	// state, and the only one shown the Bcc list of a message, when they
	// sent it through SkyMail.
	Caller string
	// Base is the path the view's routes start with (/v1/me,
	// /v1/people/<sub>); the links in an answer start with it.
	Base string
}

// Writable says the reader may act in the view (reply, forward, read,
// star, archive, trash, assign): the person reading their own view, which
// opens only with an active club address, and YK in the team's. DK
// (/v1/people, and the team's read-only) never.
func (s Scope) Writable() bool { return s.Own || (s.Team && s.Manager) }

// Audited says the reader only reads, as oversight (DK): every list,
// search and opening is written to the audit log, and messages hidden by
// emptying the trash are shown.
func (s Scope) Audited() bool { return !s.Writable() }

// TeamScope is the team's view as caller reads it: manager when they are
// YK (skymail:manage), read-only otherwise (DK).
func TeamScope(caller string, manager bool) Scope {
	return Scope{View: reader.TeamView, Team: true, Manager: manager, Caller: caller, Base: "/v1/team"}
}

// PersonScope is the view of the person sub: own when they read it
// themselves.
func PersonScope(sub string, own bool, base string) Scope {
	return Scope{View: reader.PersonView(sub), Own: own, Base: base}
}

// Address is a name and an address, as the message carries it.
type Address struct {
	Name    string `json:"name,omitempty" example:"Kağan Kıvanç"`
	Address string `json:"address" example:"kagan.kivanc@yildizskylab.com"`
}

// State is a view's state of a message.
type State struct {
	// Read: a message the view sent is always read.
	Read     bool `json:"read"`
	Starred  bool `json:"starred"`
	Archived bool `json:"archived"`
	Trashed  bool `json:"trashed"`
	// Hidden: the person emptied the trash; only DK is shown such a message.
	Hidden bool `json:"hidden,omitempty"`
}

// Message is one message as a view sees it, without its body.
type Message struct {
	ID         int64     `json:"id" example:"42"`
	ThreadID   int64     `json:"thread_id" example:"7"`
	ReceivedAt time.Time `json:"received_at"`
	Subject    string    `json:"subject"`
	// Preview is Graph's start of the body.
	Preview string    `json:"preview"`
	From    *Address  `json:"from,omitempty"`
	To      []Address `json:"to"`
	Cc      []Address `json:"cc"`
	// Bcc is shown only to the person who sent the message, in their own
	// view.
	Bcc []Address `json:"bcc,omitempty"`
	// Sent: the view sent it (Gönderilmiş). A copy delivered back into
	// info@ with the view's address as From is received, not sent: From
	// can be forged.
	Sent           bool   `json:"sent"`
	HasAttachments bool   `json:"has_attachments"`
	Importance     string `json:"importance" enums:"low,normal,high"`
	Junk           bool   `json:"junk"`
	State          State  `json:"state"`
	// Via is why the view sees it (to, cc, bcc, from, sent, thread,
	// assigned); shown only to the view's own person.
	Via string `json:"via,omitempty" enums:"sent,from,to,cc,bcc,thread,info,unowned,assigned"`
	// Hint (the team's view): bcc (info@ was a Bcc), released_address
	// (it came to an address nobody had then), info (it came to info@).
	Hint string `json:"hint,omitempty" enums:"bcc,released_address,info"`
	// AssignedTo (the team's view): whom it was given to ("Atanan: X").
	AssignedTo []Assignee `json:"assigned_to,omitempty"`

	graphID  string
	bodyText string
	bodyLost bool
}

// Assignee is someone a message of the team's was given to: the active
// club address it was given to then.
type Assignee struct {
	Address    string    `json:"address" example:"kagan.kivanc@yildizskylab.com"`
	AssignedAt time.Time `json:"assigned_at"`
}

// GraphID is the message's immutable id in info@.
func (m Message) GraphID() string { return m.graphID }

// BodyText is the plain text of the body the index keeps (at most 100 KB).
func (m Message) BodyText() string { return m.bodyText }

// BodyLost says the message was indexed without its body: Graph kept
// refusing it (messages.body_failure).
func (m Message) BodyLost() bool { return m.bodyLost }

// ThreadSummary is one row of a list: a conversation as the view sees it in
// a folder.
type ThreadSummary struct {
	ID int64 `json:"id" example:"7"`
	// The latest message the view sees in it (in the trash: the latest
	// trashed one).
	LatestMessageID int64     `json:"latest_message_id" example:"42"`
	Subject         string    `json:"subject"`
	Preview         string    `json:"preview"`
	From            *Address  `json:"from,omitempty"`
	To              []Address `json:"to"`
	// LastMessageAt is the time of that message.
	LastMessageAt time.Time `json:"last_message_at"`
	// Counts of the messages the view sees in it.
	MessageCount   int  `json:"message_count" example:"3"`
	UnreadCount    int  `json:"unread_count" example:"1"`
	Starred        bool `json:"starred"`
	HasAttachments bool `json:"has_attachments"`
	// AssignedTo (the team's view): the addresses its messages were given
	// to.
	AssignedTo []string `json:"assigned_to,omitempty"`
}

// ThreadPage is a page of a list, newest conversation first.
type ThreadPage struct {
	Items    []ThreadSummary `json:"items"`
	Page     int             `json:"page" example:"1"`
	PageSize int             `json:"page_size" example:"50"`
	// Total is how many conversations the list has in all.
	Total int `json:"total" example:"120"`
}

// Thread is a conversation: the messages the view sees in it, oldest first.
type Thread struct {
	ID       int64     `json:"id" example:"7"`
	Messages []Message `json:"messages"`
	// Writable: the reader may act on it (reply, states); see
	// Scope.Writable.
	Writable bool `json:"writable"`
}

// Counts are the unread conversations of each folder: the badges.
type Counts struct {
	Inbox   int `json:"inbox"`
	Starred int `json:"starred"`
	Sent    int `json:"sent"`
	Drafts  int `json:"drafts"`
	Archive int `json:"archive"`
	Junk    int `json:"junk"`
	Trash   int `json:"trash"`
}

// TeamCounts are the unread conversations of each folder of the team's
// view: the badges.
type TeamCounts struct {
	Open     int `json:"open"`
	Assigned int `json:"assigned"`
	Starred  int `json:"starred"`
	Sent     int `json:"sent"`
	Drafts   int `json:"drafts"`
	Archive  int `json:"archive"`
	Junk     int `json:"junk"`
	Trash    int `json:"trash"`
}

// Person is someone DK may read: whoever has an active club address.
type Person struct {
	Sub     string `json:"sub" example:"6f1c2b0e-8a52-4a3e-9d0e-1f2a3b4c5d6e"`
	Address string `json:"address" example:"kagan.kivanc@yildizskylab.com"`
	// Name is "Ad Soyad" from core; left out when core gives none (a person
	// being erased or erased, or core not answering).
	Name        string     `json:"name,omitempty" example:"Kağan Kıvanç"`
	ActiveSince *time.Time `json:"active_since,omitempty"`
	// Former: the person has no active club address now; Address is the
	// last one they had, until ActiveUntil (GET /v1/people?include=former).
	Former      bool       `json:"former,omitempty"`
	ActiveUntil *time.Time `json:"active_until,omitempty"`
}

// Filter narrows a list or a search to the conversations with at least one
// message that matches.
type Filter struct {
	Folder         string
	Unread         bool
	Starred        bool
	HasAttachments bool
	// From and To match a name or an address (part of it, Turkish letters
	// folded). To reads To and Cc, never Bcc.
	From, To string
	// After (inclusive) and Before (exclusive) bound the time it came.
	After, Before *time.Time
	// Query is a full-text query (websearch syntax: words, "phrases", OR,
	// -word).
	Query string
	// Source (the team's view): SourceInfo or SourceUnowned; "" both.
	Source string
}
