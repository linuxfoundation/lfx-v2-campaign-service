// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package main wires up the HTTP server.
//
// NOTE: this file imports from gen/, which is produced by running `make apigen`.
// The project will not compile until you run `make apigen` at least once.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	exploresvcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_audience_builder/server"
	audiencesvcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_audiences/server"
	briefsvcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	connsvcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	svcsvr "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_svc/server"
	exploresvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	audiencesvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audiences"
	briefsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	connsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	svc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_svc"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/container"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/metrics"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/membudget"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/middleware"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/log"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"goa.design/clue/debug"
	goahttp "goa.design/goa/v3/http"
)

// StartServer initializes and starts the HTTP server.
func StartServer(ctx context.Context, cfg *config.Config) error {
	cont, err := container.NewContainer(cfg)
	if err != nil {
		return err
	}

	// NOTE: debug.LogPayloads() is intentionally NOT applied. Every authenticated
	// payload carries a BearerToken (a valid JWT), and the connection service's
	// create/set-credential payloads carry plaintext provider credentials (OAuth
	// refresh tokens, client secrets), so enabling it would leak those secrets
	// into logs. debug.HTTP() IS still applied below, but in clue v1.2.1 it does
	// not log headers or statuses — it only propagates the runtime /debug toggle
	// into each request's context (so debug-level logs elsewhere activate); it
	// decodes no payload.
	endpoints := svc.NewEndpoints(cont.Service)

	// The container always initializes Connections and Briefs (NewContainer wires
	// them in both the DB and no-DB paths), so construct the endpoints
	// unconditionally. Fail loudly if either is unexpectedly nil rather than
	// silently skipping the mount — a mis-wired container should crash at startup,
	// not serve 404s on the connection/brief routes.
	if cont.Connections == nil {
		return fmt.Errorf("container misconfigured: Connections service is nil")
	}
	connEndpoints := connsvc.NewEndpoints(cont.Connections)
	if cont.Briefs == nil {
		return fmt.Errorf("container misconfigured: Briefs service is nil")
	}
	briefEndpoints := briefsvc.NewEndpoints(cont.Briefs)
	if cont.Audiences == nil {
		return fmt.Errorf("container misconfigured: Audiences service is nil")
	}
	audienceEndpoints := audiencesvc.NewEndpoints(cont.Audiences)
	if cont.Explore == nil {
		return fmt.Errorf("container misconfigured: Explore service is nil")
	}
	exploreEndpoints := exploresvc.NewEndpoints(cont.Explore)

	return handleHTTPServer(ctx, cfg, endpoints, connEndpoints, briefEndpoints, audienceEndpoints, exploreEndpoints, cont)
}

