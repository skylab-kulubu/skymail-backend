package notices

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
)

// Outbox is the queue's name on the metrics' outbox label. The families are
// core's (skylab_outbox_*, core-backend docs/outbox-metrics.md): one name for
// one measure across services, the service told apart by the scrape target,
// not by a label. One table, address_notices, holds the address notices and
// the new mail notices; kind tells them apart.
const Outbox = "address_notices"

// Why the worker gave a notice up (the given-up metric's reason): only the
// notices it meant to send. A notice made obsolete by design (a newer one,
// the person's choice, notices turned off: last_error superseded,
// preference_off, notices_off) is no failure and is not counted.
const (
	// ReasonExpired: not sent within GiveUpAfter (MailGiveUpAfter).
	ReasonExpired = "expired"
	// ReasonRefused: SkyNotify refused it for good (*Error.Permanent).
	ReasonRefused = "refused"
)

// metricsKinds are the kinds on the metrics from the start, at 0; another
// kind appears once counted or queued.
var metricsKinds = []string{addresses.NoticeActive, addresses.NoticeReleased, KindDigest, KindNew, KindTeamDigest, KindMailboxSize}

// pendingTimeout bounds the queue's query of a scrape.
const pendingTimeout = 2 * time.Second

// Metrics counts the notices for /v1/metrics (RabbitMQ audit 2026-12-04,
// S8: a notice is seen waiting before it is given up, and every give-up is
// counted): the queue now, by kind (pending; and, while the worker sends,
// how long the oldest has waited: over 3600 s is the alarm), read from the
// database at each scrape; and the notices this task gave up, by kind and
// reason. A failed read of the queue is counted and the time of the last
// good one written, as core's (the watchdog sees stale gauges). Counts only,
// never a person or an address.
type Metrics struct {
	db      *pgxpool.Pool
	now     func() time.Time
	sending bool

	mu         sync.Mutex
	givenUp    map[[2]string]int64
	readErrors int64
	lastRead   time.Time
}

// NewMetrics counts the notices queued in db (nil: none); sending says the
// worker runs (SKYNOTIFY_URL is set). Without it the notices wait by
// design: their age is no alarm and is not written.
func NewMetrics(db *pgxpool.Pool, now func() time.Time, sending bool) *Metrics {
	m := &Metrics{db: db, now: now, sending: sending, givenUp: map[[2]string]int64{}}
	for _, kind := range metricsKinds {
		for _, reason := range []string{ReasonExpired, ReasonRefused} {
			m.givenUp[[2]string{kind, reason}] = 0
		}
	}
	return m
}

func (m *Metrics) gaveUp(kind, reason string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.givenUp[[2]string{kind, reason}]++
}

// Pending is the queue now, by kind: the notices not sent and not given up,
// and the age of the oldest (a notice is due from when it was queued).
type Pending struct {
	Count  map[string]int
	Oldest map[string]time.Duration
}

// PendingOf reads the queue of db at now.
func PendingOf(ctx context.Context, db *pgxpool.Pool, now time.Time) (Pending, error) {
	p := Pending{Count: map[string]int{}, Oldest: map[string]time.Duration{}}
	rows, err := db.Query(ctx, `SELECT kind, count(*), min(created_at) FROM address_notices
		WHERE sent_at IS NULL AND given_up_at IS NULL GROUP BY kind`)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var count int
		var oldest time.Time
		if err := rows.Scan(&kind, &count, &oldest); err != nil {
			return p, err
		}
		p.Count[kind] = count
		p.Oldest[kind] = max(now.Sub(oldest), 0)
	}
	return p, rows.Err()
}

// Write writes the metrics in Prometheus' text format.
func (m *Metrics) Write(ctx context.Context, w io.Writer) {
	if m == nil {
		return
	}
	var b strings.Builder
	if m.db != nil {
		ctx, cancel := context.WithTimeout(ctx, pendingTimeout)
		p, err := PendingOf(ctx, m.db, m.now())
		cancel()
		m.mu.Lock()
		if err != nil {
			m.readErrors++
		} else {
			m.lastRead = m.now()
		}
		m.mu.Unlock()
		if err == nil {
			kinds := slices.Clone(metricsKinds)
			for kind := range p.Count {
				if !slices.Contains(kinds, kind) {
					kinds = append(kinds, kind)
				}
			}
			slices.Sort(kinds)
			b.WriteString("# HELP skylab_outbox_pending Notices to people waiting to go to SkyNotify, by kind (not sent, not given up).\n# TYPE skylab_outbox_pending gauge\n")
			for _, kind := range kinds {
				fmt.Fprintf(&b, "skylab_outbox_pending{outbox=%q,kind=%q} %d\n", Outbox, kind, p.Count[kind])
			}
			if m.sending {
				// Without SKYNOTIFY_URL nothing sends: the queue waits by
				// design, its age is no alarm.
				b.WriteString("# HELP skylab_outbox_oldest_pending_seconds How long the oldest waiting notice of each kind has waited since it was queued (over 3600: the alarm; given up after 72 h, a new mail notice after 12 h). Only while the worker sends.\n# TYPE skylab_outbox_oldest_pending_seconds gauge\n")
				for _, kind := range kinds {
					fmt.Fprintf(&b, "skylab_outbox_oldest_pending_seconds{outbox=%q,kind=%q} %d\n", Outbox, kind, int64(p.Oldest[kind]/time.Second))
				}
			}
		}
	}
	m.mu.Lock()
	if m.db != nil {
		b.WriteString("# HELP skylab_outbox_read_errors_total Failed reads of the outbox gauges on this task.\n# TYPE skylab_outbox_read_errors_total counter\n")
		fmt.Fprintf(&b, "skylab_outbox_read_errors_total %d\n", m.readErrors)
		var last int64
		if !m.lastRead.IsZero() {
			last = m.lastRead.Unix()
		}
		b.WriteString("# HELP skylab_outbox_last_read_timestamp_seconds Unix time of the last good read of the outbox gauges; 0 before the first.\n# TYPE skylab_outbox_last_read_timestamp_seconds gauge\n")
		fmt.Fprintf(&b, "skylab_outbox_last_read_timestamp_seconds %d\n", last)
	}
	keys := make([][2]string, 0, len(m.givenUp))
	for k := range m.givenUp {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]string) int {
		if c := strings.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return strings.Compare(a[1], b[1])
	})
	b.WriteString("# HELP skylab_outbox_given_up_total Notices this task gave up, by kind and reason (expired: not sent in time; refused: SkyNotify refused it for good). Any increase is the alarm.\n# TYPE skylab_outbox_given_up_total counter\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "skylab_outbox_given_up_total{outbox=%q,kind=%q,reason=%q} %d\n", Outbox, k[0], k[1], m.givenUp[k])
	}
	m.mu.Unlock()
	_, _ = io.WriteString(w, b.String())
}
