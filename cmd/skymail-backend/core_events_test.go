package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/logging"
)

// The events packages' lines keep their level: a warning stays a warning,
// an error an error, the rest is info.
func TestLogfKeepsTheLevel(t *testing.T) {
	var out bytes.Buffer
	previous := log.Logger
	log.Logger = zerolog.New(&out)
	t.Cleanup(func() { log.Logger = previous })
	for line, want := range map[string]string{
		`{"event":"events_retry","level":"warn","queue":%q}`: "warn",
		`{"event":"x","level":"error","queue":%q}`:           "error",
		`{"event":"events_handled","queue":%q}`:              "info",
		`not json %s`:                                        "info",
	} {
		out.Reset()
		logging.Logf(line, "skymail.core")
		var got struct {
			Level   string `json:"level"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Level != want {
			t.Errorf("%s: level %q, want %q (%v)", line, got.Level, want, err)
		}
	}
}