// buildMux constructs the Goa muxer and mounts the campaign, connection, and
// brief services onto it. It is a seam so tests can assert that the routes are
// actually reachable (the bug this fixes — routes that compile but are never
// mounted return 404) without standing up a full server. It returns an error
// only for a programmer-level mis-wiring (nil endpoints).
func buildMux(ctx context.Context, cfg *config.Config, endpoints *svc.Endpoints, connEndpoints *connsvc.Endpoints, briefEndpoints *briefsvc.Endpoints, audienceEndpoints *audiencesvc.Endpoints, exploreEndpoints *exploresvc.Endpoints, promReg *metrics.Registry, wizardProgress http.Handler) (goahttp.Muxer, error) {
	mux := goahttp.NewMuxer()
	if cfg.Debug {
		debug.MountPprofHandlers(debug.Adapt(mux))
		debug.MountDebugLogEnabler(debug.Adapt(mux))
	}

	// Mount /metrics DIRECTLY on the muxer rather than declaring it in design/.
	// Two reasons, and the first is a hard requirement: a Goa method would be
	// published in the OpenAPI documents unless it carried
	// Meta("swagger:generate", "false") — the mechanism /livez and /readyz use —
	// so keeping it out of the design keeps it out of the spec BY CONSTRUCTION
	// rather than by remembering an annotation. Second, the Prometheus text
	// exposition format is not a Goa result type; routing it through the
	// generated encoder would buy nothing.
	//
	// It is UNAUTHENTICATED, exactly as /livez and /readyz are — the scraper
	// carries no bearer token. Like those two, /metrics is deliberately absent
	// from the chart's HTTPRoute and Heimdall RuleSet, so it is reachable only
	// in-cluster (kubelet/Prometheus) and never through the public gateway.
	if promReg != nil {
		mux.Handle(http.MethodGet, "/metrics", promReg.Handler().ServeHTTP)
	}

	koDataPath := os.Getenv("KO_DATA_PATH")
	if koDataPath == "" {
		koDataPath = "."
	}
	koHTTPDir := http.Dir(koDataPath)

	// Every generated server is built with a nil formatter and nonEchoingResponseEncoder. The
	// formatter MUST stay nil: each generated Encode<Method>Error hands a named error to a non-nil
	// formatter instead of building its generated code/message/reason body. Validation 400s are
	// kept from echoing the rejected value by the encoder instead (see error_formatter.go).
	//
	// The nil formatter is race-free on the pinned goa (go.mod). Before goa v3.29,
	// goahttp.ErrorEncoder assigned `formatter = NewErrorResponse` INSIDE the closure it returns,
	// on every non-named error, so concurrent error responses on one endpoint wrote that captured
	// variable without synchronization (a race `-race` reported; the value was always the same).
	// Goa moved the nil check outside the closure, so the default is resolved once when each
	// generated handler builds its encoder. TestErrorEncoder_ConcurrentNonNamedErrors_NoRace
	// drives concurrent non-named errors through one endpoint under -race and fails on an
	// affected goa; do not pin goa below v3.29.
	eh := errorHandler(ctx)
	server := svcsvr.New(
		endpoints,
		mux,
		goahttp.RequestDecoder,
		nonEchoingResponseEncoder,
		eh,
		nil,
		koHTTPDir,
		koHTTPDir,
		koHTTPDir,
		koHTTPDir,
	)
	svcsvr.Mount(mux, server)

	// Mount the connection and brief routes unconditionally. Both endpoint sets
	// are always non-nil (StartServer constructs them and fails loudly if a
	// service is mis-wired), and both are wired even without a database (nil repo)
	// so their routes return the typed 503 rather than a bare 404. A nil here would
	// be a programmer error, so fail loudly rather than silently skipping the mount
	// and serving 404s.
	if connEndpoints == nil {
		return nil, fmt.Errorf("buildMux: connEndpoints is nil (connection routes would be unmounted)")
	}
	// The connection routes decode with goahttp.RequestDecoder, except the LinkedIn audience
	// forecast (#985), whose body refuses unknown keys as the create's targeting does
	// (middleware.ConnectionRequestDecoder).
	connServer := connsvcsvr.New(connEndpoints, mux, middleware.ConnectionRequestDecoder, nonEchoingResponseEncoder, eh, nil)
	// `?q=` must be refused like any other blank q, not decoded as an omitted one (#496).
	connServer.ListGoogleAdsAudiences = refuseEmptyQueryParam("q", connServer.ListGoogleAdsAudiences)
	// The same for the Meta custom-audience picker (#550).
	connServer.ListMetaCustomAudiences = refuseEmptyQueryParam("q", connServer.ListMetaCustomAudiences)
	// And for the Reddit targeting search (#870): `?query=`, `?country=` and `?limit=` would
	// otherwise decode as omitted (an unfiltered listing, a country-less search, the default limit).
	// Its 400s go out as the route's typed BadRequestError through its generated error encoder, so
	// the generated client decodes them as that error.
	encodeRedditTargetingErr := connsvcsvr.EncodeSearchRedditAdsTargetingError(nonEchoingResponseEncoder, nil)
	connServer.SearchRedditAdsTargeting = refuseEmptyQueryParamsTyped([]string{"query", "country", "limit"},
		func(name string) error {
			return &connsvc.BadRequestError{Code: "400", Message: emptyQueryParamMessage(name)}
		},
		encodeRedditTargetingErr, connServer.SearchRedditAdsTargeting)
	// Outermost, so a query string with an invalid escape (`query=%zz`), which r.URL.Query() would
	// silently drop into an unfiltered or default-limit search, is a 400 before anything parses it.
	connServer.SearchRedditAdsTargeting = refuseMalformedQuery(
		&connsvc.BadRequestError{Code: "400", Message: malformedQueryMessage},
		encodeRedditTargetingErr, connServer.SearchRedditAdsTargeting)
	// The Meta audience read (#1003): r.URL.Query() drops a `dimensions` value with an invalid escape,
	// so the read would run the default breakdowns, or only the values that did parse.
	connServer.GetMetaAdsAudience = refuseMalformedQuery(
		&connsvc.BadRequestError{Code: "400", Message: malformedQueryMessage},
		connsvcsvr.EncodeGetMetaAdsAudienceError(nonEchoingResponseEncoder, nil), connServer.GetMetaAdsAudience)
	// The Reddit retargeting audience create (#947) answers "not supported" while its flag is off
	// whatever the body holds. The generated handler decodes and validates the body before the
	// service runs, so without this gate `{}` or an unknown type would get a validation error
	// instead. Written through the route's generated error encoder, as the service's own 400 is.
	connServer.CreateRedditAdsRetargetingAudience = gateRedditAudienceCreate(
		connsvcsvr.EncodeCreateRedditAdsRetargetingAudienceError(nonEchoingResponseEncoder, nil),
		connServer.CreateRedditAdsRetargetingAudience)
	// The LinkedIn lead form create (#1067) answers "not supported" before decoding the same way,
	// and so does the conversion rule create (#1073). Inside the gate, both refuse an account_id the
	// decoder would read as omitted (an invalid escape, or an empty value), which would otherwise
	// write the form or rule on the default account instead of the one named.
	encodeLeadFormErr := connsvcsvr.EncodeCreateLinkedinAdsLeadFormError(nonEchoingResponseEncoder, nil)
	connServer.CreateLinkedinAdsLeadForm = gateCreateRoute(service.LinkedInLeadFormCreateEnabled, service.LinkedInLeadFormCreateDisabledError,
		encodeLeadFormErr, refuseMalformedAccountQuery(encodeLeadFormErr, connServer.CreateLinkedinAdsLeadForm))
	encodeConversionErr := connsvcsvr.EncodeCreateLinkedinAdsConversionRuleError(nonEchoingResponseEncoder, nil)
	connServer.CreateLinkedinAdsConversionRule = gateCreateRoute(service.LinkedInConversionCreateEnabled, service.LinkedInConversionCreateDisabledError,
		encodeConversionErr, refuseMalformedAccountQuery(encodeConversionErr, connServer.CreateLinkedinAdsConversionRule))
	// The Meta Instant Form create (#1149) is gated before decoding the same way. It takes no
	// account_id: the Page is always the connection's.
	connServer.CreateMetaAdsLeadForm = gateCreateRoute(service.MetaLeadFormCreateEnabled, service.MetaLeadFormCreateDisabledError,
		connsvcsvr.EncodeCreateMetaAdsLeadFormError(nonEchoingResponseEncoder, nil), connServer.CreateMetaAdsLeadForm)
	// The Meta custom audience create (#1207) the same way: the ad account is always the connection's.
	connServer.CreateMetaAdsCustomAudience = gateCreateRoute(service.MetaAudienceCreateEnabled, service.MetaAudienceCreateDisabledError,
		connsvcsvr.EncodeCreateMetaAdsCustomAudienceError(nonEchoingResponseEncoder, nil), connServer.CreateMetaAdsCustomAudience)
	// Sending Meta conversion events (#1211) the same way.
	connServer.SendMetaAdsConversionEvents = gateCreateRoute(service.MetaConversionEventsEnabled, service.MetaConversionEventsDisabledError,
		connsvcsvr.EncodeSendMetaAdsConversionEventsError(nonEchoingResponseEncoder, nil), connServer.SendMetaAdsConversionEvents)
	// Sending Reddit conversion events (#1213) the same way.
	connServer.SendRedditAdsConversionEvents = gateCreateRoute(service.RedditConversionEventsEnabled, service.RedditConversionEventsDisabledError,
		connsvcsvr.EncodeSendRedditAdsConversionEventsError(nonEchoingResponseEncoder, nil), connServer.SendRedditAdsConversionEvents)
	// Making and changing Reddit customer lists (#1214) the same way, behind one flag.
	connServer.CreateRedditAdsCustomerList = gateCreateRoute(service.RedditCustomerListsEnabled, service.RedditCustomerListsDisabledError,
		connsvcsvr.EncodeCreateRedditAdsCustomerListError(nonEchoingResponseEncoder, nil), connServer.CreateRedditAdsCustomerList)
	connServer.ChangeRedditAdsCustomerList = gateCreateRoute(service.RedditCustomerListsEnabled, service.RedditCustomerListsDisabledError,
		connsvcsvr.EncodeChangeRedditAdsCustomerListError(nonEchoingResponseEncoder, nil), connServer.ChangeRedditAdsCustomerList)
	connsvcsvr.Mount(mux, connServer)

	if briefEndpoints == nil {
		return nil, fmt.Errorf("buildMux: briefEndpoints is nil (brief routes would be unmounted)")
	}
	// The briefs, audiences and audience-builder servers walk each JSON body once for a key that
	// one object repeats (cs#850), which encoding/json would silently resolve to the last value:
	// logged with the route, the key paths and the principal (DuplicateKeyReport), and refused
	// with a 400 only when STRICT_JSON_DUPLICATE_KEYS_ENABLED is "true".
	briefServer := briefsvcsvr.New(briefEndpoints, mux, middleware.DuplicateKeyRequestDecoder, nonEchoingResponseEncoder, eh, nil)
	briefServer.Use(middleware.DuplicateKeyReport)
	// The LinkedIn creative, conversion and daily reads (#984): Goa decodes `?start_date=` as omitted, so a
	// blank date (a screen with no date picked) would silently read the trailing 30 days, and an
	// invalid escape would drop the date the same way. Both are the route's typed 400 instead.
	briefServer.GetCampaignCreativePerformance = refuseBlankReadRange(
		briefsvcsvr.EncodeGetCampaignCreativePerformanceError(nonEchoingResponseEncoder, nil), briefServer.GetCampaignCreativePerformance)
	briefServer.GetCampaignConversionPerformance = refuseBlankReadRange(
		briefsvcsvr.EncodeGetCampaignConversionPerformanceError(nonEchoingResponseEncoder, nil), briefServer.GetCampaignConversionPerformance)
	briefServer.GetCampaignDailyPerformance = refuseBlankReadRange(
		briefsvcsvr.EncodeGetCampaignDailyPerformanceError(nonEchoingResponseEncoder, nil), briefServer.GetCampaignDailyPerformance)
	briefsvcsvr.Mount(mux, briefServer)

	if audienceEndpoints == nil {
		return nil, fmt.Errorf("buildMux: audienceEndpoints is nil (audience routes would be unmounted)")
	}
	audienceServer := audiencesvcsvr.New(audienceEndpoints, mux, middleware.DuplicateKeyRequestDecoder, nonEchoingResponseEncoder, eh, nil)
	audienceServer.Use(middleware.DuplicateKeyReport)
	audiencesvcsvr.Mount(mux, audienceServer)

	if exploreEndpoints == nil {
		return nil, fmt.Errorf("buildMux: exploreEndpoints is nil (audience-builder routes would be unmounted)")
	}
	exploreServer := exploresvcsvr.New(exploreEndpoints, mux, middleware.DuplicateKeyRequestDecoder, nonEchoingResponseEncoder, eh, nil)
	exploreServer.Use(middleware.DuplicateKeyReport)
	exploresvcsvr.Mount(mux, exploreServer)

	// The email wizard's progress stream is the one route in this service that is not a Goa
	// method, so it is mounted by hand here (see service/wizard_progress.go for why it cannot
	// be expressed in the DSL). Mounted AFTER the generated routes and on a path no generated
	// route claims, so it can never shadow one.
	//
	// nil is a normal argument, not a mis-wiring: the tests that only assert route presence
	// pass nil, and so does any future entry point with no wizard. Unlike the endpoint sets
	// above this is therefore not fatal — an unmounted stream leaves the wizard's eight
	// request/response routes fully working, since every turn also returns what it streams.
	if wizardProgress != nil {
		mux.Handle(http.MethodGet, "/projects/{project_id}/briefs/{brief_id}/wizard/progress/{token}", wizardProgress.ServeHTTP)
	}

	return mux, nil
}

