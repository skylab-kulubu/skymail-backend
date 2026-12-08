// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb serve.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
)

// stopSignals ends on SIGTERM (Docker's stop) or SIGINT; calling release
// restores the default, so a second signal kills at once.
func stopSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
}

// closing is something shutdown closes once the requests have drained.
type closing struct {
	name  string
	close func()
}

// shutdownPlan is what serve does once its context ends (skynotify-backend's
// order, without the mailer and the background loops SkyMail does not have
// yet).
type shutdownPlan struct {
	// Readiness answers 503 from the first moment. Nil skips it.
	Readiness *health.Readiness
	HTTPDrain time.Duration
	Total     time.Duration
	Close     []closing
	Logf      func(format string, args ...any)
}

// serve answers HTTP on ln until ctx ends, then: readiness says 503, the port
// stops taking connections and the requests in flight get up to HTTPDrain,
// then Close runs in order until Total. It returns an error only when serving
// fails.
func serve(ctx context.Context, app *fiber.App, ln net.Listener, plan shutdownPlan) error {
	logf := plan.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	app.Server().CloseOnShutdown = true
	served := make(chan error, 1)
	if ctx.Err() == nil {
		// No startup banner: it is text, not a JSON line (the
		// observability contract's §2.1); main logs "listening".
		go func() { served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
		select {
		case err := <-served:
			return err
		case <-ctx.Done():
		}
	} else {
		served <- nil
	}

	started := time.Now()
	deadline := started.Add(plan.Total)
	plan.Readiness.Drain()
	logf("shutdown: stop signal; not ready, waiting up to %s for requests in flight", plan.HTTPDrain)
	if err := app.ShutdownWithTimeout(plan.HTTPDrain); err != nil && !errors.Is(err, fiber.ErrNotRunning) {
		logf("shutdown: requests still open after %s were cut off: %v", plan.HTTPDrain, err)
	}
	_ = ln.Close()
	<-served

	wait, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	for _, c := range plan.Close {
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			c.close()
		}()
		select {
		case <-closed:
		case <-wait.Done():
			logf("shutdown: closing %s did not finish by the deadline; exiting without it", c.name)
			return nil
		}
	}
	logf("shutdown: done in %s", time.Since(started).Round(time.Millisecond))
	return nil
}
