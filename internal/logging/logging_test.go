package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skykit-go/obs/zerologobs"
)

func lines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("not one JSON object: %q", line)
		}
		out = append(out, m)
	}
	return out
}

// A Logf line of SkyMail's packages ({"event":...}) is written as the
// contract's line: its event the message, its level the line's, the rest
// members; nothing of it is left as text inside msg.
func TestWriteLine(t *testing.T) {
	var buf bytes.Buffer
	logger := zerologobs.New(&buf, "skymail-backend")
	write(context.Background(), logger, `{"event":"exchange_command_publish_failed","level":"warn","id":"0193","attempts":2,"retry_in":"2s"}`)
	write(context.Background(), logger, `{"event":"exchange_command_published","id":"0194","type":"add","version":3}`)
	write(context.Background(), logger, `{"event":"exchange_result_invalid","level":"error","id":"0195"}`)
	write(context.Background(), logger, `not json at all`)
	write(context.Background(), logger, `{"level":"warn","no":"event"}`)
	write(context.Background(), logger, `{"event":"x","msg":"clash","time":"then","service":"other"}`)

	got := lines(t, buf.String())
	if len(got) != 6 {
		t.Fatalf("%d lines: %s", len(got), buf.String())
	}
	first := got[0]
	if first["msg"] != "exchange_command_publish_failed" || first["level"] != "warn" || first["id"] != "0193" ||
		first["attempts"] != float64(2) || first["retry_in"] != "2s" || first["service"] != "skymail-backend" {
		t.Fatalf("first: %v", first)
	}
	if _, ok := first["event"]; ok {
		t.Fatalf("event kept beside msg: %v", first)
	}
	if got[1]["level"] != "info" || got[1]["msg"] != "exchange_command_published" || got[1]["version"] != float64(3) {
		t.Fatalf("second: %v", got[1])
	}
	if got[2]["level"] != "error" {
		t.Fatalf("third: %v", got[2])
	}
	// Text that is no JSON object is the message, as before.
	if got[3]["msg"] != "not json at all" || got[3]["level"] != "info" {
		t.Fatalf("text: %v", got[3])
	}
	if got[4]["msg"] != "" && got[4]["msg"] != nil || got[4]["level"] != "warn" || got[4]["no"] != "event" {
		t.Fatalf("no event: %v", got[4])
	}
	// A member named as the contract's own does not overwrite it.
	if got[5]["msg"] != "x" || got[5]["service"] != "skymail-backend" || got[5]["line_msg"] != "clash" ||
		got[5]["line_time"] != "then" || got[5]["line_service"] != "other" {
		t.Fatalf("clash: %v", got[5])
	}
	if strings.Count(buf.String(), `"msg"`) != 5 {
		t.Fatalf("msg twice in a line: %s", buf.String())
	}
}

// Setup makes the global zerolog logger and slog's default write the
// contract's lines (time, level, msg, service) to w, with the ids of the
// context.
func TestNew(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "")
	var buf bytes.Buffer
	z, s := New(&buf, "skymail-backend")
	ctx := obs.WithRequestID(context.Background(), "abc-123")
	z.Info().Ctx(ctx).Str("k", "v").Msg("zerolog line")
	s.InfoContext(ctx, "slog line", slog.String("k", "v"))
	for _, m := range lines(t, buf.String()) {
		if m["service"] != "skymail-backend" || m["level"] != "info" || m["request_id"] != "abc-123" || m["k"] != "v" {
			t.Fatalf("line: %v", m)
		}
		if ts, _ := m["time"].(string); !strings.HasSuffix(ts, "Z") || len(ts) != len("2026-12-07T10:00:00.123Z") {
			t.Fatalf("time: %v", m)
		}
	}
	_ = zerolog.Nop()
}

// A line written while work is handled carries the work's ids.
func TestWriteLineWithContext(t *testing.T) {
	var buf bytes.Buffer
	logger := zerologobs.New(&buf, "skymail-backend")
	parent := "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	ctx := obs.ContextWithTraceParent(context.Background(), parent)
	write(ctx, logger, `{"event":"exchange_command_done","id":"0194"}`)
	write(ctx, logger, `not json`)
	for _, m := range lines(t, buf.String()) {
		if m["trace_id"] != parent[3:35] || m["span_id"] != parent[36:52] {
			t.Fatalf("line without the work's ids: %v", m)
		}
	}
}