func handleHTTPServer(ctx context.Context, cfg *config.Config, endpoints *svc.Endpoints, connEndpoints *connsvc.Endpoints, briefEndpoints *briefsvc.Endpoints, audienceEndpoints *audiencesvc.Endpoints, exploreEndpoints *exploresvc.Endpoints, cont *container.Container) error {
	// Type-asserted rather than read off a typed field, so the no-database and cold-start
	// containers — whose Briefs is the same generated interface either way — stay mountable
	// without the wizard, and so this file does not depend on the concrete service type.
	var wizardProgress http.Handler
	if h, ok := cont.Briefs.(interface {
		WizardProgressHandler(context.Context) http.Handler
	}); ok {
		// ctx is the SERVER's lifetime context: the stream watches it so a draining pod closes
		// its streams instead of holding graceful shutdown open on every attached browser.
		wizardProgress = h.WizardProgressHandler(ctx)
	}
	mux, err := buildMux(ctx, cfg, endpoints, connEndpoints, briefEndpoints, audienceEndpoints, exploreEndpoints, cont.Metrics, wizardProgress)
	if err != nil {
		return err
	}
	// The signed creative-asset route (LFXV2-2665) has its own error contract — one bare 404 for
	// every rejection — so it is mounted with its own encoder/formatter rather than inside
	// buildMux. See signed_asset_mount.go. A nil service is a mis-wiring and fails startup.
	if cont.SignedAssets == nil {
		return fmt.Errorf("container misconfigured: SignedAssets service is nil")
	}
	if err := mountSignedAssets(mux, cont.SignedAssets, errorHandler(ctx)); err != nil {
		return err
	}

	// Track in-flight handlers so shutdown can wait (bounded) for stragglers to
	// return before the DB pool closes. http.Server.Close does not wait for
	// handler goroutines, so without this a straggler could touch the pool as it
	// closes; the tracker is waited on between the forced Close and cont.Close.
	inflight := middleware.NewInflightTracker()

	handler := buildHandler(mux, cfg, inflight, cont.UploadBudget)

	srv := buildServer(cfg, handler)

	return runServerWithContext(ctx, srv, cont, inflight)
}

