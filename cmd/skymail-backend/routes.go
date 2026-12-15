// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb main.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package main

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skymail-backend/docs"
	"github.com/skylab-kulubu/skymail-backend/internal/accessgate"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/clubemail"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/mailboxsize"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/notices"
	"github.com/skylab-kulubu/skymail-backend/internal/pilot"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
	"github.com/valyala/fasthttp"
	"github.com/yokeTH/gofiber-scalar/scalar/v3"
)

var swaggerDocument = sync.OnceValue(docs.SwaggerInfo.ReadDoc)

// appDeps are what the routes need; tests build them without a database.
type appDeps struct {
	Auth           *middlewares.Auth
	Readiness      *health.Readiness
	TrustedProxies []string
	// Addresses serves the club address mapping; nil leaves its routes out
	// (the tests that need no database).
	Addresses *handlers.Addresses
	// ReaderMetrics are the reader's counts on /v1/metrics; nil leaves them
	// out.
	ReaderMetrics *reader.Metrics
	// Mail serves "Benim postalarım", DK's reading of it and the team's
	// "info@ / Sahipsiz"; nil leaves its routes out.
	Mail *handlers.Mail
	// Send serves sending from "Benim postalarım" (with Mail); nil leaves
	// its routes out.
	Send *handlers.Send
	// SendMetrics are the sends' counts on /v1/metrics; nil leaves them
	// out.
	SendMetrics *send.Metrics
	// MailboxSizeMetrics are info@'s last measured size on /v1/metrics
	// (ticket 20); nil leaves them out.
	MailboxSizeMetrics *mailboxsize.Metrics
	// Signatures serves the signatures (with Mail); nil leaves their
	// routes out.
	Signatures *handlers.Signatures
	// Preferences serves the choice of new mail notices (with Mail); nil
	// leaves its routes out.
	Preferences *handlers.Preferences
	// MembershipMetrics are the hourly membership check's counts on
	// /v1/metrics; nil leaves them out.
	MembershipMetrics *membership.Metrics
	// ClubEmailMetrics are the club e-mail sync's counts and outbox on
	// /v1/metrics; nil leaves them out.
	ClubEmailMetrics *clubemail.Metrics
	// EventsMetrics are core's member events' consumer and handler on
	// /v1/metrics; nil leaves them out.
	EventsMetrics interface{ Prometheus() string }
	// AccountErasure serves core's Erasure command (ticket 20); nil leaves
	// its route out.
	AccountErasure *handlers.AccountErasure
	// ExchangeCommands serves the Exchange worker's claim check (hub ticket
	// 10); nil leaves the route out.
	ExchangeCommands *handlers.ExchangeCommands
	// NoticeMetrics are the notices' queue and give-ups on /v1/metrics
	// (RabbitMQ audit S8); nil leaves them out.
	NoticeMetrics *notices.Metrics
	// AccessGate refuses, after the token's check, a person whose account
	// core is erasing (internal/accessgate); nil is no gate.
	AccessGate *accessgate.Gate
	// Pilot lets only the pilot's people into /v1 (SKYMAIL_PILOT_SUBS;
	// internal/pilot); nil is no gate.
	Pilot *pilot.Gate
	// HTTP is the requests' observability (skykit-go/obs: X-Request-Id,
	// traceparent, the access line, the RED histogram on /v1/metrics); nil
	// is one of newApp's own, its access lines to slog's default.
	HTTP *obs.HTTP
}

