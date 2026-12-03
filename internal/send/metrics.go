package send

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Metrics counts sends by how they ended, for /v1/metrics (Prometheus
// text): sent, unknown, failed, send_as_denied, rate_limited,
// mailbox_rate_limited, replayed; and the mailbox's limits (ticket 40): how
// often each held the sends, how often their use got near them, and their
// use now. Counts only, never a name or an address.
type Metrics struct {
	mu      sync.Mutex
	results map[string]int64
	limited map[string]int64
	near    map[string]int64
	// left counts drafts a failed send left in info@'s Drafts.
	left int64
	// usage reads the mailbox's use and limits now (the service's store).
	usage func(context.Context) (Usage, MailboxLimits, error)
}

// The names of the mailbox's limits: the params.limit of
// mail.mailbox_rate_limited and the limit label of the metrics.
const (
	LimitMessagesPerMinute        = "messages_per_minute"
	LimitBytesPerFiveMinutes      = "bytes_per_5_minutes"
	LimitRecipientsPerDay         = "recipients_per_day"
	LimitExternalRecipientsPerDay = "external_recipients_per_day"
)

// limitNames are the mailbox's limits, in the metrics' order.
var limitNames = []string{LimitMessagesPerMinute, LimitBytesPerFiveMinutes, LimitRecipientsPerDay, LimitExternalRecipientsPerDay}

// NewMetrics counts from zero.
func NewMetrics() *Metrics {
	m := &Metrics{results: map[string]int64{}, limited: map[string]int64{}, near: map[string]int64{}}
	// Every limit has its series from the start (a rate needs one).
	for _, name := range limitNames {
		m.limited[name], m.near[name] = 0, 0
	}
	return m
}

func (m *Metrics) count(result string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.results[result]++
}

func (m *Metrics) mailboxLimited(limit string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.limited[limit]++
}

func (m *Metrics) nearLimit(limit string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.near[limit]++
}

// draftLeft counts a draft a send left in Drafts: not deleted after a
// failure, or made by Graph without its id read.
func (m *Metrics) draftLeft() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.left++
}

// watch reads the mailbox's use through usage.
func (m *Metrics) watch(usage func(context.Context) (Usage, MailboxLimits, error)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.usage = usage
}

// WriteTo writes the counters in Prometheus' text format.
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
	write("# HELP skymail_send_total Sends by how they ended (sent; unknown: Graph gave no clear answer; failed; send_as_denied: the address is not an alias in Exchange; rate_limited: a limit of the person's; mailbox_rate_limited: a limit of the mailbox's; replayed: the same Idempotency-Key answered again; retried: a passing failure tried again by the same request).\n# TYPE skymail_send_total counter\n")
	keys := make([]string, 0, len(m.results))
	for key := range m.results {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		write("skymail_send_total{result=%q} %d\n", key, m.results[key])
	}
	write("# HELP skymail_send_mailbox_limited_total Sends the mailbox's limits held (everyone's sends together), by limit.\n# TYPE skymail_send_mailbox_limited_total counter\n")
	for _, name := range limitNames {
		write("skymail_send_mailbox_limited_total{limit=%q} %d\n", name, m.limited[name])
	}
	write("# HELP skymail_send_mailbox_near_limit_total Times the use of a mailbox's limit got to 80%% of it, by limit.\n# TYPE skymail_send_mailbox_near_limit_total counter\n")
	for _, name := range limitNames {
		write("skymail_send_mailbox_near_limit_total{limit=%q} %d\n", name, m.near[name])
	}
	write("# HELP skymail_send_draft_left_total Drafts a failed send left in the mailbox's Drafts (not deleted, or made by Graph without its id read).\n# TYPE skymail_send_draft_left_total counter\n")
	write("skymail_send_draft_left_total %d\n", m.left)
	return n, nil
}

// usageTimeout bounds reading the mailbox's use for the metrics.
const usageTimeout = 2 * time.Second

// WriteMailbox writes the mailbox's use now against its limits (gauges):
// skymail_send_mailbox_used, skymail_send_mailbox_limit and
// skymail_send_mailbox_usage_ratio, by limit (bytes in bytes). Nothing when
// the use cannot be read.
func (m *Metrics) WriteMailbox(ctx context.Context, w io.Writer) {
	if m == nil {
		return
	}
	m.mu.Lock()
	usage := m.usage
	m.mu.Unlock()
	if usage == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	u, limits, err := usage(ctx)
	if err != nil {
		return
	}
	all := u.of(limits)
	fmt.Fprintf(w, "# HELP skymail_send_mailbox_used The use of a mailbox's limit in its window (messages a minute, bytes in 5 minutes as they go to Graph, recipients and external recipients in 24 hours).\n# TYPE skymail_send_mailbox_used gauge\n")
	for _, l := range all {
		fmt.Fprintf(w, "skymail_send_mailbox_used{limit=%q} %d\n", l.name, l.used)
	}
	fmt.Fprintf(w, "# HELP skymail_send_mailbox_limit A mailbox's limit (SKYMAIL_SEND_MAILBOX_*).\n# TYPE skymail_send_mailbox_limit gauge\n")
	for _, l := range all {
		fmt.Fprintf(w, "skymail_send_mailbox_limit{limit=%q} %d\n", l.name, l.max)
	}
	fmt.Fprintf(w, "# HELP skymail_send_mailbox_usage_ratio The use of a mailbox's limit over the limit (0.8 and above: near it).\n# TYPE skymail_send_mailbox_usage_ratio gauge\n")
	for _, l := range all {
		ratio := 0.0
		if l.max > 0 {
			ratio = float64(l.used) / float64(l.max)
		}
		fmt.Fprintf(w, "skymail_send_mailbox_usage_ratio{limit=%q} %s\n", l.name, strconv.FormatFloat(ratio, 'f', -1, 64))
	}
}

// limitUse is one of the mailbox's limits and its use.
type limitUse struct {
	name      string
	used, max int64
}

// of pairs u with the limits, in limitNames' order.
func (u Usage) of(l MailboxLimits) []limitUse {
	return []limitUse{
		{LimitMessagesPerMinute, int64(u.MessagesPerMinute), int64(l.MessagesPerMinute)},
		{LimitBytesPerFiveMinutes, u.BytesPerFiveMinutes, l.BytesPerFiveMinutes},
		{LimitRecipientsPerDay, int64(u.RecipientsPerDay), int64(l.RecipientsPerDay)},
		{LimitExternalRecipientsPerDay, int64(u.ExternalRecipientsPerDay), int64(l.ExternalRecipientsPerDay)},
	}
}
