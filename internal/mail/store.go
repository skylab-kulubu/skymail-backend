package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// MaxPageSize bounds a page of a list; DefaultPageSize is the page without
// page_size.
const (
	DefaultPageSize = 50
	MaxPageSize     = 100
)

// MaxBatch bounds the messages and conversations one batch changes.
const MaxBatch = 500

// Store reads the index and keeps the views' state in PostgreSQL.
type Store struct {
	db *pgxpool.Pool
}

// NewStore reads db.
func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// ActiveAddress is sub's active club address; ErrNoActiveAddress when there
// is none (none yet, pending, released). "Benim postalarım" opens only on
// it, every request: a released address closes it at once, without waiting
// for the token.
func (s *Store) ActiveAddress(ctx context.Context, sub string) (string, error) {
	var address string
	err := s.db.QueryRow(ctx, `SELECT address FROM addresses WHERE owner_sub = $1 AND state = 'active'`, sub).Scan(&address)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNoActiveAddress
	}
	return address, err
}

// People are the people with an active club address, by address (DK's
// "Kişiler").
func (s *Store) People(ctx context.Context) ([]Person, error) {
	rows, err := s.db.Query(ctx, `
		SELECT a.owner_sub, a.address, p.active_from
		FROM addresses a
		LEFT JOIN address_periods p ON p.address = a.address AND p.active_until IS NULL
		WHERE a.state = 'active' AND a.owner_sub IS NOT NULL
		ORDER BY a.address`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Person{}
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.Sub, &p.Address, &p.ActiveSince); err != nil {
			return nil, err
		}
		if p.ActiveSince != nil {
			t := p.ActiveSince.UTC()
			p.ActiveSince = &t
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// FormerPeople are the people who had a club address and have no active one
// now (released, given back, removed; leaving YK or the club), each with the
// last address they had and when it stopped being theirs, by address: DK
// still reads the mail of the time they had it (SPEC §4). Erased people are
// not among them: their stretches name nobody.
func (s *Store) FormerPeople(ctx context.Context) ([]Person, error) {
	rows, err := s.db.Query(ctx, `
		SELECT owner_sub, address, active_until FROM (
			SELECT DISTINCT ON (p.owner_sub) p.owner_sub, p.address, p.active_until
			FROM address_periods p
			WHERE p.owner_sub IS NOT NULL AND p.owner_sub <> $1 AND p.active_until IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM addresses a WHERE a.owner_sub = p.owner_sub AND a.state = 'active')
			ORDER BY p.owner_sub, p.active_until DESC, p.id DESC
		) last
		ORDER BY address, owner_sub`, addresses.ErasedOwner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Person{}
	for rows.Next() {
		var p Person
		var until time.Time
		if err := rows.Scan(&p.Sub, &p.Address, &until); err != nil {
			return nil, err
		}
		until = until.UTC()
		p.Former, p.ActiveUntil = true, &until
		out = append(out, p)
	}
	return out, rows.Err()
}

// KnownPerson says whether sub has, or ever had, a club address: whose mail
// DK may open (their view keeps the mail of the time they had one).
func (s *Store) KnownPerson(ctx context.Context, sub string) (bool, error) {
	var known bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM addresses WHERE owner_sub = $1)
			OR EXISTS (SELECT 1 FROM address_periods WHERE owner_sub = $1)`, sub).Scan(&known)
	return known, err
}

// visible is the messages a view sees, with its state of each: by the
// view's own access row (an assignment's only while it counts,
// reader.AccessOpens), never a second copy, never a hidden message
// unless includeHidden (DK). mine marks what the view sent (a sent item it
// sees as its own send; the team's: every sent item it sees, info@ sent
// it); a copy delivered back into info@ is received, even with the view's
// address as From. assigned: given to someone (ticket 18). access_at: when
// the view got it (access.created_at, the database's clock; ticket 19's
// notices). $1 is the view.
func visible(includeHidden bool) string {
	hidden := ` AND s.hidden_at IS NULL`
	if includeHidden {
		hidden = ``
	}
	return `visible AS (
		SELECT m.id, m.thread_id, m.received_at, m.subject, m.preview, m.from_address, m.from_name,
			m.to_recipients, m.cc_recipients, m.has_attachments, m.junk,
			(m.direction = 'sent' AND (a.via IN ('sent', 'from') OR a.view = 'team')) AS mine,
			a.via,
			a.created_at AS access_at,
			EXISTS (SELECT 1 FROM assignments g WHERE g.message_id = m.id AND ` + liveAssignment + `) AS assigned,
			s.read_at IS NOT NULL AS read,
			s.starred_at IS NOT NULL AS starred,
			s.archived_at IS NOT NULL AS archived,
			s.trashed_at IS NOT NULL AS trashed
		FROM access a
		JOIN messages m ON m.id = a.message_id
		LEFT JOIN message_states s ON s.message_id = a.message_id AND s.view = a.view
		WHERE a.view = $1 AND m.duplicate_of IS NULL AND ` + reader.AccessOpens + hidden + `)`
}

// folderWhere is which messages of visible (as v) are in a folder. A
// conversation is in a folder when one of its messages is.
var folderWhere = map[string]string{
	FolderInbox: `NOT v.mine AND NOT v.junk AND NOT v.archived AND NOT v.trashed`,
	// The team's (ticket 18).
	FolderOpen:     `NOT v.mine AND NOT v.junk AND NOT v.archived AND NOT v.trashed AND NOT v.assigned`,
	FolderAssigned: `v.assigned AND NOT v.archived AND NOT v.trashed`,
	FolderStarred:  `v.starred AND NOT v.trashed`,
	FolderSent:     `v.mine AND NOT v.trashed`,
	FolderArchive:  `v.archived AND NOT v.trashed`,
	FolderJunk:     `v.junk AND NOT v.archived AND NOT v.trashed`,
	FolderTrash:    `v.trashed`,
	// Drafts come with ticket 17.
	FolderDrafts: `false`,
	FolderAll:    `NOT v.junk AND NOT v.trashed`,
}

// unreadWhere is an unread message: one the view received and has not read.
const unreadWhere = `NOT v.mine AND NOT v.read`

// scopeWhere is which messages of a conversation a folder's row counts: the
// trash shows what is in the trash, the other folders what is not.
func scopeWhere(folder string) string {
	if folder == FolderTrash {
		return `v.trashed`
	}
	return `NOT v.trashed`
}

// likeEscape makes s a literal inside a LIKE pattern (ESCAPE '\').
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// where is the filter's condition on visible (as v), its arguments
// appended to args.
func (f Filter) where(args *[]any) (string, error) {
	folder, ok := folderWhere[f.Folder]
	if !ok {
		return "", fmt.Errorf("mail: unknown folder %q", f.Folder)
	}
	arg := func(v any) string {
		*args = append(*args, v)
		return "$" + strconv.Itoa(len(*args))
	}
	conds := []string{"(" + folder + ")"}
	if f.Unread {
		conds = append(conds, "("+unreadWhere+")")
	}
	if f.Starred {
		conds = append(conds, `v.starred`)
	}
	if f.HasAttachments {
		conds = append(conds, `v.has_attachments`)
	}
	switch f.Source {
	case SourceInfo:
		conds = append(conds, `v.via <> 'unowned'`)
	case SourceUnowned:
		conds = append(conds, `v.via = 'unowned'`)
	}
	if f.From != "" {
		p := arg(likeEscape(f.From))
		conds = append(conds, `skymail_fold(coalesce(v.from_name, '') || ' ' || coalesce(v.from_address, '')) LIKE '%' || skymail_fold(`+p+`) || '%' ESCAPE '\'`)
	}
	if f.To != "" {
		p := arg(likeEscape(f.To))
		conds = append(conds, `EXISTS (SELECT 1 FROM jsonb_array_elements(v.to_recipients || v.cc_recipients) AS r
			WHERE skymail_fold(coalesce(r->>'name', '') || ' ' || coalesce(r->>'address', '')) LIKE '%' || skymail_fold(`+p+`) || '%' ESCAPE '\')`)
	}
	if f.After != nil {
		conds = append(conds, `v.received_at >= `+arg(*f.After))
	}
	if f.Before != nil {
		conds = append(conds, `v.received_at < `+arg(*f.Before))
	}
	if f.Query != "" {
		p := arg(f.Query)
		conds = append(conds, `v.id IN (SELECT id FROM messages WHERE search @@ websearch_to_tsquery('simple', skymail_fold(`+p+`)))`)
	}
	return strings.Join(conds, " AND "), nil
}

func recipients(raw []byte) []Address {
	var list []Address
	_ = json.Unmarshal(raw, &list)
	out := make([]Address, 0, len(list))
	for _, a := range list {
		if strings.TrimSpace(a.Address) == "" {
			continue
		}
		out = append(out, a)
	}
	return out
}

func sender(address, name *string) *Address {
	if address == nil || *address == "" {
		return nil
	}
	a := &Address{Address: *address}
	if name != nil {
		a.Name = *name
	}
	return a
}

// Threads is a page of the conversations of scope's view with a message
// that matches f, newest first by the latest message the view sees in each.
func (s *Store) Threads(ctx context.Context, scope Scope, f Filter, page, size int) (ThreadPage, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > MaxPageSize {
		size = DefaultPageSize
	}
	out := ThreadPage{Items: []ThreadSummary{}, Page: page, PageSize: size}
	args := []any{scope.View}
	where, err := f.where(&args)
	if err != nil {
		return out, err
	}
	inScope := scopeWhere(f.Folder)
	cte := `WITH ` + visible(scope.Audited()) + `,
		hits AS (SELECT DISTINCT v.thread_id FROM visible v WHERE ` + where + `),
		summary AS (
			SELECT v.thread_id,
				max(v.received_at) AS last_message_at,
				count(*) AS message_count,
				count(*) FILTER (WHERE ` + unreadWhere + `) AS unread_count,
				bool_or(v.starred) AS starred,
				bool_or(v.has_attachments) AS has_attachments
			FROM visible v JOIN hits h ON h.thread_id = v.thread_id
			WHERE ` + inScope + `
			GROUP BY v.thread_id)`
	limit := len(args) + 1
	query := cte + `
		SELECT s.thread_id, s.last_message_at, s.message_count, s.unread_count, s.starred, s.has_attachments,
			l.id, l.subject, l.preview, l.from_address, l.from_name, l.to_recipients,
			count(*) OVER () AS total
		FROM summary s
		CROSS JOIN LATERAL (
			SELECT v.id, v.subject, v.preview, v.from_address, v.from_name, v.to_recipients
			FROM visible v
			WHERE v.thread_id = s.thread_id AND ` + inScope + `
			ORDER BY v.received_at DESC, v.id DESC
			LIMIT 1) l
		ORDER BY s.last_message_at DESC, s.thread_id DESC
		LIMIT $` + strconv.Itoa(limit) + ` OFFSET $` + strconv.Itoa(limit+1)
	rows, err := s.db.Query(ctx, query, append(slices.Clone(args), size, (page-1)*size)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var t ThreadSummary
		var fromAddress, fromName *string
		var to []byte
		if err := rows.Scan(&t.ID, &t.LastMessageAt, &t.MessageCount, &t.UnreadCount, &t.Starred, &t.HasAttachments,
			&t.LatestMessageID, &t.Subject, &t.Preview, &fromAddress, &fromName, &to, &out.Total); err != nil {
			return out, err
		}
		t.LastMessageAt = t.LastMessageAt.UTC()
		t.From = sender(fromAddress, fromName)
		t.To = recipients(to)
		out.Items = append(out.Items, t)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(out.Items) == 0 && page > 1 {
		// Past the last page: the total all the same.
		err = s.db.QueryRow(ctx, cte+` SELECT count(*) FROM summary`, args...).Scan(&out.Total)
	}
	if err == nil && scope.Team && len(out.Items) > 0 {
		err = s.threadAssignees(ctx, out.Items)
	}
	return out, err
}

// threadAssignees fills in whom the team's messages of each conversation
// were given to.
func (s *Store) threadAssignees(ctx context.Context, items []ThreadSummary) error {
	ids := make([]int64, len(items))
	for i, t := range items {
		ids[i] = t.ID
	}
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT m.thread_id, g.address
		FROM assignments g
		JOIN messages m ON m.id = g.message_id
		JOIN access a ON a.message_id = m.id AND a.view = 'team'
		WHERE m.thread_id = ANY($1) AND m.duplicate_of IS NULL AND `+liveAssignment+`
		ORDER BY m.thread_id, g.address`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	by := map[int64][]string{}
	for rows.Next() {
		var thread int64
		var address string
		if err := rows.Scan(&thread, &address); err != nil {
			return err
		}
		by[thread] = append(by[thread], address)
	}
	for i := range items {
		items[i].AssignedTo = by[items[i].ID]
	}
	return rows.Err()
}

// Counts are the unread conversations of each folder of scope's view.
func (s *Store) Counts(ctx context.Context, scope Scope) (Counts, error) {
	var c Counts
	unread := func(folder string) string {
		return `count(DISTINCT v.thread_id) FILTER (WHERE (` + folderWhere[folder] + `) AND ` + unreadWhere + `)`
	}
	err := s.db.QueryRow(ctx, `WITH `+visible(scope.Audited())+`
		SELECT `+unread(FolderInbox)+`, `+unread(FolderStarred)+`, `+unread(FolderSent)+`, `+unread(FolderDrafts)+`,
			`+unread(FolderArchive)+`, `+unread(FolderJunk)+`, `+unread(FolderTrash)+`
		FROM visible v`, scope.View).Scan(&c.Inbox, &c.Starred, &c.Sent, &c.Drafts, &c.Archive, &c.Junk, &c.Trash)
	return c, err
}

// TeamCounts are the unread conversations of each folder of the team's
// view.
func (s *Store) TeamCounts(ctx context.Context, scope Scope) (TeamCounts, error) {
	var c TeamCounts
	unread := func(folder string) string {
		return `count(DISTINCT v.thread_id) FILTER (WHERE (` + folderWhere[folder] + `) AND ` + unreadWhere + `)`
	}
	err := s.db.QueryRow(ctx, `WITH `+visible(scope.Audited())+`
		SELECT `+unread(FolderOpen)+`, `+unread(FolderAssigned)+`, `+unread(FolderStarred)+`, `+unread(FolderSent)+`,
			`+unread(FolderDrafts)+`, `+unread(FolderArchive)+`, `+unread(FolderJunk)+`, `+unread(FolderTrash)+`
		FROM visible v`, scope.View).Scan(&c.Open, &c.Assigned, &c.Starred, &c.Sent, &c.Drafts, &c.Archive, &c.Junk, &c.Trash)
	return c, err
}

// messageColumns are a message as a view sees it ($1 the view).
const messageColumns = `m.id, m.thread_id, m.received_at, m.subject, m.preview, m.from_address, m.from_name,
	m.to_recipients, m.cc_recipients, m.bcc_recipients, m.direction, a.via, m.has_attachments, m.importance, m.junk,
	s.read_at, s.starred_at, s.archived_at, s.trashed_at, s.hidden_at, m.graph_id, m.body_text, m.body_failure IS NOT NULL,
	coalesce(m.hint, ''), coalesce(snd.sender_sub, '')`

const messageFrom = `FROM access a
	JOIN messages m ON m.id = a.message_id
	LEFT JOIN message_states s ON s.message_id = a.message_id AND s.view = a.view
	LEFT JOIN sends snd ON snd.id = m.send_id
	WHERE a.view = $1 AND m.duplicate_of IS NULL AND ` + reader.AccessOpens

func hiddenWhere(scope Scope) string {
	if scope.Audited() {
		return ``
	}
	return ` AND s.hidden_at IS NULL`
}

func scanMessage(row pgx.Row, scope Scope) (Message, error) {
	var m Message
	var fromAddress, fromName *string
	var to, cc, bcc []byte
	var direction, via string
	var readAt, starredAt, archivedAt, trashedAt, hiddenAt *time.Time
	var hint, senderSub string
	if err := row.Scan(&m.ID, &m.ThreadID, &m.ReceivedAt, &m.Subject, &m.Preview, &fromAddress, &fromName,
		&to, &cc, &bcc, &direction, &via, &m.HasAttachments, &m.Importance, &m.Junk,
		&readAt, &starredAt, &archivedAt, &trashedAt, &hiddenAt, &m.graphID, &m.bodyText, &m.bodyLost,
		&hint, &senderSub); err != nil {
		return m, err
	}
	m.ReceivedAt = m.ReceivedAt.UTC()
	m.From = sender(fromAddress, fromName)
	m.To, m.Cc = recipients(to), recipients(cc)
	m.Sent = direction == "sent" && (via == "sent" || via == "from" || scope.Team)
	m.State = State{
		Read:     readAt != nil || m.Sent,
		Starred:  starredAt != nil,
		Archived: archivedAt != nil,
		Trashed:  trashedAt != nil,
		Hidden:   hiddenAt != nil,
	}
	switch {
	case scope.Own:
		// Only the view's own person is told why they see it, and only the
		// sender the Bcc list of what they sent.
		m.Via = via
		if m.Sent {
			if list := recipients(bcc); len(list) > 0 {
				m.Bcc = list
			}
		}
	case scope.Team:
		// The team is told where it came from (SPEC §8), never why a
		// person sees it; the Bcc list only the YK member who sent it
		// through SkyMail sees, and only while they act in the view.
		m.Hint = hint
		if hint == "" && direction == "received" && toMailbox(m.To, m.Cc) {
			m.Hint = "info"
		}
		if m.Sent && scope.Manager && scope.Caller != "" && senderSub == scope.Caller {
			if list := recipients(bcc); len(list) > 0 {
				m.Bcc = list
			}
		}
	}
	return m, nil
}

// toMailbox says info@ is among the recipients (a plus tag too: it is
// delivered there).
func toMailbox(lists ...[]Address) bool {
	for _, list := range lists {
		for _, a := range list {
			if reader.ClubAddress(addresses.Mailbox, strings.ToLower(a.Address)) == addresses.Mailbox {
				return true
			}
		}
	}
	return false
}

// assignees fills in whom the team's messages were given to (the team's
// view only).
func (s *Store) assignees(ctx context.Context, scope Scope, messages []Message) error {
	if !scope.Team || len(messages) == 0 {
		return nil
	}
	ids := make([]int64, len(messages))
	for i, m := range messages {
		ids[i] = m.ID
	}
	rows, err := s.db.Query(ctx, `SELECT g.message_id, g.address, g.assigned_at FROM assignments g
		WHERE g.message_id = ANY($1) AND `+liveAssignment+` ORDER BY g.assigned_at, g.address`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	by := map[int64][]Assignee{}
	for rows.Next() {
		var id int64
		var a Assignee
		if err := rows.Scan(&id, &a.Address, &a.AssignedAt); err != nil {
			return err
		}
		a.AssignedAt = a.AssignedAt.UTC()
		by[id] = append(by[id], a)
	}
	for i := range messages {
		messages[i].AssignedTo = by[messages[i].ID]
	}
	return rows.Err()
}

// Message is the message id as scope's view sees it; ErrNotFound when the
// view does not see it (someone else's, a second copy, hidden, none).
func (s *Store) Message(ctx context.Context, scope Scope, id int64) (Message, error) {
	m, err := scanMessage(s.db.QueryRow(ctx, `SELECT `+messageColumns+` `+messageFrom+` AND m.id = $2`+hiddenWhere(scope), scope.View, id), scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	list := []Message{m}
	err = s.assignees(ctx, scope, list)
	return list[0], err
}

// Thread is the conversation id: the messages scope's view sees in it,
// oldest first; ErrNotFound when it sees none.
func (s *Store) Thread(ctx context.Context, scope Scope, id int64) (Thread, error) {
	out := Thread{ID: id, Messages: []Message{}}
	rows, err := s.db.Query(ctx, `SELECT `+messageColumns+` `+messageFrom+` AND m.thread_id = $2`+hiddenWhere(scope)+`
		ORDER BY m.received_at, m.id`, scope.View, id)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanMessage(rows, scope)
		if err != nil {
			return out, err
		}
		out.Messages = append(out.Messages, m)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(out.Messages) == 0 {
		return out, ErrNotFound
	}
	return out, s.assignees(ctx, scope, out.Messages)
}

// stateChange is the SET of an action.
var stateChange = map[string]string{
	ActionRead:      `read_at = coalesce(read_at, $3)`,
	ActionUnread:    `read_at = NULL`,
	ActionStar:      `starred_at = coalesce(starred_at, $3)`,
	ActionUnstar:    `starred_at = NULL`,
	ActionArchive:   `archived_at = coalesce(archived_at, $3)`,
	ActionUnarchive: `archived_at = NULL`,
	ActionTrash:     `trashed_at = coalesce(trashed_at, $3)`,
	ActionRestore:   `trashed_at = NULL`,
}

// Change applies action at now to scope's view of the messages ids and of
// every message the view sees in the conversations threadIDs. All of them
// must be seen by the view and not hidden, or nothing changes and the
// answer is ErrNotFound (one of someone else's messages answers as one that
// does not exist). It returns how many messages it changed. In the team's
// view the state is everyone's: it records who changed it (scope.Caller),
// and each message trashed is written to the audit log (SPEC §8).
func (s *Store) Change(ctx context.Context, scope Scope, action string, ids, threadIDs []int64, now time.Time) (int, error) {
	set, ok := stateChange[action]
	if !ok {
		return 0, fmt.Errorf("mail: unknown action %q", action)
	}
	ids = unique(ids)
	threadIDs = unique(threadIDs)
	var changed int
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		targets := slices.Clone(ids)
		if len(ids) > 0 {
			var seen int
			if err := tx.QueryRow(ctx, `SELECT count(*) `+messageFrom+` AND m.id = ANY($2) AND s.hidden_at IS NULL`,
				scope.View, ids).Scan(&seen); err != nil {
				return err
			}
			if seen != len(ids) {
				return ErrNotFound
			}
		}
		if len(threadIDs) > 0 {
			rows, err := tx.Query(ctx, `SELECT m.thread_id, m.id `+messageFrom+` AND m.thread_id = ANY($2) AND s.hidden_at IS NULL`,
				scope.View, threadIDs)
			if err != nil {
				return err
			}
			threads := map[int64]bool{}
			for rows.Next() {
				var thread, id int64
				if err := rows.Scan(&thread, &id); err != nil {
					rows.Close()
					return err
				}
				threads[thread] = true
				if !slices.Contains(targets, id) {
					targets = append(targets, id)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if len(threads) != len(threadIDs) {
				return ErrNotFound
			}
		}
		if len(targets) == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_states (message_id, view, updated_at) SELECT id, $1::text, $3::timestamptz FROM unnest($2::bigint[]) AS id
			ON CONFLICT (message_id, view) DO NOTHING`, scope.View, targets, now); err != nil {
			return err
		}
		var by *string
		if scope.Team {
			by = &scope.Caller
		}
		tag, err := tx.Exec(ctx, `UPDATE message_states SET `+set+`, updated_at = $3, updated_by = $4
			WHERE view = $1 AND message_id = ANY($2)`, scope.View, targets, now, by)
		if err != nil {
			return err
		}
		changed = int(tag.RowsAffected())
		if scope.Team && action == ActionTrash {
			for _, id := range targets {
				if err := audit.Write(ctx, tx, audit.Entry{Actor: scope.Caller, Action: AuditTeamTrashed,
					Target: "message:" + strconv.FormatInt(id, 10), Details: map[string]any{"view": scope.View}}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return changed, err
}

// EmptyTrash hides for good every message in scope's trash (SPEC §6.4: the
// message stays in info@; the view no longer shows it, and nothing brings it
// back). It returns how many it hid.
//
// The team's trash is everyone's: emptying it is written to the audit log,
// with the messages it hid.
func (s *Store) EmptyTrash(ctx context.Context, scope Scope, now time.Time) (int, error) {
	if !scope.Team {
		tag, err := s.db.Exec(ctx, `UPDATE message_states SET hidden_at = $2, updated_at = $2
			WHERE view = $1 AND trashed_at IS NOT NULL AND hidden_at IS NULL`, scope.View, now)
		return int(tag.RowsAffected()), err
	}
	var hidden []int64
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE message_states SET hidden_at = $2, updated_at = $2, updated_by = $3
			WHERE view = $1 AND trashed_at IS NOT NULL AND hidden_at IS NULL
			RETURNING message_id`, scope.View, now, scope.Caller)
		if err != nil {
			return err
		}
		hidden, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil || len(hidden) == 0 {
			return err
		}
		slices.Sort(hidden)
		return audit.Write(ctx, tx, audit.Entry{Actor: scope.Caller, Action: AuditTeamTrashEmptied,
			Target: scope.View, Details: map[string]any{"messages": hidden}})
	})
	return len(hidden), err
}

// Opened writes to the audit log that actor (DK) opened target of scope's
// view (SPEC §4: who, when, which message); details are added to the line.
// It is written before the mail is served: if it cannot be, nothing is.
func (s *Store) Opened(ctx context.Context, actor, action, target string, scope Scope, details map[string]any) error {
	d := map[string]any{"view": scope.View}
	for k, v := range details {
		d[k] = v
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		return audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: action, Target: target, Details: d})
	})
}

func unique(ids []int64) []int64 {
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}