// buildServer assembles the http.Server with its timeouts.
//
// It is a seam for the same reason buildHandler is one: the timeouts are security controls whose
// ABSENCE is invisible. Constructing the server inline meant the only way to check ReadTimeout
// was to restate it in a test literal — which asserts the constant's value and proves nothing
// about the running server, so deleting the field left every test green. Extracting it lets a
// test read the real object.
func buildServer(cfg *config.Config, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              cfg.ServerAddress(),
		Handler:           handler,
		ReadHeaderTimeout: constants.DefaultReadHeaderTimeout,
		// Bounds the whole request read, not just the headers: without it a slowloris can
		// dribble a body indefinitely while holding an upload admission permit, exhausting
		// the admission budget with requests that never complete.
		ReadTimeout:  constants.DefaultReadTimeout,
		WriteTimeout: constants.DefaultWriteTimeout,
		IdleTimeout:  constants.DefaultIdleTimeout,
		// The headers are read before authentication and before any body cap applies; unset,
		// net/http allows 1 MiB of them per request.
		MaxHeaderBytes: constants.MaxRequestHeaderBytes,
	}
}

// buildHandler wraps the mounted mux in the service's middleware chain. It is a seam
// for the same reason buildMux is one: the chain contains a security control — the
// inbound body cap — whose presence is invisible to any test that exercises the mux
// directly, and standing up a full container just to prove a request is bounded is not
// something a unit test can do. Extracting it lets a test drive the REAL chain.
//
// Order, innermost (applied first) to outermost (applied last):
//
//   - MaxBodyBytesPerRoute wraps the mux directly. The Goa decoders live behind the mux and
//     are exactly what would otherwise buffer an unbounded body, so the
//     cap has to be inside every other wrapper but outside the mux. The cap is per route:
//     constants.MaxRequestBodyBytes for the creative-asset upload, and the far smaller
//     constants.MaxNonUploadRequestBodyBytes for every other route (#177), since those are
//     decoded pre-auth with no admission control and never legitimately carry a large body.
//   - UploadAdmission sits immediately OUTSIDE MaxBodyBytesPerRoute, and that order is the point.
//     MaxBodyBytesPerRoute bounds ONE body; admission bounds how many may be in flight at once. It
//     has to run before the body is read at all, because Goa's generated handler decodes the
//     request before the endpoint authenticates it — so the permit must be taken while the
//     pre-auth allocation is still ahead of us, not after the decoder has already made it.
//     Being outermost would otherwise invert the two refusals a caller can get, so admission
//     is handed MaxRequestBodyBytes and answers 413 for an already-over-cap DECLARED size
//     before seeking a permit: that verdict is permanent and knowable from the headers, and
//     shedding it with a retryable 503 because the budget was busy told the caller to retry
//     something that can never succeed. Undeclared/chunked bodies are unaffected and still
//     reach MaxBodyBytesPerRoute's reader arm, which is the only place their size becomes known.
//   - RequestID and, when enabled, debug/OTel sit OUTSIDE it, so a request refused with
//     413 still carries a request id and is still traced — an operator investigating a
//     rejection needs it correlated like any other response.
//   - The inflight tracker is OUTERMOST, so a request is counted from the instant it
//     enters the chain. If it were inner, a handler that has started but not yet reached
//     the inner wrapper would be invisible to Wait, and shutdown could observe zero,
//     close the pool, and let that straggler touch a closing pool.
//
// budget is the per-pod upload memory budget the brief service's DecodeReserver also charges
// (container.UploadBudget, #179). It is REQUIRED: a nil budget panics rather than falling back to
// a private one, because a private budget here silently splits the wire charge from the pixel
// charge again, which compiles, serves and passes every request-level test.
func buildHandler(mux http.Handler, cfg *config.Config, inflight *middleware.InflightTracker, budget *membudget.Budget) http.Handler {
	if budget == nil {
		panic("buildHandler: nil upload memory budget; pass the container's UploadBudget")
	}
	handler := mux
	handler = middleware.MaxBodyBytesPerRoute(constants.MaxRequestBodyBytes, constants.MaxNonUploadRequestBodyBytes)(handler)
	handler = middleware.UploadAdmissionShared(
		budget,
		constants.MaxRequestBodyBytes,
		constants.UploadAdmissionWeightFor,
		constants.UploadAdmissionWait,
	)(handler)
	handler = middleware.RequestIDMiddleware()(handler)
	if cfg.Debug {
		handler = debug.HTTP()(handler)
	}
	handler = otelhttp.NewHandler(handler, "lfx-v2-campaign-service",
		otelhttp.WithFilter(func(r *http.Request) bool { return shouldTrace(r.URL.Path) }),
	)
	handler = inflight.Middleware()(handler)
	return handler
}

