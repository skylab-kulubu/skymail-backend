package mailboxsize_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/mailboxsize"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/notices"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

const gb = int64(1) << 30

func TestConfigFromEnv(t *testing.T) {
	cfg, err := mailboxsize.ConfigFromEnv(func(string) string { return "" }, "https://mail.example")
	if err != nil || cfg.QuotaBytes != 100*gb || cfg.AlertPercent != 80 || cfg.AppURL != "https://mail.example" {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	env := map[string]string{"SKYMAIL_MAILBOX_QUOTA_GB": "50", "SKYMAIL_MAILBOX_ALERT_PERCENT": "90"}
	if cfg, err := mailboxsize.ConfigFromEnv(func(k string) string { return env[k] }, ""); err != nil || cfg.QuotaBytes != 50*gb || cfg.AlertPercent != 90 {
		t.Fatalf("set: %+v %v", cfg, err)
	}
	for k, v := range map[string]string{"SKYMAIL_MAILBOX_QUOTA_GB": "0", "SKYMAIL_MAILBOX_ALERT_PERCENT": "100"} {
		bad := map[string]string{k: v}
		if _, err := mailboxsize.ConfigFromEnv(func(key string) string { return bad[key] }, ""); err == nil {
			t.Fatalf("%s=%s taken", k, v)
		}
	}
	if _, err := mailboxsize.ConfigFromEnv(func(k string) string { return map[string]string{"SKYMAIL_MAILBOX_QUOTA_GB": "yüz"}[k] }, ""); err == nil {
		t.Fatal("not a number taken")
	}
}

func TestBandsAndSchedule(t *testing.T) {
	cfg := mailboxsize.Config{AlertPercent: 80}
	for percent, band := range map[int]int{0: 0, 79: 0, 80: 80, 84: 80, 85: 85, 99: 95, 100: 100, 130: 130} {
		if got := cfg.Band(percent); got != band {
			t.Errorf("band(%d) = %d, want %d", percent, got, band)
		}
	}
	// 06:00 in Istanbul is 03:00 UTC.
	if due := mailboxsize.DueSince(time.Date(2026, 12, 4, 2, 59, 0, 0, time.UTC)); !due.IsZero() {
		t.Fatalf("before 06:00: %v", due)
	}
	if due := mailboxsize.DueSince(time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)); !due.Equal(time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("at 06:00: %v", due)
	}
}

// measurer is Graph answering a size, or failing.
type measurer struct {
	size graph.MailboxSize
	err  error
}

func (m *measurer) MailboxSize(_ context.Context, mailbox string) (graph.MailboxSize, error) {
	if mailbox != addresses.Mailbox {
		return graph.MailboxSize{}, errors.New("another mailbox")
	}
	return m.size, m.err
}

// skyNotify is SkyNotify's POST /v1/notifications and Keycloak's token
// endpoint.
type skyNotify struct {
	server *httptest.Server
	mu     sync.Mutex
	sent   []map[string]any
}

