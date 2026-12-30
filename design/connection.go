// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package design — connection endpoints.
//
// Connections are strongly typed per provider and singleton per project: a
// project holds at most one connection of any given provider, addressed as
// /projects/{projectId}/connection-{provider} (no service id in the path, no
// List endpoint — the provider name is the identity within the project). See
// docs/api-catalog.md and docs/channel-connections-schema.md.
//
// All seven providers are defined here: the six PAID ad platforms (google-ads,
// linkedin-ads, meta-ads, reddit-ads, twitter-ads, microsoft-ads) plus hubspot,
// the EMAIL channel — see model.ChannelKind for why that distinction matters
// (email has no budget and no run state to pause). Each shares the six
// endpoint shapes via connectionMethods and carries its own strongly-typed
// credential/config/result. This file defines the API contract only; the stub
// service implementation lives in internal/service/connection.go, and
// persistence/encryption land in LFXV2-2555/2556.
package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
	"goa.design/goa/v3/eval"
)

// JWTAuth is the JWT security scheme. Tokens are issued by Heimdall at the
// gateway (audience = this service) and verified in-app against Heimdall's JWKS:
// signature, issuer, audience and expiry, plus a non-empty principal claim. The
// gateway checks the same token, so this is not the happy path working twice — the
// gateway's guarantee stops at the cluster boundary, and these claims become the
// created_by / updated_by of records that say who authorized paid ad spend. See
// internal/infrastructure/auth. Authorization on the campaign_manager relation (global_marketing_ops
// for the Google conversion-action list) is still enforced at the gateway, not here.
var JWTAuth = JWTSecurity("jwt", func() {
	Description("JWT issued by Heimdall; audience is this service.")
})

// monitorDaysMin and monitorDaysMax are the account-monitor `days` attribute's
// inclusive bound, shared by all five provider monitor methods so the pair can't
// drift between them. This file defines the API contract only (see the package
// doc) and deliberately does not import internal/domain's mirrored
// MonitorDaysMin/MonitorDaysMax — internal/apivalidation/monitor_account_id_drift_test.go
// drives the generated decoders from those runtime constants to catch the two
// copies drifting apart instead.
const (
	monitorDaysMin = 7
	monitorDaysMax = 90
)

// ─── Shared attribute helpers ───

// monitorScopeAttr declares the account monitors' opt-in `scope` (#672). Absent, the read is
// project-scoped as before (lfx-self-serve-ops#897). "account" asks for every campaign on the
// account, whoever created it, and is admitted for any campaign_manager of the project (#748;
// global_marketing_ops only before that) while ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED is on. Since #751 the
// account read returns only the campaigns enabled now, served in the window or not. Declared on the five
// shared-tenancy monitors; Microsoft declares microsoftMonitorScopeAttr.
func monitorScopeAttr() {
	Attribute("scope", String, "Optional (#672). Omitted, only this project's own recorded campaigns are returned. "+
		"\"account\" returns every ENABLED campaign on the account (#751: ACTIVE on LinkedIn, Meta, Reddit and X; "+
		"ENABLED on Google Ads), whether or not it served in the window, whoever created it, and no paused one "+
		"(on Google Ads, except the operator's "+
		"\"zz\" scratch campaigns, which its rules hide on every read), each row naming the project it is "+
		"recorded for (recorded_project_id, absent when it was not created or adopted through this service). "+
		"Admitted for any campaign manager of the project (#748) while "+
		"ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED is on (400 otherwise). Where account_id is optional "+
		"(Google Ads, LinkedIn) and omitted, the account is still the one this project's campaigns were created "+
		"under, so a project with none recorded gets an empty monitor; name account_id to read another.", func() {
		Enum("account")
		Example("account")
	})
}

// microsoftMonitorScopeAttr is monitorScopeAttr for Microsoft Advertising (#751), whose monitor is
// account-wide without it: omitted, the read is unchanged (every live campaign, paused ones included);
// "account" is the Monitor and Optimize view of the account, its Active campaigns only, labeled, behind
// the same ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED gate as the other platforms.
func microsoftMonitorScopeAttr() {
	Attribute("scope", String, "Optional (#751). Omitted, every live campaign the project's connection reaches on "+
		"the account is returned, paused ones included. \"account\" returns only the Active campaigns on the "+
		"account, whether or not they served in the window, whoever created them (no Paused, BudgetPaused, "+
		"BudgetAndManualPaused or Suspended one), each row naming the project it is recorded for "+
		"(recorded_project_id, absent when it was not created or adopted through this service). Admitted for "+
		"any campaign manager of the project while ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED is on (400 otherwise).", func() {
		Enum("account")
		Example("account")
	})
}

// bearerToken declares the JWT bearer token attribute on a payload.
func bearerToken() {
	Token("bearer_token", String, func() {
		Description("JWT token issued by Heimdall")
		Example("eyJhbGci...")
	})
}

// projectIDAttr declares the project path parameter (UUID-or-slug) for the
// read/update/delete routes, which stay permissive (migration 000003 preserved
// historical UUID-keyed rows).
func projectIDAttr() {
	Attribute("project_id", String, "Project UUID or slug that scopes the connection", func() {
		Example("cncf")
	})
}

// projectSlugAttr declares project_id constrained to a CANONICAL SLUG (not a UUID) for
// the campaign-naming CREATE routes only (create-brief, create-campaigns). project_id is
// stamped into the campaign-name attribution key and is the exact-match key for the
// connection lookup at dispatch, so a UUID there breaks the slug-based join. The Pattern
// requires single internal hyphens (no `foo--bar`) and MaxLength(35) rejects a canonical
// 36-char UUID (RE2 has no negative lookahead, so the length bound is the reliable UUID
// discriminator). Declaring the Pattern/MaxLength here makes Goa BOTH publish the
// constraint in the OpenAPI contract AND generate the request-decoder validation for
// the create routes; the handlers additionally guard with validateProjectSlug /
// projectSlugProblem so direct/non-HTTP callers get the same rejection.
func projectSlugAttr() {
	Attribute("project_id", String, "Canonical LFX project slug (NOT a UUID) that scopes the resource", func() {
		Example("cncf")
		Pattern(`^[a-z0-9]+(-[a-z0-9]+)*$`)
		MaxLength(35)
	})
}

// ifMatchAttr declares the If-Match conditional-request header attribute.
func ifMatchAttr() {
	Attribute("if_match", String, "If-Match header carrying the current ETag/version", func() {
		Example("3")
	})
}

// ─── Standard error types ───
//
// Each carries both code and message, matching the service-level
// ServiceUnavailableError in design/design.go so the API's error schemas are
// consistent across the OpenAPI document.

func errorAttrs(codeExample, msgExample string) {
	Attribute("code", String, "HTTP status code", func() { Example(codeExample) })
	Attribute("message", String, "Error message", func() { Example(msgExample) })
	Required("code", "message")
}

var BadRequestError = Type("bad-request-error", func() {
	errorAttrs("400", "The request was invalid.")
})

// PayloadTooLargeError is the 413 body for a request whose payload exceeded its route's cap
// (constants.MaxRequestBodyBytes for the creative-asset upload,
// constants.MaxNonUploadRequestBodyBytes for every other route) and was refused by
// middleware.MaxBodyBytesPerRoute before (or part-way through) being read.
//
// It is declared here even though no HANDLER ever returns it: the 413 is produced by
// middleware that sits outside the mux, so it never passes through a Goa encoder. What
// the declaration buys is the CLIENT half of the contract. Without it the generated
// client has no decode case for 413 and reports an ordinary oversized upload as
// ErrInvalidResponse — an unknown-status failure rather than the actionable "your
// payload is too large" — and the OpenAPI documents omit the behaviour entirely, so a
// consumer generating from the spec cannot know the endpoint can answer it.
//
// A SEPARATE type from BadRequestError for the reason given on UnauthorizedError: Goa
// keys a method's error encoder on the error NAME, so one type mapped to two statuses
// cannot be told apart on the wire.
var PayloadTooLargeError = Type("payload-too-large-error", func() {
	errorAttrs("413", "The request payload was too large.")
})

// UnauthorizedError is the 401 body for a token JWTAuth refused: absent, expired,
// wrongly signed, or accepted by the verifier without naming a principal.
//
// It is a SEPARATE type from BadRequestError rather than the same type mapped to a
// second status, because Goa keys a method's error encoder on the error NAME: one type
// under two names would still need two `Error(...)` declarations, and one name cannot
// carry two statuses. The two are also genuinely different answers — 400 says the
// request was malformed and must not be retried unchanged; 401 says the request was
// well-formed and the credential is what needs replacing, which is a retry after a
// refresh. A client cannot derive that split from a status it shares with payload
// validation, which is the whole reason for this type (RFC 9110 §15.5.2).
//
// `www_authenticate` is an ATTRIBUTE, not a constant emitted by the framework: Goa's
// Response-level Header() maps an attribute of the error type onto a response header,
// and has no form that writes a fixed string. Making it a field of the error is what
// gets `WWW-Authenticate: Bearer` onto the wire at all. `Required` states that the
// challenge is part of the contract — RFC 9110 §15.5.2 makes it mandatory on a 401 —
// but it is a DESIGN-TIME declaration, not a runtime guarantee on the response path:
// the generated field is a plain `string`, and the server encoder writes whatever it
// holds, so service code constructing this error with an empty value still emits a bare
// 401. What `Required` buys is the generated CLIENT decoder, which rejects a 401 whose
// `Www-Authenticate` header is empty (`goa.MissingFieldError`), plus the openapi
// contract. Populating the field is the handlers' job — every one of them fills it from
// the shared `bearerChallenge` constant, and
// TestEveryConnectionUnauthorizedEncoderSetsTheChallenge is what keeps that true.
//
// The message stays as opaque as the 400 it replaces. The status distinguishes "your
// credential is the problem" from "your payload is the problem"; it deliberately does
// NOT distinguish expired from wrongly-signed from unattributed, because that only
// tells an attacker which part to fix next. See internal/service/auth.go's
// `authenticate` and TestAuthenticate_RejectionMessagesAreOpaque.
var UnauthorizedError = Type("unauthorized-error", func() {
	errorAttrs("401", "Unauthorized.")
	Attribute("www_authenticate", String, "Authentication challenge (RFC 9110 §15.5.2)", func() {
		Example("Bearer")
	})
	Required("www_authenticate")
})

var NotFoundError = Type("not-found-error", func() {
	errorAttrs("404", "The connection was not found.")
})

// ConflictError carries an OPTIONAL reason on top of the standard code/message pair.
//
// Several endpoints return 409 for genuinely different situations that call for
// different client behaviour — retry after a refresh, wait and poll, or stop and
// surface the collision. Distinguishing them by the message text means a client
// pattern-matches English prose that this repo edits freely for operator clarity, so
// the first reworded message silently breaks it. `reason` is the part that is promised
// not to change.
//
// It is deliberately NOT Required, because ConflictError is shared by every endpoint in
// the API and the slugs are being introduced group by group rather than all at once.
// Today only the audiences group populates it: `mapAudienceErr` sets a reason on all
// FOUR of its 409s, which is where the need was sharpest — they carry OPPOSITE remedies.
// `audience_provenance_immutable` is the fourth (LFXV2-3040): the audience records the
// portal its lists were built in, so its platform list ids can no longer be patched and
// the remedy is a REBUILD — the opposite of `stale_approval`'s refresh-and-retry and of
// `audience_build_in_flight`'s wait-and-poll. Leaving it unset would have made a client
// parse prose for exactly the distinction this field exists to carry. The briefs group also distinguishes many conflicts, but does so in message
// prose only and sets a reason on exactly two of them so far -- create-campaigns' refusal of
// an A/B test on an email set to send by recipients' time zones
// (`ab_test_unsupported_send_type`), which needed a discriminator because the caller's front
// end must show that one refusal as an actionable message while it deliberately shows no
// upstream text for any other rejection -- and toggle-campaign-status's refusal to RESUME an
// adopted campaign (`campaign_adopted`), which shares its ErrCampaignNotProvisioned cause with
// the general "not fully provisioned" 409 but has the opposite remedy (resume it in the ad
// platform's own UI, not finish or recreate it). The rest are a gap to close, not the intended end
// state. Until it is closed a client must treat an absent reason as "unspecified conflict"
// and fall back to the message, which is what the message already says. Making the field
// Required now would force a slug onto every 409 in one change and invent a taxonomy
// nobody has agreed to maintain.
//
// The example on `reason` is chosen to AGREE with the message example already on the type.
// ConflictError is the 409 body for every endpoint in the API, so the object-level example
// Goa publishes is ONE instance standing in for twenty-nine different conflicts — which is
// what makes the choice awkward, and why omitting it is not the safe option it looks like.
//
// Leaving `Example` off does not produce an example-free schema. Goa fills the gap from the
// Enum, and it picks the first member: `audience_build_in_flight`, which the generated
// contract then pairs with "A connection for this provider already exists". That publishes a
// mapping between two unrelated endpoints, which is worse than a value belonging to one of
// them. `already_exists` is the reason that actually accompanies this message, so the
// published instance is at least internally true.
//
// The Enum is what publishes the full vocabulary, and that — not the example — is the part
// clients are entitled to rely on.
var ConflictError = Type("conflict-error", func() {
	errorAttrs("409", "A connection for this provider already exists on the project.")
	Attribute("reason", String, "Stable machine-readable discriminator, present only where an endpoint returns more than one kind of conflict. Absent means unspecified.", func() {
		// Every value `conflictReason` is called with in internal/service must appear here.
		// The enum is not documentation: the GENERATED CLIENT decoder validates the response
		// body against it (InvalidEnumValueError), so a reason the server emits and this list
		// omits is not an undocumented value — it is a 409 no generated client can read.
		Enum("stale_approval", "audience_build_in_flight", "already_exists", "audience_provenance_immutable", "ab_test_unsupported_send_type", "campaign_adopted", "campaign_dispatch_in_flight", "creative_asset_quota_exceeded", "creative_asset_in_use", "creative_asset_reference_missing")
		Example("already_exists")
	})
})

// AccountMonitorConflictError is the 409 body of monitor-twitter-ads-account, the one endpoint
// that refuses an account as it stands (and, like the other shared-tenancy monitors, a project
// scope that does not fit the account). It has its OWN type rather than reusing ConflictError
// because ConflictError's published example is a connection collision (`already_exists`, "A
// connection for this provider already exists") — reusing it advertised, in the generated
// contract, a response this method can never return. Here the example is one of the method's
// real refusals, and `reason` is REQUIRED with exactly those values: every 409 this method
// answers sets one, so a client never has to fall back to the message.
var AccountMonitorConflictError = Type("account-monitor-conflict-error", func() {
	errorAttrs("409", "the account has more campaigns active in the window than the account monitor can report on (at most 200 campaigns active in the window for x/twitter ads, counted across every project on the shared account)")
	Attribute("reason", String, "Why the account cannot be monitored as it stands: account_too_many_active_campaigns (more campaigns active in the window than one report covers, counted across every project on the shared account, not only this project's campaigns), account_timezone_unsupported (the account's timezone does not start its days on a whole UTC hour), campaign_account_mismatch (a campaign recorded for this project was created under a different account, or does not record which) or campaign_scope_invalid (a campaign recorded for this project has an id the platform cannot read).", func() {
		Enum("account_too_many_active_campaigns", "account_timezone_unsupported", "campaign_account_mismatch", "campaign_scope_invalid")
		Example("account_too_many_active_campaigns")
	})
	Required("reason")
})

// AccountMonitorScopeConflictError is the 409 body of monitor-google-ads-account,
// monitor-linkedin-ads-account, monitor-meta-ads-account and monitor-reddit-ads-account: the project's recorded campaigns do not
// all fit the monitored account. It has its own type for the reason AccountMonitorConflictError
// does — ConflictError's published example is a connection collision these methods can never
// return — and is not AccountMonitorConflictError itself, whose example and two of whose reasons
// are X's account-state refusals, which these four never answer. `reason` is REQUIRED with
// exactly the values these methods emit: classifyMonitorError sets one on every 409 they return.
var AccountMonitorScopeConflictError = Type("account-monitor-scope-conflict-error", func() {
	errorAttrs("409", "some of this project's campaigns were created under a different ad account than the one being monitored — monitor the account that owns them, or re-dispatch or reconcile those campaigns onto this one, to monitor this account")
	Attribute("reason", String, "Why the project's recorded campaigns cannot be read under the monitored account: campaign_account_mismatch (a campaign recorded for this project was created under a different account, or does not record which) or campaign_scope_invalid (a campaign recorded for this project has an id the platform cannot read).", func() {
		Enum("campaign_account_mismatch", "campaign_scope_invalid")
		Example("campaign_account_mismatch")
	})
	Required("reason")
})

// ForbiddenError is the 403 body of create-campaigns when the request carries an input that
// only the LF marketing team may send. The gateway admits every campaign_manager to the route,
// and campaign_manager includes foundation executive directors, so the service checks the
// narrower global_marketing_ops relation itself for the inputs that name resources on a
// Google Ads account shared across foundations.
//
// The message example is the exact sentence the service returns for a request whose only gated
// input is demandGenAudience (internal/service marketingOpsForbiddenMessage, which lists every
// gated field the request set); design does not import internal, so it is copied, and
// TestForbiddenErrorExampleMatchesService pins the two together.
var ForbiddenError = Type("forbidden-error", func() {
	errorAttrs("403", "googleAdsConfig inputs that name a resource on the shared Google Ads account "+
		"require the global_marketing_ops role on this project: demandGenAudience")
})

var PreconditionFailedError = Type("precondition-failed-error", func() {
	errorAttrs("412", "The supplied ETag does not match the current version.")
})

var PreconditionRequiredError = Type("precondition-required-error", func() {
	errorAttrs("428", "An If-Match header is required.")
})

var InternalServerError = Type("internal-server-error", func() {
	errorAttrs("500", "An internal server error occurred.")
})

var ConnServiceUnavailableError = Type("conn-service-unavailable-error", func() {
	errorAttrs("503", "The service is unavailable.")
})

// TestResult is the outcome of verifying a connection against the provider.
//
// `ok` answers "did this connection pass its provider's check", which is broader than "did
// the credential authenticate" and deliberately so (LFXV2-2665). An authenticated credential
// still fails the test when the connection names no ad account, names one the platform
// cannot reach as configured, or names one that cannot host a campaign — a Google Ads
// manager account, or an account Google reports as not enabled. Those verdicts say in
// `message` that the credential authenticated, precisely so an account-selection failure is
// not read as a reason to rotate a working credential.
//
// It is NOT a claim that the account is usable in every sense, and the description must not
// be widened to say so: how deep the account check goes is the provider's to decide, and the
// providers differ. Google Ads reads the account's own manager and status fields; Microsoft
// and Meta test membership in an enumeration and deliberately accept accounts their platform
// reports as suspended, paused or draft, because those are recoverable states an operator
// fixes in the platform's UI rather than by re-saving a connection this service stored
// correctly. Reddit goes one step further than membership in the other direction and fails a
// connection naming no conversion pixel, because Reddit refuses every campaign create without
// one. A client that needs lifecycle state must read the account resource, not this flag.
//
// `ok` is FALSE for an INCONCLUSIVE check — a rate limit, a 5xx, a transport failure — because
// this field reports a CONJUNCTION (the credential authenticated AND the account passed the
// provider's check), and an incomplete check establishes neither half as a whole. It is
// deliberately not justified as "the credential did not authenticate": several providers are
// probed on two legs, a token refresh and then an account read, and a refresh that SUCCEEDED
// before the account read timed out did authenticate the credential. What failed is the
// conjunction, which is the thing this field names. Answering true here widened the field's
// definition to fit the behaviour instead of the reverse, and handed a client that reads `ok`
// alone — which this declaration entitles it to do — a green check for a connection nothing
// verified, followed by a failure at campaign creation.
//
// `message` still separates the two cases, and the distinction is the operator's whole
// instruction: an unreachable platform says nothing about the stored credential and warrants a
// retry, whereas a confirmed failure names what the provider refused and warrants a repair. A
// client that treats an inconclusive result as "do not rely on this connection yet" behaves
// correctly; one that treats it as "re-authorize" has been told otherwise in the same string.
var TestResult = Type("connection-test-result", func() {
	Attribute("ok", Boolean, "Whether the connection passed its provider's verification: the credential authenticated AND the configured account passed that provider's own check. How deep that account check goes is provider-specific — it is not a guarantee of account lifecycle state, and for HubSpot there is no configured account to check, so the token's own portal is the whole of it. False when the check could not be completed against the provider, because an incomplete check establishes neither half of that conjunction — read message to tell that case apart from a confirmed failure")
	Attribute("message", String, "Human-readable detail")
	Required("ok")
})

// commonConnectionAttrs declares the response fields every provider connection
// shares. Per-provider result types call this and then add provider-specific
// config fields.
func commonConnectionAttrs() {
	Attribute("id", String, "Service-generated connection UUID (not used in paths)")
	Attribute("project_id", String, "Owning project")
	Attribute("label", String, "Optional friendly name")
	Attribute("account_id", String, "Provider account identifier")
	Attribute("has_credentials", Boolean, "Whether an encrypted credential is stored")
	Attribute("status", String, "Connection status", func() {
		Enum("active", "inactive", "error", "deleted")
	})
	Attribute("version", Int64, "Optimistic-concurrency version")
	Attribute("etag", String, "ETag header value (mirrors version)")
}

// commonConnectionRequired lists the always-required response fields. etag is
// required so implementations cannot accidentally omit it (FR-004/FR-005).
func commonConnectionRequired() {
	Required("id", "project_id", "account_id", "has_credentials", "status", "version", "etag")
}

// authErrors declares the two errors a SECURED method must carry regardless of whether
// it accepts a body, and connectionAuthErrorResponses maps them.
//
// They exist as a pair for the same reason commonBriefErrors/briefErrorResponses do: a
// declared error with no Response mapping encodes exactly like an undeclared one — a 500
// — so the two are only correct if neither can be called without the other. The
// connections service declares its errors inline per method rather than through one
// `commonConnectionErrors`, because the eleven methods genuinely differ past this point
// (create has Conflict, update has the two precondition errors, the reads have NotFound).
// What they do NOT differ in is the security scheme, so the auth pair is factored out
// and the rest stays inline.
//
// Unauthorized is what JWTAuth returns now; BadRequest remains for payload and
// path-parameter validation, which the bodyless reads still reach through the generated
// decoder (create-* constrains project_id to a slug Pattern). See the type comments on
// UnauthorizedError and the note in commonBriefErrors.
func authErrors() {
	Error("BadRequest", BadRequestError, "Bad request")
	Error("Unauthorized", UnauthorizedError, "Unauthorized")
	// Declared on every method, not only the body-bearing ones: MaxBodyBytesPerRoute is global
	// middleware, so any route can answer 413 if a caller sends an oversized body to it.
	Error("PayloadTooLarge", PayloadTooLargeError, "Payload too large")
}