// inflightWaiter is the subset of middleware.InflightTracker the shutdown path
// needs: wait (bounded) for in-flight handlers to return.
type inflightWaiter interface {
	Wait(timeout time.Duration) bool
}

func errorHandler(logCtx context.Context) func(context.Context, http.ResponseWriter, error) {
	return func(ctx context.Context, _ http.ResponseWriter, err error) {
		slog.ErrorContext(ctx, "HTTP error occurred", log.ErrKey, err, "outer_context", logCtx)
	}
}

func runServerWithContext(ctx context.Context, srv *http.Server, cont *container.Container, inflight inflightWaiter) error {
	serverErr := make(chan error, 1)

	go func() {
		slog.InfoContext(ctx, "LFX V2 Campaign Service listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		return err
	case <-ctx.Done():
		slog.InfoContext(ctx, "shutdown initiated")
	}

	// Shut down in order, not concurrently: first stop the HTTP server (stops
	// accepting new requests and drains in-flight handlers, so no new dispatch
	// can be Started), THEN close the container (which drains in-flight dispatch
	// and only then closes the DB pool). Running these concurrently risks a
	// just-accepted request Starting a dispatch while the pool is being closed.
	//
	// Each phase gets its OWN bounded deadline rather than sharing one context.
	// A shared context would not bound the total: srv.Shutdown could consume the
	// whole budget draining HTTP handlers, leaving Container.Close's drain+grace
	// (whose orchestrator grace timer is otherwise wall-clock, not ctx-bound) to
	// add its full window on top — pushing the real total past
	// DefaultShutdownTimeout and risking a SIGKILL mid-drain. Budgeting the
	// phases separately makes the total a true sum: httpShutdownTimeout +
	// (dispatchDrainTimeout + CancelGracePeriod) <= DefaultShutdownTimeout, which
	// container.go asserts at init.
	// Shutdown ordering is explicit:
	//   1. graceful srv.Shutdown(httpCtx) — stop accepting, drain handlers.
	//   2. on httpCtx expiry, force srv.Close() — http.Server.Shutdown RETURNS on
	//      ctx expiry even if handlers are STILL running; those stragglers could
	//      then touch the DB pool while container/pool close runs (and pgxpool.Close
	//      itself can block on a connection a handler still holds). Close() forcibly
	//      terminates all connections so no handler is still using the pool when it
	//      closes. Force-close only after a timeout — on a clean Shutdown there are
	//      no lingering connections and Close() is a harmless no-op.
	//   3. wait (bounded) for any in-flight handler goroutine to actually RETURN.
	//      srv.Close() terminates connections but does NOT wait for the handler
	//      goroutines themselves, so a straggler could still be executing (and
	//      touching the pool) after Close returns. The inflight tracker lets us
	//      wait for those goroutines to finish before closing the pool; the wait
	//      is bounded by whatever remains of the HTTP-shutdown budget so a hung
	//      handler can never wedge shutdown past its window.
	//   4. THEN cont.Close(closeCtx) — drain in-flight dispatch, then close the pool.
	// A residual remains only if a handler outlasts the bounded wait; that window
	// is tracked under LFXV2-2665.
	// Reserve HandlerDrainTimeout for the post-force-close inflight wait (step 3),
	// so the graceful Shutdown gets the rest of the HTTP budget. This guarantees
	// the inflight wait has a real budget even when Shutdown times out (which would
	// otherwise exhaust the whole HTTP context).
	shutdownWait := container.HTTPShutdownTimeout - container.HandlerDrainTimeout
	if shutdownWait <= 0 {
		// HandlerDrainTimeout must leave room within the overall shutdown budget;
		// if misconfigured so it doesn't, fall back to the full budget rather than
		// a zero/negative deadline that would force-close immediately.
		shutdownWait = container.HTTPShutdownTimeout
	}
	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), shutdownWait)
	defer cancelHTTP()
	if err := srv.Shutdown(httpCtx); err != nil {
		slog.ErrorContext(ctx, "HTTP server shutdown error; force-closing lingering connections", log.ErrKey, err)
		// Shutdown's ctx expired with handlers still running (or it otherwise
		// failed). Force-close so no straggler can touch the pool as it closes.
		if cerr := srv.Close(); cerr != nil {
			slog.ErrorContext(ctx, "HTTP server force-close error", log.ErrKey, cerr)
		}
	}
	// Wait for in-flight handler goroutines to return before closing the pool. On a
	// clean Shutdown they are already drained and this returns immediately; on the
	// force-close path it waits up to the DEDICATED HandlerDrainTimeout (NOT the
	// HTTP context's remaining time — that is exhausted precisely when Shutdown
	// timed out and a straggler is running, which would make the wait a no-op).
	if inflight != nil {
		if !inflight.Wait(container.HandlerDrainTimeout) {
			slog.ErrorContext(ctx, "in-flight HTTP handlers did not return before pool close; a straggler may touch the pool (LFXV2-2665)")
		}
	}
	closeCtx, cancelClose := context.WithTimeout(context.Background(), container.ContainerCloseTimeout)
	defer cancelClose()
	if err := cont.Close(closeCtx); err != nil {
		slog.ErrorContext(ctx, "container close error", log.ErrKey, err)
	}
	return nil
}

