package reader

import (
	"fmt"
	"io"
	"sort"
	"sync"
	"time"
)

// Metrics counts what the reader did, for /v1/metrics (Prometheus text):
// polls, messages read and what became of them, classes, hints, and how
// late the newest message was indexed. Counts only, never a name.
type Metrics struct {
	mu          sync.Mutex
	mode        Mode
	polls       map[string]int64
	messages    map[string]int64
	classes     map[string]int64
	hints       map[string]int64
	sends       map[string]int64
	reconciled  int64
	lagSeconds  float64
	lastSuccess time.Time
}

// NewMetrics counts for a reader in mode.
func NewMetrics(mode Mode) *Metrics {
	return &Metrics{mode: mode, polls: map[string]int64{}, messages: map[string]int64{}, classes: map[string]int64{}, hints: map[string]int64{}, sends: map[string]int64{}}
}

func (m *Metrics) poll(result string, at time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.polls[result]++
	if result == "ok" {
		m.lastSuccess = at
	}
}

func (m *Metrics) reconcile() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reconciled++
}

func (m *Metrics) add(c Counts) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, v := range c.Messages {
		m.messages[k] += v
	}
	for k, v := range c.Classes {
		m.classes[k] += v
	}
	for k, v := range c.Hints {
		m.hints[k] += v
	}
	for k, v := range c.Sends {
		m.sends[k] += v
	}
	if c.lagSet {
		m.lagSeconds = c.Lag.Seconds()
	}
}

// WriteTo writes the metrics in Prometheus' text format.
func (m *Metrics) WriteTo(w io.Writer) (int64, error) {
	if m == nil {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	write := func(format string, args ...any) {
		k, _ := fmt.Fprintf(w, format, args...)
		n += int64(k)
	}
	family := func(name, help string, values map[string]int64, label string) {
		write("# HELP %s %s\n# TYPE %s counter\n", name, help, name)
		keys := make([]string, 0, len(values))
		for k := range values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			write("%s{mode=%q,%s=%q} %d\n", name, string(m.mode), label, k, values[k])
		}
	}
	family("skymail_reader_polls_total", "Polls of info@ by result (ok, failed, skipped: another task held the lock).", m.polls, "result")
	family("skymail_reader_messages_total", "Messages the reader listed, by what became of them (indexed, duplicate, known, draft, outbox, before_opening, gone, body_too_large, body_refused, junk_changed, unindexable; dry-run: would_index).", m.messages, "result")
	family("skymail_reader_classified_total", "Indexed messages by class (person, team, person_team).", m.classes, "class")
	family("skymail_reader_hints_total", "Team-view hints given (bcc, released_address).", m.hints, "hint")
	family("skymail_reader_send_checks_total", "SkyMail's sends checked against their sent copies: confirmed, or from_mismatch (the alarm: it left from another address than asked).", m.sends, "result")
	write("# HELP skymail_reader_reconciliations_total Nightly 7-day passes done.\n# TYPE skymail_reader_reconciliations_total counter\n")
	write("skymail_reader_reconciliations_total{mode=%q} %d\n", string(m.mode), m.reconciled)
	write("# HELP skymail_reader_lag_seconds How long after it arrived the newest message of the last poll that indexed one was indexed.\n# TYPE skymail_reader_lag_seconds gauge\n")
	write("skymail_reader_lag_seconds{mode=%q} %g\n", string(m.mode), m.lagSeconds)
	last := 0.0
	if !m.lastSuccess.IsZero() {
		last = float64(m.lastSuccess.Unix())
	}
	write("# HELP skymail_reader_last_success_timestamp_seconds When a poll last succeeded (0: not yet).\n# TYPE skymail_reader_last_success_timestamp_seconds gauge\n")
	write("skymail_reader_last_success_timestamp_seconds{mode=%q} %g\n", string(m.mode), last)
	return n, nil
}
