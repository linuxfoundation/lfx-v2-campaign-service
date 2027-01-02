// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package constants defines application-wide constants.
package constants

// Environment variable names used to configure the service.
const (
	EnvPort     = "PORT"
	EnvHost     = "HOST"
	EnvDebug    = "DEBUG"
	EnvJWKSURL  = "JWKS_URL"
	EnvAudience = "JWT_AUDIENCE"
	EnvIssuer   = "JWT_ISSUER"
	// EnvMockLocalPrincipal DISABLES JWT verification and treats every request as the
	// named principal. Local development only. The chart declares it with no value and
	// the chart parity test pins it as deliberately not deployable, so setting it is a
	// choice someone has to make on a laptop, never something a deploy can do by default.
	EnvMockLocalPrincipal = "JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL"
	// EnvKubernetesServiceHost is set by the kubelet in every pod. It is read ONLY to
	// refuse EnvMockLocalPrincipal in a deployment: the chart declares that key under
	// app.environment, so an override could otherwise ship a pod with authentication
	// switched off. Nothing in the chart can set or clear this one.
	EnvKubernetesServiceHost = "KUBERNETES_SERVICE_HOST"
	// EnvSurveySequenceWorkflowID is the HubSpot workflow a survey series is cloned from: the
	// one whose schedule, sending windows and suppression already embody marketing operations'
	// own policy. A clone of it carries that policy; building a flow from scratch would mean
	// re-deciding all of it in code.
	//
	// Configurable because the default names a workflow in ONE portal. A deployment pointed at a
	// different HubSpot account has no workflow by that id, and the build fails there with a
	// not-found rather than silently copying a stranger's flow.
	EnvSurveySequenceWorkflowID = "SURVEY_SEQUENCE_WORKFLOW_ID"
	// EnvNATSURL is the NATS server URL used to publish Query Service index updates.
	// Empty DISABLES indexing: every endpoint still serves and campaigns still dispatch;
	// only the search index stops being fed (the Query Service rebuilds a resource's
	// document on its next write).
	EnvNATSURL = "NATS_URL"
	// EnvIndexerServiceToken is the SERVICE credential the index relay stamps onto replayed
	// messages. Optional: with it unset the relay leaves rows pending rather than publishing
	// messages the indexer would reject for a missing authorization header.
	EnvIndexerServiceToken = "INDEXER_SERVICE_TOKEN"
	// EnvIndexerResolveProjectUID, when exactly "true", makes the index relay key each
	// message's FGA checks on the project UID instead of the slug (#590): OpenFGA keys
	// projects by UID, so a slug-keyed document is readable by nobody. Default-off.
	EnvIndexerResolveProjectUID = "INDEXER_RESOLVE_PROJECT_UID"
	// EnvIndexerRequestReply, when exactly "true", makes the index relay deliver to the
	// indexer's request/reply subject lfx.indexer.index.<type> instead of lfx.index.<type>,
	// and move a row the indexer rejects to failed. Default-off; any other value is off.
	EnvIndexerRequestReply = "INDEXER_REQUEST_REPLY"
	// EnvIndexerRequestTimeout is how long one request/reply delivery waits for the indexer, a
	// Go duration such as "50s". Optional: unset, unparseable or non-positive uses
	// indexer.DefaultRequestTimeout. It must exceed the indexer's own INDEXER_REQUEST_TIMEOUT.
	EnvIndexerRequestTimeout = "INDEXER_REQUEST_TIMEOUT"
	// EnvIndexerSyncWait is how long a write sent with X-Sync: true waits, in total, for the
	// indexer to confirm its updates, a Go duration such as "10s". Optional: unset, unparseable
	// or non-positive uses DefaultIndexerSyncWait; above MaxIndexerSyncWait uses the maximum.
	EnvIndexerSyncWait = "INDEXER_SYNC_WAIT"
	// EnvDatabaseURL is an optional PostgreSQL connection string (DSN).
	// Prefer composing from PG* variables when running in-cluster.
	EnvDatabaseURL = "DATABASE_URL"
	// EnvCredentialEncryptionKey is the base64-encoded 32-byte AES-256 key used
	// to encrypt connection credentials. Sourced from a Kubernetes secret.
	EnvCredentialEncryptionKey = "CREDENTIAL_ENCRYPTION_KEY"

	// EnvCampaignJobRetention is how long a TERMINAL campaign job (succeeded, partial or
	// failed) is kept before the retention sweeper deletes it — a Go duration string such
	// as "4320h". Optional: unset uses postgres.DefaultJobRetention (180 days).
	//
	// These rows are the audit trail of real ad spend, so both failure modes fall back to
	// the default rather than to a shorter window: an unparseable value and a non-positive
	// one both leave the default in place. Shortening retention must be an explicit,
	// well-formed operator choice, never the accidental result of a typo.
	EnvCampaignJobRetention = "CAMPAIGN_JOB_RETENTION"

	// EnvEventURLNAT64Prefixes is a comma-separated list of the deployment's
	// NETWORK-SPECIFIC RFC 6052 NAT64 translation prefixes (e.g. "2001:db8:64::/96").
	//
	// It exists because a network-specific prefix cannot be discovered in-process: it is
	// carved from the operator's own global unicast space and is indistinguishable from
	// any other public prefix by inspection. On a cluster that uses one, the translator —
	// not this service — makes the IPv4 connection, so an address encoding 169.254.169.254
	// passes every SSRF check here unless the prefix is declared. Unset is correct for a
	// cluster with no NAT64; the well-known 64:ff9b::/96 is always decoded regardless.
	EnvEventURLNAT64Prefixes = "EVENT_URL_NAT64_PREFIXES"

	// EnvRedditMetricsEnabled opts a deployment IN to Reddit metrics reads. Unset or any
	// value other than "true" leaves them off, and the metrics endpoint answers 400
	// "not supported for this campaign's platform" for Reddit campaigns.
	//
	// The flag originally existed because Reddit's reporting endpoint had no public
	// documentation (LFXV2-2995) and the request shape, response shape and spend currency
	// unit were a best-effort GUESS. That reason is retired: LFXV2-3282 replaced the guess
	// with Reddit's official public OpenAPI spec, and the client was corrected against it —
	// see internal/platform/reddit/metrics.go, whose CONTRACT SOURCE note names the spec.
	//
	// The gate nevertheless STAYS ON, because the remaining unknown is a DIFFERENT one: no
	// request has ever been made against a live Reddit ad account. Matching a published
	// schema does not establish what the endpoint returns for a campaign with no activity,
	// whether ends_at includes its final hour, or whether the account's attribution window
	// shifts the figures. An unexercised read that returns 200 looks authoritative to every
	// consumer, and the caveats live only in code comments the response never carries.
	// Default-off keeps that from reaching anyone until one live read confirms the shape, at
	// which point the default flips and this constant goes away. RedditDispatcher.ReadMetrics
	// carries the same statement at the gate itself; keep the two in step.
	//
	// It also gates the Reddit audience and keyword performance reads (get-reddit-ads-audience,
	// get-reddit-ads-keywords, LFXV2-2665, RedditDispatcher.AudienceEnabled / KeywordsEnabled),
	// which run on the same reporting operation with GENDER/COUNTRY/COMMUNITY or KEYWORD
	// breakdowns added — more of the same unexercised contract.
	EnvRedditMetricsEnabled = "REDDIT_METRICS_ENABLED"

	// EnvRedditMonitorAdReviewEnabled opts a deployment IN to the Reddit account monitor's ad
	// review read (#858): one GET /ad_accounts/{id}/ads?effective_status=REJECTED,PENDING_APPROVAL
	// per monitor read, reported per campaign as ads_rejected, ads_pending_review and
	// ad_rejection_reasons, with a HIGH action item for rejected ads. Only the exact value "true"
	// enables it; anything else leaves those fields absent. Off by default: the ad list has not
	// been read against a live account.
	EnvRedditMonitorAdReviewEnabled = "REDDIT_MONITOR_AD_REVIEW_ENABLED"

	// EnvMetaMonitorAdReviewEnabled opts a deployment IN to the Meta account monitor's ad review
	// read (Meta brief E4): one paged GET /{act}/ads?effective_status=["DISAPPROVED",
	// "PENDING_REVIEW","WITH_ISSUES"] per monitor read, reported per campaign as ads_rejected,
	// ads_pending_review, ad_rejection_reasons, ads_with_issues and ad_issue_summaries, with action
	// items for an ACTIVE campaign. Only the exact value "true" enables it; anything else leaves
	// those fields absent. Off by default, like Reddit's: the ad list has not been read against a
	// live account.
	EnvMetaMonitorAdReviewEnabled = "META_MONITOR_AD_REVIEW_ENABLED"

	// EnvMetaMonitorConversionsEnabled opts a deployment IN to conversions on the Meta account
	// monitor (#1183): one paged ad set read for the result each campaign is optimized for and one
	// paged campaign-level Insights `actions` read that counts it. Only the exact value "true"
	// enables it; anything else leaves conversions absent. Off by default: the action types have not
	// been checked against a live account, and a wrong one would count another action or hide real
	// conversions.
	EnvMetaMonitorConversionsEnabled = "META_MONITOR_CONVERSIONS_ENABLED"

	// EnvRedditConversionsMetricsEnabled opts a deployment IN to conversions in the Reddit metrics
	// read (#857): for a campaign created with the conversions objective, the report also requests
	// CONVERSION_<EVENT>_CLICKS for the event the create recorded on the campaign's result
	// (its conversionEvent, PURCHASE when omitted) and reports the sum as conversions. Only the exact value "true" enables it;
	// unset or any other value keeps the read exactly as before (conversions unavailable). A
	// read-only change, but the field comes from Reddit's public OpenAPI document and has not been
	// read against a live account, and a wrong field would publish a false zero. Turn it on per environment, in lfx-v2-argocd, after one read is
	// checked against Ads Manager.
	EnvRedditConversionsMetricsEnabled = "REDDIT_CONVERSIONS_METRICS_ENABLED"

	// EnvMetaExtendedMetricsEnabled opts a deployment IN to the extended Meta metrics read (#987): the
	// same Insights request also asks for reach, frequency, actions, video_thruplay_watched_actions (#1201), results and
	// cost_per_result (#1204), reported as reach, frequency, landing_page_views, thruplays, results, result_indicator,
	// cost_per_result_micros and, for a campaign created with an instant form, leads. Only the exact value
	// "true" enables it; anything else keeps the request and response as before. Read-only, but the
	// action types have not been read against a live account.
	EnvMetaExtendedMetricsEnabled = "META_EXTENDED_METRICS_ENABLED"

	// EnvRedditExtendedMetricsEnabled opts a deployment IN to the extended Reddit metrics read
	// (#868): the report also requests REACH, FREQUENCY, ENGAGED_CLICK, VIDEO_STARTED,
	// VIDEO_WATCHED_3_SECONDS and VIDEO_WATCHED_25/50/75/100_PERCENT and reports them as
	// reach, frequency, engaged_clicks and the video_* counters. Only the exact value "true"
	// enables it; unset or any other value keeps the request and response exactly as before. A
	// read-only change, but the fields come from Reddit's public OpenAPI document and have not been
	// read against a live account. Needs EnvRedditMetricsEnabled as well.
	EnvRedditExtendedMetricsEnabled = "REDDIT_EXTENDED_METRICS_ENABLED"

	// EnvRedditAudienceExtraDimensionsEnabled opts a deployment IN to the Reddit audience read's
	// placement, region, dma and interest dimensions (get-reddit-ads-audience `dimensions`, #863:
	// Reddit's PLACEMENT, REGION, DMA and INTEREST report breakdowns). Unset or any value other
	// than "true" leaves them off, and a read naming any of them answers 400 "not supported"
	// before any credential is resolved or request made; gender, country and community — the
	// default set — are unaffected. It is read per call and sits UNDER EnvRedditMetricsEnabled,
	// which still gates the whole read.
	//
	// Default-off for EnvRedditMetricsEnabled's reason, one step further: these four breakdowns
	// follow Reddit's published OpenAPI document (each is in both the `breakdowns` and `fields`
	// enums, and a property of the Metric schema), but unlike GENDER, COUNTRY and COMMUNITY no
	// live read (#167) has confirmed Reddit accepts them alongside CAMPAIGN_ID or what values it
	// returns, and a value outside the read's charset fails the whole read.
	EnvRedditAudienceExtraDimensionsEnabled = "REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED"

	// EnvRedditAudienceDateDimensionEnabled opts a deployment IN to the Reddit audience read's
	// date dimension (get-reddit-ads-audience `dimensions=date`, #878: Reddit's DATE report
	// breakdown, a daily trend: one bucket per UTC day of the window that Reddit reported delivery
	// for, oldest first; days with no rows are absent, not zero). Unset or any value other than "true" leaves it
	// off, and a read naming it answers 400 "not supported" before any credential is resolved or
	// request made; every other dimension is unaffected. Separate from
	// EnvRedditAudienceExtraDimensionsEnabled so either can be enabled without the other. It is
	// read per call and sits UNDER EnvRedditMetricsEnabled, which still gates the whole read.
	//
	// Default-off for the same reason as the extra dimensions: DATE is in both the `breakdowns`
	// and `fields` enums of Reddit's published OpenAPI document and `date` (format date) is a
	// Metric property, but no live read has confirmed Reddit accepts it beside CAMPAIGN_ID or the
	// exact form of the day it returns; a day that is not YYYY-MM-DD inside the window fails the
	// whole read.
	EnvRedditAudienceDateDimensionEnabled = "REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED"

	// EnvRedditAudienceAdDimensionsEnabled opts a deployment IN to the Reddit audience read's
	// ad_group and ad dimensions (get-reddit-ads-audience `dimensions=ad_group` / `dimensions=ad`,
	// #890: Reddit's AD_GROUP_ID and AD_ID report breakdowns, one bucket per ad group or ad, its value
	// the id). Unset or any value other than "true" leaves them off, and a read naming either
	// answers 400 "not supported" before any credential is resolved or request made; every other
	// dimension is unaffected. Independent of the extra and date flags. It is read per call and sits
	// UNDER EnvRedditMetricsEnabled, which still gates the whole read.
	//
	// Default-off for the same reason as the others: both are in the `breakdowns` and `fields`
	// enums of Reddit's published OpenAPI document and the Metric schema carries `ad_group_id` and
	// `ad_id`, but no live read has confirmed Reddit accepts them beside CAMPAIGN_ID; an id outside
	// the package's id charset, or a null one, fails the whole read.
	EnvRedditAudienceAdDimensionsEnabled = "REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED"

	// EnvMicrosoftMetricsEnabled opts a deployment IN to Microsoft Advertising metrics
	// reads. Unset or any value other than "true" leaves them off, and the metrics
	// endpoint answers 400 "not supported for this campaign's platform" for Microsoft
	// campaigns — the same shape Reddit uses above, for the same reason.
	//
	// Microsoft's v13 Reporting contract was implemented from published documentation and
	// has NOT been exercised against a live Microsoft Advertising account: no credentials
	// were available. The pipeline is also unlike every other platform's — an asynchronous
	// submit/poll/download returning a zipped CSV — so there is more surface to be wrong
	// about than a single JSON GET. Default-off keeps an unverified read from looking
	// authoritative until someone runs it against a real account, at which point the
	// default flips and this constant goes away.
	EnvMicrosoftMetricsEnabled = "MICROSOFT_METRICS_ENABLED"

	// EnvMicrosoftAdCopyEnabled opts a deployment IN to microsoftConfig.headlines, descriptions,
	// path1 and path2 (#563), the caller copy of the responsive search ad sent instead of the
	// auto-composed copy. Only the exact value "true" enables them; unset or any other value fails
	// closed, and a create naming any of them is refused with a 400 before any job exists (and
	// again at dispatch, before anything upstream).
	//
	// It names no account resource: it keeps an UNVERIFIED request shape (built from the v13
	// ResponsiveSearchAd reference; no live create has sent caller copy or Path1/Path2) off the
	// shared ad account until a live create confirms it. Turn it on per environment, in
	// lfx-v2-argocd.
	EnvMicrosoftAdCopyEnabled = "MICROSOFT_AD_COPY_ENABLED"

	// EnvMicrosoftCreateNegativeKeywordsEnabled opts a deployment IN to
	// microsoftConfig.negativeKeywords (#563): campaign-level negative keywords attached right
	// after a Microsoft Advertising campaign is created, through the same AddNegativeKeywordsToEntities
	// call the add-negative-keywords lever makes. Only the exact value "true" enables it; unset or
	// any other value fails closed, and a create naming a non-empty list is refused with a 400
	// before any job exists (and again at dispatch, before anything upstream).
	//
	// It names no account resource: it keeps a create-path call that no live create has made off
	// the shared ad account until one confirms it. Turn it on per environment, in lfx-v2-argocd.
	EnvMicrosoftCreateNegativeKeywordsEnabled = "MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED"

	// EnvRedditKeywordTargetingWritesEnabled opts a deployment IN to BOTH Reddit ad-group targeting
	// writes (LFXV2-2665): REMOVING keywords (remove-keyword-targeting) and ADDING negative keywords
	// to excluded_keywords (add-negative-keywords) — the same whole-targeting PATCH, so one switch.
	// Only the exact value "true" enables them; unset or any other value fails closed and both
	// endpoints answer 400 "not supported", the shape the metrics gates above use. The
	// keyword-targeting READ is not gated.
	//
	// Reddit has no per-keyword write: the ad group's targeting object is replaced as a whole on
	// PATCH (per secondary references to the v3 OpenAPI document, which could not be fetched from
	// the authoring environment), so the write sends back every targeting dimension it read. That
	// round trip has NOT been exercised against a live ad account, and a read representation the
	// write interprets differently would change geo, community or interest targeting on a live,
	// spending ad group. Default-off until one live write confirms it, at which point the default
	// flips and this constant goes away.
	EnvRedditKeywordTargetingWritesEnabled = "REDDIT_KEYWORD_TARGETING_WRITES_ENABLED"

	// EnvRedditConversionEventEnabled opts a deployment IN to redditConfig.conversionEvent (#549):
	// the pixel event a conversions campaign optimizes toward, sent as the campaign's and the ad
	// group's optimization_goal in place of the default PURCHASE. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create that sets the field is
	// refused with a 400 before any job exists. The field names no account resource, so it is not
	// role-gated. Default-off because no live create has yet confirmed that Reddit accepts a goal
	// other than PURCHASE on a CONVERSIONS campaign under campaign budget optimization; the values
	// come from the published optimization-goal enum. Flip after one live create, at which point
	// the gate is removed and this constant goes away.
	EnvRedditConversionEventEnabled = "REDDIT_CONVERSION_EVENT_ENABLED"

	// EnvRedditTrafficGoalEnabled opts a deployment IN to redditConfig.trafficGoal (#942): a traffic
	// campaign's optimization goal, sent as the campaign's and the ad group's optimization_goal.
	// CLICKS, the default when omitted, is the only value accepted; LANDING_PAGE_VISIT is refused with
	// the flag on or off, because Reddit takes it on no traffic campaign (#1175). Only the exact value
	// "true" enables the field; unset or any other value fails closed, and a create that sets it (any
	// value) is refused with a 400 before any job exists (and again at dispatch). It names no account
	// resource, so it is not role-gated.
	EnvRedditTrafficGoalEnabled = "REDDIT_TRAFFIC_GOAL_ENABLED"

	// EnvRedditManualCPMCPVEnabled opts a deployment IN to manual CPM and CPV15 bids at create
	// (#943): bidding {strategy: "manual"} on objective awareness (CPM, $3.50 to $100) or
	// video_views with videoGoal VIDEO_VIEW_15S (CPV15), only with redditConfig.adGroupBudgets
	// (campaign budget optimization off), because MANUAL_BIDDING is an ad-group strategy in
	// Reddit's spec. Only the exact value "true" enables it; off, such a bid keeps its refusal.
	// Default-off because no live create has sent one; turn it on per environment, in
	// lfx-v2-argocd, after a paused create.
	EnvRedditManualCPMCPVEnabled = "REDDIT_MANUAL_CPM_CPV_ENABLED"

	// EnvRedditVideoCPV15Enabled makes a VIDEO_VIEW_15S create send bid_type CPV15 on the campaign
	// and ad groups (#882), which Reddit's spec says that goal requires; off, it keeps CPM, the
	// payload every video create sent before. Only the exact value "true" enables it. Default-off
	// until a paused create confirms CPV15 with automatic bidding. A manual CPV15 bid (#943) sends
	// CPV15 whatever this says.
	EnvRedditVideoCPV15Enabled = "REDDIT_VIDEO_CPV15_ENABLED"

	// EnvRedditLeadGenerationEnabled opts a deployment IN to redditConfig.objective
	// "lead_generation" (#946): Reddit's LEAD_GENERATION objective as an offsite lead campaign,
	// optimizing toward the pixel's LEAD event with a CPM bid. Only the exact value "true" enables
	// it; off, that objective is refused with a 400 before any job exists (and again at dispatch).
	// Not role-gated. Default-off because the goal and bid type are not documented for this
	// objective; turn it on per environment, in lfx-v2-argocd, after a paused create.
	EnvRedditLeadGenerationEnabled = "REDDIT_LEAD_GENERATION_ENABLED"

	// EnvRedditCustomAudiencesEnabled opts a deployment IN to Reddit custom audiences (#549): the
	// create inputs redditConfig.customAudienceIds / excludedCustomAudienceIds (sent as the ad
	// group's targeting.custom_audience_ids / excluded_custom_audience_ids) and the picker read
	// list-reddit-ads-custom-audiences (GET /ad_accounts/{id}/custom_audiences). Only the exact
	// value "true" enables them; unset or any other value fails closed: a create that sets either
	// list is refused with 400 before any job exists, and the read answers 400 "not supported",
	// the shape the gates above use.
	//
	// Both shapes come from Reddit's public v3 OpenAPI document and have NOT been exercised against
	// a live ad account. Turn it on in lfx-v2-argocd only after a live create confirms Reddit
	// accepts the targeting members and the list answers in the documented envelope. Independent
	// of it, an audience names a resource of the LF ad account every foundation shares, so the
	// create inputs also require global_marketing_ops (service.RedditMarketingOpsInputs) and the
	// read sits in the gateway's marketing-ops-api rule.
	EnvRedditCustomAudiencesEnabled = "REDDIT_CUSTOM_AUDIENCES_ENABLED"

	// EnvRedditTargetingExclusionsEnabled opts a deployment IN to redditConfig.excludedSubreddits and
	// redditConfig.excludedGeoTargets (#549), sent at create time as the ad group's
	// excluded_communities and excluded_geolocations. Only the exact value "true" enables them; unset
	// or any other value fails closed, and a create naming either is refused with a 400 before any
	// job exists (and again at dispatch, before anything upstream).
	//
	// Like EnvGoogleAdsDemographicTargetingEnabled it names no account resource: it keeps an
	// UNVERIFIED request shape (built from Reddit's published v3 OpenAPI schema; no live create has
	// sent either field) off the shared ad account until a live create confirms it. Turn it on per
	// environment, in lfx-v2-argocd.
	EnvRedditTargetingExclusionsEnabled = "REDDIT_TARGETING_EXCLUSIONS_ENABLED"

	// EnvRedditTargetingResolutionEnabled opts a deployment IN to resolving redditConfig.subreddits
	// and redditConfig.interests before create (#549 gaps 4 and 8): each community is confirmed
	// with GET /targeting/communities and each interest resolved to its id with
	// GET /targeting/interests, as a synchronous 400 for an unknown value (the pre-check fails open
	// when the lookup cannot run) and again at dispatch, fail-closed, before anything is created.
	// Only the exact value "true" enables it; unset or any other value keeps the create as before
	// (values sent as given, with the ad-group 400 fallback). Default off because neither read has
	// been exercised against a live account; the issue asks for a probe of the interests shape.
	EnvRedditTargetingResolutionEnabled = "REDDIT_TARGETING_RESOLUTION_ENABLED"

	// EnvRedditSubCountryGeoEnabled opts a deployment IN to redditConfig.subCountryGeoTargets
	// (#549 gap 11): Reddit region, city and DMA geolocation ids ("US-CA", "CA:6167865", "662"),
	// confirmed with POST /targeting/geolocations_validations and sent in the ad group's
	// targeting.geolocations beside the countries. Only the exact value "true" enables it; unset
	// or any other value fails closed, and a create naming the field is refused with a 400 before
	// any job exists (and again at dispatch, before anything upstream). It names no account
	// resource, so it is not role-gated. Default off because neither the validations read nor a
	// create with a sub-country id has been exercised against a live account. Turn it on per
	// environment, in lfx-v2-argocd.
	EnvRedditSubCountryGeoEnabled = "REDDIT_SUBCOUNTRY_GEO_ENABLED"

	// EnvRedditSubCountryExclusionsEnabled opts a deployment IN to
	// redditConfig.excludedSubCountryGeoTargets (#865): Reddit region, city and DMA geolocation ids
	// excluded inside a country the create targets as a whole, confirmed with
	// POST /targeting/geolocations_validations (the same read as subCountryGeoTargets) and sent in
	// the ad group's targeting.excluded_geolocations after the country exclusions. Only the exact
	// value "true" enables it; unset or any other value fails closed, and a create naming the field
	// is refused with a 400 before any job exists (and again at dispatch). It names no account
	// resource, so it is not role-gated. Default off because no live create has sent a sub-country
	// exclusion. Turn it on per environment, in lfx-v2-argocd.
	EnvRedditSubCountryExclusionsEnabled = "REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED"

	// EnvRedditNegativeKeywordsAtCreateEnabled opts a deployment IN to
	// redditConfig.negativeKeywords (#901): negative keywords sent at create time as the
	// targeting.excluded_keywords of the create's one ad group; they need keywords and are refused
	// with subreddits (a split create, #804, would leave the subreddit ad group serving on the
	// excluded terms). Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create naming the field is refused
	// with a 400 before any job exists (and again at dispatch). It names no account resource, so it
	// is not role-gated. Default off because no live create has sent excluded_keywords. It is
	// separate from EnvRedditKeywordTargetingWritesEnabled, which gates the after-create
	// whole-targeting write. Turn it on per environment, in lfx-v2-argocd.
	EnvRedditNegativeKeywordsAtCreateEnabled = "REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED"

	// EnvRedditPlacementTargetingEnabled opts a deployment IN to redditConfig.placements,
	// redditConfig.platforms and redditConfig.expandTargeting (#549 gap 7), sent at create time as
	// the ad group's targeting.locations, targeting.platforms and targeting.expand_targeting in
	// place of the fixed FEED + COMMENTS_PAGE, ALL and true. Only the exact value "true" enables
	// them; unset or any other value fails closed, and a create naming any of the three is refused
	// with a 400 before any job exists (and again at dispatch, before anything upstream). It names
	// no account resource, so it is not role-gated. Default off because no live create has sent a
	// value other than the fixed defaults; the platform values come from the gap review's reading
	// of Reddit's published v3 schema. Turn it on per environment, in lfx-v2-argocd.
	EnvRedditPlacementTargetingEnabled = "REDDIT_PLACEMENT_TARGETING_ENABLED"

	// EnvRedditAllowCommentsEnabled opts a deployment IN to redditConfig.allowComments (#852), sent
	// as the allow_comments of the post this service authors for the ad (image, video, carousel or
	// text) in place of the fixed false. Only the exact value "true" enables it; unset or any other value
	// fails closed, and a create that sets the field (either value) is refused with a 400 before any
	// job exists (and again at dispatch, before anything upstream), so Self Serve can offer the
	// choice only where it is sent. It names no account resource, so it is not role-gated. Turn it
	// on per environment, in lfx-v2-argocd.
	EnvRedditAllowCommentsEnabled = "REDDIT_ALLOW_COMMENTS_ENABLED"

	// EnvRedditAttributionWindowEnabled opts a deployment IN to redditConfig.attributionWindow
	// (#854): a conversions campaign's view_through_conversion_type, SEVEN_DAY_CLICKS or
	// SEVEN_DAY_CLICKS_ONE_DAY_VIEW (the default when omitted). Only the exact value "true" enables
	// it; unset or any other value fails closed, and a create that sets the field (either value) is
	// refused with a 400 before any job exists (and again at dispatch, before anything upstream), so
	// Self Serve can offer the choice only where it is sent. It names no account resource, so it is
	// not role-gated. Turn it on per environment, in lfx-v2-argocd.
	EnvRedditAttributionWindowEnabled = "REDDIT_ATTRIBUTION_WINDOW_ENABLED"

	// EnvRedditAdGroupBudgetsEnabled opts a deployment IN to redditConfig.adGroupBudgets (#902), which
	// every Reddit manual bid also needs (#881):
	// campaign budget optimization OFF, the campaign created with no budget and each ad group with
	// its own goal_type and goal_value. Only the exact value "true" enables it; unset or any other
	// value fails closed, and a create that sets the field is refused with a 400 before any job
	// exists (and again at dispatch, before anything upstream). Off until a paused live create
	// confirms Reddit accepts ad-group budgets on a CBO-off campaign. Not role-gated. Turn it on
	// per environment, in lfx-v2-argocd.
	EnvRedditAdGroupBudgetsEnabled = "REDDIT_ADGROUP_BUDGETS_ENABLED"

	// EnvRedditSpendCapEnabled opts a deployment IN to redditConfig.spendCap (#902), sent as the
	// campaign's spend_cap in micro-units. Reddit's v3 spec names the field and, with
	// campaign budget optimization on, takes it only with a daily budget; no live create has sent it
	// yet, so keep it off until a paused one confirms it. Only the exact value
	// "true" enables it; unset or any other value fails closed, and a create that sets the field is
	// refused with a 400 before any job exists (and again at dispatch). Not role-gated. Turn it on
	// per environment, in lfx-v2-argocd.
	EnvRedditSpendCapEnabled = "REDDIT_SPEND_CAP_ENABLED"

	// EnvRedditDisplayURLEnabled opts a deployment IN to redditConfig.displayUrl (#856), sent as the
	// display_url of every content item of the post this service authors for the ad (image, video,
	// carousel or text), which Reddit shows in place of the destination URL. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create that sets the field is
	// refused with a 400 before any job exists (and again at dispatch, before anything upstream), so
	// Self Serve can offer the field only where it is sent. It names no account resource, so it is
	// not role-gated. Turn it on per environment, in lfx-v2-argocd.
	EnvRedditDisplayURLEnabled = "REDDIT_DISPLAY_URL_ENABLED"

	// EnvRedditEventTrackersEnabled opts a deployment IN to redditConfig.eventTrackers (#861): the
	// third-party trackers sent as event_trackers on every ad the create makes, each a CLICK or
	// VIEW with an https URL on a domain Reddit accepts (GET /third_party_trackers, read before any
	// write). Only the exact value "true" enables it; unset or any other value fails closed, and a
	// create that sets the field is refused with a 400 before any job exists (and again at
	// dispatch). It names no account resource, so it is not role-gated. Turn it on per
	// environment, in lfx-v2-argocd.
	EnvRedditEventTrackersEnabled = "REDDIT_EVENT_TRACKERS_ENABLED"

	// EnvRedditBidStrategiesEnabled opts a deployment IN to redditConfig.bidding strategies
	// "targetCost" (Reddit TARGET_CPX) and "costCap" (MAXIMIZE_VOLUME) (#880): bidAmount is sent as
	// the campaign's bid_value, and the campaign and every ad group carry the strategy. Only the
	// exact value "true" enables it; unset or any other value fails closed, and a create naming
	// either strategy is refused with a 400 before any job exists (and again at dispatch, before
	// anything upstream). It names no account resource, so it is not role-gated. Turn it on per
	// environment, in lfx-v2-argocd.
	EnvRedditBidStrategiesEnabled = "REDDIT_BID_STRATEGIES_ENABLED"

	// EnvRedditDailyBudgetEnabled opts a deployment IN to redditConfig.budgetType (#549 gap 9):
	// "daily" creates the campaign with goal_type DAILY_SPEND, so budgetUsd is a per-day cap, and
	// "lifetime" keeps LIFETIME_SPEND. Only the exact value "true" enables it; unset or any other
	// value fails closed, and a create that sets the field (either value) is refused with a 400
	// before any job exists. It names no account resource, so it is not role-gated. Default off
	// because no live create has sent DAILY_SPEND on a budget-optimized campaign with an end_time;
	// the budget lever, settings readback and account monitor already read both goal types.
	EnvRedditDailyBudgetEnabled = "REDDIT_DAILY_BUDGET_ENABLED"

	// EnvRedditAdPerVariantEnabled opts a deployment IN to one ad per variant (#549 gap 6): a
	// Reddit create that authors its post (redditConfig.imageUrl or imageAssetId, no postUrl) and
	// carries two to five variants authors one promoted post and one ad per variant, instead of
	// one ad from the first variant. Only the exact value "true" enables it; unset or any other
	// value keeps the one-ad create. While on, such a create with more than five variants or a
	// blank or over-long variant headline is refused with a 400 before any job exists. It names
	// no account resource, so it is not role-gated. Default off because no live create has
	// authored more than one post or put more than one ad in an ad group.
	EnvRedditAdPerVariantEnabled = "REDDIT_AD_PER_VARIANT_ENABLED"

	// EnvRedditPixelListEnabled opts a deployment IN to the Reddit pixel picker read (#549 gap
	// 10), GET /projects/{project_id}/reddit-ads/pixels, which lists the pixels on the ad account
	// a Reddit create for the project uses. Only the exact value "true" enables it; unset or any
	// other value answers 400 "not supported" without contacting Reddit. The gateway admits only
	// global_marketing_ops to the route because the shared LF account lists every foundation's
	// pixels. Default off because the read is built from Reddit's public OpenAPI document
	// (list_pixels_by_ad_account) and has not been exercised against a live ad account.
	EnvRedditPixelListEnabled = "REDDIT_PIXEL_LIST_ENABLED"

	// EnvRedditAudienceCreateEnabled opts a deployment IN to the Reddit retargeting audience create
	// (#947), POST /projects/{project_id}/reddit-ads/retargeting-audiences, which creates a
	// PIXEL_RETARGETING or ENGAGEMENT_RETARGETING custom audience on the ad account a Reddit create
	// for the project uses (Reddit POST /ad_accounts/{id}/custom_audiences). Only the exact value
	// "true" enables it; unset or any other value answers 400 "not supported" without contacting
	// Reddit. The gateway admits only global_marketing_ops to the route because the audience is
	// made on the LF ad account every foundation shares. Default off because the create is built
	// from Reddit's public OpenAPI document (create_custom_audience) and has not been exercised
	// against a live ad account.
	EnvRedditAudienceCreateEnabled = "REDDIT_AUDIENCE_CREATE_ENABLED"

	// EnvRedditTargetingLookupEnabled opts a deployment IN to the Reddit targeting search (#870),
	// GET /projects/{project_id}/reddit-ads/targeting-search, which lists Reddit locations
	// (GET /targeting/geolocations) and interests (GET /targeting/interests) by name for the
	// create form's pickers. Only the exact value "true" enables it; unset or any other value
	// answers 400 "not supported" without contacting Reddit. The answer is Reddit's own taxonomy,
	// so the gateway admits campaign_manager (project-api). Default off because the read is built
	// from Reddit's public OpenAPI document and has not been exercised against a live account.
	EnvRedditTargetingLookupEnabled = "REDDIT_TARGETING_LOOKUP_ENABLED"

	// EnvRedditGenderLanguageDaypartingEnabled opts a deployment IN to redditConfig.gender,
	// languages and schedule (#549 gap 13): the ad group's targeting.gender and
	// targeting.languages, and the campaign's schedule (recurring weekly delivery windows). Only
	// the exact value "true" enables them; unset or any other value fails closed, and a create
	// naming any of them is refused with a 400 before any job exists. They name no account
	// resource, so they are not role-gated. Default off because no live create has sent any of
	// them; the shapes are from Reddit's public v3 OpenAPI document.
	EnvRedditGenderLanguageDaypartingEnabled = "REDDIT_GENDER_LANGUAGE_DAYPARTING_ENABLED"

	// EnvRedditVideoEnabled opts a deployment IN to Reddit VIDEO posts (#549 gap 5):
	// redditConfig.videoAssetId (a stored video/mp4) and redditConfig.thumbnailAssetId (a stored
	// PNG/JPEG), authored as a VIDEO post whose video and thumbnail Reddit fetches from short-lived
	// signed URLs. Only the exact value "true" enables it; unset or any other value fails closed,
	// and a create naming either field is refused with a 400 before any job exists (and again at
	// dispatch, before anything upstream).
	//
	// It names no account resource: it keeps an UNVERIFIED request shape (the legacy post body's
	// VIDEO type, media_url and thumbnail_url, from Reddit's published v3 OpenAPI schema; no live
	// create has sent it) off the shared ad account until a live probe confirms Reddit accepts the
	// post and fetches an MP4 from the signed route. Turn it on per environment, in lfx-v2-argocd.
	EnvRedditVideoEnabled = "REDDIT_VIDEO_ENABLED"

	// EnvRedditCarouselEnabled opts a deployment IN to Reddit CAROUSEL posts (#661, split from
	// #549 gap 5): redditConfig.carouselCards, 2 to 6 cards each naming a stored PNG/JPEG
	// (imageAssetId), a headline and a destination URL, authored as one CAROUSEL post whose images
	// Reddit fetches from short-lived signed URLs. Only the exact value "true" enables it; unset or
	// any other value fails closed, and a create naming carouselCards is refused with a 400 before
	// any job exists (and again at dispatch, before anything upstream).
	//
	// It names no account resource: it keeps an UNVERIFIED request shape (the legacy post body's
	// CAROUSEL type with one content entry per card, from Reddit's published v3 OpenAPI schema; no
	// live create has sent it) off the shared ad account until a paused live probe in a test
	// account confirms it. Turn it on per environment, in lfx-v2-argocd.
	EnvRedditCarouselEnabled = "REDDIT_CAROUSEL_ENABLED"

	// EnvRedditTextAdsEnabled opts a deployment IN to redditConfig.textBody (#1215): one Reddit TEXT post, a free-form ad
	// with a headline and a plain text body and no media. Only the exact value "true" enables it; unset or any other
	// value fails closed, and a create naming textBody is refused with a 400 before any job exists. It names no account
	// resource. The post shape is from Reddit's published v3 OpenAPI schema and no live create has sent it; turn it on,
	// in lfx-v2-argocd, only after a paused create passes.
	EnvRedditTextAdsEnabled = "REDDIT_TEXT_ADS_ENABLED"

	// EnvTwitterCreateTargetingEnabled opts a deployment IN to twitterConfig.geoTargets and
	// twitterConfig.languages (#564): country and language targeting criteria added to the line
	// item an X create makes (keywords, interestIds, conversationTopics, platforms, devices,
	// ageBucket and gender joined later, #564 gaps 4, 8 and 9). Only the exact value "true" enables them; unset or any other value
	// fails closed, and a create naming either is refused with a 400 before any job exists (and
	// again at dispatch, before anything upstream).
	//
	// It names no account resource: it keeps an UNVERIFIED request shape (built from X's published
	// v12 reference; no live create has sent a targeting criterion or read the location and
	// language lookups) off the shared ad account until a live create confirms it. Turn it on per
	// environment, in lfx-v2-argocd.
	EnvTwitterCreateTargetingEnabled = "TWITTER_CREATE_TARGETING_ENABLED"

	// EnvTwitterCustomAudiencesEnabled opts a deployment IN to X custom audiences (#564 gap 3): the
	// create inputs twitterConfig.customAudienceIds / excludedCustomAudienceIds (CUSTOM_AUDIENCE
	// targeting criteria, EQ and NE, on the new line item) and the picker read
	// GET /projects/{project_id}/twitter-ads/custom-audiences. Only the exact value "true" enables
	// them; unset or any other value fails closed: a create that sets either list is refused with
	// 400 before any job exists, and the read answers 400 "not supported".
	//
	// Both shapes come from X's published Ads API v12 reference and have NOT been exercised
	// against a live ad account. Turn it on in lfx-v2-argocd only after a live create confirms
	// them. Independent of it, an audience names a resource of the LF ad account every foundation
	// shares, so the create inputs also require global_marketing_ops
	// (service.TwitterMarketingOpsInputs) and the read sits in the gateway's marketing-ops-api rule.
	EnvTwitterCustomAudiencesEnabled = "TWITTER_CUSTOM_AUDIENCES_ENABLED"

	// EnvTwitterAudienceExpansionEnabled opts a deployment IN to twitterConfig.audienceExpansion
	// (#564 gap 11): the line item an X create makes is sent with audience_expansion BROAD, DEFINED
	// or EXPANDED. Only the exact value "true" enables it; unset or any other value fails closed,
	// and a create setting it is refused with a 400 before any job exists (and again at dispatch,
	// before anything upstream).
	//
	// It names no account resource: it keeps an UNVERIFIED line-item parameter (from X's published
	// v12 reference; no live create has sent it) off the shared ad account until a live create
	// confirms X accepts it on a WEBSITE_CLICKS line item. Turn it on per environment, in
	// lfx-v2-argocd.
	EnvTwitterAudienceExpansionEnabled = "TWITTER_AUDIENCE_EXPANSION_ENABLED"

	// EnvTwitterWebsiteConversionsEnabled opts a deployment IN to twitterConfig.goal and
	// twitterConfig.primaryWebEventTag (#564 gap 5): the line item an X create makes is sent with
	// goal WEBSITE_CONVERSIONS and its primary_web_event_tag, so X optimizes delivery toward the
	// conversions that web event tag records. Only the exact value "true" enables it; unset or any
	// other value fails closed, and a create setting either field is refused with a 400 before any
	// job exists (and again at dispatch, before anything upstream).
	//
	// It keeps UNVERIFIED line-item parameters (from X's published v12 reference; no live create
	// has sent them) off the shared ad account until a live create confirms X accepts them on a
	// WEBSITE_CLICKS line item. Turn it on per environment, in lfx-v2-argocd.
	EnvTwitterWebsiteConversionsEnabled = "TWITTER_WEBSITE_CONVERSIONS_ENABLED"

	// EnvTwitterFollowerLookalikesEnabled opts a deployment IN to
	// twitterConfig.followerLookalikeUserIds (#564 gap 4c): each id becomes a
	// SIMILAR_TO_FOLLOWERS_OF_USER criterion on the line item an X create makes. Only the exact
	// value "true" enables it; unset or any other value fails closed, and a create setting it is
	// refused with a 400 before any job exists (and again at dispatch, before anything upstream).
	//
	// It names no account resource (a public user id). It keeps an UNVERIFIED targeting type off
	// the shared ad account until a live create confirms it: X has no user lookup, so an id X
	// refuses fails at its criterion POST and leaves a PAUSED partial for reconciliation.
	EnvTwitterFollowerLookalikesEnabled = "TWITTER_FOLLOWER_LOOKALIKES_ENABLED"

	// EnvTwitterTweetVariantsEnabled opts a deployment IN to twitterConfig.variants (#564 gap 10):
	// one authored, promoted tweet per variant (at most 5) on the line item an X create makes. Only
	// the exact value "true" enables it; unset or any other value fails closed, and a create setting
	// it is refused with a 400 before any job exists (and again at dispatch). It names no account
	// resource; it keeps several tweet publishes per create off the shared ad account until a live
	// create confirms them.
	EnvTwitterTweetVariantsEnabled = "TWITTER_TWEET_VARIANTS_ENABLED"

	// EnvTwitterWebsiteCardEnabled opts a deployment IN to twitterConfig.card (#564 gap 6): a
	// website card (POST accounts/:account_id/cards: the creative's media, a headline, the UTM'd
	// registration URL) attached by card_uri to the tweet(s) an X create authors. Only the exact
	// value "true" enables it; unset or any other value fails closed, and a create setting it is
	// refused with a 400 before any job exists (and again at dispatch). It names no account
	// resource; it keeps an UNVERIFIED request body (from X's published reference) off the shared
	// ad account until a live create confirms it.
	EnvTwitterWebsiteCardEnabled = "TWITTER_WEBSITE_CARD_ENABLED"

	// EnvTwitterVideoEnabled opts a deployment IN to twitterConfig.videoAssetId (#564 gap 7): a
	// stored MP4 uploaded as amplify_video (chunked initialize/append/finalize, then STATUS polled
	// for at most 30 s) and attached to the tweet(s) an X create authors. Only the exact value
	// "true" enables it; unset or any other value fails closed, and a create setting it is refused
	// with a 400 before any job exists (and again at dispatch). Blocker before enabling: measure
	// X's amplify_video processing time for a 20-30 MiB MP4 against the 30 s bound, which runs
	// inside the two-minute provider call and must not be lengthened.
	EnvTwitterVideoEnabled = "TWITTER_VIDEO_ENABLED"

	// EnvTwitterKeywordAddEnabled opts a deployment IN to the positive keyword add lever on an
	// existing X campaign (#564 gap 12): POST .../keyword-targeting/additions, one BROAD_KEYWORD
	// targeting criterion (operator_type EQ) per keyword on the line item this service created.
	// Only the exact value "true" enables it; unset or any other value fails closed, and the
	// endpoint answers 400 "not supported or not enabled" before X is contacted.
	//
	// It names no account resource: it keeps an UNVERIFIED write (a positive keyword criterion
	// POST on a live line item, built from X's published v12 reference; no live call has added
	// one) off the shared ad account until a live add confirms the criterion shape. Turn it on per
	// environment, in lfx-v2-argocd.
	EnvTwitterKeywordAddEnabled = "TWITTER_KEYWORD_ADD_ENABLED"

	// EnvRedditKeywordAddEnabled opts a deployment IN to the positive keyword add on an existing
	// Reddit campaign (#891): POST .../keyword-targeting/additions appends to the `keywords` of the
	// campaign's keyword ad group, with the same whole-targeting write the removal and the negative
	// add use. Only the exact value "true" enables it, and EnvRedditKeywordTargetingWritesEnabled
	// must be "true" as well; otherwise the endpoint answers 400 "not supported or not enabled"
	// before Reddit is contacted. It is a separate gate because an add WIDENS delivery on a live
	// paid campaign, which the removal and the negative add never do. Turn it on per environment,
	// in lfx-v2-argocd.
	EnvRedditKeywordAddEnabled = "REDDIT_KEYWORD_ADD_ENABLED"

	// EnvGoogleAdsKeywordAddEnabled opts a deployment IN to the positive keyword add on a live
	// Google Ads Search campaign (G28, #926): POST .../keyword-targeting/additions creates keyword
	// criteria in an ad group this service created for the campaign. Only the exact value "true"
	// enables it; otherwise the endpoint answers 400 "not supported or not enabled" before Google
	// is contacted. A gate of its own because an add WIDENS delivery on a live paid campaign and
	// no live add has run yet. Turn it on per environment, in lfx-v2-argocd.
	EnvGoogleAdsKeywordAddEnabled = "GOOGLE_ADS_KEYWORD_ADD_ENABLED"

	// EnvGoogleAdsNegativeKeywordRemoveEnabled opts a deployment IN to the negative keyword edits on
	// a live Google Ads campaign this service created (G29, #955): removing negative keyword criteria
	// the campaign holds (POST .../negative-keywords/removals) and attaching or detaching shared
	// negative keyword lists (POST .../shared-negative-lists). Only the exact value "true" enables
	// them; otherwise both answer 400 before Google is contacted. A gate of its own because a
	// removal or a detach WIDENS delivery on a live paid campaign and no live edit has run yet.
	// The read of the campaign's negatives (GET .../google-negatives) is not gated. Turn it on per
	// environment, in lfx-v2-argocd.
	EnvGoogleAdsNegativeKeywordRemoveEnabled = "GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED"

	// EnvRedditTargetingUpdateEnabled opts a deployment IN to the Reddit arm of
	// update-campaign-targeting (#903): PATCH .../campaigns/{campaign_id}/targeting with
	// reddit_targeting replaces the communities, interests, geolocations and excluded
	// geolocations of the ad groups an existing Reddit campaign's create recorded, with the same
	// whole-targeting write the keyword levers use. Only the exact value "true" enables it;
	// otherwise the endpoint answers 400 for Reddit campaigns before Reddit is contacted. No such
	// write has been sent to a live Reddit account. Turn it on per environment, in lfx-v2-argocd.
	// It also gates get-campaign-targeting's read-only Reddit arm (#912), which exists only to
	// feed this update: 400 while off.
	EnvRedditTargetingUpdateEnabled = "REDDIT_TARGETING_UPDATE_ENABLED"

	// EnvRedditEntityStatusEnabled opts a deployment IN to the per-entity pause/resume levers on a
	// Reddit campaign (cs#900): toggle-reddit-ad-group-status and toggle-reddit-ad-status, one
	// configured_status PATCH on ONE ad group or ad the create recorded. Only the exact value "true"
	// enables them; otherwise each answers 400 before anything is read or written. A campaign resume
	// honours a deliberate-pause record whatever this says, so turning it off never re-activates an
	// ad group or ad an operator paused. Turn it on per environment, in lfx-v2-argocd, once a live
	// pause and resume have been verified on a staging account.
	EnvRedditEntityStatusEnabled = "REDDIT_ENTITY_STATUS_ENABLED"

	// EnvRedditAdCreativeUpdateEnabled opts a deployment IN to the creative lever of one Reddit ad
	// (cs#945): change-reddit-ad-creative authors a new promoted post (headline and image, as the
	// create authors one) and points ONE ad the create recorded at it with a PATCH /ads/{id}
	// {post_id[, click_url]}. Only the exact value "true" enables it; otherwise it answers 400 before
	// anything is read or written. Turn it on per environment, in lfx-v2-argocd, once a probe on a
	// paused test campaign (GET the ad, PATCH post_id, GET again) has confirmed Reddit applies it.
	EnvRedditAdCreativeUpdateEnabled = "REDDIT_AD_CREATIVE_UPDATE_ENABLED"

	// EnvRedditScheduleUpdateEnabled opts a deployment IN to the Reddit end-date update lever
	// (#903): PATCH .../campaigns/{campaign_id}/schedule moves a live Reddit campaign's end_time on
	// the campaign and on every ad group the create recorded. Only the exact value "true" enables
	// it; otherwise the endpoint answers 400 for Reddit campaigns before Reddit is contacted. Off by
	// default: no end_time PATCH has been sent to a live Reddit account. Turn it on per
	// environment, in lfx-v2-argocd, once a paused probe campaign passes.
	EnvRedditScheduleUpdateEnabled = "REDDIT_SCHEDULE_UPDATE_ENABLED"

	// EnvGoogleAdsScheduleUpdateEnabled opts a deployment IN to the Google Ads arm of the flight-date
	// lever (#925, Google brief row G26): PATCH .../campaigns/{campaign_id}/schedule moves a live
	// Google Ads campaign's end_date_time, and its start_date_time while it has not started. Only the
	// exact value "true" enables it; otherwise the endpoint answers 400 for Google Ads campaigns
	// before Google is contacted. Off by default: no flight-date mutate has been sent to a live
	// Google Ads account. Turn it on per environment, in lfx-v2-argocd, once a paused probe passes.
	EnvGoogleAdsScheduleUpdateEnabled = "GOOGLE_ADS_SCHEDULE_UPDATE_ENABLED"

	// EnvMetaScheduleUpdateEnabled opts a deployment IN to the Meta arm of the end-date lever (#979):
	// PATCH .../campaigns/{campaign_id}/schedule moves end_time on the ad set the create recorded.
	// Only the exact value "true" enables it; otherwise the endpoint answers 400 for Meta campaigns
	// before Meta is contacted. Off by default: no end_time update has been sent to a live Meta ad
	// account. Turn it on per environment, in lfx-v2-argocd, once a paused probe passes.
	EnvMetaScheduleUpdateEnabled = "META_SCHEDULE_UPDATE_ENABLED"

	// EnvMetaTargetingUpdateEnabled opts a deployment IN to update-campaign-targeting for Meta (#981):
	// the ad set's audience and locations replaced after create. Only the exact value "true" enables
	// it; anything else answers 400 before any credential is resolved. Each member also needs the flag
	// create gates it behind. Off by default until a paused live probe passes. It also gates
	// get-campaign-targeting's read-only Meta arm (#1248), which exists only to feed this update.
	EnvMetaTargetingUpdateEnabled = "META_TARGETING_UPDATE_ENABLED"

	// EnvGoogleAdsBidStrategyUpdateEnabled opts a deployment IN to the Google Ads bid strategy
	// lever (G27, #954): PATCH .../campaigns/{campaign_id}/google-bid-strategy switches a live
	// Google Ads campaign between the strategies the create path offers, or changes its target CPA
	// or ROAS, in one campaigns:mutate. Only the exact value "true" enables it; otherwise the
	// endpoint answers 400 before Google is contacted. Off by default: no such mutate has been
	// sent to a live Google Ads account. Turn it on per environment, in lfx-v2-argocd, once a
	// paused probe passes. The read (GET of the same path) is not gated.
	EnvGoogleAdsBidStrategyUpdateEnabled = "GOOGLE_ADS_BID_STRATEGY_UPDATE_ENABLED"

	// EnvGoogleAdsAdStatusEnabled opts a deployment IN to the Google Ads per-ad pause/resume lever
	// (C17 step 1, G31, #1021): POST .../campaigns/{campaign_id}/google-ad-groups/{ad_group_id}/ads/{ad_id}/status,
	// one adGroupAds:mutate of ONE ad's status. Only the exact value "true" enables it; otherwise it
	// answers 400 before anything is read or written. A campaign resume honours a deliberate-pause
	// record whatever this says, so turning it off never re-activates an ad an operator paused. The
	// list read (GET .../google-ads) is not gated. Off by default until a paused probe confirms it.
	EnvGoogleAdsAdStatusEnabled = "GOOGLE_ADS_AD_STATUS_ENABLED"

	// EnvGoogleAdsAdGroupStatusEnabled opts a deployment IN to the Google Ads per-ad-group
	// pause/resume lever (C17, G31, #1111): POST .../campaigns/{campaign_id}/google-ad-groups/{ad_group_id}/status,
	// one adGroups:mutate of ONE ad group's status. Only the exact value "true" enables it;
	// otherwise it answers 400 before anything is read or written. A campaign resume honours a
	// deliberate-pause record whatever this says, so turning it off never re-activates an ad group
	// an operator paused. Off by default until a paused probe confirms it.
	EnvGoogleAdsAdGroupStatusEnabled = "GOOGLE_ADS_AD_GROUP_STATUS_ENABLED"

	// EnvGoogleAdsLocationUpdateEnabled opts a deployment IN to the Google Ads location change
	// (C18 / G30, #1060): PUT .../campaigns/{campaign_id}/google-locations sets a live campaign's
	// targeted (and optionally excluded) locations in one campaignCriteria:mutate of removes and
	// creates. Only the exact value "true" enables it; otherwise it answers 400 before Google is
	// contacted. The read (GET of the same path) is not gated. Off by default until a validateOnly
	// probe on a paused campaign passes.
	EnvGoogleAdsLocationUpdateEnabled = "GOOGLE_ADS_LOCATION_UPDATE_ENABLED"

	// EnvGoogleAdsRecommendationsApplyEnabled opts a deployment IN to applying or dismissing one
	// Google recommendation on a live campaign this service created (C30 part 2, #1098): POST
	// .../campaigns/{campaign_id}/recommendations/changes. Only KEYWORD recommendations are
	// applied (and only while EnvGoogleAdsKeywordAddEnabled is also "true"), with no bid; any type
	// may be dismissed. Only the exact value "true" enables it; otherwise it answers 400 before
	// Google is contacted. The read (GET .../recommendations) is not gated. Off by default until a
	// probe on a paused campaign passes.
	EnvGoogleAdsRecommendationsApplyEnabled = "GOOGLE_ADS_RECOMMENDATIONS_APPLY_ENABLED"

	// EnvGoogleAdsAdScheduleUpdateEnabled opts a deployment IN to the Google Ads ad schedule change
	// (C18 / G30, #1079): PUT .../campaigns/{campaign_id}/google-ad-schedules sets a live campaign's
	// ad schedule in one campaignCriteria:mutate of removes, bid modifier updates and creates. Only
	// the exact value "true" enables it; otherwise it answers 400 before Google is contacted. The
	// read (GET of the same path) is not gated. Off by default until a validateOnly probe on a
	// paused campaign passes.
	EnvGoogleAdsAdScheduleUpdateEnabled = "GOOGLE_ADS_AD_SCHEDULE_UPDATE_ENABLED"

	// EnvGoogleAdsAdTextUpdateEnabled opts a deployment IN to the Google Ads ad text change (C17
	// step 2, G31, #1101): PUT .../google-ad-groups/{ad_group_id}/ads/{ad_id}/text changes one live
	// ad's headlines, descriptions, long headline, business name or display paths in one ads:mutate.
	// Only the exact value "true" enables it; otherwise it answers 400 before Google is contacted.
	// The read (GET of the same path) is not gated. Off by default until a validateOnly probe on a
	// paused campaign passes.
	EnvGoogleAdsAdTextUpdateEnabled = "GOOGLE_ADS_AD_TEXT_UPDATE_ENABLED"

	// EnvGoogleAdsAdGroupAddEnabled opts a deployment IN to adding an ad group to a live Search
	// campaign (C17 step 3, #1116): POST .../google-ad-groups creates one PAUSED ad group with its
	// keywords and 1-3 responsive search ads. Only the exact value "true" enables it; otherwise it
	// answers 400 before Google is contacted. Off by default until a validateOnly probe on a paused
	// campaign passes.
	EnvGoogleAdsAdGroupAddEnabled = "GOOGLE_ADS_AD_GROUP_ADD_ENABLED"

	// EnvGoogleAdsAssetUpdateEnabled opts a deployment IN to the Google Ads sitelink, callout and
	// structured snippet change (C19 / G32, #1069): PUT .../campaigns/{campaign_id}/google-campaign-assets
	// sets a live campaign's links of those types in one googleAds:mutate of asset creates, link
	// creates and link removes. Only the exact value "true" enables it; otherwise it answers 400
	// before Google is contacted. The read (GET of the same path) is not gated. Off by default
	// until a validateOnly probe on a paused campaign passes.
	EnvGoogleAdsAssetUpdateEnabled = "GOOGLE_ADS_ASSET_UPDATE_ENABLED"

	// EnvGoogleAdsPMaxSearchThemesUpdateEnabled opts a deployment IN to the Google Ads Performance
	// Max search theme change (C20 / G33, #1076): PUT .../campaigns/{campaign_id}/google-asset-groups/
	// {asset_group_id}/search-themes sets one asset group's search themes in one
	// assetGroupSignals:mutate of removes and creates. Only the exact value "true" enables it;
	// otherwise it answers 400 before Google is contacted. The read (GET .../google-search-themes)
	// is not gated. Off by default until a validateOnly probe on a paused campaign passes.
	EnvGoogleAdsPMaxSearchThemesUpdateEnabled = "GOOGLE_ADS_PMAX_SEARCH_THEMES_UPDATE_ENABLED"

	// EnvMetaConversionsMetricsEnabled opts a deployment IN to conversions in the Meta metrics read
	// (#550 gap 6) and the daily performance read (#1009): for a campaign whose create result
	// records a conversion event (the conversions objective, #559, or website leads, #1134) or a custom
	// conversion (#1139), the Insights read also requests
	// `actions` and reports the matching action type's count as conversions. Only the exact value
	// "true" enables it; unset or any other value keeps the read exactly as before (conversions
	// unavailable, no `actions` requested). A read-only change, but the event-to-action-type mapping
	// comes from Meta's reference and has not been checked against a live account, and a wrong
	// mapping would count another action, or leave conversions unavailable and hide real ones. Turn it
	// on per environment, in lfx-v2-argocd.
	EnvMetaConversionsMetricsEnabled = "META_CONVERSIONS_METRICS_ENABLED"

	// EnvMicrosoftAudiencesEnabled opts a deployment IN to microsoftConfig.audienceIds,
	// excludedAudienceIds and audienceBidAdjustment (#563 gap 4): remarketing lists observed (bid
	// only) and excluded on the ad group a Microsoft create makes. Only the exact value "true"
	// enables them; unset or any other value fails closed, and a create naming any of the three is
	// refused with a 400 before any job exists (and again at dispatch, before anything upstream).
	//
	// The shapes come from Microsoft's published Campaign Management v13 reference and have NOT
	// been exercised against a live account. Independent of it, a remarketing list is a resource of
	// the LF Microsoft Advertising account every foundation shares, so the lists also require
	// global_marketing_ops (service.MicrosoftMarketingOpsInputs). Turn it on in lfx-v2-argocd only
	// after a live create confirms the lookup and the criterion shapes.
	EnvMicrosoftAudiencesEnabled = "MICROSOFT_AUDIENCES_ENABLED"

	// EnvMicrosoftCreateTargetingEnabled opts a deployment IN to microsoftConfig.excludedGeoTargets,
	// proximityTargets and languages (#563 gaps 5-6): negative location and radius criteria on the
	// new campaign, and its ad languages. Only the exact value "true" enables them; unset or any
	// other value fails closed, and a create naming any of the three is refused with a 400 before
	// any job exists (and again at dispatch, before anything upstream).
	//
	// It names no account resource: it keeps UNVERIFIED request shapes (built from Microsoft's
	// published Campaign Management v13 reference; no live create has sent them) off the shared
	// account until a live create confirms them. Turn it on per environment, in lfx-v2-argocd.
	EnvMicrosoftCreateTargetingEnabled = "MICROSOFT_CREATE_TARGETING_ENABLED"

	// EnvMicrosoftSearchNetworkEnabled opts a deployment IN to microsoftConfig.searchPartners
	// (#563 gap 11): the new ad group's AdGroup.Network, Microsoft's own sites with or without its
	// syndicated search partners. Only the exact value "true" enables it; unset or any other value
	// fails closed, and a create naming it is refused with a 400 before any job exists (and again
	// at dispatch, before anything upstream). It names no account resource; it keeps an
	// UNVERIFIED request shape (from the v13 reference) off the shared account until a live create
	// confirms it.
	EnvMicrosoftSearchNetworkEnabled = "MICROSOFT_SEARCH_NETWORK_ENABLED"

	// EnvMicrosoftAdScheduleEnabled opts a deployment IN to microsoftConfig.adSchedules (#563 gap
	// 10): day-time criteria (dayparting, with an optional bid adjustment per window) on the new
	// campaign. Only the exact value "true" enables it; unset or any other value fails closed, and
	// a create naming it is refused with a 400 before any job exists (and again at dispatch). It
	// names no account resource; it keeps an UNVERIFIED request shape (from the v13 reference) off
	// the shared account until a live create confirms it.
	EnvMicrosoftAdScheduleEnabled = "MICROSOFT_AD_SCHEDULE_ENABLED"

	// EnvMicrosoftBidAdjustmentsEnabled opts a deployment IN to microsoftConfig.deviceBidAdjustments,
	// ageBidAdjustments and genderBidAdjustments (#563 gap 8): biddable device, age and gender
	// criteria on the new campaign. Only the exact value "true" enables them; unset or any other
	// value fails closed, and a create naming any of them is refused with a 400 before any job
	// exists (and again at dispatch). They name no account resource; the flag keeps UNVERIFIED
	// request shapes (from the v13 reference) off the shared account until a live create confirms
	// them, notably that a device criterion can be ADDED to a new campaign.
	EnvMicrosoftBidAdjustmentsEnabled = "MICROSOFT_BID_ADJUSTMENTS_ENABLED"

	// EnvMicrosoftSharedNegativeListsEnabled opts a deployment IN to
	// microsoftConfig.sharedNegativeKeywordListIds (#563 gap 9): existing account-level negative
	// keyword lists, verified by a GetSharedEntities read before anything is created and associated
	// with the confirmed campaign (SetSharedEntityAssociations). Only the exact value "true" enables
	// it; unset or any other value fails closed, and a create naming it is refused with a 400
	// before any job exists (and again at dispatch). The lists belong to the shared LF account, so
	// they also need global_marketing_ops; the flag keeps an UNVERIFIED request shape (from the v13
	// reference) off the shared account until a live create confirms it.
	EnvMicrosoftSharedNegativeListsEnabled = "MICROSOFT_SHARED_NEGATIVE_LISTS_ENABLED"

	// EnvMicrosoftStructuredSnippetsEnabled opts a deployment IN to
	// microsoftConfig.structuredSnippets (#563 gap 13): StructuredSnippetAdExtension entries created
	// at create time and associated with the confirmed campaign. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create naming it is refused with a
	// 400 before any job exists (and again at dispatch). It names no account resource; it keeps an
	// UNVERIFIED request shape (from the v13 reference) off the shared account until a live create
	// confirms it.
	EnvMicrosoftStructuredSnippetsEnabled = "MICROSOFT_STRUCTURED_SNIPPETS_ENABLED"

	// EnvMicrosoftLogoExtensionEnabled opts a deployment IN to microsoftConfig.logoAssetId and
	// logoBusinessName (#563 gap 13): a stored PNG/JPEG creative asset uploaded as an Image1x1
	// media and attached to the confirmed campaign as a LogoAdExtension. Only the exact value
	// "true" enables it; unset or any other value fails closed, and a create naming either field
	// is refused with a 400 before any job exists (and again at dispatch). A newly uploaded image
	// names no account resource; the flag keeps an UNVERIFIED request shape (from the v13
	// reference) off the shared account until a live create confirms it.
	EnvMicrosoftLogoExtensionEnabled = "MICROSOFT_LOGO_EXTENSION_ENABLED"

	// EnvMicrosoftRemarketingListsEnabled opts a deployment IN to the remarketing-list picker read
	// (#563 gap 4 follow-up, GET /projects/{project_id}/microsoft-ads/remarketing-lists): every
	// remarketing list on the account a Microsoft create for the project uses, live from
	// GetAudiencesByIds. Only the exact value "true" enables it; unset or any other value answers
	// the read 400 "not supported" before Microsoft is contacted. The read lists every
	// foundation's lists on the shared account, so the gateway admits only global_marketing_ops to
	// it; the flag keeps an UNVERIFIED read (from the v13 reference) off until a live call confirms
	// it.
	EnvMicrosoftRemarketingListsEnabled = "MICROSOFT_REMARKETING_LISTS_ENABLED"

	// EnvMicrosoftConversionGoalsEnabled opts a deployment IN to microsoftConfig.conversionGoalIds
	// and the conversion bidding strategies (bidding.strategy "maxConversions" and "targetCpa")
	// (#563 gap 7): EXISTING conversion goals verified with one GetConversionGoalsByIds read before
	// anything is created and set as the new campaign's GoalIds, and a MaxConversions bid strategy
	// with an optional TargetCpa. Only the exact value "true" enables it; unset or any other value
	// fails closed, and a create naming any of it is refused with a 400 before any job exists (and
	// again at dispatch). The goals belong to the shared account, so conversionGoalIds also needs
	// global_marketing_ops. It keeps an UNVERIFIED request shape (from the v13 reference) off the
	// shared account until a live create confirms it.
	EnvMicrosoftConversionGoalsEnabled = "MICROSOFT_CONVERSION_GOALS_ENABLED"

	// EnvMicrosoftAdExtensionsEnabled opts a deployment IN to microsoftConfig.sitelinks and
	// microsoftConfig.callouts (#563), created at create time as SitelinkAdExtension and
	// CalloutAdExtension entries and associated with the new Search campaign. Only the exact value
	// "true" enables them; unset or any other value fails closed, and a create naming either is
	// refused with a 400 before any job exists (and again at dispatch, before anything upstream).
	//
	// It names no account resource (the extensions are created new for the campaign): it keeps an
	// UNVERIFIED request shape, built from the v13 Campaign Management reference with no live
	// create having sent it, off the shared ad account until a live create confirms it. Turn it on
	// per environment, in lfx-v2-argocd.
	EnvMicrosoftAdExtensionsEnabled = "MICROSOFT_AD_EXTENSIONS_ENABLED"

	// EnvMicrosoftAdGroupsEnabled opts a deployment IN to microsoftConfig.adGroups (#563 gap 12):
	// up to five ad groups under one Microsoft campaign, each with its own name suffix, keywords,
	// negative keywords, remarketing lists and ad copy. Only the exact value "true" enables it;
	// unset or any other value fails closed, and a create naming it is refused with a 400 before
	// any job exists (and again at dispatch). Each per-group field also stays behind its own
	// single-group flag (ad copy, negatives, remarketing lists) and the lists behind
	// global_marketing_ops. It keeps an UNVERIFIED multi-ad-group create off the shared account
	// until a live create confirms it.
	EnvMicrosoftAdGroupsEnabled = "MICROSOFT_AD_GROUPS_ENABLED"

	// EnvTwitterMetricsEnabled opts a deployment IN to the two X (Twitter) Ads features built on
	// X's asynchronous stats-jobs API: the ACCOUNT MONITOR
	// (GET /projects/{project_id}/connection-twitter-ads/account-monitor) and the AUDIENCE READ
	// (GET /projects/{project_id}/twitter-ads/audience). Only the exact value "true" enables them;
	// unset or any other value fails closed and both endpoints answer 400 "not supported", the
	// same shape as Reddit and Microsoft above.
	//
	// The monitor reads X's asynchronous stats-jobs API (active_entities, job create, job
	// status, a downloaded gzip results file), implemented from X's published documentation
	// and NOT exercised against a live X Ads account: no credentials were available. It gates
	// only these two stats-job features — X's per-campaign metrics read is a different, synchronous endpoint and
	// is not affected. Once the contract is verified the default flips and this constant goes
	// away.
	EnvTwitterMetricsEnabled = "TWITTER_METRICS_ENABLED"

	// EnvGoogleAdsDemandGenAudienceEnabled opts a deployment IN to googleAdsConfig.demandGenAudience
	// (#459): one existing Google Ads Audience attached to a Demand Gen ad group, and to each
	// googleAdsConfig.demandGenAdGroups[].audience (#460), the same input on a named ad group,
	// and to googleAdsConfig.demandGenDemographics.audienceSegments (#498), existing user lists put
	// in the demographic Audience. Only the exact value "true" enables them; unset or any other value fails closed, and a
	// create naming one is refused before anything upstream exists.
	//
	// A per-deployment opt-in, off by default; ops turns it on by setting it to exactly "true"
	// in lfx-v2-argocd. The Audience is checked against the connected Google Ads account (same
	// customer id). That account is shared by every foundation and campaign_manager includes
	// foundation executive directors, so create-campaigns also requires global_marketing_ops on
	// the project for any Demand Gen audience (service.GoogleAdsMarketingOpsInputs). The Display,
	// Performance Max and shared-list flags below share that check.
	EnvGoogleAdsDemandGenAudienceEnabled = "GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED"

	// EnvGoogleAdsDisplayAudiencesEnabled opts a deployment IN to the Display audience lists
	// that name an ACCOUNT-OWNED segment (#462): googleAdsConfig.audienceSegments on the
	// "display" channel, customAudiences and customAffinities, and the Display user-list
	// exclusions (#475; a Search campaign's, #762, are not behind it). Only the exact value "true"
	// enables them; unset or any other value fails closed, and a create naming one is refused
	// before anything upstream exists.
	//
	// A per-deployment opt-in, off by default, like EnvGoogleAdsDemandGenAudienceEnabled: ops
	// turns it on by setting it to exactly "true" in lfx-v2-argocd. Each segment is checked
	// against the connected Google Ads account (same customer id). That account is shared by
	// every foundation and campaign_manager includes foundation executive directors, so
	// create-campaigns also requires global_marketing_ops on the project for any of these
	// segments (service.GoogleAdsMarketingOpsInputs). userInterests (Google's own
	// affinity and in-market categories) and excludedPlacements (public domains) name no
	// account resource and are not gated.
	EnvGoogleAdsDisplayAudiencesEnabled = "GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED"

	// EnvGoogleAdsCleanCampaignNamesEnabled opts a deployment IN to #786's clean Google campaign
	// names: a create with googleAdsConfig.campaignName names the campaign exactly that (8
	// segments, no brief-id suffix) and records its identity as a Google Ads campaign label
	// `lfx:<brief-id>:<channel>:<slot>` instead. Off until the label calls (labels:mutate,
	// campaignLabels:mutate, GAQL FROM label / campaign_label) are probed against the live
	// account. Only the exact value "true" enables it; unset or any other value fails closed to
	// the suffixed names `<campaignName> | <suffix>` and no label, exactly as before #786.
	EnvGoogleAdsCleanCampaignNamesEnabled = "GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED"

	// EnvGoogleAdsDisplayResumeEnabled opts a deployment IN to finishing a stuck Display create
	// (#839): a create that meets this brief's own Display campaign, PAUSED, with every ad group
	// it names in place, its budget and criteria matching the brief and an ad group missing its responsive display
	// ad (an earlier attempt's ad mutate was refused) adds the ad to the EXISTING ad group instead
	// of being refused as campaign_name_taken. Off until its GAQL reads are probed against the
	// live account. Only the exact value "true" enables it; unset or any other value keeps the
	// refusal.
	EnvGoogleAdsDisplayResumeEnabled = "GOOGLE_ADS_DISPLAY_RESUME_ENABLED"

	// EnvGoogleAdsDemandGenChannelsEnabled opts a deployment IN to
	// googleAdsConfig.demandGenChannels (G14): the channels a Demand Gen campaign's ad groups
	// serve on, sent as each ad group's demandGenAdGroupSettings.channelControls. Only the exact
	// value "true" enables it; unset or any other value fails closed, and a create naming any is
	// refused before anything upstream exists. Turn it on per environment in lfx-v2-argocd.
	EnvGoogleAdsDemandGenChannelsEnabled = "GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED"

	// EnvGoogleAdsFrequencyCapEnabled opts a deployment IN to googleAdsConfig.frequencyCap (G13):
	// impressions per user per day, week or month, sent as a Display campaign's frequencyCaps.
	// Only the exact value "true" enables it; unset or any other value fails closed, and a create
	// naming one is refused before anything upstream exists. Like
	// EnvGoogleAdsDemographicTargetingEnabled it keeps a request shape no live create has
	// exercised off the shared account; turn it on per environment in lfx-v2-argocd.
	EnvGoogleAdsFrequencyCapEnabled = "GOOGLE_ADS_FREQUENCY_CAP_ENABLED"

	// EnvGoogleAdsCombinedAudiencesEnabled opts a deployment IN to googleAdsConfig.combinedAudiences
	// and each displayAdGroups entry's combinedAudiences (#972): existing combined audiences
	// targeted on a Display ad group as combinedAudience criteria. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create naming any combined audience
	// is refused before anything upstream exists. Like EnvGoogleAdsContentSuitabilityEnabled it
	// keeps a request shape no live create has exercised off the shared account; turn it on per
	// environment in lfx-v2-argocd.
	EnvGoogleAdsCombinedAudiencesEnabled = "GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED"

	// EnvGoogleAdsContentSuitabilityEnabled opts a deployment IN to
	// googleAdsConfig.excludedContentLabels (G15): Google content labels (SEXUALLY_SUGGESTIVE,
	// TRAGEDY, SOCIAL_ISSUES, …) sent as negative CONTENT_LABEL campaign criteria on Display and
	// Demand Gen. Only the exact value "true" enables it; unset or any other value fails closed,
	// and a create naming any label is refused before anything upstream exists. Like
	// EnvGoogleAdsFrequencyCapEnabled it keeps a request shape no live create has exercised off
	// the shared account; turn it on per environment in lfx-v2-argocd.
	EnvGoogleAdsContentSuitabilityEnabled = "GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED"

	// EnvGoogleAdsTotalBudgetEnabled opts a deployment IN to googleAdsConfig.lifetimeBudget (G16):
	// the budget is a campaign total budget (period CUSTOM_PERIOD, total_amount_micros) for the
	// whole flight instead of an average daily one. Only the exact value "true" enables it; unset
	// or any other value fails closed, and a create asking for it is refused before anything
	// upstream exists. Like EnvGoogleAdsFrequencyCapEnabled it keeps a request shape no live
	// create has exercised off the shared account; turn it on per environment in lfx-v2-argocd.
	EnvGoogleAdsTotalBudgetEnabled = "GOOGLE_ADS_TOTAL_BUDGET_ENABLED"

	// EnvGoogleAdsTrackingEnabled opts a deployment IN to googleAdsConfig.trackingUrlTemplate,
	// finalUrlSuffix and urlCustomParameters (G34): the campaign's tracking template, final URL
	// suffix and custom parameters, set at create on every channel. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create naming any of them is
	// refused before anything upstream exists. Turn it on per environment in lfx-v2-argocd.
	EnvGoogleAdsTrackingEnabled = "GOOGLE_ADS_TRACKING_ENABLED"

	// EnvMetaCallToActionEnabled opts a deployment IN to metaConfig.callToAction (#550): the
	// button on every Meta ad (SIGN_UP, BUY_TICKETS, …) instead of the fixed LEARN_MORE. Only the
	// exact value "true" enables it; unset or any other value fails closed, and a create carrying
	// the field is refused with a 400 before any job exists. Off by default until the creative
	// payload is verified against a live ad account. It names no account resource, so it needs no
	// global_marketing_ops.
	EnvMetaCallToActionEnabled = "META_CALL_TO_ACTION_ENABLED"

	// EnvMetaConversionEventEnabled opts a deployment IN to metaConfig.conversionEvent (#550): the
	// promoted object's custom_event_type for the conversions objective (COMPLETE_REGISTRATION,
	// LEAD, …) instead of the fixed PURCHASE. Same rules as EnvMetaCallToActionEnabled.
	EnvMetaConversionEventEnabled = "META_CONVERSION_EVENT_ENABLED"

	// EnvMetaWebsiteLeadsEnabled opts a deployment IN to metaConfig.conversionEvent on the leads
	// objective (#1134): with a pixelId it makes an OUTCOME_LEADS campaign that optimizes for the event
	// on the website. EnvMetaConversionEventEnabled does not apply there, and this flag does not apply
	// to the conversions objective. Only the exact value "true" enables it; anything else refuses the
	// field on leads with a 400 before any job exists. Off by default until the payload is verified
	// against a live ad account.
	EnvMetaWebsiteLeadsEnabled = "META_WEBSITE_LEADS_ENABLED"

	// EnvMetaConversionsPixelRoleEnabled makes metaConfig.pixelId on the conversions objective need
	// global_marketing_ops (#1171), as it does on a website leads campaign. Unlike the flags around it, it
	// restricts: that objective needs a pixel or a custom conversion, which needs the role already, so with
	// the exact value "true" a caller without the role cannot create a conversions campaign. Anything else
	// leaves the pixel open, as before.
	EnvMetaConversionsPixelRoleEnabled = "META_CONVERSIONS_PIXEL_ROLE_ENABLED"

	// EnvMetaCustomConversionEnabled opts a deployment IN to metaConfig.customConversionId on the
	// conversions and leads objectives (#1139): the ad set optimizes for that custom conversion instead of
	// a pixel's event. It is the only flag the field needs. Only the exact value "true" enables it;
	// anything else refuses the field with a 400 before any job exists. Off by default until the payload
	// is verified against a live ad account.
	EnvMetaCustomConversionEnabled = "META_CUSTOM_CONVERSION_ENABLED"

	// EnvMetaOptimizationGoalEnabled opts a deployment IN to metaConfig.optimizationGoal (#550,
	// gap 11): LANDING_PAGE_VIEWS instead of LINK_CLICKS as the traffic objective's ad set
	// optimization goal. Same rules as EnvMetaCallToActionEnabled: only the exact value "true"
	// enables it, a create carrying the field while it is off is a 400 before any job exists, and
	// it is off by default until the ad set payload is verified against a live ad account. It names
	// no account resource, so it needs no global_marketing_ops.
	EnvMetaOptimizationGoalEnabled = "META_OPTIMIZATION_GOAL_ENABLED"

	// EnvMetaMoreOptimizationGoalsEnabled opts a deployment IN to the further metaConfig.optimizationGoal
	// values of #1159: REACH and IMPRESSIONS on traffic; REACH, IMPRESSIONS, AD_RECALL_LIFT and THRUPLAY on
	// awareness; LEAD_GENERATION and QUALITY_LEAD on leads with an Instant Form; OFFSITE_CONVERSIONS on
	// conversions. It is the only goal flag those values need, and it does not cover the two of
	// EnvMetaOptimizationGoalEnabled or VALUE (EnvMetaValueBiddingEnabled). Only the exact
	// value "true" enables it; anything else refuses them with a 400 before any job exists. Off by default
	// until the payloads are verified against a live ad account.
	EnvMetaMoreOptimizationGoalsEnabled = "META_MORE_OPTIMIZATION_GOALS_ENABLED"

	// EnvMetaAdSetsEnabled opts a deployment IN to metaConfig.adSets (#1161): 2 to 5 ad sets in one
	// campaign, each with its own name, budget and audience, all running the same ads. Only the exact value
	// "true" enables it; anything else refuses the field with a 400 before any job exists. Off by default
	// until the payloads are verified against a live ad account. An entry's targeting also needs the flags
	// of the fields it uses. Status changes and reads of a campaign made this way do not need the flag.
	EnvMetaAdSetsEnabled = "META_AD_SETS_ENABLED"

	// EnvMetaCampaignBudgetEnabled opts a deployment IN to metaConfig.campaignBudget (#1205): the campaign
	// holds the budget and bid strategy, and Meta shares the budget out across its ad sets. Only the exact
	// value "true" enables it; anything else refuses campaignBudget true with a 400 before any job exists.
	// Off by default until the payloads are verified against a live ad account. It gates create only: the
	// budget edit and the settings readback of a campaign made this way do not need it.
	EnvMetaCampaignBudgetEnabled = "META_CAMPAIGN_BUDGET_ENABLED"

	// EnvMetaAdvantagePlusEnabled opts a deployment IN to metaConfig.advantagePlus (#1233): a create that is
	// refused unless Meta would count its settings as an Advantage+ sales or leads campaign, and whose state
	// is read back. Only the exact value "true" enables it; anything else refuses advantagePlus true with a
	// 400 before any job exists. Off by default until verified against a live ad account. The settings it
	// needs (campaignBudget, advantagePlacements, targeting.advantageAudience) also need their own flags.
	EnvMetaAdvantagePlusEnabled = "META_ADVANTAGE_PLUS_ENABLED"

	// EnvMetaFrequencyCapEnabled opts a deployment IN to metaConfig.frequencyCap (#550, gap 18):
	// an impressions-per-person cap on the awareness objective's ad set (frequency_control_specs).
	// Same rules as EnvMetaCallToActionEnabled: only the exact value "true" enables it, a create
	// carrying the field while it is off is a 400 before any job exists, and it is off by default
	// until the payload is verified against a live ad account. It names no account resource.
	EnvMetaFrequencyCapEnabled = "META_FREQUENCY_CAP_ENABLED"

	// EnvMetaAttributionSettingEnabled opts a deployment IN to metaConfig.attributionSetting (#964):
	// the conversions objective's ad set attribution window (attribution_spec: click-through 1 or 7
	// days, view-through none or 1 day, engaged-view none or 1 day). Same rules as
	// EnvMetaFrequencyCapEnabled: only the exact value "true" enables it, a create carrying the field
	// while it is off is a 400 before any job exists, and it is off by default until the payload is
	// verified against a live ad account. It names no account resource.
	EnvMetaAttributionSettingEnabled = "META_ATTRIBUTION_SETTING_ENABLED"

	// EnvMetaSpendCapEnabled opts a deployment IN to metaConfig.spendCap (#835): the campaign's
	// cap, in whole units of the ad account's currency like budget; the service sends it as Meta's
	// spend_cap in minor units. Same rules as EnvMetaFrequencyCapEnabled:
	// only the exact value "true" enables it, a create carrying the field while it is off is a 400
	// before any job exists, and it is off by default until the payload is verified against a live
	// ad account. It names no account resource.
	EnvMetaSpendCapEnabled = "META_SPEND_CAP_ENABLED"

	// EnvMetaSpecialAdCategoriesEnabled opts a deployment IN to metaConfig.specialAdCategories and
	// specialAdCategoryCountries (#1029): the campaign's special_ad_categories (housing, employment
	// or financial) and special_ad_category_country. Same rules as EnvMetaFrequencyCapEnabled. It
	// gates create only: a campaign Meta lists in a category keeps its targeting rules in
	// update-campaign-targeting whatever the flag says. It names no account resource.
	EnvMetaSpecialAdCategoriesEnabled = "META_SPECIAL_AD_CATEGORIES_ENABLED"
	// EnvMetaCostCapEnabled opts a deployment IN to metaConfig.costCap (#1038): the average cost per
	// result to aim for, in whole units of the ad account's currency; the service creates the ad set
	// with bid_strategy COST_CAP and sends it as bid_amount in minor units. Same rules as
	// EnvMetaFrequencyCapEnabled: only the exact value "true" enables it, a create carrying the field
	// while it is off is a 400 before any job exists, and it is off by default until the payload is
	// verified against a live ad account. It names no account resource.
	EnvMetaCostCapEnabled = "META_COST_CAP_ENABLED"
	// EnvMetaValueBiddingEnabled opts a deployment IN to metaConfig.optimizationGoal VALUE and
	// metaConfig.minRoas (#1187): a conversions ad set that aims for the highest total purchase value,
	// with an optional floor on the return on ad spend. Same rules as EnvMetaFrequencyCapEnabled; it is
	// the only flag either needs. The ad account must also have Meta's access to value optimization.
	EnvMetaValueBiddingEnabled = "META_VALUE_BIDDING_ENABLED"

	// EnvMetaBrandSafetyEnabled opts a deployment IN to metaConfig.brandSafety (#835): the ad set's
	// targeting brand_safety_content_filter_levels and excluded_publisher_list_ids, and the
	// list-meta-publisher-block-lists picker read. Same rules as EnvMetaFrequencyCapEnabled. The
	// block list ids name resources of the shared ad account, so they also need
	// global_marketing_ops, as the picker does.
	EnvMetaBrandSafetyEnabled = "META_BRAND_SAFETY_ENABLED"

	// EnvMetaVideoEnabled opts a deployment IN to Meta video ads (#550 gap 9):
	// metaConfig.variants[].videoAssetId, a stored MP4 uploaded to /act_<id>/advideos and run as a
	// video_data creative. Only the exact value "true" enables it; unset or any other value fails
	// closed, and a create naming a videoAssetId is refused with a 400 before any job exists. It
	// keeps the UNVERIFIED upload, readiness poll, thumbnail and video_data shapes off the live ad
	// account until a probe passes. Blocker before enabling: measure Meta's encoding time for a
	// 20-30 MiB MP4 against the 60 s readiness wait, which runs inside the two-minute provider
	// call and must not be lengthened.
	EnvMetaVideoEnabled = "META_VIDEO_ENABLED"

	// EnvMetaVideoThumbnailEnabled opts a deployment IN to an imageAssetId on a Meta video variant
	// (#1031): the stored image is uploaded to /act_<id>/adimages and sent as the video's thumbnail,
	// video_data.image_hash, instead of the one Meta generates. Only the exact value "true" enables
	// it; off, such a variant is refused with a 400 before any job exists. It adds to
	// EnvMetaVideoEnabled, which the video itself still needs, and stays off until the payload is
	// verified against a live ad account.
	EnvMetaVideoThumbnailEnabled = "META_VIDEO_THUMBNAIL_ENABLED"

	// EnvMetaStoryImageEnabled opts a deployment IN to metaConfig.variants[].storyImageAssetId and
	// storyImageUrl (#1167): a second image of a single-image variant, shown in Stories. Only the exact
	// value "true" enables it; off, a create carrying either is refused with a 400 before any job exists.
	// Off until the creative and its placement rules are verified against a live ad account.
	EnvMetaStoryImageEnabled = "META_STORY_IMAGE_ENABLED"

	// EnvMetaCarouselCardLinksEnabled opts a deployment IN to metaConfig.variants[].linkUrl (#1032): the
	// page one carousel card opens instead of the registration page. Only the exact value "true"
	// enables it; off, a create carrying the field is refused with a 400 before any job exists. It
	// adds to EnvMetaCarouselEnabled, which the carousel itself still needs, and stays off until the
	// payload is verified against a live ad account.
	EnvMetaCarouselCardLinksEnabled = "META_CAROUSEL_CARD_LINKS_ENABLED"

	// EnvMetaCarouselVideoEnabled opts a deployment IN to video cards in a Meta carousel (#1144): a
	// videoAssetId on a variant of metaConfig.format "carousel". Only the exact value "true" enables
	// it; off, such a create is refused with a 400 before any job exists. It adds to
	// EnvMetaCarouselEnabled and EnvMetaVideoEnabled (and EnvMetaVideoThumbnailEnabled for a card's own
	// thumbnail), which are still needed, and stays off until the payload is verified against a live
	// ad account.
	EnvMetaCarouselVideoEnabled = "META_CAROUSEL_VIDEO_ENABLED"

	// EnvMetaCarouselEnabled opts a deployment IN to metaConfig.format "carousel" (#550 gap 10): ONE
	// Meta ad whose 2-10 cards are the variants (link_data.child_attachments) instead of one ad per
	// variant. Only the exact value "true" enables it; unset or any other value fails closed, and a
	// carousel create is refused with a 400 before any job exists. Off until the child_attachments
	// payload is verified against a live ad account.
	EnvMetaCarouselEnabled = "META_CAROUSEL_ENABLED"

	// EnvMetaDynamicCreativeEnabled opts a deployment IN to metaConfig.dynamicCreative (#1154): one Meta
	// ad carrying several images and texts, from which Meta picks the combination, in place of
	// metaConfig.variants. Only the exact value "true" enables it; off, a create carrying one is refused
	// with a 400 before any job exists. Off until the ad set and the asset_feed_spec creative are verified
	// against a live ad account.
	EnvMetaDynamicCreativeEnabled = "META_DYNAMIC_CREATIVE_ENABLED"

	// EnvMetaBoostPostEnabled opts a deployment IN to metaConfig.format "boost" (#1136): one Meta ad that
	// promotes metaConfig.boostPost, an existing post of the connection's Page. Only the exact value
	// "true" enables it; unset or any other value fails closed, and a create with a boostPost, or with that
	// format and no boostInstagramMedia, is refused with a 400 before any job exists. Off until the post
	// read and the creative are verified against a live ad account.
	EnvMetaBoostPostEnabled = "META_BOOST_POST_ENABLED"

	// EnvMetaBoostInstagramEnabled opts a deployment IN to metaConfig.boostInstagramMedia with format
	// "boost" (#1202): one Meta ad that promotes an existing Instagram post of the account in
	// metaConfig.instagramUserId. It does not need EnvMetaBoostPostEnabled. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create carrying it is refused with a 400
	// before any job exists. Off until the post read, the creative and its UTM parameters are verified
	// against a live ad account.
	EnvMetaBoostInstagramEnabled = "META_BOOST_INSTAGRAM_ENABLED"

	// EnvMetaPartnershipAdsEnabled opts a deployment IN to metaConfig.partnerPageId and
	// partnerInstagramUserId (#1224): every creative names a partner beside the connection's Page. Only the
	// exact value "true" enables it; unset or any other value fails closed, and a create carrying either is
	// refused with a 400 before any job exists. The create also needs global_marketing_ops. Off until the
	// creative is verified against a live ad account: Meta may ask the named partner for permission.
	EnvMetaPartnershipAdsEnabled = "META_PARTNERSHIP_ADS_ENABLED"

	// EnvMetaCallAdsEnabled opts a deployment IN to metaConfig.callPhoneNumber (#1226): Meta ads on the leads
	// objective whose button calls that number. Only the exact value "true" enables it; unset or any other
	// value fails closed, and a create carrying one is refused with a 400 before any job exists. Off until
	// the ad set and the creative are verified against a live ad account.
	EnvMetaCallAdsEnabled = "META_CALL_ADS_ENABLED"

	// EnvMetaMessageAdsEnabled opts a deployment IN to metaConfig.messageApp (#1228): Meta ads on the
	// engagement objective whose button opens a Messenger or Instagram chat, and the two optimization goals
	// that come with it. Only the exact value "true" enables it; unset or any other value fails closed, and a
	// create carrying one is refused with a 400 before any job exists. Off until one of each is verified
	// against a live ad account and someone answers the messages.
	EnvMetaMessageAdsEnabled = "META_MESSAGE_ADS_ENABLED"

	// EnvMetaAudienceTargetingEnabled opts a deployment IN to metaConfig.targeting (#550): age,
	// gender, custom audiences to include and exclude, and the Advantage+ audience flag on the ad
	// set. Only the exact value "true" enables it; unset or any other value fails closed, and a
	// create carrying a targeting block is refused before any job exists (and again in the job,
	// before any Meta request).
	//
	// A per-deployment opt-in, off by default, because the payloads were built from Meta's docs and
	// not yet verified against a live ad account. Each custom audience is read and must belong to
	// the connected ad account before anything is created. That account is shared by every
	// foundation, so create-campaigns also requires global_marketing_ops on the project for the
	// audience lists (service.MetaMarketingOpsInputs); age, gender and advantageAudience are not
	// gated.
	EnvMetaAudienceTargetingEnabled = "META_AUDIENCE_TARGETING_ENABLED"

	// EnvMetaLocaleTargetingEnabled opts a deployment IN to metaConfig.targeting.locales (#550,
	// gap 12): Meta locale keys sent as the ad set's targeting `locales`. Only the exact value
	// "true" enables it; unset or any other value fails closed, and a create carrying the list is
	// refused with a 400 before any job exists (and again in the job, before any Meta request). It
	// is independent of EnvMetaAudienceTargetingEnabled: a targeting block that sets only locales
	// needs only this flag. Off by default until the payload is verified against a live ad account.
	// A locale names no account resource, so it needs no global_marketing_ops.
	EnvMetaLocaleTargetingEnabled = "META_LOCALE_TARGETING_ENABLED"

	// EnvMetaDeviceTargetingEnabled opts a deployment IN to metaConfig.targeting.devicePlatforms
	// (#550, gap 15): mobile or desktop only, sent as the ad set's targeting `device_platforms`.
	// Same rules as EnvMetaLocaleTargetingEnabled: only the exact value "true" enables it, a create
	// carrying the list while it is off is a 400 before any job exists, a block that sets only
	// device platforms (or locales) needs no EnvMetaAudienceTargetingEnabled, and it names no
	// account resource.
	EnvMetaDeviceTargetingEnabled = "META_DEVICE_TARGETING_ENABLED"

	// EnvMetaInterestTargetingEnabled opts a deployment IN to metaConfig.targeting.interests (#550,
	// gap 7): detailed targeting interest ids sent as the ad set's flexible_spec. Same rules as
	// EnvMetaLocaleTargetingEnabled. Each id is validated with Meta's interest validation read
	// before anything is created. An interest is Meta's own taxonomy, not an account resource, so it
	// needs no global_marketing_ops.
	EnvMetaInterestTargetingEnabled = "META_INTEREST_TARGETING_ENABLED"

	// EnvMetaNarrowTargetingEnabled opts a deployment IN to metaConfig.targeting.narrow (#1052): groups
	// of interests, behaviors and work positions a person must also match, each one more entry of the
	// ad set's flexible_spec. Same rules as EnvMetaInterestTargetingEnabled; each list in a group also
	// needs the flag of the top-level list it is named after.
	EnvMetaNarrowTargetingEnabled = "META_NARROW_TARGETING_ENABLED"

	// EnvMetaAudienceEstimateEnabled opts a deployment IN to the Meta audience estimate (#1128): POST
	// /projects/{id}/meta-ads/audience-estimate reads Meta's estimated audience size of the ad set a
	// create would send. Read per request; only the exact value "true" enables it. Every targeting
	// option in the request still needs its own create flag.
	EnvMetaAudienceEstimateEnabled = "META_AUDIENCE_ESTIMATE_ENABLED"

	// EnvMetaBehaviorTargetingEnabled opts a deployment IN to metaConfig.targeting.behaviors and
	// metaConfig.targeting.workPositions (#550, gap 7): detailed targeting ids sent in the ad set's
	// flexible_spec beside the interests. Same rules as EnvMetaLocaleTargetingEnabled. Each id is
	// validated with Meta's ad account targeting validation read before anything is created. Both
	// are Meta's own taxonomy, not account resources, so they need no global_marketing_ops.
	EnvMetaBehaviorTargetingEnabled = "META_BEHAVIOR_TARGETING_ENABLED"

	// EnvMetaOSTargetingEnabled opts a deployment IN to metaConfig.targeting.userOs (#550, gap 15
	// remainder): Meta user_os values (iOS, Android, optionally with a version) sent as the ad set's
	// user_os, checked against Meta's documented formats and combination rule before any request.
	// Same rules as EnvMetaLocaleTargetingEnabled. It names no account resource.
	EnvMetaOSTargetingEnabled = "META_OS_TARGETING_ENABLED"

	// EnvMetaTargetingSearchEnabled opts a deployment IN to search-meta-targeting-options (#550):
	// the picker read over Meta's Targeting Search (interests, behaviors, work positions). Only the
	// exact value "true" enables it; anything else answers the endpoint 400 before any credential
	// is resolved. Off by default until the answer shapes are checked against a live token.
	EnvMetaTargetingSearchEnabled = "META_TARGETING_SEARCH_ENABLED"

	// EnvMetaTargetingReadbackEnabled opts a deployment IN to the Meta settings readback of the ad
	// set's regions, cities and ad schedule (#550): get-campaign-settings then asks the ad set for
	// targeting and adset_schedule and reports regions, cities and ad_schedule, compared with the
	// row's config snapshot. Only the exact value "true" enables it; while off the readback is
	// unchanged. Off by default until the answer shape is checked against a live ad set.
	EnvMetaTargetingReadbackEnabled = "META_TARGETING_READBACK_ENABLED"

	// EnvMetaLeadFormsEnabled opts a deployment IN to metaConfig.leadFormId (#550, gap 8): an
	// existing Instant Form that turns the leads objective into an OUTCOME_LEADS lead ad. Only the
	// exact value "true" enables it; anything else refuses the field with a 400 before any job
	// exists. Default off until a live probe confirms the payload. The form belongs to the
	// connection's Page, which for a project without its own connection is the shared LF Page holding
	// every foundation's forms, so the field needs global_marketing_ops (service.MetaMarketingOpsInputs),
	// as does list-meta-lead-forms, the form picker read this flag also gates.
	EnvMetaLeadFormsEnabled = "META_LEAD_FORMS_ENABLED"

	// EnvMetaLeadFormMediaEnabled opts a deployment IN to video and carousel ads with an Instant Form
	// (#1166): a videoAssetId, or metaConfig.format "carousel" with image cards, beside
	// metaConfig.leadFormId. Only the exact value "true" enables it; off, such a create is refused with
	// a 400 before any job exists, and a video cannot be added to a lead form campaign. It adds to
	// EnvMetaLeadFormsEnabled and to EnvMetaVideoEnabled or EnvMetaCarouselEnabled, which are still
	// needed, and stays off until the payloads are verified against a live ad account.
	EnvMetaLeadFormMediaEnabled = "META_LEAD_FORM_MEDIA_ENABLED"

	// EnvMetaLeadFormCreateEnabled opts a deployment IN to the Meta Instant Form create (#1149),
	// POST /projects/{project_id}/meta-ads/lead-form-creations, which builds a form on the Page of the
	// connection a Meta create for the project uses (Meta POST /{page_id}/leadgen_forms). The form is
	// live at once and can be archived but never deleted. Only the exact value "true" enables it; unset
	// or any other value answers 400 before the body is read, without contacting Meta. The route is
	// global_marketing_ops only, at the gateway and in the service. Built from Meta's docs and never
	// run live. Using the form in a create needs EnvMetaLeadFormsEnabled too.
	EnvMetaLeadFormCreateEnabled = "META_LEAD_FORM_CREATE_ENABLED"

	// EnvMetaAudienceCreateEnabled opts a deployment IN to the Meta custom audience create (#1207),
	// POST /projects/{project_id}/meta-ads/custom-audience-creations (Meta POST /act_{id}/customaudiences):
	// website visitors, people who engaged with the Page, an Instagram account or an Instant Form, and
	// lookalikes. Only the exact value "true" enables it; unset or any other value answers 400 before the
	// body is read, without contacting Meta. The route is global_marketing_ops only, at the gateway and in
	// the service. Built from Meta's docs and never run live. Using the audience in a create needs
	// EnvMetaAudienceTargetingEnabled too.
	EnvMetaAudienceCreateEnabled = "META_AUDIENCE_CREATE_ENABLED"

	// EnvMetaLeadsEnabled opts a deployment IN to list-meta-leads (#1210): the leads people sent through the
	// Instant Forms of one Meta campaign's ads, which are personal data. Only the exact value "true" enables
	// it; otherwise it answers 400 before anything is read. global_marketing_ops only, checked in the service.
	// Off by default: no lead has been read through this service.
	EnvMetaLeadsEnabled = "META_LEADS_ENABLED"

	// EnvMetaConversionEventsEnabled opts a deployment IN to sending website conversions to Meta (#1211),
	// POST /projects/{project_id}/meta-ads/conversion-events (Meta's Conversions API, POST /{pixel_id}/events).
	// It sends data about people: contact details as SHA-256 hashes only, and the browser's IP address, user agent
	// and Meta cookies as they are. Only the exact value "true" enables it; unset or any other value answers 400
	// before the body is read, without contacting Meta. The route is global_marketing_ops only, at the gateway and
	// in the service. Built from Meta's docs and never run live. Needs a privacy review before it is turned on.
	EnvMetaConversionEventsEnabled = "META_CONVERSION_EVENTS_ENABLED"

	// EnvRedditConversionEventsEnabled opts a deployment IN to sending website conversions to Reddit (#1213),
	// POST /projects/{project_id}/reddit-ads/conversion-events (Reddit's Conversions API,
	// POST /pixels/{pixel_id}/conversion_events). It sends data about people: contact details as SHA-256 hashes only,
	// and the browser's IP address, user agent, click id and Reddit cookie as they are. Only the exact value "true"
	// enables it; unset or any other value answers 400 before the body is read, without contacting Reddit. The route is
	// global_marketing_ops only, at the gateway and in the service. Built from Reddit's API description and never run
	// live. Needs a privacy review, and a Reddit connection with the adsconversions scope, before it is turned on.
	EnvRedditConversionEventsEnabled = "REDDIT_CONVERSION_EVENTS_ENABLED"

	// EnvRedditCustomerListsEnabled opts a deployment IN to Reddit customer list audiences (#1214): creating an empty
	// one, POST /projects/{project_id}/reddit-ads/customer-lists, and adding or removing people, POST
	// /projects/{project_id}/reddit-ads/customer-list-changes. A change sends the SHA-256 hashes of people's emails to
	// Reddit. Only the exact value "true" enables both; unset or any other value answers 400 before the body is read,
	// without contacting Reddit. Both routes are global_marketing_ops only, at the gateway and in the service. Built
	// from Reddit's API description and never run live. Needs a privacy review before it is turned on.
	EnvRedditCustomerListsEnabled = "REDDIT_CUSTOMER_LISTS_ENABLED"

	// EnvMetaRegionTargetingEnabled opts a deployment IN to metaConfig.targeting.regions and
	// metaConfig.targeting.cities (#550, gap 13): Meta geo-location keys added to the ad set's
	// country targeting, each looked up (and its parent country checked) before anything is
	// created. Same rules as EnvMetaLocaleTargetingEnabled. A location is Meta's own taxonomy, not
	// an account resource, so it needs no global_marketing_ops.
	EnvMetaRegionTargetingEnabled = "META_REGION_TARGETING_ENABLED"

	// EnvMetaLocationOptionsEnabled opts a deployment IN to metaConfig.targeting.zips (Meta postal
	// code keys added to the targeting), excludedRegions and excludedCities (places left out of it),
	// all looked up before anything is created (#1039), and to cityRadius, the distance around every
	// targeted city (#1048). Same rules as EnvMetaRegionTargetingEnabled.
	EnvMetaLocationOptionsEnabled = "META_LOCATION_OPTIONS_ENABLED"

	// EnvMetaGeoMarketTargetingEnabled opts a deployment IN to metaConfig.targeting.geoMarkets (#1181),
	// US metro areas (Comscore Markets) added to the targeting, confirmed with one delivery estimate
	// before anything is created. Same rules as EnvMetaRegionTargetingEnabled.
	EnvMetaGeoMarketTargetingEnabled = "META_GEO_MARKET_TARGETING_ENABLED"

	// EnvMetaPointRadiusEnabled opts a deployment IN to metaConfig.targeting.customLocations (#1229), a
	// distance around a point. Same rules as EnvMetaRegionTargetingEnabled.
	EnvMetaPointRadiusEnabled = "META_POINT_RADIUS_ENABLED"

	// EnvMetaAdScheduleEnabled opts a deployment IN to metaConfig.adSchedule (#550, gap 16): days
	// and hours, in the ad account's time zone, sent as the ad set's adset_schedule with pacing_type
	// day_parting; lifetime budgets only. Only the exact value "true" enables it; anything else
	// refuses the field with a 400 before any job exists. It names no account resource.
	EnvMetaAdScheduleEnabled = "META_AD_SCHEDULE_ENABLED"

	// EnvMetaAdvantageCreativeEnabled opts a deployment IN to setting Advantage+ creative and
	// multi-advertiser ads on every Meta creative (#831): on, each creative sends
	// degrees_of_freedom_spec.creative_features_spec with every listed feature OPT_OUT (OPT_IN when
	// metaConfig.advantageCreative is true) and contextual_multi_ads OPT_OUT. Off, creatives send
	// neither (the ad account's defaults apply) and a metaConfig.advantageCreative of true is
	// refused with a 400 before any job exists. Only the exact value "true" enables it. It names
	// no account resource.
	EnvMetaAdvantageCreativeEnabled = "META_ADVANTAGE_CREATIVE_ENABLED"

	// EnvMetaAdvantagePlacementsEnabled opts a deployment IN to metaConfig.advantagePlacements
	// (#1037): the ad set is sent without placement fields, so Meta chooses among all its placements.
	// Off, a true is refused with a 400 before any job exists. Only the exact value "true" enables
	// it. It names no account resource.
	EnvMetaAdvantagePlacementsEnabled = "META_ADVANTAGE_PLACEMENTS_ENABLED"

	// EnvMetaGraphV27Enabled moves every Meta call from Graph API v25.0 to v27.0 (#1223). Meta ends
	// Marketing API v25.0 on 23 February 2027, so this must be on everywhere, or v27.0 the default, before
	// then. Only the exact value "true" enables it. Read once at startup. It names no account resource.
	EnvMetaGraphV27Enabled = "META_GRAPH_V27_ENABLED"

	// EnvMetaMorePlacementsEnabled opts a deployment IN to the remaining manual placements of
	// metaConfig.placements (#1145, meta.MorePlacements). Off, naming one, true or false, is refused
	// with a 400 before any job exists. Only the exact value "true" enables it. It names no account
	// resource.
	EnvMetaMorePlacementsEnabled = "META_MORE_PLACEMENTS_ENABLED"

	// EnvMetaAdPauseEnabled opts a deployment IN to toggle-meta-ad-status (#550, gap 14): the
	// per-ad pause/resume lever. Only the exact value "true" enables it; anything else answers the
	// endpoint 400 before the campaign is even read. The campaign resume honours a per-ad
	// deliberate-pause record whatever this flag says, so turning it off never re-activates an ad
	// an operator paused.
	EnvMetaAdPauseEnabled = "META_AD_PAUSE_ENABLED"

	// EnvMetaAdAddEnabled opts a deployment IN to add-meta-ad (#1105): one new ad, PAUSED, in the ad
	// set this service created for a live Meta campaign, optionally activated, optionally replacing
	// (pausing) another ad, which also needs EnvMetaAdPauseEnabled. Only the exact value "true"
	// enables it; otherwise it answers 400 before anything is read or written. Off by default: the
	// flow has not run against a live ad account.
	EnvMetaAdAddEnabled = "META_AD_ADD_ENABLED"

	// EnvMetaAdRulesEnabled opts a deployment IN to creating, turning on or off and deleting the Meta
	// automated rules of one campaign (#1209). Only the exact value "true" enables it; otherwise those three
	// routes answer 400 before anything is read. Listing the rules is not gated. Off by default: no rule has
	// been written against a live ad account.
	EnvMetaAdRulesEnabled = "META_AD_RULES_ENABLED"

	// EnvMetaAdDraftPreviewEnabled opts a deployment IN to preview-meta-ad-draft (#1185): Meta's preview
	// of an ad that does not exist yet. It creates no ad, but uploads a stored image to the ad account's
	// library. Only the exact value "true" enables it; otherwise it answers 400 before anything is read.
	// Off by default: the preview has not run against a live ad account.
	EnvMetaAdDraftPreviewEnabled = "META_AD_DRAFT_PREVIEW_ENABLED"

	// EnvGoogleAdsPMaxAudienceSignalEnabled opts a deployment IN to
	// googleAdsConfig.performanceMaxAudienceSignal (#461): one existing Google Ads Audience
	// attached to a Performance Max asset group as a signal. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create naming one is refused
	// before anything upstream exists.
	//
	// A per-deployment opt-in, off by default, like EnvGoogleAdsDemandGenAudienceEnabled: ops
	// turns it on by setting it to exactly "true" in lfx-v2-argocd. The Audience is checked
	// against the connected Google Ads account (same customer id), which every foundation
	// shares, so create-campaigns also requires global_marketing_ops on the project for it
	// (service.GoogleAdsMarketingOpsInputs). Search themes (free text) and the
	// extensions (text and the campaign's own URLs) name no account resource and are not gated.
	EnvGoogleAdsPMaxAudienceSignalEnabled = "GOOGLE_ADS_PMAX_AUDIENCE_SIGNAL_ENABLED"

	// EnvGoogleAdsSharedNegativeListsEnabled opts a deployment IN to
	// googleAdsConfig.sharedNegativeKeywordLists (#477): existing shared negative keyword lists
	// (sharedSets) attached to a Search campaign. Only the exact value "true" enables it; unset
	// or any other value fails closed, and a create naming one is refused before anything
	// upstream exists.
	//
	// A per-deployment opt-in, off by default, like EnvGoogleAdsDemandGenAudienceEnabled: ops
	// turns it on by setting it to exactly "true" in lfx-v2-argocd. Each shared set is checked
	// against the connected Google Ads account (same customer id), which every foundation
	// shares, so create-campaigns also requires global_marketing_ops on the project for any
	// shared list (service.GoogleAdsMarketingOpsInputs). searchAssets (the caller's own
	// images and text, created as new assets) names no account resource and is not gated.
	EnvGoogleAdsSharedNegativeListsEnabled = "GOOGLE_ADS_SHARED_NEGATIVE_LISTS_ENABLED"

	// EnvGoogleAdsCountdownEnabled opts a deployment IN to googleAdsConfig.headlineCountdown
	// (G12, #916): one responsive search ad headline carrying Google's {COUNTDOWN(...)} ad
	// customizer, counting down to the event start date. Only the exact value "true" enables it;
	// unset or any other value fails closed, and a create naming one is refused before anything
	// upstream exists. Like EnvGoogleAdsDemographicTargetingEnabled it keeps an unverified request
	// shape off the shared account until a validateOnly probe has accepted it.
	EnvGoogleAdsCountdownEnabled = "GOOGLE_ADS_COUNTDOWN_ENABLED"

	// EnvGoogleAdsSearchSegmentsEnabled opts a deployment IN to affinity and in-market
	// (customers/{id}/userInterests/{id}) and custom (customers/{id}/customAudiences/{id})
	// segments in a Search create's googleAdsConfig.audienceSegments and adGroups[].audienceSegments
	// (C26, #1091), observed on the ad group like user lists. Only the exact value "true" enables
	// it; otherwise they are refused before anything upstream exists. Off until a validateOnly
	// probe accepts them (#1091).
	EnvGoogleAdsSearchSegmentsEnabled = "GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED"

	// EnvGoogleAdsDisplayContentTargetingEnabled opts a deployment IN to Display placement,
	// topic and keyword targeting at create (C25, #1088): googleAdsConfig.displayPlacements,
	// displayTopics and displayKeywords, sent as positive criteria on the Display ad group. Only
	// the exact value "true" enables it; unset or any other value keeps the three refused before
	// anything upstream exists. Off until a validateOnly probe accepts it (#1088).
	EnvGoogleAdsDisplayContentTargetingEnabled = "GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED"

	// EnvGoogleAdsDisplayManualCPCEnabled opts a deployment IN to manual CPC on a Display create
	// (C9, #1006): googleAdsConfig.biddingStrategy "manual-cpc" with a required cpcBid (and
	// displayAdGroups[].cpcBid per group), sent as each ad group's cpcBidMicros. Only the exact
	// value "true" enables it; unset or any other value keeps Display refusing manual CPC and a
	// bid before anything upstream exists. Off until a validateOnly probe accepts it (#1006).
	EnvGoogleAdsDisplayManualCPCEnabled = "GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED"

	// EnvGoogleAdsDisplayViewableCPMEnabled opts a deployment IN to viewable CPM on a Display
	// create (C27 part 2, #1104): googleAdsConfig.biddingStrategy "manual-cpm", sent as
	// campaign.manualCpm, with a required cpmBid (and displayAdGroups[].cpmBid per group) sent as
	// each ad group's cpmBidMicros. Only the exact value "true" enables it; otherwise the strategy
	// and any cpmBid are refused before anything upstream exists. The live bid strategy change
	// does not offer it. Off until a validateOnly probe accepts it (#1104).
	EnvGoogleAdsDisplayViewableCPMEnabled = "GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED"

	// EnvGoogleAdsPMaxAgeExclusionsEnabled opts a deployment IN to googleAdsConfig.excludedAgeRanges
	// on a Performance Max create (C10, #1010), sent as negative ageRange campaign criteria. Only the
	// exact value "true" enables it; unset or any other value keeps PMax refusing them before anything
	// upstream exists. Gender exclusions stay refused on PMax. Off until a validateOnly probe accepts it.
	EnvGoogleAdsPMaxAgeExclusionsEnabled = "GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED"

	// EnvGoogleAdsDemandGenOptimizedTargetingEnabled opts a deployment IN to
	// googleAdsConfig.demandGenOptimizedTargeting (C16, #1106), sent as optimizedTargetingEnabled
	// true on every Demand Gen ad group. Only the exact value "true" enables it; unset or any other
	// value refuses a true before anything upstream exists. Off until a validateOnly probe accepts it.
	EnvGoogleAdsDemandGenOptimizedTargetingEnabled = "GOOGLE_ADS_DEMAND_GEN_OPTIMIZED_TARGETING_ENABLED"

	// EnvGoogleAdsDemandGenFrequencyCapEnabled opts a deployment IN to googleAdsConfig.frequencyCap
	// on a Demand Gen create (C16, #1106), sent as the campaign's frequencyCaps as on Display. It
	// stacks on EnvGoogleAdsFrequencyCapEnabled: both must be exactly "true". Off, Demand Gen
	// refuses a cap before anything upstream exists. Off until a validateOnly probe accepts it.
	EnvGoogleAdsDemandGenFrequencyCapEnabled = "GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED"

	// EnvGoogleAdsPMaxCallAssetsEnabled, EnvGoogleAdsPMaxPromotionAssetsEnabled,
	// EnvGoogleAdsPMaxPriceAssetsEnabled and EnvGoogleAdsPMaxLeadFormAssetsEnabled opt a deployment
	// IN, one type each, to callExtensions, promotions, prices and leadForms on a Performance Max
	// create (C15, #1102), linked as campaign assets. Only the exact value "true" enables each;
	// anything else keeps PMax refusing that type before the budget. Off until each type's
	// validateOnly probe passes.
	EnvGoogleAdsPMaxCallAssetsEnabled      = "GOOGLE_ADS_PMAX_CALL_ASSETS_ENABLED"
	EnvGoogleAdsPMaxPromotionAssetsEnabled = "GOOGLE_ADS_PMAX_PROMOTION_ASSETS_ENABLED"
	EnvGoogleAdsPMaxPriceAssetsEnabled     = "GOOGLE_ADS_PMAX_PRICE_ASSETS_ENABLED"
	EnvGoogleAdsPMaxLeadFormAssetsEnabled  = "GOOGLE_ADS_PMAX_LEAD_FORM_ASSETS_ENABLED"

	// EnvGoogleAdsIPExclusionsEnabled opts a deployment IN to googleAdsConfig.excludedIpAddresses
	// (C14, #1100), sent as negative IP_BLOCK campaign criteria on Search, Display and Performance
	// Max. Only the exact value "true" enables it; anything else refuses the field before anything
	// upstream exists. Off until a validateOnly probe accepts it.
	EnvGoogleAdsIPExclusionsEnabled = "GOOGLE_ADS_IP_EXCLUSIONS_ENABLED"

	// EnvGoogleAdsAppCategoryExclusionsEnabled opts a deployment IN to
	// googleAdsConfig.excludedMobileAppCategories (C14, #1100), sent as negative MOBILE_APP_CATEGORY
	// campaign criteria on Display. Only the exact value "true" enables it; anything else refuses
	// the field before anything upstream exists. Off until a validateOnly probe accepts it.
	EnvGoogleAdsAppCategoryExclusionsEnabled = "GOOGLE_ADS_APP_CATEGORY_EXCLUSIONS_ENABLED"

	// EnvGoogleAdsDisplayCreativeOptionsEnabled opts a deployment IN to the C13 options on a
	// Display creative (#1096): youtubeVideoIds, mainColor, accentColor, allowFlexibleColor and
	// formatSetting. Only the exact value "true" enables them; unset or any other value refuses
	// them before anything upstream exists. Off until a validateOnly probe accepts them.
	EnvGoogleAdsDisplayCreativeOptionsEnabled = "GOOGLE_ADS_DISPLAY_CREATIVE_OPTIONS_ENABLED"

	// EnvGoogleAdsPMaxURLExclusionsEnabled opts a deployment IN to
	// googleAdsConfig.performanceMaxUrlExclusions on a Performance Max create (C11, #1085), sent as
	// negative WEBPAGE campaign criteria. Only the exact value "true" enables it; unset or any other
	// value refuses the field before anything upstream exists. Off until a validateOnly probe accepts it.
	EnvGoogleAdsPMaxURLExclusionsEnabled = "GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED"

	// EnvGoogleAdsPMaxPageFeedsEnabled opts a deployment IN to googleAdsConfig.performanceMaxPageFeed
	// on a Performance Max create (C11 part 2, #1092): PAGE_FEED assets in one asset set linked to
	// the campaign. Only the exact value "true" enables it; unset or any other value refuses the
	// field before anything upstream exists. Off until a validateOnly probe accepts it.
	EnvGoogleAdsPMaxPageFeedsEnabled = "GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED"

	// EnvGoogleAdsPMaxNegativeKeywordsEnabled opts a deployment IN to googleAdsConfig.negativeKeywords
	// on a Performance Max create (C7, #999): the campaign-level negative keyword criteria Search
	// already attaches, sent on PMax in the same campaignCriteria:mutate shape. Only the exact
	// value "true" enables it; unset or any other value fails closed, and a PMax create naming
	// negative keywords is refused before anything upstream exists. Search is not gated. Off until
	// a validateOnly probe on a PMax campaign has accepted the shape.
	EnvGoogleAdsPMaxNegativeKeywordsEnabled = "GOOGLE_ADS_PMAX_NEGATIVE_KEYWORDS_ENABLED"

	// EnvGoogleAdsDGTargetROASEnabled opts a deployment IN to target ROAS on Demand Gen (C8,
	// #1002): googleAdsConfig.biddingStrategy "target-roas", or a targetRoas under
	// "maximize-conversion-value", at create and through the live bid strategy change, sent as
	// the standalone targetRoas strategy. Only the exact value "true" enables it; unset or any
	// other value keeps Demand Gen refusing a target ROAS before anything upstream exists. Off
	// until a validateOnly probe on Demand Gen accepts the payload (listed on #1002).
	EnvGoogleAdsDGTargetROASEnabled = "GOOGLE_ADS_DG_TARGET_ROAS_ENABLED"

	// EnvGoogleAdsDGAudienceSegmentsEnabled opts a deployment IN to user interests, life events
	// and detailed demographics in a Demand Gen demographic Audience (C28, #974):
	// googleAdsConfig.demandGenDemographics and demandGenAdGroups[].demographics
	// userInterests, lifeEvents and detailedDemographics, sent in the Audience's audienceSegments
	// dimension. Only the exact value "true" enables it; otherwise they are refused before
	// anything upstream exists. Off until a validateOnly probe accepts them (#974).
	EnvGoogleAdsDGAudienceSegmentsEnabled = "GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED"

	// EnvGoogleAdsTargetImpressionShareEnabled opts a deployment IN to target impression share
	// on a Search create (C27, #1093): googleAdsConfig.biddingStrategy
	// "target-impression-share" with its required impressionShareLocation,
	// impressionSharePercent and maxCpcBidLimit, sent as campaign.targetImpressionShare. Only
	// the exact value "true" enables it; otherwise the strategy is refused before anything
	// upstream exists. The live bid strategy change does not offer it. Off until a
	// validateOnly probe accepts it (#1093).
	EnvGoogleAdsTargetImpressionShareEnabled = "GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED"

	// EnvGoogleAdsDemographicTargetingEnabled opts a deployment IN to the Google Ads demographic
	// inputs not yet exercised by a live (persisted) create: googleAdsConfig.observedDemographics
	// (#497), displayDemographics (#499) and googleAdsConfig.demandGenDemographics (#498, whose
	// create body a validateOnly probe accepted on 2026-11-05, while a persisted create and the
	// read-back its reuse-by-name relies on are not yet verified). Only the exact value "true" enables
	// it; unset or any other value fails closed, and a create naming one is refused before
	// anything upstream exists.
	//
	// It is a different kind of gate from the four above. Those keep an account-owned resource
	// out of a create; this one keeps an UNVERIFIED request shape off the shared account until
	// someone has probed it, because a wrong guess fails after the budget and campaign exist.
	// Turn it on per environment, in lfx-v2-argocd, once the probe in the field's docs passes.
	EnvGoogleAdsDemographicTargetingEnabled = "GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED"

	// EnvLinkedInAdsTargetingEnabled opts a deployment IN to linkedInConfig.targeting (#552): the
	// caller's own targetingCriteria (professional facets, matched and retargeting audiences,
	// excludes), which replaces the targeting profile. Only the exact value "true" enables it;
	// unset or any other value fails closed, and a create naming it is refused before a job
	// exists. Like EnvGoogleAdsDemographicTargetingEnabled it keeps an UNVERIFIED request shape
	// off the live ad account until the probe in docs/api-catalog.md (LinkedInConfig targeting,
	// "Probe before enabling") passes. Its ad-segment facets also require global_marketing_ops on
	// the project (service.LinkedInMarketingOpsInputs).
	EnvLinkedInAdsTargetingEnabled = "LINKEDIN_ADS_TARGETING_ENABLED"

	// EnvLinkedInAdsTargetingUpdateEnabled opts a deployment IN to the LinkedIn targeting update
	// lever (#666, #552 gap 10): update-campaign-targeting, a PARTIAL_UPDATE of an existing
	// campaign's targetingCriteria built by the same builder and refusal rules as
	// linkedInConfig.targeting. Only the exact value "true" enables it; unset or any other value
	// fails closed, and the endpoint answers 400 before LinkedIn is contacted. It keeps an
	// UNVERIFIED request shape (a targetingCriteria $set, with the interfaceLocales clause the
	// update adds) off the live ad account until a paused probe campaign confirms it. Independent of
	// EnvLinkedInAdsTargetingEnabled, which gates the create. Ad-segment facets also require
	// global_marketing_ops on the project, as at create.
	EnvLinkedInAdsTargetingUpdateEnabled = "LINKEDIN_ADS_TARGETING_UPDATE_ENABLED"

	// EnvLinkedInAdsScheduleUpdateEnabled opts a deployment IN to the LinkedIn end-date update lever
	// (#873, LinkedIn brief row L20): update-campaign-schedule, a PARTIAL_UPDATE of an existing
	// campaign's runSchedule (its own start sent back, the new end), widening the campaign group
	// first when it ends earlier. Only the exact value "true" enables it; unset or any other value
	// fails closed, and the endpoint answers 400 before LinkedIn is contacted. It keeps an
	// UNVERIFIED request shape off the live ad account until a paused probe campaign confirms it.
	EnvLinkedInAdsScheduleUpdateEnabled = "LINKEDIN_ADS_SCHEDULE_UPDATE_ENABLED"

	// EnvLinkedInAdsCreativeStatusEnabled opts a deployment IN to the per-creative pause/resume
	// lever (cs#982, LinkedIn brief item LC1): toggle-linkedin-creative-status, one PARTIAL_UPDATE of
	// ONE creative's intendedStatus. Only the exact value "true" enables it; otherwise it answers 400
	// before anything is read or written. A campaign resume honours a deliberate-pause record
	// whatever this says, so turning it off never re-activates a creative an operator paused. It
	// keeps an UNVERIFIED request shape off the live ad account until a paused probe confirms it.
	EnvLinkedInAdsCreativeStatusEnabled = "LINKEDIN_ADS_CREATIVE_STATUS_ENABLED"

	// EnvLinkedInAdsCreativeAddEnabled opts a deployment IN to adding ONE creative to a live LinkedIn
	// campaign (cs#1035, LinkedIn brief item LC2): add-linkedin-creative, a dark post and a DRAFT
	// creative built as the create builds a variant, optionally activated, optionally replacing
	// (pausing) another creative. Only the exact value "true" enables it; otherwise it answers 400
	// before anything is read or written. It keeps an UNVERIFIED request shape off the live ad
	// account until a paused probe confirms it.
	EnvLinkedInAdsCreativeAddEnabled = "LINKEDIN_ADS_CREATIVE_ADD_ENABLED"

	// EnvLinkedInAdsCampaignArchiveEnabled opts a deployment IN to archiving a LinkedIn campaign
	// (cs#1040, LinkedIn brief item LC4): archive-linkedin-campaign, one status ARCHIVED
	// PARTIAL_UPDATE on a campaign that is not ACTIVE. Only the exact value "true" enables it;
	// otherwise it answers 400 before anything is read or written. It keeps an UNVERIFIED request
	// shape off the live ad account until a paused probe confirms it.
	EnvLinkedInAdsCampaignArchiveEnabled = "LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED"

	// EnvLinkedInAdsConversionsEnabled opts a deployment IN to linkedInConfig.conversions (#552):
	// conversion rule ids associated with the campaign through Campaign Conversions once it exists.
	// Only the exact value "true" enables it; unset or any other value fails closed, and a create
	// naming conversions is refused before a job exists. It keeps an UNVERIFIED request (the
	// campaignConversions PUT) off the live ad account until the probe in the field's docs passes.
	// The ids also require global_marketing_ops on the project (service.LinkedInMarketingOpsInputs).
	EnvLinkedInAdsConversionsEnabled = "LINKEDIN_ADS_CONVERSIONS_ENABLED"

	// EnvLinkedInAdsAccountSelectionEnabled opts a deployment IN to linkedInConfig.adAccountId naming
	// one of the LF system LinkedIn row's operator-installed account grants (#581): the campaign is
	// created in that account, under the grant's organization page. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create naming any account other than
	// the connection's own is refused before a job exists, as before #581. While on, a create naming
	// any adAccountId requires global_marketing_ops on the project (service.LinkedInMarketingOpsInputs),
	// and the system scope's LinkedIn accounts list returns the default account and the grants.
	EnvLinkedInAdsAccountSelectionEnabled = "LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED"

	// EnvAccountMonitorAccountScopeEnabled opts a deployment IN to the account monitors' scope=account
	// read (#672): every campaign on a shared ad account, whoever created it, for any campaign_manager
	// of the project (#748; global_marketing_ops only before that). Only the exact value "true"
	// enables it; unset or any other value fails closed, and a scope=account request is refused with
	// 400, so it is the switch that withdraws the read. It widens the project scoping of
	// lfx-self-serve-ops#897, as agreed on 11 Dec 2026.
	EnvAccountMonitorAccountScopeEnabled = "ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED"

	// EnvLinkedInAdsTextAdsEnabled opts a deployment IN to linkedInConfig.format "text" (#586):
	// a TEXT_AD campaign whose creatives are linkedInConfig.textAds (headline, description,
	// optional 100x100 image) instead of single-image dark posts. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create naming it is refused
	// before a job exists. Like EnvLinkedInAdsTargetingEnabled it keeps a request shape taken
	// from LinkedIn's documentation, and not yet exercised against a live account, off the
	// shared ad account until the probe in the field's docs passes.
	EnvLinkedInAdsTextAdsEnabled = "LINKEDIN_ADS_TEXT_ADS_ENABLED"

	// EnvLinkedInAdsTrafficManualBidEnabled opts a deployment IN to linkedInConfig.objective
	// "traffic" with a manual bid (#675): a WEBSITE_VISIT campaign with costType CPC,
	// optimizationTargetType NONE and unitCost = the bid, the setup LinkedIn Campaign Manager calls
	// a manual bid on a Website visits campaign. Only the exact value "true" enables it; unset or
	// any other value fails closed, and traffic with a manual bid is refused before a job exists,
	// as before #675. It keeps a pairing this service has not yet created on a live account off
	// the shared ad account until a paused probe create passes.
	EnvLinkedInAdsTrafficManualBidEnabled = "LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED"

	// EnvLinkedInAdsBoostPostEnabled opts a deployment IN to linkedInConfig.format "boost"
	// (#673): the campaign's one creative sponsors linkedInConfig.boostPost, an existing post of
	// the organization the ad account serves, instead of a dark post per variant. Only the exact
	// value "true" enables it; unset or any other value fails closed, and a create naming it is
	// refused before a job exists. Off until a paused live probe confirms the post read (scope
	// r_organization_social) and the content.reference creative on the shared ad account.
	EnvLinkedInAdsBoostPostEnabled = "LINKEDIN_ADS_BOOST_POST_ENABLED"

	// EnvLinkedInAdsVideoEnabled opts a deployment IN to LinkedIn video Sponsored Content (#586):
	// linkedInConfig.variants[].videoAssetId, a stored MP4 uploaded through the Videos API and
	// posted as a SINGLE_VIDEO campaign's dark post. Only the exact value "true" enables it; unset
	// or any other value fails closed, and a create naming a videoAssetId is refused before a job
	// exists. It keeps the UNVERIFIED Videos API upload and video post shape off the live ad
	// account until the probe in the field's docs passes. Blocker before enabling: measure real
	// LinkedIn processing time for a 20-30 MiB MP4 against the 60 s availability wait (which runs
	// inside the two-minute provider call and must not be lengthened); if routinely slow, decouple
	// the upload from create first. See docs/knowledge/architecture/linkedin-video-ads.md.
	EnvLinkedInAdsVideoEnabled = "LINKEDIN_ADS_VIDEO_ENABLED"

	// EnvLinkedInAdsVideoThumbnailEnabled opts a deployment IN to
	// linkedInConfig.variants[].thumbnailAssetId (#1044): a stored PNG or JPEG uploaded as the
	// thumbnail of the variant's video. Only the exact value "true" enables it; unset or any other
	// value fails closed, and a create naming one is refused before anything is sent to LinkedIn.
	// Off, a video is uploaded exactly as before ("uploadThumbnail": false).
	EnvLinkedInAdsVideoThumbnailEnabled = "LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED"

	// EnvLinkedInAdsVideoCaptionsEnabled opts a deployment IN to
	// linkedInConfig.variants[].captionsAssetId and the add-creative captions_asset_id (#1068): a
	// stored SRT file uploaded as the English captions of the variant's video. Only the exact value
	// "true" enables it; unset or any other value fails closed, and a request naming one is refused
	// before anything is sent to LinkedIn. Off, a video is uploaded exactly as before
	// ("uploadCaptions": false).
	EnvLinkedInAdsVideoCaptionsEnabled = "LINKEDIN_ADS_VIDEO_CAPTIONS_ENABLED"

	// EnvLinkedInAdsCarouselEnabled opts a deployment IN to linkedInConfig.format "carousel"
	// (#665): a SPONSORED_UPDATES campaign of format CAROUSEL whose one creative is a dark post
	// carrying linkedInConfig.carouselCards (2 to 10 stored images of the brief, each with its own
	// headline and destination) under linkedInConfig.carouselIntroText. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create naming it is refused before
	// a job exists. The carousel post shape comes from LinkedIn's documentation and has not been
	// exercised against a live account; see docs/knowledge/architecture/linkedin-carousel-ads.md.
	EnvLinkedInAdsCarouselEnabled = "LINKEDIN_ADS_CAROUSEL_ENABLED"

	// EnvLinkedInAdsDocumentEnabled opts a deployment IN to linkedInConfig.format "document"
	// (#665): a document ad whose one creative is a dark post carrying a stored PDF
	// (linkedInConfig.documentAssetId) uploaded through LinkedIn's Documents API, ENGAGEMENT by
	// default or LEAD_GENERATION with a Lead Gen Form. Only the exact value "true" enables it;
	// unset or any other value fails closed, and a create naming it is refused before a job
	// exists. The Documents API upload and the document post have not been exercised against a
	// live account; see docs/knowledge/architecture/linkedin-document-ads.md.
	EnvLinkedInAdsDocumentEnabled = "LINKEDIN_ADS_DOCUMENT_ENABLED"

	// EnvLinkedInAdsGatedDocumentCTAEnabled opts a deployment IN to sending UNLOCK_FULL_DOCUMENT as
	// a gated document's leadgenCallToAction label (#886), in place of leadGenCallToAction (REGISTER
	// by default). LinkedIn's Document Ads guide names "Unlock full document" as THE call to action
	// of a Lead Gen document campaign; a gated document create sent with REGISTER was refused with a
	// 400 after its campaign existed. Only the exact value "true" enables it; off, the label is sent
	// as before. It keeps the new label off the live ad account until the paused probe passes.
	EnvLinkedInAdsGatedDocumentCTAEnabled = "LINKEDIN_ADS_GATED_DOCUMENT_CTA_ENABLED"

	// EnvLinkedInAdsCallToActionEnabled opts a deployment IN to linkedInConfig.variants[].callToAction
	// (#588): the dark post's contentCallToActionLabel, sent with contentLandingPage. Only the exact
	// value "true" enables it; unset or any other value fails closed, and a create naming one is
	// refused before a job exists. It keeps an UNVERIFIED request shape (a call to action on an
	// article dark post) off the live ad account until the probe in the field's docs passes: a
	// refused label fails the dark post after the campaign group and campaign exist.
	EnvLinkedInAdsCallToActionEnabled = "LINKEDIN_ADS_CALL_TO_ACTION_ENABLED"

	// EnvLinkedInAdsDeliveryOptionsEnabled opts a deployment IN to linkedInConfig.audienceExpansionEnabled
	// and linkedInConfig.offsiteDeliveryEnabled (#667): the campaign's Audience Expansion and LinkedIn
	// Audience Network choices. Only the exact value "true" enables them; unset or any other value
	// fails closed, and a create naming either (false included) is refused before a job exists.
	// Off, every create sends offsiteDeliveryEnabled false and no audienceExpansionEnabled, as it
	// always has. It keeps both fields, sent as true, off the live ad account until the probe in
	// the field's docs passes.
	EnvLinkedInAdsDeliveryOptionsEnabled = "LINKEDIN_ADS_DELIVERY_OPTIONS_ENABLED"

	// EnvLinkedInAdsCreativeRotationEnabled opts a deployment IN to linkedInConfig.creativeSelection
	// (#963): the campaign's creative rotation, OPTIMIZED or ROUND_ROBIN. Only the exact value "true"
	// enables it; unset or any other value fails closed, and a create naming one is refused before a
	// job exists. Off, every create sends no creativeSelection (LinkedIn's default), as it always has.
	EnvLinkedInAdsCreativeRotationEnabled = "LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED"

	// EnvLinkedInAdsBrandAwarenessEnabled opts a deployment IN to linkedInConfig.objective
	// "brand_awareness" and linkedInConfig.awarenessGoal (#983): LinkedIn's Brand awareness
	// objective, optimising for reach (MAX_REACH) or impressions (MAX_IMPRESSION). Only the exact
	// value "true" enables it; unset or any other value fails closed, and a create naming either is
	// refused before a job exists. Off, every other create is unchanged.
	EnvLinkedInAdsBrandAwarenessEnabled = "LINKEDIN_ADS_BRAND_AWARENESS_ENABLED"

	// EnvLinkedInAdsVideoViewsEnabled opts a deployment IN to linkedInConfig.objective "video_views"
	// (#1000): LinkedIn's Video views objective for a video create (VIDEO_VIEW / MAX_VIDEO_VIEW,
	// costType CPV). Only the exact value "true" enables it; unset or any other value fails closed,
	// and a create naming it is refused before a job exists. Off, every other create is unchanged.
	EnvLinkedInAdsVideoViewsEnabled = "LINKEDIN_ADS_VIDEO_VIEWS_ENABLED"

	// EnvLinkedInAdsBidOptionsEnabled opts a deployment IN to linkedInConfig.manualCostType,
	// costCapUsd and leadOptimization (#1014): manual CPM and cost cap bidding at create. Off unless
	// exactly "true"; while off each field is refused with a 400. leadOptimization
	// "qualified_leads" is refused either way (its setup cannot be checked before the create).
	EnvLinkedInAdsBidOptionsEnabled = "LINKEDIN_ADS_BID_OPTIONS_ENABLED"

	// EnvLinkedInAdsExtraTargetingFacetsEnabled opts a deployment IN to the create-only
	// linkedInConfig.targeting facets ageRanges, genders and yearsOfExperienceRanges (#975). Only the
	// exact value "true" enables them; unset or any other value fails closed, and a create naming any
	// of them is refused before a job exists. Off, targeting accepts the facets it always has.
	EnvLinkedInAdsExtraTargetingFacetsEnabled = "LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED"

	// EnvLinkedInAdsSearchTargetingFacetsEnabled opts a deployment IN to the linkedInConfig.targeting
	// facets schools, degrees, fieldsOfStudy, titlesPast, employersPast and followedCompanies
	// (#1015), at create and on the targeting update. Only the exact value "true" enables them;
	// unset or any other value fails closed, and a create or an update naming any of them is
	// refused before anything is sent to LinkedIn. Off, targeting accepts the facets it always has.
	EnvLinkedInAdsSearchTargetingFacetsEnabled = "LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED"

	// EnvLinkedInAdsListTargetingFacetsEnabled opts a deployment IN to the linkedInConfig.targeting
	// facets memberBehaviors, buyerGroups, companyCategory and growthRate (#1047), at create and on
	// the targeting update. Only the exact value "true" enables them; unset or any other value
	// fails closed, and a create or an update naming any of them is refused before anything is
	// sent to LinkedIn. Off, targeting accepts the facets it always has.
	EnvLinkedInAdsListTargetingFacetsEnabled = "LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED"

	// EnvLinkedInAdsLeadGenEnabled opts a deployment IN to LinkedIn Lead Gen Form campaigns (#664):
	// linkedInConfig.objective "lead_generation" with linkedInConfig.leadGenForm (and the optional
	// linkedInConfig.leadGenCallToAction), and the lead form picker read. Only the exact value
	// "true" enables them; unset or any other value fails closed, and a create naming any of them
	// is refused before a job exists. It keeps LEAD_GENERATION campaigns and leadgenCallToAction
	// creatives off the live ad account until the paused probe in the PR passes.
	EnvLinkedInAdsLeadGenEnabled = "LINKEDIN_ADS_LEAD_GEN_ENABLED"

	// EnvLinkedInAdsCampaignGroupSelectionEnabled opts a deployment IN to
	// linkedInConfig.campaignGroupId (#1066): a create puts its campaign in an existing campaign
	// group of the ad account instead of the event's own, and the campaign group picker read.
	// Only the exact value "true" enables them; unset or any other value fails closed, and a
	// create naming a group is refused before a job exists. Off, every create finds or creates
	// the event's group, as it always has.
	EnvLinkedInAdsCampaignGroupSelectionEnabled = "LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED"

	// EnvLinkedInAdsLeadFormCreateEnabled opts a deployment IN to the LinkedIn Lead Gen Form create
	// (#1067), POST /projects/{project_id}/linkedin-ads/lead-form-drafts, which builds a DRAFT form
	// on the ad account a LinkedIn create for the project uses (LinkedIn POST /rest/leadForms). Only
	// the exact value "true" enables it; unset or any other value answers 400 before
	// the body is read, without contacting LinkedIn. The route is global_marketing_ops only, at the
	// gateway and in the service. Default off until a live create confirms the documented shape.
	EnvLinkedInAdsLeadFormCreateEnabled = "LINKEDIN_ADS_LEAD_FORM_CREATE_ENABLED"

	// EnvLinkedInAdsConversionCreateEnabled opts a deployment IN to the LinkedIn conversion rule
	// create (#1073), POST /projects/{project_id}/linkedin-ads/conversion-rules, which creates an
	// Insight Tag conversion rule on the ad account a LinkedIn create for the project uses
	// (LinkedIn POST /rest/conversions). Only the exact value "true" enables it; unset or any other
	// value answers 400 before the body is read, without contacting LinkedIn. The route is
	// global_marketing_ops only, at the gateway and in the service. Default off until the token's
	// scope is verified and a live create confirms the documented shape.
	EnvLinkedInAdsConversionCreateEnabled = "LINKEDIN_ADS_CONVERSION_CREATE_ENABLED"

	// EnvLinkedInAdsTargetCostEnabled opts a deployment IN to linkedInConfig.bidding.targetAmount
	// (#674): automatic bidding with a target, sent as the campaign's unitCost beside the automated
	// optimizationTargetType (MAX_CLICK or MAX_CONVERSION) and costType CPM — the shape the
	// marketing team's Campaign Manager campaigns carry. Only the exact value "true" enables it;
	// unset or any other value fails closed, and a create naming targetAmount is refused before a
	// job exists. LinkedIn's documentation does not describe unitCost on a MAX_* campaign, so it
	// stays off the shared ad account until a paused live probe create confirms LinkedIn holds the
	// amount as the campaign's target.
	EnvLinkedInAdsTargetCostEnabled = "LINKEDIN_ADS_TARGET_COST_ENABLED"

	// EnvLinkedInAdsMonitorCreativesEnabled opts a deployment IN to the LinkedIn account monitor's
	// creative counts (#693): a read-only creatives finder walk over the account's ACTIVE
	// campaigns (50 per call, at most 20 calls per read) that lets the rules raise the HIGH "No ad
	// creatives" item the legacy BFF raised. Only the exact value "true" enables it; unset or any
	// other value leaves the monitor as it was, with no item and no extra call. It stays off until
	// a live monitor read confirms the finder's elements carry the campaign they belong to; a
	// listing that does not is treated as unknown, never as no creatives.
	EnvLinkedInAdsMonitorCreativesEnabled = "LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED"

	// EnvLinkedInAdsReachEnabled opts a deployment IN to LinkedIn reach and frequency (#931): one
	// more read-only Ad Analytics call (approximateMemberReach) on the account monitor and on the
	// per-creative read, after the main read succeeds. A failed or untrusted reach read leaves
	// reach and frequency absent and never fails the read. Only the exact value "true" enables it;
	// unset or any other value makes no reach call. It stays off until one live read shows
	// LinkedIn answering the call on both pivots.
	EnvLinkedInAdsReachEnabled = "LINKEDIN_ADS_REACH_ENABLED"

	// EnvLinkedInAdsMemberMetricsEnabled opts a deployment IN to LinkedIn member-profile follows
	// and clicks (#1008): one more read-only Ad Analytics call (memberFollows, memberProfileClicks;
	// 202610, Thought Leader Ads only) on the account monitor and on the per-creative read,
	// after the main read succeeds. Its own call, as reach is, so a field LinkedIn rejects cannot
	// fail the monitor read; a failed or untrusted answer leaves both counts absent. Only the exact
	// value "true" enables it. It stays off until one live read shows LinkedIn answering the call
	// on both pivots.
	EnvLinkedInAdsMemberMetricsEnabled = "LINKEDIN_ADS_MEMBER_METRICS_ENABLED"

	// EnvLinkedInAdsAudienceValueNamesEnabled opts a deployment IN to naming the LinkedIn audience
	// read's industry and country values (#887): after the read succeeds, one
	// read-only adTargetingEntities?q=urns call per 50 uncached URNs adds each bucket's
	// value_name. Names are cached per process for 6 hours. Only the exact value "true" enables
	// it; unset or any other value leaves the read as it was, with no value_name and no extra
	// call. A lookup that fails leaves value_name absent and never fails the read.
	EnvLinkedInAdsAudienceValueNamesEnabled = "LINKEDIN_ADS_AUDIENCE_VALUE_NAMES_ENABLED"

	// EnvLinkedInAdsAudienceForecastEnabled opts a deployment IN to the LinkedIn audience forecast
	// (#985): forecast-linkedin-ads-audience validates the targeting a create would send and makes
	// one read-only audienceCounts call. Only the exact value "true" enables it; unset or any other
	// value answers 400 before any credential is resolved. It stays off until one live read shows
	// LinkedIn answering the criteria a create sends.
	EnvLinkedInAdsAudienceForecastEnabled = "LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED"

	// EnvLinkedInAdsSuggestedBidEnabled opts a deployment IN to the audience forecast's bid_pricing
	// (#1005): one read-only adBudgetPricing call on the create's ad account for the suggested bid,
	// bid limits and daily budget limits. Only the exact value "true" enables it; otherwise a
	// forecast naming bid_pricing answers 400 before any credential is resolved. It stays off until
	// one live read shows LinkedIn pricing the bidding a create sends.
	EnvLinkedInAdsSuggestedBidEnabled = "LINKEDIN_ADS_SUGGESTED_BID_ENABLED"

	// EnvForceSystemAdsAccount, when exactly "true", makes the LF-owned system account
	// (model.SystemProjectID) the PRIMARY credential source for every paid-ads dispatch,
	// so every campaign authenticates as the marketing-ops account regardless of any
	// per-project connection. Read once at credsSource construction (see
	// internal/dispatch/creds.go); default-off, enabled per-environment via the ArgoCD
	// overlay like the cutover flags. Excludes HubSpot/email by construction (the forced
	// path gates on Provider.IsPaidAds()). See specs/006-force-system-ads-account.
	EnvForceSystemAdsAccount = "LFX_FORCE_SYSTEM_ADS_ACCOUNT"

	// LLM settings, used ONLY to generate email copy (LFXV2-2775). Optional as a GROUP:
	// with url or key unset, the GenerateEmailCopy endpoint returns 503 (service unavailable).
	// The service itself starts successfully with or without these configured.
	// The secret is the LF LiteLLM proxy's own key — the proxy holds the Bedrock credentials.
	// AI_MODEL is not a secret; unset selects llm.DefaultModel.
	EnvAIProxyURL = "AI_PROXY_URL"
	EnvAIAPIKey   = "AI_API_KEY"
	EnvAIModel    = "AI_MODEL"

	// Signed creative-asset URLs (LFXV2-2665): how a Reddit dispatch hands Reddit a stored
	// creative asset, which Reddit only accepts as a public URL it fetches. Optional as a
	// PAIR: with the key or the base URL unset the feature is OFF — the serving route answers
	// 404 and a Reddit dispatch that references a stored asset is refused before any upstream
	// call. EVERY value that is SET is validated, even while the feature is off for want of its
	// other half, and an unusable one (key under 32 bytes or not base64, base URL not https or
	// not a bare origin, TTL outside 5m..60m) fails startup. See
	// docs/knowledge/architecture/signed-creative-asset-urls.md.
	// The key is a SECRET (standard base64, >= 32 bytes) sourced from the chart's Secret.
	EnvCreativeAssetURLSigningKey = "CREATIVE_ASSET_URL_SIGNING_KEY"
	// The public https origin Reddit can reach this service at (the gateway host).
	EnvCreativeAssetPublicBaseURL = "CREATIVE_ASSET_PUBLIC_BASE_URL"
	// How long a minted URL is valid; a Go duration, default 10m, hard max 60m.
	EnvCreativeAssetURLTTL = "CREATIVE_ASSET_URL_TTL"

	// Snowflake (read-only) settings, used ONLY to resolve an event's past editions when
	// building an audience. All are OPTIONAL: with none set, audience building still works
	// and produces a country-only audience, recording the narrower scope in its summary.
	// A partially-configured warehouse is treated as unconfigured rather than failing boot,
	// since indexing an event's history is an enrichment, not a correctness requirement.
	EnvSnowflakeAccount    = "SNOWFLAKE_ACCOUNT"
	EnvSnowflakeUser       = "SNOWFLAKE_USER"
	EnvSnowflakePrivateKey = "SNOWFLAKE_PRIVATE_KEY"
	EnvSnowflakeWarehouse  = "SNOWFLAKE_WAREHOUSE"
	EnvSnowflakeRole       = "SNOWFLAKE_ROLE"

	// PostgreSQL connection settings (composed into a DSN in-process).
	EnvPGHost     = "PGHOST"
	EnvPGPort     = "PGPORT"
	EnvPGUser     = "PGUSER"
	EnvPGPassword = "PGPASSWORD"
	EnvPGDatabase = "PGDATABASE"
	EnvPGEngine   = "PGENGINE"
)

// Default PostgreSQL port when PGPORT is unset.
const (
	DefaultPGPort = "5432"
)

// Default configuration values. These mirror the defaults wired into the Helm
// chart so local runs match in-cluster behavior.
const (
	// DefaultHTTPPort is the default port the HTTP server listens on.
	DefaultHTTPPort = "8080"
	// DefaultHost is the default bind interface ("*" binds all interfaces).
	DefaultHost = "*"
	// DefaultJWKSURL is the default JSON Web Key Set endpoint for JWT validation.
	DefaultJWKSURL = "http://lfx-platform-heimdall.lfx.svc.cluster.local:4457/.well-known/jwks"
	// DefaultAudience is the default intended audience for JWT tokens.
	DefaultAudience = "lfx-v2-campaign-service"
	// DefaultIssuer is the default expected JWT issuer.
	DefaultIssuer = "heimdall"
	// DefaultNATSURL is the default NATS server URL.
	DefaultNATSURL = "nats://lfx-platform-nats.lfx.svc.cluster.local:4222"
)