// untracedPaths are the endpoints excluded from tracing. Each is polled on a fixed
// machine cadence forever — the kubelet's probes and the Prometheus collector's
// scrape — so tracing them mints a steady stream of spans that describe no
// user-visible work and bury the request traces someone is actually reading.
var untracedPaths = map[string]struct{}{
	"/healthz": {},
	"/livez":   {},
	"/readyz":  {},
	"/metrics": {},
}

// shouldTrace reports whether a request path should produce a span.
func shouldTrace(path string) bool {
	_, skip := untracedPaths[path]
	return !skip
}

// gateRedditAudienceCreate answers the Reddit retargeting audience create with the service's typed
// "not supported" 400 (service.RedditAudienceCreateDisabledError) while
// REDDIT_AUDIENCE_CREATE_ENABLED is off, BEFORE next decodes the body, so a disabled deployment
// gives that answer whatever the body holds. The flag is read per request, like the service's own
// gate, which stays in place for every caller that does not come through this handler. encodeErr
// is the route's generated error encoder, so the generated client decodes the answer as the
// route's BadRequestError.
func gateRedditAudienceCreate(encodeErr func(context.Context, http.ResponseWriter, error) error, next http.Handler) http.Handler {
	return gateCreateRoute(service.RedditAudienceCreateEnabled, service.RedditAudienceCreateDisabledError, encodeErr, next)
}