func newApp(deps appDeps) *fiber.App {
	app := fiber.New(fiber.Config{
		ErrorHandler: errorHandler,
		// A bearer with many groups plus the browser's cookies runs over
		// Fiber's 4 KiB default (core-backend and SkyNotify use 16 KiB).
		ReadBufferSize: 16 << 10,
		// Small bodies but on the routes that take a message with its
		// attachments (largeBodies, chosen before the body is read).
		BodyLimit: handlers.MaxRequest,
		// A multipart body is read by the send handler alone, once: not
		// parsed ahead (and written out again) by the server.
		DisablePreParseMultipartForm: true,
		// The proxy in front writes its own X-Forwarded-For; it is read only
		// from those proxies.
		TrustProxy:         true,
		TrustProxyConfig:   fiber.TrustProxyConfig{Proxies: deps.TrustedProxies},
		ProxyHeader:        fiber.HeaderXForwardedFor,
		EnableIPValidation: true,
		// Fiber c.IP(), c.Params(), c.Query(), c.Get() ve c.Body() değerlerini
		// isteğin kendi baytlarından verir; aynı bağlantıdaki sonraki istek bu
		// baytların üzerine yazar. İşleyici bittikten sonra saklanan bir değer
		// (bir haritadaki anahtar gibi) böylece başka bir isteğin verisine
		// dönüşür. Immutable açıkken Fiber bu değerleri kopyalayarak verir.
		// Ekli ileti yollarında bu, gövdenin (en çok MaxSendRequest) işleyici
		// süresince bir kopyası daha demektir.
		Immutable: true,
	})
	app.Server().HeaderReceived = bodyLimits(largeBodies)
	// First, before recover, so a recovered panic's 500 is logged and
	// measured: the caller's X-Request-Id when it is valid
	// (^[A-Za-z0-9._-]{1,128}$, else a new one), the caller's traceparent,
	// the request's span, one access line and the duration histogram. The
	// health checks and /v1/metrics are neither logged nor measured
	// (obs.DefaultSkip).
	httpObs := deps.HTTP
	if httpObs == nil {
		httpObs = obs.NewHTTP(obs.HTTPOptions{})
	}
	app.Use(httpObs.Middleware())
	app.Use(recover.New())

	document := swaggerDocument()
	app.Get("/healthz", healthz)
	app.Get("/readyz", readyz(deps.Readiness))
	app.Get("/docs/openapi.json", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSONCharsetUTF8)
		return c.SendString(document)
	})
	app.Group("/docs").Use(scalar.New(scalar.Config{
		FileContentString: document,
		Path:              "",
		Title:             "SkyMail API",
	}))

	// Metrics are for the Docker network only (as core's /v1/metrics): the
	// guard answers 404 to anything that came through the ingress.
	app.Get("/v1/metrics", middlewares.InternalRouteGuard(), metrics(deps.Readiness, deps.ReaderMetrics, deps.SendMetrics, deps.MembershipMetrics, deps.ClubEmailMetrics, deps.MailboxSizeMetrics, deps.NoticeMetrics, deps.EventsMetrics, deps.AccessGate, deps.Pilot, httpObs, runtimeMetrics{}))

	// core's Erasure command (ticket 20; ADR-0051): an application
	// permission (ADR 0101), core-erasure's service account token with
	// skymail:account:erase, checked by the route itself. Registered before
	// the /v1 group: a service account's token never goes through the
	// people's check below (a person's token of SkyMail's own client).
	if h := deps.AccountErasure; h != nil {
		app.Put("/v1/account-erasures/:request_id", h.Erase)
	}
	// The Exchange worker's claim check (hub ticket 10, e-skylab ADR 0104):
	// an application permission, skymail-exchange-worker's service account
	// token with skymail:exchange, checked by the route itself; before the
	// /v1 group for the same reason.
	if h := deps.ExchangeCommands; h != nil {
		app.Get("/v1/exchange-commands/:id", h.Get)
	}

	// Every /v1 route needs a SkyMail token; a role or none (ticket 35:
	// any Member may have an address). Each route below says what it needs
	// on top: a role (RequireAnyRole), or the caller's active address (Own).
	// The account access gate comes right after the token: a person core is
	// erasing gets no further, whatever token they hold (accessgate). While
	// the reader opens for a pilot (hub ticket 26), only its people get in
	// (pilot; no list, no gate).
	v1 := app.Group("/v1", deps.Auth.Authenticate, deps.AccessGate.Check, deps.Pilot.Check)
	v1.Get("/me", me)
	if h := deps.Addresses; h != nil {
		// The club addresses are YK's (skymail:manage) and the address
		// administrators' (skymail:addresses: YK and ADMIN, no mail).
		manage := middlewares.RequireAnyRole(middlewares.RoleManage, middlewares.RoleAddresses)
		// DK reads the list and the plan (ADR-0077); every change is the
		// above's.
		read := middlewares.RequireAnyRole(middlewares.RoleManage, middlewares.RoleRead, middlewares.RoleAddresses)
		v1.Get("/addresses", read, h.List)
		v1.Get("/addresses/exchange-plan", read, h.ExchangePlan)
		v1.Post("/addresses/suggestions", manage, h.Suggest)
		// Whom an address may be given to: core's Members by name (ticket
		// 25), the address managers' alone.
		v1.Get("/members", manage, h.Members)
		// YK without an address, for "Adres ver" before anything is typed
		// (core GET /v1/members/yk).
		v1.Get("/members/yk", manage, h.YKWithoutAddress)
		v1.Post("/addresses", manage, h.Assign)
		v1.Delete("/addresses/:address", manage, h.Cancel)
		v1.Post("/addresses/:address/confirm-exchange", manage, h.ConfirmExchange)
		v1.Post("/addresses/:address/release", manage, h.Release)
		v1.Post("/addresses/:address/request-removal", manage, h.RequestRemoval)
		v1.Post("/addresses/:address/confirm-removed", manage, h.ConfirmRemoved)
		v1.Post("/addresses/:address/exchange-retry", manage, h.RetryExchange)
		// Leaving YK does not release an address: YK answers (ticket 35).
		v1.Post("/addresses/:address/release-question", manage, h.AnswerReleaseQuestion)
		// The caller's own address: any SkyMail token, a role or none (any
		// Member may have one).
		v1.Get("/me/address", h.Mine)
	}
	if h := deps.Mail; h != nil {
		// "Benim postalarım": the caller's active club address opens it
		// (h.Own, every request), not a role. It is the caller's own: a DK
		// member with an address changes their own state like anyone.
		v1.Get("/me/threads", h.Own, h.Threads)
		v1.Get("/me/threads/:id", h.Own, h.Thread)
		v1.Get("/me/messages/:id", h.Own, h.Message)
		v1.Get("/me/messages/:id/attachments/:aid", h.Own, h.Attachment)
		v1.Get("/me/messages/:id/remote-images/:n", h.Own, h.RemoteImage)
		v1.Get("/me/search", h.Own, h.Search)
		v1.Get("/me/counts", h.Own, h.Counts)
		if sh := deps.Send; sh != nil {
			// Replying and forwarding (ticket 16), before the changes of
			// state, whose path they share.
			v1.Get("/me/messages/:id/compose", h.Own, sh.Compose)
			v1.Post("/me/messages/:id/reply", h.Own, sh.Reply)
			v1.Post("/me/messages/:id/reply-all", h.Own, sh.ReplyAll)
			v1.Post("/me/messages/:id/forward", h.Own, sh.Forward)
		}
		v1.Post("/me/messages/batch", h.Own, h.Batch)
		v1.Post("/me/messages/:id/:action", h.Own, h.SetState)
		v1.Post("/me/trash/empty", h.Own, h.EmptyTrash)
		if sh := deps.Send; sh != nil {
			// Sending from the caller's own club address (ticket 15): the
			// address opens it, as reading.
			v1.Post("/me/messages", h.Own, sh.Create)
			v1.Get("/me/sends", h.Own, sh.List)
			v1.Get("/me/sends/:id", h.Own, sh.Get)
			// Drafts (ticket 17): the caller's alone.
			v1.Post("/me/drafts", h.Own, sh.CreateDraft)
			v1.Get("/me/drafts", h.Own, sh.Drafts)
			v1.Get("/me/drafts/:id", h.Own, sh.Draft)
			v1.Patch("/me/drafts/:id", h.Own, sh.SaveDraft)
			v1.Delete("/me/drafts/:id", h.Own, sh.DeleteDraft)
			v1.Post("/me/drafts/:id/attachments", h.Own, sh.AddDraftAttachments)
			v1.Delete("/me/drafts/:id/attachments/:aid", h.Own, sh.RemoveDraftAttachment)
			v1.Post("/me/drafts/:id/send", h.Own, sh.SendDraft)
		}
		if sg := deps.Signatures; sg != nil {
			// Signatures (ticket 17): one's own with an active address;
			// the team's every YK member edits, DK reads.
			v1.Get("/me/signature", h.Own, sg.Mine)
			v1.Put("/me/signature", h.Own, sg.PutMine)
			v1.Get("/team/signature", middlewares.RequireAnyRole(middlewares.RoleManage, middlewares.RoleRead), sg.Team)
			v1.Put("/team/signature", middlewares.RequireAnyRole(middlewares.RoleManage), sg.PutTeam)
		}
		if p := deps.Preferences; p != nil {
			// New mail notices (ticket 19): one's own, with an active
			// address, no role.
			v1.Get("/me/notification-preference", h.Own, p.Mine)
			v1.Put("/me/notification-preference", h.Own, p.PutMine)
		}
		// DK reads everyone's, read-only (ADR-0077); nobody else reads
		// another person's view.
		dk := middlewares.RequireAnyRole(middlewares.RoleRead)
		v1.Get("/people", dk, h.People)
		v1.Get("/people/:sub/threads", dk, h.Person, h.PersonThreads)
		v1.Get("/people/:sub/threads/:id", dk, h.Person, h.PersonThread)
		v1.Get("/people/:sub/messages/:id", dk, h.Person, h.PersonMessage)
		v1.Get("/people/:sub/messages/:id/attachments/:aid", dk, h.Person, h.PersonAttachment)
		v1.Get("/people/:sub/messages/:id/remote-images/:n", dk, h.Person, h.PersonRemoteImage)
		v1.Get("/people/:sub/search", dk, h.Person, h.PersonSearch)
		// Someone else's view is read, never changed: any write under
		// /v1/people is 403, whoever asks (ADR-0077).
		v1.Add([]string{fiber.MethodPost, fiber.MethodPut, fiber.MethodPatch, fiber.MethodDelete}, "/people/*", readOnly)

		// "info@ / Sahipsiz" (ticket 18): every YK member reads it and acts
		// in it (one state for all), DK reads it (ADR-0077); every change
		// is YK's.
		teamRead := middlewares.RequireAnyRole(middlewares.RoleManage, middlewares.RoleRead)
		teamWrite := middlewares.RequireAnyRole(middlewares.RoleManage)
		v1.Get("/team/threads", teamRead, h.Team, h.TeamThreads)
		v1.Get("/team/threads/:id", teamRead, h.Team, h.TeamThread)
		v1.Get("/team/messages/:id", teamRead, h.Team, h.TeamMessage)
		v1.Get("/team/messages/:id/attachments/:aid", teamRead, h.Team, h.TeamAttachment)
		v1.Get("/team/messages/:id/remote-images/:n", teamRead, h.Team, h.TeamRemoteImage)
		v1.Get("/team/search", teamRead, h.Team, h.TeamSearch)
		v1.Get("/team/counts", teamRead, h.Team, h.TeamCounts)
		if sh := deps.Send; sh != nil {
			// Replying and forwarding as info@ (or one's own address), before
			// the changes of state, whose path they share.
			v1.Get("/team/messages/:id/compose", teamWrite, h.Team, sh.TeamCompose)
			v1.Post("/team/messages/:id/reply", teamWrite, h.Team, sh.TeamReply)
			v1.Post("/team/messages/:id/reply-all", teamWrite, h.Team, sh.TeamReplyAll)
			v1.Post("/team/messages/:id/forward", teamWrite, h.Team, sh.TeamForward)
			v1.Post("/team/messages", teamWrite, h.Team, sh.TeamCreate)
			v1.Get("/team/sends", teamWrite, sh.TeamSends)
			v1.Get("/team/sends/:id", teamWrite, sh.TeamSend)
			// The team's drafts (ticket 41): every YK member's; DK reads
			// them, each list and opening logged.
			v1.Post("/team/drafts", teamWrite, h.Team, sh.TeamCreateDraft)
			v1.Get("/team/drafts", teamRead, h.Team, sh.TeamDrafts)
			v1.Get("/team/drafts/:id", teamRead, h.Team, sh.TeamDraft)
			v1.Patch("/team/drafts/:id", teamWrite, h.Team, sh.TeamSaveDraft)
			v1.Delete("/team/drafts/:id", teamWrite, h.Team, sh.TeamDeleteDraft)
			v1.Post("/team/drafts/:id/attachments", teamWrite, h.Team, sh.TeamAddDraftAttachments)
			v1.Delete("/team/drafts/:id/attachments/:aid", teamWrite, h.Team, sh.TeamRemoveDraftAttachment)
			v1.Post("/team/drafts/:id/send", teamWrite, h.Team, sh.TeamSendDraft)
		}
		v1.Post("/team/messages/batch", teamWrite, h.Team, h.TeamBatch)
		v1.Post("/team/messages/:id/assign", teamWrite, h.Team, h.Assign)
		v1.Post("/team/messages/:id/unassign", teamWrite, h.Team, h.Unassign)
		v1.Post("/team/messages/:id/:action", teamWrite, h.Team, h.TeamSetState)
		v1.Post("/team/trash/empty", teamWrite, h.Team, h.TeamEmptyTrash)
		// A leaver's mail to a successor is the Adresler screen's (ticket
		// 25): the address managers' too (skymail:addresses), who read no
		// mail themselves; DK reads the list.
		addressWrite := middlewares.RequireAnyRole(middlewares.RoleManage, middlewares.RoleAddresses)
		addressRead := middlewares.RequireAnyRole(middlewares.RoleManage, middlewares.RoleRead, middlewares.RoleAddresses)
		v1.Post("/team/reassign", addressWrite, h.Reassign)
		v1.Post("/team/reassign/:id/revoke", addressWrite, h.Revoke)
		v1.Get("/team/reassignments", addressRead, h.Reassignments)

		// DK's reading of others' mail, from the audit log (SPEC §4: shown
		// to YK and DK).
		v1.Get("/audit/mail-access", teamRead, h.MailAccess)
	}
	return app
}

