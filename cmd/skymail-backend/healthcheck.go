// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb healthcheck.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/config"
)

// healthcheckCommandName is the container's health check (Dockerfile
// HEALTHCHECK): `skymail-backend healthcheck` asks this container's own
// SkyMail for GET /readyz. The image needs no curl or wget for it.
const healthcheckCommandName = "healthcheck"

// healthcheckTimeout stays under Swarm's timeout for the check (5 s) and over
// readiness's own database ping (health.DefaultPingTimeout, 2 s).
const healthcheckTimeout = 3 * time.Second

// runHealthcheck exits 0 when SkyMail on APP_PORT (3000 unset) answers
// /readyz with 2xx, and 1 otherwise; it writes why to stderr.
func runHealthcheck(args []string, getenv func(string) string, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "usage: skymail-backend %s (no arguments; APP_PORT is read from the environment)\n", healthcheckCommandName)
		return 1
	}
	port := strings.TrimSpace(getenv("APP_PORT"))
	if port == "" || port == "0" {
		port = "3000"
	}
	client := &http.Client{Timeout: healthcheckTimeout}
	response, err := client.Get("http://127.0.0.1:" + port + "/readyz")
	if err != nil {
		fmt.Fprintf(stderr, "skymail-backend healthcheck: %v\n", err)
		return 1
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		fmt.Fprintf(stderr, "skymail-backend healthcheck: /readyz answered %d\n", response.StatusCode)
		return 1
	}
	return 0
}

// healthcheckEnv reads the environment as the server does (APP_PORT for the
// health check, the database addresses for the migrate command).
func healthcheckEnv() func(string) string {
	if err := config.LoadEnv(); err != nil {
		return os.Getenv
	}
	return config.Value
}

// openReadinessDatabase opens readiness's own one-connection pool, so a main
// pool whose connections are all busy does not make the task look broken.
// Nothing connects until the first ping.
func openReadinessDatabase(databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("readiness: the database address cannot be read")
	}
	cfg.MaxConns = 1
	cfg.MinConns = 0
	cfg.MaxConnLifetime = 24 * time.Hour
	cfg.MaxConnIdleTime = 24 * time.Hour
	return pgxpool.NewWithConfig(context.Background(), cfg)
}
