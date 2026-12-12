package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skykit-go/events"
)

func TestErasureEventsSettings(t *testing.T) {
	for _, tc := range []struct {
		general, consume, publish, budget string
		valid                             bool
	}{
		{"", "", "", "", true},
		{"true", "", "", "", true},
		{"false", "true", "", "", false},
		{"true", "false", "true", "", false},
		{"true", "false", "false", "", true},
		{"true", "true", "false", "", true},
		{"true", "true", "true", "45s", true},
		{"true", "invalid", "", "", false},
		{"true", "true", "invalid", "", false},
		{"true", "true", "", "invalid", false},
		{"true", "true", "", "1s", false},
		{"true", "true", "", "-1s", false},
	} {
		cfg, err := eventsSettingsFromEnv(eventsEnv(map[string]string{
			"EVENTS_ENABLED": tc.general, "EVENTS_ERASURE_ENABLED": tc.consume, "EVENTS_PUBLISH_ENABLED": tc.publish,
			"ACCOUNT_ERASURE_EVENT_TIMEOUT": tc.budget, events.HostEnv: "test", events.UsernameEnv: "test", events.PasswordEnv: "unused",
		}))
		if (err == nil) != tc.valid || err != nil && strings.Contains(err.Error(), "invalid") {
			t.Fatalf("wrong validation for %+v", tc)
		}
		if !tc.valid {
			continue
		}
		if cfg.Erasure != (tc.consume == "true") || cfg.Publish != (tc.publish == "true") {
			t.Fatal("erasure must be separately enabled")
		}
		if cfg.Erasure {
			want := 30 * time.Second
			if tc.budget != "" {
				want = 45 * time.Second
			}
			if cfg.ErasureTimeout != want {
				t.Fatal("event budget not applied")
			}
		}
		if !cfg.Publish {
			run := startErasureReplies(context.Background(), cfg, nil, nil)
			if run != nil {
				t.Fatal("publisher started while disabled")
			}
			run.wait()
			if run.Prometheus() != "" {
				t.Fatal("disabled relay exported metrics")
			}
		}
	}
}
