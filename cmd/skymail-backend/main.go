// Command skymail-backend is SkyMail's API: the club addresses of the
// club's Members and the shared info@ mailbox (e-skylab ADR-0100). So far:
// liveness, readiness, metrics, the API docs, /v1/me, the club address
// mapping behind Keycloak, the reader that indexes info@, reading
// "Benim postalarım" and sending from it.
package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skymail-backend/internal/accessgate"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/clubemail"
	"github.com/skylab-kulubu/skymail-backend/internal/config"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/erasuretoken"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangesync"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/imageproxy"
	"github.com/skylab-kulubu/skymail-backend/internal/logging"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/mailboxsize"
	"github.com/skylab-kulubu/skymail-backend/internal/mailnotify"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/msauth"
	"github.com/skylab-kulubu/skymail-backend/internal/notices"
	"github.com/skylab-kulubu/skymail-backend/internal/outbound"
	"github.com/skylab-kulubu/skymail-backend/internal/pilot"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
	"github.com/skylab-kulubu/skymail-backend/internal/signature"
	"github.com/skylab-kulubu/skymail-backend/pkg/validator"
)

//	@title			SkyMail
//	@version		1.0
//	@description	SkyMail: üyelerin (Member) kulüp adresleri ve ortak info@ kutusu (e-skylab ADR-0100).

//	@BasePath	/

// @securityDefinitions.apikey	BearerAuth
// @in							header
// @name						Authorization
// @description				Keycloak access token issued for the skymail client: "Bearer <token>".

//	@tag.name			Service
//	@tag.description	Application permission (ADR 0101): routes another SkyLab service calls with its own service account token (client credentials) and a SkyMail role; a person's token is refused whatever roles it holds

