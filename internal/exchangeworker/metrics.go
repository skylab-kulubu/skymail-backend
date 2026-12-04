package exchangeworker

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

// The outcomes of a command (skymail_exchange_commands_total's label).
const (
	OutcomeDone         = "done"
	OutcomeAlready      = "already"
	OutcomeFailed       = "failed"
	OutcomeDelayed      = "delayed"
	OutcomeDeadLettered = "dead_lettered"
	// OutcomeStale: SkyMail said the command is no longer live (410);
	// nothing applied, no result.
	OutcomeStale = "stale"
)

// Why a delivery went to the DLQ (skymail_exchange_dead_lettered_total's).
const (
	DLQInvalidEnvelope  = "invalid_envelope"
	DLQNotACommand      = "not_a_command"
	DLQRetriesExhausted = "retries_exhausted"
	DLQRetryUnavailable = "retry_unavailable"
	// DLQUnknownCommand: SkyMail has no record of the command (404).
	DLQUnknownCommand = "unknown_command"
)

var (
	metricTypes    = []string{"add", "remove", "unknown"}
	metricOutcomes = []string{OutcomeDone, OutcomeAlready, OutcomeFailed, OutcomeDelayed, OutcomeDeadLettered, OutcomeStale}
	dlqReasons     = []string{DLQInvalidEnvelope, DLQNotACommand, DLQRetriesExhausted, DLQRetryUnavailable, DLQUnknownCommand}
	// durationBuckets are seconds, up to the bridge's 90 s bound.
	durationBuckets = []float64{0.25, 0.5, 1, 2, 5, 10, 30, 60, 90}
	publishTargets  = []string{"result", "retry"}
)

// Metrics are the worker's counters. They name no address and no person.
type Metrics struct {
	mu         sync.Mutex
	commands   map[[2]string]int64
	failures   map[string]int64
	attempts   map[string]int64
	dlq        map[string]int64
	retries    int64
	durations  map[string]*histogram
	publish    map[[2]string]int64
	connected  bool
	consuming  bool
	session    func() bool
	publishing *events.PublishConnection
	// certificateNotAfter is when the Exchange certificate expires (exo).
	certificateNotAfter time.Time
}

// WithCertificate reports when the Exchange certificate expires, for an
// alarm well before Entra refuses it.
func (m *Metrics) WithCertificate(notAfter time.Time) *Metrics {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.certificateNotAfter = notAfter
	return m
}

type histogram struct {
	counts []int64
	sum    float64
	count  int64
}

// NewMetrics are zero metrics; session says whether Exchange is reachable,
// publishing is the publishing connection.
func NewMetrics(session func() bool, publishing *events.PublishConnection) *Metrics {
	m := &Metrics{
		commands: map[[2]string]int64{}, failures: map[string]int64{}, attempts: map[string]int64{}, dlq: map[string]int64{},
		durations: map[string]*histogram{}, publish: map[[2]string]int64{},
		session: session, publishing: publishing,
	}
	for _, t := range metricTypes {
		m.durations[t] = &histogram{counts: make([]int64, len(durationBuckets))}
	}
	return m
}

// typeLabel is a command type's label: add, remove, or unknown.
func typeLabel(op exchangecmd.Operation) string {
	if op.Valid() {
		return string(op)
	}
	return "unknown"
}

func (m *Metrics) command(op exchangecmd.Operation, outcome string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commands[[2]string{typeLabel(op), outcome}]++
}

func (m *Metrics) failed(op exchangecmd.Operation, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commands[[2]string{typeLabel(op), OutcomeFailed}]++
	m.failures[reason]++
}

func (m *Metrics) deadLettered(op exchangecmd.Operation, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commands[[2]string{typeLabel(op), OutcomeDeadLettered}]++
	m.dlq[reason]++
}

// attemptFailed counts a transient failure of one attempt by its class (the
// session's, the configuration's, SkyMail's API, Exchange's state): the
// alarm's lead before the DLQ. A class it does not know counts as unknown.
func (m *Metrics) attemptFailed(class string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Contains(TransientClasses, class) {
		class = ClassUnknown
	}
	m.attempts[class]++
}

func (m *Metrics) retried() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retries++
}