// connectionAuthErrorResponses maps the pair authErrors declares. The Header call maps
// the error type's www_authenticate attribute onto the WWW-Authenticate response header;
// without it the challenge would serialize into the JSON body instead (RFC 9110 §15.5.2).
func connectionAuthErrorResponses() {
	Response("BadRequest", StatusBadRequest)
	Response("Unauthorized", StatusUnauthorized, func() {
		Header("www_authenticate:WWW-Authenticate")
	})
	Response("PayloadTooLarge", StatusRequestEntityTooLarge)
}

// ─── Per-provider method helper ───

// connectionMethods emits the six singleton endpoints for one provider under
// /projects/{projectId}/connection-{key}. It is called once per provider with
// that provider's typed config, credentials, and result types, so the six
// endpoints stay identical in shape while payloads stay strongly typed.
//
// title is a human-readable provider name used in descriptions (e.g. "Google
// Ads"). Goa derives the generated method names from the method keys
// (create-{key} → CreateGoogleAds, etc.), so no explicit suffix is needed.
// testMethodDescription is the one method description that cannot be written once for all
// seven providers, because one of them verifies something different.
//
// Six check a credential AND the account this connection names: that conjunction is what a
// green result asserts, and describing them as credential-only understates every one of them
// to an operator reading the API reference. HubSpot checks no account, and not by omission —
// `docs/api-catalog.md` records why: `portal_id` is not an account, nothing routes on it (its
// only readers build app.hubspot.com deep links for assets that already exist), and the portal
// a campaign lands in is the token's own. A mismatch there is logged as a warning and is
// deliberately not part of the verdict.
//
// So HubSpot gets its own sentence rather than the shared one. The description is published in
// gen/** and both embedded OpenAPI copies, where a promise the dispatcher does not keep is not
// a wording preference: it tells an integrator that a green HubSpot test cleared an identifier
// nothing ever looked at.
func testMethodDescription(key, title string) string {
	if key == hubSpotKey {
		return "Verify the stored " + title + " private-app token against the provider. " +
			"No configured account is checked: the portal is the token's own."
	}
	return "Verify the stored " + title + " credential and the configured account against the provider."
}

// hubSpotKey is the provider key testMethodDescription singles out, named rather than spelled
// inline so the exception is greppable from the call site that creates it.
const hubSpotKey = "hubspot"

