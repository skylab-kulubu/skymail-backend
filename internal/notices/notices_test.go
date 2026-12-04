package notices_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/notices"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// wireKey is the Idempotency-Key SkyMail sends SkyNotify: a random id.
var wireKey = regexp.MustCompile(`^skymail:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const yk = "11111111-1111-4111-8111-111111111111"

// fakeSkyNotify is Keycloak's token endpoint and SkyNotify's POST
// /v1/notifications as skynotify-backend docs/notifications.md describes
// them: a key it took answers again and sends nothing more.
type fakeSkyNotify struct {
	server *httptest.Server
	mu     sync.Mutex
	// sent are the notifications it took, once per key, in order.
	sent []sent
	keys map[string]bool
	// requests counts every POST, retries included.
	requests int
	// next answers the next requests with these statuses and codes first
	// ("lost" takes the notification and answers 502, as a response lost
	// on the way back).
	next []string
}

type sent struct {
	Key, Type, Sub, Address, Source string
}

func newFakeSkyNotify(t *testing.T) *fakeSkyNotify {
	f := &fakeSkyNotify{keys: map[string]bool{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeSkyNotify) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/realms/e-skylab/protocol/openid-connect/token":
		_ = r.ParseForm()
		if r.PostForm.Get("client_id") != "skymail-service" || r.PostForm.Get("client_secret") != "s1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "service-token", "expires_in": 300})
	case notices.NotifyPath:
		f.requests++
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer service-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		key := r.Header.Get("Idempotency-Key")
		var body struct {
			Type       string
			Recipients []struct{ Sub string }
			Variables  map[string]string
			Source     struct{ Kind, Ref string }
		}
		if key == "" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Recipients) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		answer := ""
		if len(f.next) > 0 {
			answer, f.next = f.next[0], f.next[1:]
		}
		take := func() {
			if !f.keys[key] {
				f.keys[key] = true
				f.sent = append(f.sent, sent{Key: key, Type: body.Type, Sub: body.Recipients[0].Sub,
					Address: body.Variables["ClubAddress"], Source: body.Source.Kind + ":" + body.Source.Ref})
			}
		}
		switch answer {
		case "":
			take()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"x","channels":{"email":{"queued":1}}}`))
		case "lost":
			take()
			w.WriteHeader(http.StatusBadGateway)
		default:
			status, code, _ := strings.Cut(answer, " ")
			w.Header().Set("Content-Type", "application/problem+json")
			switch status {
			case "400":
				w.WriteHeader(400)
			case "409":
				w.WriteHeader(409)
			case "422":
				w.WriteHeader(422)
			default:
				w.WriteHeader(503)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeSkyNotify) answer(next ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = append(f.next, next...)
}

func (f *fakeSkyNotify) taken() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.sent...)
}

func TestFromEnv(t *testing.T) {
	env := map[string]string{}
	value := func(key string) string { return env[key] }
	if c, err := notices.FromEnv(value, "https://e.example/realms/e-skylab"); c != nil || err != nil {
		t.Fatalf("no SKYNOTIFY_URL: %v %v", c, err)
	}
	env["SKYNOTIFY_URL"] = "http://skynotify-backend:3000"
	if _, err := notices.FromEnv(value, "https://e.example/realms/e-skylab"); err == nil || !strings.Contains(err.Error(), "KEYCLOAK_SERVICE_CLIENT_SECRET") {
		t.Fatalf("no secret: %v", err)
	}
	env["KEYCLOAK_SERVICE_CLIENT_SECRET"] = "secret-value"
	env["SKYNOTIFY_URL"] = "skynotify-backend:3000"
	if _, err := notices.FromEnv(value, "https://e.example/realms/e-skylab"); err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("a bad SKYNOTIFY_URL: %v", err)
	}
	env["SKYNOTIFY_URL"] = "http://skynotify-backend:3000/"
	if c, err := notices.FromEnv(value, "https://e.example/realms/e-skylab"); c == nil || err != nil {
		t.Fatalf("configured: %v %v", c, err)
	}
}