func (m *Metrics) observe(op exchangecmd.Operation, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.durations[typeLabel(op)]
	s := d.Seconds()
	for i, le := range durationBuckets {
		if s <= le {
			h.counts[i]++
		}
	}
	h.sum += s
	h.count++
}

func (m *Metrics) publishFailed(target string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publish[[2]string{target, events.PublishFailure(err)}]++
}

func (m *Metrics) setConnected(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.connected = on
}

func (m *Metrics) setConsuming(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.consuming = on
}

// Prometheus is the metrics in Prometheus' text format, every series there
// from the start.
func (m *Metrics) Prometheus() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	b.WriteString("# TYPE skymail_exchange_commands_total counter\n")
	for _, t := range metricTypes {
		for _, o := range metricOutcomes {
			fmt.Fprintf(&b, "skymail_exchange_commands_total{type=%q,outcome=%q} %d\n", t, o, m.commands[[2]string{t, o}])
		}
	}
	b.WriteString("# TYPE skymail_exchange_failures_total counter\n")
	for _, r := range exchangecmd.Reasons {
		fmt.Fprintf(&b, "skymail_exchange_failures_total{reason=%q} %d\n", r, m.failures[r])
	}
	b.WriteString("# TYPE skymail_exchange_attempt_failures_total counter\n")
	for _, c := range TransientClasses {
		fmt.Fprintf(&b, "skymail_exchange_attempt_failures_total{class=%q} %d\n", c, m.attempts[c])
	}
	b.WriteString("# TYPE skymail_exchange_dead_lettered_total counter\n")
	for _, r := range dlqReasons {
		fmt.Fprintf(&b, "skymail_exchange_dead_lettered_total{reason=%q} %d\n", r, m.dlq[r])
	}
	fmt.Fprintf(&b, "# TYPE skymail_exchange_retries_total counter\nskymail_exchange_retries_total %d\n", m.retries)
	b.WriteString("# TYPE skymail_exchange_command_duration_seconds histogram\n")
	for _, t := range metricTypes[:2] {
		h := m.durations[t]
		for i, le := range durationBuckets {
			fmt.Fprintf(&b, "skymail_exchange_command_duration_seconds_bucket{type=%q,le=%q} %d\n", t, trimFloat(le), h.counts[i])
		}
		fmt.Fprintf(&b, "skymail_exchange_command_duration_seconds_bucket{type=%q,le=\"+Inf\"} %d\n", t, h.count)
		fmt.Fprintf(&b, "skymail_exchange_command_duration_seconds_sum{type=%q} %g\n", t, h.sum)
		fmt.Fprintf(&b, "skymail_exchange_command_duration_seconds_count{type=%q} %d\n", t, h.count)
	}
	b.WriteString("# TYPE skymail_exchange_publish_failures_total counter\n")
	for _, target := range publishTargets {
		for _, reason := range events.PublishFailures {
			fmt.Fprintf(&b, "skymail_exchange_publish_failures_total{target=%q,reason=%q} %d\n", target, reason, m.publish[[2]string{target, reason}])
		}
	}
	up := m.session != nil && m.session()
	fmt.Fprintf(&b, "# TYPE skymail_exchange_session_up gauge\nskymail_exchange_session_up %d\n", b2i(up))
	fmt.Fprintf(&b, "# TYPE skymail_exchange_rabbitmq_connected gauge\nskymail_exchange_rabbitmq_connected %d\n", b2i(m.connected))
	fmt.Fprintf(&b, "# TYPE skymail_exchange_consuming gauge\nskymail_exchange_consuming %d\n", b2i(m.consuming))
	if !m.certificateNotAfter.IsZero() {
		fmt.Fprintf(&b, "# TYPE skymail_exchange_certificate_expiry_timestamp_seconds gauge\nskymail_exchange_certificate_expiry_timestamp_seconds %d\n", m.certificateNotAfter.Unix())
	}
	open, blocked := m.publishing.State()
	fmt.Fprintf(&b, "# TYPE skymail_exchange_publishing_connected gauge\nskymail_exchange_publishing_connected %d\n", b2i(open))
	fmt.Fprintf(&b, "# TYPE skymail_exchange_publishing_blocked gauge\nskymail_exchange_publishing_blocked %d\n", b2i(blocked))
	return b.String()
}

func trimFloat(f float64) string { return fmt.Sprintf("%g", f) }

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
