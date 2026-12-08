package exchangeworker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skykit-go/obs/zerologobs"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
	"github.com/skylab-kulubu/skymail-backend/internal/logging"
)

// The command's handling continues the trace of the request that wrote it
// (the observability contract, §2.3): its result carries a span of the
// worker's under that trace, a child of the command's traceparent.
func TestHandleContinuesTheTrace(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_TRACES_EXPORTER", "")
	shutdown, err := obs.Setup(context.Background(), obs.Config{ServiceName: "skymail-exchange-worker"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	const parent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	// The worker's lines as main writes them (logging.LogfContext).
	var lines bytes.Buffer
	saved := log.Logger
	log.Logger = zerologobs.New(&lines, "skymail-exchange-worker")
	t.Cleanup(func() { log.Logger = saved })
	h := newHarness(t)
	h.worker = exchangeworker.NewWorker(events.Broker{}, h.claims, "yildizskylab.com", h.fake,
		h.results, h.retries, h.metrics, exchangeworker.Options{
			RetryDelays: []time.Duration{time.Millisecond, time.Millisecond},
			Now:         func() time.Time { return h.now },
			Logf:        logging.Logf, LogContext: logging.LogfContext,
		})
	c := h.command(exchangecmd.OperationAdd)
	c.TraceParent = parent
	h.worker.Handle(context.Background(), h.delivery(t, c))
	h.settled(t, "publish skymail.alias.added", "ack")
	r := h.result(t)
	if len(r.TraceParent) != len(parent) || r.TraceParent[:35] != parent[:35] || r.TraceParent == parent {
		t.Fatalf("result's traceparent %q, want a child of %q", r.TraceParent, parent)
	}
	// The line of the result carries the handling's ids: the trace's, and
	// the span the result was published under.
	var done map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(lines.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("not JSON: %q", raw)
		}
		if m["msg"] == "exchange_command_done" {
			done = m
		}
	}
	if done == nil || done["trace_id"] != parent[3:35] || done["span_id"] != r.TraceParent[36:52] {
		t.Fatalf("the result's line: %v\n%s", done, lines.String())
	}

	// A command without one starts a trace of its own.
	h = newHarness(t)
	c = h.command(exchangecmd.OperationAdd)
	h.worker.Handle(context.Background(), h.delivery(t, c))
	if r := h.result(t); len(r.TraceParent) != len(parent) || r.TraceParent[3:35] == parent[3:35] {
		t.Fatalf("result's traceparent %q", r.TraceParent)
	}
}