// @securityDefinitions.oauth2.application	OAuth2Application
// @tokenUrl								https://e.yildizskylab.com/realms/e-skylab/protocol/openid-connect/token
// @in
// @name
// @scope.skymail:account:erase
// @scope.skymail:exchange
// @description	Keycloak client credentials. The "scopes" are client roles of skymail (resource_access.skymail.roles), not OAuth scopes: skymail:account:erase is core-erasure's, skymail:exchange is skymail-exchange-worker's. The token must be a service account's (client_id = azp); a person's token is refused.
func main() {
	// The container's health check instead of the server: it needs none of
	// the server's startup.
	if len(os.Args) > 1 && os.Args[1] == replayCommandName {
		os.Exit(runErasureReplay(os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == healthcheckCommandName {
		os.Exit(runHealthcheck(os.Args[2:], healthcheckEnv(), os.Stderr))
	}
	// The migration job instead of the server (README "Göç işi"): the
	// migrations, then exit; no port, no worker.
	if len(os.Args) > 1 && os.Args[1] == migrateCommandName {
		logging.Init(serviceName)
		os.Exit(runMigrate(os.Args[2:], healthcheckEnv(), os.Stdout))
	}

	// JSON lines on stdout (the platform's observability contract, §2.1),
	// before anything logs or takes a copy of the logger.
	slogger := logging.Init(serviceName)
	// Traces from the OTEL_* environment: without OTEL_EXPORTER_OTLP_ENDPOINT
	// no span leaves the process; the ids still reach the log lines and
	// traceparent the next service.
	shutdownTracing, err := obs.Setup(context.Background(), obs.Config{ServiceName: serviceName, Logger: slogger})
	if err != nil {
		log.Fatal().Err(err).Msg("invalid OpenTelemetry configuration")
	}

	stop, releaseSignals := stopSignals()
	defer releaseSignals()
	go func() {
		<-stop.Done()
		releaseSignals()
	}()

	cfg, err := config.LoadConfig(validator.NewStructValidator())
	if err != nil {
		log.Fatal().Err(err).Msg("invalid configuration")
	}
	migrationMode, err := migrations.ModeFromEnv(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid database migration configuration")
	}
	trustedProxies, err := trustedProxyRanges(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid trusted proxy configuration")
	}
	readerMode, err := reader.ModeFromEnv(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid reader configuration")
	}
	sendLimits, err := send.LimitsFromEnv(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid sending limits")
	}
	membershipConfig, err := membership.ConfigFromEnv(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid membership check configuration")
	}
	clubEmailConfig, err := clubemail.ConfigFromEnv(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid club e-mail sync configuration")
	}
	mailNoticesConfig, err := mailnotify.ConfigFromEnv(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid new mail notices configuration")
	}
	mailboxSizeConfig, err := mailboxsize.ConfigFromEnv(config.Value, mailNoticesConfig.AppURL)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid mailbox size configuration")
	}
	// The account access gate (README "Hesap erişim kapısı"):
	// ACCOUNT_ACCESS_GATE_MODE enforce (the default), log or off.
	accessGateMode, err := accessgate.ModeFromEnv(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid account access gate configuration")
	}
	// The pilot (hub ticket 26): SKYMAIL_PILOT_SUBS lists the only people
	// /v1 answers while the reader opens; unset, everyone with a token.
	pilotGate, err := pilot.FromEnv(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid pilot configuration")
	}
	// core's member events on skymail.core (docs/core-events.md):
	// EVENTS_ENABLED (off by default) and the broker's RABBITMQ_*.
	eventsConfig, err := eventsSettingsFromEnv(config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid events configuration")
	}
	// The aliases in Exchange (hub ticket 10): EXCHANGE_ALIAS_MODE manual
	// (the default; the exchange plan and YK's confirmations) or auto (the
	// Exchange worker, through RabbitMQ: needs EVENTS_ENABLED; the worker
	// reads each command's address from GET /v1/exchange-commands/{id}).
	exchangeConfig, err := exchangesync.ConfigFromEnv(config.Value, eventsConfig.Enabled)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid Exchange alias configuration")
	}
	// The club address on its owner's Keycloak account (ticket 32):
	// SKYMAIL_CLUB_EMAIL_SYNC off (the default) calls nothing.
	var clubEmail *clubemail.Client
	if clubEmailConfig.Mode != clubemail.ModeOff {
		clubEmail, err = clubemail.FromEnv(config.Value, cfg.KeycloakRealmURL)
		if err != nil {
			log.Fatal().Err(err).Msg("invalid club e-mail sync configuration")
		}
	}
	graphClient, err := newGraphClient(cfg.Graph, readerMode, config.Value)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid Graph configuration")
	}
	// People's names from core (CORE_URL; skymail-service's token): DK's
	// list of people. Without CORE_URL the list comes without names, no
	// address is assigned (whether the person is a Member cannot be asked)
	// and the hourly membership check changes nothing.
	names, err := core.FromEnv(config.Value, cfg.KeycloakRealmURL, core.WithLogger(log.Logger))
	if err != nil {
		log.Fatal().Err(err).Msg("invalid core configuration")
	}
	var members membership.Resolver
	if names != nil {
		members = names.Client()
	}
	if eventsConfig.Enabled && members == nil {
		log.Fatal().Msg("EVENTS_ENABLED=true needs CORE_URL: an event's person is asked of core")
	}
	// The address notices go to SkyNotify (SKYNOTIFY_URL); without it they
	// are queued and wait.
	notifier, err := notices.FromEnv(config.Value, cfg.KeycloakRealmURL)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid SkyNotify configuration")
	}
	log.Info().Str("graph", cfg.Graph).Str("reader", string(readerMode)).Str("migrations", string(migrationMode)).
		Bool("core", names != nil).Bool("skynotify", notifier != nil).Str("membership_check", string(membershipConfig.Mode)).
		Str("club_email_sync", string(clubEmailConfig.Mode)).Str("mail_notices", string(mailNoticesConfig.Mode)).
		Str("account_access_gate", string(accessGateMode)).Int("pilot_subjects", pilotGate.Size()).Msg("starting SkyMail")

	// Migrations run before the port opens: a task listening has its schema.
	// Off, the migration job (`skymail-backend migrate`) owns the schema and
	// the server touches none of it.
	if version, ran, err := migrations.OnStartup(stop, migrationMode, cfg.DatabaseURL); err != nil {
		log.Fatal().Err(err).Msg("database migrations failed")
	} else if ran {
		log.Info().Uint("version", version).Msg("database migrations applied")
	}

	db, err := pgxpool.New(context.Background(), cfg.DatabaseURL)
	if err != nil {
		// pgx's error may quote the address, password and all.
		log.Fatal().Msg("the database address cannot be read")
	}
	readinessDB, err := openReadinessDatabase(cfg.DatabaseURL)
	if err != nil {
		log.Fatal().Err(err).Msg("readiness database")
	}
	readiness := health.NewReadiness(readinessDB, health.Options{
		Logf: func(format string, args ...any) { log.Warn().Msgf(format, args...) },
		// KEYCLOAK_REALM_URL must be the realm's issuer (/v1 checks every
		// token's iss against it): a mismatch keeps the task not ready.
		Gate: middlewares.StartIssuerCheck(stop, cfg.KeycloakRealmURL),
	})

	addressStore := addresses.NewStore(db)
	if clubEmailConfig.Mode == clubemail.ModeOn {
		// An active address says how far it is written to its owner's
		// account only while the sync writes.
		addressStore.WithAccountSync()
	}
	// Released addresses become available once their 12 months are over.
	go addresses.Sweep(stop, addressStore, addresses.SweepInterval, time.Now, func(ended []string, err error) {
		if err != nil {
			log.Error().Err(err).Msg("ending address quarantines failed")
			return
		}
		if len(ended) > 0 {
			log.Info().Int("count", len(ended)).Msg("address quarantines ended; the addresses are available")
		}
	})

	// Every hour the owners of active addresses are asked of core: an owner
	// no longer a Member loses the address, one who left YK makes YK a
	// question (ticket 35). SKYMAIL_MEMBERSHIP_CHECK: dry-run (the default)
	// only counts; a run with too many releases applies none.
	membershipMetrics := membership.NewMetrics(membershipConfig.Mode)
	if members != nil && membershipConfig.Mode != membership.ModeOff {
		go membership.NewJob(db, addressStore, members, time.Now, log.Logger, membershipConfig, membershipMetrics).Run(stop, membership.TickInterval)
	}
	// Sending from a person's club address (ticket 15).
	sendMetrics := send.NewMetrics()
	sendService := send.NewService(send.NewStore(db), graphClient, addresses.Mailbox, sendLimits, time.Now,
		send.WithMetrics(sendMetrics), send.WithLogger(log.Logger))

	// core's Erasure command (ticket 20): the person's drafts go from info@
	// through the send service, the rest in one transaction. Whether core is
	// erasing the person is asked of core (CORE_URL; without it nothing is
	// erased: 503). The bearer is checked against the realm's keys.
	eraser := erasure.NewService(db, members, sendService, time.Now, log.Logger)
	closePreparation := func() {}
	if eventsConfig.Erasure {
		preparation, err := erasurePool(stop, db.Config())
		if err != nil {
			log.Fatal().Msg("invalid erasure pool configuration")
		}
		closePreparation = preparation.Close
		drafts := send.NewService(send.NewStore(preparation), graphClient, addresses.Mailbox, sendLimits, time.Now, send.WithLogger(log.Logger))
		eraser = erasure.NewService(preparation, members, drafts, time.Now, log.Logger).WithEventTransactions(db)
	}
	if names != nil {
		// The person's name kept for the lists goes with the erasure.
		eraser.WithForget(names)
	}
	// core's member events (docs/core-events.md): the person of an event
	// who owns an active address is checked at once, by the hourly check's
	// rule and mode (SKYMAIL_MEMBERSHIP_CHECK) and its brake. The consumer
	// connects in the background; a broker that is down holds nothing up.
	// The hourly cleanup of consumed_events runs whatever the switch says.
	exchange := startExchange(stop, exchangeConfig, eventsConfig, db, addressStore, members)
	replies := startErasureReplies(stop, eventsConfig, db, slogger)
	coreEvents := startCoreEvents(stop, eventsConfig, db, addressStore, members, membershipConfig, membershipMetrics,
		slogger, eraser, replies, exchange.subscriptions()...)
	// The person is told when their address becomes active or is released.
	// The queue's age and every notice given up are on /v1/metrics.
	noticeMetrics := notices.NewMetrics(db, time.Now, notifier != nil)
	if exchange != nil {
		// The Exchange commands' backlog on the same outbox families.
		noticeMetrics.WithOutbox(exchangesync.OutboxSource(db))
	}
	if eventsConfig.Erasure {
		noticeMetrics.WithOutbox(replyBacklog(db, eventsConfig.Publish))
	}
	if notifier != nil {
		go notices.NewWorker(db, notifier, time.Now, log.Logger).WithMetrics(noticeMetrics).Run(stop, notices.Interval)
	}
	// The active address is the owner's Club e-mail on their account
	// (ticket 32): on writes the outbox every 30 s and reconciles every
	// night; dry-run only reconciles, counting and checking, writing
	// nothing; off calls nothing and the outbox waits.
	clubEmailMetrics := clubemail.NewMetrics(clubEmailConfig.Mode, db, time.Now)
	if clubEmail != nil {
		if clubEmailConfig.Mode == clubemail.ModeOn {
			go clubemail.NewWorker(db, clubEmail, time.Now, log.Logger, clubEmailMetrics).Run(stop, clubemail.Interval)
		}
		go clubemail.NewJob(db, clubEmail, time.Now, log.Logger, clubEmailConfig, clubEmailMetrics).Run(stop, clubemail.TickInterval)
	}

	// The reader indexes info@ every minute (SKYMAIL_READER; off by default).
	readerMetrics := reader.NewMetrics(readerMode)
	if readerMode != reader.ModeOff {
		mailReader := reader.New(reader.NewStore(db), graphClient, addresses.Mailbox, readerMode,
			reader.WithMetrics(readerMetrics), reader.WithLogger(log.Logger))
		go mailReader.Run(stop)
	}

	// info@'s size, once a day (ticket 20): an alarm line from
	// SKYMAIL_MAILBOX_ALERT_PERCENT (80) of SKYMAIL_MAILBOX_QUOTA_GB (100),
	// YK told through the notices' queue, the numbers on /v1/metrics.
	// Without a Graph client nothing is measured.
	mailboxSizeMetrics := mailboxsize.NewMetrics(db, addresses.Mailbox, mailboxSizeConfig.AlertPercent)
	if graphClient != nil {
		go mailboxsize.NewJob(db, graphClient, addresses.Mailbox, time.Now, log.Logger, mailboxSizeConfig, mailboxSizeMetrics).
			Run(stop, mailboxsize.TickInterval)
	}

	erasureTokens := erasuretoken.NewVerifier(erasuretoken.Config{
		Issuer:         cfg.KeycloakRealmURL,
		JWKSURL:        cfg.KeycloakRealmURL + "/protocol/openid-connect/certs",
		ResourceClient: cfg.KeycloakClientID,
	})

	// The Exchange worker's claim check (hub ticket 10, e-skylab ADR 0104):
	// GET /v1/exchange-commands/{id} takes skymail-exchange-worker's
	// service account token with skymail:exchange alone.
	exchangeTokens := erasuretoken.NewVerifier(erasuretoken.Config{
		Issuer:         cfg.KeycloakRealmURL,
		JWKSURL:        cfg.KeycloakRealmURL + "/protocol/openid-connect/certs",
		ResourceClient: cfg.KeycloakClientID,
		CallerClientID: exchangecmd.WorkerClientID,
		Role:           exchangecmd.ClaimRole,
	})

	mailStore := mail.NewStore(db)
	// New mail notices (ticket 19): each person's daily digest or instant
	// notice and YK's daily count, queued for the notice worker above
	// (SKYMAIL_MAIL_NOTICES; on by default). Without SKYNOTIFY_URL nothing
	// is queued; off gives up what is queued, once, and queues nothing.
	if notifier != nil || mailNoticesConfig.Mode == mailnotify.ModeJobOff {
		go mailnotify.NewJob(db, mailStore, time.Now, log.Logger, mailNoticesConfig).Run(stop, mailnotify.TickInterval)
	}
	mailHandler := handlers.NewMail(mailStore, graphClient, addresses.Mailbox, imageproxy.New(), time.Now)
	if names != nil {
		mailHandler.WithNames(names)
	}
	// The address list names the owners, and YK searches the Members to
	// give an address to (ticket 25), both from core; without CORE_URL the
	// list comes without names and the search is 503.
	addressHandler := handlers.NewAddresses(addressStore, time.Now).WithMembers(members)
	if names != nil {
		addressHandler.WithNames(names).WithSearch(names.Client()).WithYK(names.Client())
	}
	app := newApp(appDeps{
		Auth:               middlewares.NewAuth(cfg.KeycloakClientID, cfg.KeycloakRealmURL),
		Readiness:          readiness,
		TrustedProxies:     trustedProxies,
		Addresses:          addressHandler,
		ReaderMetrics:      readerMetrics,
		Mail:               mailHandler,
		Send:               handlers.NewSend(sendService, mailStore),
		Signatures:         handlers.NewSignatures(signature.NewStore(db), time.Now),
		Preferences:        handlers.NewPreferences(mailnotify.NewStore(db), time.Now),
		SendMetrics:        sendMetrics,
		MailboxSizeMetrics: mailboxSizeMetrics,
		MembershipMetrics:  membershipMetrics,
		ClubEmailMetrics:   clubEmailMetrics,
		NoticeMetrics:      noticeMetrics,
		AccountErasure:     handlers.NewAccountErasure(eraser, erasureTokens),
		ExchangeCommands:   handlers.NewExchangeCommands(exchangesync.NewClaims(db, time.Now), exchangeTokens),
		EventsMetrics:      prometheusAll{coreEvents, exchange, replies},
		AccessGate:         accessgate.NewGate(accessGateMode, accessgate.NewStore(db), log.Logger),
		Pilot:              pilotGate,
		HTTP:               obs.NewHTTP(obs.HTTPOptions{Logger: slogger}),
	})

	ln, err := net.Listen("tcp4", fmt.Sprintf(":%d", cfg.AppPort))
	if err != nil {
		log.Fatal().Err(err).Msg("error starting server")
	}
	log.Info().Int("port", cfg.AppPort).Msg("listening")
	if err := serve(stop, app, ln, shutdownPlan{
		Readiness: readiness,
		HTTPDrain: httpDrainTimeout,
		Total:     shutdownTimeout,
		Close: []closing{
			// Its handlers stop and roll back before the pool closes; their
			// deliveries go back to the queue.
			{name: "the events consumer", close: coreEvents.wait},
			{name: "the erasure reply relay", close: replies.wait},
			{name: "the erasure preparation pool", close: closePreparation},
			{name: "the Exchange relay and sweeper", close: exchange.wait},
			{name: "the readiness database pool", close: readinessDB.Close},
			{name: "the database pool", close: db.Close},
			// The spans not yet exported (none without an endpoint); last,
			// and like the rest cut off at the shutdown's deadline (Total).
			{name: "the trace exporter", close: func() {
				ctx, cancel := context.WithTimeout(context.Background(), traceFlushTimeout)
				defer cancel()
				_ = shutdownTracing(ctx)
			}},
		},
		Logf: func(format string, args ...any) { log.Info().Msgf(format, args...) },
	}); err != nil {
		log.Fatal().Err(err).Msg("server stopped")
	}
}

