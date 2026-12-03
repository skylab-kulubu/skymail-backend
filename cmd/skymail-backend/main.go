// Command skymail-backend is SkyMail's API: the club addresses of YK members
// and the shared info@ mailbox (e-skylab ADR-0100). So far:
// liveness, readiness, metrics, the API docs, /v1/me and the club address
// mapping behind Keycloak.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/config"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/pkg/validator"
)

//	@title			SkyMail
//	@version		1.0
//	@description	SkyMail: YK üyelerinin kulüp adresleri ve ortak info@ kutusu (e-skylab ADR-0100).

//	@BasePath	/

// @securityDefinitions.apikey	BearerAuth
// @in							header
// @name						Authorization
// @description				Keycloak access token issued for the skymail client: "Bearer <token>".
func main() {
	// The container's health check instead of the server: it needs none of
	// the server's startup.
	if len(os.Args) > 1 && os.Args[1] == healthcheckCommandName {
		os.Exit(runHealthcheck(os.Args[2:], healthcheckEnv(), os.Stderr))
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
	log.Info().Str("graph", cfg.Graph).Str("migrations", string(migrationMode)).Msg("starting SkyMail")

	// Migrations run before the port opens: a task listening has its schema.
	if migrationMode == migrations.ModeApply {
		version, err := migrations.Run(stop, cfg.DatabaseURL)
		if err != nil {
			log.Fatal().Err(err).Msg("database migrations failed")
		}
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
	})

	addressStore := addresses.NewStore(db)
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

	app := newApp(appDeps{
		Auth:           middlewares.NewAuth(cfg.KeycloakClientID, cfg.KeycloakRealmURL),
		Readiness:      readiness,
		TrustedProxies: trustedProxies,
		Addresses:      handlers.NewAddresses(addressStore, time.Now),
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
			{name: "the readiness database pool", close: readinessDB.Close},
			{name: "the database pool", close: db.Close},
		},
		Logf: func(format string, args ...any) { log.Info().Msgf(format, args...) },
	}); err != nil {
		log.Fatal().Err(err).Msg("server stopped")
	}
}

// The shutdown budget: run SkyMail with a stop grace period of 30 s.
const (
	httpDrainTimeout = 20 * time.Second
	shutdownTimeout  = 25 * time.Second
)