// largeBodies are the routes whose body may be a message with its
// attachments (ticket 40); every other request's is handlers.MaxRequest.
// Patterns as the routes', a :name segment matching any one segment.
var largeBodies = []bodyRoute{
	{fiber.MethodPost, "/v1/me/messages", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/me/messages/:id/reply", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/me/messages/:id/reply-all", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/me/messages/:id/forward", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/me/drafts/:id/attachments", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/team/messages", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/team/messages/:id/reply", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/team/messages/:id/reply-all", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/team/messages/:id/forward", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/team/drafts/:id/attachments", handlers.MaxSendRequest},
	{fiber.MethodPost, "/v1/me/drafts", handlers.MaxDraftRequest},
	{fiber.MethodPatch, "/v1/me/drafts/:id", handlers.MaxDraftRequest},
	{fiber.MethodPost, "/v1/team/drafts", handlers.MaxDraftRequest},
	{fiber.MethodPatch, "/v1/team/drafts/:id", handlers.MaxDraftRequest},
}

type bodyRoute struct {
	method, pattern string
	limit           int
}

// bodyLimits chooses a request's body limit from its request line, before
// the body is read (fasthttp's HeaderReceived): a body over it is refused
// unread (413), so only the send routes ever hold a large one. A path
// written otherwise than its route (a trailing slash, another case) gets
// the small limit.
func bodyLimits(routes []bodyRoute) func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
	return func(h *fasthttp.RequestHeader) fasthttp.RequestConfig {
		path, _, _ := strings.Cut(string(h.RequestURI()), "?")
		for _, r := range routes {
			if string(h.Method()) == r.method && matches(r.pattern, path) {
				return fasthttp.RequestConfig{MaxRequestBodySize: r.limit}
			}
		}
		return fasthttp.RequestConfig{}
	}
}

