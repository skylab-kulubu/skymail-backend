package clubemail

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The requests the sync makes (the requests metric's op).
const (
	OpPut    = "put"
	OpDelete = "delete"
	OpCheck  = "check"
	OpList   = "list"
)

// pendingTimeout bounds the outbox query of a scrape.
const pendingTimeout = 2 * time.Second

// Metrics counts the sync for /v1/metrics: the requests by result, the
// failures by class, the reconciliations, and the outbox now (pending, the
// oldest, failing by class; read from the database at each scrape). Counts
// only, never a person or an address. Each task counts its own requests.
type Metrics struct {
	db   *pgxpool.Pool
	now  func() time.Time
	mode Mode

	mu       sync.Mutex
	requests map[[2]string]int64
	errors   map[[2]string]int64
	runs     map[string]int64
	last     Report
	lastAt   time.Time
}

// NewMetrics counts for a sync in mode; db (nil: none) holds the outbox.
func NewMetrics(mode Mode, db *pgxpool.Pool, now func() time.Time) *Metrics {
	return &Metrics{db: db, now: now, mode: mode,
		requests: map[[2]string]int64{}, errors: map[[2]string]int64{}, runs: map[string]int64{}}
}

func (m *Metrics) request(op string, err error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		m.requests[[2]string{op, "ok"}]++
		return
	}
	m.requests[[2]string{op, "failed"}]++
	m.errors[[2]string{op, ClassOf(err)}]++
}

func (m *Metrics) reconciled(r Report, err error, at time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	result := "ok"
	switch {
	case err != nil:
		result = "failed"
	case r.Held:
		result = "held"
	case r.Mode == ModeDryRun:
		result = "dry_run"
	}
	m.runs[result]++
	if err == nil {
		m.last, m.lastAt = r, at
	}
}

// Write writes the metrics in Prometheus' text format.
func (m *Metrics) Write(ctx context.Context, w io.Writer) {
	if m == nil {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP skymail_club_email_sync_mode 1 for the club e-mail sync's mode (SKYMAIL_CLUB_EMAIL_SYNC).\n# TYPE skymail_club_email_sync_mode gauge\nskymail_club_email_sync_mode{mode=%q} 1\n", string(m.mode))
	if m.db != nil {
		ctx, cancel := context.WithTimeout(ctx, pendingTimeout)
		p, err := PendingOf(ctx, m.db, m.now())
		cancel()
		if err == nil {
			fmt.Fprintf(&b, "# HELP skymail_club_email_sync_pending People whose account does not carry what SkyMail wants yet (the outbox).\n# TYPE skymail_club_email_sync_pending gauge\nskymail_club_email_sync_pending %d\n", p.Count)
			if m.mode == ModeOn {
				// Off or a dry run writes nothing: the outbox waits by
				// design, its age is no alarm.
				fmt.Fprintf(&b, "# HELP skymail_club_email_sync_oldest_pending_seconds How long the oldest of them has waited (over 3600: the alarm). Only while the sync writes.\n# TYPE skymail_club_email_sync_oldest_pending_seconds gauge\nskymail_club_email_sync_oldest_pending_seconds %d\n", int64(p.Oldest/time.Second))
			}
			b.WriteString("# HELP skymail_club_email_sync_failing People whose last write failed, by class (address_taken: the address is on another account).\n# TYPE skymail_club_email_sync_failing gauge\n")
			for _, class := range sortedKeys(p.Failing) {
				fmt.Fprintf(&b, "skymail_club_email_sync_failing{class=%q} %d\n", class, p.Failing[class])
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b.WriteString("# HELP skymail_club_email_sync_requests_total The sync's requests to Keycloak on this task, by op (put, delete, check, list) and result (ok, failed).\n# TYPE skymail_club_email_sync_requests_total counter\n")
	for _, k := range sortedPairs(m.requests) {
		fmt.Fprintf(&b, "skymail_club_email_sync_requests_total{op=%q,result=%q} %d\n", k[0], k[1], m.requests[k])
	}
	b.WriteString("# HELP skymail_club_email_sync_errors_total The sync's failed requests on this task, by op and class (Keycloak's problem code, network, timeout, server_error, token, …).\n# TYPE skymail_club_email_sync_errors_total counter\n")
	for _, k := range sortedPairs(m.errors) {
		fmt.Fprintf(&b, "skymail_club_email_sync_errors_total{op=%q,class=%q} %d\n", k[0], k[1], m.errors[k])
	}
	b.WriteString("# HELP skymail_club_email_reconcile_runs_total The nightly reconciliation's runs on this task, by result (ok, dry_run, held: more changes than the limit, none applied; failed).\n# TYPE skymail_club_email_reconcile_runs_total counter\n")
	for _, result := range []string{"ok", "dry_run", "held", "failed"} {
		fmt.Fprintf(&b, "skymail_club_email_reconcile_runs_total{result=%q} %d\n", result, m.runs[result])
	}
	if !m.lastAt.IsZero() {
		fmt.Fprintf(&b, "# HELP skymail_club_email_reconcile_last_run_timestamp_seconds When this task's last reconciliation ran through.\n# TYPE skymail_club_email_reconcile_last_run_timestamp_seconds gauge\nskymail_club_email_reconcile_last_run_timestamp_seconds %d\n", m.lastAt.Unix())
		fmt.Fprintf(&b, "# HELP skymail_club_email_reconcile_diff People whose account differed from SkyMail at the last reconciliation.\n# TYPE skymail_club_email_reconcile_diff gauge\nskymail_club_email_reconcile_diff %d\n", m.last.Diff)
		fmt.Fprintf(&b, "# HELP skymail_club_email_reconcile_changes The people the last reconciliation changed (or would: dry run, held).\n# TYPE skymail_club_email_reconcile_changes gauge\nskymail_club_email_reconcile_changes %d\n", m.last.Changes)
		fmt.Fprintf(&b, "# HELP skymail_club_email_reconcile_change_limit The last reconciliation's brake: the most people it changes.\n# TYPE skymail_club_email_reconcile_change_limit gauge\nskymail_club_email_reconcile_change_limit %d\n", m.last.Limit)
	}
	_, _ = io.WriteString(w, b.String())
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedPairs(m map[[2]string]int64) [][2]string {
	keys := make([][2]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]string) int {
		if c := strings.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return strings.Compare(a[1], b[1])
	})
	return keys
}
