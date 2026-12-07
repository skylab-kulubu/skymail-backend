// Package logging is how SkyMail's processes log (the platform's internal
// observability contract, §2.1): one JSON object per line on stdout, with
// time (UTC, milliseconds), level (debug, info, warn, error), msg and
// service, and request_id, trace_id and span_id from the context of the
// line (zerolog's Event.Ctx, slog's InfoContext). zerolog writes SkyMail's
// own lines (skykit-go/obs/zerologobs); slog the lines of skykit-go's
// packages (events, obs's access line), through skykit-go/obs's handler:
// both alike.
package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skykit-go/obs/zerologobs"
)

// New is service's zerolog logger and slog logger writing to w.
// OTEL_SERVICE_NAME, when set, names the service instead.
func New(w io.Writer, service string) (zerolog.Logger, *slog.Logger) {
	return zerologobs.New(w, service), slog.New(obs.NewLogHandler(w, obs.LogOptions{Service: service}))
}

// Init makes service's loggers on stdout the process's: zerolog's global
// log.Logger and slog's default. Call it first in main, before any
// goroutine logs and before a logger is handed on (log.Logger is copied).
// It returns the slog logger, for skykit-go's packages.
func Init(service string) *slog.Logger {
	z, s := New(os.Stdout, service)
	log.Logger = z
	slog.SetDefault(s)
	return s
}

// Logf writes a line of SkyMail's packages that log through a Printf-like
// func (exchangesync, coreevents, the Exchange worker: a JSON object as
// text, {"event":"exchange_command_done","level":"warn",...}) with the
// global logger: the event is the line's msg, its level the line's, the
// other members the line's. Without it the object would be text inside
// msg. A line that is no JSON object is the msg as it is.
func Logf(format string, args ...any) {
	write(context.Background(), log.Logger, fmt.Sprintf(format, args...))
}

// LogfContext is Logf with the line's context: a line written while an
// event or a command is handled carries that work's request_id, trace_id
// and span_id (zerologobs' hook reads them from ctx).
func LogfContext(ctx context.Context, format string, args ...any) {
	write(ctx, log.Logger, fmt.Sprintf(format, args...))
}

// reserved are the members a line of the contract has of its own; one of
// them in a Logf line is written as line_<name>.
var reserved = map[string]bool{
	zerolog.MessageFieldName: true, "msg": true, "message": true, zerolog.TimestampFieldName: true, "time": true,
	obs.ServiceKey: true, obs.RequestIDKey: true, obs.TraceIDKey: true, obs.SpanIDKey: true,
}

func write(ctx context.Context, logger zerolog.Logger, line string) {
	members := map[string]any{}
	decoder := json.NewDecoder(bytes.NewReader([]byte(line)))
	decoder.UseNumber()
	if err := decoder.Decode(&members); err != nil || decoder.More() {
		logger.Info().Ctx(ctx).Msg(line)
		return
	}
	name, _ := members["event"].(string)
	level, _ := members["level"].(string)
	delete(members, "event")
	delete(members, "level")
	for key, value := range members {
		if reserved[key] {
			delete(members, key)
			members["line_"+key] = value
		}
	}
	var event *zerolog.Event
	switch level {
	case "error":
		event = logger.Error()
	case "warn":
		event = logger.Warn()
	default:
		event = logger.Info()
	}
	event.Ctx(ctx).Fields(members).Msg(name)
}
