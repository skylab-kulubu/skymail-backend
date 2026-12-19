package main

import (
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"

	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
)

// /healthz and /metrics listen on the container's loopback alone, and the
// image's health check still reaches them there.
func TestHealthAndMetricsListenOnTheLoopbackOnly(t *testing.T) {
	listener, err := net.Listen("tcp", listenAddress(0))
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() {
		t.Fatalf("listens on %s", addr)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	go server.Serve(listener)
	defer server.Close()
	getenv := func(name string) string {
		if name == exchangeworker.PortEnv {
			return strconv.Itoa(addr.Port)
		}
		return ""
	}
	if code := healthcheck(getenv, io.Discard); code != 0 {
		t.Fatalf("healthcheck exit %d", code)
	}
}