// matches says path is pattern's, a :name segment matching any one.
func matches(pattern, path string) bool {
	want, got := strings.Split(pattern, "/"), strings.Split(path, "/")
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if strings.HasPrefix(want[i], ":") {
			if got[i] == "" {
				return false
			}
			continue
		}
		if want[i] != got[i] {
			return false
		}
	}
	return true
}

// readOnly refuses a change: someone else's view is read only.
func readOnly(fiber.Ctx) error { return apperrors.ErrForbidden }

// healthz godoc
//
//	@Summary		Liveness
//	@Description	204 while the process answers; asks nothing else.
//	@Tags			Health
//	@Success		204
//	@Router			/healthz [get]
func healthz(c fiber.Ctx) error {
	return c.SendStatus(fiber.StatusNoContent)
}

// readyz godoc
//
//	@Summary		Readiness
//	@Description	204 when this task is not shutting down and its database answers; 503 otherwise. The container's health check.
//	@Tags			Health
//	@Success		204
//	@Failure		503	{object}	apperrors.Problem
//	@Router			/readyz [get]
func readyz(readiness *health.Readiness) fiber.Handler {
	return func(c fiber.Ctx) error {
		if err := readiness.Check(c.Context()); err != nil {
			c.Set(fiber.HeaderCacheControl, "no-store")
			c.Set(fiber.HeaderRetryAfter, "1")
			return apperrors.ErrServiceUnavailable
		}
		return c.SendStatus(fiber.StatusNoContent)
	}
}

