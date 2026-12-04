// Package signature keeps the signatures (SPEC §7.2, ticket 17): one a
// person's, one the team's (info@'s, every YK member edits it). A signature
// is limited HTML (bold, italic, underline, links, lines), made safe on the
// server as it is saved; the composer puts it in the body by the From it
// writes from, and the person may change it there.
package signature

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/mailhtml"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// Team is the team's signature's owner (info@'s).
const Team = "team"

// Person is the person sub's signature's owner.
func Person(sub string) string { return reader.PersonView(sub) }

// MaxLength bounds a signature, in characters of its safe HTML (Gmail's
// 10 000).
const MaxLength = 10000

// maxSource bounds the HTML read before it is made safe.
const maxSource = 64 << 10

// Errors of signatures.
var (
	ErrTooLong = apperrors.New("signature.too_long", "İmza en çok 10 000 karakter olabilir.", fiber.StatusBadRequest)
	ErrBad     = apperrors.New("signature.bad_request", "İmza okunamadı: gövde {\"html\": \"…\"} biçiminde olmalı.", fiber.StatusBadRequest)
)

// Signature is a signature as it is kept: safe HTML, "" when there is none.
type Signature struct {
	HTML      string     `json:"html" example:"<p><b>Kağan Kıvanç</b><br/>SKY LAB Yönetim Kurulu</p>"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// Clean is raw made a signature: through the allow-list of an outgoing
// body, then the signature's own (bold, italic, underline, links, lines;
// no attribute but a link's address, no image). ErrTooLong past MaxLength.
func Clean(raw string) (string, error) {
	if len(raw) > maxSource {
		return "", ErrTooLong
	}
	clean := mailhtml.Sanitize(raw, mailhtml.Options{Outgoing: true, Signature: true}).HTML
	if utf8.RuneCountInString(clean) > MaxLength {
		return "", ErrTooLong
	}
	return clean, nil
}

// Store keeps the signatures in PostgreSQL.
type Store struct {
	db *pgxpool.Pool
}

// NewStore keeps the signatures in db.
func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// Get is owner's signature; an empty one when there is none.
func (s *Store) Get(ctx context.Context, owner string) (Signature, error) {
	var out Signature
	var at time.Time
	err := s.db.QueryRow(ctx, `SELECT html, updated_at FROM signatures WHERE owner = $1`, owner).Scan(&out.HTML, &at)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Signature{}, nil
	case err != nil:
		return out, err
	}
	at = at.UTC()
	out.UpdatedAt = &at
	return out, nil
}

// Put keeps html (made safe already: Clean) as owner's signature, written
// by actor.
func (s *Store) Put(ctx context.Context, owner, actor, html string, now time.Time) (Signature, error) {
	if _, err := s.db.Exec(ctx, `
		INSERT INTO signatures (owner, html, updated_by, updated_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (owner) DO UPDATE SET html = EXCLUDED.html, updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at`,
		owner, html, actor, now); err != nil {
		return Signature{}, err
	}
	at := now.UTC()
	return Signature{HTML: html, UpdatedAt: &at}, nil
}
