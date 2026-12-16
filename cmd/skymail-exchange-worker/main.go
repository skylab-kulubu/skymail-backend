// Command skymail-exchange-worker is SkyMail's Exchange worker (hub ticket
// 10, e-skylab ADR 0104): it reads the backend's commands from RabbitMQ
// (skymail.exchange), reads each command's record from SkyMail's API with
// its own service account (the claim check), adds the club address to info@
// as an alias or takes it off in Exchange Online, and publishes the result
// on skymail.events.
//
//	skymail-exchange-worker              the worker
//	skymail-exchange-worker healthcheck  the container's health check (GET /healthz)
//	skymail-exchange-worker prova        the set-up wizard's check (hub ticket 09)
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
	"github.com/skylab-kulubu/skymail-backend/internal/logging"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck(os.Getenv, os.Stderr))
		case "prova":
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			code := exchangeworker.Prova(ctx, os.Getenv, os.Stdin, os.Stdout, os.Stderr, exchangeworker.ProvaOptions{})
			stop()
			os.Exit(code)
		default:
			fmt.Fprintln(os.Stderr, "usage: skymail-exchange-worker [healthcheck | prova]")
			os.Exit(2)
		}
	}
	// JSON lines on stdout (the platform's observability contract, §2.1).
	slogger := logging.Init(serviceName)
	// Traces from the OTEL_* environment; without an endpoint none leaves
	// the process (the ids still reach the lines and the results).
	shutdownTracing, err := obs.Setup(context.Background(), obs.Config{ServiceName: serviceName, Logger: slogger})
	if err != nil {
		log.Fatal().Err(err).Msg("invalid OpenTelemetry configuration")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err = run(ctx, os.Getenv)
	// Within the 25 s the worker's shutdown has (20 s for the consumer, 3 s
	// for its HTTP): the spans not yet exported, none without an endpoint.
	flush, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = shutdownTracing(flush)
	cancel()
	if err != nil {
		log.Fatal().Err(err).Msg("skymail-exchange-worker")
	}
}

// serviceName is the logs' service and the traces' service.name when
// OTEL_SERVICE_NAME does not say: a process of its own, apart from the
// backend's skymail-backend.
const serviceName = "skymail-exchange-worker"

// run starts the worker and its HTTP, and stops them when ctx ends.
func run(ctx context.Context, getenv func(string) string) error {
	cfg, err := exchangeworker.ConfigFromEnv(getenv)
	if err != nil {
		return err
	}
	log.Info().Str("config", cfg.String()).Msg("starting")

	var exchange exchangeworker.Exchange
	var bridge *exchangeworker.Pwsh
	switch cfg.Mode {
	case exchangeworker.ModeFake:
		exchange = exchangeworker.NewFake(cfg.Mailbox)
	default:
		bridge = exchangeworker.NewPwsh(exchangeworker.PwshOptions{
			Path: cfg.EXO.Pwsh, Script: cfg.EXO.Script, Credentials: cfg.EXO.Credentials,
			AppID: cfg.EXO.AppID, Organization: cfg.EXO.Organization, Mailbox: cfg.Mailbox, Logf: logging.Logf,
		})
		go bridge.Start(ctx)
		exchange = bridge
	}

	publishing := events.NewNamedPublishConnection(cfg.Broker, "skymail-exchange-worker-publisher")
	results := events.NewMessagePublisher(publishing, exchangecmd.ResultExchange)
	retries := events.NewMessagePublisher(publishing, exchangecmd.WorkerRetryExchange)
	metrics := exchangeworker.NewMetrics(exchange.Up, publishing)
	if cfg.Mode == exchangeworker.ModeEXO {
		metrics.WithCertificate(cfg.EXO.Credentials.NotAfter)
	}
	claims := exchangeworker.NewAPIClaims(cfg.API, time.Now)
	worker := exchangeworker.NewWorker(cfg.Broker, claims, cfg.Domain, exchange, results, retries, metrics,
		exchangeworker.Options{Logf: logging.Logf, LogContext: logging.LogfContext})

	server := exchangeworker.NewServer(metrics)
	listener, err := net.Listen("tcp", listenAddress(cfg.Port))
	if err != nil {
		return fmt.Errorf("listen on %d: %w", cfg.Port, err)
	}
	httpServer := &http.Server{Handler: server.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error().Err(err).Msg("http")
		}
	}()
	stopped := worker.Run(ctx)
	log.Info().Int("port", cfg.Port).Str("queue", exchangecmd.CommandQueue).Msg("running")

	<-ctx.Done()
	server.Stopping()
	log.Info().Msg("shutdown: stop signal")
	// A command in hand is left unacked and goes back to the queue.
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		log.Warn().Msg("shutdown: the consumer did not stop in 20 s")
	}
	results.Close()
	retries.Close()
	publishing.Close()
	if bridge != nil {
		bridge.Close()
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdown)
	log.Info().Msg("shutdown: done")
	return nil
}

// listenAddress is where /healthz and /metrics listen: the container's
// loopback alone. The health check and every reader run inside the
// container; nothing on the network needs them.
func listenAddress(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

// healthcheck exits 0 when the worker on EXCHANGE_WORKER_PORT (3001 unset)
// answers /healthz with 2xx, 1 otherwise. The image needs no curl or wget.
// Adapted from cmd/skymail-backend/healthcheck.go (skylab-kulubu/skynotify-backend@de5251439eeb
// healthcheck.go; Copyright (c) 2026 Enes Genç, MIT Lisansı, tam metin: THIRD_PARTY_NOTICES.md).
func healthcheck(getenv func(string) string, stderr io.Writer) int {
	port := strings.TrimSpace(getenv(exchangeworker.PortEnv))
	if port == "" {
		port = strconv.Itoa(exchangeworker.DefaultPort)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		fmt.Fprintf(stderr, "skymail-exchange-worker healthcheck: %v\n", err)
		return 1
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		fmt.Fprintf(stderr, "skymail-exchange-worker healthcheck: /healthz answered %d\n", response.StatusCode)
		return 1
	}
	return 0
}
