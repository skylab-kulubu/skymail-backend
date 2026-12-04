// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/bouncereader/config.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

// Package reader reads the info@ mailbox into SkyMail's index (SPEC §6.1–6.3,
// ADR-0100 decision 5–6): every minute it lists the whole mailbox's messages
// received since its watermark (less 15 minutes, so a window overlaps the
// last), oldest first, through Graph; drafts and the Outbox are passed
// over, an item read before is not indexed again, and a new one is
// classified (Classify), put in its conversation and given its access rows
// in one transaction. Once a night it reads the last 7 days again for what
// a window missed. On reads nothing received before its opening, its first
// poll: info@'s past stays out of the index.
//
// One process reads at a time (a Postgres advisory lock). Nothing it logs
// or records names a person, an address or a subject: counts, Graph's
// status and error code, a class of failure.
package reader

import (
	"fmt"
	"strings"
)

// Mode is SKYMAIL_READER.
type Mode string

const (
	// ModeOff (or unset): nothing reads the mailbox.
	ModeOff Mode = "off"
	// ModeDryRun reads and classifies, and writes nothing but its own place
	// in the mailbox: the counts say what on would index.
	ModeDryRun Mode = "dry-run"
	// ModeOn indexes.
	ModeOn Mode = "on"
)

// EnvMode is the variable the mode is read from.
const EnvMode = "SKYMAIL_READER"

// ModeFromEnv reads SKYMAIL_READER: off (or unset), dry-run or on; any other
// value stops startup.
func ModeFromEnv(getenv func(string) string) (Mode, error) {
	raw := strings.TrimSpace(getenv(EnvMode))
	switch Mode(raw) {
	case "", ModeOff:
		return ModeOff, nil
	case ModeDryRun, ModeOn:
		return Mode(raw), nil
	}
	return "", fmt.Errorf("%s must be off, dry-run or on, not %q", EnvMode, raw)
}
