package outbound_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skymail-backend/internal/outbound"
)

const parent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"

func headers(t *testing.T, transport http.RoundTripper) http.Header {
	t.Helper()
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	t.Cleanup(server.Close)
	ctx := obs.ContextWithTraceParent(obs.WithRequestID(context.Background(), "req-42"), parent)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/x?q=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("tracestate", "vendor=1")
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return got
}

// The platform's services get the request id and the trace; tracestate
// never goes.
func TestOurs(t *testing.T) {
	got := headers(t, outbound.Ours(nil))
	if got.Get("X-Request-Id") != "req-42" {
		t.Fatalf("X-Request-Id %q", got.Get("X-Request-Id"))
	}
	if tp := got.Get("traceparent"); len(tp) != 55 || tp[3:35] != parent[3:35] {
		t.Fatalf("traceparent %q", tp)
	}
	if got.Get("tracestate") != "" {
		t.Fatalf("tracestate %q", got.Get("tracestate"))
	}
}

// Microsoft gets the trace (its client span is ours) but not the request
// id: the contract carries it between the platform's services only.
func TestThirdParty(t *testing.T) {
	got := headers(t, outbound.ThirdParty(nil))
	if _, ok := got["X-Request-Id"]; ok {
		t.Fatalf("X-Request-Id went to a third party: %q", got.Get("X-Request-Id"))
	}
	if tp := got.Get("traceparent"); len(tp) != 55 || tp[3:35] != parent[3:35] {
		t.Fatalf("traceparent %q", tp)
	}
	if got.Get("tracestate") != "" {
		t.Fatalf("tracestate %q", got.Get("tracestate"))
	}
}
