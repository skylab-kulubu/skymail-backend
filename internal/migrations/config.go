// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/migrations/config.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

// Package migrations applies the schema version bundled with the application
// (skykit-go's pgmigrate, as skynotify-backend does, without its legacy
// baseline: SkyMail's database starts empty).
package migrations

import (
	"errors"
	"strings"
)

type Mode string

const (
	// ModeOff starts without touching the schema (the default).
	ModeOff Mode = "off"
	// ModeApply applies the embedded migrations before listening.
	ModeApply Mode = "apply"
)

// ModeFromEnv reads DATABASE_MIGRATIONS_MODE: off (also when unset) or apply.
// Anything else stops startup.
func ModeFromEnv(getenv func(string) string) (Mode, error) {
	switch mode := Mode(strings.TrimSpace(getenv("DATABASE_MIGRATIONS_MODE"))); mode {
	case "", ModeOff:
		return ModeOff, nil
	case ModeApply:
		return ModeApply, nil
	default:
		return "", errors.New("DATABASE_MIGRATIONS_MODE must be off or apply")
	}
}