// refuseMalformedAccountQuery refuses, as the route's typed 400, a query string with an invalid
// escape and an explicitly empty account_id, either of which the generated decoder reads as an
// omitted account_id and so resolves to the default account. refuseMalformedQuery stays outermost.
func refuseMalformedAccountQuery(encodeErr func(context.Context, http.ResponseWriter, error) error, next http.Handler) http.Handler {
	h := refuseEmptyQueryParamsTyped([]string{"account_id"},
		func(name string) error {
			return &connsvc.BadRequestError{Code: "400", Message: emptyQueryParamMessage(name)}
		}, encodeErr, next)
	return refuseMalformedQuery(&connsvc.BadRequestError{Code: "400", Message: malformedQueryMessage}, encodeErr, h)
}

// gateCreateRoute answers a flag-gated create route with disabled() through the route's generated
// error encoder while enabled() is false, BEFORE next decodes the body, so a disabled deployment
// gives the same answer whatever the body holds. enabled is read per request.
func gateCreateRoute(enabled func() bool, disabled func() error, encodeErr func(context.Context, http.ResponseWriter, error) error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !enabled() {
			// The status line is already written if encoding fails; nothing more can be sent.
			_ = encodeErr(r.Context(), w, disabled())
			return
		}
		next.ServeHTTP(w, r)
	})
}
