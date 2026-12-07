package exchangeworker_test

import (
	"context"
	"testing"

	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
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
	h := newHarness(t)
	c := h.command(exchangecmd.OperationAdd)
	c.TraceParent = parent
	h.worker.Handle(context.Background(), h.delivery(t, c))
	h.settled(t, "publish skymail.alias.added", "ack")
	r := h.result(t)
	if len(r.TraceParent) != len(parent) || r.TraceParent[:35] != parent[:35] || r.TraceParent == parent {
		t.Fatalf("result's traceparent %q, want a child of %q", r.TraceParent, parent)
	}

	// A command without one starts a trace of its own.
	h = newHarness(t)
	c = h.command(exchangecmd.OperationAdd)
	h.worker.Handle(context.Background(), h.delivery(t, c))
	if r := h.result(t); len(r.TraceParent) != len(parent) || r.TraceParent[3:35] == parent[3:35] {
		t.Fatalf("result's traceparent %q", r.TraceParent)
	}
}
