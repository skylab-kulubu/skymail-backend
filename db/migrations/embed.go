// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb db/migrations/embed.go dosyasından kopyalanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

// Package migrations embeds the SQL migration set in the application binary.
package migrations

import "embed"

// Files contains every up and down migration shipped with this build.
//
//go:embed *.sql
var Files embed.FS