func connectionMethods(key, title string, config, creds, result eval.Expression) {
	Method("create-"+key, func() {
		Description("Create the project's " + title + " connection (singleton; 409 if one already exists).")
		Payload(func() {
			bearerToken()
			// A connection is created keyed by project_id, which is later the EXACT-MATCH
			// key for the dispatch lookup (ConnectionRepo.Get). brief/campaign create
			// already require a canonical slug, so a UUID-keyed connection could never be
			// joined to a dispatched campaign — constrain create to a slug too. get/update/
			// delete/set-credential/test stay permissive (projectIDAttr) for historical
			// UUID-keyed rows (migration 000003). The generated decoder validates the
			// pattern; the service additionally guards via validateConnectionProjectSlug.
			projectSlugAttr()
			Attribute("config", config)
			Attribute("credentials", creds)
			Required("project_id", "config", "credentials")
		})
		Result(result)
		// BadRequest on THIS method also covers payload validation, but that is not why
		// every method below declares the auth pair too. JWTAuth returns
		// *conn.UnauthorizedError when a token is refused, and Goa generates the error
		// encoder from THIS list: a method that omits Unauthorized has no case for it, so
		// the typed 401 falls through to the generic encoder and reaches the caller as a
		// 500 — undocumented in OpenAPI, and telling a client with an expired credential
		// to treat it as a server fault. The declaration is what makes JWTAuth's mapping
		// real, so authErrors() is required on every method carrying bearerToken(),
		// payload or no payload.
		authErrors()
		Error("Conflict", ConflictError, "A connection already exists for this provider on the project")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/connection-" + key)
			Header("bearer_token:Authorization")
			Response(StatusCreated, func() {
				Header("etag:ETag")
			})
			connectionAuthErrorResponses()
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("get-"+key, func() {
		Description("Get the project's " + title + " connection (credentials redacted; returns ETag).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(result)
		// The auth pair is declared on EVERY secured method, including the reads and the
		// delete, because JWTAuth can refuse a token — and a refusal it cannot encode
		// becomes a 500. See the comment on the create method's copy.
		authErrors()
		Error("NotFound", NotFoundError, "Resource not found")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-" + key)
			Header("bearer_token:Authorization")
			Response(StatusOK, func() {
				Header("etag:ETag")
			})
			connectionAuthErrorResponses()
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("update-"+key, func() {
		Description("Replace the " + title + " connection config (requires If-Match; does not set credentials).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			ifMatchAttr()
			Attribute("config", config)
			// if_match is intentionally NOT Required here: a required header makes
			// Goa's decoder reject a missing value with 400, but FR-005 wants a
			// missing precondition to be 428 Precondition Required. Leaving it
			// optional lets the request reach the service, which returns 428 when
			// the header is empty (and 412 on a version mismatch).
			Required("project_id", "config")
		})
		Result(result)
		authErrors()
		Error("NotFound", NotFoundError, "Resource not found")
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			PUT("/projects/{project_id}/connection-" + key)
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() {
				Header("etag:ETag")
			})
			connectionAuthErrorResponses()
			Response("NotFound", StatusNotFound)
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("delete-"+key, func() {
		Description("Soft-delete the project's " + title + " connection.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		// The auth pair is declared on EVERY secured method, including the reads and the
		// delete, because JWTAuth can refuse a token — and a refusal it cannot encode
		// becomes a 500. See the comment on the create method's copy.
		authErrors()
		Error("NotFound", NotFoundError, "Resource not found")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			DELETE("/projects/{project_id}/connection-" + key)
			Header("bearer_token:Authorization")
			Response(StatusNoContent)
			connectionAuthErrorResponses()
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("test-"+key, func() {
		Description(testMethodDescription(key, title))
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(TestResult)
		// The auth pair is declared on EVERY secured method, including the reads and the
		// delete, because JWTAuth can refuse a token — and a refusal it cannot encode
		// becomes a 500. See the comment on the create method's copy.
		authErrors()
		Error("NotFound", NotFoundError, "Resource not found")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/connection-" + key + "/test")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			connectionAuthErrorResponses()
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("set-credential-"+key, func() {
		Description("Replace the stored (encrypted) " + title + " credential. Separate from update so credential replacement is independently permissioned and audited. Not a rotate — the service does not generate or swap secrets upstream.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("credentials", creds)
			Required("project_id", "credentials")
		})
		authErrors()
		Error("NotFound", NotFoundError, "Resource not found")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/connection-" + key + "/set-credential")
			Header("bearer_token:Authorization")
			Response(StatusNoContent)
			connectionAuthErrorResponses()
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}

// ─── Google Ads ───

var GoogleAdsCredentials = Type("google-ads-credentials", func() {
	Description("Google Ads OAuth credential set. Write-only; never returned.")
	Attribute("refresh_token", String, "OAuth refresh token")
	Attribute("client_id", String, "OAuth client id")
	Attribute("client_secret", String, "OAuth client secret")
	Attribute("developer_token", String, "Google Ads developer token")
	Required("refresh_token", "client_id", "client_secret", "developer_token")
})

// GoogleAdsConnectionConfig is the FIRST provider config where account_id is optional, and
// the reason is specific rather than a general loosening: a caller may only create a
// connection without an account id where there is an account-DISCOVERY endpoint to find out
// what to put there afterwards.
//
// Discovery is a NECESSARY condition, not a sufficient one. The other half is that the
// operations needing an account id must fail with reason=account_not_selected rather than a
// generic error, so that a connection parked mid-bootstrap is DIAGNOSABLE as such rather than
// indistinguishable from a bad credential. Where the operation is synchronous that reason
// reaches the caller; where it is asynchronous it reaches the dispatch-failure log instead,
// which is the Meta case spelled out below. Google Ads had both
// from the start. Meta is the one provider where the halves came apart — it gained discovery
// in LFXV2-3062 and stayed required here until LFXV2-3061 supplied the tagging; see the
// paragraph below MetaAdsConnectionConfig's own godoc. X earned both in LFXV2-3319 and
// Microsoft (whose discovery arrived in LFXV2-3064) was the most recent to be carried across
// both config gates, in issue #181. Of the two that remain required, Reddit HAS both halves
// (discovery since LFXV2-2665) and is held back by sequencing alone, while LinkedIn gained a
// discovery endpoint in LFXV2-3064 and is missing the OTHER half.
// resolveLinkedInCredentials
// does tag domain.ErrAccountNotSelected, but LinkedInDispatcher.Dispatch never calls it — the
// create path resolves inline and answers a missing account id with a bare notCreated, so the
// missing choice is never named. Microsoft, Reddit and X tag it on a path create reaches
// (validateMicrosoftConnection, resolveRedditClient, validateTwitterConnection). Naming the
// halves separately matters because the bar is the conjunction — Reddit becomes eligible
// the day it gains discovery, while LinkedIn needs its create path routed through the resolver.
//
// That is the bootstrap this enables — credentials first, account chosen afterwards:
//
//	POST   /projects/{id}/connection-google-ads          (credentials, no account_id)
//	GET    /projects/{id}/connection-google-ads/accounts (discovery: what can this reach?)
//	PUT    /projects/{id}/connection-google-ads          (set the chosen account_id)
//
// Requiring the id at step one meant the caller had to already know the answer that step two
// exists to produce, which made discovery useful only for RE-POINTING a connection that was
// already complete.
//
// Meta no longer requires it either, as of LFXV2-3061. Both halves the rule below asks for
// are now present: the discovery endpoint arrived with LFXV2-3062, and Meta's Dispatch tags
// an empty account id with domain.ErrAccountNotSelected via requireMetaAccountID
// (internal/dispatch/meta.go), so a connection parked mid-bootstrap is classified rather than
// left an unclassified error. Campaign create remains the only Meta path that needs the id at
// all — the status toggle and the metrics read address the campaign node by id — and it is
// ASYNCHRONOUS, so what a caller who created the row and stopped there meets is the polled job
// result rather than an HTTP status.
//
// That result is a CLASSIFICATION, and the rule below does not ask for more. Since issue #208
// dispatchPlatform reports a dispatcher error as a fixed sentence per class
// (DispatchFailureMessage), so the polled result says the connection cannot be used and carries
// the fixed-vocabulary reason token (account_not_selected) — the same token the dispatch-failure
// log line carries, which is where an operator tells this apart from a bad credential. The requirement the rule states is that a half-configured
// connection is DIAGNOSABLE, not that the API returns a bespoke code for it.
//
// LinkedIn and Reddit keep Required("account_id"), but not for the same reason, and the
// difference is what tells you how far each is from being relaxed. Both have a discovery
// endpoint — the list exists. What blocks each differs, and two independent gates are easy to
// conflate here:
//
//   - THIS Required("account_id") gates the PUBLIC connection APIs. LinkedIn stays required
//     because it lacks the second half — its create path resolves inline and answers a missing
//     account id with a bare notCreated, so the choice is never named (paragraph above).
//     Reddit has both halves and is therefore behaviourally eligible to have it relaxed.
//   - accountDiscoveryProviders (internal/bootstrap/sysacct.go) gates only whether an
//     account-less SYSTEM row is installable by the bootstrap CLI.
//
// BOTH gates are per-provider and must be relaxed TOGETHER to make a provider credentials-first;
// relaxing only one leaves half the flow blocked, which is why X (LFXV2-3319) and Microsoft
// (issue #181) were each carried across both in one change. Both hold both halves — discovery,
// and a Dispatch that resolves through validateTwitterConnection / validateMicrosoftConnection,
// each of which tags ErrAccountNotSelected — so neither appears in the list above. Reddit holds
// both halves too and remains excluded from both gates — that exclusion is a sequencing
// decision, not a missing capability. Relaxing either gate without both halves is what the next
// rule forbids.
//
// Add the requirement back for any credentials-first provider — Google Ads, Meta, X or Microsoft — or drop
// it for another provider, only together with that provider's discovery endpoint AND its
// account_not_selected tagging. Stated as the CLASS rather than a roster: the membership grows,
// and a fixed list is what sends a later edit to treat the newest member as unrelated.
// Discovery capability and credentials-first bootstrap are not the same thing, and shipping
// one without the other hides which half is missing.
//
// A connection in this state stays status=active, and account_id comes back as "". See
// docs/knowledge/code/internal-service.md — "active" says the connection is ENABLED for
// credential-based operations such as discovery (which refuses a non-active connection),
// NOT that the credentials were verified: nothing on the WRITE path verifies them, so an
// active row can hold material the platform will reject. The test-<platform> endpoints above
// do verify, on demand — but nothing runs them for you, so "active" still carries no claim
// about the credential or the account. Readiness to run a campaign is account_id being
// non-empty, and the operations that need it say so with reason=account_not_selected.
var GoogleAdsConnectionConfig = Type("google-ads-connection-config", func() {
	Attribute("label", String, "Optional friendly name", func() { Example("TLF Main") })
	// The pattern states what the RUNTIME already enforces: googleads.customerIDRE is
	// `^[0-9]+$` and the client rejects anything else before a request is built, so a dashed
	// id ("866-674-6580" — the form the Google Ads UI displays), a padded one, or one
	// carrying a control character could be stored on an active connection and could never
	// create a campaign. Declaring it here refuses it as a 4xx at the connection boundary
	// instead of as a dispatch failure later, which is the same trade Meta's account_id and
	// page_id patterns make.
	//
	// The EMPTY string is admitted deliberately, which is why this is not Meta's bare
	// `^[0-9]+$`. account_id is optional on this provider because a credentials-first
	// connection has not chosen an account yet, and "" is that state as the row stores it —
	// a supported lifecycle state the dispatch path names explicitly
	// (reason=account_not_selected), not a malformed id. A pattern that rejected it would
	// make the design STRICTER than the runtime, which is the mirror image of the defect
	// being fixed here.
	Attribute("account_id", String, "Google Ads customer ID (digits only, no dashes). Optional: omit it to create the connection with credentials only, then choose one from GET .../connection-google-ads/accounts and set it with PUT.", func() {
		Example("8666746580")
		Pattern(`^([0-9]+)?$`)
		// The pattern bounds shape but not length; cap the stored size so an arbitrarily
		// long digit string cannot be persisted (real customer ids are 10 digits).
		MaxLength(64)
	})
	// login_customer_id is validated by the same customerIDRE at runtime
	// (googleads.Client.validateLoginCustomerID) and is optional in exactly the same way —
	// absent means "no manager account", and so does "".
	Attribute("login_customer_id", String, "Manager account used for API access (digits only, no dashes)", func() {
		Example("9746983954")
		Pattern(`^([0-9]+)?$`)
		MaxLength(64)
	})
})

var GoogleAdsConnection = Type("google-ads-connection", func() {
	commonConnectionAttrs()
	Attribute("login_customer_id", String, "Manager account used for API access")
	commonConnectionRequired()
})

// AccessibleAccount represents an ad account reachable via the connection's
// stored credential. Returned by account discovery operations.
//
// No Example on `id`, deliberately, and the examples live on the two METHODS instead. The
// type is shared by every provider's discovery method and Goa copies an attribute-level
// example into each one's schema, so a single value cannot be right: Google Ads mints bare
// digits, Meta mints `act_`-prefixed ids, and the Meta method below promises the prefix in its
// own description. Pinning Google's `8666746580` published a Meta example that Meta's own
// connection validation rejects.
//
// Deleting it is not sufficient on its own: Goa fabricates a lorem-ipsum example for any
// attribute that lacks one, so a bare type published `id: Iste et aspernatur delectus.` to both
// providers — no longer a wrong claim about a real format, but still not the documented one.
// Each method therefore carries its own result-level example, which is per-provider without
// splitting the element type the shared handler is built on.
//
// The generated `AccessibleAccount` COMPONENT schema still carries Goa's fabricated example,
// and that is left as it is. Every response that returns the type overrides it with the right
// one, so the fabricated value only survives where no provider is in scope — and there, a
// visibly fake string is the safer artifact: a reader cannot copy it into a connection, whereas
// a plausible `8666746580` in a provider-less context is exactly the wrong claim to publish to
// the Meta half of the callers.
//
// The description on `id` describes the SHAPE of the contract — an opaque, per-provider,
// store-verbatim string — rather than enumerating one member per provider. It listed only
// Google's and Meta's forms while five providers already reused the type, so LinkedIn,
// Microsoft Ads and X/Twitter callers read a description that did not cover their id. An
// enumeration in a shared type goes stale the moment a provider is added and nothing fails when
// it does, because no test can assert prose. The shape statement stays true as providers are
// added; the per-provider FORM belongs in each method's own example, where adding a method
// forces the author to supply one.
var AccessibleAccount = Type("accessible-account", func() {
	Attribute("id", String, "Account identifier in the ad platform's OWN namespace, ready to store as the connection's account_id verbatim. The format is per-provider and is whatever that platform mints — bare digits on Google Ads, LinkedIn and Microsoft Ads; an `act_`-prefixed id on Meta; an alphanumeric handle on X/Twitter; a letters-digits-underscores id such as `t2_gv9wtbfa` on Reddit — so a caller must treat it as an OPAQUE string and must not validate, normalise or re-derive it. Each discovery method's own example shows its provider's form. Storing it unchanged is what matters: the connection validation for each provider accepts only its own format.")
	Attribute("label", String, "Human-readable account name or label")
	Required("id")
})

// MarketingEmail is one row of the HubSpot email picker. NOT an account: a HubSpot connection
// is already scoped to the portal its private-app token authenticates against, so there is
// nothing to choose there. What the caller must choose is which email to CLONE, because
// hubspotConfig.SourceEmailID is required and has no default.
var MarketingEmail = Type("marketing-email", func() {
	Attribute("id", String, "HubSpot marketing-email id, ready to pass as the campaign config's sourceEmailId", func() { Example("112233445566") })
	Attribute("name", String, "Internal email name, as it appears in the HubSpot email list")
	Attribute("subject", String, "Subject line")
	// Returned so a picker can show that a template is still a DRAFT before someone clones
	// it. Deliberately not promising ARCHIVED: HubSpot models archival as a separate
	// `archived` boolean rather than a lifecycle state, and this search does not request
	// archived rows, so they are absent from the result entirely — an absence a `state`
	// value could never express.
	Attribute("state", String, "HubSpot lifecycle state of the email (e.g. DRAFT, PUBLISHED). Archived emails are not returned at all — archival is a separate flag in HubSpot, not a state.")
	// Ordering is already applied server-side (most-recently-updated first). It is returned
	// anyway because two templates routinely share a name, and the date is what tells them
	// apart in a list.
	Attribute("updated_at", String, "Last-modified timestamp (ISO-8601)")
	Required("id")
})

// HubSpotImage is an image the service re-hosted in the connection's HubSpot file manager.
//
// The URL is the point of this type: it is what a later request refers to the image by, as the
// hero image of an email it stages (hubspotConfig.heroImageUrl). It is a PUBLIC address.
var HubSpotImage = Type("hubspot-image", func() {
	Attribute("url", String, "Where HubSpot serves the image from. PUBLIC: anyone holding the address can fetch the file, because an email's recipients must be able to.", func() {
		Example("https://www.linuxfoundation.org/hubfs/email-staging/email-hero-0123456789ab.png")
	})
	Attribute("content_type", String, "The image's type as the BYTES turned out to be, which equals the declared one: a mismatch is refused.", func() {
		Enum("image/png", "image/jpeg", "image/gif")
	})
	Attribute("byte_size", Int, "Size of the hosted file in bytes.", func() { Example(184320) })
	Attribute("width", Int, "Width in pixels, read from the image header.", func() { Example(1200) })
	Attribute("height", Int, "Height in pixels, read from the image header.", func() { Example(628) })
	Required("url", "content_type", "byte_size", "width", "height")
})

// ─── LinkedIn Ads ───

var LinkedInAdsCredentials = Type("linkedin-ads-credentials", func() {
	Description("LinkedIn Ads credential. Write-only; never returned.")
	Attribute("access_token", String, "OAuth access token (LinkedIn: valid 60 days)")
	// Refresh is OPTIONAL, unlike Microsoft's, where refresh_token is Required.
	// LinkedIn issues programmatic refresh tokens only to approved Marketing Developer
	// Platform partners, so a connection may legitimately carry an access token alone —
	// making these Required would reject every non-MDP connection. When all three are
	// present the service renews the access token before expiry instead of failing at
	// dispatch 60 days later; when they are absent it stays bearer-only.
	// The trio is ALL-OR-NONE, enforced in the service layer
	// (validateLinkedInRefreshCredentials) rather than by Goa's Required, which cannot
	// express a conditional group. A partial set would pass CanRefresh()'s gate as
	// false and silently degrade the connection to bearer-only while the operator
	// believed renewal was configured — so it is rejected with a 400 instead.
	Attribute("refresh_token", String, "OAuth refresh token (optional; MDP-approved apps only, valid ~365 days). Must be supplied together with client_id and client_secret.")
	Attribute("client_id", String, "OAuth client id (optional; required together with refresh_token and client_secret)")
	Attribute("client_secret", String, "OAuth client secret (optional; required together with refresh_token and client_id)")
	Required("access_token")
})

// keepOnUpdate is appended to the description of every OPTIONAL provider-config attribute
// whose omission on PUT is refused (issue #300), so the rule reaches the generated OpenAPI
// rather than living only in Go comments. PUT stays a full replace for every field a caller
// sends; what is refused is clearing a stored value by leaving the key out. Google Ads'
// login_customer_id does not carry it: that provider has not opted in to the guard.
const keepOnUpdate = ` On update (PUT replaces the whole config): omitting this field while the connection has a stored value for it is refused with 400 naming the field. Send the current value to keep it, or send "" to clear it deliberately. JSON null counts as omitted.`

var LinkedInAdsConnectionConfig = Type("linkedin-ads-connection-config", func() {
	Attribute("label", String, "Optional friendly name")
	// Both ids are interpolated into LinkedIn request paths / URNs
	// (adAccounts/<account_id>/..., urn:li:organization:<org_id>), and the client treats
	// them as the bare NUMERIC id — a non-numeric value stored on an active connection
	// would fail every dispatch asynchronously. Validate the numeric shape here so an
	// unusable id is a 4xx at connection creation instead. MaxLength bounds the stored
	// size (real LinkedIn ids are short).
	Attribute("account_id", String, "LinkedIn ad account ID (numeric)", func() {
		Example("538170226")
		Pattern(`^[0-9]+$`)
		MaxLength(64)
	})
	Attribute("org_id", String, "LinkedIn organization ID (the bare NUMERIC id, e.g. 208777 — not the full urn:li:organization: URN)", func() {
		Example("208777")
		Pattern(`^[0-9]+$`)
		MaxLength(64)
	})
	Required("account_id", "org_id")
})

var LinkedInAdsConnection = Type("linkedin-ads-connection", func() {
	commonConnectionAttrs()
	Attribute("org_id", String, "LinkedIn organization ID (the bare NUMERIC id, not the full urn:li:organization: URN)")
	commonConnectionRequired()
})

// ─── Meta Ads ───

var MetaAdsCredentials = Type("meta-ads-credentials", func() {
	Description("Meta Ads credential. Write-only; never returned.")
	Attribute("access_token", String, "Meta access token")
	Attribute("app_secret", String, "Meta app secret")
	Required("access_token", "app_secret")
})

// MetaAdsConnectionConfig is the second provider config where account_id is optional,
// for the same reason as GoogleAdsConnectionConfig above: a caller can create the
// connection with credentials only, defer account selection, and set the chosen id
// afterwards with PUT (discovery via GET .../connection-meta-ads/accounts, added in
// LFXV2-3062 and declared below as list-meta-ads-accounts, same pattern as Google Ads'
// list-google-ads-accounts).
// page_id stays Required — it names a Facebook page the operator already controls,
// not something the token's reachable-account list resolves, so there is nothing for
// discovery to do about it.
//
// A connection in this state stays status=active with account_id "", same caveat as
// Google Ads: "active" means enabled for credential-based operations (discovery), not
// that the credentials were verified. Readiness to CREATE a campaign is account_id being
// non-empty — the dispatch path says so with reason=account_not_selected. Status-toggle
// and metrics-read do NOT require it: both target an existing campaign by platform id and
// never read the connection's account_id, so they keep working on a connection whose
// account was cleared after the campaign was created.
var MetaAdsConnectionConfig = Type("meta-ads-connection-config", func() {
	Attribute("label", String, "Optional friendly name")
	// account_id must be the canonical Meta format act_<digits>: the Meta client
	// rejects anything else before dispatch, so a non-conforming value (e.g. "foo",
	// whitespace, or a bare number) stored on an active connection could never create a
	// campaign. Validating the same Pattern here rejects it as a 4xx at creation.
	Attribute("account_id", String, "Meta ad account ID. Optional: omit it (while still supplying credentials and page_id) to defer account selection, then list the reachable accounts with GET /projects/{project_id}/connection-meta-ads/accounts and set the chosen id with PUT.", func() {
		Example("act_193556282970417")
		Pattern(`^act_[0-9]+$`)
		// The pattern bounds shape but not length; cap the stored size so an arbitrarily
		// long numeric string can't be persisted at the 4xx boundary (real Meta ids are
		// far shorter).
		MaxLength(64)
	})
	// page_id must be a non-empty NUMERIC Facebook page id. Required alone only checks
	// presence — {"page_id":""} would still pass, be stored active, and then always
	// fail dispatch (the Meta client also rejects non-numeric page ids). The digit
	// pattern surfaces both failure modes as a 4xx at connection creation.
	Attribute("page_id", String, "Facebook page ID", func() {
		Example("123456789012345")
		Pattern(`^[0-9]+$`)
		// Bound the stored size (see account_id); real Facebook page ids are far shorter.
		MaxLength(64)
	})
	Attribute("app_id", String, "Meta app ID."+keepOnUpdate)
	// page_id is required at connection time: the Meta dispatcher needs it to attach
	// the promoted-object page, so an active connection without it would always fail
	// dispatch. Requiring it here surfaces the error as a 4xx at connection creation
	// rather than a silent runtime dispatch failure. account_id is deliberately NOT
	// required — see the type comment above.
	Required("page_id")
})

var MetaAdsConnection = Type("meta-ads-connection", func() {
	commonConnectionAttrs()
	Attribute("page_id", String, "Facebook page ID")
	Attribute("app_id", String, "Meta app ID")
	commonConnectionRequired()
})

// ─── Reddit Ads ───

var RedditAdsCredentials = Type("reddit-ads-credentials", func() {
	Description("Reddit Ads OAuth credential. Write-only; never returned.")
	Attribute("client_id", String, "OAuth client id")
	Attribute("client_secret", String, "OAuth client secret")
	Attribute("refresh_token", String, "OAuth refresh token")
	Required("client_id", "client_secret", "refresh_token")
})

var RedditAdsConnectionConfig = Type("reddit-ads-connection-config", func() {
	Attribute("label", String, "Optional friendly name")
	// The pattern is reddit.accountIDRe verbatim. That guard is not cosmetic upstream: the
	// account id is CONCATENATED into every request path ("/ad_accounts/"+accountID+"/..."),
	// so the charset is what stops an id carrying "/" or ".." from addressing a different
	// resource, and the client refuses a non-matching id before sending anything.
	//
	// Required alone only checks that the KEY is present — the generated field is a plain
	// string — so `{"account_id": ""}` passed, was stored on an active connection, and then
	// failed every dispatch. Unlike Google Ads and Meta, Reddit has no credentials-first
	// state for "" to mean: account_id is Required here, so an empty one is a malformed
	// value rather than a deferred selection, and the pattern says so at the 4xx boundary.
	Attribute("account_id", String, "Reddit advertiser ID", func() {
		Example("t2_gv9wtbfa")
		Pattern(`^[A-Za-z0-9_]+$`)
		// The pattern bounds charset but not length; cap the stored size, as every other
		// provider's id does (real advertiser ids are far shorter).
		MaxLength(64)
	})
	// Reddit requires a conversion pixel on EVERY campaign create -- including Traffic and
	// Awareness, not only Conversions as the API docs describe (observed against the live LF
	// account, 2026-08-13). It identifies the advertiser's pixel, which is one per ad account,
	// so it belongs on the connection rather than being re-entered per campaign.
	//
	// NOT Required, and the reason is narrower than "legacy rows": this type is REQUEST-only
	// (GET returns RedditAdsConnection), so requiring it could not make an existing row
	// unreadable. What it would break is the caller — every existing integration that PUTs a
	// Reddit connection without this newly-added field would start getting a 400.
	//
	// PUT is a FULL REPLACE on every provider in this API, and leaving this field optional
	// used to mean that omitting it CLEARED a configured pixel, after which every Reddit
	// dispatch was refused. Issue #300 keeps the full replace for every field a caller sends
	// but refuses the omission when a pixel is stored (keepOnUpdate, enforced by
	// updateConnGuarded): clearing the pixel now takes an explicit "".
	// The example is deliberately DIFFERENT from account_id's above. On the LF account the
	// two happen to share a value, and copying it here published a schema in which the
	// advertiser id is offered as the pixel id — a UI developer wiring the connection form
	// reads the generated OpenAPI, not this account's coincidence.
	Attribute("conversion_pixel_id", String, "Reddit conversion pixel ID (Reddit Ads → Events Manager)."+keepOnUpdate, func() {
		Example("a2_1b3c5d7e9f")
	})
	Required("account_id")
})

var RedditAdsConnection = Type("reddit-ads-connection", func() {
	commonConnectionAttrs()
	// Surfaced on the read model the way google-ads surfaces login_customer_id: it is
	// non-secret configuration, and without it a caller cannot tell a connection that has a
	// pixel from one that does not -- which is the difference between a connection that can
	// create campaigns and one that cannot.
	Attribute("conversion_pixel_id", String, "Reddit conversion pixel ID")
	commonConnectionRequired()
})

// ─── X / Twitter Ads (OAuth 1.0a) ───

var TwitterAdsCredentials = Type("twitter-ads-credentials", func() {
	Description("X/Twitter Ads OAuth 1.0a credential set. Write-only; never returned.")
	Attribute("consumer_key", String, "OAuth 1.0a consumer key")
	Attribute("consumer_secret", String, "OAuth 1.0a consumer secret")
	Attribute("access_token", String, "OAuth 1.0a access token")
	Attribute("access_token_secret", String, "OAuth 1.0a access token secret")
	Required("consumer_key", "consumer_secret", "access_token", "access_token_secret")
})

var TwitterAdsConnectionConfig = Type("twitter-ads-connection-config", func() {
	Attribute("label", String, "Optional friendly name")
	// account_id is the X Ads account identifier — an ALPHANUMERIC handle (e.g. "8r7gb"),
	// NOT numeric-only. The twitter client rejects anything outside ^[A-Za-z0-9]+$ before
	// dispatch, so a non-conforming value stored on an active connection could never
	// create a campaign; validating the same Pattern here rejects it as a 4xx at creation.
	// MaxLength bounds the stored size (real X account ids are far shorter).
	Attribute("account_id", String, "X/Twitter Ads account ID (alphanumeric handle)", func() {
		Example("8r7gb")
		Pattern(`^[A-Za-z0-9]+$`)
		MaxLength(64)
	})
	// funding_instrument_id is REQUIRED by the X Ads campaign-create flow (the client
	// rejects an empty value) and is interpolated into the account-scoped request path,
	// so — like account_id — it is restricted to the safe alphanumeric charset (a value
	// with '/', '?', whitespace, … could redirect the POST). Requiring + pattern-checking
	// it here rejects a missing/malformed value as a 4xx at connection creation instead of
	// an asynchronous dispatch failure.
	Attribute("funding_instrument_id", String, "X/Twitter funding instrument id (alphanumeric)", func() {
		Example("lygyi")
		Pattern(`^[A-Za-z0-9]+$`)
		MaxLength(64)
	})
	// as_user_id declares WHICH HANDLE this connection's nullcast tweets are authored
	// under. It is OPTIONAL and is an authorization control, not a routing value: when it
	// is set, a campaign config naming a different asUserId is refused pre-create and one
	// naming none inherits it. The client's promotable-users lookup cannot serve this
	// purpose — it answers "is this handle promotable by this ad account", and on the
	// SHARED LF system connection every LF handle is, so a project could name another
	// project's handle and publish as them.
	//
	// Numeric, unlike account_id and funding_instrument_id: X user ids are snowflake ids
	// and the client reads them from id_str. Pattern-checking here rejects a malformed one
	// as a 4xx at connection time rather than as a pre-create dispatch refusal.
	//
	// The Pattern admits "" (issue #300): an omitted as_user_id on PUT is refused while one is
	// stored, so an explicit "" is the only way to clear a declared identity, and a pattern
	// that refused "" would leave no way to clear it at all. "" stores the same value an
	// omitted key on create always stored: "this connection declares no identity".
	Attribute("as_user_id", String, "X/Twitter user id authorized to author this connection's tweets (numeric, or \"\" for none)."+keepOnUpdate, func() {
		Example("1234567890123456789")
		Pattern(`^([0-9]+)?$`)
		MaxLength(32)
	})
	// An explicit JSON `null` decodes identically to an ABSENT key (both yield a nil *string,
	// which strVal renders as ""), and that conflation is deliberate rather than overlooked.
	// It is not a new state: on these endpoints PUT is a FULL REPLACE, so an absent account_id
	// ALREADY means "clear the selection" (see rejectForcedSystemAccountWrite, which permits
	// exactly that) — there is no separate "not chosen yet" intent for null to collide with, and
	// a create has no prior selection to lose. Google Ads and Meta have behaved this way since
	// LFXV2-3061/3062 and X now matches them rather than inventing a third convention. Note
	// what is NOT relaxed for account_id: an explicit "" is a PRESENT value, so it still fails
	// account_id's Pattern below — only the missing/null key is accepted, which is why the
	// apivalidation table keeps "empty account_id" as a rejection. (as_user_id, above, is the
	// exception: its Pattern admits "" as the deliberate clear, issue #300.)
	//
	// account_id is deliberately NOT required (LFXV2-3319), making X credentials-first:
	// a connection may be created with credentials only and pointed at an account after
	// GET .../connection-twitter-ads/accounts enumerates the choices. X earned this by
	// holding BOTH halves — discovery (twitter.ListAdAccounts / TwitterDispatcher.ListAccounts)
	// and a create path that NAMES the missing choice, because Dispatch itself resolves
	// through validateTwitterConnection, which tags an empty account id with
	// domain.ErrAccountNotSelected. funding_instrument_id STAYS required: it has no
	// discovery endpoint, so relaxing it would create a row nothing in this API could
	// finish — exactly the objection that keeps Reddit's account_id required.
	Required("funding_instrument_id")
})

var TwitterAdsConnection = Type("twitter-ads-connection", func() {
	commonConnectionAttrs()
	Attribute("funding_instrument_id", String, "Funding instrument for the ad account")
	// Readable back so an operator can see which identity the connection declares; the
	// value is a public X user id, not a secret.
	Attribute("as_user_id", String, "X/Twitter user id authorized to author this connection's tweets")
	commonConnectionRequired()
})

// ─── Microsoft Ads ───

var MicrosoftAdsCredentials = Type("microsoft-ads-credentials", func() {
	Description("Microsoft Advertising OAuth credential set. Write-only; never returned.")
	Attribute("client_id", String, "OAuth client id")
	Attribute("client_secret", String, "OAuth client secret")
	Attribute("refresh_token", String, "OAuth refresh token")
	Attribute("developer_token", String, "Microsoft Advertising developer token")
	Required("client_id", "client_secret", "refresh_token", "developer_token")
})

var MicrosoftAdsConnectionConfig = Type("microsoft-ads-connection-config", func() {
	Attribute("label", String, "Optional friendly name")
	// Both ids carry microsoft.accountIDRE's rule, and that regex's own comment names the
	// hazard it exists for: "The connection's account_id is user-supplied and must be
	// validated here before being placed in a header — a padded/dashed id yields an invalid
	// request, and control characters could inject a header." Both values travel as REQUEST
	// HEADERS (CustomerAccountId and
	// CustomerId), so the charset is a header-injection boundary, not a formatting
	// preference. Declaring the same rule here refuses a malformed id at connection time
	// rather than storing it on an active connection that can never dispatch.
	//
	// account_id is OPTIONAL as of issue #181, which made Microsoft credentials-first: a
	// connection may be created with credentials only and pointed at an account after
	// GET .../connection-microsoft-ads/accounts enumerates the choices. Only the missing KEY
	// moved — an explicit "" is a PRESENT value and the pattern still rejects it, exactly as
	// on X. See the Required() note at the end of this type for why Microsoft qualified.
	//
	// It carries customer_id's STRICTER rule, not accountIDRE's bare `[0-9]+`, for the reason
	// stated below and for one more: an account_id is an identity, and microsoft.numberID —
	// the check ListAdAccounts already applies to every id the platform HANDS BACK
	// (accounts.go) — refuses "0" and anything past MaxInt64 as not naming an account. Holding
	// a stored id to a weaker rule than a discovered one is backwards: it let the API persist
	// an id no Microsoft account can have, on an active connection, leaving the header guard
	// to confirm only that it is made of digits.
	//
	// The bound is EIGHTEEN digits, not nineteen. A Pattern cannot express the int64 range,
	// and at 19 digits it does not have to: it would admit values above MaxInt64 that
	// numberID refuses, which is the API accepting and storing an id that can never dispatch.
	// Eighteen digits is the widest length every value of which is a valid int64, so the
	// design's rule is now a SUBSET of the runtime's rather than overlapping it. What that
	// gives up is 19-digit ids at or below MaxInt64; Microsoft account ids are seven to nine
	// digits, so that range names nothing real, and refusing it at connection time is the
	// cheaper error than persisting an active connection that fails on first use.
	//
	// The runtime validators stay regardless — a row written by bootstrap, by a migration, or
	// before this pattern existed never passed through Goa at all.
	Attribute("account_id", String, "Microsoft Advertising account ID (positive integer). Optional: omit it to create the connection with credentials only, then choose one from GET .../connection-microsoft-ads/accounts and set it with PUT.", func() {
		Example("1234567")
		Pattern(`^[1-9][0-9]{0,17}$`)
		MaxLength(18)
	})
	// customer_id is held to the STRICTER of the two runtime rules it meets, not to
	// accountIDRE alone: microsoft.ValidateCustomerID (numberID) requires a POSITIVE int64,
	// so "0" and a 23-digit number are not customer identities even though both are digits.
	// Hence `[1-9]` and MaxLength(18) — the same rule account_id above now carries, bounded at
	// eighteen digits for the reason given there: nineteen would admit values above MaxInt64
	// that ParseInt refuses, and a Pattern cannot express the int64 range itself.
	//
	// ValidateCustomerID is still what enforces the range, and is still asserted directly —
	// see TestValidateMicrosoftAdsConnectionConfig_IDPatterns — because this pattern binds the
	// HTTP transport alone and rows reach the repository by other routes.
	//
	// "" is a SUPPORTED state, which is why the whole group is optional: it means no
	// customer is configured, and discoveryCustomerIDs then walks every customer the
	// credential reaches. ValidateCustomerID accepts it for the same reason, so the two
	// layers agree on the empty case rather than one tolerating it.
	Attribute("customer_id", String, "Microsoft Advertising customer ID (a positive integer, digits only). Optional: leave it empty to let the credential's own customers be discovered."+keepOnUpdate, func() {
		Example("9999999")
		Pattern(`^([1-9][0-9]{0,17})?$`)
		MaxLength(18)
	})
	// account_id is deliberately NOT required (issue #181), making Microsoft credentials-first
	// the way X became in LFXV2-3319. Microsoft earned it by holding BOTH halves — discovery
	// (microsoft.ListAdAccounts / MicrosoftDispatcher.ListAccounts, LFXV2-3064) and a create
	// path that NAMES the missing choice, because Dispatch itself resolves through
	// validateMicrosoftConnection, which tags an empty account id with
	// domain.ErrAccountNotSelected. It was relaxed in the SAME change that admitted Microsoft
	// to accountDiscoveryProviders (internal/bootstrap/sysacct.go): the two gates are relaxed
	// together or not at all. customer_id was already optional and stays so — it is not a
	// choice discovery has to make (discoveryCustomerIDs walks every customer the credential
	// reaches) and the client omits the CustomerId header when it is empty.
})

var MicrosoftAdsConnection = Type("microsoft-ads-connection", func() {
	commonConnectionAttrs()
	Attribute("customer_id", String, "Microsoft Advertising customer ID")
	commonConnectionRequired()
})

// ─── HubSpot (email) ───

var HubSpotCredentials = Type("hubspot-credentials", func() {
	Description("HubSpot private app token. Write-only; never returned.")
	Attribute("private_app_token", String, "HubSpot private app token")
	Required("private_app_token")
})

var HubSpotConnectionConfig = Type("hubspot-connection-config", func() {
	Attribute("label", String, "Optional friendly name")
	// account_id carries NO Pattern or MaxLength, and that is deliberate rather than the one
	// field this sweep missed. The bounds on every sibling provider's id exist because that id
	// is interpolated into a request path, a query or a header, so its shape is a transport
	// concern before it is a validation preference. HubSpot's is not: it is stored on the
	// connection row and never read by the HubSpot client or its dispatcher — the campaign path
	// takes its own list id from hubspotConfig, and the connection probe authenticates the token
	// and compares portal_id, never touching this field. There is no request for a malformed
	// value to reach, so a bound here would assert a shape this service has no way to know.
	// Give it one only alongside a caller that puts it in a request.
	Attribute("account_id", String, "HubSpot list/audience ID")
	Attribute("portal_id", String, "HubSpot portal/account ID."+keepOnUpdate)
	Attribute("sender_email", String, "Default sender address."+keepOnUpdate)
	Attribute("sender_name", String, "Default sender name."+keepOnUpdate)
	Attribute("brand_kit", String, "Per-project brand kit selector."+keepOnUpdate)
	Required("account_id")
})

var HubSpotConnection = Type("hubspot-connection", func() {
	commonConnectionAttrs()
	Attribute("portal_id", String, "HubSpot portal/account ID")
	Attribute("sender_email", String, "Default sender address")
	Attribute("sender_name", String, "Default sender name")
	Attribute("brand_kit", String, "Per-project brand kit selector")
	commonConnectionRequired()
})

// LinkedInCreativeStatus is one LinkedIn creative that is not serving, on the account monitor
// (#874): stable fields this service derives, each beside the raw Creatives API value it came from.
var LinkedInCreativeStatus = Type("linkedin-creative-status", func() {
	Attribute("creative_id", String, "The creative's numeric id (the tail of urn:li:sponsoredCreative:<id>).", func() { Example("120560935") })
	Attribute("state", String, "Why the creative is not serving, first that applies: rejected (LinkedIn's review rejected it), paused (the advertiser stopped it: the STOPPED hold, or intendedStatus PAUSED or DRAFT), in_review (review PENDING or NEEDS_REVIEW, or the UNDER_REVIEW or PROCESSING hold), held (LinkedIn holds it: FORM_HOLD, PROCESSING_FAILED, REFERRED_CONTENT_QUALITY_HOLD, JOB_POSTING_ON_HOLD, JOB_POSTING_INVALID), campaign_hold (only its campaign, campaign group or account holds it), unknown (isServing absent, or false with no reason this service can read).", func() {
		Enum("rejected", "in_review", "held", "paused", "campaign_hold", "unknown")
		Example("rejected")
	})
	Attribute("review_status", String, "review.status mapped to lower case; other for a value this service does not know. ABSENT when LinkedIn returned no review (a DRAFT creative, or a response that omits it).", func() {
		Enum("pending", "approved", "rejected", "needs_review", "other")
		Example("rejected")
	})
	Attribute("review_status_raw", String, "review.status as LinkedIn sent it. ABSENT when there was none, or it was not an enum token (upper-case letters, digits, underscores).", func() { Example("REJECTED") })
	Attribute("rejection_reasons", ArrayOf(String), "review.rejectionReasons as LinkedIn sent them (e.g. MISLEADING_CLAIMS), in LinkedIn's order, at most 25; a value that is not an enum token is dropped. ABSENT when there are none.", func() {
		Example([]string{"MISLEADING_CLAIMS"})
	})
	Attribute("is_serving", Boolean, "isServing as LinkedIn sent it. ABSENT when LinkedIn did not send it.", func() { Example(false) })
	Attribute("serving_hold_reasons", ArrayOf(String), "servingHoldReasons mapped to lower case (UNDER_REVIEW -> under_review), or other for a value this service does not know, index for index with serving_hold_reasons_raw. At most 25.", func() {
		Example([]string{"rejected", "campaign_stopped"})
	})
	Attribute("serving_hold_reasons_raw", ArrayOf(String), "servingHoldReasons as LinkedIn sent them, index for index with serving_hold_reasons; an empty string where the value was not an enum token.", func() {
		Example([]string{"REJECTED", "CAMPAIGN_STOPPED"})
	})
	Attribute("intended_status", String, "intendedStatus as LinkedIn sent it (ACTIVE, PAUSED, DRAFT, ...). ABSENT when LinkedIn did not send it or it was not an enum token.", func() { Example("ACTIVE") })
	Required("creative_id", "state")
})

// LinkedInCreativeReview summarises a LinkedIn campaign's creatives by serving state on the
// account monitor (#874).
var LinkedInCreativeReview = Type("linkedin-creative-review", func() {
	Attribute("serving_state", String, "What keeps the campaign's ads off LinkedIn, if anything, over its creatives that are not archived, first that applies: serving (at least one ad is serving), unknown (some ad's state could not be read), all_rejected (LinkedIn's review rejected every ad), ads_held (every ad is rejected, in review or held by LinkedIn), campaign_hold (an ad is held only by its campaign, group or account: a budget reached, a date, an audience too small), ads_paused (otherwise: the advertiser paused, left in draft or archived every ad LinkedIn would serve). all_rejected and ads_held tell a campaign LinkedIn will not serve apart from one whose ads are merely paused (ads_paused).", func() {
		Enum("serving", "all_rejected", "ads_held", "ads_paused", "campaign_hold", "unknown")
		Example("all_rejected")
	})
	Attribute("serving", Int, "How many of the campaign's creatives are serving.", func() { Minimum(0); Example(0) })
	Attribute("rejected", Int, "How many are rejected by LinkedIn's review.", func() { Minimum(0); Example(2) })
	Attribute("in_review", Int, "How many are still in LinkedIn's review or processing.", func() { Minimum(0); Example(0) })
	Attribute("held", Int, "How many LinkedIn holds for a reason of its own (a lead form, failed processing, content quality, a job posting).", func() { Minimum(0); Example(0) })
	Attribute("paused", Int, "How many the advertiser paused or left in draft.", func() { Minimum(0); Example(0) })
	Attribute("campaign_hold", Int, "How many are held only by their campaign, campaign group or account.", func() { Minimum(0); Example(0) })
	Attribute("archived", Int, "How many are archived, canceled or deleted; they do not decide serving_state.", func() { Minimum(0); Example(0) })
	Attribute("unknown", Int, "How many could not be classified.", func() { Minimum(0); Example(0) })
	Attribute("creatives", ArrayOf(LinkedInCreativeStatus), "The creatives that are neither serving nor archived, rejected first, then held, in review, unknown, campaign_hold and paused, by id within each; at most 20.")
	Attribute("creatives_truncated", Boolean, "True when more creatives than creatives lists were not serving. The counts still cover every one.", func() { Example(false) })
	Required("serving_state", "serving", "rejected", "in_review", "held", "paused", "campaign_hold", "archived", "unknown", "creatives_truncated")
})

// AccountMonitorCampaign is one campaign row from the account-scoped monitor read, mirroring
// model.AccountCampaignMetrics plus the rule engine's per-row pacing output
// (model.AccountMonitorRow). One shared type across all five platforms rather than a
// per-provider result, matching AccessibleAccount above — Goa cannot express a per-platform
// result union, so the house convention is one method per platform sharing one result shape.
//
// campaign_url is Google Ads only, and declared Optional for that reason: no other platform's
// rule engine or dispatcher produces it, so LinkedIn/Meta/Reddit rows never set it. A caller
// must treat its absence as "not applicable to this platform", not as a missing read.
var AccountMonitorCampaign = Type("account-monitor-campaign", func() {
	Attribute("platform_campaign_id", String, "The id the platform assigned to this campaign.", func() { Example("24183781329") })
	Attribute("name", String, "The campaign's platform-side name, unparsed.", func() { Example("KubeCon NA 2026 - Search") })
	Attribute("status", String, "The platform's own status string, passed through verbatim (e.g. ENABLED/PAUSED on Google Ads, ACTIVE/PAUSED on LinkedIn/Meta/Reddit).", func() { Example("ENABLED") })
	Attribute("spend", Float64, "Total cost in the account's currency over the requested window.", func() { Example(1890.0) })
	Attribute("impressions", Int64, "Impressions over the window.", func() { Example(48200) })
	Attribute("clicks", Int64, "Clicks over the window.", func() { Example(3110) })
	Attribute("ctr", Float64, "Clicks/Impressions * 100, 0 when Impressions is 0.", func() { Example(6.45) })
	// Optional for the same reason CampaignMetrics.Conversions is: absent means this
	// platform/row could not measure conversions, not that it measured 0.
	Attribute("conversions", Float64, "Conversions over the window. ABSENT when this platform/row could not measure conversions — not a measured 0.", func() { Example(12.5) })
	Attribute("budget_day", Float64, "Daily budget in the account's currency, 0 when the campaign has none (e.g. a LinkedIn/Meta campaign funded by total_budget instead).", func() { Example(150) })
	Attribute("total_budget", Float64, "Lifetime/total budget in the account's currency, 0 when the campaign is funded by budget_day instead.", func() { Example(0) })
	Attribute("start_date", String, "The campaign's flight start date, RFC 3339 date-only (YYYY-MM-DD). Empty when the platform did not report one.", func() { Example("2026-08-01") })
	Attribute("end_date", String, "The campaign's flight end date, RFC 3339 date-only (YYYY-MM-DD). Empty when the platform did not report one.", func() { Example("2026-11-30") })
	Attribute("pacing_unknown", Boolean, "True when pacing could not be computed at all: the flight dates needed for pacing_pct were unavailable, the campaign has no usable budget to pace against, or (Google Ads, Microsoft Ads, Meta, Reddit) it is paused, ran on no day of the window, or started on the window's last day or the day before. A renderer MUST NOT treat pacing_pct as meaningful when this is true.", func() { Example(false) })
	Attribute("is_search_channel", Boolean, "Google Ads only: true when the campaign's advertising_channel_type is SEARCH. Always false for LinkedIn/Meta/Reddit rows.", func() { Example(true) })
	Attribute("fetch_failed", Boolean, "True when some part of this row's upstream data could not be trusted. WHICH part is not conveyed, and it is NOT always the metrics. The shapes it takes include: a per-campaign metrics read that failed or could not be parsed, leaving that read's delivery metrics (spend, impressions, clicks, ctr) either at their zero value or partial — real but incomplete, where a platform sums several upstream rows per campaign and keeps what the rows that did parse contributed — while fields sourced from a different call — a budget read from the campaign list, say — may still be real; zero or partial, those metrics are unsuitable for pacing or action-item evaluation; a budget or flight value that was present but unparseable alongside metrics that were read fine; and a spend that could not be parsed while impressions and clicks are real. Read those as examples rather than a closed set — every platform sets this flag and each has its own partial cases. A renderer MUST NOT treat ANY of this row's fields, zero or not, as a fully trusted reading.", func() { Example(false) })
	Attribute("pacing_pct", Float64, "spend / expected-spend * 100. Meaningless when pacing_unknown is true.", func() { Example(42) })
	Attribute("pacing_label", String, "The pacing classification derived from pacing_pct. Meaningless when pacing_unknown is true — a fetch-failed row keeps the placeholder value \"normal\" rather than carrying no label at all, since the enum has no unknown member.", func() {
		Enum("normal", "underspending", "constrained", "overspending")
		Example("underspending")
	})
	Attribute("campaign_url", String, "Google Ads only: direct link to the campaign in the Google Ads UI.", func() { Example("https://ads.google.com/aw/campaigns?campaignId=24183781329") })
	// LinkedIn only (#819, #820). OPTIONAL: absent means not read, which a renderer must keep
	// apart from a measured 0.
	Attribute("creative_count", Int, "LinkedIn Ads only: how many creatives the campaign holds, any status (#819). Read only for an ACTIVE campaign, and only where the deployment enables the creative read; ABSENT when it was not read or the read failed (a PAUSED campaign, for one) — not read, never 0. A present 0 is a measured zero and raises the HIGH \"No ad creatives\" action item.", func() {
		Minimum(0)
		Example(3)
	})
	Attribute("creative_review", LinkedInCreativeReview, "LinkedIn Ads only (#874): whether the campaign's creatives are serving, and why not — LinkedIn's review status, rejection reasons and serving holds, read from the same creatives finder response as creative_count. Present exactly when creative_count is present and above 0; ABSENT otherwise (not read, never \"serving\"). An ACTIVE campaign whose serving_state is all_rejected or ads_held raises a HIGH action item (MED when every ad is only in review), ads_paused a MED one (naming any rejected, held or in-review ads beside the paused ones), and any other campaign with rejected ads a MED one.")
	Attribute("leads", Int64, "LinkedIn Ads only: lead gen form submissions over the window (Ad Analytics oneClickLeads, #820). ABSENT when LinkedIn did not report the metric for the campaign, including a campaign with no activity in the window — not a measured 0.", func() {
		Minimum(0)
		Example(14)
	})
	Attribute("lead_form_opens", Int64, "LinkedIn Ads only: lead gen form opens over the window (Ad Analytics oneClickLeadFormOpens, #820). ABSENT on the same terms as leads.", func() {
		Minimum(0)
		Example(52)
	})
	Attribute("engagement", LinkedInEngagement, "LinkedIn Ads only (#931): video, landing page, document and total engagement counts, and reach and frequency, over the window. ABSENT when nothing was measured for the campaign (every other platform, or a LinkedIn campaign with no activity in the window).")
	// Reddit (#858) and Meta (Meta brief E4). OPTIONAL: absent means not read, which a renderer
	// must keep apart from a measured 0.
	Attribute("ads_rejected", Int, "Reddit and Meta Ads only: how many of the campaign's ads the platform's review rejected (Reddit ad effective_status REJECTED, #858; Meta ad effective_status DISAPPROVED). Read only where the deployment enables the platform's ad review read (REDDIT_MONITOR_AD_REVIEW_ENABLED, META_MONITOR_AD_REVIEW_ENABLED); ABSENT when it was not read or the read failed, never a measured 0.", func() {
		Minimum(0)
		Example(1)
	})
	Attribute("ads_pending_review", Int, "Reddit and Meta Ads only: how many of the campaign's ads the platform's review still holds (Reddit ad effective_status PENDING_APPROVAL, #858; Meta PENDING_REVIEW). ABSENT on the same terms as ads_rejected.", func() {
		Minimum(0)
		Example(2)
	})
	Attribute("ad_rejection_reasons", ArrayOf(String), "Reddit and Meta Ads only: the distinct reasons of the campaign's rejected ads, sorted, at most 10. Reddit (#858): rejection_reason values, e.g. BROKEN_URL; a value that is not an upper-case enum token is reported as OTHER. Meta: the reason keys of each disapproved ad's ad_review_feedback (global and placement_specific), which are Meta's free text, bounded to 200 bytes. ABSENT when there are none or the read did not run.", func() {
		Example([]string{"BROKEN_URL"})
	})
	Attribute("ads_with_issues", Int, "Meta Ads only (Meta brief E4): how many of the campaign's ads Meta reports with delivery issues (ad effective_status WITH_ISSUES). ABSENT on the same terms as ads_rejected.", func() {
		Minimum(0)
		Example(1)
	})
	Attribute("ad_issue_summaries", ArrayOf(String), "Meta Ads only (Meta brief E4): the distinct issues_info error_summary values (error_message where a summary is absent) of the campaign's ads with issues, sorted, at most 10. Meta's free text, bounded to 1000 bytes. ABSENT when there are none or the read did not run.", func() {
		Example([]string{"Ad account payment issue"})
	})
	Attribute("effective_status", String, "Meta Ads only (Meta brief E4): the campaign's effective_status (ACTIVE, PAUSED, DELETED, ARCHIVED, IN_PROCESS, WITH_ISSUES), verbatim. `status` is the configured status, which reads ACTIVE for a campaign Meta will not deliver. ABSENT when Meta did not report one.", func() {
		Example("WITH_ISSUES")
	})
	Attribute("recorded_project_id", String, "scope=account reads only (#672): the project (the {project_id} it was created or adopted under) this service records the campaign for; absent when no project records it, i.e. it was created outside LFX. Never set on a project-scoped read, whose rows are all the requesting project's.", func() { Example("tlf") })
	// #814/#817/#818: Google Ads only, all Optional — absent means not read (another platform, a
	// channel the metric does not apply to, or Google reported none), never a measured 0.
	Attribute("conversion_value", Float64, "Google Ads only (#818): metrics.conversions_value, the value of the conversions over the window in the account's currency. ABSENT when not reported — not a measured 0.", func() { Example(1875.0) })
	Attribute("primary_status", String, "Google Ads only (#814): campaign.primary_status, Google's verdict on whether and how the campaign serves. status (campaign.status) is only ever ENABLED, PAUSED or REMOVED; LIMITED, LEARNING and NOT_ELIGIBLE live here. A value outside this list is reported as UNKNOWN. Absent when not read.", func() {
		Enum("UNSPECIFIED", "UNKNOWN", "ELIGIBLE", "PAUSED", "REMOVED", "ENDED", "PENDING", "MISCONFIGURED", "LIMITED", "LEARNING", "NOT_ELIGIBLE")
		Example("LIMITED")
	})
	Attribute("primary_status_reasons", ArrayOf(String), "Google Ads only (#814): campaign.primary_status_reasons, Google's CampaignPrimaryStatusReason names, verbatim (e.g. BUDGET_CONSTRAINED, HAS_ADS_DISAPPROVED). Absent when Google gave none.", func() {
		Example([]string{"BUDGET_CONSTRAINED"})
	})
	Attribute("search_impression_share", Float64, "Google Ads Search campaigns only (#817): metrics.search_impression_share over the window, a fraction 0–1 (Google reports under 10% as 0.0999). Absent on every other channel and when not reported.", func() {
		Minimum(0)
		Maximum(1)
		Example(0.62)
	})
	Attribute("search_budget_lost_impression_share", Float64, "Google Ads Search campaigns only (#817): metrics.search_budget_lost_impression_share, the share of eligible impressions lost to budget, a fraction 0–1. Absent as for search_impression_share.", func() {
		Minimum(0)
		Maximum(1)
		Example(0.21)
	})
	Attribute("search_rank_lost_impression_share", Float64, "Google Ads Search campaigns only (#817): metrics.search_rank_lost_impression_share, the share of eligible impressions lost to Ad Rank, a fraction 0–1. Absent as for search_impression_share.", func() {
		Minimum(0)
		Maximum(1)
		Example(0.17)
	})
	Required("platform_campaign_id", "name", "status", "spend", "impressions", "clicks", "ctr",
		"budget_day", "total_budget", "start_date", "end_date", "pacing_unknown",
		"is_search_channel", "fetch_failed", "pacing_pct", "pacing_label")
	// No whole-row example: composed from the attribute examples above it would pair one
	// platform's fields with another's (Google's campaign_url beside a LinkedIn flight). Each
	// monitor method's response example shows rows in its own platform's shape
	// (design/account_monitor_examples.go).
	Meta("openapi:example", "false")
})

// AccountMonitorActionItem is one rule-engine finding, produced per platform in
// internal/service/rules/monitor_*.go — see model.AccountMonitorActionItem.
var AccountMonitorActionItem = Type("account-monitor-action-item", func() {
	Attribute("campaign_id", String, "The campaign this item is about: the platform campaign id on the ad-platform monitors; this service's campaign UUID on monitor-hubspot-account (where email_id names the email). Empty for an account-wide item.", func() { Example("24183781329") })
	Attribute("email_id", String, "monitor-hubspot-account only: the HubSpot marketing-email id the item is about — the key that joins a finding to its row in `emails` (an A/B variant shares its parent's campaign_id). Absent on every ad-platform monitor.", func() { Example("112233445566") })
	Attribute("campaign_name", String, "The campaign's platform-side name, carried alongside campaign_id so a renderer never needs to re-join against the row list.", func() { Example("KubeCon NA 2026 - Search") })
	Attribute("priority", String, "The rule engine's priority band for this item.", func() { Enum("HIGH", "MED", "LOW") })
	Attribute("issue", String, "What the rule engine flagged.", func() {
		Example("Only spending 42% of a daily budget of 150.00 in account currency — 1890.00 in account currency spent vs 4500.00 in account currency expected")
	})
	Attribute("action", String, "The suggested remedy.", func() {
		Example("Broaden targeting (locations, audiences), add broad match keywords, or increase bids to win more auctions")
	})
	Required("priority", "issue", "action")
	// TYPE-LEVEL example, and it is an AD-monitor finding with no email_id: composed from the
	// attribute examples alone, Goa would put the HubSpot-only email_id beside a Google campaign
	// id and an underspend issue — a finding no monitor can produce. monitor-hubspot-account's
	// action_items attribute carries its own example, with email_id. The text is exactly what
	// rules.EvaluateGoogleMonitor emits for the underspending row of the Google Ads monitor's
	// example (design/account_monitor_examples.go).
	Example(map[string]any{
		"campaign_id": "24183781329", "campaign_name": "KubeCon NA 2026 - Search", "priority": "MED",
		"issue":  "Only spending 42% of a daily budget of 150.00 in account currency — 1890.00 in account currency spent vs 4500.00 in account currency expected",
		"action": "Broaden targeting (locations, audiences), add broad match keywords, or increase bids to win more auctions",
	})
})

// AccountMonitorTotals is the aggregate reported next to the per-campaign rows —
// see model.AccountMonitorTotals. On a project-scoped read (no scope) it is the sum of the
// campaigns array in the same response, on every platform. On the account-wide read
// (scope=account) the delivery figures are the account's whole delivery in the window (#784):
// that read lists only the campaigns enabled now (#751), and its KPI strip must still match the
// platform's own UI for the account, so spend from a paused or completed campaign stays in it.
var AccountMonitorTotals = Type("account-monitor-totals", func() {
	Attribute("spend", Float64, "Spend over the window, summed over the returned campaigns. With scope=account, the ad account's whole spend in the window: every campaign that delivered, whatever its status now, including campaigns the enabled-only campaigns array leaves out.", func() { Example(6090.0) })
	Attribute("impressions", Int64, "Impressions over the window, summed over the returned campaigns. With scope=account, the ad account's whole delivery in the window, as for spend.", func() { Example(184200) })
	Attribute("clicks", Int64, "Clicks over the window, summed over the returned campaigns. With scope=account, the ad account's whole delivery in the window, as for spend.", func() { Example(11420) })
	// Not required, for the same reason the per-campaign conversions attribute is not: absent
	// is the honest answer when no row in the sum measured conversions, and a 0 there would be
	// the aggregate restating a measurement none of the rows made.
	Attribute("conversions", Float64, "Conversions over the window, summed over the returned campaigns that reported a conversion measurement. With scope=account, over every campaign on the account that did. ABSENT when none of them did — not a measured 0.", func() { Example(212.5) })
	// #818: Optional for the same reason conversions is.
	Attribute("conversion_value", Float64, "Google Ads only (#818): the value of those conversions in the account's currency, summed over the returned campaigns that reported one; with scope=account, the account's own figure over every campaign. ABSENT when none did, and on every other platform — not a measured 0.", func() { Example(26500.0) })
	Attribute("campaign_count", Int, "The length of the campaigns array. Without scope it is how many campaigns the totals sum; with scope=account the delivery totals cover the whole account and can include campaigns not counted here.", func() { Example(2) })
	// Required and never omitted: 0 is a statement ("every row was read"), not an absence. A
	// count rather than a boolean so a renderer can say how much of the sum is missing.
	Attribute("unmeasured_campaigns", Int, "With scope=account: how many campaigns on the account had delivery the totals could not fully read, so a non-zero value means the totals may UNDERSTATE the account. Otherwise: how many of the campaign_count campaigns have fetch_failed=true. The totals include those rows at what they carry — zero, or partial delivery, for a row whose metrics could not be fully read — so a non-zero value means the totals may UNDERSTATE the returned campaigns, by up to this many campaigns' delivery. An upper bound rather than an exact count of rows missing from the sum: fetch_failed also marks a row whose budget or flight alone was unreadable while its metrics were read and summed. pacing_unknown=true alone does not count a row (every fetch_failed row also has it, but most pacing_unknown rows were read in full). 0 means every campaign in the sum was fully read.", func() {
		Minimum(0)
		// 0, not a non-zero count: no campaign row in any monitor method's example
		// (design/account_monitor_examples.go) has fetch_failed=true, so any other value here
		// would publish a count no row backs.
		Example(0)
	})
	Required("spend", "impressions", "clicks", "campaign_count", "unmeasured_campaigns")
})

// AccountMonitor is the account-scoped monitor read result, shared across all six
// monitor-*-ads-account methods below.
//
// metrics_as_of / metrics_pending are set by the report-backed platforms only — Microsoft Ads and
// X. Their delivery metrics come from asynchronous reports (Microsoft's Reporting service, X's
// stats jobs) that take minutes to build, so the service serves the last report that finished and
// builds the next one between requests (model.ReportedAccountRead). metrics_window_start /
// metrics_window_end are set by the same platforms, from that report's own window: the days the
// metrics actually cover, which `days` (the request, echoed) cannot always state. The other four
// platforms read their metrics live in the request, so for them the metrics are as of the read
// itself and over exactly the requested days, and all of these fields are omitted rather than
// restating that.
var AccountMonitor = Type("account-monitor", func() {
	// No example: account ids differ in format per platform (act_<digits> on Meta, t2_… on Reddit),
	// so each monitor method's body type sets its own (design/account_monitor_examples.go).
	Attribute("account_id", String, "The account this read covers: the request's account_id, or on Google Ads and LinkedIn, when that is omitted, the account the project's recorded campaigns name. Empty when no account can be named from them: the project has none on the platform, or only deleted ones that record no account (which may still be spending; on a project's own LinkedIn connection, naming the account reads them).", func() { Meta("openapi:example", "false") })
	Attribute("days", Int, "The REQUESTED trailing-days window (today inclusive), echoed back from the request. The live-read platforms cover exactly these days. Report-backed platforms (Microsoft Ads, X) report the exact days their metrics cover in metrics_window_start / metrics_window_end, which can differ: on X a 90-day window that crosses a DST fall-back covers 89 days, because 90 such days exceed X's 90-day cap by an hour.", func() { Example(30) })
	// No example on campaigns or action_items (nor on the type, below): rows and findings differ
	// per platform, so each monitor method publishes its own whole-response example — see
	// design/account_monitor_examples.go.
	Attribute("campaigns", ArrayOf(AccountMonitorCampaign), "The campaigns this monitor covers — on Google Ads, LinkedIn, Meta, Reddit and X only those this service recorded for the project, on Microsoft Ads every campaign visible on the account — with the rule engine's per-row pacing output attached.", func() {
		Meta("openapi:example", "false")
	})
	Attribute("action_items", ArrayOf(AccountMonitorActionItem), "The rule engine's findings across the returned campaigns.", func() {
		Meta("openapi:example", "false")
	})
	Attribute("totals", AccountMonitorTotals)
	// The four report-window fields carry no example here: only Microsoft Ads and X set them, so
	// only their body types add one (design/account_monitor_examples.go).
	Attribute("metrics_as_of", String, "Report-backed platforms (Microsoft Ads, X) only: the point in time these campaigns' metrics describe — when the platform report they come from was requested (not when it was collected, which can be later). Those platforms' reports take minutes, so the service serves the last finished report and builds the next one between requests. Absent when no report has finished yet; in that case every campaign has fetch_failed=true and is excluded from pacing and action items. Omitted on every other platform, whose metrics are read live in the request.", func() {
		Format(FormatDateTime)
		Meta("openapi:example", "false")
	})
	Attribute("metrics_window_start", String, "Report-backed platforms (Microsoft Ads, X) only: the FIRST calendar day (inclusive) the metrics cover, from the saved report's own window, in the timezone the platform's report is built in — the account's timezone on X; on Microsoft Ads the report's GMT (Europe/London) time zone, with the days named by their UTC dates. Absent when no report has finished yet (with metrics_as_of). Omitted on every other platform, which covers exactly the requested days.", func() {
		Format(FormatDate)
		Meta("openapi:example", "false")
	})
	Attribute("metrics_window_end", String, "Report-backed platforms (Microsoft Ads, X) only: the LAST calendar day (inclusive) the metrics cover, in the same timezone as metrics_window_start. Absent when no report has finished yet. Omitted on every other platform.", func() {
		Format(FormatDate)
		Meta("openapi:example", "false")
	})
	Attribute("metrics_pending", Boolean, "Report-backed platforms (Microsoft Ads, X) only: true while a newer report is building on the platform, so a later read will return newer metrics (or the first ones, when metrics_as_of is absent). Omitted on every other platform.", func() { Meta("openapi:example", "false") })
	// Optional: absent is the honest answer when the platform did not report a currency this
	// service can vouch for — never a default. No example here: each body type sets its own
	// (design/account_monitor_examples.go).
	Attribute("currency", String, "The ad account's currency, as an ISO 4217 code; spend and budget amounts are in this currency, unconverted. Absent when the platform didn't report it. The placeholder-budget, high-CPC and (LinkedIn Ads) paused-with-real-budget action items are sized in this currency, and none fires on an amount in a currency the service cannot size (absent included), except that a zero daily budget is still a placeholder on Google Ads and Microsoft Ads; the response then carries one account-wide LOW action item (no campaign_id) saying those checks were skipped (on LinkedIn Ads only when a paused campaign with a budget was there to check). On Google Ads it is customer.currency_code from the same campaign read; absent when the rows carry none or disagree. On LinkedIn Ads spend is read in the account's own currency (costInLocalCurrency), the currency its budgets are in; absent when the campaigns' budgets disagree about the currency, in which case those campaigns' pacing is unknown. On Meta, absent for a currency whose minor-unit scale this service does not know (its budgets are left unconverted), or when the insights rows' currency is not the ad account's. On Microsoft Ads, absent for a code in Microsoft's value set that is withdrawn or not ISO 4217 (e.g. RUR, YUN), whose scale is ambiguous.", func() {
		Pattern(`^[A-Z]{3}$`)
		Meta("openapi:example", "false")
	})
	Required("account_id", "days", "campaigns", "action_items", "totals")
	// Shared by six platforms whose responses differ, so no example here: one would describe five
	// of them wrongly. Each method's 200 body carries its own (design/account_monitor_examples.go).
	Meta("openapi:example", "false")
})

// HubSpotEmailMonitorEmail is one marketing email in the HubSpot email account monitor
// (monitor-hubspot-account, LFXV2-2665): an email this service created for the project that
// HubSpot reports as sent inside the window. Its own type rather than AccountMonitorCampaign,
// whose spend, budget and pacing fields an email does not have — HubSpot bills nothing per send,
// so a cost field could only be invented.
//
// The TYPE-LEVEL example is load-bearing: composed from the attribute examples alone, Goa would
// publish rates that do not follow from the counters beside them.
var HubSpotEmailMonitorEmail = Type("hubspot-email-monitor-email", func() {
	Attribute("campaign_id", String, "This service's campaign UUID the email belongs to.", func() {
		Format(FormatUUID)
		Example("6f1c2d3e-4b5a-4c6d-8e7f-9a0b1c2d3e4f")
	})
	Attribute("email_id", String, "The HubSpot marketing-email id.", func() { Example("112233445566") })
	Attribute("name", String, "The email's name as this service recorded it when the email was created.", func() { Example("KubeCon NA 2026 — registration open") })
	Attribute("ab_variant", Boolean, "True for an A/B test's variant (B) email, which is recorded on its parent campaign; false for the campaign's own email.", func() { Example(false) })
	Attribute("deleted", Boolean, "True when the campaign was deleted in this service. A local delete neither stops nor deletes the HubSpot email, so its sends still count as the project's and it is still monitored.", func() { Example(false) })
	Attribute("sent", Int64, "HubSpot's `sent` counter for the email, to date.", func() { Example(5000) })
	Attribute("delivered", Int64, "HubSpot's `delivered` counter, to date.", func() { Example(4850) })
	Attribute("opens", Int64, "HubSpot's `open` counter, to date. Inflated by mail clients that pre-fetch images (e.g. Apple Mail Privacy Protection).", func() { Example(1455) })
	Attribute("clicks", Int64, "HubSpot's `click` counter, to date.", func() { Example(194) })
	Attribute("bounces", Int64, "HubSpot's `bounce` counter, to date.", func() { Example(150) })
	Attribute("unsubscribes", Int64, "HubSpot's `unsubscribed` counter, to date.", func() { Example(24) })
	Attribute("spam_reports", Int64, "HubSpot's `spamreport` counter, to date.", func() { Example(1) })
	Attribute("open_rate", Float64, "opens / delivered, as a fraction (0.3 = 30%). ABSENT when delivered is 0 — a rate over nothing is unknown, not 0.", func() { Example(0.3) })
	Attribute("click_rate", Float64, "clicks / delivered, as a fraction. ABSENT when delivered is 0.", func() { Example(0.04) })
	Attribute("bounce_rate", Float64, "bounces / sent, as a fraction. ABSENT when sent is 0.", func() { Example(0.03) })
	Attribute("unsubscribe_rate", Float64, "unsubscribes / delivered, as a fraction. ABSENT when delivered is 0.", func() { Example(0.004948453608247423) })
	Attribute("spam_rate", Float64, "spam_reports / delivered, as a fraction. ABSENT when delivered is 0.", func() { Example(0.00020618556701030928) })
	Required("campaign_id", "email_id", "name", "ab_variant", "deleted", "sent", "delivered", "opens", "clicks",
		"bounces", "unsubscribes", "spam_reports")
	Example(hubspotMonitorEmailExample())
})

// hubspotMonitorEmailExample is ONE possible email row: every rate is the quotient of the
// counters beside it. Shared by the row type, the totals type (one email, so the totals are the
// row) and the envelope, so the three published examples describe the same send.
func hubspotMonitorEmailExample() map[string]any {
	return map[string]any{
		"campaign_id": "6f1c2d3e-4b5a-4c6d-8e7f-9a0b1c2d3e4f", "email_id": "112233445566",
		"name": "KubeCon NA 2026 — registration open", "ab_variant": false, "deleted": false,
		"sent": 5000, "delivered": 4850, "opens": 1455, "clicks": 194, "bounces": 150,
		"unsubscribes": 24, "spam_reports": 1,
		"open_rate": 0.3, "click_rate": 0.04, "bounce_rate": 0.03, "unsubscribe_rate": 0.004948453608247423,
		"spam_rate": 0.00020618556701030928,
	}
}

// HubSpotEmailMonitorTotals is the sum of the emails array beside it, with the rates computed
// from the SUMMED counters (never an average of per-email rates, which would weight a test send
// like a newsletter).
var HubSpotEmailMonitorTotals = Type("hubspot-email-monitor-totals", func() {
	Attribute("email_count", Int, "How many emails the totals sum: the length of the emails array.", func() { Example(1) })
	Attribute("sent", Int64, "Sum of the emails' sent counters.", func() { Example(5000) })
	Attribute("delivered", Int64, "Sum of the emails' delivered counters.", func() { Example(4850) })
	Attribute("opens", Int64, "Sum of the emails' opens.", func() { Example(1455) })
	Attribute("clicks", Int64, "Sum of the emails' clicks.", func() { Example(194) })
	Attribute("bounces", Int64, "Sum of the emails' bounces.", func() { Example(150) })
	Attribute("unsubscribes", Int64, "Sum of the emails' unsubscribes.", func() { Example(24) })
	Attribute("spam_reports", Int64, "Sum of the emails' spam reports.", func() { Example(1) })
	Attribute("open_rate", Float64, "Summed opens / summed delivered. ABSENT when that denominator is 0.", func() { Example(0.3) })
	Attribute("click_rate", Float64, "Summed clicks / summed delivered. ABSENT when that denominator is 0.", func() { Example(0.04) })
	Attribute("bounce_rate", Float64, "Summed bounces / summed sent. ABSENT when that denominator is 0.", func() { Example(0.03) })
	Attribute("unsubscribe_rate", Float64, "Summed unsubscribes / summed delivered. ABSENT when that denominator is 0.", func() { Example(0.004948453608247423) })
	Attribute("spam_rate", Float64, "Summed spam_reports / summed delivered. ABSENT when that denominator is 0.", func() { Example(0.00020618556701030928) })
	Required("email_count", "sent", "delivered", "opens", "clicks", "bounces", "unsubscribes", "spam_reports")
	Example(hubspotMonitorTotalsExample())
})

// hubspotMonitorTotalsExample is the totals of the one-email example above.
func hubspotMonitorTotalsExample() map[string]any {
	t := hubspotMonitorEmailExample()
	for _, k := range []string{"campaign_id", "email_id", "name", "ab_variant", "deleted"} {
		delete(t, k)
	}
	t["email_count"] = 1
	return t
}

// hubspotMonitorActionItemsExample is the one finding the example email earns: its bounce rate
// (150 / 5000 = 3%) is above the 2% MED threshold and below the 5% HIGH one, and no other rule
// fires on its counters.
func hubspotMonitorActionItemsExample() []map[string]any {
	return []map[string]any{{
		"campaign_id": "6f1c2d3e-4b5a-4c6d-8e7f-9a0b1c2d3e4f", "email_id": "112233445566",
		"campaign_name": "KubeCon NA 2026 — registration open",
		"priority":      "MED", "issue": "Bounce rate is 3.0% (150 of 5000 sent) — above the 2% healthy-list level",
		"action": "Review the send list for stale or unverified contacts",
	}}
}

// HubSpotEmailMonitor is monitor-hubspot-account's result: the HubSpot sibling of AccountMonitor,
// with the envelope fields that apply to a live email read and the completeness counts that only
// a per-email read needs.
var HubSpotEmailMonitor = Type("hubspot-email-monitor", func() {
	Attribute("days", Int, "The REQUESTED trailing-days window (today inclusive, UTC), echoed back.", func() { Example(30) })
	Attribute("emails", ArrayOf(HubSpotEmailMonitorEmail), "The project's own HubSpot marketing emails that HubSpot reports as SENT inside the window, newest-recorded campaign first. The window selects emails by SEND date; each email's counters are its totals as of when it was read (no later than metrics_as_of), not only the events inside the window.", func() {
		Example([]map[string]any{hubspotMonitorEmailExample()})
	})
	Attribute("action_items", ArrayOf(AccountMonitorActionItem), "Findings across the emails, HIGH first. campaign_id is this service's campaign UUID (as on the rows), email_id the HubSpot email the finding is about — join to `emails` on email_id — and campaign_name the email's name. Every threshold is a deliverability heuristic, not a HubSpot limit.", func() {
		Example(hubspotMonitorActionItemsExample())
	})
	Attribute("totals", HubSpotEmailMonitorTotals, "The sum of the emails array, with rates from the summed counters.")
	Attribute("metrics_as_of", String, "When the LAST HubSpot response of this read arrived — an upper bound: every email's counters were read at or before this instant (a read makes many requests over up to 20s, so earlier emails were read somewhat earlier). With no email to ask about it is when the token-info answer arrived. ABSENT when HubSpot was not called because the project has recorded no HubSpot email.", func() {
		Format(FormatDateTime)
		Example("2026-10-08T14:30:00Z")
	})
	Attribute("metrics_window_start", String, "The FIRST UTC calendar day (inclusive) of the send-date window. Absent exactly when metrics_as_of is.", func() {
		Format(FormatDate)
		Example("2026-09-09")
	})
	Attribute("metrics_window_end", String, "The LAST UTC calendar day (inclusive, today) of the send-date window. Absent exactly when metrics_as_of is.", func() {
		Format(FormatDate)
		Example("2026-10-08")
	})
	Attribute("emails_checked", Int, "How many of the project's recorded emails HubSpot was asked about: the emails array plus emails_not_sent_in_window.", func() { Example(3) })
	Attribute("emails_not_sent_in_window", Int, "How many checked emails HubSpot reported no send of inside the window — sent outside it, never sent (a staged draft), or no longer existing; HubSpot's answer does not tell these apart. Never reported as zeros.", func() { Example(2) })
	Attribute("emails_unattributable", Int, "How many recorded emails were NOT read because they cannot be read safely: the campaign row does not record which HubSpot portal the email was created in, records a different portal than the one the project's token reaches now, or holds a malformed id. An email id means something only inside its own portal.", func() { Example(0) })
	Attribute("emails_truncated", Boolean, "True whenever the project has recorded more than 50 HubSpot campaigns (deleted ones included): only the 50 most recently recorded (and their A/B variants) are checked, and any unchecked email — even one recorded long ago, since a draft can be sent late — could have been sent inside the window, so the totals may omit it.", func() { Example(false) })
	Required("days", "emails", "action_items", "totals", "emails_checked", "emails_not_sent_in_window",
		"emails_unattributable", "emails_truncated")
	Example(map[string]any{
		"days": 30, "emails": []map[string]any{hubspotMonitorEmailExample()},
		"action_items": hubspotMonitorActionItemsExample(), "totals": hubspotMonitorTotalsExample(),
		"metrics_as_of": "2026-10-08T14:30:00Z", "metrics_window_start": "2026-09-09", "metrics_window_end": "2026-10-08",
		"emails_checked": 3, "emails_not_sent_in_window": 2, "emails_unattributable": 0, "emails_truncated": false,
	})
})

// MicrosoftAdsKeywords is the Microsoft Advertising keyword read, scoped to the project's OWN
// campaigns. Its rows are the Google read's row type, GoogleAdsKeyword, unchanged, so one keyword
// table renders both platforms and acts on both through the same (ad_group_id, criterion_id)
// handle — for Microsoft, criterion_id is the numeric KeywordId and ad_group_id the numeric
// AdGroupId. The four envelope fields Google's carries are repeated rather than extended (no
// other type here uses Extend), and three are added because the rows come from a SAVED
// asynchronous report rather than a live query: metrics_as_of and metrics_pending exactly as the
// account monitor publishes them, and conversions_complete.
var MicrosoftAdsKeywords = Type("microsoft-ads-keywords", func() {
	// The Microsoft-specific subset, as on the request: the read refuses yesterday and
	// last_14_days, so the response can never carry them and must not advertise them.
	Attribute("window", String, "The reporting window these counters cover", microsoftKeywordsWindowEnum)
	Attribute("rows", ArrayOf(GoogleAdsKeyword), "Keyword rows from the last finished Microsoft keyword report that covers every campaign this project owns, ordered by impressions descending and capped — see `truncated`. criterion_id is the Microsoft KeywordId and ad_group_id its AdGroupId. cost_micros is Microsoft's Spend (account currency, no FX) times 10^6; ctr is clicks/impressions. Empty while no such report has finished (metrics_as_of absent).")
	Attribute("row_count", Int, "How many rows are in `rows`.", func() { Example(50) })
	Attribute("truncated", Boolean, "True when this project's campaigns have more keywords than were returned. The rows are the TOP ones by impressions, not the project's full keyword set.", func() { Example(false) })
	Attribute("metrics_as_of", String, "When the Microsoft report these rows come from was requested (not when it was collected, which can be later). Microsoft builds keyword reports asynchronously in minutes, so the service serves the last finished report and builds the next one between requests. ABSENT when no finished report covers every campaign this project now owns — the first read, or the first after a campaign was added — and `rows` is then empty rather than a partial picture.", func() {
		Format(FormatDateTime)
		Example("2026-10-05T14:30:00Z")
	})
	Attribute("metrics_pending", Boolean, "True while a newer Microsoft report is building, so a later read will return newer rows (or the first ones, when metrics_as_of is absent).", func() { Example(false) })
	Attribute("conversions_complete", Boolean, "False when Microsoft reported no conversion count (a blank ConversionsQualified cell — typically an account without Universal Event Tracking) for at least one returned row; those rows carry conversions 0, which then is NOT a measurement. Do not compute CPA from them.", func() { Example(true) })
	Attribute("data_incomplete", Boolean, "True when Microsoft flagged the served report's data as potentially incomplete (\"Potential Incomplete Data\" — the window's last day, usually today, may still be aggregating): its counters may still rise. False when no report is served.", func() { Example(true) })
	Required("window", "rows", "row_count", "truncated", "metrics_pending", "conversions_complete", "data_incomplete")
})

// MicrosoftAdsAudienceBucket is one (age group, gender) bucket of the Microsoft audience read,
// summed over the project's own campaigns. A Microsoft-named type rather than Meta's bucket: there
// is ONE breakdown here (Microsoft's age/gender report carries both values on every row), so no
// `dimension` discriminator is needed and both labels are always present.
var MicrosoftAdsAudienceBucket = Type("microsoft-ads-audience-bucket", func() {
	Attribute("age_group", String, "Microsoft's AgeGroup, verbatim (documented values 13-17, 18-24, 25-34, 35-49, 50-64, 65+; any other value Microsoft reports, such as an unknown bucket, is passed through rather than dropped).", func() { Example("25-34") })
	Attribute("gender", String, "Microsoft's Gender, verbatim (documented as male or female; any other value Microsoft reports is passed through rather than dropped).", func() { Example("Female") })
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(12840) })
	Attribute("clicks", Int64, "Clicks over the window", func() { Example(742) })
	Attribute("cost_micros", Int64, "Spend over the window in micro-units of the ad account's own currency (Microsoft's Spend times 10^6). This service performs no FX conversion and does not know the currency.", func() { Example(3120000) })
	Attribute("ctr", Float64, "Clicks/Impressions as a fraction, 0 when Impressions is 0", func() { Example(0.0578) })
	Required("age_group", "gender", "impressions", "clicks", "cost_micros", "ctr")
	Example(map[string]any{
		"age_group":   "25-34",
		"gender":      "Female",
		"impressions": 12840,
		"clicks":      742,
		"cost_micros": 3120000,
		"ctr":         0.0578,
	})
})

// MicrosoftAdsAudience is the Microsoft Advertising age/gender audience read, scoped to the
// project's OWN campaigns and served from a saved asynchronous AgeGenderAudienceReportRequest,
// exactly as MicrosoftAdsKeywords is served from a saved keyword report. The envelope is the Meta
// audience read's (window, buckets, bucket_count) plus the saved-report facts the keyword read
// publishes (metrics_as_of, metrics_pending, data_incomplete).
//
// There is NO device dimension (the report has none — a device breakdown would need a second
// report), NO conversions (not requested; the keyword read carries them), and NO account_currency
// (the report carries no currency column and this service does not read the account's).
var MicrosoftAdsAudience = Type("microsoft-ads-audience", func() {
	Attribute("window", String, "The reporting window these counters cover", microsoftKeywordsWindowEnum)
	Attribute("buckets", ArrayOf(MicrosoftAdsAudienceBucket), "One bucket per (age_group, gender), summed over the campaigns this project owns, from the last finished Microsoft age/gender report that covers every one of them; ordered by impressions descending. Every bucket covers a disjoint slice of the same traffic, so counters may be totalled across buckets. Empty while no such report has finished (metrics_as_of absent).", func() {
		Example([]map[string]any{
			{"age_group": "25-34", "gender": "Female", "impressions": 12840, "clicks": 742, "cost_micros": 3120000, "ctr": 0.0578},
			{"age_group": "35-49", "gender": "Male", "impressions": 9310, "clicks": 401, "cost_micros": 1985000, "ctr": 0.0431},
		})
	})
	Attribute("bucket_count", Int, "How many buckets are in `buckets`.", func() { Example(2) })
	Attribute("metrics_as_of", String, "When the Microsoft report these buckets come from was requested (not when it was collected). ABSENT when no finished report covers every campaign this project now owns — the first read, or the first after a campaign was added — and `buckets` is then empty rather than a partial picture.", func() {
		Format(FormatDateTime)
		Example("2026-10-07T14:30:00Z")
	})
	Attribute("metrics_pending", Boolean, "True while a newer Microsoft report is building, so a later read will return newer buckets (or the first ones, when metrics_as_of is absent).", func() { Example(false) })
	Attribute("data_incomplete", Boolean, "True when Microsoft flagged the served report's data as potentially incomplete (the window's last day may still be aggregating): its counters may still rise. False when no report is served.", func() { Example(false) })
	Required("window", "buckets", "bucket_count", "metrics_pending", "data_incomplete")
	// A composite example, for PlatformCampaignResolution's reason: Goa's synthesised one would
	// repeat one bucket and keep bucket_count's scalar, contradicting itself.
	Example(map[string]any{
		"window": "last_30_days",
		"buckets": []map[string]any{
			{"age_group": "25-34", "gender": "Female", "impressions": 12840, "clicks": 742, "cost_micros": 3120000, "ctr": 0.0578},
			{"age_group": "35-49", "gender": "Male", "impressions": 9310, "clicks": 401, "cost_micros": 1985000, "ctr": 0.0431},
		},
		"bucket_count":    2,
		"metrics_as_of":   "2026-10-07T14:30:00Z",
		"metrics_pending": false,
		"data_incomplete": false,
	})
})

// microsoftKeywordsWindowEnum is the subset of metricsWindowEnum the Microsoft keyword read can
// serve: the windows the Microsoft client maps to an explicit UTC date range (reportDateRange).
// `yesterday` and `last_14_days` have no mapping there, so they are refused by the decoder here
// rather than reaching a runtime 400 the design did not declare.
func microsoftKeywordsWindowEnum() {
	Enum("today", "last_7_days", "last_30_days", "this_month", "last_month")
}

// ─── Connection service ───

// localCampaignRefMethod declares a DB-only campaign-ref method for a platform whose ids are
// not Google's int64 decimal: resolve-meta-ads-campaign, resolve-reddit-ads-campaign,
// resolve-twitter-ads-campaign and resolve-linkedin-ads-campaign (LFXV2-2665). Same payload shape, result type, error set, auth
// and HTTP shape as resolve-microsoft-ads-campaign — only the id rule, its example and the
// prose differ. The Google and Microsoft methods are left as written so their contract is
// byte-identical; the service mirrors each id rule (internal/service/connection_keywords.go).
//
// cardinality is the platform's own `matches` sentence: it depends on that platform's binding
// index (000042/000043 global; 000044-000046 per ad account), so it is passed per call rather
// than stated once for all.
func localCampaignRefMethod(method, platformName, slug, idPattern string, idMaxLen int, idDesc, idExample, cardinality string) {
	Method(method, func() {
		Description("Resolve one " + platformName + " campaign id to this service's own campaign and brief. " +
			"The " + platformName + " twin of resolve-microsoft-ads-campaign: same payload shape, result and errors. " +
			"A pure READ of this service's own tables: " + platformName + " is never contacted, no connection is " +
			"resolved, and nothing is mutated. Scoped to the project's own campaigns by the same " +
			"`project_id` predicate, so it cannot answer whether ANOTHER project holds a given id. " +
			"**An unowned id is 200 with an empty `matches`, not 404.** " +
			cardinality +
			"A malformed id is refused with 400 before any lookup. " +
			"Not a list endpoint under rule 3: a keyed lookup for one supplied id.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("platform_campaign_id", String, idDesc, func() {
				Pattern(idPattern)
				MaxLength(idMaxLen)
				Example(idExample)
			})
			Required("project_id", "platform_campaign_id")
		})
		Result(PlatformCampaignResolution)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		// The same 503 as the Google and Microsoft methods: resolveBackendWithOrch refuses while
		// storage and the orchestrator are not wired, which in no-database mode lasts for the
		// life of the process.
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/" + slug + "/campaign-ref")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("platform_campaign_id")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
}

var _ = Service("lfx-v2-campaign-service-connections", func() {
	Description("Manage a project's singleton, per-provider ad-platform connections.")

	Security(JWTAuth)

	connectionMethods("google-ads", "Google Ads", GoogleAdsConnectionConfig, GoogleAdsCredentials, GoogleAdsConnection)
	connectionMethods("linkedin-ads", "LinkedIn Ads", LinkedInAdsConnectionConfig, LinkedInAdsCredentials, LinkedInAdsConnection)
	connectionMethods("meta-ads", "Meta Ads", MetaAdsConnectionConfig, MetaAdsCredentials, MetaAdsConnection)
	connectionMethods("reddit-ads", "Reddit Ads", RedditAdsConnectionConfig, RedditAdsCredentials, RedditAdsConnection)
	connectionMethods("twitter-ads", "X/Twitter Ads", TwitterAdsConnectionConfig, TwitterAdsCredentials, TwitterAdsConnection)
	connectionMethods("microsoft-ads", "Microsoft Ads", MicrosoftAdsConnectionConfig, MicrosoftAdsCredentials, MicrosoftAdsConnection)
	connectionMethods("hubspot", "HubSpot", HubSpotConnectionConfig, HubSpotCredentials, HubSpotConnection)

	// Account discovery is declared per provider rather than inside connectionMethods:
	// only providers whose dispatcher implements the AccountLister interface have one, and
	// a generated method for a provider that cannot answer it would be a 400 by
	// construction.
	//
	// Google Ads, Meta, LinkedIn, Microsoft, X and — as of LFXV2-2665 — Reddit have one
	// (list-reddit-ads-accounts, below; reddit.ListAdAccounts behind RedditDispatcher's
	// ListAccounts). Reddit's account_id is still Required on its connection config, so a
	// Reddit connection is not credentials-first: discovery helps an operator choose the id
	// to store, it does not let the connection be created without one. Do not add a method
	// here for a provider without the dispatcher side — the endpoint would exist and always
	// fail.
	Method("list-google-ads-accounts", func() {
		Description("Enumerate the Google Ads ad accounts accessible via the stored connection credential.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(func() {
			// The example lives on the METHOD's result, not on the shared element type.
			// Goa fabricates lorem-ipsum ("Iste et aspernatur delectus.") for any attribute
			// left without one, so removing the type-level example did not stop an example
			// being published — it only stopped a TRUE one being published. Anchoring it
			// here gives each provider its own id format without splitting the element type,
			// which the shared listAccounts handler depends on.
			Attribute("accounts", ArrayOf(AccessibleAccount), func() {
				Example([]map[string]any{
					{"id": "8666746580", "label": "Linux Foundation"},
					{"id": "1234567890", "label": "CNCF"},
				})
			})
			Required("accounts")
		})
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-google-ads/accounts")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("get-google-ads-keywords", func() {
		Description("Read Google Ads keyword performance for this project's own campaigns, live from the " +
			"platform. Scoped to the campaigns this service holds for the project, NOT to the connected ad " +
			"account: the Google Ads customer is shared across foundations, so an account-wide read would " +
			"return other projects' keywords. A pure read-through — nothing is persisted, and this service " +
			"stores no keyword of its own. Rows are the TOP keywords by impressions over the window, capped; " +
			"`truncated` reports whether the project's campaigns hold more. The returned " +
			"criterion_id/ad_group_id pairs are the handles the keyword-actions endpoint takes.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("window", String, "Platform-agnostic reporting window; defaults to last_30_days when omitted", metricsWindowEnum)
			Required("project_id")
		})
		Result(GoogleAdsKeywords)
		Error("NotFound", NotFoundError, "Resource not found")
		// authErrors() rather than a hand-listed BadRequest: it also declares Unauthorized,
		// which every bearerToken() method must carry or a refused token encodes as a 500.
		authErrors()
		Error("Conflict", ConflictError, "Conflict")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/google-ads/keywords")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("window")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("get-google-ads-audience", func() {
		Description("Read Google Ads audience demographics — age, gender and device, or the breakdowns named in " +
			"`dimensions`, which adds country, hour of day and day of week (#1043) — for this project's " +
			"own campaigns, live from the platform. Scoped to the campaigns this service holds for the " +
			"project, NOT to the connected ad account, which is a Google Ads customer shared across " +
			"foundations. A pure read-through; nothing is persisted. The " +
			"breakdowns read are returned in one array discriminated by `dimension`. Each breakdown covers the " +
			"SAME traffic independently, so impressions must be totalled within a dimension, never across " +
			"them; country can total less: geographic_view has no row for traffic Google could not place in a country. Google's UNDETERMINED/UNKNOWN buckets are returned as-is rather than dropped: they are " +
			"real unattributed traffic, and hiding them would make the buckets silently under-sum.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("window", String, "Platform-agnostic reporting window; defaults to last_30_days when omitted", metricsWindowEnum)
			Attribute("dimensions", ArrayOf(String, func() {
				Enum("age", "gender", "device", "country", "hour", "day_of_week")
			}), "The breakdowns to read, 1 to 6 distinct values; repeat the parameter for several. The buckets come back grouped by dimension in this order. Omitted means age, gender, device, exactly as before; an unknown or repeated value, including an empty `dimensions=`, is 400. country is geographic_view.country_criterion_id (a geo target constant id, e.g. 2840); hour is segments.hour (0-23, the account's time zone); day_of_week is segments.day_of_week (e.g. MONDAY).", func() {
				// No MinLength: Goa would apply it to an omitted parameter too (nil has length 0),
				// refusing the default read. An empty list is refused by the service instead.
				MaxLength(6)
				Example([]string{"country", "hour"})
			})
			Required("project_id")
		})
		Result(GoogleAdsAudience)
		Error("NotFound", NotFoundError, "Resource not found")
		// authErrors() rather than a hand-listed BadRequest: it also declares Unauthorized,
		// which every bearerToken() method must carry or a refused token encodes as a 500.
		authErrors()
		Error("Conflict", ConflictError, "Conflict")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/google-ads/audience")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("window")
			Param("dimensions")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	// Create-form lookups (design/google_ads_lookups.go): the geo target, user-list,
	// conversion-action, audience and shared negative keyword list pickers.
	googleAdsLookupMethods()
	metaAdsLookupMethods()
	redditAdsLookupMethods()
	twitterAdsLookupMethods()
	microsoftAdsLookupMethods()

	Method("get-meta-ads-audience", func() {
		Description("Read Meta audience insights — by default age and gender (one combined breakdown) and placement " +
			"(publisher_platform and platform_position); `dimensions` picks the breakdowns instead (#1003) — for this project's own campaigns, live from the " +
			"Meta Marketing API Insights edge of the connected ad account. Scoped to the campaigns this " +
			"service holds for the project, NOT to the ad account: the request filters on those campaign " +
			"ids and every returned row is checked against them, because the account is shared across " +
			"foundations. A pure read-through; nothing is persisted. A project with no Meta campaigns of " +
			"its own receives an empty `buckets` array and Meta is not contacted. Every breakdown read must load " +
			"or the request fails (503): each covers the same traffic independently, and one presented " +
			"without the others is a partial picture. Spend is in the account's own currency " +
			"(`account_currency`); no FX conversion is performed. There is no conversions counter: Meta " +
			"reports conversions only as per-action-type entries, not as one scalar.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("window", String, "Platform-agnostic reporting window; defaults to last_30_days when omitted", metricsWindowEnum)
			Attribute("dimensions", ArrayOf(String, func() {
				Enum("age_gender", "placement", "country", "region", "device", "hour")
			}), "The breakdowns to read, 1 to 3 distinct values; repeat the parameter for several. The buckets come back grouped by dimension in this order. Omitted means age_gender, placement. An empty, repeated or unknown value, or more than 3, is 400 before any credential is looked up. hour is the hour of the day in the ad account's time zone, summed over the window.", func() {
				// No MinLength: Goa would apply it to an omitted parameter too (nil has length 0),
				// refusing the default read. An empty list is refused by the service instead.
				MaxLength(3)
				Example([]string{"age_gender", "placement"})
			})
			Required("project_id")
		})
		Result(MetaAdsAudience)
		Error("NotFound", NotFoundError, "Resource not found")
		// authErrors() rather than a hand-listed BadRequest: it also declares Unauthorized,
		// which every bearerToken() method must carry or a refused token encodes as a 500.
		authErrors()
		Error("Conflict", ConflictError, "Conflict")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/meta-ads/audience")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("window")
			Param("dimensions")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("get-twitter-ads-audience", func() {
		Description("Read X (Twitter) Ads audience insights — age, gender and device platform — for this " +
			"project's own campaigns, live from the X Ads API on the connected ad account. Scoped to the " +
			"campaigns this service holds for the project, NOT to the ad account: the stats requests name " +
			"those campaign ids and every returned row is checked against them, because the account is " +
			"shared across foundations. X serves segmented stats ONLY through its asynchronous stats-jobs " +
			"API, so one read creates one job per segmentation per 20 campaigns (at most 40 campaigns), " +
			"waits for them inside the request and downloads the results; nothing is persisted. A project " +
			"with no X campaigns of its own receives an empty `buckets` array and X is not contacted. The " +
			"window NAMES are the X metrics read's — today, yesterday or the last 7 days including today — " +
			"but the days are taken on the ad ACCOUNT's calendar (its timezone), whereas the metrics read " +
			"uses UTC days, so on a non-UTC account the two cover different instants and their totals are " +
			"not directly comparable; longer windows are refused (400). Identical reads are shared and " +
			"successful results reused for a few minutes, and at most one read per ad account runs at a " +
			"time per service instance, because each read holds stats-job slots on an account shared across " +
			"foundations; the account's budget of outstanding stats jobs is shared by every instance through " +
			"the database, so any instance serves the read, and a read the database cannot budget is refused " +
			"(503, retry) before X is contacted. " +
			"`all_counters_null` flags segment rows that carried no measurement. All three segmentations must load or " +
			"the request fails (503). Billed charge is in the account's own currency (`account_currency`); " +
			"no FX conversion is performed. There is no conversions counter. Disabled (400 not supported) " +
			"unless TWITTER_METRICS_ENABLED is \"true\", like the X account monitor that shares the " +
			"stats-jobs contract.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("window", String, "Reporting window; defaults to last_7_days when omitted. X windows only: longer ones are refused.", twitterAudienceWindowEnum)
			Required("project_id")
		})
		Result(TwitterAdsAudience)
		Error("NotFound", NotFoundError, "Resource not found")
		// authErrors() rather than a hand-listed BadRequest: it also declares Unauthorized,
		// which every bearerToken() method must carry or a refused token encodes as a 500.
		authErrors()
		Error("Conflict", ConflictError, "Conflict")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/twitter-ads/audience")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("window")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	// The LinkedIn audience read (LFXV2-2665) is declared in design/linkedin_audience.go.
	linkedInAdsAudienceMethod()
	// The LinkedIn picker reads (#552) are declared in design/linkedin_lookups.go.
	linkedInAdsLookupMethods()
	// The LinkedIn audience forecast (#985) is declared in design/linkedin_audience_forecast.go.
	linkedInAdsAudienceForecastMethod()
	// The Meta audience estimate (#1128) is declared in design/meta_audience_estimate.go.
	metaAdsAudienceEstimateMethod()
	// The Meta Instant Form create (#1149) is declared in design/meta_lead_form_create.go.
	metaAdsLeadFormCreateMethod()
	// The Meta custom audience create (#1207) is declared in design/meta_custom_audience_create.go.
	metaAdsCustomAudienceCreateMethod()
	// Sending conversion events to Meta (#1211) is declared in design/meta_conversion_events.go.
	metaAdsConversionEventsMethod()

	// Sending conversion events to Reddit (#1213) is declared in design/reddit_conversion_events.go.
	redditAdsConversionEventsMethod()

	// Making and changing Reddit customer lists (#1214) is declared in design/reddit_customer_lists.go.
	redditAdsCustomerListMethods()
	linkedInAdsLeadFormCreateMethod()
	linkedInAdsConversionCreateMethod()

	Method("get-microsoft-ads-keywords", func() {
		Description("Read Microsoft Advertising keyword performance for this project's own campaigns, in " +
			"the same row shape as get-google-ads-keywords. Scoped to the campaigns this service holds for " +
			"the project, NOT to the connected ad account, and read from the project's OWN connection only " +
			"(never the LF system account). Microsoft serves keyword performance only through its " +
			"asynchronous Reporting service, which takes minutes, so rows come from the last finished " +
			"report — see metrics_as_of and metrics_pending — while the next one builds; the first read " +
			"returns no rows with metrics_pending=true. A report is served only while it covers every " +
			"campaign the project owns. Saved reports are cached platform data. Off (400, not supported) " +
			"unless MICROSOFT_METRICS_ENABLED is true. Age/gender audience demographics are served by get-microsoft-ads-audience.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("window", String, "Reporting window; defaults to last_30_days when omitted. yesterday and last_14_days are not available on Microsoft.", microsoftKeywordsWindowEnum)
			Required("project_id")
		})
		Result(MicrosoftAdsKeywords)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Conflict", ConflictError, "Conflict")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/microsoft-ads/keywords")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("window")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("get-microsoft-ads-audience", func() {
		Description("Read Microsoft Advertising audience demographics — one bucket per (age group, gender) — " +
			"for this project's own campaigns. Scoped to the campaigns this service holds for the project, NOT " +
			"to the connected ad account, and read from the project's OWN connection only (never the LF system " +
			"account). Microsoft serves demographics only through its asynchronous Reporting service " +
			"(AgeGenderAudienceReportRequest), so buckets come from the last finished report — see " +
			"metrics_as_of and metrics_pending — while the next one builds; the first read returns no buckets " +
			"with metrics_pending=true. A report is served only while it covers every campaign the project " +
			"owns. A project with no Microsoft campaigns of its own receives an empty `buckets` array and " +
			"Microsoft is not contacted. There is NO device breakdown: Microsoft's age/gender report has no " +
			"device dimension. Spend is in the account's own currency; no FX conversion is performed. Off " +
			"(400, not supported) unless MICROSOFT_METRICS_ENABLED is true.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("window", String, "Reporting window; defaults to last_30_days when omitted. yesterday and last_14_days are not available on Microsoft.", microsoftKeywordsWindowEnum)
			Required("project_id")
		})
		Result(MicrosoftAdsAudience)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("Conflict", ConflictError, "Conflict")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/microsoft-ads/audience")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("window")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("get-reddit-ads-audience", func() {
		Description("Read Reddit Ads audience insights — by default gender, country and community (subreddit), the " +
			"Reddit Ads API v3 report breakdowns GENDER, COUNTRY and COMMUNITY — for this project's own " +
			"campaigns, live from POST /ad_accounts/{id}/reports on the connected ad account. `dimensions` " +
			"(repeat the parameter, 1 to 3 distinct values) picks the breakdowns instead: gender, country, " +
			"community, placement (PLACEMENT: FEED or COMMENTS_PAGE), region (REGION: a US state or UK country), " +
			"dma (DMA: a designated market area code), interest (INTEREST) or date (DATE: a daily trend, one " +
			"bucket per UTC day of the window that Reddit reported delivery for, oldest first; days with no rows are " +
			"absent, not zero; the day also in the bucket's `date`), ad_group (AD_GROUP_ID: one bucket per ad group, " +
			"its value the ad group id) or ad (AD_ID: one bucket per ad, its value the ad id); omitted means gender, country, " +
			"community. A repeated, unknown or empty value, or more than 3, is 400 before any credential is " +
			"looked up; placement, region, dma and interest are 400 (not supported) unless " +
			"REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED is \"true\", and date unless " +
			"REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED is \"true\", and ad_group and ad unless " +
			"REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED is \"true\". A date row whose day is missing, null, not " +
			"YYYY-MM-DD or outside the window, or an ad_group or ad row whose id is missing, null or not a Reddit id, " +
			"fails the read (503). Reddit offers no AGE breakdown, so there is " +
			"no age dimension, and OS_TYPE is a breakdown Reddit does not echo as a report field, so there is " +
			"no OS dimension. The credential follows the account monitor's rule (#705), " +
			"keyed on the ad account the project's campaigns record they were created under: the project's own " +
			"connection when it is configured for that account, else the LF system connection when THAT is, else the " +
			"project's own connection again (its campaigns are then 409 as created under another account); with no " +
			"connection of its own and the LF system connection on another account, 404 before Reddit is contacted. " +
			"Campaigns that record two or more ad accounts are 409 before any credential is looked up, whatever their " +
			"order. The read uses that connection's bound ad account only, scoped to the campaigns this " +
			"service holds for the project: one report per campaign per breakdown, each filtered to that " +
			"campaign (campaign:id==<id>) with every returned row checked against it. A campaign that does not record " +
			"which ad account it was created under is 409 (re-dispatch it). At most 8 campaigns (more is 409). Every " +
			"report request — each page and each 429 retry — first takes a slot in the ad account's per-process " +
			"reporting budget (45 per 60 seconds of Reddit's documented 60, at most 24 of them for this read, shared " +
			"with the Reddit metrics read and account monitor); a read that cannot get its slots before its deadline " +
			"is 503 with nothing partial. Identical concurrent reads share one upstream read, and a successful read " +
			"is reused for 60 seconds within the same UTC day. " +
			"A pure read-through; nothing is persisted. A project with no Reddit campaigns of its own receives " +
			"an empty `buckets` array and Reddit is not contacted. Every requested breakdown must load or the " +
			"request fails (503): each covers the same traffic independently, and one presented without the " +
			"others is a partial picture. A cached read is reused only for the same dimensions in the same order. Spend is in the account's own currency; no FX conversion is " +
			"performed. There is no conversions counter. Disabled (400 not supported) unless " +
			"REDDIT_METRICS_ENABLED is \"true\", like the Reddit metrics reads that share the reporting " +
			"contract.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("window", String, "Reporting window; defaults to last_30_days when omitted. yesterday and last_14_days are not available on Reddit.", redditAudienceWindowEnum)
			Attribute("dimensions", ArrayOf(String, func() {
				Enum("gender", "country", "community", "placement", "region", "dma", "interest", "date", "ad_group", "ad")
			}), "The breakdowns to read, 1 to 3 distinct values; repeat the parameter for several. The buckets come back grouped by dimension in this order. Omitted means gender, country, community. placement, region, dma and interest are refused (400 not supported) unless REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED is \"true\"; date (a daily trend) unless REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED is \"true\"; ad_group and ad (results per ad group or ad) unless REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED is \"true\".", func() {
				// No MinLength: Goa would apply it to an omitted parameter too (nil has length 0),
				// refusing the default read. An empty list is refused by the service instead.
				MaxLength(3)
				Example([]string{"gender", "country", "community"})
			})
			Required("project_id")
		})
		Result(RedditAdsAudience)
		Error("NotFound", NotFoundError, "Resource not found")
		// authErrors() rather than a hand-listed BadRequest: it also declares Unauthorized,
		// which every bearerToken() method must carry or a refused token encodes as a 500.
		authErrors()
		Error("Conflict", ConflictError, "Conflict")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/reddit-ads/audience")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("window")
			Param("dimensions")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("get-reddit-ads-keywords", func() {
		Description("Read Reddit Ads keyword performance — the Reddit Ads API v3 report breakdown KEYWORD — for " +
			"this project's own campaigns, live from POST /ad_accounts/{id}/reports on the connected ad account: " +
			"one row per (campaign, keyword) with impressions, clicks, cost_micros and ctr, ranked by impressions " +
			"and capped at 50 (`truncated`). Reddit reports the keyword TEXT only — no keyword id, match type or " +
			"status — so the rows are READ-ONLY; act on a keyword through get-keyword-targeting / " +
			"remove-keyword-targeting. Same trust boundary, limits and failure behaviour as get-reddit-ads-audience: " +
			"the account monitor's credential rule (#705; campaigns recording two or more ad accounts are 409 before any " +
			"credential is looked up) and that connection's bound ad account only, one report per campaign filtered to " +
			"it (campaign:id==<id>) with every row checked against it, at most 8 campaigns (more is 409), nothing " +
			"persisted, 503 with no partial rows on any untrustworthy response. A project with no Reddit campaigns " +
			"of its own receives empty `rows` and Reddit is not contacted. Disabled (400 not supported) unless " +
			"REDDIT_METRICS_ENABLED is \"true\".")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("window", String, "Reporting window; defaults to last_30_days when omitted. yesterday and last_14_days are not available on Reddit.", redditAudienceWindowEnum)
			Required("project_id")
		})
		Result(RedditAdsKeywords)
		Error("NotFound", NotFoundError, "Resource not found")
		// authErrors() rather than a hand-listed BadRequest: it also declares Unauthorized,
		// which every bearerToken() method must carry or a refused token encodes as a 500.
		authErrors()
		Error("Conflict", ConflictError, "Conflict")
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/reddit-ads/keywords")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("window")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("resolve-google-ads-campaign", func() {
		Description("Resolve one Google Ads campaign id to this service's own campaign and brief. " +
			"A caller holding a keyword row has the PLATFORM's numeric campaign id; every mutation " +
			"route here is keyed by this service's campaign UUID under its brief. Nothing else " +
			"bridges the two, so a keyword table cannot act on its own rows without this. " +
			"A pure READ: it enumerates nothing and mutates nothing, and it is scoped to the " +
			"project's own campaigns by the same `project_id` predicate the keyword and audience " +
			"reads use — so it cannot be used to discover whether ANOTHER project owns a given " +
			"upstream id, which on a shared ad account is the question that must not be answerable. " +
			"**An unowned id is 200 with an empty `matches`, not 404.** The project genuinely owning " +
			"no such campaign is an answer the caller acts on by refusing the action, and it must be " +
			"distinguishable from the route or the project being wrong, which is what a 404 would say. " +
			"**`matches` is an array, but a valid database can never return more than one entry.** Migration 000020's `uq_campaigns_platform_campaign_live` is a UNIQUE index on (platform, platform_campaign_id) over every live Google Ads row, and it is global rather than per-project — so scoping to a project can only narrow one row to zero or one. The array is DEFENSIVE against that invariant lapsing (a dropped index, a narrowed predicate, a platform added to this read but not to the index), not a claim that duplicates occur: a single-ref contract would force some layer to pick a row, and picking would mutate a campaign nobody named. A caller receiving more than one must refuse rather than choose. " +
			"This is NOT a list endpoint under rule 3: it is a keyed lookup returning the matches " +
			"for one supplied id, with no collection, pagination or filtering.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			// Digits-only for the same reason KeywordActionInput's ids are: the value is a
			// Google Ads campaign id, and admitting a non-numeric one only moves its refusal
			// to a place that classifies it less clearly.
			Attribute("platform_campaign_id", String, "The Google Ads campaign id to resolve. Digits only, no leading zero, and within int64.", func() {
				// No leading zero, and 1-19 digits. The column is TEXT, so "007" and "7" are
				// different rows: a leading-zero spelling of a real id matches nothing and comes
				// back as a 200 "unowned" answer, which reads as "this campaign is not yours"
				// rather than "that is not an id". "0" is not a Google Ads id either.
				Pattern(`^[1-9][0-9]{0,18}$`)
				MaxLength(19)
				Example("24183781329")
			})
			Required("project_id", "platform_campaign_id")
		})
		Result(PlatformCampaignResolution)
		Error("NotFound", NotFoundError, "Resource not found")
		// authErrors() rather than a hand-listed BadRequest: it also declares Unauthorized,
		// which every bearerToken() method must carry or a refused token encodes as a 500.
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		// Declared even though this method contacts no platform: `resolveBackendWithOrch`
		// returns a 503 until storage and the orchestrator are wired. That is USUALLY cold
		// start, and retrying is then right — but NOT always: in the supported no-database mode
		// NewContainer leaves both nil deliberately, so these routes stay mounted and answer
		// this same 503 for the life of the process. A caller must read it as "not available
		// yet", never as a promise that waiting will clear it. An undeclared error is encoded as
		// a 500 by the generated encoder, so a caller would otherwise see an opaque failure.
		//
		// A storage FAULT is separately a 500, not this — that one is a fault in a service that
		// is up, and retrying does not help. Cold start is the only 503 here.
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/google-ads/campaign-ref")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("platform_campaign_id")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	// The Microsoft Advertising twin of resolve-google-ads-campaign, with the same payload, the
	// same result type and the same error set. A separate method rather than a platform path
	// parameter on the Google route, so that route — its path, operation id, generated client and
	// HTTPRoute/RuleSet entries — stays byte-identical for the callers already using it.
	Method("resolve-microsoft-ads-campaign", func() {
		Description("Resolve one Microsoft Advertising campaign id to this service's own campaign and brief. " +
			"The Microsoft twin of resolve-google-ads-campaign: a caller holding a row from " +
			"get-microsoft-ads-keywords has Microsoft's numeric CampaignId, while apply-keyword-actions " +
			"and add-negative-keywords are keyed by this service's campaign UUID under its brief. " +
			"A pure READ of this service's own tables: Microsoft is never contacted, no connection is " +
			"resolved, and nothing is mutated. Scoped to the project's own campaigns by the same " +
			"`project_id` predicate, so it cannot answer whether ANOTHER project holds a given id. " +
			"**An unowned id is 200 with an empty `matches`, not 404.** " +
			"**`matches` CAN hold more than one entry here, unlike Google:** Microsoft campaign ids are " +
			"minted per ad account, so migration 000044's unique index allows one live row per (campaign " +
			"id, ad account) rather than per id, and a project whose connection was re-pointed between " +
			"accounts can hold one row per account for the same id — plus legacy rows that record no " +
			"account, which the index does not constrain. A caller receiving more than one must refuse " +
			"rather than choose. " +
			"Not a list endpoint under rule 3: a keyed lookup for one supplied id.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			// Same bound as the Google method: a Microsoft CampaignId is a `long`, so the
			// int64 decimal rule is exactly right, and a non-canonical spelling would only
			// come back as a confident "not yours".
			Attribute("platform_campaign_id", String, "The Microsoft Advertising campaign id to resolve. Digits only, no leading zero, and within int64.", func() {
				Pattern(`^[1-9][0-9]{0,18}$`)
				MaxLength(19)
				Example("413296582")
			})
			Required("project_id", "platform_campaign_id")
		})
		Result(PlatformCampaignResolution)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		// The same 503 as the Google method, for the same reason: resolveBackendWithOrch
		// refuses while storage and the orchestrator are not wired, which in no-database mode
		// lasts for the life of the process.
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/microsoft-ads/campaign-ref")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("platform_campaign_id")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	// Meta, Reddit and X twins of resolve-microsoft-ads-campaign (LFXV2-2665). Each id rule
	// mirrors the platform package's ValidateCampaignID, which the service applies too so a
	// non-HTTP caller gets the same 400.
	localCampaignRefMethod("resolve-meta-ads-campaign", "Meta", "meta-ads",
		`^[1-9][0-9]{0,31}$`, 32,
		"The Meta campaign id to resolve. Digits only, no leading zero, at most 32 digits.",
		"120210000000000001",
		"**`matches` holds at most one entry in a valid database:** campaign ids on this platform are "+
			"globally unique, and migration 000043's unique index allows one live row per id across every "+
			"project. The array shape is kept for parity with the other campaign-ref methods; a caller "+
			"receiving more than one (an invalid database) must still refuse rather than choose. ")
	localCampaignRefMethod("resolve-reddit-ads-campaign", "Reddit", "reddit-ads",
		`^[A-Za-z0-9_]+$`, 64,
		"The Reddit campaign id to resolve. Letters, digits and underscores, at most 64 characters.",
		"1234567890123456789",
		"**`matches` CAN hold more than one entry:** migration 000045's unique index allows one live "+
			"row per (campaign id, ad account), so a project whose connection was re-pointed between "+
			"accounts can hold one row per account for the same id — plus legacy rows that record no "+
			"account, which the index does not constrain. A caller receiving more than one must refuse "+
			"rather than choose. ")
	localCampaignRefMethod("resolve-twitter-ads-campaign", "X/Twitter", "twitter-ads",
		`^[A-Za-z0-9]+$`, 64,
		"The X/Twitter campaign id to resolve. Letters and digits, at most 64 characters.",
		"8wxyz",
		"**`matches` CAN hold more than one entry:** migration 000046's unique index allows one live "+
			"row per (campaign id, ad account), so a project whose connection was re-pointed between "+
			"accounts can hold one row per account for the same id — plus legacy rows that record no "+
			"account, which the index does not constrain. A caller receiving more than one must refuse "+
			"rather than choose. ")
	// LinkedIn joined the twins in LFXV2-2665. A LinkedIn campaign id is a `long`: the Pattern is
	// its shape, and linkedin.ValidateCampaignID (applied by the service) adds the int64 range a
	// regexp cannot state — internal/apivalidation pins that the decoder is necessary, not sufficient.
	localCampaignRefMethod("resolve-linkedin-ads-campaign", "LinkedIn", "linkedin-ads",
		`^[1-9][0-9]{0,18}$`, 19,
		"The LinkedIn campaign id to resolve: a positive 64-bit integer (a LinkedIn `long`) — digits only, no leading zero, at most 9223372036854775807. The Pattern states only the shape; an id past the int64 range is refused 400 by the service before any lookup.",
		"868353296",
		"**`matches` holds at most one entry in a valid database:** campaign ids on this platform are "+
			"globally unique, and migration 000042's unique index allows one live row per id across every "+
			"project. The array shape is kept for parity with the other campaign-ref methods; a caller "+
			"receiving more than one (an invalid database) must still refuse rather than choose. ")

	Method("list-meta-ads-accounts", func() {
		Description("Enumerate the Meta ad accounts accessible via the stored connection credential. " +
			"Returns act_-prefixed account ids, ready to store as the connection's account_id. " +
			"Accounts Meta reports as disabled, unsettled or closed are included with the reason " +
			"in their label rather than filtered out, so the caller can see why an account they " +
			"expected cannot be used.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(func() {
			// Meta's own ids, for the reason given on the Google Ads method above: the
			// `act_` prefix is what this method's description promises and what Meta's
			// connection validation accepts.
			Attribute("accounts", ArrayOf(AccessibleAccount), func() {
				Example([]map[string]any{
					{"id": "act_8666746580", "label": "Linux Foundation"},
					{"id": "act_1234567890", "label": "CNCF (unsettled)"},
				})
			})
			Required("accounts")
		})
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-meta-ads/accounts")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-linkedin-ads-accounts", func() {
		Description("Enumerate the LinkedIn ad accounts accessible via the stored connection credential. " +
			"Returns bare numeric account ids, ready to store as the connection's account_id.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(func() {
			// Per-provider example, for the reason spelled out on list-google-ads-accounts:
			// Goa fabricates lorem-ipsum for an attribute with no example, so omitting one
			// publishes a false id format rather than none. LinkedIn ids are bare digits.
			Attribute("accounts", ArrayOf(AccessibleAccount), func() {
				Example([]map[string]any{
					{"id": "507404993", "label": "Linux Foundation [USD]"},
					{"id": "512233445", "label": "CNCF [USD] — on billing hold"},
				})
			})
			Required("accounts")
		})
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-linkedin-ads/accounts")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-microsoft-ads-accounts", func() {
		Description("Enumerate the Microsoft Advertising accounts accessible via the stored connection " +
			"credential, across every customer the credential can reach. Returns account ids as " +
			"digits, ready to store as the connection's account_id; the label carries Microsoft's " +
			"human-facing account number, which is what its own UI shows.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(func() {
			Attribute("accounts", ArrayOf(AccessibleAccount), func() {
				Example([]map[string]any{
					{"id": "1234567", "label": "Linux Foundation (X1234567)"},
					{"id": "7654321", "label": "CNCF (X7654321) — suspended"},
				})
			})
			Required("accounts")
		})
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-microsoft-ads/accounts")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-twitter-ads-accounts", func() {
		Description("Enumerate the X/Twitter Ads accounts accessible via the stored connection " +
			"credential. Returns account ids as the alphanumeric handle X uses, ready to store as " +
			"the connection's account_id. Accounts that are under review or rejected are RETURNED " +
			"with the reason in the label rather than hidden, so a caller whose only account is " +
			"unusable sees it and why. DELETED accounts are a different case and are not promised: " +
			"the walk does not send `with_deleted`, so it takes X's documented default of false " +
			"and deleted accounts are normally excluded upstream — a deleted account is not a " +
			"choice. The per-row deleted flag is still honoured defensively, so a row X flags " +
			"anyway is labelled rather than passing as live.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(func() {
			// Per-provider example, for the reason spelled out on list-google-ads-accounts:
			// X's ids are alphanumeric handles, not digits, so the shared element type's
			// example would misdescribe the one field a caller has to store.
			Attribute("accounts", ArrayOf(AccessibleAccount), func() {
				Example([]map[string]any{
					{"id": "18ce54d4x5t", "label": "Linux Foundation"},
					{"id": "8r7gb", "label": "CNCF — under review"},
				})
			})
			Required("accounts")
		})
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-twitter-ads/accounts")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-reddit-ads-accounts", func() {
		Description("Enumerate the Reddit ad accounts accessible via the stored connection credential: " +
			"every business the credential can access, then each business's ad accounts. Returns " +
			"account ids in the form the connection's account_id stores. The label carries the " +
			"account name, its currency when reported, and the business it was listed under. " +
			"All or nothing: an upstream failure, a throttle that outlasts the bounded retry, a " +
			"malformed response or a walk past its page or item bound is a 503, never a short or " +
			"empty list. An account reachable through two businesses is listed once.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(func() {
			// Per-provider example, for the reason spelled out on list-google-ads-accounts.
			Attribute("accounts", ArrayOf(AccessibleAccount), func() {
				Example([]map[string]any{
					{"id": "t2_gv9wtbfa", "label": "Linux Foundation [USD] (The Linux Foundation)"},
					{"id": "t2_8k2mzq1x", "label": "CNCF [USD] (The Linux Foundation)"},
				})
			})
			Required("accounts")
		})
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-reddit-ads/accounts")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("list-hubspot-emails", func() {
		Description("Search the marketing emails reachable via the stored HubSpot connection, " +
			"most-recently-updated first. This is a TEMPLATE picker, not an account picker: a " +
			"HubSpot connection is already scoped to the portal its private-app token " +
			"authenticates against, but staging an email campaign clones a caller-specified " +
			"source email (sourceEmailId is required and has no default), so the caller has to " +
			"be able to find one.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			// Optional: an absent query lists recent emails, the useful first screen for a
			// picker. The CLIENT matches name OR subject case-insensitively across every page —
			// HubSpot's list endpoint is not queried by name or subject, and `q` never goes
			// upstream (`SearchEmails` sends only limit, sort, includedProperties and after).
			//
			// That is why the walk and the maxUnfilteredEmails cap exist at all. Reading this as
			// a server-side search parameter invites optimising the walk away, which
			// reintroduces the false absence those guards prevent.
			//
			// The cap is part of the CONTRACT, not an implementation detail, because this
			// endpoint has no pagination fields: without it a caller cannot tell a complete
			// portal listing from a silently truncated first screen, and has no way to learn
			// that older templates are reachable only by searching.
			Attribute("q", String, "Substring matched against email name and subject, case-insensitively. A search walks every page, so a match is never missed. Omit to list recent emails instead: that listing is capped at 500 and sorted most-recently-updated first. WHICH 500 depends on the provider, because the walk stops once it has enough — so it is NOT guaranteed to be the 500 newest in the portal, only the newest of what was read. There is no paging; reach an older template by searching for it.", func() {
				Example("KubeCon")
			})
			// The template picker's brand-and-event scope. An event is named several ways across
			// its own templates ("Open Source Summit Japan + AutoLinux + Embedded Linux" ships
			// emails named "OS Summit Japan + AutoLinux + ..."), so one substring cannot find them
			// all, and `q` once per phrase would re-read the same pages per phrase. Mutually
			// exclusive with `q`: the two are different questions, and combining them would make
			// an empty answer ambiguous about which one found nothing.
			Attribute("match", ArrayOf(String, func() {
				MinLength(1)
				MaxLength(120)
			}), "Phrases matched as WHOLE WORDS (case-insensitive, punctuation-insensitive) against email name and subject: an email is returned when ANY phrase appears in either. One walk serves every phrase, with the same scan bound as `q` and the same 503 when the bound is reached with nothing matched. Cannot be combined with `q`.", func() {
				MaxLength(8)
				Example([]string{"KubeCon", "CloudNativeCon"})
			})
			Required("project_id")
		})
		Result(func() {
			Attribute("emails", ArrayOf(MarketingEmail), func() {
				Example([]map[string]any{
					{"id": "112233445566", "name": "KubeCon EU 2026 — announce", "subject": "KubeCon EU 2026 registration is open", "state": "PUBLISHED", "updated_at": "2026-08-01T17:04:00Z"},
				})
			})
			Required("emails")
		})
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-hubspot/emails")
			Param("q")
			Param("match")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("search-hubspot-campaigns", func() {
		Description("Find LF HubSpot marketing campaigns by name, to read back an existing campaign's " +
			"`hs_utm` token. " +
			"**THE NAMESPACE IS PORTAL-WIDE.** HubSpot campaigns are not scoped to a project, so this " +
			"returns every campaign in the portal the connection authenticates against, regardless " +
			"of which project scopes the path. " +
			"`project_id` gates permission AND selects WHICH portal is visible: a HubSpot connection " +
			"is stored per project with its own token and `portal_id`, and a project with none " +
			"resolves the LF system connection — so two projects see the same campaigns when they " +
			"are configured against the same portal, which is the ordinary case under the LF " +
			"umbrella, whose foundations share one portal. The portal-wide part is a property of HubSpot's data model rather than a " +
			"gap in the scoping here, and it is why the create route below needs a warning. " +
			"The match is HubSpot's own `query` search over its default searchable properties: NOT an " +
			"exact-name lookup, and NOT relevance-ranked — the CRM v3 search API has no relevance " +
			"sort, and no `sorts` is sent, so the order is UNSPECIFIED. " +
			"**Do not read the first row as the best match** — the search is token-based, " +
			"so a hit can merely share a token with the query. Every match is returned, in the order " +
			"HubSpot returned them, rather than narrowed to a best one, because choosing between " +
			"similarly-named campaigns needs a human reading the names — collapsing them here would " +
			"hide the ambiguity from the only party able to resolve it. " +
			"**An empty `campaigns` array is a 200, not a 404**: 'no campaign is named that' is the " +
			"answer a caller acts on by offering to create one, and it must be distinguishable from a " +
			"search that failed. " +
			"A campaign with no `utm` is a real result and is returned as one — an absent token does " +
			"NOT mean the campaign was not found, and treating it that way would prompt a duplicate " +
			"create. " +
			"**The result set is CAPPED at 200 and there is no paging.** A campaign ranked below the " +
			"cap is not returned, and a caller reads an absent campaign as licence to create one — so " +
			"an operator who cannot find a campaign should search a narrower term rather than assume " +
			"it does not exist. 200 is HubSpot's own per-request maximum (raised from 100 in September " +
			"2024), so the gap between \"not in " +
			"the top N\" and \"does not exist\" is as small as one request can make it. " +
			"**`capped` reports when that gap is actually open**, derived from HubSpot's own total " +
			"rather than from the returned count — an exactly-full page and a truncated one are the " +
			"same length. While `capped` is true the caller must not offer an unqualified create: the " +
			"campaign it would duplicate may be one of the matches HubSpot did not return. " +
			"This is NOT a list endpoint under rule 3: it is a keyed query returning the matches for " +
			"one supplied term. It IS a collection — `campaigns` is an array and `q` narrows it — but a " +
			"BOUNDED one: a single unpaged request capped at 200, with no cursor and no filters " +
			"beyond the search term, so rule 3's concern about an open-ended listing surface does " +
			"not apply.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("q", String, "The campaign name to search for. Matched by HubSpot's own `query` search over its default searchable properties — not an exact-name lookup, and not relevance-ranked. Must contain a non-whitespace character.", func() {
				// MinLength(1) alone admits "   ", which the handler then refuses with a 400:
				// the contract would promise a request the service does not accept. The pattern
				// states the rule the handler already enforces, so the generated decoder and the
				// runtime agree and the published schema is what callers can rely on.
				MinLength(1)
				Pattern(`\S`)
				Example("KubeCon NA 2026")
			})
			Required("project_id", "q")
		})
		Result(func() {
			Attribute("campaigns", ArrayOf(HubSpotCampaign), "Matches in the order HubSpot returned them — UNSPECIFIED, and NOT by relevance, so the first row is not the best match. Empty when nothing matched.")
			Attribute("capped", Boolean, "True when the search could NOT be shown to be complete. That covers the case HubSpot reported more matches than it returned, and equally the cases where completeness is simply unknown: an absent `total`, or one that contradicts the rows (negative, or fewer than were returned). All of them fail CLOSED, because \"we cannot tell\" must not be reported as the proven absence a caller acts on by creating a campaign. While it is true, absence from `campaigns` is NOT proof the campaign does not exist, and a caller must not offer an unqualified create on an empty result — it would duplicate a campaign in a namespace shared by everyone on that HubSpot portal. Narrow the search term instead.")
			Required("campaigns", "capped")
		})
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-hubspot/campaigns")
			Param("q")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("create-hubspot-campaign", func() {
		Description("Create an LF HubSpot marketing campaign, returning the `hs_utm` token when " +
			"the response carries one. " +
			"**`utm` MAY BE ABSENT ON A SUCCESSFUL CREATE**, and that is not an error: the " +
			"marketing create is not documented to return the property, and this route does no " +
			"follow-up read — a second call after a non-idempotent write is another failure " +
			"point whose failure would make a campaign that EXISTS look like one that was never " +
			"created. An absent token means only that this response did not carry one, NOT that " +
			"the campaign has none configured; the ordinary lookup reads it back. What IS " +
			"required is the id: an id-less 2xx is refused as unconfirmed, because a campaign " +
			"that cannot be addressed is not a usable answer. " +
			"**THIS WRITE IS VISIBLE PORTAL-WIDE.** The campaign namespace is the whole HubSpot " +
			"portal this project's connection authenticates against, so a campaign created here " +
			"appears for everyone working in that portal however this path is scoped. WHICH portal " +
			"depends on the connection — they are stored per project with their own token and " +
			"`portal_id`, and a project with none resolves the LF system connection — so for LF " +
			"foundations, which share one portal, this IS visible to every other foundation " +
			"working in it; projects on a different portal do not see each other's campaigns. " +
			"A caller MUST warn before invoking it, and must not put anything " +
			"project-sensitive in the name. " +
			"**It does not check for an existing campaign first, and that is deliberate.** A " +
			"search-then-create inside one call would still race any concurrent caller and could not " +
			"prevent a duplicate; the check belongs with the human who can read the candidate names. " +
			"Search first, show the matches, create only if the operator confirms none is right. " +
			"This method always creates. " +
			"`hs_utm` is assigned by HubSpot, never supplied here, and is read back from the create " +
			"response rather than re-fetched — so the returned token is the one HubSpot actually " +
			"assigned rather than one this service guessed. " +
			"**A 2xx carrying no id is reported as an error**, because the campaign may or may not " +
			"exist and cannot be addressed either way: the caller must check HubSpot rather than " +
			"retry into a second copy. " +
			"Other failures fall into FOUR classes, and the status tells them apart. " +
			"**400 — nothing was created, and the request is correctable.** Either HubSpot rejected " +
			"it on the merits (a definite non-429 4xx), or the stored connection EXISTS but is not " +
			"usable as configured. A 401/403 on a connection the PROJECT owns says so in its own " +
			"words, because retrying another name cannot fix a permission problem. The SAME " +
			"rejection on the shared LF connection — used when the project has none of its own — " +
			"is a 500 instead: that scope is unaddressable over HTTP, so a 400 would tell the " +
			"caller to repair a row they cannot reach. Retrying another " +
			"NAME cannot fix a permission problem. " +
			"**404 — no HubSpot connection is configured for this project.** Distinct from the 400 " +
			"above, which means one exists and is broken: the remedy is to connect HubSpot, not to " +
			"fix a credential. " +
			"**500 — the shared LF connection was refused on permissions, the stored credential " +
			"could not be decrypted**, or the service is otherwise " +
			"faulted BEFORE the request went out. Not the operator's to fix, and not retryable by " +
			"them. 500 is reserved for that pre-send position: a fault discovered AFTER the create " +
			"returned without error is a 503, because by then the campaign may exist and only this " +
			"service's reading of the outcome failed. " +
			"Those three prove nothing reached HubSpot, which is why they are reported as themselves " +
			"rather than as an unconfirmed outcome: sending an operator to look for a campaign that " +
			"was never attempted hides the remedy they actually need. " +
			"**503 — the outcome could not be confirmed, OR the request never left this service.** " +
			"Those two share a status because both are retryable-when-things-recover rather than " +
			"correctable by the caller, and the MESSAGE distinguishes them: a pre-send failure " +
			"(DNS, dial, an already-cancelled context) can promise nothing was created, which the " +
			"unconfirmed case cannot. Everything else lands here too, including " +
			"any failure this service cannot positively classify: a non-idempotent write into a " +
			"shared namespace fails CLOSED, so an unrecognised error is treated as possibly-committed " +
			"rather than reported as a clean failure. HubSpot marks mutating transport, 429, 3xx and " +
			"5xx failures as possibly-committed, and so is a 2xx whose body could not be decoded. " +
			"Verify in HubSpot before creating it again.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("name", String, "The campaign name. Visible to everyone on the connection's HubSpot portal — do not include project-sensitive information. Must contain a non-whitespace character.", func() {
				// See the search `q` attribute: MinLength(1) admits a whitespace-only name that
				// the handler refuses with a 400.
				MinLength(1)
				MaxLength(255)
				Pattern(`\S`)
				Example("KubeCon NA 2026")
			})
			Required("project_id", "name")
		})
		Result(HubSpotCampaign)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/connection-hubspot/campaigns")
			Header("bearer_token:Authorization")
			Response(StatusCreated)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("upload-hubspot-image", func() {
		Description("Re-host an image in the HubSpot file manager of the connection this project resolves, " +
			"returning the public URL it is served from. It exists so a user can supply the HERO image of " +
			"a survey or report email as a FILE: the URL it returns is what the email staging request then " +
			"carries as hubspotConfig.heroImageUrl, and the staged draft renders it at the top of the email. " +
			"**The image travels in the JSON body as base64**, for the reason the creative-asset upload does " +
			"(see upload-creative-asset). The DECODED image is at most 2 MiB (2,097,152 bytes), which keeps the " +
			"encoded body inside the 4 MiB cap every non-upload route is held to. " +
			"**The bytes are checked, not trusted.** The declared `content_type` is a claim; the service " +
			"decodes the image header and refuses (400) bytes that are not a PNG, JPEG or GIF, that are a " +
			"different one of those than declared, that are empty or over the limit, or whose sides are " +
			"outside 1 to 8192 pixels. Nothing reaches HubSpot in any of those cases. " +
			"**The file is PUBLIC.** HubSpot serves it to anyone with the address, because an email's " +
			"recipients must be able to load it. It is stored in the portal's `/email-staging` folder under " +
			"a name made of the image's own content hash, never a caller-chosen name. " +
			"**Safe to retry.** The same bytes always produce the same file name and the upload overwrites, " +
			"so repeating a call yields the same file and URL rather than a second copy. That is why an " +
			"unconfirmed outcome is a retryable 503 here, unlike create-hubspot-campaign's. " +
			"Failures fall into four classes, and the status tells them apart. " +
			"**400 — nothing was stored, and the request is correctable:** the image was refused as above, " +
			"or HubSpot refused the upload. A refusal on permissions says so in its own words, because the " +
			"remedy is the token, not the file: the connection's private-app token needs the files write " +
			"scope. The same refusal on the shared LF connection (a project with none of its own) is a 500, " +
			"because that row is not the caller's to repair. **404 — no HubSpot connection is configured for " +
			"this project.** **500 — the shared LF connection was refused on permissions, the stored credential " +
			"could not be decrypted,** or the service faulted before the request went out. **503 — the upload " +
			"never reached HubSpot, or its outcome could not be confirmed.** Both are retryable-when-things-recover; " +
			"the message says which.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("content_type", String, "Declared MIME type of the image. The bytes are re-sniffed server-side and must match.", func() {
				Enum("image/png", "image/jpeg", "image/gif")
			})
			// A base64 STRING, not a Goa Bytes attribute, for the reason upload-creative-asset gives:
			// Bytes is published as `format: binary` (raw octets), which this JSON body is not.
			//
			// 2,796,204 = base64.StdEncoding.EncodedLen(2 << 20): the ENCODED ceiling of the 2 MiB
			// decoded limit, in the unit the wire carries. It is deliberately NOT the decoded figure,
			// and it must stay below constants.MaxNonUploadRequestBodyBytes (4 MiB): the route has no
			// body-limit tier of its own, so that cap is the only pre-auth bound on it. The decoded
			// 2 MiB bound is enforced after decoding, by the handler and by the HubSpot client.
			Attribute("bytes", String, "The image, base64-encoded (RFC 4648 standard alphabet, padded). Decoded server-side; the decoded image must not exceed 2 MiB.", func() {
				MinLength(1)
				MaxLength(2796204)
				Example("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==")
			})
			Required("project_id", "content_type", "bytes")
		})
		Result(HubSpotImage)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			POST("/projects/{project_id}/connection-hubspot/images")
			Header("bearer_token:Authorization")
			Response(StatusCreated)
			Response("NotFound", StatusNotFound)
			connectionAuthErrorResponses()
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	// Account monitor reads. Separate methods rather than a union, for the same
	// reason the list-*-accounts methods above are separate: Goa cannot express a
	// per-platform result union, and the house convention is one method per platform sharing
	// one result type (AccountMonitor). Every ad platform gets one here, Reddit included — it
	// has an account-scoped metrics read (see AccountMetricsReader in
	// internal/service/orchestrator.go) and, since LFXV2-2665, list-reddit-ads-accounts too.
	//
	// account_id is supplied by the caller rather than resolved from the stored connection:
	// this ports the BFF's account-scoped monitor endpoints, which read a raw ad account
	// (everything the credential reaches). On the four platforms whose single ad account is
	// shared by every foundation — Google Ads, Meta, Reddit and X (docs/architecture.md,
	// "Account Tenancy") — the response is then reduced to the campaigns this service recorded
	// for {project_id}, and a live recorded campaign whose recorded account is not account_id is
	// a 409 (lfx-self-serve-ops#897). LinkedIn is scoped the same way since #581, because its LF
	// system row serves several foundations' accounts through grants. Microsoft stays
	// account-scoped.
	//
	// days is a plain bounded integer, NOT model.MetricsWindow: MetricsWindow is a closed
	// 7-value enum that cannot express an arbitrary day count, and the BFF's own date-range
	// math computes an explicit range from an integer days directly.
	Method("monitor-google-ads-account", func() {
		Description("Read this project's own campaigns on a Google Ads account, live from the platform, with " +
			"pacing and action items derived by this service's ported rule engine. " +
			"Project-scoped: only campaigns this service recorded for the project are returned; the " +
			"upstream account is shared across foundations, so the account read is filtered to them before " +
			"rules and totals. A project with no campaigns recorded on the platform gets an empty monitor " +
			"without any upstream call. A recorded campaign created under a different account than " +
			"account_id, or recording none, fails the read with 409 rather than returning a partial picture. " +
			"Campaigns deleted in this service stay in the monitor, because a local delete does not stop the " +
			"upstream campaign, unless it does not record account_id as the customer it was created under " +
			"or another project has since taken it over; such a campaign is omitted, never a 409. " +
			"account_id is the account to read; omitted, it is the account this project's campaigns were " +
			"created under, read from this service's own records: the response's account_id names it, " +
			"and an empty account_id with no campaigns means no account could be named (answered without any " +
			"upstream call): the project has no campaigns recorded on the platform, or only deleted ones that " +
			"record no account, which may still be spending. Live campaigns created under more than one " +
			"account, or none recording one, fail with 409 whether or not account_id is given, until " +
			"they are re-dispatched or reconciled onto one account. " +
			"account_id is read with the project's own connection when that is configured for it, or " +
			"when the shared LF system credential is not; otherwise with the LF system credential, which " +
			"is the account campaigns are created in when a project has no connection of its own (or has " +
			"disconnected it). The LF system credential reads only the account it is configured for: a " +
			"project with no usable connection of its own, naming any other account, gets a 404. " +
			"A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("account_id", String, "The Google Ads account to read. Optional: omitted, the account this project's campaigns were created under.", func() {
				Pattern(`^[0-9]+$`)
				MaxLength(64)
				Example("8666746580")
			})
			Attribute("days", Int, "Trailing days to read metrics over.", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			monitorScopeAttr()
			Required("project_id", "days")
		})
		Result(AccountMonitor)
		Error("NotFound", NotFoundError, "Resource not found")
		Error("Conflict", AccountMonitorScopeConflictError, "A campaign recorded for this project does not fit the monitored account: created under a different customer than account_id, or recording none (see reason); the same for account_id omitted")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-google-ads/account-monitor")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Param("days")
			Param("scope")
			Response(StatusOK, accountMonitorExampleBody(googleAccountMonitorBody, googleAccountMonitorExample()))
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("monitor-linkedin-ads-account", func() {
		Description("Read this project's own campaigns on a LinkedIn Ads account, live from the platform, with " +
			"pacing and action items derived by this service's ported rule engine. " +
			"Project-scoped (#581): only campaigns this service recorded for the project are returned, " +
			"because one LF system credential serves several foundations' LinkedIn accounts (its default " +
			"account and its operator-installed grants), so the account read is filtered to them before " +
			"rules and totals. A project with no campaigns recorded on the platform gets an empty monitor " +
			"without any upstream call. A recorded campaign created under a different account than " +
			"account_id fails the read with 409 rather than returning a partial picture. A campaign that " +
			"records no account (one created before accounts were recorded) is shown when the project's own " +
			"connection serves the read, as belonging to that connection's account, and omitted when the LF " +
			"system credential serves it, since that credential is shared between foundations. " +
			"Campaigns deleted in this service stay in the monitor, because a local delete does not stop the " +
			"upstream campaign, unless it records a different account than account_id, records none while " +
			"the LF system credential serves the read (the same rule as a live one), or another project has " +
			"since taken it over; such a campaign is omitted, never a 409. " +
			"account_id is the account to read; omitted, it is the account this project's campaigns were " +
			"created under, read from this service's own records: the response's account_id names it, " +
			"and an empty account_id with no campaigns means no account could be named (answered without any " +
			"upstream call): the project has no campaigns recorded on the platform, or only deleted ones that " +
			"record no account, which may still be spending and, on the project's own connection, are read " +
			"by naming the account. Live campaigns created under more than one " +
			"account fail with 409 whether or not account_id is given, and so does omitting account_id when " +
			"no live campaign records one (name the account instead). " +
			"account_id is read with the project's own connection when that is configured for it (a " +
			"project's own connection reads only its own account), otherwise with the LF system credential " +
			"when account_id is the system row's account or one of its grants. Any other account, for a " +
			"project with no usable connection of its own, is a 404. " +
			"A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("account_id", String, "The LinkedIn ad account to read. Optional: omitted, the account this project's campaigns were created under.", func() {
				Pattern(`^[0-9]+$`)
				MaxLength(64)
				Example("512345678")
			})
			Attribute("days", Int, "Trailing days to read metrics over.", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			monitorScopeAttr()
			Required("project_id", "days")
		})
		Result(AccountMonitor)
		Error("NotFound", NotFoundError, "Resource not found")
		Error("Conflict", AccountMonitorScopeConflictError, "A campaign recorded for this project does not fit the monitored account: created under a different account than account_id, or carrying an id the platform cannot read (see reason); with account_id omitted, also when no live campaign records an account")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-linkedin-ads/account-monitor")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Param("days")
			Param("scope")
			Response(StatusOK, accountMonitorExampleBody(linkedinAccountMonitorBody, linkedinAccountMonitorExample()))
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("monitor-meta-ads-account", func() {
		Description("Read this project's own campaigns on a Meta Ads account, live from the platform, with " +
			"pacing and action items derived by this service's ported rule engine. " +
			"Project-scoped: only campaigns this service recorded for the project are returned; the " +
			"upstream account is shared across foundations, so the account read is filtered to them before " +
			"rules and totals. A project with no campaigns recorded on the platform gets an empty monitor " +
			"without any upstream call. A recorded campaign created under a different account than " +
			"account_id fails the read with 409 rather than returning a partial picture. " +
			"Campaigns deleted in this service stay in the monitor, because a local delete does not stop the " +
			"upstream campaign, unless it was recorded under a different account than account_id, its " +
			"stored id is not one the platform can read, or another project has since taken it over; " +
			"such a campaign is omitted, never a 409. " +
			"account_id is read with the project's own connection when that is configured for it, or " +
			"when the shared LF system credential is not; otherwise with the LF system credential, which " +
			"is the account campaigns are created in when a project has no connection of its own (or has " +
			"disconnected it). The LF system credential reads only the account it is configured for: a " +
			"project with no usable connection of its own, naming any other account, gets a 404. " +
			"A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("account_id", String, "The Meta ad account to read.", func() {
				Pattern(`^act_[0-9]+$`)
				MaxLength(64)
				Example("act_8666746580")
			})
			Attribute("days", Int, "Trailing days to read metrics over.", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			monitorScopeAttr()
			Required("project_id", "account_id", "days")
		})
		Result(AccountMonitor)
		Error("NotFound", NotFoundError, "Resource not found")
		Error("Conflict", AccountMonitorScopeConflictError, "A campaign recorded for this project does not fit the monitored account: created under a different account, or carrying an id the platform cannot read (see reason)")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-meta-ads/account-monitor")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Param("days")
			Param("scope")
			Response(StatusOK, accountMonitorExampleBody(metaAccountMonitorBody, metaAccountMonitorExample()))
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("monitor-reddit-ads-account", func() {
		Description("Read this project's own campaigns on a Reddit Ads account, live from the platform, with " +
			"pacing and action items derived by this service's ported rule engine. " +
			"Project-scoped: only campaigns this service recorded for the project are returned; the " +
			"upstream account is shared across foundations, so the account read is filtered to them before " +
			"rules and totals. A project with no campaigns recorded on the platform gets an empty monitor " +
			"without any upstream call. A recorded campaign created under a different account than " +
			"account_id fails the read with 409 rather than returning a partial picture. " +
			"Campaigns deleted in this service stay in the monitor, because a local delete does not stop the " +
			"upstream campaign, unless it does not record account_id as the account it was created " +
			"under, its stored id is not one the platform can read, or another project has since taken " +
			"it over; such a campaign is omitted, never a 409. " +
			"account_id is read with the project's own connection when that is configured for it, or " +
			"when the shared LF system credential is not; otherwise with the LF system credential, which " +
			"is the account campaigns are created in when a project has no connection of its own (or has " +
			"disconnected it). The LF system credential reads only the account it is configured for: a " +
			"project with no usable connection of its own, naming any other account, gets a 404. " +
			"A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("account_id", String, "The Reddit advertiser account to read.", func() {
				Pattern(`^[A-Za-z0-9_]+$`)
				MaxLength(64)
				Example("t2_gv9wtbfa")
			})
			Attribute("days", Int, "Trailing days to read metrics over.", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			monitorScopeAttr()
			Required("project_id", "account_id", "days")
		})
		Result(AccountMonitor)
		Error("NotFound", NotFoundError, "Resource not found")
		Error("Conflict", AccountMonitorScopeConflictError, "A campaign recorded for this project does not fit the monitored account: created under a different account, recording none, or carrying an id the platform cannot read (see reason)")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-reddit-ads/account-monitor")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Param("days")
			Param("scope")
			Response(StatusOK, accountMonitorExampleBody(redditAccountMonitorBody, redditAccountMonitorExample()))
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("monitor-microsoft-ads-account", func() {
		Description("Read every live campaign on a Microsoft Advertising account with pacing and action " +
			"items derived by this service's rule engine. Account-scoped, not project-scoped: the read " +
			"enumerates everything the project's OWN connection reaches on account_id. The " +
			"campaign list (names, statuses, daily budgets) is read live; delivery metrics come from " +
			"Microsoft's asynchronous Reporting service, which takes minutes to build a report, so they are " +
			"served from the last report that finished — see metrics_as_of and metrics_pending — while the " +
			"next one builds. The first read for an account and window therefore returns campaigns with " +
			"fetch_failed=true and metrics_pending=true. Saved reports are cached platform data, not a " +
			"record of anything this service did.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			// Same shape as MicrosoftAdsConnectionConfig.account_id above: a Microsoft account id
			// is a positive int64 with no leading zero, and real ones are 7–9 digits. MaxLength
			// follows that config (18) rather than the siblings' 64, because the Pattern already
			// bounds it at 18 and a looser MaxLength would describe ids the Pattern refuses.
			Attribute("account_id", String, "The Microsoft Advertising account to read.", func() {
				Pattern(`^[1-9][0-9]{0,17}$`)
				MaxLength(18)
				Example("187654321")
			})
			Attribute("days", Int, "Trailing days to read metrics over.", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			microsoftMonitorScopeAttr()
			Required("project_id", "account_id", "days")
		})
		Result(AccountMonitor)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-microsoft-ads/account-monitor")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Param("days")
			Param("scope")
			Response(StatusOK, accountMonitorExampleBody(microsoftAccountMonitorBody, microsoftAccountMonitorExample()))
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
	Method("monitor-twitter-ads-account", func() {
		Description("Read this project's own live campaigns on an X (Twitter) Ads account with pacing and " +
			"action items derived by this service's rule engine, resolved from the project's OWN connection " +
			"only. " +
			"Project-scoped: only campaigns this service recorded for the project are returned; the " +
			"upstream account is shared across foundations, so the account read is filtered to them before " +
			"rules and totals. A project with no campaigns recorded on the platform gets an empty monitor " +
			"without any upstream call. A recorded campaign created under a different account than " +
			"account_id, or recording none, fails the read with 409 rather than returning a partial picture. " +
			"Campaigns deleted in this service stay in the monitor, because a local delete does not stop the " +
			"upstream campaign, unless it does not record account_id as the account it was created under, " +
			"its stored id is not one the platform can read, or another project has since taken it over; " +
			"such a campaign is omitted, never a 409. " +
			"The campaign list (names, statuses, budgets, and flights from the line items) is read live; " +
			"delivery metrics come from X's asynchronous stats jobs — X's synchronous stats are capped at " +
			"7 days per request — so they are served from the last report that finished — see " +
			"metrics_as_of and metrics_pending — while the next one builds. The first read for an account " +
			"and window therefore returns campaigns with fetch_failed=true and metrics_pending=true. " +
			"Conversions are never reported for X. Saved reports are cached platform data, not a record " +
			"of anything this service did; the saved report covers the whole account, and only the response " +
			"is scoped. The scope refusals carry reason campaign_account_mismatch (a recorded campaign " +
			"belongs to another account or records none) or campaign_scope_invalid (a recorded campaign " +
			"id the platform cannot read). Two account states are also refused with 409 rather than served " +
			"metrics that would be wrong: more than 200 campaigns active in the window on the whole shared " +
			"account, every project's campaigns counted and not only this project's (reason " +
			"account_too_many_active_campaigns — one report covers at most ten X stats jobs of 20 " +
			"campaigns), and an account timezone whose local midnight is not a whole UTC hour, such as " +
			"Asia/Kolkata (reason account_timezone_unsupported — X accepts whole-hour window bounds only, " +
			"so the account's own days cannot be queried exactly). A 90-day window that crosses a DST " +
			"fall-back covers the trailing 89 whole local days, because 90 such days are 90 days and an " +
			"hour, over X's 90-day limit.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			// Same shape as TwitterAdsConnectionConfig.account_id above, so every account id a
			// connection can store can be monitored; twitter.ValidateMonitorAccountID enforces
			// the identical rule for a non-HTTP caller.
			Attribute("account_id", String, "The X Ads account to read (alphanumeric handle).", func() {
				Pattern(`^[A-Za-z0-9]+$`)
				MaxLength(64)
				Example("18ce54d4x5t")
			})
			Attribute("days", Int, "Trailing days to read metrics over.", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			monitorScopeAttr()
			Required("project_id", "account_id", "days")
		})
		Result(AccountMonitor)
		Error("NotFound", NotFoundError, "Resource not found")
		Error("Conflict", AccountMonitorConflictError, "The account cannot be monitored as it stands: too many active campaigns on the shared account, a timezone off the whole UTC hour, or a recorded campaign that does not fit the account (see reason)")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-twitter-ads/account-monitor")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("account_id")
			Param("days")
			Param("scope")
			Response(StatusOK, accountMonitorExampleBody(twitterAccountMonitorBody, twitterAccountMonitorExample()))
			Response("NotFound", StatusNotFound)
			Response("Conflict", StatusConflict)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})

	Method("monitor-hubspot-account", func() {
		Description("Read the statistics of the HubSpot marketing emails THIS SERVICE created for the project " +
			"and sent within the trailing `days` (today inclusive, UTC), with findings from this service's " +
			"email rules (high bounce, spam-complaint or unsubscribe rate, low open or click rate, sent but " +
			"nothing delivered). The HubSpot sibling of the monitor-*-ads-account reads, with one deliberate " +
			"difference: it is PROJECT-scoped, not account-scoped. A HubSpot portal is shared across " +
			"projects and has no per-project account, so there is no account_id; the scope is the email ids " +
			"this service recorded for the project, each read by itself from HubSpot's marketing-email " +
			"statistics endpoint — never a portal-wide read. Resolved like the per-campaign metrics read " +
			"(the project's own connection, else the LF system one; 404 with neither), with every email checked against the " +
			"portal it was created in. A project that has recorded no HubSpot email gets an " +
			"empty 200 without HubSpot being called. Any upstream failure — a 429 still " +
			"refused after retries (a throttled portal, e.g. under shared-app contention), or a malformed or untrustworthy response — is a 503 with no partial " +
			"result; a 401/403 (revoked token, missing scope) is a connection that cannot be used as configured — 400 for the project's own token, 500 for " +
			"the LF system one — also with no partial result. There are no cost fields: HubSpot bills nothing per send. A pure read: nothing is persisted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("days", Int, "Trailing days (UTC, today inclusive) whose sends to read.", func() {
				Minimum(monitorDaysMin)
				Maximum(monitorDaysMax)
				Example(30)
			})
			Required("project_id", "days")
		})
		Result(HubSpotEmailMonitor)
		Error("NotFound", NotFoundError, "Resource not found")
		authErrors()
		Error("InternalServerError", InternalServerError, "Internal server error")
		Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
		HTTP(func() {
			GET("/projects/{project_id}/connection-hubspot/account-monitor")
			Header("bearer_token:Authorization")
			connectionAuthErrorResponses()
			Param("days")
			Response(StatusOK)
			Response("NotFound", StatusNotFound)
			Response("InternalServerError", StatusInternalServerError)
			Response("ServiceUnavailable", StatusServiceUnavailable)
		})
	})
})
