package send

import (
	"fmt"
	"io"
	"sort"
	"sync"
)

// Metrics counts sends by how they ended, for /v1/metrics (Prometheus
// text): sent, unknown, failed, send_as_denied, rate_limited, replayed.
// Counts only, never a name or an address.
type Metrics struct {
	mu      sync.Mutex
	results map[string]int64
}

// NewMetrics counts from zero.
func NewMetrics() *Metrics { return &Metrics{results: map[string]int64{}} }

func (m *Metrics) count(result string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.results[result]++
}

// WriteTo writes the metrics in Prometheus' text format.
func (m *Metrics) WriteTo(w io.Writer) (int64, error) {
	if m == nil {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	k, _ := fmt.Fprintf(w, "# HELP skymail_send_total Sends by how they ended (sent; unknown: Graph gave no clear answer; failed; send_as_denied: the address is not an alias in Exchange; rate_limited; replayed: the same Idempotency-Key answered again; retried: a passing failure tried again by the same request).\n# TYPE skymail_send_total counter\n")
	n += int64(k)
	keys := make([]string, 0, len(m.results))
	for key := range m.results {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		k, _ := fmt.Fprintf(w, "skymail_send_total{result=%q} %d\n", key, m.results[key])
		n += int64(k)
	}
	return n, nil
}
