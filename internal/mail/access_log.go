package mail

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// MaxAccessPage is the most lines one page of the access log holds.
const MaxAccessPage = 100

// Access is one line of DK reading someone else's mail.
type Access struct {
	ID int64 `json:"id" example:"812"`
	// At: when it was read.
	At time.Time `json:"at"`
	// ActorSub is who read it (DK); ActorName their "Ad Soyad" from core,
	// left out when core gives none.
	ActorSub  string `json:"actor_sub" example:"6f1c2b0e-8a52-4a3e-9d0e-1f2a3b4c5d6e"`
	ActorName string `json:"actor_name,omitempty" example:"Deniz Kaya"`
	// Action: mail.thread_opened, mail.message_opened,
	// mail.attachment_opened, mail.remote_image_opened, mail.threads_listed,
	// mail.searched, mail.drafts_listed or mail.draft_opened.
	Action string `json:"action" example:"mail.message_opened"`
	// Box: person (an address holder's "Benim postalarım") or team
	// ("info@ / Sahipsiz").
	Box string `json:"box" enums:"person,team" example:"person"`
	// PersonSub is whose "Benim postalarım" it was (box person);
	// PersonName their "Ad Soyad" from core, left out when core gives none.
	PersonSub  string `json:"person_sub,omitempty" example:"0b7d1c4e-2f3a-4b5c-8d9e-0f1a2b3c4d5e"`
	PersonName string `json:"person_name,omitempty" example:"Ayşe Yılmaz"`
	// MessageID, ThreadID, DraftID: what was opened (one of them, or none
	// for a list or a search).
	MessageID *int64 `json:"message_id,omitempty" example:"42"`
	ThreadID  *int64 `json:"thread_id,omitempty"`
	DraftID   *int64 `json:"draft_id,omitempty"`
	// Details: the rest of the line, as written (for a list or a search the
	// folder, the page, the filters and the text searched for; for an image
	// its number). Never the mail's content.
	Details map[string]any `json:"details"`
}

// AccessPage is a page of the access log, newest first.
type AccessPage struct {
	Items    []Access `json:"items"`
	Page     int      `json:"page" example:"1"`
	PageSize int      `json:"page_size" example:"50"`
	// HasMore: a next page follows.
	HasMore bool `json:"has_more"`
}

// MailAccess reads page (from 1) of the audit log's lines whose action is
// one of actions (DK reading someone else's mail), size lines a page,
// newest first.
func (s *Store) MailAccess(ctx context.Context, actions []string, page, size int) (AccessPage, error) {
	out := AccessPage{Items: []Access{}, Page: page, PageSize: size}
	rows, err := s.db.Query(ctx, `
		SELECT id, at, coalesce(actor_sub, ''), action, target, details
		FROM audit_log
		WHERE action = ANY($1) AND actor_sub IS NOT NULL
		ORDER BY at DESC, id DESC
		OFFSET $2 LIMIT $3`, actions, (page-1)*size, size+1)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			a      Access
			target string
			raw    []byte
		)
		if err := rows.Scan(&a.ID, &a.At, &a.ActorSub, &a.Action, &target, &raw); err != nil {
			return out, err
		}
		a.At = a.At.UTC()
		a.Details = map[string]any{}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &a.Details); err != nil {
				return out, err
			}
		}
		view, _ := a.Details["view"].(string)
		if view == "" {
			view = target
		}
		delete(a.Details, "view")
		if sub, ok := strings.CutPrefix(view, "person:"); ok {
			a.Box, a.PersonSub = "person", sub
		} else if view == reader.TeamView {
			a.Box = "team"
		}
		if kind, id, ok := strings.Cut(target, ":"); ok {
			if n, err := strconv.ParseInt(id, 10, 64); err == nil {
				switch kind {
				case "message":
					a.MessageID = &n
				case "thread":
					a.ThreadID = &n
				case "draft":
					a.DraftID = &n
				}
			}
		}
		out.Items = append(out.Items, a)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(out.Items) > size {
		out.Items, out.HasMore = out.Items[:size], true
	}
	return out, nil
}