// metrics serves the Prometheus text format: whether the task serves,
// whether its database answers, what the reader did, how sends ended, what
// the hourly membership check did and how the club e-mail sync stands.
func metrics(readiness *health.Readiness, readerMetrics *reader.Metrics, sendMetrics *send.Metrics,
	membershipMetrics *membership.Metrics, clubEmailMetrics *clubemail.Metrics, mailboxSizeMetrics *mailboxsize.Metrics,
	noticeMetrics *notices.Metrics, prometheus ...interface{ Prometheus() string }) fiber.Handler {
	return func(c fiber.Ctx) error {
		ready := 0
		if readiness.Check(c.Context()) == nil {
			ready = 1
		}
		var body strings.Builder
		fmt.Fprintf(&body,
			"# HELP skymail_up 1 while the process answers.\n# TYPE skymail_up gauge\nskymail_up 1\n"+
				"# HELP skymail_ready 1 when the task is not shutting down and its database answers.\n# TYPE skymail_ready gauge\nskymail_ready %d\n",
			ready)
		_, _ = readerMetrics.WriteTo(&body)
		_, _ = sendMetrics.WriteTo(&body)
		sendMetrics.WriteMailbox(c.Context(), &body)
		_, _ = membershipMetrics.WriteTo(&body)
		clubEmailMetrics.Write(c.Context(), &body)
		mailboxSizeMetrics.Write(c.Context(), &body)
		noticeMetrics.Write(c.Context(), &body)
		for _, more := range prometheus {
			if more != nil {
				body.WriteString(more.Prometheus())
			}
		}
		c.Set(fiber.HeaderCacheControl, "no-store")
		c.Set(fiber.HeaderContentType, "text/plain; version=0.0.4; charset=utf-8")
		return c.SendString(body.String())
	}
}

