// Bu dosya skylab-kulubu/core-backend@1cf6fc74 internal/events/metrics.go dosyasından kopyalanmıştır
// (core'un tüketicisi; scripts/events-copy.sh, ADR-0071 eki 2026-12-04: aynı kalıp).

package events

import (
	"fmt"
	"slices"
	"strings"
	"sync"
)

// metrics are the consumer's counters, by queue. They name no event and no
// person.
type metrics struct {
	mu              sync.Mutex
	queues          []string
	connected       bool
	connectFailures int64
	consuming       map[string]bool
	consumedTotal   map[[2]string]int64
	redelivers      map[string]int64
	retries         map[string]int64
	// waits names the delayed retries' wait queues (10s, 1m, …), in order.
	waits  []string
	delays map[[2]string]int64
	dlq    map[[2]string]int64
	// legacies counts deliveries in a legacy envelope, by queue (ADR-0071,
	// 2026-12-04 addendum: the migration's last step waits for none).
	legacies map[string]int64
}

func newMetrics(waits []string) *metrics {
	return &metrics{
		consuming:     map[string]bool{},
		consumedTotal: map[[2]string]int64{},
		redelivers:    map[string]int64{},
		retries:       map[string]int64{},
		waits:         waits,
		delays:        map[[2]string]int64{},
		dlq:           map[[2]string]int64{},
		legacies:      map[string]int64{},
	}
}

func (m *metrics) addQueue(queue string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queues = append(m.queues, queue)
	slices.Sort(m.queues)
}

func (m *metrics) setConnected(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.connected = on
}

func (m *metrics) connectFailed() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.connectFailures++
}

func (m *metrics) setConsuming(queue string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.consuming[queue] = on
}

func (m *metrics) consumed(queue, outcome string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.consumedTotal[[2]string{queue, outcome}]++
}

func (m *metrics) deadLettered(queue, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.consumedTotal[[2]string{queue, OutcomeDeadLettered}]++
	m.dlq[[2]string{queue, reason}]++
}

func (m *metrics) redelivered(queue string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.redelivers[queue]++
}

func (m *metrics) legacy(queue string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.legacies[queue]++
}

func (m *metrics) retried(queue string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retries[queue]++
}

func (m *metrics) delayed(queue, wait string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.consumedTotal[[2]string{queue, OutcomeDelayed}]++
	m.delays[[2]string{queue, wait}]++
}

// Prometheus is the consumer's state and counters in Prometheus' text
// format, every subscribed queue's series present from the start. A nil
// consumer (EVENTS_ENABLED off) reports enabled 0 and nothing else.
func (c *Consumer) Prometheus() string {
	var out strings.Builder
	if c == nil {
		out.WriteString("# TYPE skymail_events_enabled gauge\nskymail_events_enabled 0\n")
		return out.String()
	}
	m := c.metrics
	m.mu.Lock()
	defer m.mu.Unlock()
	out.WriteString("# TYPE skymail_events_enabled gauge\nskymail_events_enabled 1\n")
	fmt.Fprintf(&out, "# TYPE skymail_events_connected gauge\nskymail_events_connected %d\n", boolInt(m.connected))
	fmt.Fprintf(&out, "# TYPE skymail_events_connect_failures_total counter\nskymail_events_connect_failures_total %d\n", m.connectFailures)
	out.WriteString("# TYPE skymail_events_consuming gauge\n")
	for _, q := range m.queues {
		fmt.Fprintf(&out, "skymail_events_consuming{queue=%q} %d\n", q, boolInt(m.consuming[q]))
	}
	out.WriteString("# TYPE skymail_events_consumed_total counter\n")
	for _, q := range m.queues {
		for _, o := range outcomes {
			fmt.Fprintf(&out, "skymail_events_consumed_total{queue=%q,outcome=%q} %d\n", q, o, m.consumedTotal[[2]string{q, o}])
		}
	}
	out.WriteString("# TYPE skymail_events_redelivered_total counter\n")
	for _, q := range m.queues {
		fmt.Fprintf(&out, "skymail_events_redelivered_total{queue=%q} %d\n", q, m.redelivers[q])
	}
	out.WriteString("# TYPE skymail_events_retries_total counter\n")
	for _, q := range m.queues {
		fmt.Fprintf(&out, "skymail_events_retries_total{queue=%q} %d\n", q, m.retries[q])
	}
	out.WriteString("# TYPE skymail_events_delayed_retries_total counter\n")
	for _, q := range m.queues {
		for _, w := range m.waits {
			fmt.Fprintf(&out, "skymail_events_delayed_retries_total{queue=%q,wait=%q} %d\n", q, w, m.delays[[2]string{q, w}])
		}
	}
	out.WriteString("# TYPE skymail_events_legacy_envelope_total counter\n")
	for _, q := range m.queues {
		fmt.Fprintf(&out, "skymail_events_legacy_envelope_total{queue=%q} %d\n", q, m.legacies[q])
	}
	out.WriteString("# TYPE skymail_events_dlq_total counter\n")
	for _, q := range m.queues {
		for _, r := range reasons {
			fmt.Fprintf(&out, "skymail_events_dlq_total{queue=%q,reason=%q} %d\n", q, r, m.dlq[[2]string{q, r}])
		}
	}
	return out.String()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
