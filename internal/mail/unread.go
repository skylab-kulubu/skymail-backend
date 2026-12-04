package mail

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Unread is what a new mail notice tells a person of their Inbox (ticket
// 19, SPEC §9): never a body or an attachment.
type Unread struct {
	// Conversations: the Inbox's unread conversations, as /v1/me/counts
	// counts them.
	Conversations int
	// New: the unread messages of the Inbox the view got after since and up
	// to through (access_at).
	New int
	// Latest: the newest unread conversations of the Inbox, newest first
	// (at most the limit asked for): each one's newest unread message.
	Latest []UnreadItem
}

// UnreadItem is a conversation a notice names: who wrote its newest unread
// message and its subject, both cut to their limits.
type UnreadItem struct {
	From    string `json:"From"`
	Subject string `json:"Subject"`
}

// The limits of what a notice names.
const (
	maxNoticeFrom    = 100
	maxNoticeSubject = 150
)

// cut is s at most n runes, an ellipsis marking a cut.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// Querier is what Unread reads with: the pool, or a transaction (the
// notices job reads on the connection that holds the person's lock).
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// UnreadIn is the person sub's Inbox for a notice, read with q: its unread
// conversations, what came in (since, through] (since nil: everything up to
// through) and the newest limit unread conversations.
func UnreadIn(ctx context.Context, q Querier, sub string, since *time.Time, through time.Time, limit int) (Unread, error) {
	var out Unread
	scope := PersonScope(sub, true, "")
	inbox := `(` + folderWhere[FolderInbox] + `) AND ` + unreadWhere
	window := `($2::timestamptz IS NULL OR v.access_at > $2) AND v.access_at <= $3`
	err := q.QueryRow(ctx, `WITH `+visible(false)+`
		SELECT count(DISTINCT v.thread_id) FILTER (WHERE `+inbox+`),
			count(*) FILTER (WHERE `+inbox+` AND `+window+`)
		FROM visible v`, scope.View, since, through).Scan(&out.Conversations, &out.New)
	if err != nil || out.Conversations == 0 || limit < 1 {
		return out, err
	}
	rows, err := q.Query(ctx, `WITH `+visible(false)+`
		SELECT t.sender, t.subject FROM (
			SELECT DISTINCT ON (v.thread_id) v.received_at, v.id,
				coalesce(nullif(v.from_name, ''), v.from_address, '') AS sender, v.subject
			FROM visible v
			WHERE `+inbox+`
			ORDER BY v.thread_id, v.received_at DESC, v.id DESC) t
		ORDER BY t.received_at DESC, t.id DESC
		LIMIT $2`, scope.View, limit)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Latest = []UnreadItem{}
	for rows.Next() {
		var it UnreadItem
		if err := rows.Scan(&it.From, &it.Subject); err != nil {
			return out, err
		}
		out.Latest = append(out.Latest, UnreadItem{From: cut(it.From, maxNoticeFrom), Subject: cut(it.Subject, maxNoticeSubject)})
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, nil
}

// TeamOpen is how many conversations wait in "info@ / Sahipsiz"'s Açık
// (ticket 18), read or not: YK's daily count (ticket 19).
func (s *Store) TeamOpen(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `WITH `+visible(false)+`
		SELECT count(DISTINCT v.thread_id) FILTER (WHERE `+folderWhere[FolderOpen]+`)
		FROM visible v`, TeamScope("", false).View).Scan(&n)
	return n, err
}