// me godoc
//
//	@Summary		Who am I
//	@Description	The caller as SkyMail sees them: Keycloak subject, name and SkyMail roles (skymail:use, skymail:manage, skymail:read, skymail:addresses; none for a Member outside YK and DK, whose club address alone opens "Benim postalarım").
//	@Tags			Me
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	middlewares.Caller
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		503	{object}	apperrors.Problem
//	@Router			/v1/me [get]
func me(c fiber.Ctx) error {
	caller, ok := middlewares.CallerOf(c)
	if !ok {
		return apperrors.ErrForbidden
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(caller)
}

func errorHandler(c fiber.Ctx, err error) error {
	var appError *apperrors.AppError
	if errors.As(err, &appError) {
		if appError.RetryAfter > 0 {
			c.Set(fiber.HeaderRetryAfter, strconv.Itoa(appError.RetryAfter))
		}
		return apperrors.WriteProblem(c, appError.Status, appError)
	}
	var fiberError *fiber.Error
	if errors.As(err, &fiberError) {
		appError = apperrors.FromFiberError(fiberError)
	} else {
		appError = apperrors.ErrStatusInternalServer
	}
	if appError.Status >= 500 {
		// An IP address is personal data: the line names the kind of client.
		// The path names people, messages and attachments: the line names
		// the route.
		log.Error().Ctx(c.Context()).Str("method", c.Method()).Str("route", routePattern(c)).Str("client", clientClass(c.IP())).
			Str("type", fmt.Sprintf("%T", err)).Err(err).Send()
	}
	return apperrors.WriteProblem(c, appError.Status, appError)
}

// routePattern is the pattern of the route c matched (/v1/people/:sub/...),
// or "unmatched" before routing: Fiber's stand-in route then carries the
// path itself.
func routePattern(c fiber.Ctx) string {
	if r := c.Route(); r != nil && len(r.Handlers) > 0 {
		return r.Path
	}
	return "unmatched"
}

// runtimeMetrics are the Go runtime's and the process's families (go_*,
// process_*) on /v1/metrics.
type runtimeMetrics struct{}

func (runtimeMetrics) Prometheus() string { return obs.RuntimePrometheus() }

// defaultTrustedProxyRanges covers the private and loopback space a container
// network hands out; the proxy's own address changes when it is recreated.
const defaultTrustedProxyRanges = "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,127.0.0.0/8,::1/128,fc00::/7"

// trustedProxyRanges reads TRUSTED_PROXY_RANGES (comma-separated CIDR ranges
// or addresses). An entry that is neither stops startup.
func trustedProxyRanges(getenv func(string) string) ([]string, error) {
	raw := strings.TrimSpace(getenv("TRUSTED_PROXY_RANGES"))
	if raw == "" {
		raw = defaultTrustedProxyRanges
	}
	var ranges []string
	for _, field := range strings.Split(raw, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(field); err != nil && net.ParseIP(field) == nil {
			return nil, fmt.Errorf("TRUSTED_PROXY_RANGES: %q is neither a CIDR range nor an IP address", field)
		}
		ranges = append(ranges, field)
	}
	if len(ranges) == 0 {
		return nil, errors.New("TRUSTED_PROXY_RANGES must list at least one CIDR range")
	}
	return ranges, nil
}

func clientClass(raw string) string {
	ip := net.ParseIP(raw)
	switch {
	case ip == nil || ip.IsUnspecified():
		return "unknown"
	case ip.IsLoopback():
		return "loopback"
	case ip.IsPrivate():
		return "private"
	case ip.IsLinkLocalUnicast():
		return "link_local"
	default:
		return "public"
	}
}
