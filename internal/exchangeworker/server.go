package exchangeworker

import (
	"encoding/json"
	"net/http"
	"sync/atomic"

	"github.com/skylab-kulubu/skykit-go/obs"
)

// Server is the worker's internal HTTP: GET /healthz and GET /metrics, on the
// container's loopback only (no route on the edge, none on the network).
type Server struct {
	metrics  *Metrics
	stopping atomic.Bool
}

// NewServer serves m.
func NewServer(m *Metrics) *Server { return &Server{metrics: m} }

// Stopping makes /healthz answer 503 from now on: the task is shutting
// down.
func (s *Server) Stopping() { s.stopping.Store(true) }

// Handler routes the two paths.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// healthz is liveness: the process answers and is not shutting down.
	// RabbitMQ and Exchange are reported, not required: a container that
	// restarts does not bring either back, and the metrics alarm on them.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		status := "ok"
		if s.stopping.Load() {
			status = "stopping"
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		s.metrics.mu.Lock()
		connected, consuming := s.metrics.connected, s.metrics.consuming
		s.metrics.mu.Unlock()
		session := s.metrics.session != nil && s.metrics.session()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": status, "rabbitmq": connected, "consuming": consuming, "exchange_session": session,
		})
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		w.Header().Set("Cache-Control", "no-store")
		// The worker's families, then the Go runtime's and the process's
		// (go_*, process_*).
		_, _ = w.Write([]byte(s.metrics.Prometheus() + obs.RuntimePrometheus()))
	})
	return mux
}