func newSkyNotify(t *testing.T) *skyNotify {
	s := &skyNotify{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch r.URL.Path {
		case "/realms/e-skylab/protocol/openid-connect/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "service-token", "expires_in": 300})
		case notices.NotifyPath:
			var n map[string]any
			_ = json.NewDecoder(r.Body).Decode(&n)
			s.sent = append(s.sent, n)
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func TestMeasurement(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := addresses.NewStore(db.Pool)
	const (
		yk1     = "11111111-1111-4111-8111-111111111111"
		yk2     = "22222222-2222-4222-8222-222222222222"
		member  = "33333333-3333-4333-8333-333333333333"
		erasing = "44444444-4444-4444-8444-444444444444"
	)
	clock := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC) // 05:00 in Istanbul
	now := func() time.Time { return clock }
	inYK := addresses.Membership{Found: true, Member: true, YK: true, Enabled: true}
	for address, m := range map[string]struct {
		sub string
		yk  bool
	}{"yk.bir@yildizskylab.com": {yk1, true}, "yk.iki@yildizskylab.com": {yk2, true},
		"uye@yildizskylab.com": {member, false}, "silinen@yildizskylab.com": {erasing, true}} {
		ms := inYK
		ms.YK = m.yk
		if _, err := store.AssignMember(ctx, yk1, address, m.sub, ms, clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, yk1, address, m.sub, ms, clock); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE addresses SET owner_erasing = true WHERE owner_sub = $1`, erasing); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	cfg := mailboxsize.Config{QuotaBytes: 100 * gb, AlertPercent: 80, AppURL: "https://mail.example"}
	measured := &measurer{size: graph.MailboxSize{Bytes: 50 * gb, Folders: 12}}
	metrics := mailboxsize.NewMetrics(db.Pool, addresses.Mailbox, cfg.AlertPercent)
	job := mailboxsize.NewJob(db.Pool, measured, addresses.Mailbox, now, zerolog.New(&logs), cfg, metrics)
	sky := newSkyNotify(t)
	tokens := core.ServiceTokens(func(key string) string {
		if key == "KEYCLOAK_SERVICE_CLIENT_SECRET" {
			return "s1"
		}
		return ""
	}, sky.server.URL+"/realms/e-skylab", core.NoRedirects(5*time.Second), now)
	worker := notices.NewWorker(db.Pool, notices.NewClient(sky.server.URL, tokens, core.NoRedirects(5*time.Second)), now, zerolog.Nop())
	queued := func() []string {
		t.Helper()
		rows, err := db.Pool.Query(ctx, `SELECT owner_sub FROM address_notices WHERE kind = $1 AND sent_at IS NULL AND given_up_at IS NULL ORDER BY owner_sub`,
			notices.KindMailboxSize)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s)
		}
		return out
	}
	band := func() *int {
		t.Helper()
		var b *int
		if err := db.Pool.QueryRow(ctx, `SELECT alerted_band FROM mailbox_size WHERE mailbox = $1`, addresses.Mailbox).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	day := func(d int) { clock = time.Date(2026, 12, 4+d, 3, 5, 0, 0, time.UTC) }

	t.Run("once a day from 06:00; a failure is tried again", func(t *testing.T) {
		if ran, _, err := job.Tick(ctx); ran || err != nil {
			t.Fatalf("before 06:00: %v %v", ran, err)
		}
		day(0)
		measured.err = errors.New("graph: 503")
		if ran, _, err := job.Tick(ctx); !ran || err == nil {
			t.Fatalf("Graph down: %v %v", ran, err)
		}
		measured.err = nil
		ran, r, err := job.Tick(ctx)
		if !ran || err != nil || r.Percent != 50 || r.Band != 0 || r.Told != 0 || r.Folders != 12 {
			t.Fatalf("%v %+v %v", ran, r, err)
		}
		if ran, _, _ := job.Tick(ctx); ran {
			t.Fatal("twice a day")
		}
		if band() != nil || len(queued()) != 0 {
			t.Fatal("under the threshold: nobody told")
		}
	})

	t.Run("over 80 %: YK told once per band; the alarm every day", func(t *testing.T) {
		day(1)
		measured.size.Bytes = 81 * gb
		logs.Reset()
		_, r, err := job.Tick(ctx)
		if err != nil || r.Band != 80 || r.Told != 2 {
			t.Fatalf("%+v %v", r, err)
		}
		if got := queued(); len(got) != 2 || got[0] != yk1 || got[1] != yk2 {
			t.Fatalf("told %v: YK with an active address, not the member, not the one being erased", got)
		}
		if !strings.Contains(logs.String(), `"event":"mailbox_size_high"`) || !strings.Contains(logs.String(), `"level":"error"`) {
			t.Fatalf("no alarm line:\n%s", logs.String())
		}
		// A person's notices go in order: their address notice first.
		for range 2 {
			if _, err := worker.Process(ctx); err != nil {
				t.Fatal(err)
			}
		}
		// (The address notices of the fixture's assignments go too.)
		var warnings []map[string]any
		for _, n := range sky.sent {
			if n["type"] == notices.TypeMailboxSize {
				warnings = append(warnings, n)
			}
		}
		if len(warnings) != 2 {
			t.Fatalf("sent %d warnings", len(warnings))
		}
		n := warnings[0]
		vars, _ := n["variables"].(map[string]any)
		recipients, _ := n["recipients"].([]any)
		first, _ := recipients[0].(map[string]any)
		if n["type"] != notices.TypeMailboxSize || vars["Percent"] != float64(81) || vars["UsedGb"] != "81.0" || vars["QuotaGb"] != float64(100) ||
			vars["AlertPercent"] != float64(80) || vars["TeamUrl"] != "https://mail.example/team" ||
			first["allowed_channels"] == nil {
			t.Fatalf("%v", n)
		}
		// Still over, the same band: the alarm line again, nobody told.
		day(2)
		measured.size.Bytes = 84 * gb
		logs.Reset()
		if _, r, _ := job.Tick(ctx); r.Told != 0 || !strings.Contains(logs.String(), "mailbox_size_high") {
			t.Fatalf("%+v %s", r, logs.String())
		}
		// A higher band: told again.
		day(3)
		measured.size.Bytes = 90 * gb
		if _, r, _ := job.Tick(ctx); r.Band != 90 || r.Told != 2 || *band() != 90 {
			t.Fatalf("%+v", r)
		}
		// Down a band, still over: not told again of 85.
		day(4)
		measured.size.Bytes = 87 * gb
		if _, r, _ := job.Tick(ctx); r.Told != 0 || *band() != 90 {
			t.Fatalf("%+v %d", r, *band())
		}
		// Under, then over again: told again.
		day(5)
		measured.size.Bytes = 70 * gb
		if _, r, _ := job.Tick(ctx); r.Told != 0 || band() != nil {
			t.Fatalf("%+v", r)
		}
		day(6)
		measured.size.Bytes = 80 * gb
		if _, r, _ := job.Tick(ctx); r.Told != 2 || *band() != 80 {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("folders without a size: a lower bound, and a warning", func(t *testing.T) {
		day(7)
		measured.size = graph.MailboxSize{Bytes: 10 * gb, Folders: 12, Unsized: 3}
		logs.Reset()
		if _, r, err := job.Tick(ctx); err != nil || r.Unsized != 3 {
			t.Fatalf("%+v %v", r, err)
		}
		if !strings.Contains(logs.String(), "mailbox_size_partial") {
			t.Fatalf("%s", logs.String())
		}
	})

	t.Run("no folder with a size: the run failed, the last measurement stays", func(t *testing.T) {
		for i, size := range []graph.MailboxSize{{Folders: 12, Unsized: 12}, {}} {
			day(8 + i)
			measured.size = size
			if ran, _, err := job.Tick(ctx); !ran || !errors.Is(err, mailboxsize.ErrNoSize) {
				t.Fatalf("%+v: %v %v", size, ran, err)
			}
			var bytes int64
			var unsized int
			if err := db.Pool.QueryRow(ctx, `SELECT size_bytes, unsized_folders FROM mailbox_size WHERE mailbox = $1`, addresses.Mailbox).Scan(&bytes, &unsized); err != nil ||
				bytes != 10*gb || unsized != 3 {
				t.Fatalf("overwritten: %d %d %v", bytes, unsized, err)
			}
		}
		measured.size = graph.MailboxSize{Bytes: 10 * gb, Folders: 12, Unsized: 3}
	})

	t.Run("metrics: the last measurement, from the database", func(t *testing.T) {
		var b strings.Builder
		mailboxsize.NewMetrics(db.Pool, addresses.Mailbox, 80).Write(ctx, &b)
		for _, line := range []string{
			"skymail_mailbox_size_bytes 10737418240", "skymail_mailbox_quota_bytes 107374182400", "skymail_mailbox_size_ratio 0.1",
			"skymail_mailbox_size_alert_ratio 0.8", "skymail_mailbox_size_unsized_folders 3",
		} {
			if !strings.Contains(b.String(), line+"\n") {
				t.Fatalf("metrics lack %q:\n%s", line, b.String())
			}
		}
		b.Reset()
		metrics.Write(ctx, &b)
		if !strings.Contains(b.String(), `skymail_mailbox_size_runs_total{result="failed"} 3`) || !strings.Contains(b.String(), `skymail_mailbox_size_runs_total{result="ok"} 8`) {
			t.Fatalf("%s", b.String())
		}
	})
}
