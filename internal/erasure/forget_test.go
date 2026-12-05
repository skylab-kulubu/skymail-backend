package erasure_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// forgotten records whom it was told to forget.
type forgotten []string

func (f *forgotten) Forget(sub string) { *f = append(*f, sub) }

// An erasure core confirms drops the person from what is kept in memory
// (core.Names: their name); one core does not confirm drops nothing.
func TestEraseForgetsTheName(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return t0 }

	var names forgotten
	notBlocked := erasure.NewService(db.Pool, &coreSays{m: core.Member{Found: true, Member: true, Enabled: true}}, nil, now, zerolog.Nop()).
		WithForget(&names)
	if _, err := notBlocked.Erase(context.Background(), erasure.Command{RequestID: uuid.New(), Subject: person}); err == nil {
		t.Fatal("erased a person core is not erasing")
	}
	if len(names) != 0 {
		t.Fatalf("forgot %v though core does not erase them", names)
	}

	service := erasure.NewService(db.Pool, &coreSays{m: core.Member{Found: true, Erasing: true}}, nil, now, zerolog.Nop()).
		WithForget(&names)
	if _, err := service.Erase(context.Background(), erasure.Command{RequestID: uuid.New(), Subject: person}); err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != person {
		t.Fatalf("forgot %v, want [%s]", names, person)
	}
}