// The shutdown budget: run SkyMail with a stop grace period of 30 s.
const (
	httpDrainTimeout  = 20 * time.Second
	shutdownTimeout   = 25 * time.Second
	traceFlushTimeout = 3 * time.Second
)

// serviceName is the logs' service and the traces' service.name when
// OTEL_SERVICE_NAME does not say.
const serviceName = "skymail-backend"

// newGraphClient is the info@ mailbox: the in-memory fake (SKYMAIL_GRAPH=fake;
// sandbox, e2e, local) or Microsoft Graph with the skylab-skymail
// application's certificate (graph; production). The certificate
// (GRAPH_TENANT_ID, GRAPH_CLIENT_ID, GRAPH_CLIENT_KEY, GRAPH_CLIENT_CERT) is
// required by the reader unless it is off; with the reader off and no
// certificate there is no client: the bodies and attachments of the mail
// routes and sending answer 503.
func newGraphClient(mode string, readerMode reader.Mode, getenv func(string) string) (*graph.Client, error) {
	return graphForMode(mode, readerMode, getenv, true)
}

func graphForMode(mode string, readerMode reader.Mode, getenv func(string) string, logCertificate bool) (*graph.Client, error) {
	if mode == config.GraphFake {
		return fakegraph.New(addresses.Mailbox).Graph(), nil
	}
	if readerMode == reader.ModeOff && strings.TrimSpace(getenv(msauth.EnvClientID)) == "" {
		return nil, nil
	}
	creds, err := msauth.CredentialsFromEnv(getenv)
	if err != nil {
		return nil, fmt.Errorf("SKYMAIL_GRAPH=graph with %s=%s: %w", reader.EnvMode, readerMode, err)
	}
	if logCertificate {
		log.Info().Str("thumbprint", creds.Thumbprint()).Time("not_after", creds.NotAfter()).Msg("Graph certificate")
	}
	return graph.NewClient(graph.DefaultURL, msauth.NewTokenSource(creds, msauth.ScopeGraph),
		&http.Client{Transport: outbound.ThirdParty(nil)}), nil
}
