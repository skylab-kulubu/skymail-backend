package erasure

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
)

type resolveFunc func(context.Context, []string) ([]core.Member, error)

func (r resolveFunc) Resolve(ctx context.Context, subs []string) ([]core.Member, error) {
	return r(ctx, subs)
}

func TestErasureNeedsFreshConfirmation(t *testing.T) {
	sub := uuid.NewString()
	for _, tc := range []struct {
		name   string
		answer []core.Member
		want   error
	}{
		{"active", []core.Member{{Sub: sub, Found: true, Enabled: true}}, ErrSubjectNotBlocked},
		{"disabled", []core.Member{{Sub: sub, Found: true}}, ErrSubjectNotBlocked},
		{"other", []core.Member{{Sub: uuid.NewString(), Found: true, Erasing: true}}, ErrSubjectUnverifiable},
		{"missing", nil, ErrSubjectUnverifiable},
		{"unknown", []core.Member{{Sub: sub}}, nil},
		{"erasing", []core.Member{{Sub: sub, Found: true, Erasing: true}}, nil},
	} {
		s := NewService(nil, resolveFunc(func(_ context.Context, subs []string) ([]core.Member, error) {
			if len(subs) != 1 || subs[0] != sub {
				t.Fatal("wrong membership request")
			}
			return tc.answer, nil
		}), nil, time.Now, zerolog.Nop())
		if err := s.blocked(context.Background(), sub, time.Now().Add(15*time.Second)); !errors.Is(err, tc.want) {
			t.Fatalf("%s: unexpected decision", tc.name)
		}
	}
}

func TestReceiptCounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(map[string]int64)
		ok     bool
	}{
		{"complete", func(map[string]int64) {}, true},
		{"legacy without mailbox deletions", func(m map[string]int64) { delete(m, "drafts_deleted_from_mailbox") }, true},
		{"missing", func(m map[string]int64) { delete(m, "access_rows_deleted") }, false},
		{"negative", func(m map[string]int64) { m["assignments_deleted"] = -1 }, false},
		{"untrusted key", func(m map[string]int64) { m["private@example.invalid"] = 1 }, false},
	} {
		m := make(map[string]int64)
		for _, k := range CountKeys {
			m[k] = 0
		}
		tc.change(m)
		if err := completeCounts(m); (err == nil) != tc.ok || tc.ok && len(m) != 14 {
			t.Fatalf("%s: unexpected count validation", tc.name)
		}
	}
}

func TestReceiptCountsRejectCorruption(t *testing.T) {
	for _, bad := range []string{`null`, `{"drafts_forgotten":null}`, `{"drafts_forgotten":-1}`, `{"private@example.invalid":0}`} {
		if _, err := readCounts([]byte(bad)); err != errCounts {
			t.Fatal("invalid stored count accepted or logged")
		}
	}
}
