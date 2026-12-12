package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/config"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

const replayCommandName = "erasure-replay"

// Backup replay has no consumer, relay, migrations or HTTP listener. Read
// only the service settings needed to perform the same work as a command.
func runErasureReplay(args []string, getenv func(string) string, in *os.File, out, diag io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(diag, "usage: skymail-backend erasure-replay")
		return 2
	}
	// Never accept commands typed into a terminal. Check before loading
	// settings, opening connections or consuming any input.
	stat, err := in.Stat()
	if err != nil || stat.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprintln(diag, "erasure-replay: expected piped input")
		return 2
	}
	badConfig := func() int {
		fmt.Fprintln(diag, "erasure-replay: invalid configuration")
		return 2
	}
	budget, err := erasureBudget(getenv)
	if err != nil {
		return badConfig()
	}
	url := strings.TrimSpace(getenv("DATABASE_URL"))
	issuer := strings.TrimRight(strings.TrimSpace(getenv("KEYCLOAK_REALM_URL")), "/")
	mode := strings.TrimSpace(getenv("SKYMAIL_GRAPH"))
	if url == "" || issuer == "" || (mode != config.GraphFake && mode != config.GraphReal) {
		return badConfig()
	}
	names, err := core.FromEnv(getenv, issuer)
	if err != nil || names == nil {
		return badConfig()
	}
	graphClient, err := graphForMode(mode, reader.ModeOff, getenv, false)
	if err != nil {
		return badConfig()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return badConfig()
	}
	db, err := erasurePool(ctx, cfg)
	if err != nil {
		return badConfig()
	}
	defer db.Close()
	drafts := send.NewService(send.NewStore(db), graphClient, addresses.Mailbox, send.Limits{}, time.Now, send.WithLogger(zerolog.Nop()))
	s := erasure.NewService(db, names.Client(), drafts, time.Now, zerolog.Nop()).WithForget(names)
	return replayLines(ctx, s, budget, in, out, diag)
}

type replayService interface {
	Erase(context.Context, erasure.Command) (erasure.Receipt, error)
}

type replayResult struct {
	Line   int              `json:"line"`
	Status string           `json:"status"`
	Counts map[string]int64 `json:"counts,omitempty"`
}

func replayLines(ctx context.Context, s replayService, budget time.Duration, in io.Reader, out, diag io.Writer) int {
	reader := bufio.NewReaderSize(in, 4096)
	stdout, stderr := json.NewEncoder(out), json.NewEncoder(diag)
	line, exit := 0, 0
	for {
		raw, readErr := reader.ReadSlice('\n')
		if len(raw) == 0 && readErr == io.EOF {
			break
		}
		line++
		if errors.Is(readErr, bufio.ErrBufferFull) {
			// Drain this line in bounded chunks so one invalid entry
			// cannot hide later commands.
			for errors.Is(readErr, bufio.ErrBufferFull) {
				_, readErr = reader.ReadSlice('\n')
			}
			raw = nil
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			_ = stderr.Encode(replayResult{Line: line, Status: "read_error"})
			return 1
		}
		result := replayResult{Line: line, Status: "invalid_command"}
		if c, ok := erasure.ParseReplay(raw); ok {
			c.Deadline = time.Now().Add(budget)
			attempt, cancel := context.WithDeadline(ctx, c.Deadline)
			r, err := s.Erase(attempt, c)
			cancel()
			switch {
			case errors.Is(err, erasure.ErrInProgress):
				result.Status = "in_progress"
			case errors.Is(err, erasure.ErrSubjectNotBlocked):
				result.Status = "subject_not_blocked"
			case err != nil || !r.ValidFor(c.RequestID):
				result.Status = "store_unavailable"
			default:
				result.Status, result.Counts = "completed", r.Counts
				if stdout.Encode(result) != nil {
					return 1
				}
				continue
			}
		}
		exit = 1
		if stderr.Encode(result) != nil || ctx.Err() != nil {
			return 1
		}
	}
	return exit
}