func TestWorker(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := addresses.NewStore(db.Pool)
	f := newFakeSkyNotify(t)
	clock := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	tokens := core.ServiceTokens(func(key string) string {
		if key == "KEYCLOAK_SERVICE_CLIENT_SECRET" {
			return "s1"
		}
		return ""
	}, f.server.URL+"/realms/e-skylab", core.NoRedirects(5*time.Second), now)
	metrics := notices.NewMetrics(db.Pool, now, true)
	worker := notices.NewWorker(db.Pool, notices.NewClient(f.server.URL, tokens, core.NoRedirects(5*time.Second)), now, zerolog.Nop()).
		WithMetrics(metrics)
	scrape := func() string {
		var b strings.Builder
		metrics.Write(ctx, &b)
		return b.String()
	}
	member := addresses.Membership{Found: true, Member: true, Enabled: true}
	const (
		ayse  = "22222222-2222-4222-8222-222222222222"
		kagan = "33333333-3333-4333-8333-333333333333"
	)
	activate := func(address, owner string) {
		t.Helper()
		if _, err := store.AssignMember(ctx, yk, address, owner, member, clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, yk, address, owner, member, clock); err != nil {
			t.Fatal(err)
		}
	}
	process := func(t *testing.T, want notices.Result) {
		t.Helper()
		got, err := worker.Process(ctx)
		if err != nil || got != want {
			t.Fatalf("process: %+v %v, want %+v", got, err, want)
		}
	}

	t.Run("one notice per transition: added, then removed, to the person, with the address alone", func(t *testing.T) {
		activate("ayse.yilmaz@yildizskylab.com", ayse)
		process(t, notices.Result{Sent: 1})
		if _, err := store.Release(ctx, yk, "ayse.yilmaz@yildizskylab.com", clock); err != nil {
			t.Fatal(err)
		}
		process(t, notices.Result{Sent: 1})
		process(t, notices.Result{})
		got := f.taken()
		if len(got) != 2 || got[0].Type != notices.TypeAdded || got[1].Type != notices.TypeRemoved {
			t.Fatalf("%+v", got)
		}
		for _, n := range got {
			// What SkyNotify keeps for good (the key, the source) names
			// neither the person nor the address: a random id (ticket 20).
			if n.Sub != ayse || n.Address != "ayse.yilmaz@yildizskylab.com" || n.Source != "skymail.club-address:"+n.Key ||
				!wireKey.MatchString(n.Key) {
				t.Fatalf("%+v", n)
			}
			var internal string
			if err := db.Pool.QueryRow(context.Background(), `SELECT idempotency_key FROM address_notices WHERE 'skymail:' || wire_key = $1`, n.Key).Scan(&internal); err != nil ||
				!strings.HasPrefix(internal, "skymail:ayse.yilmaz@yildizskylab.com:") {
				t.Fatalf("%q %v", internal, err)
			}
		}
	})

	t.Run("SkyNotify down or the type not seeded yet: tried again later, the same key; a lost answer sends nothing twice", func(t *testing.T) {
		before := len(f.taken())
		activate("kagan.kivanc@yildizskylab.com", kagan)
		f.answer("503 notification.directory_unavailable")
		process(t, notices.Result{Failed: 1})
		// Not before its backoff.
		process(t, notices.Result{})
		clock = clock.Add(time.Minute)
		f.answer("422 notification.type_unknown")
		process(t, notices.Result{Failed: 1})
		clock = clock.Add(2 * time.Minute)
		f.answer("lost")
		process(t, notices.Result{Failed: 1})
		clock = clock.Add(4 * time.Minute)
		process(t, notices.Result{Sent: 1})
		got := f.taken()[before:]
		if len(got) != 1 || got[0].Type != notices.TypeAdded || got[0].Sub != kagan {
			t.Fatalf("taken %+v", got)
		}
		var attempts int
		var sentAt *time.Time
		if err := db.Pool.QueryRow(ctx, `SELECT attempts, sent_at FROM address_notices WHERE address = 'kagan.kivanc@yildizskylab.com'`).Scan(&attempts, &sentAt); err != nil || attempts != 4 || sentAt == nil {
			t.Fatalf("attempts %d, sent %v: %v", attempts, sentAt, err)
		}
		// The address is what it was whatever happened to its notice.
		if a, _ := store.Mine(ctx, kagan); a.State != addresses.StateActive {
			t.Fatalf("%+v", a)
		}
	})

	t.Run("a person's notices go in the order of their transitions", func(t *testing.T) {
		before := len(f.taken())
		const addr = "sira.kisi@yildizskylab.com"
		const owner = "44444444-4444-4444-8444-444444444444"
		activate(addr, owner)
		if _, err := store.Release(ctx, yk, addr, clock); err != nil {
			t.Fatal(err)
		}
		f.answer("503 x")
		// The first fails; the second waits for it.
		process(t, notices.Result{Failed: 1})
		clock = clock.Add(time.Minute)
		process(t, notices.Result{Sent: 1})
		process(t, notices.Result{Sent: 1})
		got := f.taken()[before:]
		if len(got) != 2 || got[0].Type != notices.TypeAdded || got[1].Type != notices.TypeRemoved {
			t.Fatalf("%+v", got)
		}
	})

	t.Run("refused for good, or too old: given up, not sent", func(t *testing.T) {
		before := len(f.taken())
		activate("reddedilen@yildizskylab.com", "55555555-5555-4555-8555-555555555555")
		f.answer("400 validation.error")
		process(t, notices.Result{GivenUp: 1})
		activate("bekleyen@yildizskylab.com", "66666666-6666-4666-8666-666666666666")
		clock = clock.Add(notices.GiveUpAfter + time.Minute)
		process(t, notices.Result{GivenUp: 1})
		if len(f.taken()) != before {
			t.Fatal("sent")
		}
		var givenUp int
		_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM address_notices WHERE given_up_at IS NOT NULL`).Scan(&givenUp)
		if givenUp != 2 {
			t.Fatalf("given up %d", givenUp)
		}
		// Each give-up is counted by kind and reason (RabbitMQ audit S8).
		text := scrape()
		for _, line := range []string{
			`skylab_outbox_given_up_total{outbox="address_notices",kind="active",reason="refused"} 1`,
			`skylab_outbox_given_up_total{outbox="address_notices",kind="active",reason="expired"} 1`,
			`skylab_outbox_given_up_total{outbox="address_notices",kind="released",reason="expired"} 0`,
			`skylab_outbox_given_up_total{outbox="address_notices",kind="mail_digest",reason="refused"} 0`,
			`skylab_outbox_pending{outbox="address_notices",kind="active"} 0`,
			`skylab_outbox_oldest_pending_seconds{outbox="address_notices",kind="active"} 0`,
		} {
			if !strings.Contains(text, line+"\n") {
				t.Fatalf("no %s in\n%s", line, text)
			}
		}
	})

	t.Run("a notice waiting is on the metrics with its age, before it is given up", func(t *testing.T) {
		const owner = "99999999-9999-4999-8999-999999999999"
		activate("bekleyen.yas@yildizskylab.com", owner)
		f.answer("503 notification.directory_unavailable")
		process(t, notices.Result{Failed: 1})
		clock = clock.Add(2 * time.Hour)
		text := scrape()
		for _, line := range []string{
			`skylab_outbox_pending{outbox="address_notices",kind="active"} 1`,
			`skylab_outbox_oldest_pending_seconds{outbox="address_notices",kind="active"} 7200`,
			`skylab_outbox_pending{outbox="address_notices",kind="released"} 0`,
			`skylab_outbox_read_errors_total 0`,
			fmt.Sprintf("skylab_outbox_last_read_timestamp_seconds %d", clock.Unix()),
		} {
			if !strings.Contains(text, line+"\n") {
				t.Fatalf("no %s in\n%s", line, text)
			}
		}
		// Counts only: no address, no person.
		if strings.Contains(text, "@") || strings.Contains(text, owner) {
			t.Fatalf("a person on the metrics:\n%s", text)
		}
		// Without SKYNOTIFY_URL nothing sends: the age is no alarm.
		var idle strings.Builder
		notices.NewMetrics(db.Pool, now, false).Write(ctx, &idle)
		if strings.Contains(idle.String(), "oldest_pending") || !strings.Contains(idle.String(), `skylab_outbox_pending{outbox="address_notices",kind="active"} 1`) {
			t.Fatalf("not sending:\n%s", idle.String())
		}
		process(t, notices.Result{Sent: 1})
		if text := scrape(); !strings.Contains(text, `skylab_outbox_pending{outbox="address_notices",kind="active"} 0`+"\n") {
			t.Fatalf("sent, still pending:\n%s", text)
		}
	})

	t.Run("a notice deleted after it was claimed (the person's erasure) is not sent", func(t *testing.T) {
		const (
			first  = "77777777-7777-4777-8777-777777777777"
			erased = "88888888-8888-4888-8888-888888888888"
		)
		activate("ilk.kisi@yildizskylab.com", first)
		activate("silinen.kisi@yildizskylab.com", erased)
		var sent []string
		erasing := senderFunc(func(_ context.Context, n notices.Notice) error {
			sent = append(sent, n.Owner)
			// The second person's account is erased while the first
			// notice goes: their notice, claimed with it, goes too.
			_, err := db.Pool.Exec(ctx, `DELETE FROM address_notices WHERE owner_sub = $1`, erased)
			return err
		})
		w := notices.NewWorker(db.Pool, erasing, now, zerolog.Nop())
		got, err := w.Process(ctx)
		if err != nil || got != (notices.Result{Sent: 1, Dropped: 1}) || len(sent) != 1 || sent[0] != first {
			t.Fatalf("%+v %v, sent to %v", got, err, sent)
		}
	})

	t.Run("a failed read of the queue is counted; the last good read stays", func(t *testing.T) {
		before := clock.Unix()
		clock = clock.Add(time.Minute)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		var b strings.Builder
		metrics.Write(canceled, &b)
		text := b.String()
		if !strings.Contains(text, "skylab_outbox_read_errors_total 1\n") ||
			!strings.Contains(text, fmt.Sprintf("skylab_outbox_last_read_timestamp_seconds %d\n", before)) ||
			strings.Contains(text, "skylab_outbox_pending{") {
			t.Fatalf("failed read:\n%s", text)
		}
	})

	t.Run("a batch of different people's notices goes the oldest first", func(t *testing.T) {
		owners := []string{
			"aaaaaaaa-0001-4000-8000-000000000001", "aaaaaaaa-0002-4000-8000-000000000002",
			"aaaaaaaa-0003-4000-8000-000000000003", "aaaaaaaa-0004-4000-8000-000000000004",
			"aaaaaaaa-0005-4000-8000-000000000005", "aaaaaaaa-0006-4000-8000-000000000006",
		}
		for i, owner := range owners {
			activate(fmt.Sprintf("sira%d.parti@yildizskylab.com", i+1), owner)
		}
		// Rows updated out of their order move in the heap: RETURNING would
		// give them in another order.
		if _, err := db.Pool.Exec(ctx, `UPDATE address_notices SET attempts = attempts WHERE owner_sub = ANY($1)`,
			[]string{owners[0], owners[2], owners[4]}); err != nil {
			t.Fatal(err)
		}
		var order []string
		w := notices.NewWorker(db.Pool, senderFunc(func(_ context.Context, n notices.Notice) error {
			order = append(order, n.Owner)
			return nil
		}), now, zerolog.Nop())
		got, err := w.Process(ctx)
		if err != nil || got != (notices.Result{Sent: len(owners)}) || strings.Join(order, ",") != strings.Join(owners, ",") {
			t.Fatalf("%+v %v, order %v", got, err, order)
		}
	})

	t.Run("run stops with its context", func(t *testing.T) {
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			worker.Run(runCtx, time.Hour)
			close(done)
		}()
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not stop")
		}
	})
}

// senderFunc is a Sender of a function.
type senderFunc func(context.Context, notices.Notice) error

func (f senderFunc) Send(ctx context.Context, n notices.Notice) error { return f(ctx, n) }
