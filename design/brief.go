// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package design — brief and campaign endpoints.
//
// Hierarchy: Project -> Brief -> Campaigns. A brief is the funnel unit
// (carries program_type) and is shared across channels; campaigns are a
// collection subordinate to the brief. Campaign creation is asynchronous:
// POST returns a job to poll. Every endpoint is gated on campaign_manager at
// the gateway. See docs/api-catalog.md.
package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// ─── Brief types ───

// briefStageEnum is the ONE spelling of the send-stage vocabulary, shared by every attribute that
// names a stage: BriefData (the write side), find-brief's query (the read side) and run-audience-qa
// (which skips check 4 for a Post-Event send). One function rather than hand copies, so the three
// cannot drift; TestPublishedStageEnumMatchesEmailStageNames pins the published result of all three
// to `emailstage.Names()` and `emailstage.SurveyNames()` plus "".
func briefStageEnum() {
	Enum("", "CFP Launch", "Schedule Announcement", "Registration Push", "Discount Offer", "Final Countdown", "Post-Event", "Survey Promo", "Survey Reminder", "Survey Closing", "Report Promo", "Newsletter")
}

// BriefData holds the shared brief attributes used by response types. It is Reference()d by the
// Brief RESPONSE type, and goa copies validations through Reference — so a constraint here also
// constrains every brief response.
//
// The test for adding one is therefore whether every PERSISTED row already satisfies it, not
// whether it would be right on a request. A constraint a stored row can fail makes that row
// undecodable by generated clients, get-brief included.
//
// `MinLength` on `event_slug` fails that test (empty slugs were creatable before BriefInput
// carried the constraint) and lives on BriefInput only. The `delivery_type` and `stage` enums pass
// it — 000030 backfills every row and its CHECKs refuse anything else — and must be here, because
// a value accepted on write and rejected on read writes a row no lookup can name. Per-attribute
// reasoning is on each one below; keep in sync with BriefInput's doc comment.
var BriefData = Type("brief-data", func() {
	Attribute("program_type", String, "Funnel context", func() {
		Enum("events", "education", "membership")
	})
	// The test for a constraint HERE is whether every PERSISTED row already satisfies it, not
	// whether it belongs on a request. BriefData is Reference()d by the Brief RESPONSE type and goa
	// copies validations through Reference, so anything added here also constrains every brief
	// response — and a constraint a stored row can fail makes that row undecodable by generated
	// clients, get-brief included.
	//
	// So `event_slug` carries NO MinLength: an empty slug was creatable before BriefInput's
	// MinLength(1) existed, so such rows may be in the table. Request-only constraints like that
	// one belong on BriefInput below; keep the two in sync, see its doc comment.
	//
	// The `delivery_type` and `stage` enums below ARE here, deliberately, and pass the same test:
	// 000030 backfills every pre-existing row to `paid-marketing`/`''` and its CHECK constraints
	// refuse anything else, so no stored brief can fail them. They must be on BriefData rather than
	// only on BriefInput because a stage accepted on WRITE but rejected on READ writes a row no
	// lookup can name — see the note on `stage`.
	Attribute("event_slug", String, "Event/course slug. Part of a brief's composite identity, not unique on its own: see delivery_type and stage.")
	Attribute("delivery_type", String, "Delivery surface this brief was authored for.", func() {
		Enum("paid-marketing", "email", "survey", "newsletter")
		Example("email")
	})
	// The Enum is here on BriefData -- the WRITE side -- and not only on find-brief, because a
	// stage is part of a brief's IDENTITY. find-brief validates the stage it is asked for, so a
	// stage this type accepted but that enum rejects writes a row no lookup can ever name: the
	// typo returns 400 (a generated enum rejection) and the correct spelling returns 404. The row
	// is reachable only by id.
	// Unlike `event_slug` above, constraining it here is safe for the response type: every
	// persisted row's stage is either "" or one of these six, so no stored brief becomes
	// undecodable. Keep this list identical to `emailstage.Names()` plus "" --
	// TestPublishedStageEnumMatchesEmailStageNames fails the build if they drift -- it reads the
	// PUBLISHED artifact rather than this source, so a design edit never regenerated fails too.
	//
	// Deliberately NOT applied to generate-email's `stage` param: that endpoint RESOLVES an
	// unrecognised stage to Registration Push under a 200 by documented contract, because copy
	// generation should never be blocked by a misspelling. Storage is the opposite -- a
	// misspelling there is unrecoverable, so it must fail at the edge.
	Attribute("stage", String, "Stage within a send series. Empty for paid, which has no series. An email brief's stage names one send in the event's series; a survey brief's names the asset it promotes.", func() {
		briefStageEnum()
		Example("Registration Push")
	})
	Attribute("url", String, "Event/course page URL")
	Attribute("platforms", ArrayOf(String), "Suggested default platforms (a planning hint; binding selection is on the campaign)")
	Attribute("event_details", Any, "Extracted event/course details")
	Attribute("copy", Any, "Ad copy")
	Attribute("keywords", Any, "Keyword list")
	Attribute("targeting", Any, "Targeting recommendation")
	Required("program_type", "event_slug")
})

// BriefInput is the CREATE/UPDATE payload. It carries MinLength(1) on event_slug, enforcing
// that the create/update contract rejects empty slugs — without that constraint reaching
// response types (see BriefData).
//
// goa's Required() only checks that the JSON key is present, so an explicit "" satisfies it and
// the TEXT NOT NULL column accepts it — a brief with an empty slug was creatable, occupied the
// UNIQUE(project_id, event_slug) index, and could never be recalled through find-brief (whose
// own MinLength(1) rejects the request with a 400 rather than the documented 404/200).
//
// MinLength(1) cannot live on BriefData: the Brief RESPONSE type Reference()s BriefData and goa
// copies validations through Reference, so any already-persisted empty-slug row would become
// undecodable by generated clients — breaking reads for exactly the rows this input type
// prevents going forward. Requests reject empty slugs; responses stay readable.
var BriefInput = Type("brief-input", func() {
	Reference(BriefData)
	Attribute("program_type")
	Attribute("event_slug", String, "Event/course slug. Unique with delivery_type and stage, not alone.", func() {
		MinLength(1)
	})
	// Part of the brief's IDENTITY under 000030, not merely descriptive: one event carries a paid
	// brief and an email series at once, so two briefs differing only in these are different rows.
	Attribute("delivery_type")
	Attribute("stage")
	Attribute("url")
	Attribute("platforms")
	Attribute("event_details")
	Attribute("copy")
	Attribute("keywords")
	Attribute("targeting")
	Required("program_type", "event_slug")
})

// Brief is the brief response view. It Reference()s BriefData so the eight
// shared attributes (program_type, event_slug, url, platforms, event_details,
// copy, keywords, targeting) inherit their type/validation/description from a
// single source of truth — a later change to BriefData's program_type Enum or a
// validation rule flows here automatically, so the two can't silently drift.
// Brief then layers on its response-only fields.
var Brief = Type("brief", func() {
	Reference(BriefData)
	Attribute("id", String, "Brief UUID")
	Attribute("project_id", String, "Owning project")
	// Inherited from BriefData via Reference (name-only Attribute calls).
	Attribute("program_type")
	// event_slug is inherited from BriefData via Reference (no constraint): BriefData has
	// no MinLength, so that constraint (which exists in the CREATE payload BriefInput) does
	// not leak into the RESPONSE validator. This keeps any already-persisted empty-slug row
	// decodable by generated clients, preserving reads for exactly the rows the create-side
	// constraint is meant to prevent going forward. Requests reject empty slugs; responses
	// stay readable for legacy data.
	Attribute("event_slug")
	// Returned so a caller can tell WHICH brief it got. With one event carrying a paid brief and
	// an email series, a response that named only the slug would be ambiguous about its own row.
	Attribute("delivery_type")
	Attribute("stage")
	Attribute("url")
	Attribute("platforms")
	Attribute("event_details")
	Attribute("copy")
	Attribute("keywords")
	Attribute("targeting")
	// Response-only fields.
	Attribute("status", String, "Lifecycle status", func() {
		Enum("draft", "approved", "archived")
	})
	Attribute("version", Int64, "Optimistic-concurrency version")
	Attribute("etag", String, "ETag header value (mirrors version)")
	// `delivery_type` and `stage` are REQUIRED on the response, unlike most attributes here. Both
	// come from NOT NULL columns that 000030 backfills for every pre-existing row, and
	// `briefResult` always supplies them — so no brief can be returned without them, and marking
	// them optional published a contract looser than the data. That cost is concrete: generated
	// clients expose pointers for the two fields that now IDENTIFY which brief a response
	// describes, and a consumer must nil-check a value that cannot be absent.
	Required("id", "project_id", "program_type", "event_slug", "delivery_type", "stage", "status", "version")
})

// ─── Campaign / job types ───

// CampaignCreateInput selects the platforms to launch on and their config.
var CampaignCreateInput = Type("campaign-create-input", func() {
	Attribute("platforms", ArrayOf(String, func() {
		// Constrain to the known providers so OpenAPI clients can discover the
		// valid values and Goa advertises them; the service also revalidates.
		Enum("google-ads", "linkedin-ads", "meta-ads", "reddit-ads", "twitter-ads", "microsoft-ads", "hubspot")
	}), "Platforms to create campaigns on (binding selection)", func() {
		// Reject an empty array in the schema (the handler also rejects it). Note:
		// Goa/OpenAPI can't express uniqueItems, so duplicate rejection stays in
		// the handler.
		MinLength(1)
		// Pin a deterministic example that MATCHES the config envelope example below
		// (redditConfig + metaConfig). Without it Goa auto-picks an enum value (e.g.
		// linkedin-ads), producing a published example whose platforms don't match the
		// supplied config — a copyable request that fails asynchronously.
		Example([]string{"reddit-ads", "meta-ads"})
	})
	Attribute("config", Any, "Per-platform campaign configuration: an object keyed by platform config name (microsoftConfig, "+
		"metaConfig, redditConfig, twitterConfig, linkedInConfig, googleAdsConfig, hubspotConfig) plus the "+
		"top-level hsToken. "+
		"BIDDING (LFXV2-2665): microsoftConfig, metaConfig, redditConfig, twitterConfig and linkedInConfig "+
		"each accept an optional `bidding` object, {\"strategy\": "+
		"\"automatic\" | \"manual\", \"bidAmount\": number}. "+
		"Omitted means automatic (Microsoft MaxClicks; "+
		"Meta LOWEST_COST_WITHOUT_CAP, COST_CAP with metaConfig.costCap, or LOWEST_COST_WITH_MIN_ROAS with metaConfig.minRoas; "+
		"Reddit BIDLESS; "+
		"X AUTO). "+
		"DEFAULT CHANGES: a Microsoft campaign created with no bidding and no cpcBid used to get Microsoft's "+
		"EnhancedCpc default and is now MaxClicks, so update-campaign-bid answers 409 for it; a LinkedIn "+
		"campaign created with no bidding is now WEBSITE_VISIT / MAX_CLICK / CPM with a Traffic name segment. "+
		"Manual-created campaigns are immediately eligible for the bid lever; eligibility follows the "+
		"platform's current strategy. "+
		"LinkedIn automatic creates an objectiveType WEBSITE_VISIT campaign bidding MAX_CLICK with costType "+
		"CPM (decision 2026-10-13: automatic LinkedIn campaigns optimise for clicks because MAX_CONVERSION, "+
		"the only automated target of WEBSITE_CONVERSION, needs a conversion association, which this service "+
		"creates only when linkedInConfig.conversions is supplied (#552); automatic targets MAX_CLICK unless "+
		"linkedInConfig.objective is \"conversions\", see LINKEDIN OBJECTIVE); "+
		"LinkedIn manual keeps objectiveType WEBSITE_CONVERSION. `manual` requires `bidAmount`, the starting "+
		"max cost-per-click bid in the ad account's own currency (LinkedIn: "+
		"USD), greater than zero, at most 1,000,000 and a whole number of micro-units; it creates the "+
		"campaign in the shape update-campaign-bid accepts. "+
		"Per platform, a manual bid must also be: "+
		"Microsoft within 0.01–1,000 (a legacy microsoftConfig.cpcBid without `bidding` still means a manual "+
		"bid at that amount; with `bidding` it must be omitted or equal bidAmount); "+
		"Meta at most two decimals, a whole minor unit of the account currency (checked against the currency "+
		"at dispatch), and only for the traffic or leads objective (leads without leadFormId, callPhoneNumber, conversionEvent or customConversionId); "+
		"Reddit only with redditConfig.adGroupBudgets (#881, so REDDIT_ADGROUP_BUDGETS_ENABLED must be \"true\") and for the traffic objective (a target cost or cost "+
		"cap: see REDDIT BID STRATEGIES; with REDDIT_MANUAL_CPM_CPV_ENABLED also awareness, a CPM bid of 3.50 to 100, and video_views "+
		"with videoGoal VIDEO_VIEW_15S, a CPV15 bid, #943); "+
		"LinkedIn whole cents; "+
		"X at most the campaign's daily budget (X does not accept a line item bid above it). "+
		"REDDIT CUSTOM AUDIENCES (#549): redditConfig takes `customAudienceIds` and "+
		"`excludedCustomAudienceIds`, arrays of Reddit custom audience ids (list-reddit-ads-custom-audiences "+
		"offers them) to target and to exclude, sent as the ad group's targeting.custom_audience_ids and "+
		"targeting.excluded_custom_audience_ids on every ad-group attempt, including the retry that drops "+
		"communities and interests. "+
		"Each id is 1-64 letters, digits, underscores or single dots between them, sent exactly as given; at most 100 per list; no id "+
		"twice and none in both lists. "+
		"Off unless REDDIT_CUSTOM_AUDIENCES_ENABLED is \"true\" (built from Reddit's public OpenAPI document, "+
		"not yet exercised live), and only for global_marketing_ops (see create-campaigns). "+
		"Keys are exact: `bidding`, `strategy` and `bidAmount`; a case variant (`Bidding`, `Strategy`) or an "+
		"unknown key inside `bidding` is refused. `automatic` with a `bidAmount`, an unknown strategy, a "+
		"wrong JSON type, an explicit null or empty value (only an ABSENT field defaults: `\"strategy\": "+
		"null` or `\"\"`, `\"bidAmount\": null` and `\"bidding\": null` are refused), or a bid breaking these "+
		"rules is refused synchronously with 400 \"invalid campaign config: <configKey>.bidding: ...\" before "+
		"any job exists. googleAdsConfig.bidding is refused with 400: "+
		"Google Ads takes its strategy from googleAdsConfig.biddingStrategy and a manual bid from "+
		"googleAdsConfig.cpcBid. "+
		"GOOGLE ADS CPC BID: googleAdsConfig.cpcBid is the ad group's manual max cost-per-click bid, sent as "+
		"cpcBidMicros, in whole units of the ad account's own currency (no FX conversion, like the budget). "+
		"Search only, under the manual-cpc strategy (Search's default); it is refused on any other channel or "+
		"strategy. "+
		"Accepted range 0.01 to 100,000 inclusive; "+
		"NaN, Inf or a value outside it fails the job before any Google Ads request. "+
		"Omitted or 0 keeps the previous behaviour: no bid is sent, and the ad group inherits whatever Google "+
		"derives. "+
		"GOOGLE ADS CHANNEL SETTINGS (#830): googleAdsConfig.displayOptimizedTargeting (boolean, Display only) is "+
		"true sends optimizedTargetingEnabled true on every Display ad group, letting Google widen reach "+
		"beyond the named audiences; omitted or false sends nothing, as before (optimized targeting off). googleAdsConfig.performanceMaxFinalUrlExpansion "+
		"(boolean, Performance Max only) opts the campaign in to final-URL expansion; omitted or false keeps "+
		"the opt-out every Performance Max create sends. Either set true on another channel fails the job "+
		"before anything is created. "+
		"GOOGLE ADS DISPLAY DEMOGRAPHIC EXCLUSIONS (#829): on Display, googleAdsConfig.excludedAgeRanges and "+
		"excludedGenders are attached as negative criteria on every ad group, beside excludedIncomeRanges and "+
		"excludedParentalStatuses, not on the campaign; Search and Video keep them on the campaign. "+
		"FLIGHT DATES: metaConfig (required) and microsoftConfig (optional) take `startDate` and `endDate` as "+
		"YYYY-MM-DD strings that must be real calendar dates, with the start not before today and the end "+
		"after the start. "+
		"For metaConfig today is the UTC calendar day. "+
		"For microsoftConfig it is the calendar day at UTC-12, with or without timeZone, so only a date "+
		"already past in every time zone is refused up front; "+
		"Microsoft reads the dates in the campaign's time zone and remains the final judge. "+
		"Microsoft Advertising sets them on the campaign's AD GROUP (AdGroup.StartDate/EndDate), each "+
		"independently optional: an omitted startDate leaves Microsoft's default (eligible from today, so an "+
		"endDate alone must be after today) and an omitted endDate runs until stopped; omitting both creates "+
		"the campaign exactly as before. "+
		"An invalid Microsoft date fails the platform job before anything is created, as an invalid Meta date "+
		"does. "+
		"Microsoft dates are recorded on the campaign row only when this run created the ad group that "+
		"carries them; a retry that reuses an existing ad group leaves its schedule unchanged and records no "+
		"dates. "+
		"META LAUNCH READINESS: metaConfig takes `instagramUserId` (the numeric Instagram account id, IGSID, "+
		"which list-meta-instagram-accounts lists, "+
		"bound to each ad creative as `instagram_user_id` when an Instagram placement is enabled — the "+
		"default placements include Instagram Feed) and `dsaBeneficiary` / `dsaPayor` (the EU Digital "+
		"Services Act advertiser and payer, set on the ad set as `dsa_beneficiary` / `dsa_payor`). "+
		"Supply both disclosures or neither; when geoTargets include any EU or EEA country (the 27 member "+
		"states, Åland, France's outermost regions, Iceland, Liechtenstein and Norway) both are required, "+
		"because Meta will not publish an EU-targeted ad set without them. "+
		"A missing or one-sided pair, a disclosure over 256 characters or with a control, line-separator or "+
		"bidi character, a non-numeric instagramUserId, and any of the three with a non-string JSON type "+
		"(null counts as absent) are refused here with a 400, before any job exists. "+
		"An absent instagramUserId is not refused, but Meta will not publish an Instagram placement without "+
		"it. "+
		"META PARTNER (#1224): metaConfig.partnerPageId (a Facebook Page id) and partnerInstagramUserId (an "+
		"Instagram account id), either or both, name a partner on every ad beside the connection's Page. Both "+
		"need global_marketing_ops on the project (403 without it; 503 when the role cannot be checked). Without "+
		"the partner's permission Meta holds the ads pending and asks it. Refused with a 400 before any job exists: "+
		"a value that is not a string of at most 20 digits, a partnerInstagramUserId equal to instagramUserId, either "+
		"with format boost, or while META_PARTNERSHIP_ADS_ENABLED is not \"true\". The connection's own Page as "+
		"partnerPageId fails the job with nothing created. "+
		"LINKEDIN VARIANT NAME, CALL TO ACTION AND DESCRIPTION (#588, #589): each linkedInConfig.variants "+
		"entry takes optional strings `name`, `callToAction` and `description`. `name` names the variant's "+
		"creative (whitespace collapsed, trimmed, cut to LinkedIn's 255 characters, dashes kept); omitted or "+
		"empty keeps `<event> | variant-N`. `callToAction` is the dark post's button, exactly one of APPLY, "+
		"DOWNLOAD, VIEW_QUOTE, LEARN_MORE, SIGN_UP, SUBSCRIBE, REGISTER, JOIN, ATTEND, REQUEST_DEMO, "+
		"SEE_MORE, BUY_NOW, SHOP_NOW (LinkedIn-Version 202611), opening the variant's registration URL; "+
		"omitted sends none. `description` is the article description, normalized like introText and cut "+
		"to 300 characters; omitted sends an empty one. Refused with a 400 before any job exists: a value "+
		"that is not a JSON string (null included), an unknown callToAction, two variants whose names match "+
		"once normalized, and any callToAction while the deployment has not set "+
		"LINKEDIN_ADS_CALL_TO_ACTION_ENABLED. "+
		"LINKEDIN TARGETING (#552): linkedInConfig takes an optional `targeting` object, {\"include\": "+
		"[{<facet>: [urn, ...], ...}, ...], \"exclude\": {<facet>: [urn, ...]}}, sent as the campaign's "+
		"targetingCriteria: each include entry (1 to 10) is one ANDed clause whose facets are ORed, after the "+
		"geoTargets clause, and exclude is ORed. "+
		"Facets: skills, groups, industries, titles, seniorities, jobFunctions, employers, staffCountRanges, "+
		"interfaceLocales, interests, audienceMatchingSegments and dynamicSegments, with LinkedIn's URN "+
		"values (urn:li:skill:<id>, urn:li:interest:<id>, urn:li:adSegment:<id>, ...); groups and "+
		"interfaceLocales only under include. "+
		"With LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED (#975) a create also takes ageRanges "+
		"(urn:li:ageRange:(18,24), (25,34), (35,54) or (55,2147483647)) and genders (urn:li:gender:FEMALE or "+
		"MALE), both only under include, and yearsOfExperienceRanges (at most two of "+
		"urn:li:yearsOfExperience:1 to 12, a lower and an optional upper limit); while that flag is off, a "+
		"targeting naming any of them is refused with a 400 before any job exists. "+
		"With LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED (#1015) a create and update-campaign-targeting also "+
		"take schools, employersPast and followedCompanies (urn:li:organization:<id>), degrees "+
		"(urn:li:degree:<id>), fieldsOfStudy (urn:li:fieldOfStudy:<id>) and titlesPast (urn:li:title:<id>), "+
		"under include or exclude; while that flag is off, a targeting naming any of them is refused with a 400. "+
		"With LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED (#1047) they also take memberBehaviors "+
		"(urn:li:memberBehavior:<id>), buyerGroups (urn:li:standardizedProductCategory:<id>), companyCategory "+
		"(urn:li:organizationRankingList:<id>) and growthRate (urn:li:growthRate:(-2147483647,0), (0,3), (3,10), "+
		"(10,20) or (20,2147483647)), under include or exclude; while that flag is off, a targeting naming any "+
		"of them is refused with a 400. "+
		"Set, it replaces targetingProfile and the fixed job-function and seniority targeting; the config's "+
		"employerExclusions still join exclude.employers. "+
		"Refused with a 400 before any job exists: a targeting with an unknown key (a misspelled exclude) or "+
		"the wrong JSON shape, an unknown facet, a malformed value, an empty clause or facet, more than 100 "+
		"values in a facet (200 for employers), a value both included and excluded (audienceMatchingSegments "+
		"and dynamicSegments count as one facet here), staffCountRanges both included and excluded, titles "+
		"included with seniorities or jobFunctions, employers included with industries or staffCountRanges, "+
		"an employerExclusions that is not an array of strings or holds a null, an included employer that is "+
		"also in employerExclusions, more than 200 employers in exclude.employers once employerExclusions is "+
		"merged, and any targeting while the deployment has not set LINKEDIN_ADS_TARGETING_ENABLED. "+
		"A campaign found by name in the campaign group is not given targeting: with targeting set, the "+
		"create stops there, before any conversion, image, dark post or creative, and fails with the campaign "+
		"recorded for reconciliation (linkedin targeting NOT applied to reused campaign <id>); the row stays "+
		"pending with the campaign id and targetingNotApplied in its result, so a repeat answers "+
		"reconciliation required instead of success. audienceMatchingSegments and dynamicSegments name ad "+
		"segments on the ad account, so they also require global_marketing_ops on the project (403; "+
		"503 when the check cannot be made). "+
		"LINKEDIN CONVERSIONS (#552): linkedInConfig takes an optional `conversions` list of LinkedIn "+
		"conversion rule ids as numeric strings, e.g. [\"104012\"] (at most 20, duplicates dropped). "+
		"Once the campaign exists (created, or reused by name when linkedInConfig.targeting is not set) each "+
		"is associated with it by a Campaign Conversions PUT; a failed association does not stop the create, "+
		"and the campaign is then created_degraded with the id in the result's conversionsFailed and a step "+
		"to associate it in Campaign Manager (before activating a campaign this run created PAUSED; a "+
		"campaign reused by name keeps its own status and may already be serving). "+
		"Refused with a 400 before any job exists: an entry that is not a JSON string, a URN instead of an "+
		"id, a non-numeric or zero-padded id, an empty list, more than 20 ids, and any conversions while the "+
		"deployment has not set LINKEDIN_ADS_CONVERSIONS_ENABLED. "+
		"Conversion rules belong to the ad account, so conversions also require global_marketing_ops on the "+
		"project (403; "+
		"503 when the check cannot be made). "+
		"LINKEDIN OBJECTIVE (#582): linkedInConfig takes an optional `objective`, \"traffic\" or "+
		"\"conversions\" (exact, lowercase), \"lead_generation\" (#664, see LINKEDIN LEAD GEN FORMS), \"engagement\" (#836, see LINKEDIN ENGAGEMENT), \"brand_awareness\" (#983, see LINKEDIN BRAND AWARENESS), or \"video_views\" (#1000, see LINKEDIN VIDEO VIEWS). Omitted, the bidding strategy decides as before (automatic: "+
		"objectiveType WEBSITE_VISIT, optimizationTargetType MAX_CLICK; manual: WEBSITE_CONVERSION with a "+
		"manual CPC). \"traffic\" is WEBSITE_VISIT / MAX_CLICK / costType CPM and is offered with automatic "+
		"bidding only. \"conversions\" is objectiveType WEBSITE_CONVERSION: with manual bidding it is the "+
		"manual create unchanged (optimizationTargetType NONE, costType CPC, unitCost = bidAmount); with "+
		"automatic bidding (LinkedIn's Maximum delivery) it is optimizationTargetType MAX_CONVERSION with "+
		"costType CPM and no unitCost, and REQUIRES a non-empty linkedInConfig.conversions, because LinkedIn "+
		"will not activate a MAX_CONVERSION campaign until a conversion is associated with it: the campaign "+
		"is created PAUSED and the conversions associated right after it, so it inherits the conversions "+
		"gates (LINKEDIN_ADS_CONVERSIONS_ENABLED and global_marketing_ops). If an association then fails the "+
		"campaign is created_degraded with the step to associate the conversion in Campaign Manager before "+
		"activating. Both conversions shapes have the Conversions name segment; a same-name campaign of the "+
		"other bidding mode (manual NONE / ENHANCED_CONVERSION versus automated) is never reused. "+
		"update-campaign-bid answers 409 for an automatic conversions campaign, as for MAX_CLICK: it has no "+
		"manual bid. Refused with a 400 before any job exists: an objective that is not one of the six "+
		"strings above (an explicit null, \"\", a number, another word or casing), \"traffic\" with manual "+
		"bidding, and \"conversions\" with automatic bidding and no conversions. "+
		"LINKEDIN TARGET COST (#674): linkedInConfig.bidding alone also takes an optional `targetAmount` "+
		"(USD, whole cents, greater than zero, at most 1,000,000), automatic bidding's target: it is sent "+
		"as the campaign's unitCost beside the automated optimizationTargetType (MAX_CLICK, or "+
		"MAX_CONVERSION with objective \"conversions\"), with costType CPM. Omitted, nothing changes. The "+
		"campaign is recorded as automatic, so update-campaign-bid answers 409 for it and never rewrites the "+
		"target. Refused with a 400 before any job exists: targetAmount while "+
		"LINKEDIN_ADS_TARGET_COST_ENABLED is not \"true\", with strategy \"manual\", null or not a number, "+
		"or an amount that is not a whole number of cents above zero. It is an unknown bidding field on "+
		"every other platform. "+
		"LINKEDIN DAILY CAP (#584): with lifetimeBudget true, linkedInConfig takes an optional `dailyCapUsd` "+
		"(USD), sent as the campaign's dailyBudget beside its totalBudget, on LinkedIn's continuous schedule "+
		"(no campaign end; the event's campaign group carries it, and a create that cannot keep the shared "+
		"group ending at the campaign's end is refused). Refused with a 400 before any job exists when it is "+
		"set without lifetimeBudget, is not a number (null included), is not above zero, is under LinkedIn's "+
		"$10 daily minimum, or is more than the lifetime budget. "+
		"LINKEDIN ENGAGEMENT (#836): linkedInConfig.objective \"engagement\" creates an image, video or carousel "+
		"campaign under LinkedIn's Engagement objective: objectiveType ENGAGEMENT, optimizationTargetType MAX_CLICK "+
		"(the \"Engagement clicks\" goal), costType CPM, no unitCost, name segment Engagement; the settings readback "+
		"compares objective_type against the recorded ENGAGEMENT. Refused with a 400 before any job exists: a manual "+
		"bid, bidding.targetAmount, and format \"text\" or \"boost\". A document create is unchanged: its objective "+
		"is omitted (ENGAGEMENT, optimising for reach, MAX_REACH) or \"lead_generation\", and \"engagement\" is "+
		"refused for it. "+
		"LINKEDIN LOCATION FACET (#837): linkedInConfig takes an optional `locationFacet`, the facet geoTargets "+
		"are sent under: \"locations\" (the default: a member's recent or permanent location, what every create "+
		"has always sent) or \"profileLocations\" (permanent location only). Exactly one facet is sent, never "+
		"both, with the same geoTargets URN rules, for the profile and the custom targeting alike; a targeting "+
		"clause naming locations or profileLocations is refused (locations come from geoTargets). A permanent-only "+
		"create records the choice in the row's result, so update-campaign-targeting keeps it. A campaign found by "+
		"name is not given an explicit choice, either value (the name does not tell the facets apart; an omitted "+
		"facet keeps the earlier reuse): the create stops before the creatives for reconciliation, as with "+
		"targeting. Refused with a 400 before any job exists: a value that is not one of the two strings "+
		"(null, \"\", another word or casing, an array), or two case-variant locationFacet keys. "+
		"LINKEDIN LEAD GEN FORMS (#664): linkedInConfig.objective \"lead_generation\" creates a LEAD_GENERATION "+
		"campaign with automatic bidding (MAX_LEAD; a manual bid is refused) whose creatives open the Lead Gen Form "+
		"`leadGenForm` names (required: the form's numeric id or urn:li:adForm:<id>, built in Campaign Manager on the "+
		"create's ad account; list-linkedin-ads-lead-forms lists them), sent as each creative's leadgenCallToAction "+
		"with the button label `leadGenCallToAction` (optional, default REGISTER; one of APPLY, DOWNLOAD, VIEW_QUOTE, "+
		"LEARN_MORE, SIGN_UP, SUBSCRIBE, REGISTER, REQUEST_DEMO, JOIN, ATTEND, UNLOCK_FULL_DOCUMENT, SHOP_NOW, BUY_NOW, "+
		"SEE_MORE). leadGenForm names a resource of the ad account, so it requires global_marketing_ops of the "+
		"project. Refused with a 400 before any job exists: any of the three while the deployment has not set "+
		"LINKEDIN_ADS_LEAD_GEN_ENABLED to \"true\"; lead_generation without leadGenForm, or leadGenForm or "+
		"leadGenCallToAction without lead_generation; a leadGenForm that is not a string of a positive integer id; "+
		"an unknown label; format \"text\"; offsiteDeliveryEnabled true; and a variants[].callToAction (the form's "+
		"button is the call to action). The create reads the form before anything is created and fails the job, "+
		"with nothing created, when it is not the ad account's own or is archived. "+
		"LINKEDIN AUDIENCE EXPANSION AND AUDIENCE NETWORK (#667): linkedInConfig takes optional booleans "+
		"`audienceExpansionEnabled` and `offsiteDeliveryEnabled`, sent as the campaign's fields of the same "+
		"names on a campaign the create makes (a campaign reused by name keeps its own, with a warning step). "+
		"Omitted, the create sends offsiteDeliveryEnabled false and no audienceExpansionEnabled (LinkedIn's "+
		"default, off), as it always has. Refused with a 400 before any job exists: a value that is not a "+
		"boolean (null reads as omitted), offsiteDeliveryEnabled true with format \"text\" (the Audience "+
		"Network serves Sponsored Content only), and either field, false included, while the deployment has "+
		"not set LINKEDIN_ADS_DELIVERY_OPTIONS_ENABLED to \"true\". The settings readback reports both as "+
		"audience_expansion_enabled and offsite_delivery_enabled. "+
		"LINKEDIN CHOSEN CAMPAIGN GROUP (#1066): linkedInConfig.campaignGroupId is optional, an existing "+
		"campaign group of the ad account (its id, or urn:li:sponsoredCampaignGroup:<id>) the campaign is created "+
		"in instead of the event's own group; its campaign name ends with the brief's short id. Requires global_marketing_ops of the project (403; 503 when the "+
		"check cannot be made). Refused with a 400 before any job exists: a value that is not a string or not an "+
		"id or group URN, and any value while the deployment has not set "+
		"LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED to \"true\". Before anything is created the group is read "+
		"and the create refused unless it is in the ad account, ACTIVE, PAUSED or DRAFT, and starts no later "+
		"than the campaign. A campaign ending after the group widens the group's end, which also lets the "+
		"group's other campaigns without an end of their own run longer; a daily-capped lifetime campaign is "+
		"refused in a group it cannot bound, as in the event's group. Omitted, the event's group is found or "+
		"created as before. "+
		"LINKEDIN CREATIVE ROTATION (#963): linkedInConfig.creativeSelection is optional, \"OPTIMIZED\" "+
		"(LinkedIn shows the best-performing creatives more) or \"ROUND_ROBIN\" (rotates them evenly), sent as "+
		"the campaign's creativeSelection on a campaign the create makes (a campaign reused by name keeps its "+
		"own, with a warning step). Omitted, null or empty, none is sent and LinkedIn applies its default "+
		"(OPTIMIZED), as every create always has. Refused with a 400 before any job exists: a value that is not "+
		"a string, any other value (spelled exactly as above), and any value while the deployment has not set "+
		"LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED to \"true\". "+
		"LINKEDIN VIDEO VIEWS (#1000): linkedInConfig.objective \"video_views\" creates a video campaign (every "+
		"variant a videoAssetId, format SINGLE_VIDEO) under objectiveType VIDEO_VIEW, optimizationTargetType "+
		"MAX_VIDEO_VIEW, costType CPV, automatic bidding, name segment Video Views. Refused with a 400 before any "+
		"job exists: while the deployment has not set LINKEDIN_ADS_VIDEO_VIEWS_ENABLED to \"true\", an image, "+
		"carousel, text, document or boost create, a manual bid and targetAmount. "+
		"LINKEDIN BIDDING OPTIONS (#1014): linkedInConfig.manualCostType \"CPM\" charges a manual bid (strategy "+
		"manual with bidAmount) per 1,000 impressions (costType CPM, optimizationTargetType NONE) for objective "+
		"\"traffic\" or \"conversions\" (or omitted). linkedInConfig.costCapUsd (USD, whole cents, above zero) "+
		"makes automatic bidding cost cap bidding, costType CPM, unitCost the cap: CAP_COST_AND_MAXIMIZE_CLICKS for "+
		"website visits and image, video or carousel engagement, _IMPRESSIONS for brand awareness with goal "+
		"impressions, _VIDEO_VIEWS for video views. linkedInConfig.leadOptimization \"qualified_leads\" "+
		"(MAX_QUALIFIED_LEAD) is always refused: qualified-lead setup cannot be confirmed before the create. "+
		"Refused with a 400 before any job exists: any of them while the deployment has not set "+
		"LINKEDIN_ADS_BID_OPTIONS_ENABLED to \"true\", a wrong type or null, costCapUsd with a manual bid or "+
		"targetAmount or where LinkedIn allows no cost cap, and manualCostType without a manual bid or under "+
		"another objective. "+
		"LINKEDIN BRAND AWARENESS (#983): linkedInConfig.objective \"brand_awareness\" with the required "+
		"linkedInConfig.awarenessGoal, \"reach\" (MAX_REACH) or \"impressions\" (MAX_IMPRESSION), creates a "+
		"BRAND_AWARENESS campaign, costType CPM, automatic bidding, name segment Awareness. Image and video take "+
		"either goal, carousel impressions only. Refused with a 400 before any job exists: either field while the "+
		"deployment has not set LINKEDIN_ADS_BRAND_AWARENESS_ENABLED to \"true\", a missing, misspelled or "+
		"non-string goal, a goal with another objective, text, document or boost, a manual bid and targetAmount. "+
		"REDDIT CONVERSION EVENT (#549): redditConfig.conversionEvent names the pixel event a conversions "+
		"campaign optimizes toward, sent as the campaign's and the ad group's optimization_goal: "+
		"PURCHASE, SIGN_UP, LEAD, PAGE_VISIT, VIEW_CONTENT, ADD_TO_CART, ADD_TO_WISHLIST or SEARCH, "+
		"case-insensitive. "+
		"Omitted means PURCHASE, as before. "+
		"It is accepted only with objective conversions (also the default when objective is omitted) and only "+
		"while the deployment sets REDDIT_CONVERSION_EVENT_ENABLED to \"true\". "+
		"An unknown value, another objective, an explicit null, an empty or non-string value, a case variant "+
		"of the key, or the field while the flag is off is refused synchronously with 400 \"invalid campaign "+
		"config: redditConfig.conversionEvent: ...\" before any job exists. "+
		"REDDIT EXCLUSIONS (#549): redditConfig takes `excludedSubreddits` (subreddit names, an optional r/ "+
		"prefix stripped, each 2-21 letters, digits or underscores, at most 100, case-insensitive duplicates "+
		"dropped) and `excludedGeoTargets` (ISO 3166-1 alpha-2 country codes, at most 50, uppercased and "+
		"de-duplicated), sent as the ad group's targeting.excluded_communities and "+
		"targeting.excluded_geolocations on every ad-group attempt (the retry that drops rejected communities "+
		"and interests keeps them). "+
		"A name also in `subreddits`, or a code also targeted (geoTargets, or the US default when geoTargets "+
		"is empty), is refused. "+
		"Both are OFF unless REDDIT_TARGETING_EXCLUSIONS_ENABLED is exactly \"true\" on the deployment. "+
		"A blank or invalid entry, an overlap, a list over its cap, a value that is not an array of strings "+
		"(null reads as absent), or either list while the flag is off, is refused with 400 \"invalid campaign "+
		"config: redditConfig.<field>: ...\" before any job exists. "+
		"REDDIT SUB-COUNTRY EXCLUSIONS (#865): redditConfig.excludedSubCountryGeoTargets (at most 50) are Reddit "+
		"region (\"US-CA\"), city (\"CA:6167865\") or DMA (\"662\") geolocation ids to exclude inside a country the "+
		"create targets as a whole (geoTargets, or the US default when geoTargets and subCountryGeoTargets are "+
		"empty), trimmed, uppercased and de-duplicated, sent in targeting.excluded_geolocations after the "+
		"excludedGeoTargets countries. It is OFF unless REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED is exactly \"true\". "+
		"A blank entry, a bare country (put it in excludedGeoTargets), a postal code or other shape, an id also in "+
		"subCountryGeoTargets, an id inside a country excludedGeoTargets excludes or one the create does not "+
		"target as a whole (including a country reached only through subCountryGeoTargets), null, [], not an "+
		"array of strings, a case variant of the key, or the field while the flag is off is refused with 400 "+
		"\"invalid campaign config: redditConfig.excludedSubCountryGeoTargets: ...\" before any job exists. "+
		"Before any write each id is confirmed with POST /targeting/geolocations_validations, in the same read "+
		"as subCountryGeoTargets; an id Reddit marks untargetable fails the create with nothing created. "+
		"REDDIT NEGATIVE KEYWORDS (#901): redditConfig.negativeKeywords is 1 to 60 {text, matchType} objects, "+
		"matchType \"Broad\" (any casing; Reddit's excluded_keywords has no match type, so Exact and Phrase are "+
		"refused), text under the add-negative-keywords rules (trimmed, inner spaces collapsed, at most 100 "+
		"characters, letters, digits, spaces and & ' - . only, no two punctuation characters adjacent, no control "+
		"character), no repeat of the same text (case-insensitive) and none also in keywords. It needs "+
		"redditConfig.keywords and no redditConfig.subreddits: with subreddits the create splits into a subreddit "+
		"and a keyword ad group, and exclusions are per ad group, so the subreddit one would keep serving on the "+
		"excluded terms. The texts are sent as targeting.excluded_keywords of the create's one ad group, on every "+
		"attempt of it. It is OFF unless REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED is exactly \"true\". A rule "+
		"breach, no keywords, any subreddits, null, [], not an array of objects, a case variant of the key, or the field while the "+
		"flag is off is refused with 400 \"invalid campaign config: redditConfig.negativeKeywords: ...\" before "+
		"any job exists. "+
		"REDDIT PLACEMENTS (#549): redditConfig takes `placements` (FEED, COMMENTS_PAGE), `platforms` "+
		"(DESKTOP, MOBILE_NATIVE, MOBILE_WEB) and `expandTargeting` (boolean), sent as the ad group's "+
		"targeting.locations, targeting.platforms and targeting.expand_targeting on every ad-group attempt. "+
		"Values are case-insensitive, de-duplicated and sent upper-case in that fixed order. "+
		"Omitted (or an empty list) keeps the long-standing default: both placements, platforms ALL, "+
		"expansion true; "+
		"ALL is not an accepted entry. "+
		"All three are OFF unless REDDIT_PLACEMENT_TARGETING_ENABLED is exactly \"true\". "+
		"A blank or unknown entry, a list that is not an array of strings or an expandTargeting that is not a "+
		"boolean (null reads as absent), or any of the three set while the flag is off (expandTargeting: true "+
		"included), is refused with 400 \"invalid campaign config: redditConfig.<field>: ...\" before any job "+
		"exists. "+
		"REDDIT COMMENTS (#852): redditConfig.allowComments (boolean) is the allow_comments of the post the "+
		"service authors for the ad (imageUrl, imageAssetId, a video, a carousel or textBody); omitted keeps false. "+
		"It is OFF unless REDDIT_ALLOW_COMMENTS_ENABLED is exactly \"true\". A value that is not a boolean "+
		"(null reads as absent), the field set while the flag is off (false included), or the field beside "+
		"postUrl is refused with 400 \"invalid campaign config: redditConfig.allowComments: ...\" before any "+
		"job exists. "+
		"REDDIT BID STRATEGIES (#880): redditConfig.bidding.strategy also takes \"targetCost\" (Reddit "+
		"TARGET_CPX) and \"costCap\" (MAXIMIZE_VOLUME), exact spelling, each REQUIRING bidAmount: the target "+
		"cost or the cost cap per result in the ad account's currency (> 0, at most 1,000,000, whole micro-units). "+
		"Under campaign budget optimization, which every Reddit campaign without adGroupBudgets uses, Reddit takes bidding on the "+
		"campaign: the strategy and the objective's bid_type (CPC for traffic, CPM otherwise) go on the campaign "+
		"and every ad group, split ones included, and bidAmount only as the campaign's bid_value. Objectives "+
		"awareness, traffic and conversions only, but Reddit refuses targetCost with traffic (#1192) and costCap with conversions (#1196). Recorded as automatic, so update-campaign-bid answers 409. It "+
		"is OFF unless REDDIT_BID_STRATEGIES_ENABLED is exactly \"true\". Either strategy while the flag is off, "+
		"without bidAmount, with objective video_views, targetCost with objective traffic, costCap with objective conversions or none, or an amount breaking the rules above is refused with "+
		"400 \"invalid campaign config: redditConfig.bidding: ...\" before any job exists. "+
		"REDDIT LEAD GENERATION (#946): redditConfig.objective also takes \"lead_generation\", Reddit's "+
		"LEAD_GENERATION objective as an offsite lead campaign (no lead form): optimization_goal LEAD on the "+
		"account pixel, bid type CPM, view_through_conversion_type SEVEN_DAY_CLICKS_ONE_DAY_VIEW. It is OFF unless REDDIT_LEAD_GENERATION_ENABLED is exactly \"true\"; "+
		"while off that objective is refused with 400 \"invalid campaign config: redditConfig.objective: ...\" "+
		"before any job exists. "+
		"REDDIT ATTRIBUTION WINDOW (#854): redditConfig.attributionWindow (string, objective \"conversions\" "+
		"only) is \"SEVEN_DAY_CLICKS\" or \"SEVEN_DAY_CLICKS_ONE_DAY_VIEW\", case-insensitive, sent as the "+
		"campaign's view_through_conversion_type; omitted keeps SEVEN_DAY_CLICKS_ONE_DAY_VIEW. Reddit does not "+
		"let it change after publish. It is OFF unless REDDIT_ATTRIBUTION_WINDOW_ENABLED is exactly \"true\". "+
		"A value that is not one of the two (null and blank included), any other objective, a case variant of "+
		"the key, or the field set while the flag is off (either value) is refused with 400 \"invalid campaign "+
		"config: redditConfig.attributionWindow: ...\" before any job exists. "+
		"REDDIT TRAFFIC GOAL (#942): redditConfig.trafficGoal (string, objective \"traffic\" only) is "+
		"\"CLICKS\", case-insensitive, sent as the campaign's and the ad group's optimization_goal; omitted keeps "+
		"CLICKS. \"LANDING_PAGE_VISIT\" is refused, because Reddit takes it on no traffic campaign (#1175). "+
		"It is OFF unless REDDIT_TRAFFIC_GOAL_ENABLED is exactly \"true\". "+
		"Any other value (null and blank included), any other objective, a case variant of "+
		"the key, or the field set while the flag is off (any value) is refused with 400 \"invalid campaign "+
		"config: redditConfig.trafficGoal: ...\" before any job exists. "+
		"REDDIT AD-GROUP BUDGETS (#902): redditConfig.adGroupBudgets turns campaign budget optimization OFF: "+
		"the campaign is created with is_campaign_budget_optimization false and no goal_type, goal_value, "+
		"bid_strategy, bid_type, start_time, end_time, optimization_goal, conversion_pixel_id or "+
		"view_through_conversion_type; each ad group carries those, with its own goal_type (budgetType's pacing) and "+
		"goal_value (micro-units). It is an object of amounts in the ad account's currency: "+
		"{\"communities\": n, \"keywords\": n} when the create has both subreddits and keywords (the two split "+
		"ad groups), else {\"adGroup\": n}; budgetUsd must equal their total, and each ad group must clear "+
		"Reddit's $5 daily minimum for the flight. It cannot be combined with attributionWindow, schedule or a "+
		"targetCost/costCap bidding (Reddit documents those only under campaign budget optimization); a manual "+
		"bid needs this field and goes on the ad groups. update-campaign-budget answers 409 for such a campaign. It is OFF unless "+
		"REDDIT_ADGROUP_BUDGETS_ENABLED is exactly \"true\". null, a non-object, an unknown or case-variant "+
		"key, a non-number, keys that do not match the ad groups, a total other than budgetUsd, an amount "+
		"below the floor, a forbidden combination, or the field while the flag is off is refused with 400 "+
		"\"invalid campaign config: redditConfig.adGroupBudgets: ...\" before any job exists. "+
		"REDDIT SPEND CAP (#902): redditConfig.spendCap (number, the ad account's currency) is sent as the "+
		"campaign's spend_cap in micro-units. Without adGroupBudgets it needs budgetType \"daily\" (#1176). It must be above zero, at most "+
		"1,000,000,000 and a whole number of micro-units. It is OFF unless REDDIT_SPEND_CAP_ENABLED is exactly "+
		"\"true\"; a bad value, a cap with a lifetime campaign budget, null, a case variant of the key, or the field "+
		"while the flag is off is refused with 400 \"invalid campaign config: redditConfig.spendCap: ...\" before any job exists. "+
		"REDDIT DISPLAY URL (#856): redditConfig.displayUrl (string) is the display_url of every content item "+
		"of the post the service authors for the ad (imageUrl, imageAssetId, a video, a carousel or textBody), which "+
		"Reddit shows in place of the destination URL; omitted sends none. It is OFF unless "+
		"REDDIT_DISPLAY_URL_ENABLED is exactly \"true\". A value that is not a non-blank string, not an "+
		"absolute http(s) URL, carries credentials, sits beside postUrl, uses a case variant of the key, or is "+
		"set while the flag is off is refused with 400 \"invalid campaign config: redditConfig.displayUrl: ...\" "+
		"before any job exists. A display URL off the domain of the registration URL (or of any carousel "+
		"card's destination) fails the job before anything is created. "+
		"REDDIT EVENT TRACKERS (#861): redditConfig.eventTrackers ([{type, url}], at most 10) are sent as the "+
		"event_trackers of every ad the create makes: type CLICK or VIEW (case-insensitive), url an absolute "+
		"https URL with no credentials, at most 2048 characters. It is OFF unless REDDIT_EVENT_TRACKERS_ENABLED is exactly \"true\". "+
		"null, [], not an array, a bad type or URL, a case variant of the key, or the field set while the flag "+
		"is off is refused with 400 \"invalid campaign config: redditConfig.eventTrackers: ...\" before any job "+
		"exists. Before any write the job reads Reddit's accepted tracker domains (GET /third_party_trackers) and "+
		"fails, creating nothing, when a tracker's host is not one of them for its type. "+
		"REDDIT DAILY BUDGET (#549): redditConfig.budgetType is the pacing of budgetUsd: "+
		"\"lifetime\" (the default, goal_type LIFETIME_SPEND, as before) or \"daily\" (goal_type DAILY_SPEND, "+
		"so budgetUsd is a per-day cap), case-insensitive; the campaign row records the same budget_type. "+
		"It is accepted only while the deployment sets REDDIT_DAILY_BUDGET_ENABLED to \"true\". "+
		"An unknown value, an explicit null, an empty or non-string value, a case variant of the key, or the "+
		"field (either value) while the flag is off is refused synchronously with 400 \"invalid campaign "+
		"config: redditConfig.budgetType: ...\" before any job exists. "+
		"REDDIT GENDER, LANGUAGE AND DAYPARTING (#549): redditConfig.gender (\"female\" or \"male\", sent as "+
		"the ad group's targeting.gender), redditConfig.languages (ISO 639-1 codes from Reddit's enum, sent "+
		"as targeting.languages) and redditConfig.schedule ([{startDay, startHour, endDay, endHour}], days "+
		"0-6 from Sunday and hours 0-23, at most 50 windows, sent as the campaign's schedule, which replaces "+
		"every ad group's under campaign budget optimization) are accepted only while the deployment sets "+
		"REDDIT_GENDER_LANGUAGE_DAYPARTING_ENABLED to \"true\". "+
		"A wrong JSON type, an unknown or blank value, a schedule window that is incomplete, out of range, "+
		"starts where it ends or repeats another, or any of the three while the flag is off is refused "+
		"synchronously with 400 \"invalid campaign config: redditConfig.<field>: ...\" before any job exists. "+
		"REDDIT ONE AD PER VARIANT (#549): while the deployment sets REDDIT_AD_PER_VARIANT_ENABLED to "+
		"\"true\", a create that authors its post (redditConfig.imageUrl or imageAssetId, no postUrl) with 2 "+
		"to 5 redditConfig.variants authors one promoted post (that variant's headline, "+
		"utm_content=variant-N) and one ad per variant; the campaign result records every ad id as adIds "+
		"(adId stays the first) and variantAds, a failed variant leaves the others in place and marks the "+
		"campaign created_degraded with a step naming the failed variants, and the status toggle cascades "+
		"over every ad. "+
		"More than 5 variants, or a blank or over-300-character variant headline, is refused synchronously "+
		"with 400 \"invalid campaign config: redditConfig.variants...: ...\" before any job exists. "+
		"REDDIT CAROUSEL (#661): redditConfig.carouselCards is 2 to 6 cards, each {imageAssetId (a stored "+
		"PNG or JPEG of this brief), headline (at most 180 characters, the card's caption), destinationUrl "+
		"(an absolute http or https URL, sent with the post's UTM parameters and utm_content=card-<k>, the "+
		"card's 1-based position)}, authored as one CAROUSEL "+
		"post and one ad whose images Reddit fetches from short-lived signed URLs. Never with postUrl, "+
		"imageUrl, imageAssetId, videoAssetId or thumbnailAssetId, nor with two or more variants while "+
		"REDDIT_AD_PER_VARIANT_ENABLED is on. OFF unless REDDIT_CAROUSEL_ENABLED is exactly \"true\": the "+
		"post shape is from Reddit's public schema and has not been sent live. The flag off, a wrong JSON "+
		"type, a card count or field outside those limits, a non-UUID id or signed asset URLs not configured "+
		"is refused synchronously with 400 \"invalid campaign config: redditConfig: ...\" before any job "+
		"exists; a card asset missing for this brief, empty or not PNG/JPEG fails the job before any Reddit call. "+
		"REDDIT TEXT AD (#1215): redditConfig.textBody is the plain text (1 to 40,000 characters after trimming; "+
		"line breaks kept) of one TEXT post and one ad, with the first variant's headline, the callToAction "+
		"button and the registration URL as for an image post. Never with postUrl, imageUrl, imageAssetId, "+
		"videoAssetId, thumbnailAssetId or carouselCards, nor with objective video_views, nor with two or more "+
		"variants while REDDIT_AD_PER_VARIANT_ENABLED is on. OFF unless REDDIT_TEXT_ADS_ENABLED is exactly "+
		"\"true\": the post shape is from Reddit's public schema and has not been sent live. The flag off, a "+
		"wrong JSON type or a broken rule is refused synchronously with 400 \"invalid campaign config: "+
		"redditConfig...: ...\" before any job exists. "+
		"X TARGETING (#564): twitterConfig takes `geoTargets` (ISO 3166-1 alpha-2 country codes, at most 50, "+
		"uppercased and de-duplicated) and `languages` (X language values such as en, at most 20, lowercased "+
		"and de-duplicated). "+
		"Before anything is created each country is resolved with X's GET targeting_criteria/locations "+
		"(location_type COUNTRIES, exactly one country-level entry required) and the languages are checked "+
		"against GET targeting_criteria/languages; the new line item then gets one LOCATION or LANGUAGE "+
		"criterion (operator EQ) per value, after the line item and before the promoted tweet. "+
		"A value X does not offer, or a lookup that cannot be read, fails the job with nothing created; a "+
		"criterion that fails stops the create before any tweet, with the PAUSED campaign and line item "+
		"reported. "+
		"Such a partial create is retained: repeating the request answers reconciliation required rather than "+
		"re-dispatching, so an operator completes the targeting in X Ads Manager. "+
		"When a create does find its line item by name, it changes that line item's targeting only if X "+
		"reports it PAUSED, adding just the missing criteria before the tweet; otherwise, or if its status or "+
		"criteria cannot be read, it stops before the tweet. twitterConfig also takes `keywords` (broad "+
		"keywords, each trimmed, 1-80 characters with no control character, case-insensitive duplicates "+
		"dropped, at most 60) and `interestIds` (X interest ids, 1-19 digits, each listed by GET "+
		"targeting_criteria/interests, which is walked to its end before anything is created; at most 60), "+
		"sent as BROAD_KEYWORD and INTEREST criteria (operator EQ) after the languages, with the same failure "+
		"and reuse rules (#564 gap 4), and `conversationTopics` (X conversation topic values, 1-32 letters or "+
		"digits, lowercased, each listed by GET targeting_criteria/conversations, which is walked to its end "+
		"before anything is created; at most 60), sent as CONVERSATION criteria (operator EQ) after the "+
		"interests, with the same rules (#564 gap 8), and `platforms` (X device platform values such as 0 for "+
		"iOS, not the request's ad platforms; "+
		"1-32 letters or digits, lowercased, each listed by GET targeting_criteria/platforms before anything "+
		"is created; at most 10), sent as PLATFORM criteria (operator EQ) after the conversation topics, with "+
		"the same rules (#564 gap 9), plus `devices` (X device values such as 1q for the iPhone 3GS; "+
		"1-32 letters or digits, lowercased, each listed by GET targeting_criteria/devices before anything is "+
		"created; at most 60), sent as DEVICE criteria after the platforms, `ageBucket` (a string: one of X's "+
		"AGE_BUCKET values such as AGE_18_TO_34 or AGE_OVER_25, uppercased; "+
		"X allows a single age bucket per line item), sent as one AGE criterion, and `gender` (a string: "+
		"MALE or FEMALE, case-insensitive), sent as one GENDER criterion with X's value 1 or 2; a blank "+
		"ageBucket or gender is unset (every age, every gender) "+
		"(#564 gap 9). "+
		"All nine are OFF unless TWITTER_CREATE_TARGETING_ENABLED is exactly \"true\". "+
		"A blank or malformed entry, a list over its cap, a value that is not an array of strings (or, for "+
		"ageBucket and gender, not a string; null reads as absent), an age bucket or gender outside its set, "+
		"or any of them while the flag is off, is refused with 400 \"invalid campaign config: "+
		"twitterConfig.<field>: ...\" before any job exists. "+
		"X AUDIENCE EXPANSION (#564 gap 11): twitterConfig takes `audienceExpansion` (BROAD, DEFINED or "+
		"EXPANDED, case-insensitive), sent as the new line item's audience_expansion; omitted or blank sends "+
		"nothing (X applies no expansion), and a line item reused by name keeps its own. "+
		"It is OFF unless TWITTER_AUDIENCE_EXPANSION_ENABLED is exactly \"true\"; a non-blank value while "+
		"off, a value outside the set, or a non-string is refused with 400 \"invalid campaign config: "+
		"twitterConfig...\" before any job exists. "+
		"X FOLLOWER LOOK-ALIKES (#564 gap 4c): twitterConfig takes `followerLookalikeUserIds` (numeric X user "+
		"ids, 1-19 digits with no leading zero and within int64, trimmed and de-duplicated, at most 60), each "+
		"sent as a SIMILAR_TO_FOLLOWERS_OF_USER criterion (operator EQ) after the platforms and before the "+
		"included custom audiences; they count toward the 60-criteria per-create total. "+
		"Only the shape is checked before create: "+
		"X has no user lookup, so an id X refuses fails at its own criterion POST, which stops the create "+
		"before any tweet with the PAUSED campaign and line item retained for reconciliation, exactly as for "+
		"any other criterion failure. "+
		"OFF unless TWITTER_FOLLOWER_LOOKALIKES_ENABLED is exactly \"true\"; a non-empty list while off, a "+
		"malformed id, a list over its cap, or a value that is not an array of strings (null reads as absent) "+
		"is refused with 400 \"invalid campaign config: twitterConfig.followerLookalikeUserIds: ...\" before "+
		"any job exists. "+
		"Not role-gated. "+
		"X TWEET VARIANTS (#564 gap 10): twitterConfig takes `variants`, [{\"tweetText\": string}] (1-5 "+
		"entries, each trimmed and non-blank, no two the same ignoring case, tweetText the only key), and "+
		"never with tweetId or a top-level tweetText. "+
		"Each variant is authored as its own nullcast tweet (the same composition, length and "+
		"credential-screen rules as tweetText, its destination tagged utm_content=variant-N) and promoted on "+
		"the one line item, in order, each authored then promoted before the next; imageAssetId, when set, is "+
		"attached to every variant. "+
		"Every promoted tweet is recorded in the campaign result as PromotedTweets ([{Variant, TweetID, "+
		"Authored, PromotedTweetID, Warning}]); "+
		"PromotedTweetID and AuthoredTweetID repeat the first. "+
		"A variant that fails (authoring refused or UNCONFIRMED, promotion refused, UNCONFIRMED or reported "+
		"duplicate) does not stop the others and nothing is rolled back, since a published tweet cannot be "+
		"unpublished: the row is created_degraded with a step naming the failed variants. "+
		"On a line item reused by name, no variant is authored when its promoted tweets cannot be read or "+
		"their count is nonzero and differs from the variants; exactly as many are reused. "+
		"A reused line item with no promoted tweet has every variant authored. "+
		"Pause, resume, budget, bid and keyword levers act on the campaign and line item, so they govern "+
		"every variant at once. "+
		"OFF unless TWITTER_TWEET_VARIANTS_ENABLED is exactly \"true\"; a non-empty list while off, a rule "+
		"breach or a wrong shape (null reads as absent) is refused with 400 \"invalid campaign config: "+
		"twitterConfig.variants: ...\" before any job exists. "+
		"Not role-gated. "+
		"X WEBSITE CARD (#564 gap 6): twitterConfig takes `card`, {\"headline\": string} (trimmed, 1-70 "+
		"characters, no control character; headline is the only key). "+
		"It needs media (imageAssetId or videoAssetId, never both) and an authored tweet (tweetText or "+
		"variants, never tweetId). "+
		"Once the campaign and line item exist and a tweet is about to be authored, one website card is "+
		"created with POST accounts/:account_id/cards (a MEDIA component carrying the creative image's or "+
		"video's media_key and a DETAILS component carrying the headline and a WEBSITE destination: the "+
		"registration URL with this service's UTMs and utm_content=website-card), and its card_uri is sent on "+
		"every tweet the create authors (media_keys is then not sent; the image rides in the card). "+
		"The result records it as CardURI. "+
		"A card that cannot be created publishes nothing: the row is created_degraded with a step to post the "+
		"tweet manually (UNCONFIRMED when the card may exist; a card is neither public nor billable). "+
		"A create that reuses an earlier attempt's promoted tweet creates no card. "+
		"OFF unless TWITTER_WEBSITE_CARD_ENABLED is exactly \"true\"; a card while off, a rule breach or a "+
		"wrong shape (null reads as absent) is refused with 400 \"invalid campaign config: "+
		"twitterConfig.card: ...\" before any job exists. "+
		"Not role-gated. "+
		"X VIDEO (#564 gap 7): twitterConfig takes `videoAssetId`, the id of an MP4 creative asset uploaded "+
		"to this brief (upload-creative-asset, content_type video/mp4, at most 30 MiB), attached to the "+
		"authored tweet(s) instead of an image, or used as the website card's media. "+
		"It requires an authored tweet (tweetText or variants, never tweetId) and is never combined with "+
		"imageAssetId. "+
		"Before anything billable exists the video is uploaded through X's chunked media upload (initialize "+
		"with media_category amplify_video and media_type video/mp4, one append per 4 MiB segment, finalize, "+
		"then the STATUS command while X reports processing, at most 6 checks of at most 5 seconds each) and "+
		"added to the ad account's Media Library under a name derived from its SHA-256, which a later create "+
		"of the same bytes finds and reuses instead of uploading again; its media_key is then sent as "+
		"media_keys on every authored tweet. "+
		"A video that cannot be uploaded, is rejected during processing, or does not finish processing within "+
		"that bound fails the job with nothing created. "+
		"A create with a videoAssetId may name at most 30 targeting criteria in total (the upload and "+
		"processing share the dispatch budget). "+
		"An asset that does not exist for this brief, is over 30 MiB or is not video/mp4 fails the job before "+
		"any X request. "+
		"OFF unless TWITTER_VIDEO_ENABLED is exactly \"true\"; a videoAssetId while off, a malformed id, one "+
		"beside imageAssetId or tweetId or without tweetText or variants, more than 30 criteria, or a "+
		"non-string (null reads as absent) is refused with 400 \"invalid campaign config: twitterConfig...\" "+
		"before any job exists. "+
		"Not role-gated. "+
		"X CUSTOM AUDIENCES (#564): twitterConfig takes `customAudienceIds` and `excludedCustomAudienceIds`, "+
		"arrays of X custom audience ids (list-twitter-ads-custom-audiences offers them) to target and to "+
		"exclude, sent as CUSTOM_AUDIENCE targeting criteria on the new line item with operator EQ and NE. "+
		"Each id is 1-32 letters or digits, sent exactly as given; at most 60 per list; no id twice and none "+
		"in both lists. geoTargets, languages, keywords, interestIds, conversationTopics, platforms, devices, "+
		"ageBucket, gender, followerLookalikeUserIds, customAudienceIds and excludedCustomAudienceIds "+
		"together may name at most 60 criteria per create, since each is a separate X write paced at one per "+
		"second inside the two-minute dispatch budget; more is refused with the same 400. "+
		"Before anything is created every id is read with GET accounts/:account_id/custom_audiences and must "+
		"be live and targetable; a missing, deleted or non-targetable audience fails the job with nothing "+
		"created. "+
		"The exclusions are posted first of all the criteria and the inclusions last, after the line item and "+
		"before the promoted tweet; a criterion failure stops the create as for X TARGETING. "+
		"Off unless TWITTER_CUSTOM_AUDIENCES_ENABLED is \"true\" (built from X's published reference, not yet "+
		"exercised live), and only for global_marketing_ops (see create-campaigns). "+
		"MICROSOFT AD COPY (#563): microsoftConfig takes `headlines` (3-15), `descriptions` (2-4), `path1` "+
		"and `path2`, sent on the responsive search ad instead of the copy auto-composed from the event name. "+
		"Each headline is at most 30 characters and each description at most 90 (15 and 45 when it contains a "+
		"double-width character such as CJK or emoji); every entry must contain a letter or digit and no "+
		"control character, and case-insensitive repeats are refused. "+
		"A path is one segment of at most 15 characters (7 with a double-width character), without '/', and "+
		"path2 requires path1; the registration URL's host plus /path1/path2 must fit 67 characters (33 with "+
		"a double-width character), checked at dispatch before anything is created. "+
		"Either list may be omitted, and that side is auto-composed. "+
		"An ad reused on a retry keeps its existing copy. "+
		"All four are OFF unless MICROSOFT_AD_COPY_ENABLED is exactly \"true\" on the deployment. "+
		"A wrong JSON type (null reads as absent), a rule breach, or any of them while the flag is off, is "+
		"refused with 400 \"invalid campaign config: microsoftConfig.<field>: ...\" before any job exists. "+
		"MICROSOFT SITELINKS AND CALLOUTS (#563): microsoftConfig takes `sitelinks` ([{text, description1?, "+
		"description2?, finalUrl}], 1-20) and `callouts` (strings, 2-20), created after the campaign is "+
		"confirmed as SitelinkAdExtension and CalloutAdExtension entries (AddAdExtensions) and associated "+
		"with it (SetAdExtensionsAssociations, Campaign level), one extension per call. "+
		"A sitelink's text is required, at most 25 characters when a description is set and 35 otherwise; "+
		"description1 and description2 are set together or not at all, at most 35 each; finalUrl is an "+
		"absolute http or https URL of at most 2,048 characters with no user credentials, sent as given. "+
		"A callout is 1-25 characters. "+
		"Text holding any double-width character (CJK, emoji) is held to Microsoft's reduced limits: sitelink "+
		"text 11 with a description and 15 without, a description 15, a callout 12. "+
		"Values are trimmed; a control character, or a repeated sitelink text or callout (case-insensitive), "+
		"is refused. "+
		"A campaign that already has an extension of a type (a retry that reused it) gets none of that type "+
		"added; if it is left with fewer than 2 callouts, which Microsoft never serves, it is marked "+
		"created_degraded. "+
		"An extension that is not, or may not be, attached marks the campaign created_degraded with a step "+
		"saying which; it never fails the job. "+
		"Both are OFF unless MICROSOFT_AD_EXTENSIONS_ENABLED is exactly \"true\" on the deployment. "+
		"A rule breach, a wrong JSON type (null reads as absent), or either list while the flag is off, is "+
		"refused with 400 \"invalid campaign config: microsoftConfig.<field>: ...\" before any job exists. "+
		"MICROSOFT NEGATIVE KEYWORDS (#563): microsoftConfig takes `negativeKeywords`, [{\"text\": string, "+
		"\"matchType\": "+
		"\"Exact\" | \"Phrase\"}], attached as CAMPAIGN-level negatives (AddNegativeKeywordsToEntities, "+
		"EntityType Campaign) right after the campaign is created, under the rules of add-negative-keywords: "+
		"1-60 entries, match type Exact or Phrase in any casing (Broad is refused), text "+
		"whitespace-collapsed, at most 100 characters, letters, digits, spaces and & ' - . only with no two "+
		"punctuation characters adjacent, and no (text, match type) pair twice. "+
		"Each keyword's outcome (APPLIED, ALREADY_PRESENT, FAILED or UNCONFIRMED) is recorded in the campaign "+
		"result as negativeKeywords; a FAILED or UNCONFIRMED keyword, or a failed call, leaves the campaign "+
		"created_degraded with a step naming it and never fails the job. "+
		"Repeating the create does not re-attach them, because a created or created_degraded campaign is "+
		"returned without another dispatch: fix a shortfall with add-negative-keywords. "+
		"Only a dispatch that reuses an existing campaign by name (one whose earlier attempt was never "+
		"confirmed) re-sends the list, and gets ALREADY_PRESENT for the ones already there. "+
		"OFF unless MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED is exactly \"true\" on the deployment. "+
		"A rule breach, a value that is not an array of {text, matchType} objects (null reads as absent), or "+
		"a non-empty list while the flag is off, is refused with 400 \"invalid campaign config: "+
		"microsoftConfig.negativeKeywords: ...\" before any job exists. "+
		"MICROSOFT REMARKETING LISTS (#563): microsoftConfig takes `audienceIds` (remarketing lists to "+
		"observe) and `excludedAudienceIds` (lists to exclude, such as registrants), decimal Microsoft "+
		"audience ids, at most 50 per list, no repeat and none in both lists, plus `audienceBidAdjustment`, a "+
		"whole percent from -90 to 900 on every observed list (omitted means 0, observe only; only with "+
		"audienceIds). "+
		"Before anything is created one GetAudiencesByIds call must return every id as a RemarketingList, or "+
		"the job fails with nothing created; "+
		"Microsoft's system lists (All Visitors, All Converters, Smart lists) are not returned by it and "+
		"cannot be used. "+
		"After the keywords they are attached to the confirmed ad group: exclusions as "+
		"NegativeAdGroupCriterion first, then observed lists as BiddableAdGroupCriterion with the "+
		"BidMultiplier; no TargetSetting is sent, so the ad group stays bid only for audiences. "+
		"Each outcome (APPLIED, ALREADY_PRESENT when Microsoft reports the list already on the ad group, "+
		"FAILED, UNCONFIRMED) is recorded as audiences in the result; on an ad group reused from an earlier "+
		"attempt no list is sent, since its status and audience setting are not read; anything but APPLIED or "+
		"ALREADY_PRESENT leaves the campaign created_degraded with a step and never fails the job. "+
		"OFF unless MICROSOFT_AUDIENCES_ENABLED is exactly \"true\", and only for global_marketing_ops (see "+
		"create-campaigns). "+
		"A wrong JSON type (null reads as absent), a rule breach, or any of the three while the flag is off "+
		"is refused with 400 \"invalid campaign config: microsoftConfig.<field>: ...\" before any job exists. "+
		"MICROSOFT EXCLUSIONS, RADIUS AND LANGUAGES (#563): microsoftConfig takes `excludedGeoTargets` (ISO "+
		"3166-1 alpha-2 countries under the geoTargets rules, at most 30, none also in geoTargets), "+
		"`proximityTargets` ([{latitude -85..85, longitude -180..180, radius a whole number 1-500 Miles or "+
		"1-800 Kilometers, unit Miles | Kilometers, name? at most 50 characters}], at most 10) and "+
		"`languages` (1-10 Search Campaign.Languages values such as English, Japanese, Spanish or "+
		"TraditionalChinese, matched ignoring case, or All alone). "+
		"The excluded codes are resolved to LocationIds before anything is created; the exclusions "+
		"(NegativeCampaignCriterion) and then the radii (BiddableCampaignCriterion with RadiusCriterion) are "+
		"attached right after the positive geoTargets and before the ad group, and a failed, partial or "+
		"unconfirmed attach stops the create there with the PAUSED campaign reported and retained. languages "+
		"is set as the new campaign's Languages and the ad group is then created with no Language, since an "+
		"ad group language overrides the campaign's; omitted, the ad group stays English. "+
		"All three apply only to a campaign this run creates: a create that finds its campaign by name stops "+
		"before the ad group. "+
		"OFF unless MICROSOFT_CREATE_TARGETING_ENABLED is exactly \"true\". "+
		"A wrong JSON type (null reads as absent) or a rule breach is refused with 400 "+
		"\"invalid campaign config: microsoftConfig.<field>: ...\" before any job exists; any of them while "+
		"the flag is off is refused with 400 \"invalid campaign config: microsoftConfig: <fields> disabled on "+
		"this deployment ...\". "+
		"Not role-gated. "+
		"MICROSOFT SEARCH NETWORK (#563): microsoftConfig takes `searchPartners`, a boolean sent as the new "+
		"ad group's Network: true is OwnedAndOperatedAndSyndicatedSearch, false OwnedAndOperatedOnly; "+
		"omitted sends no Network (Microsoft's default, partners included), and a reused ad group keeps its "+
		"own. "+
		"OFF unless MICROSOFT_SEARCH_NETWORK_ENABLED is exactly \"true\"; while it is off the field (false "+
		"included) is refused with 400 \"invalid campaign config: microsoftConfig: searchPartners disabled "+
		"on this deployment ...\", and a non-boolean (null reads as absent) with 400 \"invalid campaign "+
		"config: microsoftConfig.searchPartners: ...\", before any job exists. "+
		"MICROSOFT AD SCHEDULE (#563): microsoftConfig takes `adSchedules`, [{day, startHour, endHour, "+
		"bidAdjustment?}]: day Monday..Sunday (any casing), whole hours startHour 0-23 and endHour 1-24 "+
		"after it, bidAdjustment a whole percent -90..900 (omitted means 0); windows on a day may touch but "+
		"not overlap, at most 7 per day and 49 in all. "+
		"The hours are read in the Microsoft Advertising ACCOUNT's time zone, not the campaign's timeZone, "+
		"and are sent untranslated; once any window exists the ads serve only inside the windows. "+
		"They are attached to the campaign before the ad group, fail-closed: a failed, partial or "+
		"unconfirmed attach stops the create with the PAUSED campaign reported and retained. "+
		"OFF unless MICROSOFT_AD_SCHEDULE_ENABLED is exactly \"true\"; while it is off the list is refused "+
		"with 400 \"invalid campaign config: microsoftConfig: adSchedules disabled on this deployment "+
		"...\", and a wrong JSON type (null reads as absent), an explicit null bidAdjustment or a rule "+
		"breach with 400 \"invalid campaign config: microsoftConfig.adSchedules: ...\", before any job "+
		"exists. "+
		"MICROSOFT BID ADJUSTMENTS (#563): microsoftConfig takes `deviceBidAdjustments` (Computers, "+
		"Smartphones, Tablets; -100..900, where -100 stops serving on the device), `ageBidAdjustments` "+
		"(EighteenToTwentyFour, TwentyFiveToThirtyFour, ThirtyFiveToFortyNine, FiftyToSixtyFour, "+
		"SixtyFiveAndAbove) and `genderBidAdjustments` (Male, Female), age and gender -90..900, each an "+
		"object of segment name (any casing, each once) to a whole percent. "+
		"They are set on the campaign after the ad schedule and before the ad group, under the same "+
		"fail-closed rule; any device adjustment sends all three devices, an unrequested one at 0. "+
		"OFF unless MICROSOFT_BID_ADJUSTMENTS_ENABLED is exactly \"true\"; a value that is not an object of "+
		"numbers (a null field reads as absent; a null segment value is refused), an unknown or repeated "+
		"segment, or an out-of-range or fractional percent is refused with 400 \"invalid campaign config: "+
		"microsoftConfig.<field>: ...\", and any of the three while the flag is off with 400 \"invalid "+
		"campaign config: microsoftConfig: <fields> disabled on this deployment ...\" (<fields> the ones "+
		"sent, comma-separated), before any job exists. "+
		"MICROSOFT SHARED NEGATIVE KEYWORD LISTS (#563): microsoftConfig takes "+
		"`sharedNegativeKeywordListIds`, at most 20 ids of EXISTING account-level negative keyword lists, "+
		"each the canonical decimal spelling of a positive int64, no repeat. "+
		"One read before anything is created must hold every id as a negative keyword list, or the job "+
		"fails with nothing created; they are then associated with the confirmed campaign, and a list not "+
		"APPLIED leaves it created_degraded with a step. "+
		"OFF unless MICROSOFT_SHARED_NEGATIVE_LISTS_ENABLED is exactly \"true\", and only for "+
		"global_marketing_ops (see create-campaigns); a wrong JSON type (null reads as absent), a bad, "+
		"repeated or over-cap id, or the list while the flag is off is refused with 400 \"invalid campaign "+
		"config: microsoftConfig.sharedNegativeKeywordListIds: ...\" before any job exists. "+
		"MICROSOFT STRUCTURED SNIPPETS (#563): microsoftConfig takes `structuredSnippets`, at most 10 "+
		"{header, values}: header one of Microsoft's English headers (Amenities, Brands, Courses, Degree "+
		"programs, Destinations, Featured hotels, Insurance coverage, Models, Neighborhoods, Service "+
		"catalog, Shows, Styles, Types), matched ignoring case and each used once; values 3-10 entries, "+
		"each trimmed, 1-25 characters (12 with a double-width character), no control character and no "+
		"case-insensitive repeat. "+
		"They are created as extensions of the confirmed campaign; a campaign that already has a snippet (a "+
		"retry) gets none added, and a snippet that is not, or may not be, attached leaves it "+
		"created_degraded with a step. "+
		"OFF unless MICROSOFT_STRUCTURED_SNIPPETS_ENABLED is exactly \"true\"; a wrong JSON type (null reads "+
		"as absent), a rule breach, or the list while the flag is off is refused with 400 \"invalid "+
		"campaign config: microsoftConfig.structuredSnippets: ...\" before any job exists. "+
		"Not role-gated. "+
		"MICROSOFT LOGO EXTENSION (#563): microsoftConfig takes `logoAssetId` (the UUID of a stored creative "+
		"asset of this brief) and `logoBusinessName` (trimmed, 1-25 characters, no control or format "+
		"character), set together. "+
		"Before anything is created the asset must load as a square PNG or JPEG, 128-2048 pixels a side and "+
		"at most 76,800 bytes, or the job fails with nothing created. "+
		"Microsoft allows one logo per campaign, so a campaign that already has one gets none added; a logo "+
		"that is not, or may not be, attached leaves the campaign created_degraded with a step. "+
		"OFF unless MICROSOFT_LOGO_EXTENSION_ENABLED is exactly \"true\"; a non-string (null reads as "+
		"absent), an id that is not a UUID, one field without the other, a bad business name, or either "+
		"field while the flag is off is refused with 400 \"invalid campaign config: "+
		"microsoftConfig.<field>: ...\" before any job exists. "+
		"Not role-gated. "+
		"MICROSOFT CONVERSION GOALS (#563): microsoftConfig takes `conversionGoalIds`, at most 20 ids of "+
		"EXISTING conversion goals on the account (list-microsoft-ads-conversion-goals offers them), each "+
		"the canonical decimal spelling of a positive int64, no repeat. "+
		"One read before anything is created must return every id as Active, or the job fails with nothing "+
		"created; they are set as the new campaign's GoalIds, and a campaign found by name keeps its own. "+
		"microsoftConfig.bidding also takes {\"strategy\": \"maxConversions\"} and {\"strategy\": "+
		"\"targetCpa\", \"targetCpa\": number} (greater than zero, at most 1,000,000, at most two decimals, "+
		"in the account currency), sent as the campaign's MaxConversionsBiddingScheme; each needs "+
		"conversionGoalIds, refuses bidAmount and cpcBid, and is recorded as automatic, so "+
		"update-campaign-bid answers 409. "+
		"OFF unless MICROSOFT_CONVERSION_GOALS_ENABLED is exactly \"true\", and conversionGoalIds only for "+
		"global_marketing_ops (see create-campaigns); a wrong JSON type (null reads as absent for "+
		"conversionGoalIds and is refused for targetCpa), a rule breach, or any of it while the flag is off "+
		"is refused with 400 \"invalid campaign config: microsoftConfig.conversionGoalIds: ...\" or "+
		"\"invalid campaign config: microsoftConfig.bidding: ...\" before any job exists. "+
		"MICROSOFT AD GROUPS (#563): microsoftConfig takes `adGroups`, up to 5 {nameSuffix, keywords, "+
		"negativeKeywords?, audienceIds?, excludedAudienceIds?, audienceBidAdjustment?, headlines?, "+
		"descriptions?, path1?, path2?}, building that many ad groups instead of the single one, each named "+
		"like it plus \" | <nameSuffix>\" (required, 1-40 characters, unique ignoring case and spacing) and "+
		"needing at least one keyword. "+
		"Each per-group field keeps its single-group twin's rules and flag (negativeKeywords sent at the ad "+
		"group level; a group's audienceIds and excludedAudienceIds also need global_marketing_ops); the "+
		"single-group keywords, copy and list "+
		"fields are refused beside adGroups, and every campaign-level field applies to every group. "+
		"A group's display URL (the brief url's domain plus its path1/path2) must fit 67 characters (33 "+
		"with a double-width character), checked before any job exists. "+
		"Groups are built in order: the first failing fails the create as for the single group; a later one "+
		"leaves the earlier groups and marks the campaign created_degraded with a step naming each group not "+
		"created, and the result records adGroups, one entry per group. "+
		"OFF unless MICROSOFT_AD_GROUPS_ENABLED is exactly \"true\"; a wrong JSON type (null reads as "+
		"absent), a rule breach, or a non-empty adGroups while the flag is off is refused with 400 "+
		"\"invalid campaign config: microsoftConfig.adGroups...\" before any job exists.", func() {
		// config is an OBJECT ENVELOPE keyed by per-platform config name
		// (redditConfig / linkedInConfig / metaConfig / twitterConfig — plus the
		// top-level hsToken sibling), NOT a string. Goa renders an Any without an
		// example as an empty-string example, which a consumer would copy and then
		// hit "cannot unmarshal string into map" after the 202. Publish a deterministic
		// OBJECT example (matching the reddit-ads + meta-ads platforms example above) so
		// the copyable contract is a valid envelope.
		Example(map[string]any{
			"hsToken": "hs-abc123",
			"redditConfig": map[string]any{
				"budgetUsd": 50, "startDate": "2099-08-01", "endDate": "2099-08-31",
				"objective": "traffic", "subreddits": []string{"kubernetes"},
				"postUrl": "t3_abc123", "variants": []map[string]any{{"headline": "Join us"}},
			},
			"metaConfig": map[string]any{
				"budget": 2500, "startDate": "2099-08-01", "endDate": "2099-08-31",
				"objective": "traffic", "geoTargets": []string{"US", "DE"},
				// DE is in the EU, so the DSA disclosures are required; the default placements
				// include Instagram Feed, so the Instagram account id makes the ad publishable.
				"instagramUserId": "17841400000000000",
				"dsaBeneficiary":  "Cloud Native Computing Foundation", "dsaPayor": "The Linux Foundation",
				"variants": []map[string]any{{"primaryText": "Join us at KubeCon", "headline": "KubeCon 2099"}},
			},
		})
	})
	Attribute("new_version", Boolean, "Create ANOTHER campaign on each selected platform instead of retrying. Without it, repeating a create for a platform that already has a completed campaign returns that campaign (idempotent retry). With it, a platform whose latest campaign is complete gets a new campaign alongside it; a platform with none gets its first; a platform whose latest campaign is still in flight or needs reconciliation is reported exactly as a retry would be. The version is tracked by this service and is never a platform label or tag; on platforms whose campaigns need distinct names it appears only in the name of a second or later campaign: a `-<n>` suffix on microsoft-ads and google-ads, a `#<n>` token in the targeting segment on reddit-ads, meta-ads, linkedin-ads and twitter-ads (where it also keeps LinkedIn's and X's reuse-by-name lookup from finding the first campaign). Supported on microsoft-ads, google-ads, reddit-ads, meta-ads, linkedin-ads and twitter-ads; any other platform in the request (hubspot) is refused with 400. On google-ads the slot is the dispatched channel (Search, Demand Gen, Performance Max, Video or Display), so another campaign is another campaign of that channel. Two concurrent requests that both find the same complete campaign create one new campaign between them, not two: the second is reported as a reuse of (or skipped behind) the first. REQUIRES expected_slot_versions for every selected platform (400 without it), which also makes a SEQUENTIAL repeat — a double click, a reload, a second tab, a replay after a lost response — return the campaign it already made instead of creating another.", func() {
		Default(false)
		Example(false)
	})
	// Multi-campaign per event (cs-1): the labels a newly claimed campaign carries, and the
	// compare-and-set that keeps a deliberate second campaign from being created twice.
	Attribute("funnel_stage", String, "The funnel stage the campaign(s) this request creates serve: `top`, `mid` or `lower`. Applies to every selected platform. Recorded on a campaign ONLY when this request creates it: a platform whose campaign already exists (a retry, or a new_version request with a stale expected_slot_versions) returns that campaign with the stage it was created with, never relabelled. Optional; omitted, the campaign is unlabelled. Supported on microsoft-ads, google-ads, reddit-ads, meta-ads, linkedin-ads and twitter-ads (400 if any other platform is selected), because a label must be part of the platform's campaign name before it is stored there. A Microsoft Advertising campaign carries the stage (ToFU, MoFU or BoFU) in its upstream name; a Google Ads campaign carries the stage and the tactic in its budget and campaign names (and, on Search, its ad group name); a Reddit, Meta, LinkedIn or X campaign keeps its 8-segment name, with the stage in the funnel segment and the tactic in the targeting segment (`Intent retargeting` on Reddit and Meta; on LinkedIn and X the segment is `Retargeting` for the retargeting tactic and `Prospecting <tactic>` otherwise, #587). An unlabelled campaign keeps the names it has always had, except on LinkedIn, whose region segment changed for every new campaign in #587.", func() {
		Enum("top", "mid", "lower")
		Example("top")
	})
	Attribute("tactic", String, "How the campaign(s) this request creates pursue their stage, from a controlled list (free text is refused because the label can reach campaign names). Same scope, platform support and immutability as funnel_stage. Optional.", func() {
		Enum("prospecting", "retargeting", "lookalike", "keyword", "competitor", "content-promotion")
		Example("retargeting")
	})
	Attribute("expected_slot_versions", MapOf(String, Int), "REQUIRED when new_version is true (400 without it), and refused without new_version: for EVERY selected platform, the slot_version of the latest live campaign the caller saw in the slot this request dispatches to for this brief — on google-ads the campaigns of the same googleAdsConfig.channel (Search is variant default), not the platform's highest version, which would read as stale; elsewhere the platform's campaigns — taken from list-brief-campaigns or a previous job's platform result, or 0 when it saw none. A compare-and-set: a platform gets another campaign only while its latest live campaign is still the one the caller saw. Otherwise its latest campaign is returned with reused=true and nothing is created — which is what makes a double click, a reload, a second tab or a late replay of the same request create exactly one campaign. One residual: if the campaign the first request created is DELETED before the replay arrives, the replay's expectation matches again and it creates another. Keys must be the selected platforms (the slot is the platform's dispatched channel), values 0 or more.", func() {
		Example(map[string]int{"microsoft-ads": 1})
	})
	// A WHOLE-INPUT example, because the attribute examples above do not combine into a request
	// the service accepts (expected_slot_versions without new_version, labels on platforms that
	// cannot carry them). This is the deliberate, labelled second campaign the multi-campaign
	// fields exist for: another Microsoft campaign beside slot 1, mid-funnel, by keyword.
	Example(map[string]any{
		"platforms":              []string{"microsoft-ads"},
		"config":                 map[string]any{"microsoftConfig": map[string]any{"budget": 50}},
		"new_version":            true,
		"expected_slot_versions": map[string]int{"microsoft-ads": 1},
		"funnel_stage":           "mid",
		"tactic":                 "keyword",
	})
	Required("platforms")
})

// JobCreateResponse is returned immediately from POST .../campaigns.
var JobCreateResponse = Type("job-create-response", func() {
	Attribute("job_id", String, "Poll GET /projects/{projectId}/jobs/{jobId}")
	Attribute("status", String, "Initial status (always 'queued' on create)", func() {
		Enum("queued")
	})
	Attribute("platforms", ArrayOf(String), "Platforms this job will create on")
	Required("job_id", "status", "platforms")
})

// SendWorkflowInput asks for ONE HubSpot workflow that sends an already-staged series.
//
// It carries brief ids rather than HubSpot email ids: which draft a brief produced is this
// service's own record (the campaign row's platform id), and a client that had to look that
// up could pair a brief with somebody else's email.
var SendWorkflowInput = Type("send-workflow-input", func() {
	Attribute("source_workflow_url", String, "The HubSpot workflow to copy: its steps, sending windows, blocked dates and suppression lists are kept, while its emails, dates and enrollment are replaced. Its editor URL, or its bare numeric id. OPTIONAL: omitted, the deployment's configured survey-sequence workflow is used, which is the ordinary case. It is only ever READ.", func() {
		MinLength(1)
		MaxLength(500)
		Example("https://app.hubspot.com/workflows/8112310/platform/flow/1841232183/edit")
	})
	Attribute("name", String, "Name for the new workflow", func() {
		MinLength(1)
		MaxLength(200)
		Example("2026 Cloud Native Annual Survey - Workflow")
	})
	Attribute("brief_ids", ArrayOf(String), "The briefs whose staged drafts this workflow sends, in SEND ORDER. One per send step in the source workflow.", func() {
		// Two, not one: a single email needs no workflow -- it is staged, scheduled and sent
		// on its own -- so a one-brief request is asking for machinery that would only add a
		// place for the send to go wrong.
		MinLength(2)
		MaxLength(10)
	})
	Attribute("send_dates", ArrayOf(String, func() {
		Pattern(`^\d{4}-\d{2}-\d{2}$`)
		Example("2026-11-09")
	}), "Calendar dates (YYYY-MM-DD), one per wait-until-date step of the source workflow, in the order a contact meets them. Each must be after today (UTC) and after the one before it. Required whenever the source workflow has dated steps: the source's own dates belong to another campaign. Each step's time of day is always the source's.", func() {
		MaxLength(10)
		Example([]string{"2026-10-09", "2026-10-19", "2026-10-23"})
	})
	// source_workflow_url is NOT required: a survey series is normally built from the
	// deployment's configured workflow, and making an operator find that URL in HubSpot to do
	// the ordinary thing would be a step with no decision in it.
	Required("name", "brief_ids")
})

// SendWorkflowResult is the created workflow, for the human who has to review and enable it.
var SendWorkflowResult = Type("send-workflow-result", func() {
	Attribute("flow_id", String, "HubSpot's id for the new workflow")
	Attribute("name", String, "Name HubSpot recorded")
	Attribute("edit_url", String, "Where to review and enable it")
	Attribute("source_flow_id", String, "The workflow it was copied from")
	Attribute("source_flow_name", String, "That workflow's name")
	Attribute("is_enabled", Boolean, "Always false on create: the workflow sends nothing until a human enables it in HubSpot", func() {
		Example(false)
	})
	Attribute("send_email_steps", Int, "How many send steps were pointed at this campaign's drafts")
	Attribute("dated_steps", Int, "How many wait-until-date steps had their date replaced")
	Attribute("enrollment_list_ids", ArrayOf(String), "The HubSpot lists the new workflow enrolls: the series' shared audience (its master list, or every list it was attached from). A contact in any of them is enrolled. The source workflow's own enrollment is always replaced.")
	Attribute("suppression_list_ids", ArrayOf(String), "The new workflow's whole suppression set: the source workflow's own suppression lists plus the audience's.")
	Required("flow_id", "name", "edit_url", "source_flow_id", "is_enabled", "send_email_steps", "dated_steps", "enrollment_list_ids", "suppression_list_ids")
})

// PlatformResult is one platform's outcome within a terminal job result. It
// mirrors exactly what the orchestrator emits so the OpenAPI can describe the
// result array instead of an opaque Any.
// ReconcileIdentifier is one identifying field of what a dispatch created, carried on a
// PlatformResult when its claim was lost and the campaign row that would have recorded it was
// never written. Only identifiers (ids, names, urns) are carried — never platform text or URLs.
var ReconcileIdentifier = Type("reconcile-identifier", func() {
	Attribute("key", String, "Field name in the platform's result, e.g. campaignGroupId, creativeAssetIds, imageUrns; a dotted path for one found in a nested object or list, e.g. abTestVariant.id, adGroups[0].adIds")
	Attribute("values", ArrayOf(String), "The identifier(s): one element for a single id or name, several for a list such as creativeAssetIds. Absent when entries is set.")
	Attribute("entries", MapOf(String, String), "For a keyed identifier map such as LinkedIn imageUrns (stored asset id to image urn). Absent when values is set.")
	Attribute("truncated", Boolean, "True when a value was longer than the 1024-character cap and was cut")
	Required("key")
})

var PlatformResult = Type("platform-result", func() {
	Attribute("platform", String, "Platform this result is for")
	Attribute("ok", Boolean, "Whether the campaign was created (or reused) successfully")
	Attribute("campaign_id", String, "Upstream platform campaign id. Present when ok; also set on a failure whenever the upstream campaign is known to exist — a later setup step failed after the campaign was created (e.g. a Google Ads `campaign_created_setup_incomplete`), or recording it failed — so the operator can find the campaign to verify or clean up. Absent when the failure created no campaign or its id was never captured.")
	Attribute("error", String, "Failure reason (present when not ok). For a failed campaign dispatch it says WHY without quoting the platform: a refusal this service raised before anything was sent is given verbatim (e.g. a missing Reddit conversion pixel, or a budget under the platform minimum), with any caller value it names quoted, truncated, or withheld when it looks like a URL; anything else is a fixed sentence per class, naming at most a connection reason token or the HTTP status the platform answered — no connection, connection unusable, credentials undecryptable, token refresh failed, refused or not answered by the platform before anything was created (HTTP status only), or could not be confirmed (something may have been created; verify before retrying). An unclassified failure reads \"platform campaign creation failed\". Never contains a platform response body, URL, query or token. A Google Ads dispatch failure the dispatcher could classify replaces the could-not-be-confirmed sentence with one naming what is in the ad account: a budget of the name this service composes already exists and nothing new was created, a campaign of that name already exists, a budget was created or reused and the campaign was then refused or left unconfirmed, or the campaign was created and its setup could not be confirmed. Each is a fixed sentence chosen by a service-authored token and never built from it, so it too carries no platform text. No other provider is classified beyond the classes above.")
	Attribute("hubspot_url", String, "Deep link to this campaign's email in the HubSpot editor. Present only for the email (HubSpot) channel, and only once the portal that created it is known.")
	Attribute("warnings", ArrayOf(String), "Warnings about a successful create, in operator-readable sentences. For the email channel this reports a requested hero image that could not be added; the draft exists, and its banner needs checking in the HubSpot editor (it may have none, or still carry the template's). For google-ads it reports a `display` or `demand-gen` campaign created with no location or proximity targeting (it cannot be resumed here, #812), and a `display` campaign bidding toward conversions with no conversion action, so it bids toward the shared ad account's own conversion goals (#813).", func() { MaxLength(10) })
	Attribute("reconcile", ArrayOf(ReconcileIdentifier), "Present only when this dispatch's claim was lost before its result was recorded: the identifiers of what it created upstream (ids, names, urns, image hashes, X media keys — never state, platform text, URLs or other key-like fields), which this service no longer tracks, sorted by key. The only handle on an id-less partial (no campaign_id).")
	Attribute("reconcile_truncated", Boolean, "True when the result held more identifiers than one job result may carry, so reconcile is incomplete: top-level identifiers are always kept, and only the most deeply nested or latest entries are cut")
	// Which of the brief's campaigns this result is about, now that one platform can hold
	// several. All OPTIONAL: absent on a failure that reached no campaign row, and on a job
	// recorded before these fields existed.
	Attribute("campaign_row_id", String, "This service's campaign UUID (the id get-campaign and list-brief-campaigns use), as opposed to campaign_id, the platform's. Present whenever the result names a campaign row: a create or a reuse.")
	Attribute("slot_version", Int, "Which campaign on this platform and channel the result is: 1 for the first, 2 for the next created with new_version, and so on. Present with campaign_row_id.", func() {
		Minimum(1)
		Example(2)
	})
	Attribute("variant", String, "The platform's campaign type (the Google channel: search, demand-gen, performance-max, video, display); `default` on every other platform. Present with campaign_row_id.")
	Attribute("funnel_stage", String, "The funnel stage the campaign was CREATED with — the stored label, not this request's. Absent on an unlabelled campaign.", func() {
		Enum("top", "mid", "lower")
	})
	Attribute("tactic", String, "The tactic the campaign was CREATED with — the stored label, not this request's. Absent on an unlabelled campaign.", func() {
		Enum("prospecting", "retargeting", "lookalike", "keyword", "competitor", "content-promotion")
	})
	Attribute("reused", Boolean, "true when this request did NOT create the campaign and is returning an existing one: an idempotent retry, a new_version request whose expected_slot_versions was stale (someone — usually this same caller — already created the next campaign), or (linkedin-ads, #722) a campaign of the composed name LinkedIn already held in the campaign group, an earlier attempt's or a hand-made one, which this request found and kept instead of creating one. Absent when the campaign was created by this request.")
	Attribute("reused_campaign", ReusedCampaign, "Present only with reused, and always when the campaign's dispatch found it on the platform by name rather than creating it (today linkedin-ads, #722), as an empty object when the platform reported none of its fields: what the platform reported about that campaign when it was found, returned again on every later reuse of it. It keeps its own bid, budget, schedule, targeting and delivery settings, which are set only when a campaign is created; the create still associated the requested conversions and added its creatives to it.")
	Required("platform", "ok")
})

// ReusedCampaign describes a campaign a create found on the platform by name and kept (#722).
var ReusedCampaign = Type("reused-campaign", func() {
	Attribute("status", String, "The campaign's status on the platform when it was found, lower-cased: on LinkedIn active, paused, draft and so on. Absent when the platform did not report one.", func() {
		Example("paused")
	})
	Attribute("budget_amount", Float64, "Its budget when it was found, in WHOLE units of USD (LinkedIn budgets in USD). Absent when the platform reported no budget or one in another currency. Its pacing is budget_type.", func() {
		Example(500)
	})
	Attribute("budget_type", String, "How budget_amount is paced: daily is per day, lifetime is for the whole flight. Present exactly when budget_amount is.", func() {
		Enum("daily", "lifetime")
		Example("lifetime")
	})
	Attribute("created_at", String, "When the platform created the campaign, RFC 3339. Absent when it did not say.", func() {
		Format(FormatDateTime)
		Example("2026-03-02T09:15:00Z")
	})
})

// JobPollResponse is returned from GET .../jobs/{jobId}.
var JobPollResponse = Type("job-poll-response", func() {
	Attribute("job_id", String, "Job UUID")
	Attribute("status", String, "Job status", func() {
		Enum("queued", "running", "succeeded", "partial", "failed")
	})
	Attribute("result", ArrayOf(PlatformResult), "Per-platform results, written once when the job reaches a terminal state")
	Attribute("error", String, "Terminal error, if any")
	Required("job_id", "status")
})

// Campaign is a single platform's campaign under a brief.
var Campaign = Type("campaign", func() {
	Attribute("id", String, "Campaign UUID")
	Attribute("project_id", String, "Owning project")
	Attribute("brief_id", String, "Parent brief")
	Attribute("platform", String, "Channel")
	Attribute("platform_campaign_id", String, "ID returned by the ad platform")
	Attribute("campaign_name", String, "Campaign name")
	Attribute("status", String, "Campaign status")
	Attribute("slot_version", Int, "Which campaign this is among the brief's campaigns on the same platform and channel: 1 for the first, 2 for one created on top of it with new_version, and so on. Unrelated to version.", func() {
		Minimum(1)
		Example(1)
	})
	Attribute("variant", String, "The platform's campaign type this campaign is: the Google channel (search, demand-gen, performance-max, video, display), `default` on every other platform. With platform and slot_version it identifies the campaign among the brief's campaigns.", func() {
		Example("default")
	})
	Attribute("funnel_stage", String, "The funnel stage the campaign was created to serve (top, mid or lower), set when it was created and never changed. ABSENT on a campaign created without one, created before the field existed, or adopted.", func() {
		Enum("top", "mid", "lower")
		Example("top")
	})
	Attribute("tactic", String, "The tactic the campaign was created with, set when it was created and never changed. ABSENT on a campaign created without one, created before the field existed, or adopted.", func() {
		Enum("prospecting", "retargeting", "lookalike", "keyword", "competitor", "content-promotion")
		Example("retargeting")
	})
	Attribute("created_at", String, "When this service recorded the campaign (its claim), RFC 3339.", func() {
		Format(FormatDateTime)
		Example("2026-11-02T18:04:05Z")
	})
	Attribute("bidding_strategy", String, "How the campaign was CREATED to bid, as its dispatch config asked (LFXV2-2665) — normally `bidding.strategy`, except that a Microsoft Advertising create carrying the legacy `microsoftConfig.cpcBid` with no `bidding` object is recorded as `manual` (that bid is a manual starting bid), so this does not always echo an explicit `bidding.strategy`: `automatic` (the default — the platform sets every bid) or `manual` (a manual max cost-per-click bid the update-campaign-bid endpoint can change; a Reddit manual CPM or CPV15 bid, #943, is recorded `manual` with no max_cpc_bid and cannot be changed there). A record of the request, not an observation: an operator may switch the strategy in the ad platform afterwards. ABSENT when not recorded — a campaign created before this field existed, an adopted campaign, or a Google Ads or email campaign — never read as `automatic`.", func() {
		Enum("automatic", "manual")
		Example("manual")
	})
	Attribute("max_cpc_bid", Float64, "The manual max cost-per-click bid this service most recently set, in the currency the provider expects: the ad account's own currency for Microsoft Advertising, Meta, Reddit and X (NOT USD), and for LinkedIn USD on a bid set at create and the campaign's own (ad account's) currency on one set by update-campaign-bid (#821): the starting bid of a campaign created with manual bidding, then whatever update-campaign-bid set. A request the platform confirmed, never an observation — a bid changed in the platform's own UI is not reflected. ABSENT when this service never set one.", func() {
		Example(1.25)
	})
	// Read-only and OPTIONAL, like max_cpc_bid: the budget the row has always recorded (#712), so
	// a caller shown a REUSED campaign can say what it spends without a live platform read.
	Attribute("budget_amount", Float64, "The budget this service most recently set on the campaign, in WHOLE units of the currency the platform budgets in: the ad account's own currency for Google Ads, Meta, Microsoft Advertising and X (NOT USD), and USD for LinkedIn and Reddit. It is the budget the create sent, then whatever update-campaign-budget set. A request, never an observation: a budget changed in the platform's own UI is not reflected (read the campaign's settings for that). ABSENT when none is recorded — an email campaign, an adopted campaign whose budget this service has not set since, a create that sent no budget, or one too large for the column. Its pacing is `budget_type`.", func() {
		Example(75.5)
	})
	Attribute("budget_type", String, "How `budget_amount` is paced: `daily` is per day, `lifetime` is for the whole flight. Present exactly when `budget_amount` is.", func() {
		Enum("daily", "lifetime")
		Example("daily")
	})
	// Read-only and OPTIONAL: present (true) only on a row bound by adopt-campaign. Absent rather
	// than false on every other row, because the marker it is derived from is only as old as its
	// stamp (see model.CampaignAdopted) — absent means "not recorded as adopted".
	Attribute("adopted", Boolean, "Read-only. true when the campaign was ADOPTED (bound to this brief from an existing campaign on the ad platform by adopt-campaign) rather than created by this service. An adopted campaign records none of its serving children, so toggle-campaign-status refuses to resume it (409 with reason=campaign_adopted) and it is resumed in the ad platform's own UI; pausing it is supported. ABSENT on every other campaign — and also on a campaign adopted before this flag existed on any platform but LinkedIn, so absent means \"not recorded as adopted\", not a guarantee that resume will succeed.", func() {
		Example(true)
	})
	Attribute("version", Int64, "Optimistic-concurrency version")
	Attribute("etag", String, "ETag header value (mirrors version)")
	Required("id", "project_id", "brief_id", "platform", "campaign_name", "status", "slot_version", "version")
})

// CampaignMetrics is the live-read performance snapshot for one campaign over one window.
// It is never persisted — a fresh platform read populates it on every request, unlike
// Campaign (which reflects the stored row plus an ETag).
var CampaignMetrics = Type("campaign-metrics", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	// The rest of this type's example is forced into an EMAIL-channel shape (see the
	// comment on `impressions` below), so this example has to be one too: a bare-numeric
	// HubSpot marketing-email id, matching what ReadMetrics actually queries by. It is not
	// a claim about the ad platforms' own id formats.
	Attribute("platform_campaign_id", String, "The id the CHANNEL returned when the campaign was created. On an ad platform that is its campaign id; on the email channel it is the HubSpot marketing-email id of the cloned draft, which is what the metrics read queries by.", func() { Example("104670127234") })
	Attribute("window", String, "The reporting window that was REQUESTED. On the ad platforms it is also the period the counters cover. On the email channel it is not: it selects which emails are in scope by their send date, and the counters are then that email's totals to date — see the email object.", metricsWindowEnum)
	// The counters below are examples of an EMAIL-channel response, not an ad-platform one,
	// and that is forced rather than chosen: `email` is optional but Goa emits every attribute
	// into the generated example, so the example always shows an email response. Given that,
	// the numbers have to obey the mapping the adapter enforces — impressions == email.opens,
	// clicks == email.clicks, cost_micros == 0 — or the contract's own example contradicts the
	// descriptions two lines above it. Goa's fabricated integers satisfied none of the three.
	Attribute("impressions", Int64, "Impressions over the window on an ad platform; opens to date on the email channel", func() { Example(1840) })
	Attribute("clicks", Int64, "Clicks over the window on an ad platform; clicks to date on the email channel", func() { Example(212) })
	Attribute("cost_micros", Int64, "Cost over the window, in micro-units of the platform's native currency (platform-dependent: the ad account's own currency for LinkedIn, named in `currency` (#821; USD before it), USD for Reddit, X's billing unit for Twitter, the ad account's own currency for Google Ads — the same currency conversion_value is reported in — etc.). Always 0 on the email channel, which bills no per-send cost — do not blend that 0 into a cross-channel cost-per-acquisition.", func() { Example(0) })
	Attribute("ctr", Float64, "Clicks/Impressions, 0 when Impressions is 0", func() { Example(0.1152) })
	// The Example(37.0) below is a PER-PROPERTY example only. It deliberately does NOT reach
	// the object-level example, which is pinned explicitly at the bottom of this type and
	// omits `conversions` entirely — see the reasoning there. Left to Goa, the generated
	// object example carried both `conversions` and the mutually exclusive `email` object.
	//
	// OPTIONAL, and deliberately excluded from Required below. Only Google Ads, LinkedIn and
	// Microsoft report a campaign-level conversion count; Meta and X expose conversions only
	// as per-action-type structures with no scalar to read, Reddit's reporting contract is
	// undocumented, and the email channel has no conversion concept at all. On those four the
	// attribute is ABSENT rather than 0, and since #175 it is absent for EVERY status other than
	// `reported` — conversions_status below names which (see model.ConversionsStatus). A 0 in
	// any of those cases would be indistinguishable from a campaign that genuinely converted
	// nobody, which is the same substitution the row `status` field and `pacing.pct` already
	// refuse to make elsewhere in this contract.
	Attribute("conversions", Float64, "Conversions attributed to this campaign over the window. Present ONLY when conversions_status is `reported`, and ABSENT for every other status — read conversions_status to learn why it is absent, never this field's absence. FRACTIONAL: Google Ads and Microsoft both type their conversion metric as a double and credit partial conversions under data-driven, position-based and offline attribution, and Meta's Insights action value (#550) is a decimal string kept as is, so a campaign can genuinely hold 0.4 of a conversion — do not round it to a whole number, and in particular do not treat a value below 1 as zero. A present 0 is a measured zero against real delivery. A consumer must not render an absent value as zero or fold it into a conversion total.", func() { Example(37.0) })
	// #175: what the read established about conversions, named rather than inferred from
	// `conversions` being absent. Absence used to carry two meanings (the channel cannot report
	// a count; the read came back incomplete) and a consumer could not tell a LinkedIn campaign
	// with one incomplete element from Meta. REQUIRED: every row says which case it is.
	Attribute("conversions_status", String, "What this read established about conversions. `reported`: a complete measurement, carried in `conversions` (the ONLY status that carries it). `unavailable`: the channel, or this account on it, reports no campaign-level conversion count — X, Reddit and the email channel never do; Meta does only for a campaign this service created with the conversions objective or as a website leads campaign (the Insights action of its recorded conversion event, #550, or custom conversion, #1139) while META_CONVERSIONS_METRICS_ENABLED is \"true\", and is unavailable otherwise, and when Meta lists no such action for a window with clicks; LinkedIn when no returned analytics element carried externalWebsiteConversions; Microsoft when the ConversionsQualified column is missing or every cell is blank (no Universal Event Tracking). `incomplete`: a conversion-capable channel (LinkedIn, Microsoft) reported the metric for part of the response and omitted it for the rest, so any sum would be a partial count. `no_conversions`: the window had no clicks and no conversion was reported, on any channel (a Google window with no result rows, a Microsoft report of zero-click rows, a LinkedIn window with no activity — each used to be a measured 0). A zero against zero clicks is not a conversion finding, so it carries no total and the no_conversions action item never fires on it (zero_delivery covers a campaign that delivered nothing). It does not claim conversion was impossible: a zero-click window that reports a conversion (LinkedIn counts view-through conversions) is `reported`.", func() {
		Enum("reported", "unavailable", "incomplete", "no_conversions")
		Example("reported")
	})
	// Both OPTIONAL, both excluded from Required, and both omitted from the pinned object
	// example below for the same reason `conversions` is: that example is the EMAIL shape, and
	// the email channel reports neither a conversion value nor a return on ad spend.
	//
	// Their absence is read MORE CONSERVATIVELY than `conversions`'s. There, absent is a
	// statement about the channel. Here it is only a statement about this read: Google Ads is
	// the one channel that reports them today, so a consumer must treat absent as "not
	// measured" and must not infer that another channel could never report them.
	Attribute("conversion_value", Float64, "Present only when conversions_status is `reported`, like conversions itself (#175). Summed monetary value of the conversions above, over the window, in WHOLE units of the ad account's currency — NOT micros, deliberately unlike cost_micros, because the platforms report it as a decimal amount and scaling it would invent precision. The currency is the ad account's and is NOT carried in this response, so a figure rendered with a currency symbol is asserting something this contract does not say. Reported by Google Ads only at present; ABSENT on every other channel, and absent means \"not measured here\", never a measured 0. Use `roas` rather than dividing this by cost_micros — the units differ, and the zero-cost case has one right answer, given below.", func() { Example(4820.5) })
	Attribute("roas", Float64, "Present only when conversions_status is `reported`, like conversions itself (#175). Return on ad spend: conversion_value divided by cost over the same window and in the same currency, so it is DIMENSIONLESS and is the only figure here comparable across accounts in different currencies. Derived upstream so every consumer gets the same answer. ABSENT whenever that division would not be a measurement — no conversion value, no spend in the window, or a reported cost below zero. A campaign that earned value without spending has an UNDEFINED return on ad spend, not an infinite one and not a zero one; rendering absent as 0 would state the opposite of what happened. A RATIO, not a percentage: 2.41 means 2.41 units of value per unit spent (241%), the scale Google's own target ROAS uses. Absence carries no meaning of its own beyond \"not computed\": which of the three cases applies is read from the sibling fields (conversion_value absent; cost_micros 0; cost_micros below 0), so a consumer never has to interpret it, and it says nothing about whether the channel can report a return. A PRESENT 0 is a real measurement: the campaign spent and earned no conversion value.", func() { Example(2.41) })
	// LinkedIn only (#820, #821). All three OPTIONAL and omitted from the pinned EMAIL-shaped
	// object example below, which no LinkedIn response resembles.
	Attribute("currency", String, "The ISO 4217 code cost_micros is denominated in. Set by LinkedIn Ads only (#821), whose cost is the ad account's own currency (costInLocalCurrency) — the currency of its budgets, bids and the account monitor's spend. ABSENT on every other channel, and on LinkedIn when the ad account's currency could not be read; absence says nothing about the currency.", func() {
		Pattern(`^[A-Z]{3}$`)
		Example("USD")
	})
	Attribute("leads", Int64, "Meta Ads (#987, while META_EXTENDED_METRICS_ENABLED is \"true\"): on-Facebook leads over the window (action onsite_conversion.lead_grouped), only for a campaign whose create recorded an instant form (campaigns created before #987 record none); 0 is a measured zero, and it is ABSENT when the campaign had no delivery. LinkedIn Ads (#820), the rest of this description: lead gen form submissions over the window (Ad Analytics oneClickLeads). ABSENT when not measured — every other channel, a LinkedIn window with no activity, or a response that omitted the metric for part of the campaign — never a measured 0.", func() {
		Minimum(0)
		Example(14)
	})
	Attribute("lead_form_opens", Int64, "LinkedIn Ads only (#820): lead gen form opens over the window (Ad Analytics oneClickLeadFormOpens). ABSENT on the same terms as leads.", func() {
		Minimum(0)
		Example(52)
	})
	Attribute("landing_page_views", Int64, "Meta Ads only (#987, while META_EXTENDED_METRICS_ENABLED is \"true\"): landing page views over the window (Insights action landing_page_view). ABSENT when Meta lists none, which also happens when the page has no pixel, and on every other channel — never a measured 0.", func() {
		Minimum(0)
		Example(310)
	})
	Attribute("thruplays", Int64, "Meta Ads only (#1201, while META_EXTENDED_METRICS_ENABLED is \"true\"): ThruPlays over the window (Insights video_thruplay_watched_actions), plays of the video to its end or for at least 15 seconds. ABSENT when Meta lists none, which also happens when the ads have no video, when its list is not a single count, and on every other channel — never a measured 0.", func() {
		Minimum(0)
		Example(1200)
	})
	Attribute("results", Int64, "Meta Ads only (#1204, while META_EXTENDED_METRICS_ENABLED is \"true\"): the results Ads Manager shows for the campaign over the window (Insights results). What counts as a result depends on the campaign's goal: see result_indicator. ABSENT when Meta gives no single count, which happens for a campaign with no results and for one whose ad sets count different things, and on every other channel — never a measured 0.", func() {
		Minimum(0)
		Example(188)
	})
	Attribute("result_indicator", String, "Meta Ads only (#1204): what `results` counts, as Meta names it. Present exactly when results is.", func() {
		MaxLength(200)
		Example("actions:link_click")
	})
	Attribute("cost_per_result_micros", Int64, "Meta Ads only (#1204): the average cost of one of the `results`, as Meta reports it (Insights cost_per_result), in micro-units of the ad account's currency like cost_micros. ABSENT without results, or when Meta reports no cost for them.", func() {
		Minimum(0)
		Example(1250000)
	})
	// Reddit (#868), behind REDDIT_EXTENDED_METRICS_ENABLED. Meta also sets reach and
	// frequency (#987, META_EXTENDED_METRICS_ENABLED). All OPTIONAL and omitted from
	// the pinned EMAIL-shaped object example below, which no Reddit response resembles.
	Attribute("reach", Int64, "Meta Ads (#987, while META_EXTENDED_METRICS_ENABLED is \"true\"): Meta's own estimate for the campaign over the window, ABSENT when it had no delivery. Reddit Ads (#868, while REDDIT_EXTENDED_METRICS_ENABLED is \"true\"): unique users who saw the ad over the window (report field REACH). Unique users do not add up across report rows, so it is present only when Reddit's report was a single row for the campaign over the window. ABSENT otherwise, when Reddit sent null, and on every other channel — never a measured 0.", func() {
		Minimum(0)
		Example(41000)
	})
	Attribute("frequency", Float64, "Meta Ads (#987, while META_EXTENDED_METRICS_ENABLED is \"true\"): Meta's own estimate for the campaign over the window, ABSENT when it had no delivery. Reddit Ads (#868), on the same terms as reach: Reddit's average number of times each user saw the ad over the window (report field FREQUENCY), as Reddit reports it — never derived from impressions and reach. ABSENT whenever reach would be, and when Reddit's value is not a non-negative number.", func() {
		Minimum(0)
		Example(2.5)
	})
	Attribute("engaged_clicks", Int64, "Reddit Ads only (#868, while REDDIT_EXTENDED_METRICS_ENABLED is \"true\"): engaged clicks, such as RSVPs, over the window (report field ENGAGED_CLICK), summed over the report rows. ABSENT when any row omitted the value or sent null, and on every other channel — never a measured 0.", func() {
		Minimum(0)
		Example(120)
	})
	Attribute("video_started", Int64, "Reddit Ads only (#868): times the ad was served and the video began playing (VIDEO_STARTED). ABSENT on the same terms as engaged_clicks.", func() {
		Minimum(0)
		Example(4000)
	})
	Attribute("video_watched_3_seconds", Int64, "Reddit Ads only (#868): times at least 3 seconds of the video were played (VIDEO_WATCHED_3_SECONDS). ABSENT on the same terms as engaged_clicks.", func() {
		Minimum(0)
		Example(3100)
	})
	Attribute("video_watched_25_percent", Int64, "Reddit Ads only (#868): times at least 25% of the video was played (VIDEO_WATCHED_25_PERCENT). ABSENT on the same terms as engaged_clicks.", func() {
		Minimum(0)
		Example(2500)
	})
	Attribute("video_watched_50_percent", Int64, "Reddit Ads only (#868): times at least 50% of the video was played (VIDEO_WATCHED_50_PERCENT). ABSENT on the same terms as engaged_clicks.", func() {
		Minimum(0)
		Example(2200)
	})
	Attribute("video_watched_75_percent", Int64, "Reddit Ads only (#868): times at least 75% of the video was played (VIDEO_WATCHED_75_PERCENT). ABSENT on the same terms as engaged_clicks.", func() {
		Minimum(0)
		Example(1500)
	})
	Attribute("video_watched_100_percent", Int64, "Reddit Ads only (#868): times the whole video was watched (VIDEO_WATCHED_100_PERCENT). ABSENT on the same terms as engaged_clicks.", func() {
		Minimum(0)
		Example(500)
	})
	Attribute("email", EmailMetrics, "Email-channel counters. Present only for the email channel (HubSpot); absent for every ad platform.")
	Required("campaign_id", "platform_campaign_id", "window", "impressions", "clicks", "cost_micros", "ctr", "conversions_status")
	// An EXPLICIT object example, because the attribute-level examples above cannot produce a
	// coherent one on their own. Goa emits EVERY attribute into a generated object example,
	// including the two that are mutually exclusive: `email` is present only on the email
	// channel, and the email channel is one of the channels that never reports `conversions`.
	// The generated example therefore advertised `conversions: 37` alongside `email{}` — a
	// response no adapter in this service can produce, contradicting the `conversions`
	// description directly above it. Dropping the attribute-level Example does not fix it
	// either: Goa then fabricates a random double (e.g. 0.2109820735060166), which is a
	// worse claim than a wrong one.
	//
	// This example is the EMAIL shape, matching the attribute examples above (which are
	// themselves forced into an email shape — impressions == opens, clicks == clicks,
	// cost_micros == 0), and it therefore OMITS `conversions` entirely. That omission is the
	// contract's own statement: absent, not zero, is what an email response carries. The
	// attribute-level Example(37.0) is retained because it documents the field's own shape —
	// a fractional-capable count — in the per-property schema, where no `email` sits beside
	// it to contradict it.
	Example(map[string]any{
		"campaign_id":          "6f9619ff-8b86-d011-b42d-00c04fc964ff",
		"platform_campaign_id": "104670127234",
		"window":               "last_30_days",
		"impressions":          1840,
		"clicks":               212,
		"cost_micros":          0,
		"ctr":                  0.1152,
		"conversions_status":   "unavailable",
		"email": map[string]any{
			"sent": 9400, "delivered": 9268, "opens": 1840,
			"clicks": 212, "bounces": 95, "unsubscribes": 17,
		},
	})
})

// EmailMetrics is the email channel's counter set. It is a separate OPTIONAL object rather
// than extra attributes on campaign-metrics so an ad-platform response does not carry six
// fields that are structurally zero, which a client cannot distinguish from "zero sends".
var EmailMetrics = Type("email-metrics", func() {
	Description("Counters that only an email campaign has. NONE of them is scoped to the requested window: the window selects which emails are in scope by their SEND date, and every counter below is then that email's total to date. Rendering any of them as \"in the last N days\" is therefore wrong. impressions/clicks on the parent object mirror opens/clicks; cost_micros is always 0 for email because the platform bills no per-send cost — that 0 must not be blended into a cross-channel cost-per-acquisition.")
	// Examples chosen to be internally consistent with each other and with the parent
	// object: opens <= delivered, and opens/clicks equal the parent's impressions/clicks.
	// Sent minus Delivered is not Bounces (messages can be dropped or suppressed before
	// delivery is ever attempted), so sent and delivered are both independent data.
	// See the note on campaign-metrics for why the example has to hold up rather than merely exist.
	Attribute("sent", Int64, "Emails handed to the delivery pipeline, to date", func() { Example(9400) })
	Attribute("delivered", Int64, "Emails the receiving server accepted, to date", func() { Example(9268) })
	Attribute("opens", Int64, "Opens to date (mirrors impressions)", func() { Example(1840) })
	Attribute("clicks", Int64, "Clicks to date (mirrors clicks)", func() { Example(212) })
	Attribute("bounces", Int64, "Bounced emails, to date", func() { Example(95) })
	Attribute("unsubscribes", Int64, "Unsubscribes, to date", func() { Example(17) })
	Required("sent", "delivered", "opens", "clicks", "bounces", "unsubscribes")
})

// CampaignPacing is spend measured against what the flight expects BY NOW.
//
// Not against the whole budget: a campaign three days into a thirty-day flight is expected to
// have spent a tenth of it, so the naive comparison reports every healthy campaign as severely
// underspending for most of its life.
var CampaignPacing = Type("campaign-pacing", func() {
	// Absent, not zero, when pacing could not be derived. A zero here is indistinguishable
	// from a campaign that spent nothing, and rendering "0% of plan" for a campaign that has
	// no budget reports the absence of a plan as a failure to follow one.
	Attribute("pct", Float64, "Spend as a percentage of what this campaign should have spent BY NOW. Absent when pacing is not computable — never zero-filled, because 0% is a claim about spend.", func() { Example(94.2) })
	Attribute("label", String, "The band pct falls into. `unknown` means no pacing could be derived, which is NOT the same as being on plan.", func() {
		Enum("underspending", "normal", "constrained", "overspending", "unknown")
	})
	Required("label")
})

// CampaignActionItem is one thing an operator should look at, and what to do about it.
var CampaignActionItem = Type("campaign-action-item", func() {
	// A stable token, so a consumer can group, filter or link on it. The issue text is for
	// humans and may be reworded; keying on prose would break silently when it is.
	Attribute("rule", String, "Which rule fired, as a stable token.", func() {
		Enum("zero_delivery", "underspending", "budget_constrained", "low_ctr", "no_conversions")
		// PINNED. With no explicit example Goa auto-selects an enum member, and which member
		// it picks is a function of the whole design rather than of this attribute — an
		// unrelated edit elsewhere in this file silently moves it. Two constraints bind the
		// choice, and `zero_delivery` is the member that satisfies both:
		//
		//   - It must not be `no_conversions`. The sibling example pins `platform:
		//     reddit-ads`, and Reddit never reports a conversion count, so that member would
		//     advertise a finding this service cannot produce on that platform (the
		//     no_conversions rule is gated on Conversions != nil precisely to avoid it).
		//   - It must agree with the sibling `issue` and `action` examples below, which
		//     describe a campaign that recorded no impressions and no spend and tell the
		//     operator to check targeting and creative approval. That is the zero_delivery
		//     symptom and remedy. `budget_constrained` — previously pinned here — is the
		//     OPPOSITE state: it fires on a campaign spending above 90% of plan and its remedy is
		//     to raise or accept the budget, so the composed example described two different
		//     findings at once and propagated that incoherence into every
		//     `action_items` array example.
		//
		// zero_delivery fires on paid-ads channels including reddit-ads (it is gated on
		// BillsPerDelivery, which every paid-ads channel sets), so the composition is
		// producible as published. Its priority is HIGH, pinned on the sibling attribute.
		Example("zero_delivery")
	})
	// Pinned for the same reason `rule` is: the composed example must describe ONE finding.
	// zero_delivery is raised at HIGH priority, so an auto-selected MED would contradict the
	// rule pinned above.
	Attribute("priority", String, "How urgently this wants attention.", func() {
		Enum("HIGH", "MED")
		Example("HIGH")
	})
	Attribute("campaign_id", String, "The campaign this concerns", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform", String, "The channel that campaign runs on", func() { Example("reddit-ads") })
	Attribute("issue", String, "What is wrong, in operator-facing wording.", func() { Example("No impressions or spend recorded") })
	Attribute("action", String, "What to do about it.", func() { Example("Check targeting and creative approval status") })
	Required("rule", "priority", "campaign_id", "platform", "issue", "action")
})

// CampaignSettingsField is one setting in a settings readback: what the campaign row
// RECORDED, what the platform currently HOLDS, and the verdict comparing them.
//
// Both value sides are OPTIONAL, and that is the type's whole point. A side that could not
// be read is ABSENT rather than zero or empty — a `0` standing in for an unread budget is
// indistinguishable from a campaign that really has none, and the two mean opposite things
// to an operator deciding whether to intervene.
var CampaignSettingsField = Type("campaign-settings-field", func() {
	Attribute("field", String, "The setting's name in this service's own stable vocabulary rather than the platform's field names. Several names do coincide with a campaign-row column, but the vocabulary is NOT a column list and must not be read as one: `advertising_channel_type` has no column and is recovered from the campaign's config snapshot, and the upstream-only names below have no recorded side at all. On Google Ads the COMPARED settings are `budget_amount`, `budget_type`, `campaign_name`, `advertising_channel_type`, `start_date` and `end_date`. `budget_delivery_method`, `budget_explicitly_shared` and `bidding_strategy_type` are reported UPSTREAM-ONLY, with no `recorded` counterpart and therefore always an `unknown` verdict. For the two budget fields that is because nothing this service records expresses them. `bidding_strategy_type` IS recorded, and is left uncompared deliberately: the comparison would require mapping this service's caller vocabulary onto Google's OUTPUT_ONLY bidding-strategy enum, which is unverified exactly where it is ambiguous, and on an adopted campaign the recorded strategy was never pushed upstream, so a guessed mapping would report a false divergence on a campaign set exactly as asked. `status` is also reported with no `recorded` counterpart, but for a DIFFERENT reason: the campaign row DOES record a `status`, and it is deliberately never compared because the two are different axes. The column carries this service's own lifecycle vocabulary — mostly provisioning state (`pending`, `created`, `created_degraded`, soft-deleted) and only sometimes a run state — while Google's `ENABLED`/`PAUSED`/`REMOVED` is purely delivery state, so comparing them would report a permanent, meaningless divergence on nearly every campaign. The upstream value is still reported so an operator can see that a campaign is paused upstream. `advertising_channel_type` is compared rather than upstream-only because the dispatch config's channel IS persisted in the campaign's config snapshot; it still reads `unknown` on a legacy row that carries no snapshot, but for the ordinary reason that nothing was recorded there — not because the field has no recorded side. On Microsoft Advertising, Meta, Reddit and X the COMPARED settings are `budget_amount`, `budget_type` and `campaign_name`, plus `start_date` and `end_date` on Meta, Reddit and X (Microsoft keeps flight dates on the ad group, not the campaign, and this read does not read the ad group, so they are not reported there); `status` and `bidding_strategy_type` are upstream-only on all four (since LFXV2-2665 their create paths record an `automatic` or `manual` choice — the campaign's `bidding_strategy` — but that vocabulary is deliberately not mapped onto each platform's strategy enum, for the reason given for Google above); Microsoft also reports `budget_explicitly_shared` upstream-only, Reddit `is_campaign_budget_optimization` and X `budget_optimization` — the last two say where the budget lives, and explain a budget that reads `unknown` because the campaign-level amount is not the one the row recorded (Reddit with campaign budget optimization off, X under anything but `CAMPAIGN`). A Meta or Reddit start that the create path itself nudged forward past UTC midnight (because the requested day had already begun at dispatch) is shown with both sides and an `unknown` verdict rather than a false `diverged`. On LinkedIn the COMPARED settings are `budget_amount`, `budget_type`, `campaign_name`, `start_date` and `end_date` (the start, like Meta's and Reddit's, may be nudged by the create path); `status`, `bidding_strategy_type` (LinkedIn's optimizationTargetType), `cost_type`, `unit_cost` (the bid amount), `unit_cost_currency` (its ISO currency, from LinkedIn's `unitCost.currencyCode` — `unit_cost` is ABSENT whenever the currency is not reported, never a bare number) are upstream-only, and `objective_type` is compared against the objective the recorded bidding strategy implies (automatic WEBSITE_VISIT, or the WEBSITE_CONVERSION, LEAD_GENERATION (#664) or ENGAGEMENT (#665, a document create; #836, an image, video or carousel create) the create recorded; manual WEBSITE_CONVERSION; `unknown` when none is recorded); `audience_expansion_enabled` and `offsite_delivery_enabled` (#667: LinkedIn's audienceExpansionEnabled and offsiteDeliveryEnabled, `true` or `false`, absent when not reported) are upstream-only; a campaign reporting both a daily and a total budget, neither (as under a campaign group's shared budget), or a non-USD amount reads both budget fields `unknown`. The vocabulary is per-platform and may grow, so a consumer must render an unrecognised field name rather than dropping it.", func() { Example("budget_amount") })
	Attribute("recorded", String, "What the campaign row records — what this dispatch ASKED FOR. Absent when the row records nothing for this field.", func() { Example("500.00") })
	Attribute("upstream", String, "What the platform currently holds, read live. Absent when the platform did not return the field — never a zero standing in for one.", func() { Example("750.00") })
	Attribute("comparison", String, "The verdict. `match` and `diverged` both require BOTH sides to have been read; `unknown` means the comparison could not be made and is deliberately NOT folded into `match`.", settingsComparisonEnum)
	Required("field", "comparison")
})

// CampaignSettingsReadback is a live, read-only comparison of what a campaign row recorded
// against what the platform currently holds.
//
// It is never persisted and is never written back onto the campaign row: the row means
// "what this dispatch asked for", and overwriting it with an observation would destroy the
// only record of the request and let one transient bad read stand in for it permanently.
// Divergence is information an operator acts on, not state this service reconciles.
//
// There is deliberately no campaign-level "in sync" flag and no stored status: a status
// that goes stale is worse than none, this service polls nothing, and a single boolean
// could only exist by collapsing `unknown` into agreement or disagreement.
var CampaignSettingsReadback = Type("campaign-settings-readback", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "The id the PLATFORM echoed back for this campaign, not the one requested.", func() { Example("21398765432") })
	Attribute("platform", String, "The channel that runs this campaign.", func() { Example("google-ads") })
	Attribute("read_at", String, "When the platform was read (RFC3339, UTC). A readback is a point-in-time observation and says nothing about the campaign after this instant.", func() { Format(FormatDateTime) })
	Attribute("fields", ArrayOf(CampaignSettingsField), "Every setting compared, in a stable order, INCLUDING the ones that could not be compared — a field missing from this list would be indistinguishable from one this service does not know about.")
	Attribute("diverged_count", Int, "How many fields carry the `diverged` verdict.", func() { Example(1) })
	Attribute("unknown_count", Int, "How many fields were NOT COMPARED — either because the field has no recorded counterpart (the upstream-only observations, plus `status`, which the row does record but which is deliberately never compared — a different axis from Google's delivery status) or because a side could not be read. Reported separately from diverged_count rather than folded into it: \"2 differ\" reads very differently next to \"and 5 were not compared\". NOT a read-failure count: on a fully healthy readback most fields are unknown by construction, so a consumer watching this for failures would see a constant floor. Use each field's `comparison` to see which is which.", func() { Example(7) })
	Required("campaign_id", "platform_campaign_id", "platform", "read_at", "fields", "diverged_count", "unknown_count")
	// An explicit COMPOSITE example, because the synthesised one cannot be self-consistent.
	// Goa builds an object example by cloning each attribute's own example, so `fields` came
	// out as the same element repeated while `diverged_count` and `unknown_count` kept their
	// scalar examples — an object asserting a diverged field none of its entries carried, and
	// counts matching neither the list's length nor its verdicts. The attribute-level
	// Example(1)/Example(7) are retained: they document each count's own shape in the
	// per-property schema, where no `fields` array sits beside them to contradict it.
	//
	// The values below are the healthy Google Ads shape described above: the six COMPARED
	// settings plus the four upstream-only ones, with exactly one genuine divergence
	// (budget_amount) so diverged_count == 1 is a fact the list supports. The two flight dates
	// read `unknown` because Google Ads records no recorded side for them today, which with the
	// four upstream-only fields is the documented floor of six on a row whose config_snapshot
	// records a channel — so unknown_count == 6 here, not the bare attribute example.
	Example(map[string]any{
		"campaign_id":          "6f9619ff-8b86-d011-b42d-00c04fc964ff",
		"platform_campaign_id": "21398765432",
		"platform":             "google-ads",
		"read_at":              "2026-08-24T15:04:05Z",
		"fields": []map[string]any{
			{"field": "budget_amount", "recorded": "500.00", "upstream": "750.00", "comparison": "diverged"},
			{"field": "budget_type", "recorded": "daily", "upstream": "daily", "comparison": "match"},
			{"field": "campaign_name", "recorded": "LF-Q3-cloud-native", "upstream": "LF-Q3-cloud-native", "comparison": "match"},
			{"field": "advertising_channel_type", "recorded": "SEARCH", "upstream": "SEARCH", "comparison": "match"},
			{"field": "start_date", "upstream": "2026-07-01", "comparison": "unknown"},
			{"field": "end_date", "upstream": "2026-09-30", "comparison": "unknown"},
			{"field": "status", "upstream": "ENABLED", "comparison": "unknown"},
			{"field": "budget_delivery_method", "upstream": "STANDARD", "comparison": "unknown"},
			{"field": "budget_explicitly_shared", "upstream": "false", "comparison": "unknown"},
			{"field": "bidding_strategy_type", "upstream": "TARGET_SPEND", "comparison": "unknown"},
		},
		"diverged_count": 1,
		"unknown_count":  6,
	})
})

// BriefMetricsRow is one campaign's slot in the brief-wide metrics read.
//
// Every campaign on the brief gets a row, INCLUDING the ones that could not be read. That is
// the point of the type: a brief spans several platforms, each read can fail independently,
// and a consumer that cannot tell "measured zero" from "could not measure" will render an
// outage as a performance result. The single-campaign endpoint expresses these states as HTTP
// errors, which an aggregate cannot do — one campaign's 409 must not fail the other five.
var BriefMetricsRow = Type("brief-metrics-row", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform", String, "The channel this campaign runs on", func() { Example("linkedin-ads") })
	Attribute("status", String, "Whether this row carries a measurement. ONLY `ok` does.", briefMetricsRowStatusEnum)
	// Deliberately optional, and absent on every non-ok status rather than zero-filled. A
	// zeroed row is indistinguishable from a campaign that genuinely served nothing, which is
	// the exact substitution that turned a failed dashboard read into a "pause losing
	// campaigns" recommendation.
	Attribute("metrics", CampaignMetrics, "The measurement. Present if and ONLY if status is `ok`; absent otherwise — never zero-filled, because a zero is a claim.")
	// Safe to render. The service maps each internal failure onto a fixed sentence here
	// rather than forwarding the adapter's error text, which can carry a platform's own
	// response body or operator-supplied account identifiers.
	Attribute("reason", String, "Why this row carries no measurement, in consumer-safe wording. Absent when status is `ok`.", func() {
		Example("this window is not supported for the campaign's platform")
	})
	// Absent on any row that carries no measurement. On an `ok` row it is always PRESENT, and
	// states `unknown` when the arithmetic could not be performed — the absence of a budget is
	// itself worth reporting, and omitting the object would make "no pacing" indistinguishable
	// from an older server that did not send one. Pacing is per-campaign only: cost is reported
	// in each platform's native currency and this service performs no FX, so pacing figures
	// must never be totalled or averaged across rows.
	Attribute("pacing", CampaignPacing, "Spend against the flight-prorated plan. Absent when status is not `ok`. On an `ok` row it is always present: `pct` is absent and `label` is `unknown` when this campaign has no budget or usable flight to pace against, or when the window does not overlap the flight.")
	Required("campaign_id", "platform", "status")
})

// BriefMetrics is every campaign on a brief, read in one request.
var BriefMetrics = Type("brief-metrics", func() {
	Attribute("brief_id", String, "Brief UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("window", String, "The window REQUESTED for this read. Per-platform defaults still apply when it is omitted, so an individual row may have been read over a narrower window than this — X Ads caps queryable ranges at 7 days. Each row's own metrics.window is what that row actually covers.", metricsWindowEnum)
	Attribute("rows", ArrayOf(BriefMetricsRow), "One row per campaign on the brief, in a stable order. Includes rows that could not be read.")
	Attribute("ok_count", Int, "How many rows carry a measurement. Compare against the length of rows before presenting any cross-campaign total — a total over 2 of 6 campaigns is not the brief's performance.", func() { Example(2) })
	// No cross-channel cost total. cost_micros is in micro-units of each platform's OWN
	// native currency and this service performs no FX conversion (see the note on
	// campaign-metrics.cost_micros), so summing LinkedIn USD with X's billing unit would
	// produce a number with no currency and no meaning. Impressions and clicks are unitless
	// and could be summed, but are left to the consumer alongside ok_count rather than
	// presented here as a whole-brief figure the row set may not support.
	// Derived from the rows above, on the service side, so every consumer applies the same
	// thresholds. Four UI implementations previously derived these independently and disagreed
	// three ways on the underspending floor; one of them disagreed with itself, labelling at 50
	// while alerting at 40.
	//
	// Empty is a real answer meaning nothing needs attention. It is NOT a claim that every row
	// was readable — rows that could not be read raise no items, so check ok_count before
	// presenting an empty list as an all-clear.
	Attribute("action_items", ArrayOf(CampaignActionItem), "What an operator should look at, derived from the readable rows. Empty means nothing was flagged among those rows — compare ok_count against the row count before reading that as an all-clear.")
	Required("brief_id", "window", "rows", "ok_count", "action_items")
})

// ─── Google Ads keyword / audience insight types ───

// keywordActionEnum is the closed set of keyword mutations this service brokers.
//
// Deliberately only PAUSE and REMOVE — the two DESTRUCTIVE-toward-delivery directions. There is
// no ENABLE here, and its absence is a decision rather than an omission: re-enabling a keyword
// makes a paused campaign start spending again, and this endpoint's whole justification is that
// it can only ever reduce what serves. A caller that wants to widen delivery goes through the
// create/dispatch path, where budget and flight are validated together.
//
// REMOVE is irreversible in Google Ads: a removed ad-group criterion cannot be re-enabled, only
// re-created as a NEW criterion with a new id. The description says so, because a UI that
// presents it as the symmetric opposite of PAUSE will lose the caller their keyword history.
func keywordActionEnum() {
	Enum("PAUSE", "REMOVE")
}

// GoogleAdsKeyword is one keyword row from the project-scoped performance read.
//
// Every counter is scoped to the requested window. `criterion_id` is what the keyword-actions
// endpoint consumes, so the two surfaces are usable together: read here, act there.
var GoogleAdsKeyword = Type("google-ads-keyword", func() {
	Attribute("criterion_id", String, "The ad-group criterion id — the handle keyword-actions takes. Bare numeric, unique only within its ad group, which is why ad_group_id travels with it.", func() { Example("305729261") })
	Attribute("ad_group_id", String, "The ad group this criterion belongs to. Required to address the criterion: a criterion id alone does not identify a keyword.", func() { Example("176216228") })
	Attribute("campaign_id", String, "The Google Ads campaign this keyword serves under", func() { Example("21234567890") })
	Attribute("text", String, "The keyword text as Google stores it", func() { Example("kubernetes training") })
	// UNKNOWN is a member here for the same reason it is on `status`: this read returns
	// keywords this service never created — it is scoped to the project's own campaigns, but
	// an ADOPTED campaign's criteria were authored in the Google Ads console, not by any
	// dispatch this service ran. So a match type outside the three Google documents (its enum
	// also carries UNSPECIFIED/UNKNOWN, and an omitted proto field decodes to "") is reachable.
	// Without a member to fold onto, the generated CLIENT — which is where Goa emits response
	// validation — would reject the entire response over one row.
	Attribute("match_type", String, "How broadly the keyword matches queries. UNKNOWN means Google reported a value this service does not recognise, never that the keyword lacks a match type.", func() { Enum("EXACT", "PHRASE", "BROAD", "UNKNOWN") })
	Attribute("status", String, "The criterion's current serving status upstream. UNKNOWN means Google reported a status this service does not recognise. REMOVED is not returned by the keywords read — its query allow-lists ENABLED and PAUSED — but the member is retained so the type stays usable if a future caller reads tombstones.", func() { Enum("ENABLED", "PAUSED", "REMOVED", "UNKNOWN") })
	// The NAMES accompany the ids rather than replacing them: `keyword-actions` addresses a
	// criterion by id, and a name is not unique — two ad groups in different campaigns may
	// share one. Display the name, act on the id beside it.
	Attribute("ad_group_name", String, "The ad group's display name. Not an identifier — names are not unique across campaigns; address the ad group by `ad_group_id`.", func() { Example("Registration - Exact") })
	Attribute("campaign_name", String, "The campaign's display name. Not an identifier — address the campaign by `campaign_id`.", func() { Example("KubeCon NA 2026 - Search") })
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(4820) })
	Attribute("clicks", Int64, "Clicks over the window", func() { Example(311) })
	Attribute("cost_micros", Int64, "Cost over the window in micro-units of the account's native currency. This service performs no FX conversion, so do not blend it with another account's figures.", func() { Example(1284000) })
	Attribute("ctr", Float64, "Clicks/Impressions, 0 when Impressions is 0 (never divides by zero)", func() { Example(0.0645) })
	Attribute("conversions", Float64, "Conversions over the window, fraction intact — Google credits fractional conversions under data-driven and position-based attribution. Absence upstream is a measured 0, not an unmeasured one: this field is always selected.", func() { Example(12.5) })
	// OPTIONAL, and deliberately so. Google withholds the score until a keyword has accrued
	// enough impressions, so a brand-new keyword genuinely has none — and 0 is outside the
	// 1-10 scale, so defaulting absence to zero would present every unrated keyword as the
	// worst possible one. A caller must render "—" for absent, never a number.
	Attribute("quality_score", Int64, "Google's 1-10 quality rating. ABSENT when Google has not rated this keyword yet, which is normal for a keyword with few impressions — absence is not a score of 0, and 0 is not on the scale. Render it as unknown, never as a low score.", func() {
		Minimum(1)
		Maximum(10)
		Example(7)
	})
	Required("criterion_id", "ad_group_id", "campaign_id", "ad_group_name", "campaign_name", "text", "match_type", "status", "impressions", "clicks", "cost_micros", "ctr", "conversions")
})

// GoogleAdsKeywords is the keyword performance read, scoped to the project's OWN campaigns.
//
// This is NOT a list endpoint in the sense api-catalog.md rule 3 forbids. It enumerates nothing
// this service stores: the rows come from Google Ads over the project's connection, and no
// keyword is persisted here in any table. The same reasoning the catalog already applies to
// GET /projects/{projectId}/connection-google-ads/accounts applies unchanged.
var GoogleAdsKeywords = Type("google-ads-keywords", func() {
	Attribute("window", String, "The reporting window these counters cover", metricsWindowEnum)
	Attribute("rows", ArrayOf(GoogleAdsKeyword), "Keyword rows, ordered by impressions descending. Capped — see `truncated`.")
	Attribute("row_count", Int, "How many rows are in `rows`.", func() { Example(50) })
	// A cap without a signal is a silent lie: a caller that receives exactly 50 rows cannot
	// tell a 50-keyword project from a 5000-keyword one, and would present the top slice as
	// the whole. This flag is the difference between a truncated answer and a wrong one.
	Attribute("truncated", Boolean, "True when this project's campaigns have more keywords than were returned. The rows are the TOP ones by impressions, not the project's full keyword set — do not total them and present the result as the project's whole spend.", func() { Example(true) })
	Required("window", "rows", "row_count", "truncated")
})

// GoogleAdsAudienceBucket is one demographic slice's counters.
//
// `dimension` names which breakdown the bucket belongs to, so every breakdown shares one row
// type and one array. Splitting them into typed arrays was considered and rejected: a consumer
// that wants "show me the biggest slice" then has to special-case each shape, and a new
// breakdown would be a breaking change rather than a new enum value — which is how country,
// hour and day_of_week were added (#1043).
var GoogleAdsAudienceBucket = Type("google-ads-audience-bucket", func() {
	Attribute("dimension", String, "Which breakdown this bucket belongs to. country, hour and day_of_week only when the request names them (#1043).", func() { Enum("age", "gender", "device", "country", "hour", "day_of_week") })
	Attribute("value", String, "The bucket within that breakdown, as Google's own enum literal (country: the geo target constant id, e.g. 2840; hour: 0-23). UNDETERMINED/UNKNOWN are real Google values, not read failures — a sizeable share of impressions genuinely cannot be attributed to a demographic, and folding them away would make the buckets sum to less than the campaign's traffic with no indication why.", func() { Example("AGE_RANGE_25_34") })
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(12840) })
	Attribute("clicks", Int64, "Clicks over the window", func() { Example(742) })
	Attribute("cost_micros", Int64, "Cost over the window in micro-units of the account's native currency", func() { Example(3120000) })
	Attribute("ctr", Float64, "Clicks/Impressions, 0 when Impressions is 0", func() { Example(0.0578) })
	Attribute("conversions", Float64, "Conversions over the window, fraction intact. Summable WITHIN a dimension for the same reason impressions are; summing across dimensions counts the same conversions once per dimension read.", func() { Example(31.25) })
	Required("dimension", "value", "impressions", "clicks", "cost_micros", "ctr", "conversions")
})

// GoogleAdsAudience is the project-scoped demographic read: age, gender and device by default,
// or the breakdowns the request names (#1043).
//
// Each breakdown is its own GAQL query, and the results are returned in one array
// discriminated by `dimension`. They are NOT independently failable in the response: if any one
// query fails the whole request fails, because a partial demographic picture presented as a
// whole one is how a campaign gets re-targeted on the half of the data that happened to load.
var GoogleAdsAudience = Type("google-ads-audience", func() {
	Attribute("window", String, "The reporting window these counters cover", metricsWindowEnum)
	Attribute("buckets", ArrayOf(GoogleAdsAudienceBucket), "Every bucket across the breakdowns read (age, gender, device by default; the requested `dimensions` otherwise, #1043), discriminated by `dimension`. Ordered by dimension (in that order) then impressions descending.")
	// Impressions are unitless and summable WITHIN one dimension, and each dimension covers the
	// same traffic — so each dimension totals to (approximately) the same figure.
	// Summing ACROSS dimensions counts it once per dimension read. Said here because the flat array makes that
	// mistake easy to reach.
	Attribute("bucket_count", Int, "How many buckets are in `buckets`, across all dimensions. Each dimension independently covers the same traffic, so summing impressions across dimensions counts them once per dimension read — total within one dimension only (country can total less: geographic_view has no row for traffic Google could not place in a country).", func() { Example(18) })
	Required("window", "buckets", "bucket_count")
})

// MetaAdsAudienceBucket is one Meta Insights breakdown segment's counters.
//
// A Meta-named type rather than GoogleAdsAudienceBucket, because the Google type does not fit
// unchanged: Meta's age and gender arrive as ONE combined breakdown (each segment carries both
// values), and placement carries two values (publisher_platform and platform_position). Folding
// either into Google's single `value` would mean inventing a joined-string vocabulary a caller
// then has to split. The dimension values are named attributes instead, set only for the
// dimension that carries them.
var MetaAdsAudienceBucket = Type("meta-ads-audience-bucket", func() {
	Attribute("dimension", String, "Which breakdown this bucket belongs to: age_gender (Meta's combined age,gender breakdown), placement (publisher_platform,platform_position), country, region, device (Meta's device_platform) or hour (hour of day)", func() { Enum("age_gender", "placement", "country", "region", "device", "hour") })
	Attribute("age", String, "Meta's age bucket, verbatim (e.g. 25-34, 65+, Unknown). Present only on age_gender buckets.", func() { Example("25-34") })
	Attribute("gender", String, "Meta's gender bucket, verbatim (male, female, unknown). Present only on age_gender buckets.", func() { Example("female") })
	Attribute("publisher_platform", String, "Meta's publisher platform, verbatim (e.g. facebook, instagram, audience_network, messenger). Present only on placement buckets.", func() { Example("instagram") })
	Attribute("platform_position", String, "Meta's placement within the publisher platform, verbatim (e.g. feed, instagram_stories). Present only on placement buckets.", func() { Example("feed") })
	Attribute("value", String, "The segment of a country, region, device or hour bucket (#1003), verbatim from Meta: a country code, a region name, a device platform (e.g. mobile_app, desktop), or an hour of the day in the ad account's time zone (e.g. 09:00:00 - 09:59:59). Present only on those buckets.", func() { Example("US") })
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(12840) })
	Attribute("clicks", Int64, "Clicks over the window", func() { Example(742) })
	Attribute("cost_micros", Int64, "Spend over the window in micro-units of the ad account's native currency (see account_currency). This service performs no FX conversion.", func() { Example(3120000) })
	Attribute("ctr", Float64, "Clicks/Impressions, 0 when Impressions is 0", func() { Example(0.0578) })
	Required("dimension", "impressions", "clicks", "cost_micros", "ctr")
	// TYPE-LEVEL examples, one per dimension. Without them Goa composes the object from the
	// attribute examples above and publishes an impossible bucket carrying age, gender AND
	// placement values at once; each real bucket carries only its own dimension's fields.
	Example("age_gender bucket", metaAudienceAgeGenderExample)
	Example("placement bucket", metaAudiencePlacementExample)
	Example("country bucket", metaAudienceCountryExample)
})

// metaAudienceCountryExample is the shape of every single-value bucket (country, region, device,
// hour). It is not in the envelope's example, which shows the default read.
var metaAudienceCountryExample = map[string]any{
	"dimension": "country", "value": "US",
	"impressions": 15200, "clicks": 610, "cost_micros": 2900000, "ctr": 0.0401,
}

// metaAudienceAgeGenderExample / metaAudiencePlacementExample are the two bucket shapes, shared by
// the bucket type's examples and the envelope's so the two cannot disagree.
var metaAudienceAgeGenderExample = map[string]any{
	"dimension": "age_gender", "age": "25-34", "gender": "female",
	"impressions": 12840, "clicks": 742, "cost_micros": 3120000, "ctr": 0.0578,
}

var metaAudiencePlacementExample = map[string]any{
	"dimension": "placement", "publisher_platform": "instagram", "platform_position": "feed",
	"impressions": 9100, "clicks": 182, "cost_micros": 1450000, "ctr": 0.02,
}

// MetaAdsAudience is the project-scoped Meta demographic/placement read. Its envelope fields are
// the Google audience read's (window, buckets, bucket_count) plus account_currency, which Meta
// reports on every Insights row and Google's read does not carry.
//
// There is deliberately NO conversions field. Meta's Insights edge exposes no scalar
// conversions metric: conversions arrive inside the `actions` array as {action_type, value}
// pairs, and reducing that to one number means choosing which action types count for this
// advertiser — the same reason the Meta campaign metrics read leaves conversions absent rather
// than reporting a misleading 0.
var MetaAdsAudience = Type("meta-ads-audience", func() {
	Attribute("window", String, "The reporting window these counters cover", metricsWindowEnum)
	// The PROPERTY needs its own example too: left to Goa, the array example repeats the bucket
	// type's single example (three identical placement buckets), which no response can contain —
	// rows are merged per segment, and age_gender buckets precede placement ones.
	Attribute("buckets", ArrayOf(MetaAdsAudienceBucket), "Every bucket across the breakdowns read, discriminated by `dimension`. Ordered by dimension (the requested `dimensions` order; age_gender, then placement, by default) then impressions descending.", func() {
		Example([]map[string]any{metaAudienceAgeGenderExample, metaAudiencePlacementExample})
	})
	Attribute("bucket_count", Int, "How many buckets are in `buckets`, across all dimensions. Each dimension independently covers the same traffic, so summing any counter across dimensions double-counts it — total within one dimension only.", func() { Example(24) })
	Attribute("account_currency", String, "ISO 4217 currency of the ad account that cost_micros is denominated in, as Meta reports it. ABSENT when no bucket was returned.", func() {
		Pattern("^[A-Z]{3}$")
		Example("USD")
	})
	Required("window", "buckets", "bucket_count")
	// Type-level so bucket_count equals len(buckets) — attribute examples alone published a
	// two-item array beside bucket_count 24.
	Example(map[string]any{
		"window":           "last_30_days",
		"buckets":          []map[string]any{metaAudienceAgeGenderExample, metaAudiencePlacementExample},
		"bucket_count":     2,
		"account_currency": "USD",
	})
})

// twitterAudienceWindowEnum is the subset of metricsWindowEnum the X audience read serves: the
// three window NAMES the X campaign metrics read serves (twitterMetricsWindow). The names match;
// the instants do not on a non-UTC account — the audience read takes the days on the account's
// calendar, the metrics read as UTC days. Longer windows are refused by the decoder here rather
// than reaching a runtime 400 the design did not declare.
func twitterAudienceWindowEnum() {
	Enum("today", "yesterday", "last_7_days")
}

// TwitterAdsAudienceBucket is one X Ads stats segment's counters, summed across the project's
// own campaigns.
//
// An X-named type rather than GoogleAdsAudienceBucket: X's dimensions (AGE, GENDER, PLATFORMS
// segmentations) are not Google's, its values are X's own segment names rather than Google enum
// literals, and X reports no scalar conversions metric. Unlike Meta, each X segmentation carries
// ONE value, so a single `value` fits without inventing a joined vocabulary.
var TwitterAdsAudienceBucket = Type("twitter-ads-audience-bucket", func() {
	Attribute("dimension", String, "Which segmentation this bucket belongs to: age (X segmentation_type AGE), gender (GENDER) or platform (PLATFORMS)", func() { Enum("age", "gender", "platform") })
	Attribute("value", String, "X's segment name for this bucket, verbatim (for example an age range, a gender or a device platform). A value outside a conservative charset fails the read rather than being returned.", func() {
		Pattern(`^[A-Za-z0-9](?:[A-Za-z0-9 _+.\-]{0,62}[A-Za-z0-9+])?$`)
		Example("iOS")
	})
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(12840) })
	Attribute("clicks", Int64, "Clicks over the window", func() { Example(742) })
	Attribute("cost_micros", Int64, "Billed charge over the window (X's billed_charge_local_micro) in micro-units of the ad account's currency (see account_currency). This service performs no FX conversion.", func() { Example(3120000) })
	Attribute("ctr", Float64, "Clicks/Impressions after summing across campaigns, 0 when Impressions is 0", func() { Example(0.0578) })
	Required("dimension", "value", "impressions", "clicks", "cost_micros", "ctr")
	// TYPE-LEVEL examples so the published bucket is one a response can contain: the attribute
	// examples alone compose a platform value under whatever dimension Goa picks.
	Example("age bucket", twitterAudienceAgeExample)
	Example("platform bucket", twitterAudiencePlatformExample)
})

// twitterAudienceAgeExample / twitterAudienceGenderExample / twitterAudiencePlatformExample are
// possible bucket shapes (ctr = clicks/impressions), shared by the bucket type's examples and the
// envelope's so the two cannot disagree. Each dimension totals the same traffic: 9000 impressions
// and 270 clicks in every one.
var (
	twitterAudienceAgeExample = map[string]any{
		"dimension": "age", "value": "25-34",
		"impressions": 9000, "clicks": 270, "cost_micros": 2700000, "ctr": 0.03,
	}
	twitterAudienceGenderExample = map[string]any{
		"dimension": "gender", "value": "Female",
		"impressions": 9000, "clicks": 270, "cost_micros": 2700000, "ctr": 0.03,
	}
	twitterAudiencePlatformExample = map[string]any{
		"dimension": "platform", "value": "iOS",
		"impressions": 9000, "clicks": 270, "cost_micros": 2700000, "ctr": 0.03,
	}
)

// TwitterAdsAudience is the project-scoped X demographic/platform read: the Google audience
// read's envelope (window, buckets, bucket_count) plus account_currency, read from the ad
// account itself because X's stats carry no currency.
//
// There is deliberately NO conversions field: X splits conversions across per-event-type metric
// objects under metric groups this read does not request (see TwitterDispatcher.ReadMetrics).
var TwitterAdsAudience = Type("twitter-ads-audience", func() {
	Attribute("window", String, "The reporting window these counters cover, as days on the ad ACCOUNT's calendar (its timezone) — not the UTC days the X campaign metrics read uses for the same window name", twitterAudienceWindowEnum)
	Attribute("buckets", ArrayOf(TwitterAdsAudienceBucket), "Every bucket across the three segmentations, discriminated by `dimension`. Ordered by dimension (age, gender, platform), then impressions descending, then value.", func() {
		Example([]map[string]any{twitterAudienceAgeExample, twitterAudienceGenderExample, twitterAudiencePlatformExample})
	})
	Attribute("bucket_count", Int, "How many buckets are in `buckets`, across all the requested dimensions. Each dimension independently covers the same traffic, so summing any counter across dimensions counts it once per dimension — total within one dimension only.", func() { Example(3) })
	Attribute("account_currency", String, "ISO 4217 currency of the ad account that cost_micros is denominated in, as X reports it on the account. ABSENT when X was not contacted (the project has no X campaigns of its own) or the account carries no currency.", func() {
		Pattern("^[A-Z]{3}$")
		Example("USD")
	})
	Attribute("all_counters_null", Boolean, "True when, for at least one dimension, X returned segment rows whose every counter was null or absent. The zeros in that dimension are then NOT a measurement: it is either no delivery in the window or X's reported defect where segmented stats jobs succeed with all-null metrics, and the two cannot be told apart.", func() { Example(false) })
	Required("window", "buckets", "bucket_count", "all_counters_null")
	// Type-level so bucket_count equals len(buckets) and the dimensions appear in order.
	Example(map[string]any{
		"window":            "last_7_days",
		"all_counters_null": false,
		"buckets":           []map[string]any{twitterAudienceAgeExample, twitterAudienceGenderExample, twitterAudiencePlatformExample},
		"bucket_count":      3,
		"account_currency":  "USD",
	})
})

// redditAudienceWindowEnum is the subset of metricsWindowEnum the Reddit audience read serves: the
// windows the Reddit report client maps to a starts_at/ends_at range (reddit.ValidateMetricsWindow
// — the campaign metrics read's set). `yesterday` and `last_14_days` have no mapping there, so the
// decoder refuses them here rather than reaching a runtime 400 the design did not declare.
func redditAudienceWindowEnum() {
	Enum("today", "last_7_days", "last_30_days", "this_month", "last_month")
}

// RedditAdsAudienceBucket is one Reddit report breakdown value's counters, summed across the
// project's own campaigns.
//
// A Reddit-named type: its dimensions are the Reddit Ads API v3 report `breakdowns` GENDER,
// COUNTRY and COMMUNITY, and on request PLACEMENT, REGION, DMA and INTEREST (#863) and DATE (#878, a
// daily trend: one bucket per UTC day of the window that Reddit reported delivery for, oldest
// first; days with no rows are absent, not zero; the day also in `date`) and AD_GROUP_ID and AD_ID
// (#890, one bucket per ad group or ad, its value the id) — Reddit offers
// no AGE breakdown, so there is no age dimension, and OS_TYPE is no report field — and a
// breakdown value may be an explicit null on Reddit's side — returned here as a bucket with no
// `value` rather than dropped, so a dimension's buckets still total its traffic. One value per
// dimension, so a single `value` fits, as on X.
var RedditAdsAudienceBucket = Type("reddit-ads-audience-bucket", func() {
	Attribute("dimension", String, "Which Reddit report breakdown this bucket belongs to: gender (GENDER), country (COUNTRY), community (COMMUNITY, the subreddit), placement (PLACEMENT), region (REGION), dma (DMA), interest (INTEREST), date (DATE, one bucket per UTC day of the window that Reddit reported delivery for, oldest first; days with no rows are absent, not zero), ad_group (AD_GROUP_ID, one bucket per ad group) or ad (AD_ID, one bucket per ad)", func() {
		Enum("gender", "country", "community", "placement", "region", "dma", "interest", "date", "ad_group", "ad")
	})
	Attribute("value", String, "Reddit's breakdown value, verbatim (a gender, a country code, a subreddit name, a placement such as FEED, a region such as CA, a DMA code such as 641, an interest such as gaming_v2, for date the day as YYYY-MM-DD, or for ad_group and ad the Reddit id). ABSENT when Reddit reported an explicit null for this dimension: traffic Reddit did not attribute to any value, kept so the dimension's buckets still total its traffic (never for date, ad_group or ad: a row with no day or id fails the read). A value outside a conservative charset fails the read rather than being returned.", func() {
		Pattern(`^[A-Za-z0-9][A-Za-z0-9_&\-]*( [A-Za-z0-9_&\-]+)*$`)
		MaxLength(64)
		Example("US")
	})
	Attribute("date", String, "The UTC day this bucket covers, YYYY-MM-DD (Reddit's DATE breakdown, the row's `date`), on date buckets only — the same day as `value`, typed as a date. Always a real calendar day inside the window: a row whose day is missing, null, not YYYY-MM-DD or outside the window fails the read (503). ABSENT on every other dimension.", func() {
		Format(FormatDate)
		Example("2026-12-01")
	})
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(12840) })
	Attribute("clicks", Int64, "Clicks over the window", func() { Example(742) })
	Attribute("cost_micros", Int64, "Spend over the window (Reddit's SPEND) in micro-units of the ad account's own currency. This service performs no FX conversion and does not read the currency.", func() { Example(3120000) })
	Attribute("ctr", Float64, "Clicks/Impressions after summing across campaigns, 0 when Impressions is 0", func() { Example(0.0578) })
	Required("dimension", "impressions", "clicks", "cost_micros", "ctr")
	// TYPE-LEVEL examples so the published bucket is one a response can contain.
	Example("country bucket", redditAudienceCountryExample)
	Example("community bucket", redditAudienceCommunityExample)
})

// redditAudienceGenderExample / redditAudienceCountryExample / redditAudienceCommunityExample are
// possible bucket shapes (ctr = clicks/impressions), shared by the bucket type's examples and the
// envelope's so the two cannot disagree. Each dimension totals the same traffic.
var (
	redditAudienceGenderExample = map[string]any{
		"dimension": "gender", "value": "Women",
		"impressions": 9000, "clicks": 270, "cost_micros": 2700000, "ctr": 0.03,
	}
	redditAudienceCountryExample = map[string]any{
		"dimension": "country", "value": "US",
		"impressions": 9000, "clicks": 270, "cost_micros": 2700000, "ctr": 0.03,
	}
	redditAudienceCommunityExample = map[string]any{
		"dimension": "community", "value": "kubernetes",
		"impressions": 9000, "clicks": 270, "cost_micros": 2700000, "ctr": 0.03,
	}
)

// RedditAdsAudience is the project-scoped Reddit audience read: the Google audience read's
// envelope (window, buckets, bucket_count). No account_currency (the read does not request
// Reddit's CURRENCY field) and no conversions (the Reddit metrics reads request none).
var RedditAdsAudience = Type("reddit-ads-audience", func() {
	Attribute("window", String, "The reporting window these counters cover, as UTC days (the Reddit campaign metrics read's range for the same window)", redditAudienceWindowEnum)
	Attribute("buckets", ArrayOf(RedditAdsAudienceBucket), "Every bucket across the requested breakdowns, discriminated by `dimension`. Ordered by dimension in the order the request named them (gender, country, community when `dimensions` is omitted), then impressions descending, then value (a value-less bucket last among equals); date buckets are a trend instead: one bucket per UTC day of the window that Reddit reported delivery for, oldest first; days with no rows are absent, not zero.", func() {
		Example([]map[string]any{redditAudienceGenderExample, redditAudienceCountryExample, redditAudienceCommunityExample})
	})
	Attribute("bucket_count", Int, "How many buckets are in `buckets`, across all the requested dimensions. Each dimension independently covers the same traffic, so summing any counter across dimensions counts it once per dimension — total within one dimension only.", func() { Example(3) })
	Required("window", "buckets", "bucket_count")
	// Type-level so bucket_count equals len(buckets) and the dimensions appear in order.
	Example(map[string]any{
		"window":       "last_30_days",
		"buckets":      []map[string]any{redditAudienceGenderExample, redditAudienceCountryExample, redditAudienceCommunityExample},
		"bucket_count": 3,
	})
})

// RedditAdsKeyword is one (campaign, keyword) pair of the Reddit keyword performance read: the
// Microsoft/Google keyword row's counters where they map, without their criterion handles. Reddit's
// KEYWORD report breakdown returns the keyword TEXT only ("The keyword for the ad.") — no id, match
// type or status — so the row is READ-ONLY: nothing on it addresses a mutation. The keyword-targeting
// read/removal (get-keyword-targeting / remove-keyword-targeting) is where a Reddit keyword is acted on.
var RedditAdsKeyword = Type("reddit-ads-keyword", func() {
	Attribute("campaign_id", String, "The Reddit campaign this keyword served under (Reddit's id; resolve it to this service's campaign with reddit-ads/campaign-ref)", func() { Example("t3_abc123") })
	Attribute("text", String, "Reddit's KEYWORD report value, verbatim (\"The keyword for the ad.\"). ABSENT when Reddit reported an explicit null — delivery it attributed to no keyword, such as community or interest targeting. Not an identifier: Reddit reports no keyword id, so this row cannot address a keyword action; it has not been verified to equal the ad group's targeting entry byte for byte.", func() {
		MaxLength(200)
		Example("service mesh")
	})
	Attribute("impressions", Int64, "Impressions over the window", func() { Example(4820) })
	Attribute("clicks", Int64, "Clicks over the window", func() { Example(311) })
	Attribute("cost_micros", Int64, "Spend over the window (Reddit's SPEND, already micro-units) in the ad account's own currency. This service performs no FX conversion and does not read the currency.", func() { Example(1284000) })
	Attribute("ctr", Float64, "Clicks/Impressions as a fraction, 0 when Impressions is 0", func() { Example(0.0645) })
	Required("campaign_id", "impressions", "clicks", "cost_micros", "ctr")
	Example(redditKeywordExample)
})

// redditKeywordExample is a possible row (ctr = clicks/impressions), shared by the row type and the
// envelope so the two cannot disagree.
var redditKeywordExample = map[string]any{
	"campaign_id": "t3_abc123", "text": "service mesh",
	"impressions": 4820, "clicks": 311, "cost_micros": 1284000, "ctr": 311.0 / 4820.0,
}

// RedditAdsKeywords is the project-scoped Reddit keyword performance read: the Google/Microsoft
// keyword envelope's window, rows, row_count and truncated. No saved-report fields (the read is
// live) and no conversions (the Reddit metrics reads request none).
var RedditAdsKeywords = Type("reddit-ads-keywords", func() {
	Attribute("window", String, "The reporting window these counters cover, as UTC days (the Reddit campaign metrics read's range for the same window)", redditAudienceWindowEnum)
	Attribute("rows", ArrayOf(RedditAdsKeyword), "One row per (campaign, keyword) across the campaigns this project owns, ordered by impressions descending, then campaign_id, then text (a text-less row last among equals), and capped at 50 — see `truncated`.", func() {
		Example([]map[string]any{redditKeywordExample})
	})
	Attribute("row_count", Int, "How many rows are in `rows`.", func() { Example(1) })
	Attribute("truncated", Boolean, "True when this project's campaigns have more (campaign, keyword) rows than were returned. The rows are the TOP ones by impressions — do not total them as the project's whole spend.", func() { Example(false) })
	Required("window", "rows", "row_count", "truncated")
	Example(map[string]any{
		"window":    "last_30_days",
		"rows":      []map[string]any{redditKeywordExample},
		"row_count": 1,
		"truncated": false,
	})
})

// HubSpotCampaign is one LF HubSpot marketing campaign.
//
// The `hs_utm` token is the point of this type: it is what makes a send attributable to a
// campaign in HubSpot's own reporting. `internal/utm` GENERATES utm parameters for links this
// service tags, which is a different thing — this is the token an existing upstream campaign
// already carries.
var HubSpotCampaign = Type("hubspot-campaign", func() {
	Attribute("id", String, "HubSpot's own campaign object id.", func() { Example("112233445566") })
	Attribute("name", String, "The campaign's display name.", func() { Example("KubeCon NA 2026") })
	// NOT required: a campaign can exist with no token configured, and that is a different fact
	// from the campaign not existing. A caller must render an absent token as "no token", never
	// treat it as "no campaign" — doing so would prompt a duplicate create in a namespace shared
	// portal-wide.
	Attribute("utm", String, "The campaign's UTM token. ABSENT is a real state, not a missing answer, and it never means the campaign was not found — but WHAT it means depends on which call produced it. From the SEARCH, where the properties are requested explicitly, absent means the campaign has none configured. From the CREATE it means only that that response did not carry one: the marketing create is not documented to return the property, so a token may already exist and be readable by the very next search. A consumer must not render the create's absence as \"HubSpot assigned none\".", func() { Example("kubecon-na-2026") })
	Attribute("start_date", String, "The campaign's start date as HubSpot holds it, for disambiguating same-named campaigns. Not parsed or normalised here.", func() { Example("2026-11-01") })
	Required("id", "name")
})

// CampaignRef points at one of this service's campaigns, for a caller that holds only the
// platform's own campaign id.
//
// The two id spaces do not meet anywhere else. Every mutation route here is keyed by this
// service's campaign UUID under its brief, while the keyword rows a caller acts on carry the
// PLATFORM's numeric campaign id — `GoogleAdsKeyword.campaign_id` is Google's, not ours. A
// caller looking at a keyword table therefore cannot address the campaign it belongs to without
// asking, which is what this type answers.
var CampaignRef = Type("campaign-ref", func() {
	Attribute("campaign_id", String, "This service's campaign id, as the mutation routes take it.", func() {
		Format(FormatUUID)
		Example("6f9619ff-8b86-d011-b42d-00c04fc964ff")
	})
	Attribute("brief_id", String, "The brief the campaign belongs to. Needed because the mutation routes are brief-scoped.", func() {
		Format(FormatUUID)
		Example("2c8e5a1b-4d3f-4e6a-9b7c-1d2e3f4a5b6c")
	})
	Required("campaign_id", "brief_id")
})

// PlatformCampaignResolution answers "which of my campaigns is this platform id?".
//
// For GOOGLE ADS, `matches` is an ARRAY, but a valid database can never return more than one
// entry: migration 000020's uq_campaigns_platform_campaign_live is a UNIQUE index on
// (platform, platform_campaign_id) over every live Google Ads row, and it is global rather than
// per-project, so scoping to a project can only narrow one row to zero or one.
//
// For MICROSOFT ADVERTISING (resolve-microsoft-ads-campaign) no index makes it single: 000020's
// WHERE clause deliberately excludes Microsoft, whose campaign ids are minted per ad account, so
// one project whose connection was re-pointed between accounts can hold two live rows for the
// same id. There the array is not defensive but load-bearing, and a caller must refuse more than
// one match.
//
// It stays an array rather than an optional single ref because the shape should not encode an
// invariant it cannot enforce. If that index were ever dropped or its predicate narrowed, a
// single-ref contract would force some layer to pick a row — and picking would mutate a campaign
// the caller never named. An array makes the impossible case representable and refusable instead
// of silently resolved.
//
// An EMPTY array is a 200, not a 404. The project genuinely owns no campaign with that upstream
// id, which is an answer rather than a failure — and it is the answer a caller acts on by
// refusing the action, so it must be distinguishable from the route being wrong.
var PlatformCampaignResolution = Type("platform-campaign-resolution", func() {
	Attribute("platform_campaign_id", String, "The upstream id that was resolved, echoed back.", func() { Example("24183781329") })
	// The ARRAY carries its own single-element example as well as the composite one below.
	// Goa's synthesised array example repeats the element type's example twice, which shows a
	// duplicate for an id a unique index makes single — wrong in the per-property schema even
	// though the composite example is right.
	Attribute("matches", ArrayOf(CampaignRef), "Every live campaign this project holds for that upstream id. Empty when the project owns none. For Google Ads a unique index makes more than one impossible in a valid database; Microsoft Advertising ids are minted per ad account and no index makes them single. Either way, more than one match must be refused rather than silently resolved.", func() {
		Example([]map[string]any{
			{
				"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff",
				"brief_id":    "2c8e5a1b-4d3f-4e6a-9b7c-1d2e3f4a5b6c",
			},
		})
	})
	Attribute("match_count", Int, "How many matches were found.", func() { Example(1) })
	Required("platform_campaign_id", "matches", "match_count")
	// An explicit COMPOSITE example, for the same reason CampaignSettingsReadback carries one.
	// Goa synthesises an object example by cloning each attribute's example, so `matches` came
	// out as the SAME CampaignRef repeated twice while `match_count` kept its scalar 1 — an
	// example that both contradicts its own count and shows two entries for an id a unique
	// index makes single. A reader taking that at face value would build a client that expects
	// duplicates to be normal, which is the opposite of this type's contract.
	//
	// The attribute-level Example(1) is retained: it documents the count's shape in the
	// per-property schema, where no `matches` array sits beside it to contradict it.
	//
	// One match is the shape a caller sees whenever the project owns the id at all — zero is
	// the other real answer, and is already described in words above rather than by example,
	// since an empty array shows a reader nothing about the element shape.
	Example(map[string]any{
		"platform_campaign_id": "24183781329",
		"matches": []map[string]any{
			{
				"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff",
				"brief_id":    "2c8e5a1b-4d3f-4e6a-9b7c-1d2e3f4a5b6c",
			},
		},
		"match_count": 1,
	})
})

// KeywordActionInput is one requested keyword mutation.
//
// Both ids are required and neither is inferable. A criterion id is unique only within its ad
// group, so acting on a criterion id alone would mean guessing the ad group — and a wrong guess
// addresses a DIFFERENT, real keyword rather than failing.
var KeywordActionInput = Type("keyword-action-input", func() {
	// Pattern is digits-only rather than merely non-empty, and that constraint is load-bearing
	// rather than cosmetic: these ids are concatenated into a Google Ads resource name, so the
	// same injection reasoning that governs customerIDRE in the platform client applies here.
	// Declaring it in the design means Goa's request decoder rejects a malformed id before any
	// handler runs, and the client re-validates for non-HTTP callers.
	//
	// MaxLength is 19, not 20, because Google Ads ids are positive int64s and math.MaxInt64
	// ("9223372036854775807") has nineteen digits. A twenty-digit id is digits-only and
	// injection-safe and still cannot name a criterion that exists, so admitting it here only
	// moved its refusal upstream, where Google's PERMANENT rejection came back through a read
	// arm that classifies as a retryable 503.
	//
	// The cap alone is not the whole check and is not meant to be: a digit count cannot rule
	// out "9999999999999999999" (nineteen digits, above math.MaxInt64), "0", or the
	// leading-zero spelling "0305729261". ValidateKeywordActions parses the value instead. This
	// bound exists so the generated decoder refuses the clearly-impossible ids before a handler
	// runs, and so the design and the client agree about what a valid request is.
	Attribute("ad_group_id", String, "The ad group the criterion belongs to. Digits only, and the canonical base-10 spelling of a positive int64.", func() {
		Pattern(`^[0-9]+$`)
		MaxLength(19)
		Example("176216228")
	})
	Attribute("criterion_id", String, "The keyword's ad-group criterion id, as returned by the keywords read. Digits only, and the canonical base-10 spelling of a positive int64.", func() {
		Pattern(`^[0-9]+$`)
		MaxLength(19)
		Example("305729261")
	})
	Attribute("action", String, "What to do to this keyword. REMOVE is IRREVERSIBLE — a removed criterion cannot be re-enabled, only re-created with a new id.", keywordActionEnum)
	Required("ad_group_id", "criterion_id", "action")
})

// keywordItemOutcomeEnum is the per-item outcome of a NON-atomic keyword lever (LFXV2-2665).
// Microsoft Advertising applies a keyword batch item by item — PartialErrors name the items it
// did not apply, and every other item in the same call DID apply — so its results carry one of
// these per entry. Google's batch is atomic and its results carry none (an absent outcome on a
// 200 means "applied, with the rest of the batch").
func keywordItemOutcomeEnum() {
	Enum("APPLIED", "FAILED", "UNCONFIRMED")
}

// KeywordActionResult is one mutation's outcome.
//
// resource_name is OPTIONAL as of LFXV2-2665, and only that: it is still present on EVERY
// Google Ads result, exactly as before, because Google's adapter returns it for every applied
// criterion. Microsoft Advertising has no resource names, and inventing one would hand a caller
// an identifier no Microsoft API accepts. outcome and error_code are new and Microsoft-only.
var KeywordActionResult = Type("keyword-action-result", func() {
	Attribute("ad_group_id", String, "The ad group that was addressed", func() { Example("176216228") })
	Attribute("criterion_id", String, "The criterion (Google Ads) or keyword id (Microsoft Advertising) that was addressed", func() { Example("305729261") })
	Attribute("action", String, "The action that was requested", keywordActionEnum)
	Attribute("resource_name", String, "Google Ads only: the criterion resource name Google returned for the applied mutation. Present on every Google Ads result; absent on Microsoft Advertising, which has no resource names.", func() { Example("customers/1234567890/adGroupCriteria/176216228~305729261") })
	Attribute("outcome", String, "Microsoft Advertising only: this action's own outcome, because a Microsoft batch is applied item by item. APPLIED — Microsoft did not reject it; FAILED — definitely not applied (see error_code); UNCONFIRMED — may have been applied, verify in Microsoft Advertising before retrying. ABSENT on Google Ads, whose batch is atomic: there every result on a 200 was applied.", keywordItemOutcomeEnum)
	Attribute("error_code", String, "Microsoft Advertising only: the platform's machine-readable error code for a FAILED or UNCONFIRMED action, when it named one. NOT_SENT means the request carrying this action was never sent.", func() { Example("CampaignServiceInvalidKeywordId") })
	Required("ad_group_id", "criterion_id", "action")
})

// KeywordActions is the outcome of a keyword-actions request.
//
// There is NO partial success. Every action in the request is applied, or none is — the request
// is sent to Google as a single atomic adGroupCriteria:mutate with partial_failure disabled, so
// a rejected operation rolls the whole batch back. That is deliberate for a spend-affecting
// mutation: a caller pausing eight keywords to stop a budget leak, told that five were paused,
// has to work out which three still spend before they can act again. All-or-nothing means the
// remedy is always "fix the input and resend".
//
// This is not the bulk-mutation shape api-catalog.md rule 5 forbids. That rule is about a single
// call cutting across per-target PERMISSION boundaries — bulk status changes over many
// campaigns. Every criterion here belongs to the one campaign named in the path, which is the
// single permission-evaluated target; the batch is one campaign's keywords, not many campaigns.
var KeywordActions = Type("keyword-actions", func() {
	Attribute("campaign_id", String, "The campaign whose keywords were acted on", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("results", ArrayOf(KeywordActionResult), "Exactly one entry per requested action, in request order, so results[i] answers actions[i]. Google Ads: all applied, or the request failed and none were. Microsoft Advertising: each entry carries its own outcome.")
	Attribute("applied_count", Int, "How many actions were applied. Google Ads: always equal to the number requested — its batch is atomic. Microsoft Advertising: the number of results whose outcome is APPLIED, which can be fewer.", func() { Example(3) })
	Required("campaign_id", "results", "applied_count")
})

// ─── Negative keywords on a live campaign (LFXV2-2665) ───

// negativeKeywordMatchTypeEnum is the match types a negative keyword may carry, across the four
// platforms that take one (LFXV2-2665). Each platform accepts a subset and refuses the rest with
// 400 before it is contacted:
//   - Google Ads: Broad, Phrase, Exact — a negative campaign_criterion of type KEYWORD whose
//     keyword.match_type is BROAD, PHRASE or EXACT
//     (https://developers.google.com/google-ads/api/reference/rpc/v26/KeywordMatchType).
//   - Microsoft Advertising: Exact, Phrase — "The supported values for a negative keyword are
//     Exact and Phrase." (https://learn.microsoft.com/en-us/advertising/campaign-management-service/negativekeyword).
//   - X: Broad, Phrase, Exact — a targeting criterion of type BROAD_KEYWORD, PHRASE_KEYWORD or
//     EXACT_KEYWORD with operator_type NE (https://docs.x.com/x-ads-api/campaign-management).
//   - Reddit: Broad only — the ad group's targeting.excluded_keywords is a plain array of
//     strings with no match type, so Broad stands for "the platform's own, unqualified match" and
//     Exact or Phrase would promise a matching mode Reddit does not offer.
func negativeKeywordMatchTypeEnum() {
	Enum("Exact", "Phrase", "Broad")
}

// negativeKeywordOutcomeEnum adds ALREADY_PRESENT to the per-item outcomes: Microsoft answers
// a re-add of a negative the campaign already has with CampaignServiceNegativeKeywordAlreadyExists
// (4335), and the state the caller asked for then holds. Google Ads reaches the same outcome from
// the other end — its campaignCriteria:mutate is atomic, so a duplicate would fail the whole
// batch, and the adapter reads the campaign's existing negatives first and withholds the ones
// already there rather than sending them.
func negativeKeywordOutcomeEnum() {
	Enum("APPLIED", "ALREADY_PRESENT", "FAILED", "UNCONFIRMED")
}

// NegativeKeywordInput is one negative keyword to add at campaign level.
//
// The Pattern is the transport's half of the text rules: letters, combining marks, digits,
// spaces and & ' - . only. Microsoft's text policy refuses "unnecessary symbols such as @, }{,
// \][, ¤, and §" and mathematical symbols such as <, >, = (https://about.ads.microsoft.com/en-us/policies/text-guidelines),
// and quote and bracket characters are match-type syntax in the Bing UI, so none of them is
// admitted. The adapter re-validates and adds what a regular expression states badly: no two
// punctuation characters adjacent, whitespace collapsed, and the same (text, match type) at
// most once per request. MaxLength is Microsoft's: "The text can contain a maximum of 100
// characters." Goa counts runes, as Microsoft counts characters.
var NegativeKeywordInput = Type("negative-keyword-input", func() {
	Attribute("text", String, "The negative keyword text. Letters, digits, spaces and & ' - . only; at most 100 characters — at most 80 on Google Ads, its own keyword text limit.", func() {
		MinLength(1)
		MaxLength(100)
		Pattern(`^[\p{L}\p{M}\p{N} &'.\-]+$`)
		Example("free download")
	})
	Attribute("match_type", String, "How the negative keyword is compared with a search query. Google Ads: Broad, Phrase or Exact. Microsoft Advertising: Exact or Phrase. X: Broad, Phrase or Exact. Reddit: Broad only (Reddit's excluded keywords carry no match type). Any other value for the platform is 400.", func() {
		negativeKeywordMatchTypeEnum()
		Example("Phrase")
	})
	Required("text", "match_type")
})

// NegativeKeywordResult is one negative keyword's outcome.
var NegativeKeywordResult = Type("negative-keyword-result", func() {
	Attribute("text", String, "The negative keyword text as sent to the platform (trimmed, whitespace collapsed)", func() { Example("free download") })
	Attribute("match_type", String, "The match type as sent to the platform", negativeKeywordMatchTypeEnum)
	Attribute("outcome", String, "APPLIED — added by this request; ALREADY_PRESENT — the campaign (Google Ads, Microsoft) or ad group / line item (Reddit / X) already had it, so the requested state holds; FAILED — definitely not added (see error_code); UNCONFIRMED — may have been added, verify in the ad platform before retrying.", negativeKeywordOutcomeEnum)
	Attribute("negative_keyword_id", String, "The platform's id for a negative keyword this request added: Google's campaign criterion id, Microsoft's NegativeKeyword id, or X's targeting criterion id. Absent on Reddit, where an excluded keyword has no id. Present for ALREADY_PRESENT on Google Ads, which reads the campaign's existing negatives and reports the criterion id it already holds; absent for ALREADY_PRESENT elsewhere, and for FAILED and UNCONFIRMED everywhere.", func() { Example("8475612390") })
	Attribute("error_code", String, "Why a keyword is FAILED. Microsoft Advertising: Microsoft's machine-readable error code, when it named one. Google Ads, Reddit and X: NOT_SENT (the request carrying it was never sent) or REJECTED (the platform refused it); their own text is never returned.", func() { Example("CampaignServiceNegativeKeywordMatchesKeyword") })
	Required("text", "match_type", "outcome")
})

// NegativeKeywords is the outcome of an add-negative-keywords request.
var NegativeKeywords = Type("negative-keywords", func() {
	Attribute("campaign_id", String, "The campaign the negative keywords were added to", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("results", ArrayOf(NegativeKeywordResult), "Exactly one entry per requested negative keyword, in request order, so results[i] answers negative_keywords[i].")
	Attribute("applied_count", Int, "How many requested negative keywords are now on the campaign: results whose outcome is APPLIED or ALREADY_PRESENT.", func() { Example(2) })
	Required("campaign_id", "results", "applied_count")
	// A type-level example, because Goa otherwise fills `results` and `applied_count`
	// independently and can publish a count that disagrees with the list beside it. Two
	// results, both now on the campaign, so applied_count is 2.
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff",
		"results": []map[string]any{
			{"text": "free download", "match_type": "Phrase", "outcome": "APPLIED", "negative_keyword_id": "8475612390"},
			{"text": "torrent", "match_type": "Exact", "outcome": "ALREADY_PRESENT"},
		},
		"applied_count": 2,
	})
})

// ─── Keyword TARGETING on Reddit and X (LFXV2-2665) ───
//
// On Reddit and X a keyword is not a criterion with its own status, as it is on Google Ads and
// Microsoft Advertising: it is one entry in the TARGETING of the ad group (Reddit) or line item
// (X). It cannot be paused, only taken out of the targeting. So these are their own methods
// rather than new kinds on apply-keyword-actions, whose ids are digits-only (X ids are base-36,
// and a Reddit keyword has no id at all — it is identified by its text) and whose PAUSE has no
// meaning here. See docs/knowledge/architecture/keyword-targeting-reddit-x.md.

// KeywordTargetingEntry is one keyword the ad group / line item currently targets.
var KeywordTargetingEntry = Type("keyword-targeting-entry", func() {
	Attribute("keyword", String, "The keyword as the platform reports it.", func() { Example("kubernetes") })
	Attribute("criterion_id", String, "X only: the targeting criterion id that holds this keyword — what remove-keyword-targeting takes for X. Absent on Reddit, where a keyword has no id of its own.", func() { Example("2kzxf") })
	Attribute("match_type", String, "X only: the keyword targeting type X reports (BROAD_KEYWORD, PHRASE_KEYWORD, EXACT_KEYWORD or UNORDERED_KEYWORD). Absent on Reddit.", func() { Example("BROAD_KEYWORD") })
	Required("keyword")
})

// KeywordTargeting is the current keyword targeting of a campaign's ONE ad group or line item.
var KeywordTargeting = Type("keyword-targeting", func() {
	Attribute("campaign_id", String, "The campaign whose targeting was read", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("reddit-ads", "twitter-ads")
		Example("reddit-ads")
	})
	Attribute("targeting_entity_id", String, "The ad group (Reddit) or line item (X) this service created for the campaign, whose targeting this is.", func() { Example("t5_ag") })
	Attribute("keywords", ArrayOf(KeywordTargetingEntry), "The POSITIVE keywords the ad group / line item targets now, in the order the platform reported them. Empty when it targets none (every X campaign this service creates targets none: only an operator can add them, in X Ads Manager). Negative / excluded keywords are not listed.")
	Attribute("revision", String, "Reddit only: a fingerprint of the ad group's WHOLE targeting as read. remove-keyword-targeting requires it back and refuses (409) when the targeting has changed since, so a removal is never applied to a targeting the caller did not see. Absent on X.", func() { Example("sha256:5e1b7f0c2a9d4e3b8c6a1f0e9d8c7b6a5f4e3d2c1b0a9f8e7d6c5b4a3f2e1d0c") })
	Required("campaign_id", "platform", "targeting_entity_id", "keywords")
})

// adStrengthEnum is Google's AdStrengthEnum (v23; unchanged at v26). The platform client reports any value
// outside it as UNKNOWN, so the closed enum cannot fail a response when Google adds one.
var adStrengthEnum = []any{"UNSPECIFIED", "UNKNOWN", "PENDING", "NO_ADS", "POOR", "AVERAGE", "GOOD", "EXCELLENT"}

// AdStrengthAd is Google's Ad Strength rating of one ad (#768).
var AdStrengthAd = Type("ad-strength-ad", func() {
	Attribute("ad_group_id", String, "Google's ad group id", func() { Example("123456789") })
	Attribute("ad_group_name", String, "The ad group's name as Google holds it", func() { Example("Kubernetes") })
	Attribute("ad_id", String, "Google's ad id", func() { Example("987654321") })
	Attribute("ad_type", String, "Google's ad type, verbatim (e.g. RESPONSIVE_SEARCH_AD, RESPONSIVE_DISPLAY_AD, DEMAND_GEN_MULTI_ASSET_AD)", func() { Example("RESPONSIVE_SEARCH_AD") })
	Attribute("status", String, "The ad's status on Google: ENABLED or PAUSED", func() { Example("ENABLED") })
	Attribute("ad_strength", String, "Google's Ad Strength. ABSENT when Google returned no rating, which means not rated, never POOR. Ad types Google does not rate report UNSPECIFIED.", func() {
		Enum(adStrengthEnum...)
		Example("AVERAGE")
	})
	Attribute("action_items", ArrayOf(String), "Google's own suggestions for raising the rating, in Google's order and wording (at most 20). Empty when it has none.", func() {
		Example([]string{"Add more headlines"})
	})
	Attribute("approval_status", String, "Google's policy approval of the ad (#814): ad_group_ad.policy_summary.approval_status. DISAPPROVED ads do not serve; APPROVED_LIMITED serve with limits. A value outside this list is reported as UNKNOWN. ABSENT when Google returned none.", func() {
		Enum("UNSPECIFIED", "UNKNOWN", "DISAPPROVED", "APPROVED_LIMITED", "APPROVED", "AREA_OF_INTEREST_ONLY")
		Example("APPROVED")
	})
	Attribute("review_status", String, "Where Google's policy review of the ad stands (#814): ad_group_ad.policy_summary.review_status. A value outside this list is reported as UNKNOWN. ABSENT when Google returned none.", func() {
		Enum("UNSPECIFIED", "UNKNOWN", "REVIEW_IN_PROGRESS", "REVIEWED", "UNDER_APPEAL", "ELIGIBLE_MAY_SERVE")
		Example("REVIEWED")
	})
	Required("ad_group_id", "ad_group_name", "ad_id", "ad_type", "status", "action_items")
})

// AdStrengthAssetGroup is the rating of one Performance Max asset group (#768).
var AdStrengthAssetGroup = Type("ad-strength-asset-group", func() {
	Attribute("asset_group_id", String, "Google's asset group id", func() { Example("555000111") })
	Attribute("asset_group_name", String, "The asset group's name as Google holds it", func() { Example("KubeCon EU") })
	Attribute("status", String, "The asset group's status on Google: ENABLED or PAUSED", func() { Example("ENABLED") })
	Attribute("ad_strength", String, "Google's Ad Strength for the asset group; absent when not rated.", func() {
		Enum(adStrengthEnum...)
		Example("GOOD")
	})
	Required("asset_group_id", "asset_group_name", "status")
})

// CampaignAdStrength is a live read of one Google campaign's Ad Strength (#768).
var CampaignAdStrength = Type("campaign-ad-strength", func() {
	Attribute("campaign_id", String, "This service's campaign id", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "Google's campaign id that was read", func() { Example("24623363261") })
	Attribute("platform", String, "The campaign's platform", func() {
		Enum("google-ads")
		Example("google-ads")
	})
	Attribute("read_at", String, "When the platform was read (RFC 3339, UTC)", func() {
		Format(FormatDateTime)
		Example("2026-12-12T10:00:00Z")
	})
	Attribute("ads", ArrayOf(AdStrengthAd), "Every ENABLED or PAUSED ad in the campaign's ENABLED or PAUSED ad groups, ordered by ad group then ad id; at most 50.")
	Attribute("asset_groups", ArrayOf(AdStrengthAssetGroup), "Performance Max only: every ENABLED or PAUSED asset group, by id; at most 50. Empty for any other campaign type.")
	Attribute("truncated", Boolean, "True when the campaign holds more than 50 ads or 50 asset groups and the extra ones are not listed.")
	Required("campaign_id", "platform_campaign_id", "platform", "read_at", "ads", "asset_groups", "truncated")
})

// KeywordTargetingRemovalInput names one keyword to take out of the targeting. Exactly one field
// applies per platform; the adapter refuses an item that names the other.
var KeywordTargetingRemovalInput = Type("keyword-targeting-removal-input", func() {
	// Never sent upstream: on Reddit the keyword is only COMPARED with the targeting the service
	// read, and what is written back is that read list minus the matches. So the bound is a
	// sanity cap, not a platform limit.
	Attribute("keyword", String, "Reddit: the keyword to remove, exactly as get-keyword-targeting reported it. Compared exactly — case and any surrounding whitespace included, nothing trimmed — and echoed back unchanged; an all-whitespace keyword is refused.", func() {
		MinLength(1)
		MaxLength(200)
		Example("kubernetes")
	})
	// Base-36 alphanumerics, the shape of every X entity id: interpolated into the DELETE path,
	// so the Pattern is the transport's half of the path-injection guard the client repeats.
	Attribute("criterion_id", String, "X: the targeting criterion id to delete, as get-keyword-targeting reported it.", func() {
		Pattern(`^[A-Za-z0-9]+$`)
		MaxLength(32)
		Example("2kzxf")
	})
})

// KeywordTargetingRemovalResult is one removal's outcome.
var KeywordTargetingRemovalResult = Type("keyword-targeting-removal-result", func() {
	Attribute("keyword", String, "Reddit: the keyword this result answers, as requested", func() { Example("kubernetes") })
	Attribute("criterion_id", String, "X: the targeting criterion this result answers, as requested", func() { Example("2kzxf") })
	Attribute("outcome", String, "APPLIED — the keyword is no longer targeted; FAILED — definitely not removed (see error_code); UNCONFIRMED — may have been removed, read the targeting again before retrying.", keywordItemOutcomeEnum)
	Attribute("error_code", String, "For a FAILED or UNCONFIRMED item: NOT_SENT (the request carrying it was never sent), NOT_FOUND (X holds no such live criterion any more), WOULD_EMPTY (X only: not sent, because a fresh read just before it showed it is now the last keyword targeted), or REJECTED (the platform refused it). The platform's own text is never returned.", func() { Example("NOT_SENT") })
	Required("outcome")
})

// KeywordTargetingRemovals is the outcome of a remove-keyword-targeting request.
var KeywordTargetingRemovals = Type("keyword-targeting-removals", func() {
	Attribute("campaign_id", String, "The campaign whose targeting was changed", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("results", ArrayOf(KeywordTargetingRemovalResult), "Exactly one entry per requested removal, in request order, so results[i] answers keywords[i]. Reddit: one write carries every removal, so all entries share one outcome. X: one DELETE per criterion, each with its own outcome; the targeting is re-read before each, and an item that would now remove the last keyword is not sent (WOULD_EMPTY).")
	Attribute("applied_count", Int, "How many results are APPLIED.", func() { Example(2) })
	Required("campaign_id", "results", "applied_count")
	// A type-level example, for the reason NegativeKeywords has one: two APPLIED results, so
	// applied_count is 2. Reddit-shaped (keyword, no criterion_id), as one request is one
	// platform's.
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff",
		"results": []map[string]any{
			{"keyword": "kubernetes", "outcome": "APPLIED"},
			{"keyword": "service mesh", "outcome": "APPLIED"},
		},
		"applied_count": 2,
	})
})

// KeywordTargetingAdditionResult is one positive keyword add's outcome (#564 gap 12 X, #891 Reddit).
var KeywordTargetingAdditionResult = Type("keyword-targeting-addition-result", func() {
	Attribute("keyword", String, "The keyword this result answers, as normalized: trimmed, first spelling of a case-insensitive duplicate kept.", func() { Example("kubernetes") })
	Attribute("criterion_id", String, "The X targeting criterion, or the Google Ads ad group criterion, that holds the keyword: the one this request created (APPLIED), or the one the line item or ad group already had (ALREADY_PRESENT). Absent for FAILED and UNCONFIRMED, and always absent on Reddit, whose keywords have no id.", func() { Example("2kzxf") })
	Attribute("outcome", String, "APPLIED — added by this request; ALREADY_PRESENT — the line item (X, as a broad keyword) or ad group (Reddit; Google Ads with the same match type, ENABLED) already targets it, so nothing was sent (on Google Ads a cpc_bid sent with it is not applied); FAILED — definitely not added (see error_code); UNCONFIRMED — may have been added, read the keyword targeting again before retrying.", negativeKeywordOutcomeEnum)
	Attribute("error_code", String, "Why a keyword is FAILED: NOT_SENT (the request carrying it was never sent), REJECTED (the platform refused it) or, on Google Ads, PAUSED (the ad group already holds it with that match type but PAUSED, so nothing was sent and it does not serve; remove it with apply-keyword-actions and add it again). The platform's own text is never returned.", func() { Example("NOT_SENT") })
	Attribute("match_type", String, "Google Ads only (G28): the keyword's match type, since one text may be added under two. Absent on X and Reddit.", negativeKeywordMatchTypeEnum)
	Required("keyword", "outcome")
})

// KeywordAdditionInput is one positive keyword for a Google Ads Search ad group (G28, #926).
var KeywordAdditionInput = Type("keyword-addition-input", func() {
	Attribute("text", String, "The keyword text. Letters, digits, spaces and & ' - . only (the negative add's rule); 1-80 characters after trimming, internal whitespace collapsed.", func() {
		MinLength(1)
		MaxLength(200)
		Pattern(`^[\p{L}\p{M}\p{N}\s&'.\-]+$`)
		Example("kubernetes security")
	})
	Attribute("match_type", String, "Exact, Phrase or Broad.", func() {
		negativeKeywordMatchTypeEnum()
		Example("Phrase")
	})
	Attribute("cpc_bid", Float64, "Optional: the keyword's own max CPC in whole units of the ad account's currency (the create path's googleAdsConfig.keywords[].cpcBid, #869): 0.01 to 100000, 0 or absent for none (the ad group's bid applies). Only on a Manual CPC campaign; otherwise 409.", func() {
		Minimum(0)
		Maximum(100000)
		Example(1.5)
	})
	Required("text", "match_type")
})

// KeywordTargetingAdditions is the outcome of an add-keyword-targeting request.
var KeywordTargetingAdditions = Type("keyword-targeting-additions", func() {
	Attribute("campaign_id", String, "The campaign whose targeting was changed", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("ad_group_id", String, "Google Ads only (G28): the ad group the keywords were added to. Absent on X and Reddit.", func() { Example("158201342877") })
	Attribute("results", ArrayOf(KeywordTargetingAdditionResult), "Exactly one entry per DISTINCT requested keyword after normalization (trimmed; a case-insensitive repeat is dropped, first spelling kept; on Google Ads per text and match type), in request order. On X one POST per keyword sent, each with its own outcome; on Reddit one PATCH carries every new keyword, which share its outcome; on Google Ads one mutate per keyword, each with its own outcome.")
	Attribute("applied_count", Int, "How many requested keywords the line item or ad group now targets: results whose outcome is APPLIED or ALREADY_PRESENT.", func() { Example(2) })
	Required("campaign_id", "results", "applied_count")
	// A type-level example, for the reason NegativeKeywords has one: two results, both now
	// targeted, so applied_count is 2.
	Example(map[string]any{
		"campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff",
		"results": []map[string]any{
			{"keyword": "kubernetes", "criterion_id": "2kzxf", "outcome": "APPLIED"},
			{"keyword": "cloud native", "criterion_id": "2kzxg", "outcome": "ALREADY_PRESENT"},
		},
		"applied_count": 2,
	})
})

// MetaAdSet is one ad set under a Meta campaign, read live (LFXV2-2665). Never persisted.
var MetaAdSet = Type("meta-ad-set", func() {
	Attribute("id", String, "The Meta ad set id", func() { Example("120210000000000888") })
	Attribute("listed", Boolean, "false for an ad set that DELIVERED in the window but that Meta's ad-set listing did not return (typically deleted or archived since): its counters are this campaign's spend, so they are reported, but every descriptive field is absent.", func() { Example(true) })
	Attribute("name", String, "The ad set's name as Meta holds it. Absent when not reported.", func() { Example("KubeCon NA — Leads — US") })
	Attribute("status", String, "The ad set's CONFIGURED status as Meta reports it (ACTIVE, PAUSED, DELETED, ARCHIVED). Absent when not reported.", func() { Example("PAUSED") })
	Attribute("effective_status", String, "The ad set's EFFECTIVE status as Meta reports it (e.g. CAMPAIGN_PAUSED when the ad set is ACTIVE but its campaign is not). Reported verbatim; Meta grows this set without notice. Absent when not reported.", func() { Example("CAMPAIGN_PAUSED") })
	Attribute("bid_strategy", String, "The ad set's bid_strategy as Meta reports it. Absent when not reported.", func() { Example("LOWEST_COST_WITHOUT_CAP") })
	Attribute("budget_type", String, "Which budget the ad set holds. ABSENT when it holds none of its own — Campaign Budget Optimization keeps the budget on the campaign, shared across its ad sets.", func() {
		Enum("daily", "lifetime")
		Example("daily")
	})
	Attribute("budget_amount", String, "The ad set's budget in WHOLE units of `currency`, two decimals, converted from the minor units Meta reports with the account currency's own offset (100 for most currencies, 1 for zero-decimal ones such as JPY). ABSENT when there is no ad-set budget, or when the currency's minor-unit scale is not one this service knows — never rendered at a guessed scale.", func() { Example("50.00") })
	Attribute("impressions", Int64, "Impressions over the window. 0 when Meta reported no delivery for this ad set.", func() { Example(1840) })
	Attribute("clicks", Int64, "Clicks over the window.", func() { Example(42) })
	Attribute("cost_micros", Int64, "Spend over the window in micro-units of `currency`.", func() { Example(12340000) })
	Attribute("ctr", Float64, "clicks/impressions, 0 when impressions is 0.", func() { Example(0.0228) })
	Attribute("recorded", Boolean, "true for an ad set this service created for the campaign (an id the campaign row recorded at dispatch): one, or several on a campaign made with metaConfig.adSets. Always false on an adopted campaign, which records no ad set.", func() { Example(true) })
	Attribute("deliberately_paused", Boolean, "true when this is a `recorded` ad set and the campaign row holds a DELIBERATE pause of it made through toggle-meta-ad-set-status: resuming the campaign (toggle-campaign-status ACTIVE) leaves this ad set PAUSED, and only resuming it through toggle-meta-ad-set-status clears this. It is this service's record, not Meta's — `status` is what Meta reports. After a pause whose outcome was UNCONFIRMED it is normally true (unknown is treated as paused), but this is NOT guaranteed: when that 503 said the pause's record could not be confirmed, or that the write lock was lost, it may be false — re-read it, and if it is false pause the ad set again before resuming the campaign; never assume it from the 503 alone. Always false on an adopted campaign.", func() { Example(false) })
	Attribute("issues", ArrayOf(MetaDeliveryIssue), "Meta brief E4: the ad set's issues_info, what Meta says keeps it from delivering, in Meta's order, at most 10. Absent when Meta reported none.")
	Attribute("learning_phase", MetaLearningPhase, "The ad set's learning phase (#993, Meta's learning_stage_info). Absent when Meta reported none: it does so only for ACTIVE ad sets, not for Dynamic Creative ones, and not for every ad account.")
	Required("id", "listed", "impressions", "clicks", "cost_micros", "ctr", "recorded", "deliberately_paused")
})

// MetaAdSets is the live ad-set read for one Meta campaign.
var MetaAdSets = Type("meta-ad-sets", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "The Meta campaign id the ad sets were read under.", func() { Example("120210000000000555") })
	Attribute("window", String, "The reporting window the counters cover.", metricsWindowEnum)
	Attribute("currency", String, "The ad account's ISO 4217 currency; `budget_amount` and `cost_micros` are denominated in it.", func() { Example("USD") })
	Attribute("read_at", String, "When Meta was read (RFC3339, UTC).", func() { Format(FormatDateTime) })
	Attribute("ad_sets", ArrayOf(MetaAdSet), "Every ad set the listing returned, in Meta's order, then any unlisted ad set that delivered in the window, by id. Empty when the campaign has none.")
	Attribute("ad_set_count", Int, "len(ad_sets).", func() { Example(1) })
	Required("campaign_id", "platform_campaign_id", "window", "currency", "read_at", "ad_sets", "ad_set_count")
	Example(map[string]any{
		"campaign_id":          "6f9619ff-8b86-d011-b42d-00c04fc964ff",
		"platform_campaign_id": "120210000000000555",
		"window":               "last_30_days",
		"currency":             "USD",
		"read_at":              "2026-10-08T09:30:00Z",
		"ad_sets": []map[string]any{
			{
				"id": "120210000000000888", "listed": true, "name": "KubeCon NA — Leads — US",
				"status": "ACTIVE", "effective_status": "ACTIVE", "bid_strategy": "LOWEST_COST_WITHOUT_CAP",
				"budget_type": "daily", "budget_amount": "50.00",
				"impressions": 1840, "clicks": 42, "cost_micros": 12340000, "ctr": 0.0228, "recorded": true,
				"deliberately_paused": false,
			},
		},
		"ad_set_count": 1,
	})
})

// MetaLearningPhase is a Meta ad set's learning_stage_info (#993).
var MetaLearningPhase = Type("meta-learning-phase", func() {
	Attribute("status", String, "LEARNING (delivery is still being optimized, so results are less stable), SUCCESS (the ad set left the learning phase) or FAIL (it is not getting enough results to leave it). Reported verbatim.", func() { Example("LEARNING") })
	Attribute("conversions", Int64, "Conversions since the ad set's last significant edit, which restarts the phase. Absent when Meta sent none, and on SUCCESS, where Meta always sends 0.", func() { Example(12) })
	Required("status")
})

// MetaDeliveryIssue is one issues_info entry of a Meta ad or ad set (Meta brief E4).
var MetaDeliveryIssue = Type("meta-delivery-issue", func() {
	Attribute("error_code", Int64, "issues_info error_code. Absent when Meta sent none.", func() { Example(1815869) })
	Attribute("error_summary", String, "issues_info error_summary: Meta's short text, bounded to 1000 bytes, control characters removed. Absent when empty.", func() { Example("Ad account payment issue") })
	Attribute("error_message", String, "issues_info error_message: Meta's longer text, on the same terms as error_summary.", func() { Example("Your ads are not running because of a payment issue.") })
	Attribute("error_type", String, "issues_info error_type: HARD_ERROR (the ad or ad set cannot deliver) or SOFT_ERROR (delivery is limited). Absent when not an enum token.", func() { Example("HARD_ERROR") })
	Attribute("level", String, "issues_info level: where the issue sits (ad, ad set or campaign), as Meta sent it. Absent when not reported.", func() { Example("AD") })
})

// MetaAdReviewReason is one ad_review_feedback entry of a Meta ad (Meta brief E4).
var MetaAdReviewReason = Type("meta-ad-review-reason", func() {
	Attribute("scope", String, "global for ad_review_feedback.global, or the placement_specific field the reason applies to (e.g. instagram).", func() { Example("global") })
	Attribute("key", String, "Meta's reason key, verbatim (free text, bounded to 200 bytes).", func() { Example("Unacceptable business practices") })
	Attribute("description", String, "Meta's description of the reason (free text, bounded to 1000 bytes). Absent when Meta sent none.", func() { Example("Ads must not promote products or services that are deceptive.") })
	Required("scope", "key")
})

// metaRankingDoc is the shared description tail of the three Meta ad rankings (Meta brief E5).
const metaRankingDoc = " over the window, verbatim from Insights (e.g. ABOVE_AVERAGE, AVERAGE, BELOW_AVERAGE_35, BELOW_AVERAGE_20, BELOW_AVERAGE_10, UNKNOWN). Meta ranks an ad only once it has enough impressions; the value is passed on as Meta sends it, so a renderer must accept an unknown value. Absent when Meta reported none or the value is not an enum token."

// MetaAd is one ad under a Meta ad set, read live (decision D7 first step). Never persisted.
var MetaAd = Type("meta-ad", func() {
	Attribute("id", String, "The Meta ad id", func() { Example("120210000000000999") })
	Attribute("listed", Boolean, "false for an ad that DELIVERED in the window but that Meta's ad listing did not return (typically deleted or archived since, or beyond the listing cap when `truncated` is true): its counters are this ad set's spend, so they are reported, but every descriptive field is absent.", func() { Example(true) })
	Attribute("name", String, "The ad's name as Meta holds it. Absent when not reported.", func() { Example("KubeCon NA — Leads — Image A") })
	Attribute("status", String, "The ad's CONFIGURED status as Meta reports it (ACTIVE, PAUSED, DELETED, ARCHIVED). Absent when not reported.", func() { Example("ACTIVE") })
	Attribute("effective_status", String, "The ad's EFFECTIVE status as Meta reports it (e.g. ADSET_PAUSED, PENDING_REVIEW, DISAPPROVED). Reported verbatim; Meta grows this set without notice. Absent when not reported.", func() { Example("ACTIVE") })
	Attribute("creative_id", String, "The id of the ad's creative. Absent when not reported.", func() { Example("120210000000000777") })
	Attribute("creative_name", String, "The creative's name. Absent when not reported.", func() { Example("KubeCon NA — Image A") })
	Attribute("impressions", Int64, "Impressions over the window. 0 when Meta reported no delivery for this ad.", func() { Example(920) })
	Attribute("clicks", Int64, "Clicks over the window.", func() { Example(21) })
	Attribute("cost_micros", Int64, "Spend over the window in micro-units of `currency`.", func() { Example(6170000) })
	Attribute("ctr", Float64, "clicks/impressions, 0 when impressions is 0.", func() { Example(0.0228) })
	Attribute("deliberately_paused", Boolean, "true when this is an ad of a recorded ad set and the campaign row holds a DELIBERATE pause of it made through toggle-meta-ad-status (#550): resuming the campaign (toggle-campaign-status ACTIVE) leaves this ad PAUSED, and only resuming it through toggle-meta-ad-status clears this. It is this service's record, not Meta's — `status` is what Meta reports. The same caveats as list-meta-ad-sets `deliberately_paused` apply after an UNCONFIRMED 503.", func() { Example(false) })
	Attribute("review_reasons", ArrayOf(MetaAdReviewReason), "Meta brief E4: the ad's ad_review_feedback, why Meta's review disapproved it (global first, then per placement, each by key), at most 10. Absent when Meta reported none.")
	Attribute("issues", ArrayOf(MetaDeliveryIssue), "Meta brief E4: the ad's issues_info, what Meta says keeps it from delivering, in Meta's order, at most 10. Absent when Meta reported none.")
	Attribute("quality_ranking", String, "Meta brief E5: the ad's quality ranking"+metaRankingDoc, func() { Example("ABOVE_AVERAGE") })
	Attribute("engagement_rate_ranking", String, "Meta brief E5: the ad's engagement rate ranking"+metaRankingDoc, func() { Example("AVERAGE") })
	Attribute("conversion_rate_ranking", String, "Meta brief E5: the ad's conversion rate ranking"+metaRankingDoc, func() { Example("BELOW_AVERAGE_35") })
	Required("id", "listed", "impressions", "clicks", "cost_micros", "ctr", "deliberately_paused")
})

// MetaAds is the live ad read for one ad set of a Meta campaign.
var MetaAds = Type("meta-ads", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "The Meta campaign id the ad set was proven to belong to.", func() { Example("120210000000000555") })
	Attribute("ad_set_id", String, "The Meta ad set id the ads were read under.", func() { Example("120210000000000888") })
	Attribute("window", String, "The reporting window the counters cover.", metricsWindowEnum)
	Attribute("currency", String, "The ad account's ISO 4217 currency; `cost_micros` is denominated in it.", func() { Example("USD") })
	Attribute("read_at", String, "When Meta was read (RFC3339, UTC).", func() { Format(FormatDateTime) })
	Attribute("truncated", Boolean, "true when the ad LISTING reported more ads than the page cap allows (5 pages of 100): `ads` then holds the ads that were read, not every ad of the ad set. Delivery is never truncated — the Insights read is all or nothing.", func() { Example(false) })
	Attribute("ads", ArrayOf(MetaAd), "Every ad the listing returned, in Meta's order, then any unlisted ad that delivered in the window, by id. Empty when the ad set has none.")
	Attribute("ad_count", Int, "len(ads).", func() { Example(1) })
	Required("campaign_id", "platform_campaign_id", "ad_set_id", "window", "currency", "read_at", "truncated", "ads", "ad_count")
	Example(map[string]any{
		"campaign_id":          "6f9619ff-8b86-d011-b42d-00c04fc964ff",
		"platform_campaign_id": "120210000000000555",
		"ad_set_id":            "120210000000000888",
		"window":               "last_30_days",
		"currency":             "USD",
		"read_at":              "2026-10-15T09:30:00Z",
		"truncated":            false,
		"ads": []map[string]any{
			{
				"id": "120210000000000999", "listed": true, "name": "KubeCon NA — Leads — Image A",
				"status": "ACTIVE", "effective_status": "ACTIVE",
				"creative_id": "120210000000000777", "creative_name": "KubeCon NA — Image A",
				"impressions": 920, "clicks": 21, "cost_micros": 6170000, "ctr": 0.0228,
				"deliberately_paused": false,
			},
		},
		"ad_count": 1,
	})
})

// MetaAdSetStatusChange is the outcome of toggle-meta-ad-set-status.
var MetaAdSetStatusChange = Type("meta-ad-set-status-change", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("ad_set_id", String, "The ad set whose status was addressed", func() { Example("120210000000000888") })
	Attribute("requested_status", String, "The status requested", func() {
		Enum("ACTIVE", "PAUSED")
		Example("PAUSED")
	})
	Attribute("previous_status", String, "The configured status the pre-write read observed.", func() { Example("ACTIVE") })
	Attribute("outcome", String, "APPLIED — Meta confirmed the change. ALREADY_IN_STATE — the pre-write read showed the ad set already at the requested status, so NOTHING WAS SENT. (A write whose outcome is unknown is never a 200: it is a 503 saying the change is unconfirmed.)", func() {
		Enum("APPLIED", "ALREADY_IN_STATE")
		Example("APPLIED")
	})
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. It CHANGES when the call records or clears the deliberate pause of a recorded ad set (a PAUSE of it, or a confirmed resume of it while paused on record); otherwise it is UNCHANGED — the ad set's status itself is not stored on the campaign row.")
	Required("campaign_id", "ad_set_id", "requested_status", "outcome")
})

// metaAdPreviewFormat is model.MetaAdPreviewFormats (TestMetaAdPreviewRequest_MatchesTheRuntimeRules).
func metaAdPreviewFormat() {
	Enum("facebook_feed", "facebook_feed_desktop", "facebook_stories", "facebook_reels", "instagram_feed", "instagram_stories", "instagram_reels")
	Example("instagram_feed")
}

// MetaAdPreview is Meta's preview of one ad (get-meta-ad-preview, #1132).
var MetaAdPreview = Type("meta-ad-preview", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "The Meta campaign id the ad was proven to belong to.", func() { Example("120210000000000555") })
	Attribute("ad_set_id", String, "The Meta ad set id the ad was proven to belong to.", func() { Example("120210000000000888") })
	Attribute("ad_id", String, "The Meta ad id previewed.", func() { Example("120210000000000999") })
	Attribute("format", String, "The ad format previewed.", metaAdPreviewFormat)
	Attribute("preview_url", String, "The address of Meta's preview page, to show in an iframe: always https on www.facebook.com. It may grant access to the preview, so do not store, cache or log it; read it again when it is needed. Meta documents it as valid for 24 hours and visible only to people with a role on the ad account.", func() {
		Example("https://www.facebook.com/ads/api/preview_iframe.php?d=EXAMPLE")
	})
	Attribute("width", Int, "The iframe's width in pixels. Absent when Meta gave no usable one.", func() { Example(274) })
	Attribute("height", Int, "The iframe's height in pixels. Absent when Meta gave no usable one.", func() { Example(213) })
	Attribute("read_at", String, "When Meta was read (RFC3339, UTC).", func() { Format(FormatDateTime) })
	Attribute("cache_control", String, "Cache-Control header value: always no-store.", func() { Example("no-store") })
	Required("campaign_id", "platform_campaign_id", "ad_set_id", "ad_id", "format", "preview_url", "read_at", "cache_control")
})

// MetaAdDraftPreview is Meta's preview of an ad that does not exist (preview-meta-ad-draft, #1185).
var MetaAdDraftPreview = Type("meta-ad-draft-preview", func() {
	Attribute("format", String, "The ad format previewed.", metaAdPreviewFormat)
	Attribute("preview_url", String, "The address of Meta's preview page, to show in an iframe: always https on www.facebook.com. It may grant access to the preview, so do not store, cache or log it; ask again when it is needed. Meta documents it as valid for 24 hours and visible only to people with a role on the ad account.", func() {
		Example("https://www.facebook.com/ads/api/preview_iframe.php?d=EXAMPLE")
	})
	Attribute("width", Int, "The iframe's width in pixels. Absent when Meta gave no usable one.", func() { Example(274) })
	Attribute("height", Int, "The iframe's height in pixels. Absent when Meta gave no usable one.", func() { Example(213) })
	Attribute("read_at", String, "When Meta was read (RFC3339, UTC).", func() { Format(FormatDateTime) })
	Attribute("cache_control", String, "Cache-Control header value: always no-store.", func() { Example("no-store") })
	Required("format", "preview_url", "read_at", "cache_control")
})

// MetaAdStatusChange is the outcome of toggle-meta-ad-status (#550).
var MetaAdStatusChange = Type("meta-ad-status-change", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("ad_set_id", String, "The ad set the ad was proven to belong to", func() { Example("120210000000000888") })
	Attribute("ad_id", String, "The ad whose status was addressed", func() { Example("120210000000000999") })
	Attribute("requested_status", String, "The status requested", func() {
		Enum("ACTIVE", "PAUSED")
		Example("PAUSED")
	})
	Attribute("previous_status", String, "The configured status the pre-write read observed.", func() { Example("ACTIVE") })
	Attribute("outcome", String, "APPLIED — Meta confirmed the change. ALREADY_IN_STATE — the pre-write read showed the ad already at the requested status, so NOTHING WAS SENT. (A write whose outcome is unknown is never a 200: it is a 503 saying the change is unconfirmed.)", func() {
		Enum("APPLIED", "ALREADY_IN_STATE")
		Example("APPLIED")
	})
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. It CHANGES when the call records or clears the deliberate pause of an ad of a recorded ad set; otherwise it is UNCHANGED — the ad's status itself is not stored on the campaign row.")
	Required("campaign_id", "ad_set_id", "ad_id", "requested_status", "outcome")
})

// MetaAdAdd is the outcome of add-meta-ad (#1105).
var MetaAdAdd = Type("meta-ad-add", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("ad_set_id", String, "The campaign's recorded ad set, which the new ad is in", func() { Example("120210000000000888") })
	Attribute("ad_id", String, "The NEW ad's id: the id toggle-meta-ad-status takes.", func() { Example("120210000000001001") })
	Attribute("creative_id", String, "The new ad's creative.", func() { Example("120210000000001002") })
	Attribute("video_id", String, "The video uploaded for the new ad. Absent without `video_asset_id`.", func() { Example("9100000000001") })
	Attribute("status", String, "The new ad's configured status: PAUSED, or ACTIVE when `activate` was true and Meta confirmed it.", func() {
		Enum("PAUSED", "ACTIVE")
		Example("PAUSED")
	})
	Attribute("replaced_ad_id", String, "The ad `replaces_ad_id` named, now PAUSED. Absent when nothing was replaced.", func() { Example("120210000000000999") })
	Attribute("replaced_outcome", String, "The pause of the replaced ad, as toggle-meta-ad-status reports it: APPLIED, or ALREADY_IN_STATE when it was already paused (nothing sent). Absent when nothing was replaced.", func() {
		Enum("APPLIED", "ALREADY_IN_STATE")
		Example("APPLIED")
	})
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. Adding an ad records nothing on the row, so it is UNCHANGED unless a replace recorded the old ad's pause.")
	Required("campaign_id", "ad_set_id", "ad_id", "creative_id", "status")
})

// RedditEntityStatusChange is the outcome of toggle-reddit-ad-group-status and
// toggle-reddit-ad-status (cs#900).
var RedditEntityStatusChange = Type("reddit-entity-status-change", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("entity", String, "What was addressed: one ad group or one ad", func() {
		Enum("ad_group", "ad")
		Example("ad_group")
	})
	Attribute("entity_id", String, "The Reddit id of the ad group or ad whose status was addressed", func() { Example("2054937812345678901") })
	Attribute("requested_status", String, "The status requested", func() {
		Enum("ACTIVE", "PAUSED")
		Example("PAUSED")
	})
	Attribute("previous_status", String, "The configured_status the pre-write read observed.", func() { Example("ACTIVE") })
	Attribute("outcome", String, "APPLIED — Reddit confirmed the change. ALREADY_IN_STATE — the pre-write read showed the entity already at the requested status, so NOTHING WAS SENT. (A write whose outcome is unknown is never a 200: it is a 503 saying the change is unconfirmed.)", func() {
		Enum("APPLIED", "ALREADY_IN_STATE")
		Example("APPLIED")
	})
	Attribute("deliberately_paused", Boolean, "This service's record after the call: true when the campaign row now holds a DELIBERATE pause of this ad group or ad, so toggle-campaign-status ACTIVE leaves it PAUSED; false after a confirmed resume. It is this service's record, not Reddit's.", func() { Example(true) })
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. It CHANGES when the call records or clears the deliberate pause; otherwise it is UNCHANGED — the entity's status itself is not stored on the campaign row.")
	Required("campaign_id", "entity", "entity_id", "requested_status", "outcome", "deliberately_paused")
})

// LinkedInCreativeStatusChange is the outcome of toggle-linkedin-creative-status (cs#982).
var LinkedInCreativeStatusChange = Type("linkedin-creative-status-change", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("creative_id", String, "The LinkedIn creative id whose status was addressed (the tail of urn:li:sponsoredCreative:{id}, as the creative performance read reports it)", func() { Example("412345678") })
	Attribute("requested_status", String, "The status requested", func() {
		Enum("ACTIVE", "PAUSED")
		Example("PAUSED")
	})
	Attribute("previous_status", String, "The creative's intendedStatus the pre-write read observed (ACTIVE, PAUSED or DRAFT).", func() { Example("ACTIVE") })
	Attribute("outcome", String, "APPLIED — LinkedIn confirmed the change. ALREADY_IN_STATE — the pre-write read showed the creative already at the requested status, so NOTHING WAS SENT. (A write whose outcome is unknown is never a 200: it is a 503 saying the change is unconfirmed.)", func() {
		Enum("APPLIED", "ALREADY_IN_STATE")
		Example("APPLIED")
	})
	Attribute("deliberately_paused", Boolean, "This service's record after the call: true when the campaign row now holds a DELIBERATE pause of this creative, so toggle-campaign-status ACTIVE leaves it PAUSED; false after a confirmed resume. It is this service's record, written before LinkedIn is, not LinkedIn's.", func() { Example(true) })
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. It CHANGES when the call records or clears the deliberate pause; otherwise it is UNCHANGED — the creative's status itself is not stored on the campaign row.")
	Required("campaign_id", "creative_id", "requested_status", "outcome", "deliberately_paused")
})

// LinkedInCreativeAdd is the outcome of add-linkedin-creative (cs#1035).
var LinkedInCreativeAdd = Type("linkedin-creative-add", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("creative_id", String, "The NEW LinkedIn creative's id (the tail of urn:li:sponsoredCreative:{id}): the id toggle-linkedin-creative-status takes.", func() { Example("412345679") })
	Attribute("post_urn", String, "The dark post the new creative sponsors.", func() { Example("urn:li:share:7012345678901234567") })
	Attribute("intended_status", String, "The new creative's intendedStatus: DRAFT, or ACTIVE when `activate` was true and LinkedIn confirmed it. LinkedIn reviews a new creative before it serves.", func() {
		Enum("DRAFT", "ACTIVE")
		Example("ACTIVE")
	})
	Attribute("replaced_creative_id", String, "The creative `replaces_creative_id` named, now PAUSED. Absent when nothing was replaced.", func() { Example("412345678") })
	Attribute("replaced_outcome", String, "The pause of the replaced creative, as toggle-linkedin-creative-status reports it: APPLIED, or ALREADY_IN_STATE when it was already paused (nothing sent). Absent when nothing was replaced.", func() {
		Enum("APPLIED", "ALREADY_IN_STATE")
		Example("APPLIED")
	})
	Attribute("deliberately_paused", Boolean, "When replacing: true when the campaign row now holds a DELIBERATE pause of the replaced creative, so toggle-campaign-status ACTIVE leaves it PAUSED. Absent when nothing was replaced.", func() { Example(true) })
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. Adding a creative records nothing on the row, so it is UNCHANGED unless a replace recorded the old creative's pause.")
	Required("campaign_id", "creative_id", "post_urn", "intended_status")
})

// LinkedInCampaignArchive is the outcome of archive-linkedin-campaign (cs#1040).
var LinkedInCampaignArchive = Type("linkedin-campaign-archive", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("previous_status", String, "The campaign's status on LinkedIn as the pre-write read observed it (PAUSED, DRAFT, COMPLETED or ARCHIVED).", func() { Example("PAUSED") })
	Attribute("outcome", String, "APPLIED — LinkedIn confirmed the campaign ARCHIVED. ALREADY_IN_STATE — the read showed it ARCHIVED already, so NOTHING WAS SENT. (A write whose outcome is unknown is never a 200: it is a 503 saying the archive is unconfirmed.)", func() {
		Enum("APPLIED", "ALREADY_IN_STATE")
		Example("APPLIED")
	})
	Attribute("archived_at", String, "When this service recorded the archive (RFC 3339, UTC): the campaign row's linkedInArchivedAt. It is this service's record, not LinkedIn's.", func() {
		Format(FormatDateTime)
		Example("2026-12-23T10:00:00Z")
	})
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. It CHANGES when the archive is recorded on the row; an ALREADY_IN_STATE call on a row that already records it leaves it UNCHANGED.")
	Required("campaign_id", "outcome", "archived_at")
})

// RedditAdCreativeChange is the outcome of change-reddit-ad-creative (cs#945).
var RedditAdCreativeChange = Type("reddit-ad-creative-change", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("ad_id", String, "The Reddit id of the ad whose creative was changed", func() { Example("2054937812345678999") })
	Attribute("post_id", String, "The NEW promoted post this call authored, which the ad now shows.", func() { Example("t3_1abcdef") })
	Attribute("previous_post_id", String, "The post the ad showed before, as the pre-write read observed it. That post is NOT deleted, and other ads may still use it: a split create points the ads of every ad group at the same post. Absent when Reddit reported none.", func() { Example("t3_0fedcba") })
	Attribute("click_url_changed", Boolean, "true when `click_url` was supplied and sent as the ad's new click URL; false when the ad kept its click URL (the new post then points at it).", func() { Example(false) })
	Attribute("etag", String, "ETag header value: the campaign row's version after this call. It CHANGES only when the campaign row records the ad's post (a one-ad-per-variant create's `variantAds`), which is updated to the new post; otherwise it is UNCHANGED.")
	Required("campaign_id", "ad_id", "post_id", "click_url_changed")
})

// RedditCampaignEntity is one ad group or ad a Reddit campaign's create recorded, as
// list-reddit-campaign-entities reports it (cs#911). Never persisted.
var RedditCampaignEntity = Type("reddit-campaign-entity", func() {
	Attribute("id", String, "The Reddit id of the ad group or ad, as the campaign row records it: the id toggle-reddit-ad-group-status or toggle-reddit-ad-status takes.", func() { Example("2054937812345678901") })
	Attribute("kind", String, "ad_group or ad", func() {
		Enum("ad_group", "ad")
		Example("ad_group")
	})
	Attribute("name", String, "The entity's name as Reddit reports it. Absent when Reddit reported none, and on every entry Reddit was not read for or that is a `conflict`; kept on an `unknown` entry whose only fault is an unrecognised configured_status.", func() { Example("KubeCon NA — Communities") })
	Attribute("parent_ad_group_id", String, "For an ad: the ad group the campaign row records it in, or, for an ad the row lists under no ad group, the recorded ad group Reddit reports it under once read. Absent on an ad group, and on such an ad when it was not read.", func() { Example("2054937812345678901") })
	Attribute("targeting", String, "For an ad group: the targeting type the create recorded for it — communities (subreddits and interests) or keywords — on a create that split them into one ad group each. Absent when the ad group carries every dimension the create had, on a row written before it was recorded, and on an ad.", func() {
		Enum("communities", "keywords")
		Example("communities")
	})
	Attribute("read_state", String, "read — Reddit was read and reports the entity under the connection's ad account, this campaign and (for an ad) an ad group the row records it in; `configured_status` is set. unknown — it was not read (an invalid recorded id, or the time allowed for the call ran out), the read failed, Reddit named no ad account for it, or Reddit reported a configured_status this service does not recognise; `configured_status` is absent. conflict — Reddit reports it under another ad account, under another or no campaign, or (for an ad) under another or no ad group; nothing Reddit reported is returned and its levers will refuse it with a 409.", func() {
		Enum("read", "unknown", "conflict")
		Example("read")
	})
	Attribute("configured_status", String, "The entity's CONFIGURED status as Reddit reports it (ACTIVE, PAUSED, ARCHIVED or DELETED), read live. Present only when `read_state` is `read`.", func() {
		Enum("ACTIVE", "PAUSED", "ARCHIVED", "DELETED")
		Example("ACTIVE")
	})
	Attribute("deliberately_paused", Boolean, "true when the campaign row holds a DELIBERATE pause of this entity made through toggle-reddit-ad-group-status or toggle-reddit-ad-status: resuming the campaign (toggle-campaign-status ACTIVE) leaves it PAUSED, and only a confirmed resume through its lever clears this. It is this service's record, not Reddit's — `configured_status` is what Reddit reports — and it is reported whatever `read_state` is.", func() { Example(false) })
	Attribute("reason", String, "Why `read_state` is not `read`: a fixed sentence, never Reddit's text. Absent when it is `read`.", func() {
		Example("Reddit could not be read for this entity, so its status is unknown; read again later")
	})
	Required("id", "kind", "read_state", "deliberately_paused")
	// An explicit example, so generated samples never pair `read_state: read` with a `reason`
	// (or an unknown entry with a `configured_status`): each attribute's own example would.
	Example(map[string]any{
		"id": "2054937812345678901", "kind": "ad_group", "name": "KubeCon NA — Communities",
		"targeting": "communities", "read_state": "read", "configured_status": "ACTIVE",
		"deliberately_paused": false,
	})
})

// RedditCampaignEntities is the result of list-reddit-campaign-entities (cs#911).
var RedditCampaignEntities = Type("reddit-campaign-entities", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "The Reddit campaign id the entities were checked against.", func() { Example("t3_abc123") })
	Attribute("read_at", String, "When Reddit was read (RFC3339, UTC); when nothing needed reading, when the row was examined.", func() { Format(FormatDateTime) })
	Attribute("entities", ArrayOf(RedditCampaignEntity), "Every ad group and ad the create recorded, in creation order: each ad group followed by the ads the row records in it, then any recorded ad the row lists under no ad group. Empty when the campaign records none (see `reason`).")
	Attribute("entity_count", Int, "len(entities).", func() { Example(2) })
	Attribute("truncated", Boolean, "true when the campaign row records more ad groups and ads than one read covers (24, twice what a create can record): `entities` holds the first ones only. A well-formed row never sets it.", func() { Example(false) })
	Attribute("reason", String, "Set only when `entities` is empty: why there is nothing to list (an adopted campaign records no ad groups or ads). A fixed sentence.")
	Attribute("etag", String, "ETag header value: the campaign row's version that `deliberately_paused` was read from. Pass it as If-Match to toggle-reddit-ad-group-status / toggle-reddit-ad-status.")
	Required("campaign_id", "platform_campaign_id", "read_at", "entities", "entity_count", "truncated")
	Example(map[string]any{
		"campaign_id":          "6f9619ff-8b86-d011-b42d-00c04fc964ff",
		"platform_campaign_id": "t3_abc123",
		"read_at":              "2026-12-19T09:30:00Z",
		"entities": []map[string]any{
			{
				"id": "2054937812345678901", "kind": "ad_group", "name": "KubeCon NA — Communities",
				"targeting": "communities", "read_state": "read", "configured_status": "ACTIVE",
				"deliberately_paused": false,
			},
			{
				"id": "2054937812345678999", "kind": "ad", "name": "KubeCon NA — Ad A",
				"parent_ad_group_id": "2054937812345678901", "read_state": "read", "configured_status": "PAUSED",
				"deliberately_paused": true,
			},
		},
		"entity_count": 2,
		"truncated":    false,
	})
})

// EmailCopySection is one ordered block of AI-generated email copy. Replaces a single flat
// `body` HTML blob with the same rich_text/button/divider decomposition the reference
// implementation's prompt already asks the model to produce (see
// internal/service/email_copy.go's composeEmailCopyPrompt): the model is instructed to emit a
// separate JSON object per button rather than embed an <a> inside the rich-text HTML, so the
// wire shape now matches what the model is actually told to return instead of asking
// parseEmailCopyResponse to re-derive one from the other.
//
// Only three types ever come FROM the model: rich_text, button, divider. image, image_row and
// social_icons sections are system-injected after generation (sponsor logos, footer, social
// links) and never appear in a model response — the type enum is intentionally not a superset
// of every section kind the rendered email may eventually contain.
var EmailCopySection = Type("email-copy-section", func() {
	Attribute("type", String, "Which kind of section this is", func() {
		Enum("rich_text", "button", "divider")
		Example("rich_text")
	})
	Attribute("html", String, "Inline HTML for the section (rich_text sections only) -- paragraphs/lists with inline CSS, no outer <div> or <style> tag", func() {
		MaxLength(8000)
		Example("<p>We're excited to invite you...</p>")
	})
	Attribute("text", String, "Button label (button sections only)", func() {
		MaxLength(50)
		Example("Register Now")
	})
	Attribute("url", String, "Button destination URL (button sections only)", func() {
		MaxLength(2000)
		Example("https://example.com/register")
	})
	Required("type")
})

// EmailCopy holds AI-generated email copy for a campaign brief.
var EmailCopy = Type("email-copy", func() {
	Attribute("subject", String, "Email subject line", func() {
		MaxLength(200)
		Example("Join Us at KubeCon 2026")
	})
	Attribute("preheader", String, "Email preheader text (preview summary)", func() {
		MaxLength(150)
		Example("Register now and shape the future of cloud native computing")
	})
	Attribute("sections", ArrayOf(EmailCopySection), "Ordered content sections making up the email body, in display order")
	Required("subject", "preheader", "sections")
})

// EventDetailsResult is what fetch-event-url returns: the metadata extracted from an
// event page, plus where in the page it came from.
//
// Deliberately a NAMED type rather than Any. Any renders as `{}` in the generated
// OpenAPI, so every generated client returns an untyped value and no consumer can
// discover or validate the shape — the fields would exist only in prose. The cost of
// naming it is that the shape becomes a contract, which is the point.
//
// Every attribute is OPTIONAL except extracted_from. A page that yields a name and
// nothing else is a normal, useful result — the endpoint's own contract is that a
// missing NAME is the only emptiness worth refusing (400), because a brief with no
// event name is not a draft of anything. Marking the rest Required would turn each
// ordinary omission into a server-side validation failure on a response, which is the
// worst possible place to discover it.
//
// url is the page's own DECLARED landing page (JSON-LD `url` / `og:url`), falling back to
// the URL that was fetched only when the page declares none — see the attribute's own
// description. It is not called registration_url on purpose: the dispatchers treat that as
// the link an ad sends a human to, and an event's landing page is frequently not its
// registration form. A caller that wants them to be the same says so when it creates the
// brief.
var EventDetailsResult = Type("event-details", func() {
	Attribute("event_name", String, "Event name", func() { Example("KubeCon + CloudNativeCon Europe 2026") })
	Attribute("description", String, "Event description")
	Attribute("location", String, "Event location as written on the page — free text, not a resolved place")
	Attribute("start_date", String, "Event start date exactly as the page states it; NOT normalised to RFC 3339, because the source rarely is")
	Attribute("end_date", String, "Event end date, same caveat as start_date")
	Attribute("image", String, "Event image URL")
	Attribute("url", String, "The event's own landing page, as the page declares it (JSON-LD url / og:url), falling back to the URL that was fetched when it declares none. NOT necessarily the fetched URL: a caller commonly pastes a link carrying tracking parameters, and the page's declared canonical is the better destination for an ad")
	Attribute("extracted_from", String, "Which strategy produced this record — the whole record came from exactly one of them", func() {
		Enum("jsonld", "opengraph", "fallback")
	})
	Required("extracted_from")
})

// CampaignUpdateInput is the mutable campaign payload (replace).
var CampaignUpdateInput = Type("campaign-update-input", func() {
	Attribute("campaign_name", String, "Campaign name")
	Attribute("status", String, "Campaign status")
	Attribute("config", Any, "Campaign configuration snapshot")
	Required("campaign_name", "status")
})

// CreativeAsset is an uploaded image asset a Meta ad creative can reference by id.
// It is insert-only (no version/ETag): the bytes are immutable once stored, and the
// upload is idempotent per (brief, content checksum) — re-uploading identical bytes
// returns the existing asset rather than creating a second row. The one value a re-upload
// may write is role, and only to fill one that is unset (#716).
var CreativeAsset = Type("creative-asset", func() {
	Attribute("id", String, "Creative asset UUID", func() { Format(FormatUUID) })
	Attribute("project_id", String, "Owning project")
	Attribute("brief_id", String, "Parent brief")
	Attribute("mime_type", String, "Stored MIME type, as verified from the bytes (not merely the declared header). video/mp4 since #586, application/pdf since #665, application/x-subrip since #1068.", func() {
		Enum("image/png", "image/jpeg", "video/mp4", "application/pdf", "application/x-subrip")
	})
	Attribute("byte_size", Int64, "Size of the stored image in bytes")
	Attribute("checksum", String, "Lowercase-hex SHA-256 digest of the stored bytes; the dedupe key within a brief")
	// width/height are OPTIONAL — not in Required below — and the reason is a fact about the
	// data, not a hedge. They were added in the release that began recording them (migration
	// 000047), so an asset uploaded before it has no dimensions and never will until a backfill
	// runs. Absent therefore means UNKNOWN, which is a different answer from any number this
	// field could carry, and marking them Required would force the transport to publish a
	// fabricated 0 for those rows — a shape no image has, and one a client matching assets to
	// platform slots would read as "fails every minimum".
	Attribute("width", Int, "Pixel width, as read from the image header at upload. Absent for an asset stored before the service recorded dimensions.", func() {
		Minimum(1)
	})
	Attribute("height", Int, "Pixel height, as read from the image header at upload. Absent for an asset stored before the service recorded dimensions.", func() {
		Minimum(1)
	})
	// role is OPTIONAL for the reason width/height are: absent is a real answer ("unset"), and
	// the asset plan places an unset asset by shape in ad-image slots but never in a logo slot (#772).
	Attribute("role", String, creativeAssetRoleDescription, func() {
		Enum("logo", "image")
	})
	// created SELECTS the upload response status and is deliberately NOT Required, so it stays
	// out of every other representation of this type (get/list responses never set it).
	//
	// The upload is idempotent on (brief_id, checksum), so a re-upload of identical bytes returns
	// the EXISTING row — fully populated, same id, the FIRST upload's created_at. Nothing in the
	// row distinguishes that from a genuine creation, so an unconditional 201 told a retrying
	// client it had created a resource when nothing was created. This attribute carries the
	// distinction to the transport, which renders it as 201 vs 200.
	// The Example is PINNED rather than left to Goa, and the reason is a limitation worth
	// recording. Both success arms $ref this one shared CreativeAsset schema, so the document
	// carries ONE example for both 200 and 201 — there is no per-arm example to render. Left
	// unpinned, Goa picks an enum member per rendering, which produced a document showing
	// 201 with "false" and 200 with "true": exactly backwards, and more misleading than a
	// single arm being unillustrated, because it inverts the mapping the Tag actually applies.
	//
	// "true" is the pinned value because it is the 201 arm, the one this endpoint's Tag
	// SELECTS on; the 200 arm is the default. The status is authoritative either way — the
	// Tag below drives selection at runtime and is pinned by tests at the service, encoder and
	// wire layers — so this only fixes what a reader of the document sees.
	Attribute("created", String, "\"true\" when this request stored the asset; \"false\" when an identical upload already existed. Set only on the upload response, where it selects 201 vs 200.", func() {
		Enum("true", "false")
		Example("true")
	})
	Required("id", "project_id", "brief_id", "mime_type", "byte_size", "checksum")
})

// creativeAssetRoleDescription is shared by the upload payload and the CreativeAsset result so
// the two can never describe the rule differently.
const creativeAssetRoleDescription = "What the asset is for (#716): \"logo\" or \"image\". It marks the asset so the asset plan (get-asset-plan) keeps a logo in logo slots and an image out of them: a logo is eligible only for a logo slot, and an image never fills one. Absent means unset: the asset fills ad-image slots by shape but never a logo slot (#772), so only a logo-role asset makes a logo slot covered. A re-upload of the same bytes fills an unset role and never changes a set one."

// CreativeSlotAssignment is one platform image slot and the stored assets that fill it.
//
// It carries `requirement` — the slot's rule rendered as a sentence — even on a slot that is
// FULL, because the operator's next question after "what fits here" is "what else would".
// Re-deriving that sentence client-side would mean shipping every platform's geometry to the
// browser and keeping two copies of it in step.
var CreativeSlotAssignment = Type("creative-slot-assignment", func() {
	Attribute("slot_key", String, "Stable identifier for this slot: platform/channel/slot, or platform/slot where the platform has a single ad shape. It is the join key between a plan row and an operator override, so it survives a round trip through a client unchanged.")
	Attribute("platform", String, "Campaign platform this slot belongs to, using the same identifier a campaign config carries (\"google-ads\").")
	Attribute("channel", String, "Ad channel within the platform whose rules differ from its siblings (\"PERFORMANCE_MAX\", \"DEMAND_GEN\", \"DISPLAY\"). Absent where the platform has a single ad shape.")
	Attribute("slot", String, "Wire name of the slot within its channel — the asset field type or payload array key a campaign config puts this image under.")
	Attribute("label", String, "Operator-facing name of the slot. It NAMES ITS CHANNEL, because three Google channels each have a slot called \"logo image\" under different rules and a bare \"logo image\" would not say which creative is meant.")
	Attribute("requirement", String, "The slot's rule as a sentence an operator can act on — ratio, tolerance and pixel floor, plus the byte cap where one applies.")
	Attribute("asset_ids", ArrayOf(String, func() { Format(FormatUUID) }), "Assets assigned to this slot, best fit first. An asset may appear in several slots: one library feeds every platform, and the same square image legitimately serves a 1:1 slot on each. It never appears twice within one slot.")
	Attribute("min_count", Int, "Images the platform requires in this slot. 0 marks the slot optional.")
	Attribute("max_count", Int, "Images the platform will accept in this slot. 0 means the platform states no per-slot ceiling; a shared ceiling across sibling slots may still apply.")
	Required("slot_key", "platform", "slot", "label", "requirement", "asset_ids", "min_count", "max_count")
})

// CreativeSlotGap is one requirement the library cannot meet.
//
// A gap is first-class output, not an error: a plan with gaps is a correct and complete answer
// about a library that is not yet complete, and it is the most useful thing this endpoint
// produces. Only REQUIRED shortfalls appear — an optional slot left empty is simply an optional
// slot left empty, and listing it would bury the shortfalls that actually block a launch.
//
// The fields are flat rather than nesting a slot, because a gap may span SEVERAL slots: Google
// requires Demand Gen's landscape and square marketing images only of each other, so the
// shortfall belongs to the pair and `slot_key` is then absent.
var CreativeSlotGap = Type("creative-slot-gap", func() {
	Attribute("platform", String, "Campaign platform whose rule is unmet.")
	Attribute("channel", String, "Ad channel whose rule is unmet. Absent where the platform has a single ad shape.")
	Attribute("slot_key", String, "The slot this shortfall belongs to. ABSENT when the requirement spans several slots and no single one of them is required on its own.")
	Attribute("label", String, "Operator-facing name of the unmet requirement.")
	Attribute("need", Int, "How many more images the requirement needs beyond what the plan could assign. Always at least 1.", func() { Minimum(1) })
	Attribute("reason", String, "What is missing and what would satisfy it, as the sentence an operator takes back to their designer. It names every shape that would close the gap, not just one, so an either-or requirement does not send someone to produce an image they did not need.")
	Required("platform", "label", "need", "reason")
})

// CreativeAssetPlan is the whole computed grid: which stored assets fit which platform slots,
// and what is still missing.
//
// It is a pure READ. Nothing is written, no asset is attached to anything, and calling it twice
// with an unchanged library returns an identical plan — so a client may call it as often as it
// likes while the operator is still deciding, and an operator override replaces a row here
// rather than racing it.
var CreativeAssetPlan = Type("creative-asset-plan", func() {
	Attribute("platforms", ArrayOf(String), "The platforms this plan covers, after defaulting — echoed so a caller who sent no filter knows what was actually evaluated.")
	Attribute("assignments", ArrayOf(CreativeSlotAssignment), "Every slot that received at least one asset, in platform catalog order.")
	Attribute("gaps", ArrayOf(CreativeSlotGap), "Every required slot or cross-slot rule the library leaves short. Empty means this library can fill every requested platform.")
	Attribute("unclassified", ArrayOf(String, func() { Format(FormatUUID) }), "Assets whose dimensions were never recorded, so their shape is unknown. They are NOT counted against any slot and NOT reported as failing one: unknown is a different answer from wrong, and a dimension backfill makes them classifiable without the operator doing anything.")
	Attribute("unused", ArrayOf(String, func() { Format(FormatUUID) }), "Assets whose dimensions are known and which this plan did not place in any slot. Wider than \"nothing would accept them\": an asset also appears here when every slot that would take it was already filled to its minimum, or when a sibling slot had already spent a shared group ceiling. The mirror of gaps: not only \"what am I missing\" but \"which of the files I just dropped is this plan not using\" — with no gaps reported, what is listed here is surplus rather than unusable.")
	// All five are Required so a client never has to tell an omitted list from an empty one.
	// Empty gaps is the answer that means "ready to launch", and it has to be expressible.
	Required("platforms", "assignments", "gaps", "unclassified", "unused")
})

// CreativeAssetList is the brief's creative-asset library: every stored asset, plus the
// quota the next upload will be judged against.
//
// The quota fields are on the LIST rather than only in the 409 an upload returns, and that is
// the point of putting them here. A folder upload sends many files in sequence; without the
// limits up front the only way to discover the brief is full is to send file 51 and be
// refused, having already paid for fifty round trips. With them, a client knows before it
// starts how many assets and how many bytes it may still add.
//
// `count` and `bytes_used` are served rather than left for the client to derive from `assets`.
// They are computed from the same rows the server read, so they are by construction the figures
// the upload path's quota check will compare against — a client that totalled `assets` itself
// would be reimplementing that check, and would diverge the moment an asset exists that the
// caller cannot see (there are none today).
var CreativeAssetList = Type("creative-asset-list", func() {
	Attribute("assets", ArrayOf(CreativeAsset), "Every asset stored for this brief, oldest first. Each carries metadata only — the image bytes are served by the signed creative-asset URL, never inline here.")
	Attribute("count", Int, "Number of assets stored for this brief.")
	Attribute("count_limit", Int, "Maximum assets one brief may hold. An upload that would exceed it is refused with 409 reason=creative_asset_quota_exceeded.")
	Attribute("bytes_used", Int64, "Total stored bytes across those assets.")
	Attribute("bytes_limit", Int64, "Maximum total stored bytes one brief may hold. Enforced alongside count_limit; either one alone bounds the wrong thing — a count cap still admits that many maximum-sized images, and a byte cap alone still admits unboundedly many tiny ones.")
	// All five are Required, including the two totals that look redundant beside `assets`.
	// A client that has to decide whether `count` was omitted or is genuinely zero cannot
	// tell an empty library from a field the server declined to compute, and "0 of 100 used"
	// is exactly the state a folder picker must render correctly.
	Required("assets", "count", "count_limit", "bytes_used", "bytes_limit")
})

// ─── Brief + campaign service ───

var _ = Service("lfx-v2-campaign-service-briefs", func() {
	Description("Manage campaign briefs and their subordinate platform campaigns, including async multi-platform creation.")

	Security(JWTAuth)

	Method("create-brief", func() {
		Description("Create a brief.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			// Slug-only on CREATE: project_id becomes the campaign-name attribution key,
			// so a UUID here would break the slug-based join (projectSlugAttr rejects it).
			projectSlugAttr()
			Attribute("brief", BriefInput)
			Required("project_id", "brief")
		})
		Result(Brief)
		commonBriefErrors()
		indexWaitErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs")
			Header("bearer_token:Authorization")
			Response(StatusCreated, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
		})
	})

	Method("find-brief", func() {
		Description("Find the saved brief for an event slug. Returns 404 when the event has no brief yet, which is the ordinary first-time-generation case — the caller then generates one and POSTs it to create-brief.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			// NO MaxLength: BriefData.event_slug is uncapped and the column is unbounded
			// TEXT, so any cap here would make a brief the create contract accepted
			// permanently unrecallable — the caller would get a validation error instead of
			// its saved brief, then collide on re-create.
			//
			// MinLength(1) here is SAFE because BriefInput.event_slug — the CREATE/UPDATE
			// payload — carries the same constraint. (Not BriefData: it stays unconstrained
			// on purpose, because the Brief RESPONSE type References it and goa copies
			// validations through Reference, which would make an already-persisted
			// empty-slug row undecodable by generated clients. See the note on BriefData.)
			// It did not originally: goa's Required() only checks that the JSON
			// key is present, so an explicit "" was creatable and would then have been
			// unrecallable through this endpoint — a 400 instead of the documented 404/200.
			// The two contracts must stay in sync; loosening either one reopens that gap.
			Attribute("event_slug", String, "Event slug derived from the event page URL.", func() {
				Example("kubecon-eu-2026")
				MinLength(1)
			})
			// One event holds a paid brief and an email SERIES at the same time (000030), so the
			// slug alone no longer names a brief. Both are OPTIONAL and default to the paid
			// surface's identity, which is what every caller predating this meant: paid was the
			// only surface whose brief could be saved, so an omitted pair addresses exactly the
			// row such a caller would have found before.
			Attribute("delivery_type", String, "Delivery surface the brief was authored for.", func() {
				Enum("paid-marketing", "email", "survey", "newsletter")
				Default("paid-marketing")
				Example("email")
			})
			Attribute("stage", String, "Stage within a send series. Empty for paid, which has no series. An email brief's stage names one send in the event's series; a survey brief's names the asset it promotes.", func() {
				briefStageEnum()
				Default("")
				Example("Registration Push")
			})
			Required("project_id", "event_slug")
		})
		Result(Brief)
		commonBriefErrors()
		HTTP(func() {
			// A query param, not a path segment: the slug is caller-derived free text, and
			// a lookup that legitimately MISSES is the common case (404 = generate one).
			GET("/projects/{project_id}/briefs")
			Param("event_slug")
			Param("delivery_type")
			Param("stage")
			Header("bearer_token:Authorization")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
		})
	})

	Method("get-brief", func() {
		Description("Get a brief; returns ETag.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			Required("project_id", "brief_id")
		})
		Result(Brief)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}")
			Header("bearer_token:Authorization")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
		})
	})

	Method("update-brief", func() {
		Description("Replace a brief (requires If-Match).")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			ifMatchAttr()
			Attribute("brief", BriefInput)
			Required("project_id", "brief_id", "brief")
		})
		Result(Brief)
		commonBriefErrors()
		indexWaitErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			PUT("/projects/{project_id}/briefs/{brief_id}")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("approve-brief", func() {
		Description("Approve a brief for campaign creation.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			// Reuse the shared If-Match attribute (carries Example("3")) so Goa
			// generates a valid numeric CLI example instead of a prose placeholder
			// that parseBriefIfMatch would reject.
			ifMatchAttr()
			Required("project_id", "brief_id")
		})
		Result(Brief)
		commonBriefErrors()
		indexWaitErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/approve")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("delete-brief", func() {
		Description("Archive a brief (soft delete).")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			Required("project_id", "brief_id")
		})
		commonBriefErrors()
		indexWaitErrors()
		HTTP(func() {
			DELETE("/projects/{project_id}/briefs/{brief_id}")
			Header("bearer_token:Authorization")
			Response(StatusNoContent)
			briefErrorResponses()
			indexWaitResponses()
		})
	})

	Method("fetch-event-url", func() {
		Description("Fetch an event page and extract its details, for pre-filling a brief. Does not create anything.")
		Payload(func() {
			bearerToken()
			// Slug-only, matching create-brief: the details returned here go straight
			// into a brief, whose project_id is the campaign-name attribution key, so
			// accepting a UUID here would let a caller fetch under one identifier and
			// create under another.
			projectSlugAttr()
			Attribute("url", String, "Event page URL to fetch. Must be http or https.", func() {
				Example("https://events.linuxfoundation.org/kubecon-cloudnativecon-europe/")
			})
			Required("project_id", "url")
		})
		Result(EventDetailsResult)
		commonBriefErrors()
		HTTP(func() {
			// POST, not GET, though it creates nothing: the URL is a request BODY
			// parameter. As a query parameter it would be written verbatim into access
			// logs, proxy logs and browser history at every hop, and this endpoint makes
			// the service fetch it — so the parameter is the interesting part of the
			// request, not incidental. It is also unbounded in length, which query
			// strings handle badly.
			POST("/projects/{project_id}/fetch-event-url")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("upload-creative-asset", func() {
		Description("Upload an image, MP4 video or PDF document asset for a brief so an ad creative can reference it by id. Synchronous: the asset is validated (PNG/JPEG decoded with a size limit; MP4 and PDF checked structurally) and stored, then the asset id is returned. An MP4 (content_type video/mp4, #586) is checked structurally rather than decoded: it must open with an ftyp box of an MP4 brand, its top-level boxes must tile the file exactly, and it must carry moov and mdat boxes; it is stored with no width or height, and only an X campaign (twitterConfig.videoAssetId, #564: the authored tweet's video or the website card's media) or a LinkedIn video variant (linkedInConfig.variants[].videoAssetId, #586: all variants or none, a SINGLE_VIDEO campaign, 400 unless LINKEDIN_ADS_VIDEO_ENABLED is \"true\"; api-catalog LinkedInConfig variant videos) or a Reddit video post (redditConfig.videoAssetId, #549, behind REDDIT_VIDEO_ENABLED) consumes it — every image slot refuses a video asset at dispatch. A PDF (content_type application/pdf, #665) is likewise checked structurally (the PDF header, and the file must end with its final end-of-file marker, within its last 1024 bytes and followed only by whitespace) and stored with no width or height; only a LinkedIn document ad (linkedInConfig.documentAssetId, format \"document\", 400 unless LINKEDIN_ADS_DOCUMENT_ENABLED is \"true\") consumes it — every image and video slot refuses a PDF at dispatch, and a signed asset URL never serves one. An SRT caption file (content_type application/x-subrip, #1068) is checked structurally (UTF-8, at most 1,000,000 bytes, cues of an index, an HH:MM:SS,mmm --> HH:MM:SS,mmm timing line ending after it starts, and text) and stored with no width or height; only a LinkedIn video variant's captions (linkedInConfig.variants[].captionsAssetId, or add-creative captions_asset_id, 400 unless LINKEDIN_ADS_VIDEO_CAPTIONS_ENABLED is \"true\") consume it, and every other slot refuses it. Re-uploading identical bytes to the same brief returns the existing asset (idempotent). This does not touch any ad platform; the account-scoped Meta image_hash is resolved later, at campaign dispatch. Meta and Microsoft Advertising consume stored assets: a Microsoft Advertising campaign names one by microsoftConfig.imageAssetId, and at dispatch it is uploaded to the ad account's media library (an account-scoped MediaId) and attached to the campaign as an image ad extension; Microsoft accepts at most 76,800 bytes and 40x20 to 2592x2048 pixels. A Reddit campaign can also reference the asset (redditConfig.imageAssetId, or a carousel card's carouselCards[].imageAssetId behind REDDIT_CAROUSEL_ENABLED, #661), served to Reddit at a short-lived signed URL when that feature is configured. An X (Twitter) campaign may also reference the asset as the image of its authored tweet (twitterConfig.imageAssetId, at most 5 MiB for X); its X media key is likewise resolved at dispatch. LinkedIn consumes them too: a linkedInConfig variant names one by imageAssetId, and at dispatch it is uploaded once through LinkedIn's Images API (an organization-owned image URN) and used as that dark post's article thumbnail; LinkedIn accepts at most 5,000,000 bytes and 640x360 to 7680x4320 (horizontal), 360x360 to 4320x4320 (square) or 360x640 to 2430x4320 (vertical) pixels. A LinkedIn carousel card (linkedInConfig.format \"carousel\", #665, 400 unless LINKEDIN_ADS_CAROUSEL_ENABLED is \"true\") names one by carouselCards[].imageAssetId; a carousel takes 2 to 10 cards, each a square (1:1) image of at most 10,000,000 bytes and 4320x4320 pixels. A brief's library is bounded by a per-brief quota on both count and total stored bytes; an upload that would exceed either is refused with 409 and reason creative_asset_quota_exceeded, and list-creative-assets publishes the ceilings and the current totals so a client can see the headroom before it uploads. A re-upload of identical bytes is idempotent and is NOT judged against the quota, since it stores nothing. An archived brief returns 404, matching every other access to a brief's children.")
		Payload(func() {
			bearerToken()
			// Permissive project identifier (UUID or slug), matching the other brief
			// sub-resources: project_id here only scopes ownership/authz. Unlike
			// create-campaigns it is never stamped into a campaign name or used as the
			// connection-lookup key — the asset is bound to a campaign later by its
			// asset id, so the slug-only constraint does not apply.
			projectIDAttr()
			briefIDAttr()
			Attribute("content_type", String, "Declared MIME type of the uploaded bytes. The bytes are re-sniffed server-side and must match; the stored mime_type is the verified one.", func() {
				Enum("image/png", "image/jpeg", "video/mp4", "application/pdf", "application/x-subrip")
			})
			// The image rides in the JSON body as a base64 STRING, declared as one rather
			// than as a Goa Bytes attribute. This is the transport choice: Goa-native, no
			// multipart machinery, and a contract that describes the wire truthfully — see
			// the attribute's own comment for why Bytes could not.
			//
			// MinLength/MaxLength put the accepted size in the contract and the OpenAPI
			// document, and the generated validator applies them before the handler runs.
			// They bound the ENCODED string in characters, which is the unit that string is
			// measured in at every layer that sees it. The DECODED 30 MiB ceiling is a
			// separate constraint on a separate quantity, enforced after decoding by the
			// handler (maxCreativeStoredBytes) and by a table CHECK on byte_size
			// (migration 000029).
			Attribute("bytes", String, "The image or video, base64-encoded (RFC 4648 standard alphabet, padded). Decoded server-side; the decoded file must not exceed 30 MiB.", func() {
				// STRING, not Bytes, and the reason is that the published contract must
				// describe the wire truthfully.
				//
				// Goa emits a Bytes attribute as `type: string, format: binary`, which in
				// OAS3 means RAW OCTETS — while the transport here is application/json, so
				// the field is unavoidably a base64 STRING. That mismatch is not cosmetic: a
				// strict generator reading the document builds a client that sends raw bytes
				// the server cannot decode. It is unconditional in the generator
				// (goa v3.25.3 http/codegen/openapi/v3/types.go:179-180 sets
				// `s.Format = "binary"` for every Bytes attribute, with no DSL or Meta
				// override), so the field TYPE has to change; the generator cannot be told
				// otherwise. Declared as String it publishes `type: string`, with a
				// description and an example that state base64 explicitly.
				//
				// It does NOT publish `format: byte` (OAS3's spelling of base64), and not for
				// want of trying: goa v3.25.3 validates Format() against a fixed whitelist
				// (expr.IsSupportedValidationFormat, attribute.go:999) with no byte/base64
				// member, and `openapi:extension:` meta can only add x- prefixed keys, never
				// `format`. A plain string is nonetheless HONEST where `format: binary` was
				// WRONG: an unformatted string tells a generator "a string, see the
				// description", which it passes through untouched, whereas `format: binary`
				// actively instructs it to send raw octets the server cannot decode.
				//
				// What this gives up: the generated payload carries a string, so the service
				// decodes it (decodeCreativeBytes in internal/service) instead of receiving a
				// []byte. That decode is where malformed base64 becomes a 400 rather than a
				// panic or a 500. The media type is unchanged — this is still
				// application/json, not multipart.
				// MinLength/MaxLength now count CHARACTERS of the base64 string, which is the
				// unit this attribute is actually measured in — and it is the same unit the
				// figure below was always stated in, so the number does not move.
				//
				// This is the change that makes the constraint mean what it says. As a Bytes
				// attribute the generated validator applied 41943040 to the DECODED slice
				// (`len(body.Bytes)`), an effective ~40 MiB decoded bound that matched neither
				// the published schema's character count nor the real 30 MiB ceiling. As a
				// String it applies to the encoded characters, exactly as the OpenAPI
				// `maxLength` does, so server and schema now bound the same quantity.
				//
				// MinLength(1) keeps its intent: reject an empty upload. One base64 character
				// is not decodable on its own, but the point of the bound is "not empty" — a
				// too-short-to-decode value is refused by the decode with a 400, not silently
				// accepted.
				MinLength(1)
				// 41,943,040 = base64.StdEncoding.EncodedLen(31457280): the ENCODED ceiling of
				// the 30 MiB decoded stored-file limit. Base64 expands by exactly 4/3 with
				// padding, so this is the largest legal upload expressed in the unit the wire
				// carries.
				//
				// It bounds the STRING, and it is deliberately NOT the decoded ceiling. The
				// DECODED 30 MiB bound is a different constraint on a different quantity and is
				// enforced after decoding by the handler (maxCreativeStoredBytes in
				// internal/service, alongside maxCreativeDecodedBytes, the pixel budget) and by
				// a table CHECK on byte_size (migration 000029), since byte_size is
				// caller-supplied on the INSERT and a non-HTTP writer never reaches the handler.
				// Declaring the decoded figure here would publish a schema rejecting uploads at
				// ~22.5 MiB decoded (31,457,280 chars / 4 * 3), well inside what this endpoint
				// accepts.
				//
				// MaxLength does not bound what the server reads off the WIRE either: the
				// validator sees the string only after the JSON decoder has read the whole
				// body. The inbound cap that does is constants.MaxRequestBodyBytes (42 MiB),
				// applied to this route by middleware.MaxBodyBytesPerRoute; it is sized from the
				// 30 MiB ceiling and must be raised alongside any increase here.
				MaxLength(41943040)
				Example("aVZCT1J3MEtHZ29BQUFBTlNVaEVVZ0FBQUFFQUFBQUJDQUFBQUFDNnBLcmVBQUFBREVsRVFWUUlIV05nWUdBQUFBQUVBQUdiQTNvSkFBQUFBRWxGVGtTdVFtQ0M=")
			})
			Attribute("role", String, creativeAssetRoleDescription, func() {
				Enum("logo", "image")
			})
			Required("project_id", "brief_id", "content_type", "bytes")
		})
		Result(CreativeAsset)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/creative-assets")
			Header("bearer_token:Authorization")
			// TWO success statuses, selected by the `created` Tag, because this upload is
			// idempotent on (brief_id, checksum) and the two outcomes are genuinely different
			// events: 201 when this request stored the asset, 200 when an identical upload
			// already existed and the stored row was returned (unchanged, except that an unset role
			// is filled from this request, #716). An unconditional 201
			// told a retrying client it had created a resource when nothing was created.
			//
			// The body is the same CreativeAsset in both arms. The `created` attribute IS
			// rendered (as an omitempty field), so it is an ADDITIVE body change, not a
			// breaking one: every field an existing client reads keeps its name, type and
			// meaning, and a client that ignores unknown fields sees no difference. The
			// status is the part that changed, and only for the retry case.
			//
			// No ETag on either: creative assets are insert-only and carry no version, so there
			// is no optimistic-concurrency handle to hand back.
			//
			// Body(CreativeAsset) is explicit on the 201 arm because, since goa v3.31, a
			// response's implicit body drops the attribute its Tag tests (goa treats a Tag
			// attribute like a header-mapped one). An explicit Body is used as declared, so
			// the 201 body keeps rendering `created` exactly as the 200 arm does.
			Response(StatusCreated, func() {
				Tag("created", "true")
				Body(CreativeAsset)
			})
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("list-creative-assets", func() {
		Description("List the creative assets stored for a brief, with the per-brief quota the next upload will be judged against. Metadata only: the image bytes are never returned inline — byte_size, width and height exist precisely so a reader can size and classify an asset without loading a blob of up to 30 MiB. Assets are ordered oldest first, and the whole library is returned (it is bounded by count_limit). An archived brief returns 404, matching every other read of a brief's children.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			Required("project_id", "brief_id")
		})
		Result(CreativeAssetList)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/creative-assets")
			Header("bearer_token:Authorization")
			// No ETag, for the reason upload gives: creative assets are insert-only and
			// carry no version, so there is no optimistic-concurrency handle to hand back.
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-creative-asset", func() {
		Description("Get one stored creative asset's metadata. The image bytes are not returned here — they are served, when signed creative-asset URLs are configured, by the separate signed-asset route. An asset belonging to another project or brief, or to an archived brief, is 404, the same as one that does not exist.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			creativeAssetIDAttr()
			Required("project_id", "brief_id", "asset_id")
		})
		Result(CreativeAsset)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/creative-assets/{asset_id}")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-asset-plan", func() {
		Description("Match the brief's stored creative assets against the image slots each ad platform publishes, and report what fits where and what is still missing. A pure read: nothing is stored, no asset is attached to a campaign, and an unchanged library always produces an identical plan. Eligibility is the slot's own rule — aspect ratio within the platform's documented tolerance, the pixel floor, and the slot's byte cap — and among eligible assets the closest fit to the slot's target ratio wins, then the larger image, then the earlier upload. An asset may fill slots on several platforms at once but never appears twice in one slot. Assets stored before the service recorded dimensions come back under `unclassified` rather than being judged against a shape they never declared. An asset's role (#716) narrows eligibility before shape is considered: a `logo` asset is eligible only for a logo slot (Google: Performance Max LOGO and LANDSCAPE_LOGO, Demand Gen logoImages, Display logoImages and squareLogoImages, Search businessLogoImages), an `image` asset is never eligible for a logo slot, and an asset with no role is placed by shape in ad-image slots but never fills a logo slot (#772), so a photo stored before roles existed cannot make a logo look covered; an asset its role keeps out of every slot it fits is reported under `unused`. An archived brief returns 404, matching every other read of a brief's children.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			// Repeatable query parameter (?platforms=google-ads&platforms=...), not a
			// comma-joined string: a platform identifier is opaque to this endpoint, and a
			// separator baked into the wire format would have to be escaped the day one
			// contains it.
			//
			// ABSENT means every platform the service publishes slot rules for, which is the
			// answer an operator asking "is my library ready" actually wants. An unknown
			// platform is IGNORED rather than refused — it contributes no slots, so it can
			// produce neither an assignment nor a gap, and a client built against a newer
			// release asking for a platform this one has not shipped gets the plan for the
			// platforms it does know instead of a 400 and nothing.
			Attribute("platforms", ArrayOf(String), "Restrict the plan to these campaign platforms (\"google-ads\"). Repeat the parameter for several. Absent means every platform whose slot rules this service publishes. A platform it does not know is ignored, not refused.", func() {
				Example([]string{"google-ads"})
			})
			Required("project_id", "brief_id")
		})
		Result(CreativeAssetPlan)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/creative-assets/plan")
			Param("platforms")
			Header("bearer_token:Authorization")
			// No ETag: the plan is derived, holds no version of its own, and is cheap to
			// recompute — there is nothing to concurrency-control against.
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("delete-creative-asset", func() {
		Description("Permanently delete a stored creative asset, freeing its bytes against the brief's quota. Refused with 409 reason=creative_asset_in_use when any live campaign on the brief could still need it: one whose creation has not finished on the ad platform — its status is still 'pending' — whatever its stored configuration says; one whose stored configuration names this asset id; or one whose configuration has not been recorded yet, because a dispatch claims its campaign row before it resolves any asset. Delete the campaign, or reconcile a stuck claim, then retry. This is a HARD delete — unlike a campaign or a brief, which are retired by a status flip — because reclaiming the storage is the entire reason the endpoint exists.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			creativeAssetIDAttr()
			Required("project_id", "brief_id", "asset_id")
		})
		commonBriefErrors()
		HTTP(func() {
			DELETE("/projects/{project_id}/briefs/{brief_id}/creative-assets/{asset_id}")
			Header("bearer_token:Authorization")
			Response(StatusNoContent)
			briefErrorResponses()
		})
	})

	Method("create-campaigns", func() {
		Description("Create campaigns across the selected platforms (async -> job). " +
			"Besides the request-shape 400s (an unknown or duplicate platform, new_version on a platform that " +
			"does not support it, and the like), two dispatch-time rules are refused synchronously, before any " +
			"job exists. " +
			"(1) " +
			"An email campaign that asks for an A/B test (hubspotConfig.abTestEnabled) from a source email set to " +
			"send based on recipients' time zones, which HubSpot does not allow together: " +
			"409 with reason=ab_test_unsupported_send_type; the remedy is to pick a different source email or " +
			"turn the A/B test off. " +
			"(2) " +
			"A Reddit config that names a stored creative asset it cannot use, decided from the config alone: " +
			"redditConfig.imageAssetId together with imageUrl or postUrl, an imageAssetId that is not a UUID, or " +
			"imageAssetId while signed creative-asset URLs are not configured ('stored creative assets are not " +
			"enabled for Reddit; supply imageUrl'): " +
			"400 with that message. " +
			"A redditConfig.excludedSubreddits or excludedGeoTargets that breaks its rules, or is sent while " +
			"REDDIT_TARGETING_EXCLUSIONS_ENABLED is off, is also a synchronous 400 (see the config attribute). " +
			"So is a redditConfig.excludedSubCountryGeoTargets that breaks its rules, or is sent while " +
			"REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED is off (#865). " +
			"So is a redditConfig.negativeKeywords that breaks its rules, comes without keywords or with subreddits, or is sent " +
			"while REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED is off (#901). " +
			"So is a redditConfig.placements, platforms or expandTargeting that breaks its rules, or is sent " +
			"while REDDIT_PLACEMENT_TARGETING_ENABLED is off (#549). " +
			"So is a redditConfig.allowComments that is not a boolean, is sent with postUrl, or is sent while " +
			"REDDIT_ALLOW_COMMENTS_ENABLED is off (#852). " +
			"So is a redditConfig.bidding with strategy targetCost or costCap that has no bidAmount, has objective " +
			"video_views, is targetCost with objective traffic (#1192), is costCap with objective conversions or none (#1196), or is sent while REDDIT_BID_STRATEGIES_ENABLED is off (#880). " +
			"So is a redditConfig.attributionWindow that is not SEVEN_DAY_CLICKS or SEVEN_DAY_CLICKS_ONE_DAY_VIEW, " +
			"is sent with an objective other than conversions, or is sent while REDDIT_ATTRIBUTION_WINDOW_ENABLED " +
			"is off (#854). " +
			"So is a redditConfig.trafficGoal that is not CLICKS (LANDING_PAGE_VISIT included, #1175), is sent with an objective " +
			"other than traffic, or is sent while REDDIT_TRAFFIC_GOAL_ENABLED is off (#942). " +
			"So is a redditConfig.adGroupBudgets or spendCap that breaks its rules, or is sent while " +
			"REDDIT_ADGROUP_BUDGETS_ENABLED or REDDIT_SPEND_CAP_ENABLED is off (#902). " +
			"So is a redditConfig.displayUrl that is not an absolute http(s) URL, is sent with postUrl, or is sent " +
			"while REDDIT_DISPLAY_URL_ENABLED is off (#856). " +
			"So is a redditConfig.eventTrackers that is not a non-empty array of CLICK or VIEW trackers with https " +
			"URLs, or is sent while REDDIT_EVENT_TRACKERS_ENABLED is off (#861). " +
			"So is a redditConfig.budgetType that is not lifetime or daily, or is sent while " +
			"REDDIT_DAILY_BUDGET_ENABLED is off (#549). " +
			"So is a redditConfig.gender, languages or schedule that breaks its rules or is sent while " +
			"REDDIT_GENDER_LANGUAGE_DAYPARTING_ENABLED is off (#549). " +
			"So is, while REDDIT_AD_PER_VARIANT_ENABLED is on, an authored-post Reddit create with more than 5 " +
			"variants or a blank or over-long variant headline (#549). " +
			"So, while REDDIT_TARGETING_RESOLUTION_ENABLED is \"true\" (#549), is a redditConfig.subreddits entry " +
			"Reddit's GET /targeting/communities does not list, or an interests entry that is neither a GET " +
			"/targeting/interests id nor exactly one interest name: that check reads Reddit, fails open when the " +
			"read cannot run, and is repeated at dispatch fail-closed, before anything is created; resolved " +
			"creates send Reddit's community spelling and interest ids. " +
			"So is a twitterConfig.geoTargets, languages, keywords, interestIds, conversationTopics, platforms, " +
			"devices, ageBucket or gender that breaks its rules, or is sent while " +
			"TWITTER_CREATE_TARGETING_ENABLED is off (#564). " +
			"So is a twitterConfig.audienceExpansion outside BROAD, DEFINED and EXPANDED, or sent while " +
			"TWITTER_AUDIENCE_EXPANSION_ENABLED is off (#564 gap 11). " +
			"So is a twitterConfig.followerLookalikeUserIds that breaks its rules, or is sent while " +
			"TWITTER_FOLLOWER_LOOKALIKES_ENABLED is off (#564 gap 4c). " +
			"So is a twitterConfig.variants list that breaks its rules, or is sent while " +
			"TWITTER_TWEET_VARIANTS_ENABLED is off (#564 gap 10). " +
			"So is a twitterConfig.card that breaks its rules, or is sent while TWITTER_WEBSITE_CARD_ENABLED is " +
			"off (#564 gap 6). " +
			"So is a twitterConfig.videoAssetId that breaks its rules, or is sent while TWITTER_VIDEO_ENABLED is " +
			"off (#564 gap 7). " +
			"So is a microsoftConfig.sitelinks or callouts list that breaks its rules, or is sent while " +
			"MICROSOFT_AD_EXTENSIONS_ENABLED is off (#563). " +
			"So is a microsoftConfig.negativeKeywords list that breaks its rules or is sent while " +
			"MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED is off (see the config attribute). " +
			"So is a microsoftConfig.headlines, descriptions, path1 or path2 that breaks its rules or is sent " +
			"while MICROSOFT_AD_COPY_ENABLED is off. " +
			"GOOGLE ADS SHARED-ACCOUNT INPUTS: a googleAdsConfig that sets any input naming an existing audience, " +
			"user list, custom segment, shared negative keyword list or conversion action on the Google Ads " +
			"account (demandGenAudience or an audience on any demandGenAdGroups entry; audienceSegments, " +
			"customAudiences, customAffinities, excludedAudienceSegments or combinedAudiences, on the campaign or on any " +
			"displayAdGroups entry; audienceSegments on any adGroups entry; campaignAudienceSegments (Search " +
			"campaign-level observed user lists); performanceMaxAudienceSignal; sharedNegativeKeywordLists; " +
			"conversionActions, demandGenDemographics.audienceSegments, demandGenDemographics.customAudiences, " +
			"and the same two lists in any demandGenAdGroups entry's demographics; any non-empty value, " +
			"whitespace included, on any channel, Search audienceSegments included; demandGenDemographics without " +
			"audienceSegments or customAudiences is not gated, as its Audience is new and names no existing " +
			"account resource) requires the caller to hold global_marketing_ops on this project, checked once per " +
			"request before any job exists: " +
			"403 naming the gated fields when they do not, 503 when the check cannot be made (project lookup or " +
			"authorization service unavailable). " +
			"The gateway admits every campaign_manager, which includes foundation executive directors, and those " +
			"resources belong to the Google Ads account every foundation shares. " +
			"The same check, made once with the Google one, covers linkedInConfig.targeting " +
			"audienceMatchingSegments and dynamicSegments, included or excluded, and linkedInConfig.conversions " +
			"(#552): they name ad segments and conversion rules on the LinkedIn ad account, and the LF system " +
			"account is the fallback connection of every project without its own. " +
			"META CREATIVE OPTIONS: metaConfig.callToAction outside its allow-list, metaConfig.conversionEvent " +
			"outside its allow-list or on an objective other than conversions and leads, or either one while its deployment " +
			"flag (META_CALL_TO_ACTION_ENABLED, META_CONVERSION_EVENT_ENABLED) is not \"true\", is a synchronous " +
			"400 \"invalid campaign config: metaConfig.callToAction...\" or \"invalid campaign config: " +
			"metaConfig.conversionEvent...\". " +
			"On the leads objective conversionEvent (#1134: LEAD, COMPLETE_REGISTRATION, SUBMIT_APPLICATION or " +
			"SUBSCRIBE) makes an OUTCOME_LEADS campaign that optimizes for that event of pixelId on the website; there " +
			"the flag is META_WEBSITE_LEADS_ENABLED instead, and a missing or malformed pixelId, a leadFormId or manual " +
			"bidding with it is a synchronous 400. Without the event, leads is a website traffic campaign, or an " +
			"Instant Form ad with leadFormId. " +
			"metaConfig.customConversionId (#1139: the numeric string id of a custom conversion of the ad account) makes a " +
			"conversions or leads campaign that optimizes for that custom conversion instead of a pixel's event, on leads " +
			"an OUTCOME_LEADS one on the website; pixelId is then not required. On another objective, malformed, beside " +
			"pixelId, conversionEvent, leadFormId, manual bidding or format boost, or while META_CUSTOM_CONVERSION_ENABLED " +
			"is not \"true\" (the only flag it needs), it is a synchronous 400. " +
			"Likewise metaConfig.optimizationGoal is a synchronous 400 when the objective does not accept it: traffic " +
			"takes LINK_CLICKS, LANDING_PAGE_VIEWS, REACH and IMPRESSIONS; awareness REACH, IMPRESSIONS, AD_RECALL_LIFT " +
			"and THRUPLAY; leads with leadFormId LEAD_GENERATION and QUALITY_LEAD; engagement with messageApp CONVERSATIONS and LINK_CLICKS, which META_MESSAGE_ADS_ENABLED alone gates; conversions OFFSITE_CONVERSIONS and " +
			"VALUE (#1187: the highest total purchase value); no other objective takes one. So is " +
			"any goal but LINK_CLICKS with manual bidding, IMPRESSIONS or AD_RECALL_LIFT with frequencyCap, REACH or " +
			"IMPRESSIONS with costCap, THRUPLAY with a variant that is not a video or a format other than single, " +
			"AD_RECALL_LIFT with images and videos mixed, LINK_CLICKS or LANDING_PAGE_VIEWS while " +
			"META_OPTIMIZATION_GOAL_ENABLED is not \"true\", VALUE with customConversionId, a conversionEvent other than " +
			"PURCHASE or costCap, or while META_VALUE_BIDDING_ENABLED is not \"true\", and any other goal (#1159) while " +
			"META_MORE_OPTIMIZATION_GOALS_ENABLED is not \"true\". " +
			"metaConfig.adSets (#1161) makes 2 to 5 ad sets in one campaign, each with its own name, budget, geoTargets " +
			"and targeting, all running the same ads: one ad per variant in each. It takes the place of budget, " +
			"geoTargets and targeting, which are a synchronous 400 beside it. So is an unknown or wrong-typed field, a " +
			"blank, long or repeated name, a carousel, boost or dynamic creative, whatever a check of the campaign-level " +
			"fields refuses in any entry (the message names it: \"metaConfig.adSets entry 2: …\"), and the field while " +
			"META_AD_SETS_ENABLED is not \"true\". The campaign's recorded budget is the sum. Changing a budget or " +
			"the targeting, or adding an ad, then names the ad set (ad_set_id); an end date goes to all; the shared bid is " +
			"changed in Meta Ads Manager. " +
			"metaConfig.campaignBudget true (#1205) puts budget, daily or lifetime, and the bid strategy on the campaign, " +
			"and Meta shares the budget out across its ad sets; adSets entries then carry no budget, and the campaign's " +
			"recorded budget is the one amount. Not a boolean, without a positive budget, beside spendCap, adSchedule, " +
			"frequencyCap or a budget on an adSets entry, or while META_CAMPAIGN_BUDGET_ENABLED is not \"true\", it is a " +
			"synchronous 400. " +
			"metaConfig.advantagePlus true (#1233) asks for an Advantage+ sales or leads campaign. Meta decides that from " +
			"the settings, so it is a synchronous 400 without campaignBudget, advantagePlacements, " +
			"targeting.advantageAudience true on an ad set, and the conversions objective or leads with a leadFormId, " +
			"conversionEvent or customConversionId; beside callPhoneNumber, specialAdCategories, devicePlatforms or userOs; " +
			"when it is not a boolean; or while META_ADVANTAGE_PLUS_ENABLED is not \"true\". The result's AdvantageState " +
			"is what Meta reports. " +
			"So is a metaConfig.frequencyCap on an objective other than awareness, with maxImpressions or " +
			"intervalDays outside 1-90, or while META_FREQUENCY_CAP_ENABLED is not \"true\". " +
			"So is a metaConfig.attributionSetting (#964: the conversions ad set's attribution_spec, " +
			"clickThroughDays 1 or 7, viewThroughDays 0 or 1, engagedViewDays 0 or 1 and only with " +
			"viewThroughDays 1) on an objective other than conversions, with another combination, or while " +
			"META_ATTRIBUTION_SETTING_ENABLED is not \"true\". " +
			"So is a metaConfig.adSchedule (days 0-6 and whole-hour startMinute/endMinute in the ad account's " +
			"time zone) on a daily budget (Meta schedules only lifetime budgets), with invalid days or minutes, " +
			"or while META_AD_SCHEDULE_ENABLED is not \"true\". " +
			"So is a metaConfig.spendCap (#835: the campaign's spend_cap, in whole units of the ad account's " +
			"currency like budget) that is not a positive number, or sent while META_SPEND_CAP_ENABLED is not " +
			"\"true\"; on a USD account one under Meta's 100 USD minimum, or one finer than the currency's minor " +
			"unit, or one at or above Meta's remove-the-cap value 922337203685478 minor units, fails the job before " +
			"anything is created. " +
			"So is a metaConfig.specialAdCategories (#1029: HOUSING, EMPLOYMENT or FINANCIAL_PRODUCTS_SERVICES, sent as the " +
			"campaign's special_ad_categories) or specialAdCategoryCountries (ISO alpha-2 codes, sent as " +
			"special_ad_category_country; omitted, the targeted countries) with another value, countries without a " +
			"category, a category beside targeting it does not allow (ages other than 18 to 65, one gender, interests, " +
			"behaviors, workPositions, narrow, cities without a cityRadius of at least 15 miles or 25 kilometers, customLocations of a shorter distance, zips, geoMarkets, " +
			"excludedRegions, excludedCities or advantageAudience true), or either sent while " +
			"META_SPECIAL_AD_CATEGORIES_ENABLED is not \"true\"; countries that leave out a targeted one, or a lookalike " +
			"or other audience Meta does not allow for the category, fail the job before anything is created. " +
			"So is a metaConfig.costCap (#1038: the average cost per result to aim for, in whole units of the ad " +
			"account's currency, sent as the ad set's COST_CAP bid strategy) that is not a positive number, is " +
			"not below the budget, is sent with manual bidding, an adSchedule or the awareness objective, or while " +
			"META_COST_CAP_ENABLED is not \"true\"; one finer than the currency's minor unit fails the job before " +
			"anything is created. " +
			"So is a metaConfig.minRoas (#1187: the lowest return on ad spend to accept, a ratio, sent as the ad set's " +
			"LOWEST_COST_WITH_MIN_ROAS bid strategy) that is not a number from 0.01 to 1000 with at most four " +
			"decimal places, is sent without optimizationGoal VALUE, or while META_VALUE_BIDDING_ENABLED is not \"true\". " +
			"So is a metaConfig.brandSafety (#835: contentFilterLevels, Meta's FACEBOOK_, AN_ or FEED_ RELAXED, " +
			"STANDARD or STRICT, at most one per tier; excludedPublisherListIds, numeric Publisher Block List ids, " +
			"at most 200), sent in the ad set's targeting, that breaks those rules or is sent while " +
			"META_BRAND_SAFETY_ENABLED is not \"true\"; an excluded list id that is not a block list of the ad " +
			"account fails the job before anything is created. " +
			"So is a metaConfig.advantageCreative that is not a boolean, or true while " +
			"META_ADVANTAGE_CREATIVE_ENABLED is not \"true\" (#831); while the flag is on every Meta creative " +
			"sets each Advantage+ creative feature OPT_IN (advantageCreative true) or OPT_OUT (false or absent) " +
			"and multi-advertiser ads OPT_OUT, at create only. " +
			"So is a metaConfig.advantagePlacements (#1037: Meta chooses among all placements) that is not a boolean, or " +
			"true beside a placements entry or while META_ADVANTAGE_PLACEMENTS_ENABLED is not \"true\". " +
			"So is a metaConfig.placements with a value that is not a boolean, or with AudienceNetwork as the only " +
			"placement on. Its FacebookRightColumn, FacebookMarketplace, FacebookVideoFeeds, FacebookSearch, " +
			"FacebookInstreamVideo, FacebookReelsOverlay, FacebookProfileFeed, FacebookNotification, InstagramExplore, " +
			"InstagramExploreHome, InstagramProfileFeed, InstagramSearch, InstagramProfileReels and ThreadsFeed (#1145) " +
			"are a 400, true or false, while META_MORE_PLACEMENTS_ENABLED is not \"true\"; so are InstagramExplore true, which Meta removed (#1223), and one true without the feed " +
			"Meta needs beside it (ThreadsFeed needs InstagramFeed; Marketplace, Search, InstreamVideo, ProfileFeed and " +
			"Notification need FacebookFeed; both feeds are on by default), FacebookRightColumn on awareness, " +
			"engagement or a lead form, or as the only placement of a video ad, and FacebookInstreamVideo on conversions. " +
			"So is a metaConfig.leadFormId (an existing Instant Form, #550) on an objective other than leads, " +
			"that is not a numeric id, with manual bidding, with a callToAction a form cannot carry, or while " +
			"META_LEAD_FORMS_ENABLED is not \"true\"; with leads it makes an OUTCOME_LEADS lead ad, and the form " +
			"is read before anything is created (another Page's or an inactive form fails the job with nothing " +
			"created). A video variant or a carousel beside it (#1166) is a 400 while META_LEAD_FORM_MEDIA_ENABLED is " +
			"not \"true\"; a carousel with it takes only image cards, without a linkUrl. " +
			"So is a metaConfig.callPhoneNumber (#1226: the number the ads' button calls, such as +14155550100) while " +
			"META_CALL_ADS_ENABLED is not \"true\", on an objective other than leads, that is not a number with its country " +
			"code, that is not from the one country the campaign targets, with a placement Meta does not show such ads " +
			"in, a desktop device, manual bidding, or an option that makes another kind of ad. " +
			"So is a metaConfig.messageApp (#1228: messenger or instagram, the app the ads' button opens a chat in) while " +
			"META_MESSAGE_ADS_ENABLED is not \"true\", on an objective other than engagement, with another value, a format " +
			"other than single, dynamicCreative or callToAction, or for instagram without instagramUserId, a placement on " +
			"Instagram, or an image or video in every variant. " +
			"So is a metaConfig.format boost (#1136: one ad promoting boostPost, an existing post of the connection's " +
			"Page as <page id>_<post id>) without a valid boostPost or boostInstagramMedia, with variants, leadFormId, callToAction, " +
			"conversionEvent, customConversionId, pixelId, manual bidding or advantageCreative true, or on an objective other than " +
			"awareness, engagement and traffic; either with another format; or a boostPost, or that format without a boostInstagramMedia, while " +
			"META_BOOST_POST_ENABLED is not \"true\". The post is read before anything is created: one the connected " +
			"Page did not publish, that is not public or not promotable, or that cannot be read fails the job with " +
			"nothing created. Instead of boostPost it takes boostInstagramMedia (#1202), the numeric id of an existing " +
			"Instagram post, which needs global_marketing_ops (403 without it): a 400 beside boostPost, without instagramUserId (the account that published it), without a " +
			"placement on Instagram, or while META_BOOST_INSTAGRAM_ENABLED, its own flag, is not \"true\". A post " +
			"of another account, a story, or one Meta does not report as eligible to be boosted fails the job the same way. " +
			"So is a metaConfig.dynamicCreative (#1154: ONE ad from which Meta picks the combination, in place of " +
			"variants: images, 1 to 10 of {imageAssetId} or {imageUrl}; primaryTexts, 1 to 5 of at most 1024 " +
			"characters; headlines, 1 to 5, and descriptions, up to 5, of at most 255) that breaks those limits, has a " +
			"blank or repeated value or a value of the wrong type, is sent with variants, a format other than single, " +
			"boostPost, boostInstagramMedia, leadFormId, advantageCreative true or an optimizationGoal, on anything but conversions or leads " +
			"with a conversionEvent or customConversionId, or while META_DYNAMIC_CREATIVE_ENABLED is not \"true\". " +
			"So is a metaConfig.variants[].storyImageAssetId or storyImageUrl (#1167: a second image, shown in Stories; " +
			"the variant's own is used in its other placements) sent together, malformed, the same as the variant's own " +
			"image, on a variant without one or with a video, with a format other than single, leadFormId, " +
			"advantageCreative true or the engagement objective, without placements.Stories or with it alone, with " +
			"advantagePlacements, AudienceNetwork, Reels, FacebookInstreamVideo, FacebookReelsOverlay, FacebookProfileFeed, " +
			"InstagramProfileReels or ThreadsFeed, or while META_STORY_IMAGE_ENABLED is not \"true\". " +
			"REDDIT SHARED-ACCOUNT INPUTS (#549): a redditConfig that sets customAudienceIds or " +
			"excludedCustomAudienceIds (any non-empty list) on a create that selects reddit-ads requires " +
			"global_marketing_ops on this project in the same single check, with the same 403 and 503; the custom " +
			"audiences belong to the LF Reddit ad account every foundation shares. " +
			"X SHARED-ACCOUNT INPUTS (#564): likewise a twitterConfig that sets customAudienceIds or " +
			"excludedCustomAudienceIds (any non-empty list) on a create that selects twitter-ads requires " +
			"global_marketing_ops on this project in the same single check; those audiences belong to the LF X ad " +
			"account. " +
			"MICROSOFT SHARED-ACCOUNT INPUTS (#563): likewise a microsoftConfig that sets audienceIds, " +
			"excludedAudienceIds, sharedNegativeKeywordListIds or conversionGoalIds, or the audienceIds or " +
			"excludedAudienceIds of any adGroups entry (any non-empty list), on a create that selects " +
			"microsoft-ads requires global_marketing_ops on this project in the same single check; those " +
			"remarketing lists, negative keyword lists and conversion goals belong to the LF Microsoft " +
			"Advertising account. " +
			"A remarketing list input that breaks its rules, or is sent while MICROSOFT_AUDIENCES_ENABLED is not " +
			"\"true\", is a synchronous 400 too (see the config attribute). " +
			"So is a microsoftConfig.excludedGeoTargets, proximityTargets or languages that breaks its rules or " +
			"is sent while MICROSOFT_CREATE_TARGETING_ENABLED is not \"true\". " +
			"So is a microsoftConfig.searchPartners that is not a boolean or is sent while " +
			"MICROSOFT_SEARCH_NETWORK_ENABLED is not \"true\". " +
			"So is a microsoftConfig.adSchedules that breaks its rules or is sent while " +
			"MICROSOFT_AD_SCHEDULE_ENABLED is not \"true\". " +
			"So is a microsoftConfig.deviceBidAdjustments, ageBidAdjustments or genderBidAdjustments that breaks " +
			"its rules or is sent while MICROSOFT_BID_ADJUSTMENTS_ENABLED is not \"true\". " +
			"So is a microsoftConfig.sharedNegativeKeywordListIds that breaks its rules or is sent while " +
			"MICROSOFT_SHARED_NEGATIVE_LISTS_ENABLED is not \"true\". " +
			"So is a microsoftConfig.structuredSnippets that breaks its rules or is sent while " +
			"MICROSOFT_STRUCTURED_SNIPPETS_ENABLED is not \"true\". " +
			"So is a microsoftConfig.logoAssetId or logoBusinessName that breaks its rules or is sent while " +
			"MICROSOFT_LOGO_EXTENSION_ENABLED is not \"true\". " +
			"So is a microsoftConfig.conversionGoalIds, or a microsoftConfig.bidding strategy \"maxConversions\" " +
			"or \"targetCpa\", that breaks its rules or is sent while MICROSOFT_CONVERSION_GOALS_ENABLED is not " +
			"\"true\". " +
			"So is a microsoftConfig.adGroups that breaks its rules (a group's display URL is checked against " +
			"the brief) or is sent while MICROSOFT_AD_GROUPS_ENABLED is not \"true\". " +
			"An X custom audience list is also refused synchronously with 400 \"invalid campaign config: " +
			"twitterConfig.<field>: ...\" when it is not an array of strings, when an id is not 1-32 letters or " +
			"digits, repeats, or is in both lists, when a list holds more than 60 ids or the X targeting lists " +
			"together name more than 60 criteria, and when TWITTER_CUSTOM_AUDIENCES_ENABLED is not \"true\" on " +
			"this deployment. " +
			"When both platforms' inputs are refused, the 403 names each platform's fields in its own sentence. " +
			"A Reddit custom audience list is also refused synchronously with 400 \"invalid campaign config: " +
			"redditConfig.<field>: ...\" when it is not an array of strings, when an id is not 1-64 letters, " +
			"digits, underscores or single dots between them, repeats, or is in both lists, when a list holds more than 100 ids, and when " +
			"REDDIT_CUSTOM_AUDIENCES_ENABLED is not \"true\" on this deployment. " +
			"META SHARED-ACCOUNT INPUTS: likewise a metaConfig.targeting that sets customAudiences or " +
			"excludedCustomAudiences (any non-empty list) names custom audiences of the Meta ad account every " +
			"foundation shares, and a metaConfig.leadFormId (any value but null or \"\") names an Instant Form of " +
			"the connection's Page, the shared LF Page for every project without its own connection, and a " +
			"non-empty metaConfig.brandSafety.excludedPublisherListIds names Publisher Block Lists of the shared " +
			"ad account (#835), and a metaConfig.pixelId (any value but null or \"\") on the leads objective with a " +
			"conversionEvent names a pixel of that account (#1134), and a metaConfig.customConversionId (any value but " +
			"null or \"\") names a custom conversion of that account (#1139); each " +
			"requires global_marketing_ops on this project (403 naming them, 503 when the check cannot be made); " +
			"age, gender and advantageAudience are not gated, and the conversions objective's pixelId is gated the " +
			"same way only while META_CONVERSIONS_PIXEL_ROLE_ENABLED is \"true\" (#1171). " +
			"An invalid metaConfig.targeting, or any targeting block while META_AUDIENCE_TARGETING_ENABLED is not " +
			"\"true\" on the deployment, is a synchronous 400 \"invalid campaign config: " +
			"metaConfig.targeting...\"; a block that sets only targeting.locales, targeting.devicePlatforms, " +
			"targeting.interests, targeting.regions, targeting.cities, targeting.behaviors, " +
			"targeting.workPositions, targeting.userOs, targeting.zips, targeting.excludedRegions, " +
			"targeting.excludedCities, targeting.cityRadius, targeting.narrow, targeting.geoMarkets or targeting.customLocations needs META_LOCALE_TARGETING_ENABLED, " +
			"META_DEVICE_TARGETING_ENABLED, META_INTEREST_TARGETING_ENABLED, META_REGION_TARGETING_ENABLED, " +
			"META_BEHAVIOR_TARGETING_ENABLED, META_OS_TARGETING_ENABLED or META_LOCATION_OPTIONS_ENABLED (the last " +
			"three lists, #1039, and cityRadius, #1048) or META_NARROW_TARGETING_ENABLED (narrow, #1052, beside the flags " +
			"of the lists its groups name) or META_GEO_MARKET_TARGETING_ENABLED (geoMarkets, #1181) or META_POINT_RADIUS_ENABLED (customLocations, #1229) instead, and any of those while " +
			"its flag is not \"true\", or devicePlatforms [desktop] with the audienceNetwork placement or with only Instagram placements other than InstagramFeed, a userOs " +
			"value outside Meta's documented user_os formats, a version of one OS family with the other family, " +
			"userOs with devicePlatforms [desktop], or an OS version on the awareness objective, or a cityRadius outside 10 to 50 miles or 17 to 80 kilometers or " +
			"without cities, or a narrow with an empty group, over 3 groups, or no top-level interests, behaviors or " +
			"workPositions to narrow, or a customLocations point (at most 25) that is not on Earth, has a distance outside " +
			"1 to 50 miles or 1 to 80 kilometers, is beside regions, cities, zips or geoMarkets, or whose circle reaches a " +
			"sanctioned or regulated country or province, an area without an ISO country code or no country, is a synchronous 400 too. " +
			"Every targeting.regions, targeting.cities and targeting.zips key is looked up before anything is created; one whose " +
			"country is sanctioned, regulated, already a geoTargets country, or in the EU without the DSA " +
			"disclosures fails the job with nothing created, and so does an excludedRegions or excludedCities key " +
			"outside every targeted place. targeting.geoMarkets (US metro areas, COMSCORE_MARKET keys) are confirmed with " +
			"one delivery estimate before anything is created, and fail the job beside the US as a country or a US " +
			"region, city or postal code. A targeting.customLocations circle that reaches a geoTargets country, or the EU " +
			"without the DSA disclosures, fails the job the same way. " +
			"An invalid per-platform `bidding` object (see the config attribute) is also refused synchronously, " +
			"with 400 \"invalid campaign config: <configKey>.bidding: ...\". " +
			"Bidding defaults changed in LFXV2-2665: a Microsoft campaign created without bidding is MaxClicks " +
			"(it was EnhancedCpc) and a LinkedIn one WEBSITE_VISIT/MAX_CLICK; manual-created campaigns are " +
			"immediately eligible for the bid lever, and eligibility follows the platform's current strategy. " +
			"Every other dispatch failure, including an imageAssetId that does not exist for this brief, still " +
			"arrives later, as the job's own result. " +
			"That includes a Search googleAdsConfig.sharedNegativeKeywordLists entry that is not an ENABLED " +
			"NEGATIVE_KEYWORDS shared set of the connected Google Ads account (#548). " +
			"One read-only GAQL query reads every named list's shared_set.type and status before anything is " +
			"created. " +
			"A NEGATIVE_PLACEMENTS, BRANDS or other set, a REMOVED set or a set not in the account is refused in " +
			"the job's Google Ads error, which names the set id and, for a set of another known type, that type. " +
			"A read that fails stops the create too, with nothing created.")
		Payload(func() {
			bearerToken()
			// Slug-only on CREATE: project_id is stamped into the campaign name and is the
			// exact-match key for the dispatch connection lookup — a UUID breaks both.
			projectSlugAttr()
			briefIDAttr()
			Attribute("input", CampaignCreateInput)
			Required("project_id", "brief_id", "input")
		})
		Result(JobCreateResponse)
		commonBriefErrors()
		Error("Forbidden", ForbiddenError, "The caller lacks the role an input requires")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns")
			Header("bearer_token:Authorization")
			Response(StatusAccepted)
			briefErrorResponses()
			Response("Forbidden", StatusForbidden)
		})
	})

	Method("create-send-workflow", func() {
		Description("Create ONE HubSpot workflow that sends an already-staged series of emails, and return it DISABLED. Each brief named in brief_ids must already have a fully staged HubSpot draft (its campaign row's platform id is the email the workflow will send) and must belong to a send surface; a paid brief is refused. The source workflow (source_workflow_url, else the deployment's SURVEY_SEQUENCE_WORKFLOW_ID, else the in-code default) is only ever read: its definition is fetched, its send steps -- walked from its start action through every branch, and refused when two of them sit on parallel branches so that no order exists -- are pointed at this campaign's drafts in the order brief_ids gives, each wait-until-date step is re-dated from send_dates, its enrollment is replaced by the series' audience, the audience's suppression lists are added to its own, and the result is created as a NEW workflow. 400 when the source URL names no workflow (or names one HubSpot refuses), when a brief has no staged draft yet, when a brief is on the paid surface or appears twice, when there are fewer than two briefs, or when a date is not YYYY-MM-DD, not after today or not after the date before it. 409 when the source workflow's send-step count does not equal the number of briefs or its dated-step count the number of send_dates, when two sends or two dated steps sit on parallel branches so no order exists, when it loops, has a send or dated step its start action cannot reach, does not enroll by list membership or still refers to its own emails elsewhere; when a draft is not fully staged or was staged in another portal; when a brief has no BUILT HubSpot audience, when the briefs were built against different audiences (a workflow enrolls ONE audience, so every brief must carry the same send lists, suppressions and portal), or that audience was built in a different HubSpot portal than this project's credential reaches; when a list the series sends to is also suppressed, or the project's standing standard suppression list now covers it (the same send-time check staging applies); when the project has no usable HubSpot connection, the credential lacks the automation scope, or the default workflow does not exist in the project's portal. 404 when a brief does not exist in this project. 500 when HubSpot's answer to the create could not be read, so a workflow may exist. 503 when the audience store or HubSpot is unavailable. The workflow is always created disabled -- enabling it is left to the human who reviews the drafts, and is the only irreversible step on this path.")
		Payload(func() {
			bearerToken()
			// Slug-only, matching create-campaigns: project_id is the exact-match key for the
			// HubSpot connection lookup, and a UUID finds no connection.
			projectSlugAttr()
			Attribute("input", SendWorkflowInput)
			Required("project_id", "input")
		})
		Result(SendWorkflowResult)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/send-workflows")
			Header("bearer_token:Authorization")
			Response(StatusCreated)
			briefErrorResponses()
		})
	})

	Method("adopt-campaign", func() {
		Description("Bind a campaign that ALREADY exists on the ad platform to this brief. The platform is read, never written: the campaign must already exist under the project's connection, and nothing is created upstream. Supported platforms: google-ads, microsoft-ads, meta-ads, reddit-ads, twitter-ads and linkedin-ads; every other platform answers 400. The read is one get-campaign-by-id under the project's OWN connection (never the shared LF system account), plus, on Reddit, X and LinkedIn only, one read of that connection's ad account after a campaign 404, and the campaign must belong to that connection's ad account. Returns 404 only when the platform PROVES it holds no such campaign (a deleted, removed or archived campaign counts as absent; on LinkedIn a CANCELED, PENDING_DELETION or REMOVED one), 503 when the campaign could not be verified (the platform was unreachable or throttled, answered with something untrustworthy, or gave a not-found that could equally be an access, auth or account problem - its existence is unknown), 409 when this brief already has a live campaign on that platform / that campaign is already bound to another brief (in any project, since several foundations share one upstream ad account) / the platform reports the campaign under a different ad account than the project's connection / the campaign is of a type that platform's slot cannot hold (Microsoft adopts Search campaigns only) / the brief lost approval during the read / the project has no ad-platform connection of its own, and 400 when the platform has no adoption capability wired or platform_campaign_id is malformed for that platform (checked before any connection work). An adopted campaign records only the campaign itself (id, name, account), never its children, and is returned, read back by get-campaign and indexed with `adopted: true`. The metrics read and the settings readback (on the platforms that support them), delete and pause work on it; activation is refused on every platform because adoption does not verify the targeting the activate guard requires (toggle-campaign-status answers 409 with reason=campaign_adopted); the bid lever is refused on Microsoft, Meta, Reddit and X (the bid lives on an ad group, ad set or line item the row does not record) and on LinkedIn (its bid is the campaign's own unitCost, but adoption verifies identity, not the bidding setup); the budget lever is refused on Meta (its budget lives on the ad set) and works on Microsoft, Reddit, X and LinkedIn, where the budget is the campaign's own. A LinkedIn PAUSE on an adopted campaign addresses the campaign alone, never its creatives. LINKEDIN FROM THE LF SYSTEM ACCOUNT (#581): with account_id, a linkedin-ads adoption reads that account through the LF system LinkedIn connection (its default account or a grant) instead of the project's own connection; it is restricted to global_marketing_ops and to deployments with LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED, the campaign must report that account, a campaign already bound anywhere is still the 409, a missing or unusable LF system LinkedIn connection (an expired or revoked LF token or a rejected LF application credential included), or the LF row's credential cannot be decrypted, is 500, an operator's fault rather than the 409 that asks for the project's connection to be repaired, and an exact repeat of an adoption that already succeeded returns the bound campaign (201) without contacting LinkedIn. list-linkedin-ads-adoptable-campaigns lists the candidates.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			// Slug-only, matching create-campaigns: project_id is the exact-match key for
			// the connection lookup that scopes the platform read to this project's ad
			// account. The lookup's safety property is that it runs under the project's OWN
			// credentials, not a discovery credential that can see every account.
			projectSlugAttr()
			briefIDAttr()
			Attribute("platform", String, "Ad platform the campaign lives on", func() {
				// Hyphenated, matching model.ProviderGoogleAds and the Enum on
				// campaign-create-input. Goa publishes this example straight into the
				// OpenAPI document, so an underscore here hands client authors a value
				// the service rejects. linkedin-ads, not google-ads: Goa composes the payload
				// example from every attribute's own, account_id's included, and account_id is
				// linkedin-ads only, so any other platform here publishes a 400 (#581).
				Example("linkedin-ads")
			})
			Attribute("platform_campaign_id", String, "The ad platform's own id for the existing campaign", func() {
				// Load-bearing, not hygiene: an empty id degrades the lookup from "this
				// campaign" to "any campaign", and a platform whose filter silently drops
				// an empty operand answers with somebody else's campaign.
				MinLength(1)
				MaxLength(64)
				Example("1234567890")
			})
			// #581: the one way adoption reads through the LF system account. Ops-only and
			// flag-gated in the service, because the gateway admits every campaign_manager here
			// and cannot see a body field.
			Attribute("account_id", String, "linkedin-ads only (#581). Adopt from one of the LF system LinkedIn account's addressable ad accounts (its default account or an operator-installed grant) instead of the project's own connection. Requires global_marketing_ops on the project (403 otherwise, 503 when the role cannot be checked) and LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED on the deployment (400 otherwise). Any other platform, or an account the system row cannot address, is 400. The campaign must report this account. Repeating the same adoption (same brief, campaign and account) returns the existing campaign without contacting LinkedIn.", func() {
				Pattern(`^[0-9]+$`)
				MaxLength(64)
				Example("500928401")
			})
			Required("project_id", "brief_id", "platform", "platform_campaign_id")
		})
		Result(Campaign)
		commonBriefErrors()
		indexWaitErrors()
		Error("Forbidden", ForbiddenError, "The caller lacks the role an input requires")
		HTTP(func() {
			// POST to a sub-collection rather than PUT on the campaign: no campaign
			// resource exists yet at any URL. Not idempotent by design — a second adopt of
			// the same pair is a 409, the report an operator needs, not a silent re-bind.
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/adopt")
			Header("bearer_token:Authorization")
			Response(StatusCreated, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
			Response("Forbidden", StatusForbidden)
		})
	})

	Method("get-campaign", func() {
		Description("Get one campaign under a brief; returns ETag.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(Campaign)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}")
			Header("bearer_token:Authorization")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
		})
	})

	Method("get-campaign-metrics", func() {
		Description("Read live performance metrics (impressions, clicks, cost, CTR) for one campaign directly from the platform that runs it — an ad platform, or HubSpot for the email channel, which additionally returns the email object. This is a pure read — never persisted — unlike get-campaign, which returns the stored row. Support is per-platform: a campaign whose platform has no metrics-read dispatcher wired returns 400. Note that the requested window scopes the counters on the ad platforms but NOT on email, where it selects which emails are in scope by send date and the counters are those emails' totals to date.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("window", String, "Platform-agnostic reporting window; defaults to last_30_days when omitted, except on platforms whose API cannot serve that range (e.g. X Ads, capped at 7 days), which default to the widest range they support instead", metricsWindowEnum)
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(CampaignMetrics)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/metrics")
			Header("bearer_token:Authorization")
			Param("window")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-campaign-settings", func() {
		Description("Read the campaign's CURRENT configuration from the platform that runs it and report, per setting, where it diverges from what the campaign row recorded. A pure read: the platform is only read, never written, and the observation is never persisted back onto the campaign row — the row means \"what this dispatch asked for\", and the two can legitimately disagree: nothing pushes the recorded config upstream, and more than one path lets them drift apart. This is the read metrics cannot be: impressions, clicks, cost and CTR do not describe a campaign's configuration. A setting that could not be read on either side is reported ABSENT with an `unknown` verdict, never defaulted to zero and never counted as a match. Support is per-platform: Google Ads, Microsoft Advertising, Meta, Reddit, X (Twitter) Ads and LinkedIn are wired, and a campaign on any other platform returns 400. While META_TARGETING_READBACK_ENABLED is \"true\", a Meta readback also COMPARES regions, cities and ad_schedule (#550): the ad set's targeting.geo_locations region and city keys and its adset_schedule against the metaConfig.targeting.regions, cities and adSchedule the row's config snapshot recorded (keys de-duplicated in numeric order, comma-joined; a schedule as \"days=<d,…> HH:MM-HH:MM <timezone_type>\"; none on either side is an empty string, so no regions requested and none held is a match). A row without a config snapshot has no recorded side, and an ad set whose targeting or schedule cannot be read has no upstream side; both are unknown and never fail the rest of the read. The field set is per-platform too — each platform reports only the settings it can answer honestly, normalised to the units its create path wrote (Microsoft keeps flight dates on the ad group, which this read does not read, so reports none) — and on every platform the provenance rules are the same: a campaign that does not record the account it was created under, or that belongs to a different account than the connection now resolves to, is refused 409 before anything is read.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(CampaignSettingsReadback)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/settings")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-brief-metrics", func() {
		Description("Read live performance metrics for EVERY campaign on a brief in one request, by calling each campaign's platform directly. A pure read — never persisted. Unlike get-campaign-metrics, a failure on one campaign does not fail the request: each row carries its own status, and a row that could not be read carries NO counters rather than zeroes, so a consumer can distinguish a campaign that served nothing from one that could not be measured. Rows are returned for every campaign on the brief, including unreadable ones. There is no cross-channel cost total: cost is denominated in each platform's own currency and this service performs no FX conversion.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			Attribute("window", String, "Platform-agnostic reporting window applied to every campaign; defaults to last_30_days when omitted, except on platforms whose API cannot serve that range (e.g. X Ads, capped at 7 days), which fall back to the widest range they support. A row's own metrics.window records what it actually covers.", metricsWindowEnum)
			Required("project_id", "brief_id")
		})
		Result(BriefMetrics)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/metrics")
			Header("bearer_token:Authorization")
			Param("window")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("generate-email-copy", func() {
		Description("Generate AI-written email copy (subject, preheader, body, CTA) for a campaign brief. Returns immediately with generated text; does NOT persist to the brief. The AI model is optional — without it configured this endpoint returns 503.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			// The event-lifecycle stage this email belongs to. OPTIONAL, and its absence is
			// meaningful rather than merely missing: it means the caller did not say, which
			// resolves to Registration Push -- the copy the single hardcoded prompt produced
			// before stages existed, so every pre-stage caller keeps its current output.
			//
			// FREE TEXT, not an enum, and the fallback is the point: LFXV2-1940 specifies that an
			// unrecognised or absent stage resolves to Registration Push rather than erroring, so
			// a caller is never blocked from generating copy by a stage it cannot spell.
			//
			// The cost is real and worth naming: a TYPO produces Registration Push copy under a
			// 200, so a caller asking for "Fnal Countdown" gets the wrong kind of email and is
			// told it succeeded. `emailstage.Resolve` is where that fallback lives, and the
			// response does not report which stage was actually used — a caller that needs to
			// know must compare what it sent against `Names()`.
			Attribute("stage", String, "Stage the email belongs to. Event stages: CFP Launch, Schedule Announcement, Registration Push, Discount Offer, Final Countdown, Post-Event. Survey stages: Survey Promo, Survey Reminder, Survey Closing, Report Promo. Matching is CASE-SENSITIVE; an unrecognised value resolves to Registration Push rather than failing, so a misspelling yields registration copy under a 200 rather than an error.", func() {
				Example("Post-Event")
			})
			// OPTIONAL, same free-text/lenient-fallback shape as stage: absent or unrecognised
			// means "no variant requested" rather than an error, so a caller that misspells it
			// still gets ordinary stage-based copy under a 200 instead of being blocked.
			Attribute("variant", String, "Requests a differently-styled draft of the same stage's copy. Currently one value is recognised: 'urgency-fomo', which asks for an urgency/FOMO-forward structure (deadline framing, social proof, a secondary CTA) instead of the stage's normal copy. Any other value, or absence, produces the normal stage-based copy.", func() {
				Example("urgency-fomo")
			})
			// OPTIONAL, same free-text/lenient-fallback shape as stage and variant: absent or
			// unrecognised means "no segment requested" rather than an error. Unlike variant
			// (which restyles the WHOLE draft), segment tailors which content blocks appear --
			// e.g. omitting a developer-facing agenda-highlights block for a business-persona
			// segment -- so it composes independently of, and alongside, variant.
			Attribute("segment", String, "Tailors which content blocks appear for a specific audience segment. Currently recognised: 'developer' (keeps agenda/session-track detail, drops sponsorship framing), 'business-decision-maker' (keeps ROI/sponsorship framing, drops session-level detail), 'alumni' (past attendee -- leads with what's new since last time), 'prospect' (never attended -- leads with what the event is and why it matters). Any other value, or absence, produces the normal stage-based copy with no segment tailoring.", func() {
				Example("developer")
			})
			Required("project_id", "brief_id")
		})
		Result(EmailCopy)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/email-copy")
			// A QUERY param, not a body attribute. Declaring it in the body made the body itself
			// REQUIRED -- Goa emits MissingPayloadError on EOF -- so a pre-stage caller that POSTs
			// with no body got a 400 instead of the default-stage copy it used to get. Verified
			// against the running service before and after: body-less went 400, then 200.
			Param("stage")
			Param("variant")
			Param("segment")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("update-campaign", func() {
		Description("Replace a campaign (requires If-Match). A request carrying a configuration is refused with 409 reason=campaign_dispatch_in_flight while the campaign's creation has not finished on the ad platform — its status is still 'pending' — because a dispatcher may still be resolving the configuration this request would overwrite. Retry once the status is no longer 'pending'. A name-only edit is NOT refused and stays available throughout. A configuration that NEWLY names a stored creative asset which no longer exists for the brief — typically one deleted between reading the campaign and sending this request — is refused with 409 reason=creative_asset_reference_missing, naming the ids that did not resolve; upload the asset again, or remove the reference, then retry. References already present on the stored configuration are carried through unchanged and are never refused by this check.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Attribute("campaign", CampaignUpdateInput)
			Required("project_id", "brief_id", "campaign_id", "campaign")
		})
		Result(Campaign)
		commonBriefErrors()
		indexWaitErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			PUT("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("toggle-campaign-status", func() {
		Description("Pause or resume a campaign on its ad platform (ACTIVE↔PAUSED), then persist the new status. Unlike update-campaign (which only writes the DB row), this dispatches the status change to the platform and updates the row only after the platform confirms. Support is per-platform: a campaign whose platform has no status-toggle dispatcher wired returns 400. Reddit, LinkedIn, Meta, X, Google Ads and Microsoft Ads are wired; HubSpot is not, because an email send has no run state to pause. ONE EXCEPTION to the persist: pausing a campaign in 'created_degraded' pauses it upstream and returns 200 with the status and ETag UNCHANGED. 'created_degraded' records that the campaign's wiring was never verified, and this schema has one status column, so writing 'paused' would spend the reconciliation marker to record a run state the platform already holds authoritatively. Resuming such a campaign is refused outright (409). ADOPTED campaigns (campaign `adopted: true`) can be paused but not resumed here: a resume is refused 409 with reason=campaign_adopted, distinct from the reason-less 409 for a campaign that is not fully provisioned, and the campaign is resumed in the ad platform's own UI. On google-ads `display` and `demand-gen` campaigns a resume ALSO needs location targeting (#812), decided in this order and refused with a reason-less 409 that names the missing location targeting: (1) when the create recorded which of its location criteria bound where the campaign serves (targeted locations and radius targets, as opposed to exclusions; every create since #812 records it, as an empty list when no geo was asked), that record decides alone: at least one resumes, none (no geo, or exclusions only) is refused, whatever the config now says; (2) otherwise (a row created before #812, or one whose geo step failed), a config that does not record its geo (no usable `geoTargets` array, e.g. after update-campaign) resumes on a row created before geo was recorded (2026-09-01), and on a newer row is refused whatever criteria were recorded, since those include exclusions, with a 409 saying the targeting cannot be confirmed rather than that there is none (check and save the campaign's locations again so its config records geoTargets, and step 3 decides); (3) otherwise the config decides: no positive geo or proximity target asked (exclusions alone do not count) is refused, and one asked resumes if any location criterion was recorded and is refused if none was. Step 3 counts any recorded location criterion, an exclusion included, since those rows do not record which is which. Locations added later do not lift the refusal, with one exception (#1075): with GOOGLE_ADS_LOCATION_UPDATE_ENABLED on, a `display` campaign whose create recorded no bounding criterion is checked against its live locations, and resumes on one ENABLED targeted location or radius target (exclusions and paused targets alone keep the 409; an unreadable read is 503 with the campaign not modified). Pausing is never refused for this. Read the pause's effect from the ad platform, not from this row. META: ACTIVE cascades to the campaign's recorded ad set and its ads (on a campaign made with metaConfig.adSets, to every recorded ad set and its ads, the campaign last, once every ad set that is not deliberately paused is read to have an ad: 409 otherwise; a deliberately paused one that Meta reports DELETED or ARCHIVED is left out with its ads), EXCEPT that a recorded ad set deliberately paused through toggle-meta-ad-set-status (list-meta-ad-sets `deliberately_paused`) is left PAUSED — its ads and the campaign are still activated. That record is this service's, not Meta's, so the held ad set is READ first (GET /{ad_set_id}?fields=id,campaign_id,account_id,status) and nothing is written unless Meta reports it PAUSED (or DELETED/ARCHIVED, which cannot serve): an ad set Meta reports ACTIVE is 409 (pause it, or resume it to clear the record, through toggle-meta-ad-set-status first), and an unreadable one is 503 with the campaign not modified. Likewise every ad deliberately paused through toggle-meta-ad-status (list-meta-ads `deliberately_paused`) is left PAUSED while its siblings, the ad set and the campaign are activated; each held ad is READ first (GET /{ad_id}?fields=id,adset_id,campaign_id,account_id,status), an ad Meta reports ACTIVE is 409 (pause it, or resume it to clear the record, through toggle-meta-ad-status first), and an unreadable one is 503 with the campaign not modified. REDDIT (cs#900): ACTIVE cascades to every recorded ad group and ad EXCEPT those deliberately paused through toggle-reddit-ad-group-status or toggle-reddit-ad-status, which are left PAUSED while the rest and the campaign are activated. Each held one is READ first (GET /ad_groups/{id} or /ads/{id}) and nothing is written unless Reddit reports it PAUSED (or ARCHIVED/DELETED): one Reddit reports ACTIVE is 409 (pause it, or resume it to clear the record, through that lever first), one Reddit reports under another campaign is 409 (its pause cannot be confirmed, and that lever refuses it for the same reason, so the record cannot be cleared there; recreate the campaign), and an unreadable one is 503 with the campaign not modified. LINKEDIN (cs#982): ACTIVE lifts every creative EXCEPT those deliberately paused through toggle-linkedin-creative-status, which are left as they are while the rest and the campaign are activated. Each held one is READ first and nothing is written unless LinkedIn reports it not serving (PAUSED, DRAFT, or archived/cancelled/removed): one LinkedIn reports ACTIVE is 409, one whose own read reports another campaign is left as it is (not lifted), a campaign whose every creative is held is 409 (resume one first), and an unreadable one is 503 with the campaign not modified. GOOGLE ADS (#1021): ACTIVE enables every recorded ad EXCEPT those deliberately paused through toggle-google-ad-status, which are left PAUSED while the rest, their ad groups and the campaign are enabled. The held ads are READ first (one ad_group_ad read) and nothing is written unless Google reports each one not serving (PAUSED, REMOVED, or no longer listed): one Google reports ENABLED is 409, a campaign whose every recorded ad is held is 409 (resume one first), on Search a resume whose held ads leave no ad group with both an ad and a keyword is 409 (with GOOGLE_ADS_KEYWORD_ADD_ENABLED on, keywords added after create count once a read finds one ENABLED), and an unreadable read is 503 with the campaign not modified. PAUSE cascades to every entity as before.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Attribute("status", String, "Desired run state", func() { Enum("active", "paused") })
			Required("project_id", "brief_id", "campaign_id", "status")
		})
		Result(Campaign)
		commonBriefErrors()
		indexWaitErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			PATCH("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/status")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("update-campaign-budget", func() {
		Description("Change how much a campaign may spend, on its ad platform, then persist the new amount. " +
			"A MUTATION on a live paid campaign, dispatched to the platform first. The invariant is ONE-WAY: " +
			"the new amount is never persisted before the platform confirms it, so no refusal or platform " +
			"failure can leave the row reporting an amount the platform was never given. The converse is " +
			"not promised, because it cannot be — once the platform has confirmed, the row write can still " +
			"fail, and that case answers 500 with the platform holding the new amount and the row still " +
			"reporting the old one. It is logged as a divergence, the platform is authoritative, and " +
			"re-applying the same amount reconciles it. Unlike update-campaign, which writes the DB row alone. " +
			"A Meta campaign made with metaConfig.adSets has one budget per ad set: `ad_set_id` names the one to change (409 without it, or for an ad set this service did not create), the amount must be above that ad set's cost cap and, when daily, at least 5 times its link-click bid cap (400), and the campaign's recorded budget becomes the sum (500 when Meta took the amount but the record cannot be updated). `ad_set_id` on another platform is 400. " +
			"A Meta campaign made with metaConfig.campaignBudget has its budget on the campaign: the change is written there and `ad_set_id` is a 409. The amount must be above every ad set's cost cap and, when daily, at least 5 times the link-click bid cap (400). " +
			"AMOUNT ONLY — never the pacing model. `budget_type` must be the pacing the campaign ALREADY " +
			"has upstream; a request naming the other one is refused (409) rather than translated. " +
			"Switching a live campaign between daily pacing and a whole-flight cap reinterprets everything " +
			"it has already spent against, and the platforms do not even name the same two ideas (Google " +
			"has no LIFETIME period; its counterpart, CUSTOM_PERIOD, is a narrower thing). Change the " +
			"pacing in the ad platform, then set the amount here. " +
			"The amount is in the AD ACCOUNT's own currency, not USD, and this service neither knows nor " +
			"converts it. " +
			"Google Ads, LinkedIn, Meta, Microsoft Advertising, Reddit and X today: a campaign on any other platform is refused with 400. " +
			"Budget writing is added per platform, because each platform's budget model is its own " +
			"deliberate decision, and the refusals below are the union of what those models can refuse — " +
			"a platform whose model has no analogue of a given refusal simply never raises it (LinkedIn " +
			"budgets are fields on the campaign and cannot be shared, so the shared-budget 409 is a " +
			"Google, Meta and Microsoft answer; Meta's form of it is a campaign-level, ad-set-spanning budget, " +
			"Microsoft's a campaign attached to a shared Budget). Microsoft Search campaigns are paced DAILY only, " +
			"so a lifetime request for one is the pacing refusal (409). " +
			"A Reddit campaign's budget is its campaign-level spend goal (Campaign Budget Optimization on); " +
			"one whose budget is governed per ad group (CBO off) is refused (409) rather than allocated, and " +
			"Reddit has no shared-budget analogue. " +
			"An X campaign's budget is written only as its own daily_budget_amount_local_micro, and only when " +
			"X reports campaign budget optimization (budget_optimization CAMPAIGN). That this is the shape " +
			"campaigns created here have is inferred from the create path (a daily budget on the campaign, " +
			"no budget_optimization sent) and is unverified against a live account; X's current reference " +
			"lists LINE_ITEM as the only value. A campaign reporting LINE_ITEM or omitting budget_optimization, " +
			"one without a daily budget, or one that also carries a total cap is refused (409) before any write. " +
			"A `lifetime` request for an X campaign is always refused (409): under campaign budget optimization " +
			"X requires the daily budget, so the campaign is paced daily. X has no shared-budget analogue. " +
			"**409** when the change is refused BEFORE the platform is written, so nothing has changed: " +
			"the campaign is unprovisioned (no platform campaign id); the campaign belongs to a different " +
			"ad account than the project's connection now resolves to, or does not record which ad account " +
			"it was created under; the campaign's budget is SHARED across campaigns, where changing the " +
			"amount would change the spend of campaigns this request never named — including campaigns this " +
			"service does not own and cannot see (give the campaign its own budget in the ad platform, or " +
			"make the change there where its full effect is visible); or the budget could not be addressed " +
			"at all — the platform did not report which budget resource is attached, did not report whether " +
			"it is shared, did not report its pacing, or reports a pacing this service has no mapping for. " +
			"An unreported fact is refused rather than assumed: 'we could not establish that this budget is " +
			"private' and 'this budget is private' are opposite facts, and only one of them justifies a " +
			"write that could move a stranger's spend. None of the 409s is retryable — each needs a change " +
			"in the ad platform or a re-dispatch. " +
			"**400** for a request fault: a non-positive, non-finite or out-of-range amount, an unknown " +
			"budget type, a platform with no budget-write capability wired, or an amount the " +
			"campaign's own platform refuses on its published minimums — the service validates " +
			"only the bounds every platform shares, so a platform's stricter floor is a " +
			"permanent request fault and the response names what it was. " +
			"**503** when the platform could not be reached or did not confirm; the row is unchanged, and " +
			"re-applying the same amount converges on the same state, so a retry is safe.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			// Minimum is ONE MICRO, not zero. Goa's Minimum is inclusive, so Minimum(0)
			// would publish an OpenAPI contract admitting a value — zero — that the service
			// refuses unconditionally, leaving a generated client to discover the real
			// floor only from a 400. One micro is the LOOSEST floor any supported platform
			// has — Google Ads bills in micros, LinkedIn in whole cents, Meta in its
			// account currency's minor unit — so it is the only floor this contract can
			// state for every platform at once. LinkedIn and Meta enforce their own,
			// stricter floors and minimums, which is where a 400 still comes from for an
			// amount this range admits; Google's floor is this one. Zero is not a budget —
			// it is a request to stop spending, and pausing is what expresses that. NaN and
			// Inf remain the only runtime rejections a Goa range cannot express, and the
			// service checks them first. The maximum matches the platform adapter's own
			// cap, so a figure this service would refuse to create with cannot be reached
			// by editing.
			//
			// THIS PUBLISHED FLOOR IS MARGINALLY STRICTER THAN THE SERVICE'S OWN CHECK, and
			// that direction is the safe one. The service refuses an amount whose ROUNDED
			// micro value is below one — it compares against the adapter's math.Round rather
			// than a literal, so it cannot drift from it — which admits the half-open sliver
			// [0.0000005, 0.000001) that rounds UP to one micro. Publishing 0.0000005 as the
			// contract would state a minimum that is not a whole unit in any platform's
			// billing and that no caller has a reason to send; publishing one micro states
			// the real floor and simply closes that sliver to HTTP callers before the handler
			// sees it. Nothing a generated client can send is accepted here and refused
			// there — the published contract is never the looser of the two.
			Attribute("budget", Float64, "New budget amount, in the AD ACCOUNT's own currency (NOT USD). Must be strictly positive. On Meta it must also be a whole number of the account currency's minor unit — whole units for a zero-decimal currency such as JPY or KRW, cents for USD — and an amount finer than that is refused with 400, never rounded, so the budget this service records is the one Meta was sent.", func() {
				Minimum(0.000001)
				Maximum(1000000000)
				Example(2500.00)
			})
			// Required, and deliberately not defaulted: this endpoint refuses a pacing model
			// that does not match the campaign's current one, so a defaulted 'daily' would
			// turn a caller's omission into a 409 about a pacing they never named.
			Attribute("budget_type", String, "The pacing the amount is expressed in. MUST match the campaign's current upstream pacing — this endpoint changes the amount, never the pacing.", func() {
				Enum("daily", "lifetime")
				Example("daily")
			})
			Attribute("ad_set_id", String, "META ONLY (#1163): the ad set whose budget to change, one this service created for the campaign. Required on a campaign with several ad sets (409 without it), unless the campaign holds the budget (metaConfig.campaignBudget, 409 with it); omit it on any other.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(32)
				Example("120210000000000888")
			})
			Required("project_id", "brief_id", "campaign_id", "budget", "budget_type")
		})
		Result(Campaign)
		commonBriefErrors()
		indexWaitErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			PATCH("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/budget")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("update-campaign-bid", func() {
		Description("Change a campaign's MAX COST-PER-CLICK BID on its ad platform, then persist the new bid. " +
			"A MUTATION on a live paid campaign, dispatched to the platform first, with the same ONE-WAY " +
			"invariant as update-campaign-budget: the new bid is never persisted before the platform " +
			"confirms it; once confirmed, a failed row write answers 500 with the platform holding the new " +
			"bid, logged as a divergence, and re-applying the same bid reconciles it. " +
			"ONE MANUAL CPC BID, AT THE LEVEL THIS SERVICE'S CREATE PATH PUTS IT — never a bid strategy. " +
			"Google Ads: the cpc_bid_micros of the ad group this service created for the campaign " +
			"(keywords are created without their own bids, so they inherit it); it is the one platform whose " +
			"row can record SEVERAL ad groups, and because siblings carry independent max CPC bids a row " +
			"recording more than one is refused (409) rather than resolved — set the bid on the ad group you " +
			"mean in Google Ads. " +
			"Microsoft Advertising: the default CpcBid of the ONE ad group this service created for the " +
			"campaign (keywords are created without their own bids, so they inherit it). Reddit: the " +
			"bid_value of the ONE ad group this service created. Meta: the bid_amount (a bid cap, in the " +
			"account currency's minor units) of the ONE ad set this service created (a campaign made with " +
			"metaConfig.adSets is refused with 409). X: the " +
			"bid_amount_local_micro of the ONE line item this service created. A campaign whose row " +
			"records none (an adopted campaign, or one whose creation never reached it) is refused (409): " +
			"the service will not choose which of several to re-bid. LinkedIn: the campaign's own unitCost " +
			"(a decimal amount at whole cents, written in the currency the campaign's current unitCost reports, " +
			"its ad account's (#821) — a sub-cent amount is refused 400 rather than " +
			"rounded); an ADOPTED LinkedIn campaign is refused (409). " +
			"REFUSED (409) WHEN THE BID WOULD BE IGNORED OR IS NOT A COST PER CLICK. A manual bid only does " +
			"something under a bid strategy that reads it — Google's MANUAL_CPC; Microsoft's EnhancedCpc or ManualCpc; Reddit's " +
			"MANUAL_BIDDING with bid_type CPC; Meta's LOWEST_COST_WITH_BID_CAP with billing_event AND " +
			"optimization_goal both LINK_CLICKS (a Meta bid cap is per optimization event and, billed on " +
			"impressions, per 1,000 impressions — so only that pairing is a max cost per click; a campaign made with " +
			"metaConfig.campaignBudget holds the strategy itself, and its daily budget must be at least 5 times the bid, 400); X's MAX " +
			"with pay_by LINK_CLICK; LinkedIn's costType CPC with optimizationTargetType NONE or " +
			"ENHANCED_CONVERSION (its two manual-bidding modes). Under an automated or target strategy (Google " +
			"TARGET_CPA, TARGET_ROAS, TARGET_SPEND, MAXIMIZE_CLICKS, MAXIMIZE_CONVERSIONS, " +
			"MAXIMIZE_CONVERSION_VALUE, TARGET_IMPRESSION_SHARE, MANUAL_CPM, MANUAL_CPV, or any portfolio " +
			"strategy — Google offers no portfolio MANUAL_CPC, so a campaign on one never reports MANUAL_CPC " +
			"and is refused by the same check; Microsoft MaxClicks, " +
			"MaxConversions, TargetCpa, TargetRoas, MaxConversionValue, TargetImpressionShare, a portfolio " +
			"strategy the read cannot name; Reddit BIDLESS, MAXIMIZE_VOLUME, TARGET_CPX; Meta " +
			"LOWEST_COST_WITHOUT_CAP, COST_CAP, LOWEST_COST_WITH_MIN_ROAS; X AUTO, TARGET; LinkedIn MAX_*, " +
			"TARGET_COST_PER_*, CAP_COST_AND_*, or any CPM/CPV campaign) the platform " +
			"would ignore it or, worse, the write would be read as a request to switch strategy — and this " +
			"endpoint NEVER switches strategy, billing or charge unit. An unreported strategy is refused " +
			"the same way rather than assumed manual. On Reddit the CAMPAIGN's strategy is checked first " +
			"and then the ad group's: with Campaign Budget Optimization on (as on every campaign this " +
			"service creates without adGroupBudgets) the ad group's strategy must match the campaign's, so both must be " +
			"MANUAL_BIDDING; with it off (as on every manual campaign this service creates) the campaign reports no " +
			"strategy and the ad group's decides. ELIGIBILITY FOLLOWS THE PLATFORM'S CURRENT STRATEGY, not how the campaign was " +
			"created: campaigns created with strategy manual are immediately eligible, an automatic one " +
			"an operator later switches to a manual per-click bid becomes eligible, and a manual one switched " +
			"to automatic becomes ineligible. Since LFXV2-2665 a Microsoft campaign created without `bidding` " +
			"(and without cpcBid) is MaxClicks, not Microsoft's EnhancedCpc default, so this endpoint answers " +
			"409 for it until switched, and a LinkedIn one is WEBSITE_VISIT + MAX_CLICK. CAMPAIGNS THIS SERVICE CREATES: one created with the dispatch config's " +
			"`bidding.strategy` `manual` (create-campaigns) is created in exactly the shape this endpoint " +
			"accepts on its platform — Microsoft EnhancedCpc with the ad group's CpcBid, Meta a link-click " +
			"bid cap, Reddit MANUAL_BIDDING CPC on the ad group, X MAX per link click, LinkedIn CPC " +
			"with optimizationTargetType NONE and unitCost — so it can be re-bid here. One created with " +
			"AUTOMATIC bidding (the default) is refused (409) until an operator moves it to a manual " +
			"per-click bid in the platform's own UI: Microsoft MaxClicks, Meta LOWEST_COST_WITHOUT_CAP, COST_CAP " +
			"or LOWEST_COST_WITH_MIN_ROAS, " +
			"Reddit BIDLESS, X AUTO, LinkedIn WEBSITE_VISIT + MAX_CLICK. GOOGLE ADS, which `bidding` does not " +
			"cover, is the exception: a SEARCH campaign this service creates " +
			"defaults to MANUAL_CPC, so the guard is expected to pass there without any operator change — " +
			"while a Demand Gen, Performance Max, Video or Display campaign defaults to an automated " +
			"strategy and is refused. Either way the guard decides on what the " +
			"platform REPORTS, never on what was created. " +
			"On every adapter the amount is in the AD ACCOUNT's own currency, not USD, and this service " +
			"converts nothing; the LinkedIn adapter writes it in the currency the campaign's current " +
			"unitCost reports and refuses (409) a campaign whose bid currency is unreported or malformed. " +
			"Google Ads, Microsoft Advertising, Reddit, Meta, X and LinkedIn today: a campaign on any other " +
			"platform is refused with 400. " +
			"**409** when the change is refused BEFORE the platform is written, so nothing has changed: the " +
			"campaign is unprovisioned; it belongs to a different ad account than the project's connection " +
			"now resolves to, or does not record which ad account it was created under; its bid strategy is " +
			"automated, a target, or unreported; or the bid could not be addressed (no recorded ad group, ad " +
			"set or line item, one reporting another campaign or deleted, or one bidding in a unit other " +
			"than `bid_type`). None is retryable. " +
			"**400** for a request fault: a non-positive, non-finite or out-of-range bid, an unknown bid type, " +
			"a platform with no bid-write capability wired, or a bid the campaign's platform refuses on its " +
			"own minimum or maximum — the response names what it was. " +
			"**503** when the platform could not be reached or did not confirm — including a throttled Meta, " +
			"X or LinkedIn write, which is never retried in-call; the row is unchanged. Setting the same bid twice " +
			"converges, but verify the bid in the ad platform before retrying.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			// Minimum is ONE MICRO for the reason update-campaign-budget's is: Goa's Minimum
			// is inclusive, zero is not a bid, and a micro is the finest unit any supported
			// platform bills in (Reddit and X set bids in micro-units). Each platform's own,
			// stricter floor — Microsoft's 0.01 in the account currency, Meta's one minor unit
			// — is applied by its adapter and answered 400 with the reason. The maximum is the CONTRACT's
			// ceiling, deliberately loose enough for high-unit currencies (JPY, KRW, IDR);
			// each adapter applies the platform's own, lower one.
			Attribute("bid", Float64, "New maximum cost-per-click bid, in the AD ACCOUNT's own currency (NOT USD). Must be strictly positive.", func() {
				Minimum(0.000001)
				Maximum(1000000)
				Example(2.50)
			})
			// Optional, unlike budget_type: there is only one value today, and it exists so the
			// contract names the unit the amount is in. An ad group bidding in another unit (a
			// Reddit CPM ad group, a Meta cap billed on impressions, an X line item charged per
			// impression) is refused 409 rather than re-bid in a unit the caller never named — the
			// same "never translate" rule budget_type follows.
			//
			// NO Goa Default: with Default plus Enum, the generated CLI validates the empty value
			// before applying the default, so a body without bid_type fails there. Without a
			// Default the field is an optional pointer, validated only when present, and the
			// service applies the cpc default (nil or empty → cpc).
			Attribute("bid_type", String, "The unit the bid is expressed in; defaults to cpc when omitted. Only a max cost-per-click bid is supported; it MUST match how the campaign's ad group, ad set or line item bids upstream.", func() {
				Enum("cpc")
				Example("cpc")
			})
			Required("project_id", "brief_id", "campaign_id", "bid")
		})
		Result(Campaign)
		commonBriefErrors()
		indexWaitErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			PATCH("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/bid")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("update-campaign-targeting", func() {
		Description("REPLACE a campaign's AUDIENCE TARGETING on its ad platform after create (#666), then record " +
			"it on the row's config snapshot. LinkedIn, Reddit (#903, see REDDIT below) and Meta (#981, see META below) only: a campaign on any other platform is refused with 400. " +
			"A MUTATION on a live paid campaign with update-campaign-bid's ONE-WAY invariant: nothing is recorded " +
			"before LinkedIn confirms; a failed row write after that answers 500 with LinkedIn holding the new " +
			"targeting, and re-sending the same request reconciles it. " +
			"THE WHOLE TARGETING, NEVER A DELTA: LinkedIn's PARTIAL_UPDATE $set replaces targetingCriteria " +
			"wholesale, so `targeting` and `geo_targets` state the complete audience. `targeting` takes " +
			"linkedInConfig.targeting's shape and rules (include 1 to 10 ANDed clauses of ORed facets, exclude " +
			"ORed, the same facets, URN shapes, caps and refused combinations); the employerExclusions the create " +
			"recorded in the row's service-owned result (never the caller-editable config snapshot) are merged into " +
			"exclude.employers. When no include clause names " +
			"interfaceLocales the update adds one clause {interfaceLocales: [urn:li:locale:en_US]}, the locale " +
			"every create sends, so the audience keeps the language it had; ten clauses with no interfaceLocales " +
			"are refused. Status, budget, bidding and the delivery options are never sent. " +
			"audienceMatchingSegments and dynamicSegments name resources of the ad account and require " +
			"global_marketing_ops on the project (403 otherwise, 503 when the role cannot be checked). " +
			"Behind LINKEDIN_ADS_TARGETING_UPDATE_ENABLED, off by default (400 while off). " +
			"**409** when refused BEFORE LinkedIn is written: the campaign is unprovisioned or still provisioning, " +
			"was adopted, does not record its ad account or the employer exclusions it was created with (rows created " +
			"before #666, or whose create reused a same-name campaign), belongs to another ad account than " +
			"the connection now resolves to, LinkedIn reports it terminal or omits its account or status, or (#837) " +
			"the row's result records a locationFacet key that is neither \"locations\" nor \"profileLocations\" " +
			"(null, \"\", another word or type), with its own message. The update keeps the recorded location " +
			"facet; an absent key means the default \"locations\". " +
			"**400** for a request fault: the gate off, a targeting or geo_targets the rules refuse, a platform " +
			"without the capability, or LinkedIn's definite refusal of the targeting — the response names which. " +
			"**404** when LinkedIn holds no campaign with the stored id (deleted upstream), or the project has no " +
			"connection for the channel. **500** when the LF system connection is missing or unusable or stored " +
			"credentials cannot be decrypted. " +
			"**503** when LinkedIn could not be reached or did not confirm (a 429 is never retried in-call); verify " +
			"the targeting in Campaign Manager before retrying. On success the row's config snapshot records the " +
			"targeting, locations and employer exclusions sent and drops targetingProfile, targetingProfiles and jobFunctions, which a " +
			"custom targeting leaves unread. " +
			"REDDIT (#903): send reddit_targeting INSTEAD of targeting and geo_targets (a LinkedIn campaign takes only those two, " +
			"both required; a Reddit campaign only reddit_targeting; mixing them is 400). Everything above this sentence is " +
			"LinkedIn's. Each named member REPLACES that member on Reddit; an absent member is left as Reddit holds it. " +
			"communities and interests go to the subreddit ad group of a split create, or to the single ad group; geolocations " +
			"and excluded_geolocations to every ad group the create recorded. Each ad group is written by one PATCH " +
			"/ad_groups/{id} of its whole targeting object, every other member (keywords, excluded keywords, placements, " +
			"devices, audiences) sent back as read, under the per-ad-group targeting lock the keyword levers use, then re-read " +
			"to confirm. Behind REDDIT_TARGETING_UPDATE_ENABLED, off by default (400 while off); sub-country geolocations, " +
			"country exclusions and sub-country exclusions also need the flags create gates them behind. 400: the gate off, a " +
			"member the rules refuse, a value Reddit does not offer (with REDDIT_TARGETING_RESOLUTION_ENABLED or a sub-country " +
			"id), a community also in the ad group's excluded_communities, or Reddit's definite refusal of the first write. " +
			"409: the campaign is still provisioning or needs reconciliation, or has no platform campaign id yet (the " +
			"guards both platforms share); the row does not record the ad account it was created under (re-dispatch first), records no ad group " +
			"(adopted), or records a campaign or ad group id that cannot address a Reddit request; the campaign was created " +
			"under, or Reddit reports it under, another ad account than the project's connection; the connection has no ad " +
			"account selected or is not usable; a campaign status other than exactly ACTIVE or PAUSED (ARCHIVED, DELETED, " +
			"unreported, blank or unrecognised); an ad group gone, under another " +
			"campaign or account, or with a targeting that cannot be read; communities or interests with no subreddit ad " +
			"group, or communities for a single ad group that targets none; another targeting write on the ad group in " +
			"progress. An empty interests or excluded_geolocations clears it; the generated Go client sends it as [] and an " +
			"omitted (nil) one as null, which is read as absent. 503: a write unconfirmed, or any failure after a write was applied (partially applied; verify in Reddit " +
			"Ads Manager before retrying). Values every ad group already holds are recorded without a write. On success the " +
			"row's config snapshot records them in redditConfig's keys (subreddits, interests, geoTargets and " +
			"subCountryGeoTargets, excludedGeoTargets and excludedSubCountryGeoTargets). " +
			"META (#981): send meta_targeting INSTEAD of the other platforms' members (mixing them is 400). It changes the ad set " +
			"the create recorded; with several, the one `meta_targeting.ad_set_id` names, judged on its own locations and audience. Each named member REPLACES that member; an absent one is left as Meta holds it; an empty list " +
			"clears it. Meta replaces an ad set's whole targeting on every update, so the ad set is read first and every other " +
			"member (placements, devices, operating systems, brand safety, anything set in Ads Manager) is sent back as read, in one " +
			"POST /{ad_set_id} of targeting only, never retried in-call. With META_GRAPH_V27_ENABLED the Instagram Explore feed, which " +
			"Meta no longer takes, is left out, and an ad set whose only Instagram placement it is gets a 400. Meta may restart the ad set's learning phase after an audience change. " +
			"custom_audiences and excluded_custom_audiences require global_marketing_ops (403). Behind META_TARGETING_UPDATE_ENABLED, " +
			"off by default (400 while off); each non-empty member also needs the flag create gates it behind. When the result restricts " +
			"who is reached and the ad set has no Advantage+ audience setting, it is set to off, as at create. 400: a gate off, a member the " +
			"rules refuse, a country Meta does not allow, no location left, overlapping locations, an EU location on an ad set without " +
			"both DSA disclosures, an audience of another ad account, an id Meta no longer offers, on a campaign in a special ad " +
			"category (#1029) any location change or targeting the category does not allow, any location change on a phone call campaign (#1226), or Meta's definite refusal. 409: the row " +
			"does not record its ad account or an ad set (adopted), records several ad sets (metaConfig.adSets) and `meta_targeting.ad_set_id` does not say which, or does not record the one it names, or records an ad set id that cannot address a Meta request; another ad " +
			"account; the connection has no ad account selected or is not usable; the ad set gone or under another campaign; the campaign or " +
			"ad set DELETED or ARCHIVED, or a status not reported; when interests, behaviors or work_positions are named, detailed targeting " +
			"that is narrowed (at create or in Ads Manager); when countries, regions or cities are named, locations of a kind this service does not send; a " +
			"targeting that cannot be read, or changed on Meta during the checks. 503: a read failed (nothing " +
			"changed) or the write is unconfirmed (verify in Meta Ads Manager before retrying). A targeting the ad set already has is " +
			"recorded without a write. On success the row's config snapshot records the members in metaConfig's keys (targeting and geoTargets).")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			// Slug-only, like create-campaigns and adopt-campaign: the segment facets' global_marketing_ops
			// check is keyed by the project slug.
			projectSlugAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Attribute("targeting", LinkedInTargetingUpdate, "LINKEDIN ONLY: the complete targeting, in linkedInConfig.targeting's shape. Required with geo_targets for a LinkedIn campaign.")
			Attribute("geo_targets", ArrayOf(String, func() {
				Pattern(`^urn:li:geo:[1-9][0-9]{0,18}$`)
				Example("urn:li:geo:103644278")
			}), "LINKEDIN ONLY: the complete locations, 1 to 100 urn:li:geo:<id> URNs (duplicates dropped). They form the first ANDed clause, as at create. Required with targeting for a LinkedIn campaign (the service enforces at least one).", func() {
				MaxLength(100)
				Example([]string{"urn:li:geo:103644278", "urn:li:geo:101282230"})
			})
			Attribute("reddit_targeting", RedditTargetingUpdate, "REDDIT ONLY (#903): the audience members to replace on a Reddit campaign's ad groups. Send it INSTEAD of targeting and geo_targets.")
			Attribute("meta_targeting", MetaTargetingUpdate, "META ONLY (#981): the audience members to replace on a Meta campaign's ad set. Send it INSTEAD of targeting and geo_targets.")
			Required("project_id", "brief_id", "campaign_id")
			// One example per platform (#910): a single generated example fills every attribute,
			// so it combined reddit_targeting with targeting and geo_targets — a body that is
			// always refused 400. The CLI usage takes the last one.
			Example("LinkedIn campaign", map[string]any{
				"targeting": map[string]any{
					"include": []any{
						map[string]any{"skills": []any{"urn:li:skill:17"}},
						map[string]any{"seniorities": []any{"urn:li:seniority:5", "urn:li:seniority:6"}},
					},
					"exclude": map[string]any{"employers": []any{"urn:li:organization:1337"}},
				},
				"geo_targets": []any{"urn:li:geo:103644278", "urn:li:geo:101282230"},
			})
			Example("Reddit campaign", map[string]any{
				"reddit_targeting": map[string]any{
					"communities":  []any{"kubernetes", "golang"},
					"geolocations": []any{"US", "CA"},
				},
			})
		})
		Result(Campaign)
		commonBriefErrors()
		indexWaitErrors()
		Error("Forbidden", ForbiddenError, "The caller lacks the role an input requires")
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			PATCH("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/targeting")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
			Response("Forbidden", StatusForbidden)
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("get-campaign-targeting", func() {
		Description("READ a LinkedIn campaign's CURRENT audience targeting from LinkedIn (#851), in " +
			"update-campaign-targeting's request shape, so an editor opens on what LinkedIn serves and sends it back " +
			"with the returned version as If-Match. A pure read: LinkedIn is only read (one GET of the campaign) and " +
			"nothing is written to the row. Requires global_marketing_ops on the project (403 otherwise, 503 when the " +
			"role cannot be checked) on every row except a Reddit one, checked after the row is loaded and before any " +
			"platform is read. LinkedIn, Reddit and Meta only: a campaign on any other platform " +
			"is refused with 400. The location clause becomes geo_targets and location_facet; every other include " +
			"clause, in LinkedIn's order, becomes targeting.include (an interfaceLocales clause included, and its " +
			"values listed in interface_locales); exclude.or becomes targeting.exclude, without the staff " +
			"employer_exclusions the row recorded, which every update merges back. `editable` says whether the update " +
			"would accept the result sent back unchanged; when false, not_editable_reason says why (the update's " +
			"deployment gate off, the row provisioning or needing reconciliation, adopted, no recorded employer " +
			"exclusions or an unknown recorded location facet, LinkedIn omitting the account or status or reporting " +
			"the campaign terminal, an upstream location facet other than the one an update would send, or a facet " +
			"or combination the update's rules refuse). " +
			"**409** when the campaign is not provisioned, does not record its ad account, belongs to another ad " +
			"account than the connection, the connection has no ad account selected or is not usable, or LinkedIn reports a targetingCriteria shape the update cannot represent " +
			"(not the and/or nesting, no location clause or more than one, a location facet beside another facet). " +
			"**404** when LinkedIn holds no campaign with the stored id, or the project has no connection for the " +
			"channel. **500** when the LF system connection is missing or unusable or credentials cannot be decrypted. " +
			"**503** when LinkedIn could not be read. " +
			"REDDIT (#912): a Reddit row answers reddit_targeting instead of geo_targets, location_facet and targeting " +
			"(everything above this sentence is LinkedIn's): the communities, interests, geolocations and " +
			"excluded_geolocations update-campaign-targeting's reddit_targeting writes, in the form it accepts, read with " +
			"one GET /ad_groups/{id} per ad group the create recorded (and one GET of the campaign). communities and " +
			"interests come from the subreddit ad group of a split create, or the single ad group; geolocations and " +
			"excluded_geolocations from every recorded ad group, as their union, with geolocations_differ and " +
			"excluded_geolocations_differ true when the ad groups disagree. Each member's *_editable says whether the " +
			"update would accept it sent back unchanged (not_editable_reasons says why not); editable is true when at least " +
			"one is. Nothing is written. No global_marketing_ops check: update-campaign-targeting applies none to " +
			"reddit_targeting. Behind REDDIT_TARGETING_UPDATE_ENABLED, the update's gate: 400 while it is off, " +
			"before Reddit is read. 409: the campaign has no platform campaign id yet (not provisioned); the row does not record the ad account it was created under, records no ad group " +
			"(adopted) or a campaign or ad group id that cannot address a Reddit request; another ad account than the " +
			"connection's; an ad group gone, reported under another campaign or account, or with a targeting that cannot be " +
			"read; the connection has no ad account selected or is not usable. 404 when Reddit holds no such campaign, or " +
			"the project has no Reddit connection. 500 when the LF system connection is missing or unusable or credentials " +
			"cannot be decrypted. 503 when Reddit could not be read. A campaign whose status is anything but exactly " +
			"ACTIVE or PAUSED (ARCHIVED, DELETED, omitted, blank or unrecognised) is answered with every member not editable. " +
			"META (#1248): a Meta row answers meta_targeting instead: for each ad set the create recorded, the members " +
			"update-campaign-targeting's meta_targeting writes, as Meta holds them, with Meta's names, and " +
			"not_editable_reasons for each member that update would refuse to change (narrowed detailed targeting, postal " +
			"codes, a radius or excluded places when it is a location, the locations of a phone call campaign or a special ad " +
			"category, or an ad set or campaign deleted or archived or with no reported status) or that Meta reports in an " +
			"unknown shape, and clear_only_reasons for each member it would only let be cleared (what a special ad category " +
			"does not allow, a list whose create flag is off). editable is true when at least one member can be changed or " +
			"cleared. Behind META_TARGETING_UPDATE_ENABLED, " +
			"the update's gate: 400 while it is off, before Meta is contacted. 409: not provisioned; the row records no ad " +
			"account or no ad set (adopted), or an id that cannot address a Meta request; another ad account than the " +
			"connection's; no ad account selected or the connection not usable; an ad set reported under another campaign, " +
			"or with a targeting that cannot be read. 404 when the project has no Meta connection. 500 as for Reddit. 503 when Meta could not be read, " +
			"a campaign Meta says does not exist included, since it cannot tell a deleted one from one it may not show.")
		Payload(func() {
			bearerToken()
			// Slug-only, like update-campaign-targeting: the global_marketing_ops check is keyed by it.
			projectSlugAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(LinkedInCampaignTargeting)
		commonBriefErrors()
		Error("Forbidden", ForbiddenError, "The caller lacks the global_marketing_ops role")
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/targeting")
			Header("bearer_token:Authorization")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("Forbidden", StatusForbidden)
		})
	})

	Method("update-campaign-schedule", func() {
		Description("Change a campaign's END DATE on its ad platform after create (#873, LinkedIn brief row L20; #903, " +
			"Reddit; #925, Google Ads; #979, Meta), then record it on the row (end_date and the config snapshot's endDate). LinkedIn, " +
			"Reddit, Google Ads and Meta only: a campaign on any other platform is refused with 400. `start_date` is Google " +
			"Ads only (400 on any other platform). " +
			"GOOGLE ADS (#925): one campaigns:mutate of end_date_time, 23:59:59 of end_date in the ad account's time " +
			"zone (customer.time_zone), as at create; with start_date, also start_date_time (00:00:00 of it), allowed " +
			"only while the campaign has not started. Behind GOOGLE_ADS_SCHEDULE_UPDATE_ENABLED, off by default (400 " +
			"while off). 400: the gate off, not a calendar date, an end before the start, an end or new start already " +
			"past in the account's time zone, or Google's definite 400 refusal. 409: the campaign is unprovisioned or " +
			"still provisioning, does not record the customer it was created under, belongs to another customer than " +
			"the connection now resolves to, or its stored id cannot address Google; the project's own connection has " +
			"no account selected, a malformed stored account id or is otherwise not usable (an LF system connection " +
			"fault is a 500 instead); REMOVED, already ended, a start change on a campaign that has started, Google " +
			"omits the status, start or account time zone, or the time zone is unknown. 404: Google holds no such " +
			"campaign, or the project has no connection for the channel. 503: Google could not be reached or the " +
			"write is unconfirmed (verify both dates before retrying). Dates the campaign already has are recorded " +
			"without a write. " +
			"REDDIT (#903): end_time is moved on the campaign AND on every ad group the create recorded (both ad " +
			"groups of a split create), as 00:00 UTC of end_date exactly as at create (so end_date itself is not " +
			"served). Each write is a PATCH carrying end_time only; a later end is written to the campaign first, an " +
			"earlier one to the ad groups first, and entities already at the end are skipped. Behind " +
			"REDDIT_SCHEDULE_UPDATE_ENABLED, off by default (400 while off). 400: the gate off, not a calendar date, " +
			"past, not after the campaign's start, a LIFETIME_SPEND budget the longer flight puts under Reddit's " +
			"$5-a-day minimum, or Reddit's definite refusal of the first write. 409: no recorded ad group (adopted), " +
			"ARCHIVED or DELETED, ended, campaign budget optimization off or unreported, Reddit omits the status or " +
			"start, an ad group that is gone or not reported under this campaign, or, for a longer flight, a " +
			"budget type that is unreported or not LIFETIME_SPEND/DAILY_SPEND or a lifetime budget that is " +
			"unreported or not positive. 503: a write unconfirmed, a 2xx response that declares a key twice or " +
			"echoes an explicitly null end_time, or any " +
			"failure after a write was applied (partially applied; verify before retrying). An end every entity " +
			"already has is recorded without a write. " +
			"META (#979): end_time is moved on the ad set the create recorded, where the create puts the flight, as " +
			"23:59:59 UTC of end_date exactly as at create. One update carrying end_time only, never retried. Behind " +
			"META_SCHEDULE_UPDATE_ENABLED, off by default (400 while off). 400: the gate off, not a calendar date, " +
			"past, not after the start, or Meta's definite refusal (for example a lifetime budget too small for the " +
			"longer flight). 409: no recorded ad set (adopted), the ad set gone or not reported under this campaign, " +
			"the campaign or the ad set DELETED or ARCHIVED, ended, or Meta omits a status or a readable start. 503: Meta could not be reached " +
			"or the write is unconfirmed (verify before retrying). An end the ad set already has is recorded without " +
			"a write. A campaign with several ad sets (metaConfig.adSets) gets the end on each one not DELETED or ARCHIVED (409 when all are): all are checked before the first " +
			"write, and a change that stops part-way is a 503 that says which ad sets have the new end, with the old end still " +
			"recorded; sending the same end again finishes it, unless Meta refused the end for an ad set, which the 503 says and which has to be fixed first. The rest of this description is LinkedIn's. A MUTATION on a live paid campaign with update-campaign-bid's ONE-WAY " +
			"invariant: nothing is recorded before LinkedIn confirms; a failed row write after that answers 500 with " +
			"LinkedIn holding the new end, and re-sending the same request reconciles it (a campaign already ending " +
			"there is recorded without a write). " +
			"`end_date` is a YYYY-MM-DD date; the campaign runs through 23:59:59.999 UTC of that day, as at create. " +
			"Sent as one PARTIAL_UPDATE of runSchedule carrying the campaign's own start, which LinkedIn makes " +
			"immutable, and the new end; status, budget, bidding and targeting are never sent. When the new end is " +
			"later than the campaign group's end, the group's end is widened to it first (the create path's widening: " +
			"it never moves a group's end earlier). A shorter end leaves the group alone. " +
			"Behind LINKEDIN_ADS_SCHEDULE_UPDATE_ENABLED, off by default (400 while off). " +
			"**400** for a request fault: the gate off, an end_date that is not a calendar date, already past, or not " +
			"after the campaign's start, a lifetime budget the longer flight would put under LinkedIn's $10-a-day " +
			"fixed-schedule floor, a platform without the capability, or LinkedIn's definite refusal — the response " +
			"names which. " +
			"**409** when refused BEFORE LinkedIn is written: the project's own LinkedIn connection has no ad account " +
			"selected or is not usable (inactive or otherwise; an LF system connection fault is a 500 instead), " +
			"the campaign is unprovisioned or still provisioning, was " +
			"adopted, does not record its ad account, belongs to another ad account than the connection now resolves " +
			"to, has ended, is ARCHIVED, COMPLETED or terminal on LinkedIn, is a daily-capped lifetime campaign " +
			"(LinkedIn runs a total plus a daily budget only on a continuous schedule, so its group's end bounds it), " +
			"LinkedIn omits its account, status, start, group or a readable budget (or reports no budget), its lifetime budget is " +
			"not in USD (the floor checked for a longer flight is USD-only), the group would need widening but the campaign has " +
			"no end of its own (the group's end is what stops it) or LinkedIn reports the group without a name, or its campaign group ends earlier " +
			"and holds another campaign that can still serve with no end of its own or one later than the group's (any " +
			"budgets, a daily-only one included), whose flight widening the group would lengthen, or the campaign's own " +
			"end is later than its group's end. An end the campaign already has is recorded " +
			"without a write and without these campaign checks, so a retry after a confirmed change reconciles. " +
			"**404** when LinkedIn holds no campaign with the stored id (deleted upstream), or the project has no " +
			"connection for the channel. **500** when the LF system connection is missing or unusable or stored " +
			"credentials cannot be decrypted. " +
			"**503** when LinkedIn could not be reached, the campaign group could not be confirmed to cover the new " +
			"end (the campaign was not modified), or the campaign write was not confirmed (sent once; a 429 is never " +
			"retried in-call): verify the end date in Campaign Manager before retrying.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Attribute("end_date", String, "The new end date, YYYY-MM-DD; a LinkedIn campaign runs through the end of that day, UTC, a Reddit campaign until 00:00 UTC of it, a Meta campaign through 23:59:59 UTC of it (as at create)", func() {
				Pattern(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
				Example("2027-03-31")
			})
			Attribute("start_date", String, "Google Ads only: a new start date, YYYY-MM-DD, for a campaign that has not started; the campaign starts at 00:00 of that day in the ad account's time zone (as at create). Omit to keep the start", func() {
				Pattern(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
				Example("2027-02-01")
			})
			Required("project_id", "brief_id", "campaign_id", "end_date")
		})
		Result(Campaign)
		commonBriefErrors()
		indexWaitErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			PATCH("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/schedule")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			indexWaitResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("apply-keyword-actions", func() {
		Description("Pause or remove Google Ads or Microsoft Advertising keywords on one campaign. " +
			"A MUTATION on a live paid campaign: pausing or removing a keyword changes what serves, so it " +
			"is validated exactly like a create. The batch's syntax, the campaign's provisioning and the " +
			"campaign's ad account are checked against the project's current connection BEFORE the ad " +
			"platform is contacted at all; each keyword is then resolved on the platform and confirmed to be a " +
			"live POSITIVE keyword in this campaign's ad group BEFORE ANY MUTATION is issued — a read, so nothing " +
			"has changed if that check refuses. " +
			"GOOGLE ADS IS ALL-OR-NOTHING: the batch is one atomic adGroupCriteria:mutate with partial failure disabled, " +
			"so either every action applied or none did. A caller is never left working out which half of " +
			"a spend-stopping request took effect. " +
			"MICROSOFT ADVERTISING IS NOT: PAUSE is one UpdateKeywords call and REMOVE one DeleteKeywords call, " +
			"and Microsoft applies each item independently. The same ownership guards run first (each keyword " +
			"id must be a live keyword in THIS campaign's ad group, read before anything is changed), and the " +
			"200 then carries one result per action, in request order, each with its own outcome — APPLIED, " +
			"FAILED or UNCONFIRMED — and applied_count counts only APPLIED. A Microsoft request answers 503 " +
			"only when no call was answered item by item. " +
			"KNOWN LIMITATION (Microsoft Advertising): a keyword PAUSED here is RE-ENABLED by the next " +
			"activation of the campaign through the status endpoint, because that cascade enables every " +
			"keyword the campaign was created with and this endpoint persists nothing that distinguishes an " +
			"operator's pause from the Paused state keywords are created in. Pause it again after activating, " +
			"or pause it in Microsoft Advertising. There is no ENABLE action: a paused keyword is un-paused by " +
			"activating the campaign or in Microsoft Advertising. A REMOVED keyword is never re-created. " +
			"REMOVE IS IRREVERSIBLE on both platforms — a removed keyword cannot be re-enabled, only " +
			"re-created with a new id. " +
			"Any other platform is refused with 400. " +
			"**409** when the change is refused before the ad platform is contacted: the campaign is unprovisioned " +
			"(no platform campaign id, or no ad group), the campaign belongs to a different ad account than " +
			"the project's connection now resolves to, the campaign does not record which ad account it was " +
			"created under (it must be re-dispatched before its keywords can be acted on — a different " +
			"remedy from reconnecting, which is why it is reported separately), or the connection row " +
			"itself is unusable. Those are non-retryable, which is why none of them is a 503. " +
			"A malformed batch is **400 even when the campaign is also unprovisioned**: a permanent " +
			"input fault the caller must fix dominates a contingent state fault they can only wait " +
			"on, matching the order the adapter validates in. " +
			"**503** carries two distinct outcomes and the MESSAGE separates them, so do not branch " +
			"on the status alone: a DEFINITE failure (nothing was applied — retry), and an " +
			"UNCONFIRMED one where the mutate may ALREADY have been applied (a short or mismatched " +
			"mutate response, a 5xx, a timeout). The unconfirmed message tells the caller to VERIFY " +
			"the campaign's keywords in the platform before retrying, because retrying an " +
			"irreversible REMOVE that already ran cannot undo it.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// MinLength(1) rather than merely Required: an empty array is a request to mutate
			// nothing, and answering it 200 would tell a caller their keywords were paused when
			// no request was ever made. MaxLength bounds one mutate call, matching the platform
			// client's own maxKeywords sanity cap.
			// The explicit Example matters: Goa fabricates one by repeating the element
			// type's example, which produced a generated CLI sample naming the SAME
			// criterion twice — a batch ValidateKeywordActions rejects with a 400, so anyone
			// pasting the documented example got an error. One action, so the sample is
			// valid by construction rather than by two ids happening to differ.
			Attribute("actions", ArrayOf(KeywordActionInput), "The keyword mutations to apply. Google Ads applies them all-or-nothing; Microsoft Advertising applies each independently and reports a per-action outcome.", func() {
				MinLength(1)
				MaxLength(60)
				Example([]map[string]any{
					{"ad_group_id": "176216228", "criterion_id": "305729261", "action": "PAUSE"},
				})
			})
			Required("project_id", "brief_id", "campaign_id", "actions")
		})
		Result(KeywordActions)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/keyword-actions")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("add-negative-keywords", func() {
		Description("Add negative keywords to one live campaign (LFXV2-2665). Four platforms, each at its own level: " +
			"Google Ads at CAMPAIGN level (campaignCriteria:mutate, negative KEYWORD criteria — the same level and " +
			"resource its create path attaches an exclusion list through); " +
			"Microsoft Advertising at CAMPAIGN level (AddNegativeKeywordsToEntities, EntityType Campaign); Reddit in " +
			"the excluded_keywords of the ONE ad group this service created (a whole-targeting PATCH, behind " +
			"REDDIT_KEYWORD_TARGETING_WRITES_ENABLED — off is 400 before Reddit is contacted); X as one negated " +
			"keyword targeting criterion (operator_type NE) per keyword on the ONE line item this service created. " +
			"A campaign on any other platform is refused with 400 before anything is contacted. " +
			"Match types per platform: Google Ads Broad, Phrase or Exact (BROAD/PHRASE/EXACT); Microsoft Exact or Phrase; X Broad, Phrase or Exact (BROAD_/PHRASE_/EXACT_KEYWORD); " +
			"Reddit Broad only, because Reddit's excluded keywords carry no match type. Any other is 400. " +
			"A MUTATION on a live paid campaign — a negative keyword stops the campaign serving on matching " +
			"queries, so it only narrows delivery — and it carries the keyword levers' guard set, all before the " +
			"platform is mutated: the batch's syntax, the campaign's provisioning, the campaign's ad account against " +
			"the project's current connection (a campaign that does not record its ad account is refused, never " +
			"assumed), and on Reddit and X a READ proving the ad group / line item is live and reported under THIS " +
			"campaign. Reddit also requires `revision`, the fingerprint get-keyword-targeting returned, and refuses " +
			"(409) when the ad group's targeting has changed since, and a blank one is 400; Google Ads, Microsoft and X " +
			"refuse a present revision, even an empty one (400). " +
			"Like apply-keyword-actions it persists nothing — the negatives live on the platform — so it takes " +
			"no If-Match and returns no ETag. " +
			"Every write is sent ONCE and never retried on a 429. The 200 carries one result per requested keyword, " +
			"in request order, each with its own outcome. A negative already there is ALREADY_PRESENT, a success, " +
			"and is not sent again. On Google Ads that is established by a READ of the campaign's existing negatives " +
			"before anything is written, and it is not an optimisation: Google's campaignCriteria:mutate is ATOMIC, so " +
			"one duplicate would fail the whole batch and take every acceptable keyword with it. For the same atomicity " +
			"every Google keyword actually SENT shares one outcome — all APPLIED, all FAILED or all UNCONFIRMED; there " +
			"is no partial result and none is invented. Microsoft adds each negative independently; Reddit's one PATCH carries every new " +
			"one, so they share its outcome (confirmed by a re-read) while ALREADY_PRESENT ones keep theirs — a batch with " +
			"any ALREADY_PRESENT item always answers per item; X sends one POST per keyword, at most 20 per " +
			"request (X's one-write-per-second account pacing), each APPLIED, FAILED (NOT_SENT, REJECTED) or UNCONFIRMED. " +
			"**400** for a malformed batch (empty or over 60 — over 20 on X —, a text over 100 characters — over 80 on Google Ads — or outside " +
			"the allowed characters, consecutive punctuation, a match type the platform does not offer, the same " +
			"keyword twice, a missing or misplaced revision), an unsupported platform, or Reddit writes switched off. " +
			"A malformed batch is 400 even when the campaign is also unprovisioned. " +
			"**409** when refused before anything is written: unprovisioned, a different ad account, an unrecorded " +
			"ad account (re-dispatch), an unusable connection, an ad group / line item this service did not record or " +
			"the platform no longer reports under this campaign, a stale Reddit revision, another LFX change to the same " +
			"Reddit ad group's targeting still in progress after a short wait (retry after reading it again), or a Reddit " +
			"ad group whose excluded keywords would exceed Reddit's 2,000. " +
			"**503** only when the platform answered nothing per keyword. The MESSAGE separates a DEFINITE " +
			"failure (nothing was added — retry) from an UNCONFIRMED one (a 5xx, a timeout, a rate limit, an " +
			"unreadable answer — verify the campaign's negative keywords before retrying).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// One explicit example for the same reason apply-keyword-actions has one: Goa's
			// fabricated sample repeats the element example, which this endpoint refuses as a
			// duplicate.
			Attribute("negative_keywords", ArrayOf(NegativeKeywordInput), "The negative keywords to add: at campaign level on Google Ads and Microsoft Advertising, on the campaign's one ad group on Reddit, on its one line item on X.", func() {
				MinLength(1)
				MaxLength(60)
				// Broad, because the generated request example also carries `revision`, which only
				// Reddit takes, and Reddit offers Broad only (PR #321 review).
				Example([]map[string]any{
					{"text": "free download", "match_type": "Broad"},
				})
			})
			// Reddit's compare-and-set token, exactly as get-keyword-targeting returned it. Never sent
			// upstream; only compared with a fresh read's fingerprint.
			Attribute("revision", String, "Reddit only, and required there: the revision get-keyword-targeting returned; an empty or blank one is 400. The add is refused (409) when the ad group's targeting no longer has that fingerprint. Google Ads, Microsoft Advertising and X refuse the field (400) whenever it is present, even empty.", func() {
				MaxLength(128)
				Example("sha256:5e1b7f0c2a9d4e3b8c6a1f0e9d8c7b6a5f4e3d2c1b0a9f8e7d6c5b4a3f2e1d0c")
			})
			Required("project_id", "brief_id", "campaign_id", "negative_keywords")
		})
		Result(NegativeKeywords)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/negative-keywords")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-keyword-targeting", func() {
		Description("Read the keyword TARGETING of a Reddit or X campaign (LFXV2-2665): the positive keywords " +
			"on the ONE ad group (Reddit) or line item (X) this service created for it, read live from the " +
			"platform and never persisted. On these two platforms a keyword is an entry in the targeting, not " +
			"a criterion with its own status, so it cannot be paused — only removed (remove-keyword-targeting). " +
			"Reddit: the keywords in the ad group's targeting, which the create path sets from redditConfig.keywords; " +
			"the response also carries `revision`, a fingerprint of the ad group's whole targeting, which a removal " +
			"must send back. X: the line item's keyword targeting criteria (BROAD/PHRASE/EXACT/UNORDERED_KEYWORD, " +
			"not negated). The X create path sets NO targeting criteria, so a campaign this service created reports " +
			"an empty list until an operator adds keywords in X Ads Manager. " +
			"Before the platform is read, the ad group / line item must be one the row records, and the campaign's " +
			"ad account must match the project's connection; the platform must then report it under THIS campaign. " +
			"Any other platform is **400**. **409** when the campaign is unprovisioned, records no ad group / line " +
			"item, belongs to a different ad account, the ad group / line item is gone or reports another campaign, " +
			"or its targeting could not be read as a keyword list. **503** when the platform could not be read.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(KeywordTargeting)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/keyword-targeting")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-campaign-ad-strength", func() {
		Description("Read Google's Ad Strength for a Google Ads campaign (#768): the rating of every live ad " +
			"(Search responsive search ads, Display responsive display ads, Demand Gen ads) and, for Performance " +
			"Max, every live asset group, with Google's own suggestions for raising it. This service creates " +
			"Google campaigns PAUSED, so this is how an operator sees the rating before enabling one. Read live " +
			"and never persisted. Scoped to this ONE campaign: the query filters on its Google id and every " +
			"returned row must name it, because the Google Ads customer is shared across foundations. " +
			"Any other platform is **400**. **409** when the campaign is unprovisioned, does not record which " +
			"customer it was created under (re-dispatch), or belongs to a different customer than the " +
			"project's connection, or when the connection is unusable. **404** with no connection, or when Google " +
			"holds no ENABLED or PAUSED campaign with this id (removed or deleted upstream). **503** when " +
			"Google could not be read or its answer could not be trusted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(CampaignAdStrength)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/ad-strength")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("remove-keyword-targeting", func() {
		Description("Remove keywords from the keyword TARGETING of a Reddit or X campaign (LFXV2-2665). A MUTATION " +
			"on a live paid campaign, guarded like the keyword actions: the batch, the campaign's provisioning, its " +
			"recorded ad account (a row that records none is refused, never assumed) and the account's match with " +
			"the project's connection are all checked before the platform is contacted; the ad group / line item is " +
			"then read and must report THIS campaign, and every named keyword must be in its current targeting, " +
			"before anything is changed. It persists nothing, so it takes no If-Match. " +
			"REFUSED (409) WHEN IT WOULD REMOVE EVERY KEYWORD: with no keyword left the ad group / line item stops " +
			"being keyword-targeted at all and serves to its other targeting alone — a widening, not a reduction. " +
			"Remove the last keyword in the platform's own UI if that is intended. " +
			"REDDIT: items name `keyword`. Reddit has no per-keyword write — the ad group's targeting is replaced as " +
			"a whole — so the service re-reads the targeting, refuses (409) unless its fingerprint still equals the " +
			"`revision` the caller sends (from get-keyword-targeting), and writes back exactly what it read with the " +
			"named keywords taken out, then reads it again to confirm, holding a per-ad-group lock shared by every " +
			"replica from that re-read through the confirmation, so two LFX writes to one ad group never interleave " +
			"(Reddit offers no conditional write, so an edit made outside LFX in that span is not excluded). After an " +
			"UNCONFIRMED write the lock is kept a further 15 seconds, since Reddit may still apply it; that narrows, but " +
			"cannot close, the window in which a late write overwrites the next one. " +
			"All items share one outcome. Reddit writes are " +
			"OFF until REDDIT_KEYWORD_TARGETING_WRITES_ENABLED is \"true\" (answered 400 like an unsupported " +
			"platform), because the write replaces the whole targeting object and has not yet been exercised " +
			"against a live ad account. " +
			"X: items name `criterion_id`; each is one DELETE of that targeting criterion, in request order, with its " +
			"own outcome; `revision` must be absent. The targeting is re-read before EACH delete, and an item whose " +
			"criterion has meanwhile gone (NOT_FOUND) or that is now the last keyword (WOULD_EMPTY) is not sent — a " +
			"concurrent removal can no longer combine with this one to empty the line item, though X offers no " +
			"conditional delete, so the moment between that re-read and the DELETE remains. " +
			"Removing a keyword cannot be undone here: re-add it in the platform. " +
			"**400** for a malformed batch (empty or over 20, an item naming the wrong field for the platform, the " +
			"same keyword twice, a keyword not in the current targeting, a missing Reddit revision) or an " +
			"unsupported platform. **409** as for the read, plus a changed Reddit targeting, another LFX change to the " +
			"same Reddit ad group's targeting still in progress after a short wait (retry after reading it again), and " +
			"the every-keyword refusal. **503** only when no item was answered. Its MESSAGE separates a DEFINITE failure (nothing was " +
			"removed — retry) from an UNCONFIRMED one (read the targeting again before retrying).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// One explicit example, for the reason apply-keyword-actions has one: Goa's fabricated
			// sample repeats the element example, which this endpoint refuses as a duplicate.
			Attribute("keywords", ArrayOf(KeywordTargetingRemovalInput), "The keywords to remove: `keyword` items on Reddit, `criterion_id` items on X.", func() {
				MinLength(1)
				MaxLength(20)
				Example([]map[string]any{
					{"keyword": "kubernetes"},
				})
			})
			Attribute("revision", String, "Reddit: the revision get-keyword-targeting returned. Required on Reddit; must be absent on X.", func() {
				MaxLength(128)
				Example("sha256:5e1b7f0c2a9d4e3b8c6a1f0e9d8c7b6a5f4e3d2c1b0a9f8e7d6c5b4a3f2e1d0c")
			})
			Required("project_id", "brief_id", "campaign_id", "keywords")
		})
		Result(KeywordTargetingRemovals)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/keyword-targeting/removals")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("add-keyword-targeting", func() {
		Description("Add POSITIVE keywords to the keyword TARGETING of an X campaign (#564 gap 12) — the counterpart of " +
			"remove-keyword-targeting. Each keyword becomes one BROAD_KEYWORD targeting criterion (operator_type EQ) on the ONE " +
			"line item this service created for the campaign, the criterion an X create sends for twitterConfig.keywords. " +
			"REDDIT (#891): the keywords are appended to the `keywords` of the campaign's KEYWORD ad group (the keyword ad group " +
			"of a create that split subreddits and keywords, or its one ad group when that one targets keywords), with the " +
			"removal's whole-targeting write: the ad group's lock, a read that must report THIS campaign, ONE PATCH sent once " +
			"(never retried on a 429) and a confirming re-read; keywords it already targets (ignoring case and repeated " +
			"whitespace) are ALREADY_PRESENT and not sent, the rest share the PATCH's outcome, and no result carries a " +
			"criterion_id. A campaign with no keyword-targeted ad group is **409** — none is created; over Reddit's " +
			"1000 keywords on the ad group is **409**. OFF until REDDIT_KEYWORD_ADD_ENABLED and " +
			"REDDIT_KEYWORD_TARGETING_WRITES_ENABLED are both \"true\". " +
			"GOOGLE ADS (G28, #926): send `keyword_entries` ({text, match_type, cpc_bid?}) instead of `keywords`, and " +
			"`ad_group_id` naming an ad group the campaign row records (optional when it records exactly one; several " +
			"without one is **409**; one it does not record is **400**). The campaign must be a live SEARCH campaign " +
			"(otherwise **409**; gone or REMOVED in Google Ads is **404**) and a cpc_bid needs Manual CPC bidding (otherwise **409**). " +
			"Before Google is contacted, a campaign with no platform campaign id (or one that is not a Google Ads campaign " +
			"id) or no recorded ad group, one that does not " +
			"record the customer it was created under, and one whose project connection now resolves to another customer " +
			"are each **409**. The connection is the project's own, or the LF system one it falls back to: a project " +
			"connection that cannot be used as configured (including a stored account id that is not digits only) is " +
			"**409**, an unusable LF system connection is **500**. The create path's keyword " +
			"rules apply (1-80 characters, the negative add's characters, a case-insensitive repeat of text and match " +
			"type dropped, the same keyword with two bids 400). The ad group's live keywords are read first: one already " +
			"there with the same match type is ALREADY_PRESENT with its criterion_id and not sent (a cpc_bid sent with it is not " +
			"applied), and one there PAUSED is FAILED with error_code PAUSED, also not sent. Each other keyword is " +
			"its own adGroupCriteria:mutate, sent once, in order: APPLIED (+ criterion_id), FAILED REJECTED (the next " +
			"keyword is still sent), or UNCONFIRMED, after which the rest are FAILED NOT_SENT. Results carry match_type and " +
			"the response carries ad_group_id. OFF until GOOGLE_ADS_KEYWORD_ADD_ENABLED is \"true\". " +
			"Any other platform is **400**. The rest of this " +
			"description is X's. " +
			"A MUTATION on a live paid campaign that can WIDEN delivery, guarded like the removal, all before X is mutated: the " +
			"batch, the campaign's provisioning, its recorded ad account (a row that records none is refused, never assumed) " +
			"and the account's match with the project's connection; then the line item is read and must report THIS campaign, " +
			"and its targeting criteria are listed completely. It persists nothing, so it takes no If-Match. " +
			"KEYWORDS follow the create-time rules: each is trimmed, must be 1-80 characters with no control character, and a " +
			"case-insensitive repeat is dropped (first spelling kept); 1 to 20 distinct keywords per request (each is its own " +
			"paced POST). THE LINE ITEM IS CAPPED AT 60 TARGETING CRITERIA, the per-create cap, counting every live criterion " +
			"it already holds (locations, languages, keywords, negatives, audiences …) plus the keywords this request would " +
			"send: over it is **409** with nothing sent. " +
			"IDEMPOTENT: a keyword the line item already targets as a live broad keyword (compared ignoring case and repeated " +
			"whitespace) is ALREADY_PRESENT, reports that criterion's id, and is not sent again. " +
			"One POST per remaining keyword, in order, paced and sent ONCE (never retried on a 429), each APPLIED (+ criterion " +
			"id), FAILED (NOT_SENT, REJECTED) or UNCONFIRMED. A per-line-item lock shared by every replica is held from the " +
			"criteria read through the last POST, so two LFX adds to one line item never both pass the cap or both send the " +
			"same keyword; after an UNCONFIRMED POST it is kept a further 15 seconds. " +
			"OFF until TWITTER_KEYWORD_ADD_ENABLED is \"true\" (answered 400 like an unsupported platform), because no " +
			"positive criterion has yet been added to a live line item. " +
			"**400** for a malformed batch, an unsupported platform or the gate off. **409** as for the removal (unprovisioned, " +
			"a different or unrecorded ad account, an unusable connection, a line item this service did not record or X no " +
			"longer reports under this campaign, unreadable targeting), the 60-criterion cap, or another LFX add to the same " +
			"line item still in progress after a short wait. **503** only when no keyword got a definite answer; its MESSAGE " +
			"separates a DEFINITE failure (nothing was added — retry) from an UNCONFIRMED one (read the targeting again).")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// Sent upstream as targeting_value after trimming. The element MaxLength is a sanity
			// bound on the raw string; the 80-character rule applies after trimming, in the service.
			Attribute("keywords", ArrayOf(String, func() {
				MinLength(1)
				MaxLength(200)
			}), "X and Reddit: the keywords to add (broad keywords on X): 1-80 characters each after trimming, no control character. Required there; refused on Google Ads, which takes keyword_entries. No schema minimum: the field is absent on Google Ads, so the 1-20 rule is the service's.", func() {
				MaxLength(20)
				Example([]string{"kubernetes", "cloud native"})
			})
			Attribute("keyword_entries", ArrayOf(KeywordAdditionInput), "Google Ads only (G28): the keywords to add, each with its match type and optional CPC bid. Required there; refused on X and Reddit. No schema minimum: the field is absent on X and Reddit, so the 1-20 rule is the service's.", func() {
				MaxLength(20)
			})
			Attribute("ad_group_id", String, "Google Ads only (G28): the ad group to add to, one this service created for the campaign. Optional when the campaign records exactly one ad group.", func() {
				Pattern(`^[1-9][0-9]{0,18}$`)
				Example("158201342877")
			})
			Required("project_id", "brief_id", "campaign_id")
			// One example per platform: the two bodies are exclusive, so a generated example that
			// combined keywords, keyword_entries and ad_group_id would be refused on every platform.
			Example("X or Reddit", map[string]any{
				"project_id": "cncf", "brief_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964fe",
				"keywords": []string{"kubernetes", "cloud native"},
			})
			Example("Google Ads", map[string]any{
				"project_id": "cncf", "brief_id": "6f9619ff-8b86-d011-b42d-00c04fc964ff", "campaign_id": "6f9619ff-8b86-d011-b42d-00c04fc964fe",
				"keyword_entries": []map[string]any{{"text": "kubecon", "match_type": "Exact", "cpc_bid": 1.5}},
				"ad_group_id":     "158201342877",
			})
		})
		Result(KeywordTargetingAdditions)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/keyword-targeting/additions")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("list-meta-ad-sets", func() {
		Description("Read the AD SETS of a Meta campaign live (LFXV2-2665): each ad set's name, configured and effective status, bid strategy and own budget, with its impressions, clicks, spend and CTR over the window. A pure read — the platform is only read and nothing is persisted. " +
			"Upstream: GET /{campaign_id}/adsets (bounded cursor paging), GET /act_{id}?fields=currency, and ONE level=adset Insights read on the ad account filtered to this campaign (bounded cursor paging). Every page is checked as raw bytes before it is decoded (a duplicated key, malformed UTF-8 or an unpaired surrogate escape refuses the read), every ad set must report THIS campaign and the connection's ad account, every Insights row must name this campaign and the account's currency, and an explicit null counter is refused while an absent one is 0. `recorded` marks the ad set this service created. " +
			"Before anything is read the campaign must record which ad account it was created under and that account must be the connection's (409 otherwise); a campaign with no platform campaign id is 409; any platform but Meta is 400. " +
			"**404 when the campaign row does not exist or the project has no Meta connection** — never because of anything Meta answers: Meta's 100/33 on the campaign (\"does not exist, cannot be loaded due to missing permissions, or does not support this operation\") cannot tell a deleted campaign from one this token cannot load, so it is a 503 like every other unverifiable upstream answer — all or nothing, never a partial list.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Attribute("window", String, "Platform-agnostic reporting window; defaults to last_30_days when omitted", metricsWindowEnum)
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(MetaAdSets)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-ad-sets")
			Header("bearer_token:Authorization")
			Param("window")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("list-meta-ads", func() {
		Description("Read the ADS under ONE ad set of a Meta campaign live (decision D7, first step): each ad's name, configured and effective status and creative, with its impressions, clicks, spend and CTR over the window. STRICTLY READ-ONLY — the platform is only read and nothing is persisted; an ad is paused or resumed with toggle-meta-ad-status, and `deliberately_paused` reports that lever's record. " +
			"Before anything is read the campaign must record which ad account it was created under and that account must be the connection's (409 otherwise); a campaign with no platform campaign id is 409; any platform but Meta is 400; `ad_set_id` is validated before any connection work (400). " +
			"Upstream: GET /{ad_set_id}?fields=id,campaign_id,account_id,status, which must report THIS campaign under THAT account (409 otherwise — the ad set does not belong to this campaign), then GET /{ad_set_id}/ads (bounded cursor paging; past the cap `truncated` is true), GET /act_{id}?fields=currency, and ONE level=ad Insights read on the ad account filtered to this ad set (bounded cursor paging, all or nothing). Every page is checked as raw bytes before it is decoded (a duplicated key, malformed UTF-8 or an unpaired surrogate escape refuses the read), every ad must report THIS ad set, THIS campaign and the connection's ad account, every Insights row must name this ad set and campaign and the account's currency, and an explicit null counter is refused while an absent one is 0. " +
			"**404 when the campaign row does not exist or the project has no Meta connection** — never because of anything Meta answers: Meta's 100/33 is a 503 like every other unverifiable upstream answer.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// Interpolated into the Graph path, so the Pattern is the transport's half of the
			// path-injection guard meta.ValidateAdSetID repeats (TestMetaAdsAdSetIDPattern_MatchesPlatformValidator).
			Attribute("ad_set_id", String, "The Meta ad set id: digits, no leading zero, at most 32.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(32)
				Example("120210000000000888")
			})
			Attribute("window", String, "Platform-agnostic reporting window; defaults to last_30_days when omitted", metricsWindowEnum)
			Required("project_id", "brief_id", "campaign_id", "ad_set_id")
		})
		Result(MetaAds)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-ad-sets/{ad_set_id}/ads")
			Header("bearer_token:Authorization")
			Param("window")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-meta-ad-preview", func() {
		Description("Read Meta's preview of ONE existing ad of a Meta campaign in one ad format (#1132). STRICTLY READ-ONLY: only GETs are sent to Meta and nothing is persisted, so there is no feature flag. " +
			"`ad_set_id`, `ad_id` and `format` are validated before any connection work (400). As in list-meta-ads, the campaign must record which ad account it was created under and that account must be the connection's (409 otherwise); a campaign whose stored platform campaign id is missing or not a canonical Meta id is 409; any platform but Meta is 400. An adopted campaign's ads can be previewed. " +
			"Upstream: GET /{ad_id}?fields=id,adset_id,campaign_id,account_id,status, which must report `ad_set_id`, THIS campaign and THAT account (409 otherwise), then GET /{ad_id}/previews?ad_format=…. " +
			"Meta answers with an HTML snippet, which is never returned: it must be exactly one iframe whose src is https on www.facebook.com with no userinfo or port, and only that address and the iframe's size are returned. Any other answer is 503, as is an ad Meta cannot preview in the format. " +
			"`preview_url` may grant access to the preview: the response is sent with Cache-Control no-store and must not be cached, stored or logged. Meta documents the address as valid for 24 hours and visible only to people with a role on the ad account. " +
			"**404 when the campaign row does not exist or the project has no Meta connection**, never because of anything Meta answers.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// Both ids are interpolated into Graph paths, so each Pattern is the transport's half of
			// the path-injection guard meta.ValidateAdSetID / meta.ValidateAdID repeat.
			Attribute("ad_set_id", String, "The Meta ad set id: digits, no leading zero, at most 32.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(32)
				Example("120210000000000888")
			})
			Attribute("ad_id", String, "The Meta ad id: digits, no leading zero, at most 32.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(32)
				Example("120210000000000999")
			})
			Attribute("format", String, "The placement to preview the ad in.", metaAdPreviewFormat)
			Required("project_id", "brief_id", "campaign_id", "ad_set_id", "ad_id", "format")
		})
		Result(MetaAdPreview)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-ad-sets/{ad_set_id}/ads/{ad_id}/preview")
			Header("bearer_token:Authorization")
			Param("format")
			Response(StatusOK, func() { Header("cache_control:Cache-Control") })
			briefErrorResponses()
		})
	})

	Method("preview-meta-ad-draft", func() {
		Description("Read Meta's preview of an ad BEFORE it is created, in one ad format (#1185). NO campaign, ad set, creative or ad is created and nothing is stored in LFX, so there is no If-Match and no ETag. With `image_asset_id` the image is uploaded to the ad account's image library first, as the create does; the same image is stored there once. " +
			"Refused with 400 before anything is read unless the deployment sets META_AD_DRAFT_PREVIEW_ENABLED to exactly \"true\" (off by default: it has not run against a live ad account). " +
			"The ad is built as a create builds its first variant: the same copy limits, the brief's event name, the brief's registration URL with its tracking parameters, and the connection's Page. The brief must be approved (400), as for a create. Videos, carousels, dynamic creative, lead form ads, a separate Stories image, Advantage+ creative and a chosen Instagram account are not covered. " +
			"400 also for copy over the create's limits, a stored image that is missing or is a video, `call_to_action` while META_CALL_TO_ACTION_ENABLED is off or outside the create's list, and a brief without an event name or a usable registration URL. " +
			"Upstream: POST /act_{id}/adimages with an image, sent once, then GET /act_{id}/generatepreviews?ad_format=…&creative=…. Meta answers with an HTML snippet, which is never returned: as in get-meta-ad-preview only the checked iframe address and size are. Any other answer, or a refusal by Meta, is 503 saying no ad was created. " +
			"`preview_url` may grant access to the preview: the response is sent with Cache-Control no-store and must not be cached, stored or logged. " +
			"404 when the brief does not exist or the project has no Meta connection; an unusable connection, or one with no ad account or Page, is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			Attribute("primary_text", String, "The ad's primary text: required, at most 125 characters.", func() {
				MinLength(1)
				MaxLength(125)
				Example("Join the cloud native community in Amsterdam.")
			})
			Attribute("headline", String, "The headline: required, at most 40 characters.", func() {
				MinLength(1)
				MaxLength(40)
				Example("KubeCon + CloudNativeCon Europe")
			})
			Attribute("description", String, "Optional link description, at most 30 characters.", func() { MaxLength(30) })
			Attribute("image_asset_id", String, "Optional image stored for THIS brief (upload-creative-asset). Without it the ad is a link ad, as at create.", func() { Format(FormatUUID) })
			Attribute("call_to_action", String, "Optional button, as metaConfig.callToAction at create. Without it, the create's default, LEARN_MORE.", func() {
				// callToActionTypes of the Meta client (TestMetaAdDraftPreviewRequest_MatchesTheRuntimeButtons).
				Enum("LEARN_MORE", "SIGN_UP", "BUY_TICKETS", "APPLY_NOW", "BOOK_NOW", "SUBSCRIBE", "DOWNLOAD", "WATCH_MORE", "CONTACT_US", "GET_OFFER", "GET_DETAILS", "FIND_OUT_MORE")
				Example("SIGN_UP")
			})
			Attribute("format", String, "The placement to preview the ad in.", metaAdPreviewFormat)
			Required("project_id", "brief_id", "primary_text", "headline", "format")
		})
		Result(MetaAdDraftPreview)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/meta-ad-draft-preview")
			Header("bearer_token:Authorization")
			Response(StatusOK, func() { Header("cache_control:Cache-Control") })
			briefErrorResponses()
		})
	})

	Method("toggle-meta-ad-set-status", func() {
		Description("Pause or resume ONE ad set of a Meta campaign (LFXV2-2665). A MUTATION on a live paid campaign, guarded like toggle-campaign-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held for the call. " +
			"`ad_set_id` is validated before any connection work (400). The campaign must record its ad account and that account must be the connection's (409), and the ad set is then READ (GET /{ad_set_id}?fields=id,campaign_id,account_id,status) and must report THIS campaign under THAT account (409 otherwise) — all before anything is written. ACTIVE is allowed ONLY on the ad set (or, with metaConfig.adSets, an ad set) this service created for the campaign (409 otherwise — a hand-added ad set's targeting was never verified here), and on an ADOPTED campaign, which records none, it is refused exactly as the campaign toggle refuses it; PAUSED is allowed on any of the campaign's ad sets. An ad set Meta reports DELETED or ARCHIVED is 409. " +
			"When the read shows the requested status already, NOTHING is sent and the outcome is ALREADY_IN_STATE. Otherwise ONE POST /{ad_set_id} {status} is sent, never retried: 200 APPLIED when Meta confirms it. " +
			"Failures: a failed pre-write read, a write never sent, or a write Meta definitely refused is 503 saying nothing was changed; a write that was sent and whose outcome is unknown (a throttle, a 5xx, a timeout, a transient or unrecognisable error, an unconfirmed 2xx) is 503 saying the change is UNCONFIRMED — read the ad sets before retrying — and the campaign's write lock is held for a cooldown. No Meta connection is 404; an unusable connection or one with no ad account is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. If the write was APPLIED but the campaign row changed or was deleted concurrently, the answer is 409 stating that the ad set's status WAS changed on Meta. " +
			"A DELIBERATE PAUSE OF THE RECORDED AD SET SURVIVES A CAMPAIGN PAUSE/RESUME: pausing the ad set this service created records the pause on the campaign row, and toggle-campaign-status ACTIVE then activates the campaign and its ads but leaves that ad set PAUSED; only a CONFIRMED resume here (APPLIED or ALREADY_IN_STATE) clears the record. The record is written BEFORE the pause is sent, so a pause whose outcome is UNCONFIRMED normally stays on record (unknown is treated as paused), and it is withdrawn if Meta definitely refused the pause; an UNCONFIRMED resume does not clear it. The record is NOT guaranteed after every 503: when the 503 says the record could not be confirmed, or that the write lock was lost, re-read list-meta-ad-sets and do not assume `deliberately_paused` — after a pause, pause the ad set again if it is false; after a resume, resume it again if it is still true — and re-read the campaign for a fresh ETag before retrying (the ad-set read returns none). list-meta-ad-sets reports it as `deliberately_paused`. Pausing any other ad set — and anything on an ADOPTED campaign, which records no ad set — records nothing, since the campaign cascade never re-activates it. " +
			"When the record is written the campaign row's version is bumped and the returned ETag (200 only) is the new one. An ERROR response carries no ETag, yet some 503 paths can still have bumped the version (a record written before an UNCONFIRMED write, or one withdrawn after a definite refusal), so after any error re-read the campaign for its current ETag before retrying; otherwise the ETag is the row's UNCHANGED version (as when a created_degraded campaign is paused). If recording fails before the write, nothing is sent (503, or 409 if the row changed); if it fails after Meta's definite answer, the 503/409 says what Meta now holds and that the record was not updated. Any platform but Meta is 400.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// Interpolated into the Graph path, so the Pattern is the transport's half of the
			// path-injection guard meta.ValidateAdSetID repeats (TestMetaAdSetIDPattern_MatchesPlatformValidator).
			Attribute("ad_set_id", String, "The Meta ad set id: digits, no leading zero, at most 32.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(32)
				Example("120210000000000888")
			})
			ifMatchAttr()
			Attribute("status", String, "Desired ad-set status, in Meta's vocabulary", func() { Enum("ACTIVE", "PAUSED") })
			Required("project_id", "brief_id", "campaign_id", "ad_set_id", "status")
		})
		Result(MetaAdSetStatusChange)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-ad-sets/{ad_set_id}/status")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("toggle-meta-ad-status", func() {
		Description("Pause or resume ONE ad of one ad set of a Meta campaign (#550). The per-ad sibling of toggle-meta-ad-set-status, with its guards, outcomes and failures: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held for the call. " +
			"Refused with 400 before anything else unless the deployment sets META_AD_PAUSE_ENABLED to exactly \"true\" (off by default until the cascade and the record are verified against a live account). `ad_set_id` and `ad_id` are validated before any connection work (400). The campaign must record its ad account and that account must be the connection's (409), and the ad is then READ (GET /{ad_id}?fields=id,adset_id,campaign_id,account_id,status) and must report `ad_set_id`, THIS campaign and THAT account (409 otherwise) — all before anything is written. ACTIVE is allowed ONLY on an ad of the ad set (or, with metaConfig.adSets, of an ad set) this service created for the campaign (409 otherwise — the campaign resume never activates any other ad), and on an ADOPTED campaign it is refused exactly as the campaign toggle refuses it; PAUSED is allowed on any of the campaign's ads. An ad Meta reports DELETED or ARCHIVED is 409. " +
			"When the read shows the requested status already, NOTHING is sent and the outcome is ALREADY_IN_STATE. Otherwise ONE POST /{ad_id} {status} is sent, never retried: 200 APPLIED when Meta confirms it; a failed pre-write read, a write never sent or one Meta definitely refused is 503 saying nothing was changed; a write whose outcome is unknown is 503 saying the change is UNCONFIRMED — read the ads before retrying — and the campaign's write lock is held for a cooldown. No Meta connection is 404; an unusable connection or one with no ad account is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. " +
			"A DELIBERATE PAUSE OF AN AD OF THE RECORDED AD SET SURVIVES A CAMPAIGN PAUSE/RESUME: it is recorded on the campaign row (before the pause is sent, withdrawn if Meta definitely refused it), toggle-campaign-status ACTIVE then leaves that ad PAUSED, and only a CONFIRMED resume here (APPLIED or ALREADY_IN_STATE) clears the record — exactly the ad-set lever's record rules, including the ETag and re-read advice after any error. list-meta-ads reports it as `deliberately_paused`. Pausing an ad of any other ad set, or anything on an ADOPTED campaign, records nothing, since the campaign cascade never re-activates it. Any platform but Meta is 400.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// Both ids are interpolated into Graph paths, so each Pattern is the transport's half of
			// the path-injection guard meta.ValidateAdSetID / meta.ValidateAdID repeat
			// (TestMetaAdIDPattern_MatchesPlatformValidator).
			Attribute("ad_set_id", String, "The Meta ad set id: digits, no leading zero, at most 32.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(32)
				Example("120210000000000888")
			})
			Attribute("ad_id", String, "The Meta ad id: digits, no leading zero, at most 32.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(32)
				Example("120210000000000999")
			})
			ifMatchAttr()
			Attribute("status", String, "Desired ad status, in Meta's vocabulary", func() { Enum("ACTIVE", "PAUSED") })
			Required("project_id", "brief_id", "campaign_id", "ad_set_id", "ad_id", "status")
		})
		Result(MetaAdStatusChange)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-ad-sets/{ad_set_id}/ads/{ad_id}/status")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("add-meta-ad", func() {
		Description("Add ONE new ad to the ad set this service created for a Meta campaign (#1105), optionally activated and optionally replacing another ad. The creative and the ad are built as the create builds a variant: the same copy limits, the brief's event name and registration URL with the create's UTM parameters (utm_content variant-<n>, n the ads Meta lists in the ad set + 1), and a stored image or MP4 of THIS brief uploaded the create's way. The button, lead form, message app, Instagram identity, Advantage+ creative setting and partner come from the campaign's recorded configuration, so they are not in the request. When that configuration names a partner (#1224), the ad names it too, Meta may hold the ad pending until the partner agrees, and the call needs global_marketing_ops on the project (403 without it, 503 when the role cannot be checked). The new ad has one image for every placement: a separate Stories image (#1167) can only be set at create. " +
			"Refused with 400 before anything else unless the deployment sets META_AD_ADD_ENABLED to exactly \"true\" (off by default: it has not run against a live ad account). A MUTATION on a live paid campaign, guarded like toggle-meta-ad-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held for the call. " +
			"EVERYTHING THAT CAN BE REFUSED IS REFUSED BEFORE THE FIRST WRITE. 400: copy over the create's limits, a stored asset that is missing or of the wrong kind, a video while META_VIDEO_ENABLED is off, or on a lead form campaign while META_LEAD_FORM_MEDIA_ENABLED is off, a video thumbnail while META_VIDEO_THUMBNAIL_ENABLED is off, an ad without a video on a campaign created to optimize for THRUPLAY, an image beside videos or a video beside images on one created to optimize for AD_RECALL_LIFT, an ad with neither on a campaign whose ads open an Instagram chat (metaConfig.messageApp, #1228), a brief that is not approved, or has no event name or usable registration URL. 409: a brief whose approval was withdrawn during the call, an ADOPTED, carousel, boost or dynamic creative campaign, one made with several ad sets (metaConfig.adSets) without `ad_set_id`, an `ad_set_id` this service did not create for the campaign, one whose recorded configuration cannot be used (or needs a feature this deployment has off), a campaign or ad set Meta reports DELETED or ARCHIVED, under another ad account than the connection's, or with another objective than recorded, and an Instant Form that is not ACTIVE or not the connection's Page's. " +
			"The new ad is created PAUSED. `activate` true then sends ONE status ACTIVE on it. LEFT PAUSED IT IS NOT A DELIBERATE PAUSE: a later toggle-campaign-status ACTIVE activates it with the campaign's other ads, unless it is paused through toggle-meta-ad-status. REPLACE: `replaces_ad_id` names an ad of the same ad set to pause once the new one is ACTIVE; it needs `activate` true and META_AD_PAUSE_ENABLED (400 otherwise) and is READ before anything is created (409 when Meta reports it under another ad set, campaign or account, or DELETED or ARCHIVED). After the new ad is confirmed ACTIVE, the old one is paused exactly as toggle-meta-ad-status pauses it, which records the deliberate pause on the row; a failure of that pause is answered with toggle-meta-ad-status's status code (409 for a stale row) and a message that says the new ad WAS added and is ACTIVE. " +
			"Every write is sent once and never retried. Too little time left before the first write, or no memory free for the image or video, is 503 saying nothing was created. After it, a failure on Meta is 503 naming what exists (the uploaded video, the creative, the ad) and saying when an outcome is UNCONFIRMED. A 409 CAN ALSO COME AFTER THE AD EXISTS, when another request modified or deleted the campaign row meanwhile: its message says the new ad WAS added; do not repeat the call. When an outcome is UNCONFIRMED the write lock is held for a cooldown, and Meta Ads Manager must be checked before retrying, because a retry adds another ad. No Meta connection is 404; an unusable connection or one with no ad account or Page is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. Any platform but Meta is 400.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Attribute("primary_text", String, "The ad's primary text: required, at most 125 characters.", func() {
				MinLength(1)
				MaxLength(125)
				Example("Join the cloud native community in Amsterdam.")
			})
			Attribute("headline", String, "The headline: required, at most 40 characters.", func() {
				MinLength(1)
				MaxLength(40)
				Example("KubeCon + CloudNativeCon Europe")
			})
			Attribute("description", String, "Optional link description, at most 30 characters.", func() { MaxLength(30) })
			Attribute("image_asset_id", String, "Optional image stored for THIS brief (upload-creative-asset). With `video_asset_id` it is the video's thumbnail. Without either, the ad is a link ad, as at create; on a campaign whose ads open an Instagram chat one of the two is required (400, #1228).", func() { Format(FormatUUID) })
			Attribute("video_asset_id", String, "Optional MP4 stored for THIS brief. On a lead form campaign it needs META_LEAD_FORM_MEDIA_ENABLED.", func() { Format(FormatUUID) })
			Attribute("activate", Boolean, "Set the new ad ACTIVE once it exists. Default false: it stays PAUSED.", func() { Default(false) })
			Attribute("ad_set_id", String, "Optional ad set the ad goes into (#1163), one this service created for the campaign. Required on a campaign with several ad sets (409 without it); the ads of the others are not touched.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(32)
				Example("120210000000000888")
			})
			// Interpolated into a Graph path, so the Pattern is the transport's half of the
			// path-injection guard meta.ValidateAdID repeats.
			Attribute("replaces_ad_id", String, "Optional id of an ad of the same ad set to pause once the new ad is ACTIVE.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(32)
				Example("120210000000000999")
			})
			Required("project_id", "brief_id", "campaign_id", "primary_text", "headline")
		})
		Result(MetaAdAdd)
		commonBriefErrors()
		Error("Forbidden", ForbiddenError, "The caller lacks the role a partner campaign requires")
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-ads")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("Forbidden", StatusForbidden)
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	metaRuleMethods()
	metaLeadMethods()

	Method("list-reddit-campaign-entities", func() {
		Description("List the ad groups and ads this service RECORDED for a Reddit campaign when it created it (cs#911) — exactly the entities toggle-reddit-ad-group-status and toggle-reddit-ad-status accept — each with its live configured_status and whether the campaign row holds a deliberate pause of it. STRICTLY READ-ONLY: Reddit is only read and nothing is written. " +
			"Refused with 400 before anything else unless the deployment sets REDDIT_ENTITY_STATUS_ENABLED to exactly \"true\", the levers' flag. Any platform but Reddit is 400. A campaign with no platform campaign id, or whose stored Reddit campaign id is not valid, is 409. " +
			"A campaign that records none — an ADOPTED campaign — is 200 with an empty `entities` and a `reason`, and Reddit is not contacted. Otherwise the campaign must not be recorded as created under another ad account than the connection's (409), and each entity is read with the top-level GET /ad_groups/{id} or /ads/{id}, at most 24 (`truncated` reports a malformed row recording more). " +
			"One entity never fails the read (only a connection whose stored ad account id cannot address a Reddit request refuses the whole list: 409 for a project connection, 500 for the LF system connection): one Reddit cannot answer for is listed with `read_state` unknown and a `reason`, and one Reddit reports under another ad account, another campaign or (for an ad) another ad group than the row records is listed with `read_state` conflict and nothing Reddit reported about it. " +
			"The ETag header is the campaign row's version that `deliberately_paused` was read from: pass it as If-Match to the levers. No Reddit connection is 404; an unusable connection or one with no ad account is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. **404 also when the campaign row does not exist.**")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(RedditCampaignEntities)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/reddit-entities")
			Header("bearer_token:Authorization")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
		})
	})

	Method("toggle-reddit-ad-group-status", func() {
		Description("Pause or resume ONE ad group of a Reddit campaign (cs#900), the Reddit counterpart of toggle-meta-ad-set-status. " +
			"Refused with 400 before anything else unless the deployment sets REDDIT_ENTITY_STATUS_ENABLED to exactly \"true\" (off by default until a live pause and resume are verified). A MUTATION on a live paid campaign, guarded like toggle-campaign-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held for the call. " +
			"The campaign must be in a toggleable state (409 while it is still provisioning or needs reconciliation; a 'created_degraded' campaign may still be PAUSED here, never ACTIVATED), must have a platform campaign id (409 when it has none yet), and its stored Reddit campaign id must be valid (409 otherwise). The id must be one this service RECORDED for the campaign when it created it (the ad groups and ads toggle-campaign-status cascades over); any other id, and anything on an ADOPTED campaign (which records none), is 409 with nothing sent. A campaign recorded as created under another ad account than the connection's is 409. The entity is then READ (GET /ad_groups/{id}, the top-level single-entity form) and must be reported under the connection's ad account and THIS campaign (409 otherwise); an entity Reddit reports ARCHIVED or DELETED is 409 — all before anything is written. " +
			"EXPECTED_STATUS (#910, optional): when the body carries expected_status, the configured_status that same read reports must equal it exactly, else the call is 409 (the status changed after the caller's read; re-read list-reddit-campaign-entities) — checked before the deliberate-pause record is written and before anything is sent, so the record and the ETag are untouched and nothing changes on Reddit. It lets a call meant only to set the record (PAUSED on an entity read as PAUSED) or clear it (ACTIVE on an entity read as ACTIVE) refuse instead of becoming a real Reddit write. A read that fails, or reports ARCHIVED, DELETED or an unrecognised status, keeps its answer above whatever expected_status says. Omitted, nothing changes. " +
			"When the read shows the requested configured_status already, NOTHING is sent and the outcome is ALREADY_IN_STATE. Otherwise ONE PATCH /ad_groups/{id} {configured_status} is sent: 200 APPLIED when Reddit confirms it; a failed pre-write read or a write Reddit definitely refused is 503 saying nothing was changed; a write whose outcome is unknown (a transport failure, a 5xx, an exhausted throttle) is 503 saying the change is UNCONFIRMED — read before retrying — and the campaign's write lock is held for a cooldown. No Reddit connection is 404; an unusable connection (including a stored ad account id that cannot address a Reddit request) or one with no ad account is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. If the write was APPLIED but the campaign row changed or was deleted concurrently, the answer is 409 stating that the status WAS changed on Reddit. " +
			"A DELIBERATE PAUSE SURVIVES A CAMPAIGN PAUSE/RESUME: a pause is recorded on the campaign row BEFORE it is sent (if recording it fails because the campaign row was modified or deleted by another request, the answer is 409 and NOTHING is sent to Reddit — read the campaign for a fresh ETag before retrying; any other DEFINITE recording failure is 503, also with nothing sent; when the record write's own outcome is unknown, the pause is still sent (pausing never spends) and the record is settled after Reddit answers, so a 503 on that path can follow a change Reddit applied — read the entity before retrying; withdrawn if Reddit definitely refused it; kept after an UNCONFIRMED outcome, which is treated as paused), toggle-campaign-status ACTIVE then leaves the ad group (its ads and the campaign are still activated) PAUSED while activating the rest, and only a CONFIRMED resume here (APPLIED or ALREADY_IN_STATE) clears the record — the Meta ad-set lever's record rules. After any 503 or 409 do not assume the record: read list-reddit-campaign-entities (its `deliberately_paused` and its ETag; an ERROR response here carries no ETag, yet some 503 paths can have bumped the version), or re-read the campaign for a fresh ETag and repeat this call — its 200 reports `deliberately_paused`, and a call that finds the entity already in the requested state sends nothing to Reddit while still setting (pause) or clearing (resume) the record. The 200 reports the record as `deliberately_paused`. Any platform but Reddit is 400.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// Interpolated into the Reddit path, so the Pattern is the transport's half of the
			// path-injection guard reddit.ValidateEntityID repeats (TestRedditEntityIDPattern_MatchesPlatformValidator).
			Attribute("ad_group_id", String, "The Reddit ad group id: letters, digits and underscores, at most 64.", func() {
				Pattern(`^[A-Za-z0-9_]+$`)
				MaxLength(64)
				Example("2054937812345678901")
			})
			ifMatchAttr()
			Attribute("status", String, "Desired configured_status, in Reddit's vocabulary", func() { Enum("ACTIVE", "PAUSED") })
			Attribute("expected_status", String, "Optional precondition (#910): the configured_status the caller last read for this entity (list-reddit-campaign-entities). When sent, the pre-write read must report exactly this value, or the call is 409 with NOTHING sent to Reddit and the deliberate-pause record untouched (no ETag bump). Omitted, the call is unchanged.", func() { Enum("ACTIVE", "PAUSED") })
			Required("project_id", "brief_id", "campaign_id", "ad_group_id", "status")
		})
		Result(RedditEntityStatusChange)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/reddit-ad-groups/{ad_group_id}/status")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("toggle-reddit-ad-status", func() {
		Description("Pause or resume ONE ad of a Reddit campaign (cs#900), the Reddit counterpart of toggle-meta-ad-status. " +
			"Refused with 400 before anything else unless the deployment sets REDDIT_ENTITY_STATUS_ENABLED to exactly \"true\" (off by default until a live pause and resume are verified). A MUTATION on a live paid campaign, guarded like toggle-campaign-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held for the call. " +
			"The campaign must be in a toggleable state (409 while it is still provisioning or needs reconciliation; a 'created_degraded' campaign may still be PAUSED here, never ACTIVATED), must have a platform campaign id (409 when it has none yet), and its stored Reddit campaign id must be valid (409 otherwise). The id must be one this service RECORDED for the campaign when it created it (the ad groups and ads toggle-campaign-status cascades over); any other id, and anything on an ADOPTED campaign (which records none), is 409 with nothing sent. A campaign recorded as created under another ad account than the connection's is 409. The entity is then READ (GET /ads/{id}, the top-level single-entity form) and must be reported under the connection's ad account and THIS campaign, under the ad group the campaign records it in (409 otherwise); an entity Reddit reports ARCHIVED or DELETED is 409 — all before anything is written. " +
			"EXPECTED_STATUS (#910, optional): when the body carries expected_status, the configured_status that same read reports must equal it exactly, else the call is 409 (the status changed after the caller's read; re-read list-reddit-campaign-entities) — checked before the deliberate-pause record is written and before anything is sent, so the record and the ETag are untouched and nothing changes on Reddit. It lets a call meant only to set the record (PAUSED on an entity read as PAUSED) or clear it (ACTIVE on an entity read as ACTIVE) refuse instead of becoming a real Reddit write. A read that fails, or reports ARCHIVED, DELETED or an unrecognised status, keeps its answer above whatever expected_status says. Omitted, nothing changes. " +
			"When the read shows the requested configured_status already, NOTHING is sent and the outcome is ALREADY_IN_STATE. Otherwise ONE PATCH /ads/{id} {configured_status} is sent: 200 APPLIED when Reddit confirms it; a failed pre-write read or a write Reddit definitely refused is 503 saying nothing was changed; a write whose outcome is unknown (a transport failure, a 5xx, an exhausted throttle) is 503 saying the change is UNCONFIRMED — read before retrying — and the campaign's write lock is held for a cooldown. No Reddit connection is 404; an unusable connection (including a stored ad account id that cannot address a Reddit request) or one with no ad account is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. If the write was APPLIED but the campaign row changed or was deleted concurrently, the answer is 409 stating that the status WAS changed on Reddit. " +
			"A DELIBERATE PAUSE SURVIVES A CAMPAIGN PAUSE/RESUME: a pause is recorded on the campaign row BEFORE it is sent (if recording it fails because the campaign row was modified or deleted by another request, the answer is 409 and NOTHING is sent to Reddit — read the campaign for a fresh ETag before retrying; any other DEFINITE recording failure is 503, also with nothing sent; when the record write's own outcome is unknown, the pause is still sent (pausing never spends) and the record is settled after Reddit answers, so a 503 on that path can follow a change Reddit applied — read the entity before retrying; withdrawn if Reddit definitely refused it; kept after an UNCONFIRMED outcome, which is treated as paused), toggle-campaign-status ACTIVE then leaves the ad (its siblings, its ad group and the campaign are still activated) PAUSED while activating the rest, and only a CONFIRMED resume here (APPLIED or ALREADY_IN_STATE) clears the record — the Meta ad-set lever's record rules. After any 503 or 409 do not assume the record: read list-reddit-campaign-entities (its `deliberately_paused` and its ETag; an ERROR response here carries no ETag, yet some 503 paths can have bumped the version), or re-read the campaign for a fresh ETag and repeat this call — its 200 reports `deliberately_paused`, and a call that finds the entity already in the requested state sends nothing to Reddit while still setting (pause) or clearing (resume) the record. The 200 reports the record as `deliberately_paused`. Any platform but Reddit is 400.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// Interpolated into the Reddit path, so the Pattern is the transport's half of the
			// path-injection guard reddit.ValidateEntityID repeats (TestRedditEntityIDPattern_MatchesPlatformValidator).
			Attribute("ad_id", String, "The Reddit ad id: letters, digits and underscores, at most 64.", func() {
				Pattern(`^[A-Za-z0-9_]+$`)
				MaxLength(64)
				Example("2054937812345678999")
			})
			ifMatchAttr()
			Attribute("status", String, "Desired configured_status, in Reddit's vocabulary", func() { Enum("ACTIVE", "PAUSED") })
			Attribute("expected_status", String, "Optional precondition (#910): the configured_status the caller last read for this entity (list-reddit-campaign-entities). When sent, the pre-write read must report exactly this value, or the call is 409 with NOTHING sent to Reddit and the deliberate-pause record untouched (no ETag bump). Omitted, the call is unchanged.", func() { Enum("ACTIVE", "PAUSED") })
			Required("project_id", "brief_id", "campaign_id", "ad_id", "status")
		})
		Result(RedditEntityStatusChange)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/reddit-ads/{ad_id}/status")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("toggle-linkedin-creative-status", func() {
		Description("Pause or resume ONE creative of a LinkedIn campaign (cs#982), the LinkedIn counterpart of toggle-reddit-ad-status. " +
			"Refused with 400 before anything else unless the deployment sets LINKEDIN_ADS_CREATIVE_STATUS_ENABLED to exactly \"true\" (off by default until a live pause and resume are verified). A MUTATION on a live paid campaign, guarded like toggle-campaign-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held for the call. " +
			"The campaign must be in a toggleable state (409 while it is still provisioning or needs reconciliation; a 'created_degraded' campaign may still be PAUSED here, never ACTIVATED), must have a platform campaign id (409 when it has none yet), and its stored LinkedIn campaign id must be valid (409 otherwise). An ADOPTED campaign is 409: its creatives are changed in Campaign Manager. A campaign recorded as created under another ad account than the connection's is 409. The creative is then READ (GET /adAccounts/{account}/creatives/{urn}) and must be reported under THIS campaign and, when LinkedIn names one, the connection's ad account (409 otherwise); a creative LinkedIn reports ARCHIVED, CANCELED, PENDING_DELETION or REMOVED is 409 — all before anything is written. " +
			"When the read shows the requested intendedStatus already, NOTHING is sent and the outcome is ALREADY_IN_STATE. Otherwise ONE PARTIAL_UPDATE {intendedStatus} is sent, never retried: 200 APPLIED when LinkedIn confirms it; LinkedIn refuses to pause a creative it is still reviewing, and that refusal is 409 saying so (wait for the review, or pause the campaign); a failed pre-write read or any other write LinkedIn definitely refused is 503 saying nothing was changed; a write whose outcome is unknown (a transport failure, a 5xx, a throttle) is 503 saying the change is UNCONFIRMED and the campaign's write lock is held for a cooldown. No LinkedIn connection is 404; an unusable connection or one with no ad account is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. If the write was APPLIED but the campaign row changed or was deleted concurrently, the answer is 409 stating that the status WAS changed on LinkedIn. " +
			"A DELIBERATE PAUSE SURVIVES A CAMPAIGN PAUSE/RESUME: a pause is recorded on the campaign row BEFORE it is sent (withdrawn if LinkedIn definitely refused it; kept after an UNCONFIRMED outcome, which is treated as paused), toggle-campaign-status ACTIVE then leaves the creative PAUSED while activating the others and the campaign, and only a CONFIRMED resume here (APPLIED or ALREADY_IN_STATE) clears the record — the Reddit and Meta levers' record rules. After any 503 or 409 do not assume the record: re-read the campaign for a fresh ETag and repeat this call — its 200 reports `deliberately_paused`, and a call that finds the creative already in the requested state sends nothing to LinkedIn while still setting (pause) or clearing (resume) the record. Any platform but LinkedIn is 400.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// Interpolated into the LinkedIn path, so the Pattern is the transport's half of the
			// path-injection guard linkedin.ValidateCreativeID repeats (TestLinkedInCreativeIDPattern_MatchesPlatformValidator).
			Attribute("creative_id", String, "The LinkedIn creative id: digits, no leading zero, at most 19.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(19)
				Example("412345678")
			})
			ifMatchAttr()
			Attribute("status", String, "Desired intendedStatus, in LinkedIn's vocabulary", func() { Enum("ACTIVE", "PAUSED") })
			Required("project_id", "brief_id", "campaign_id", "creative_id", "status")
		})
		Result(LinkedInCreativeStatusChange)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/linkedin-creatives/{creative_id}/status")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("add-linkedin-creative", func() {
		Description("Add ONE new creative to a LinkedIn campaign this service created (cs#1035, LinkedIn brief item LC2). LinkedIn cannot change an existing creative's content (only its status, name and lead form button), so new copy or a new image is a NEW creative: a dark post and a DRAFT creative built exactly as the create builds a variant (the same text normalisation, headline, intro text, description, call-to-action and name rules, the brief's registration URL with the create's UTM parameters, utm_content variant-<n> with n the campaign's creative count + 1, and a stored image or MP4 of THIS brief uploaded the create's way). " +
			"Refused with 400 before anything else unless the deployment sets LINKEDIN_ADS_CREATIVE_ADD_ENABLED to exactly \"true\" (off by default until a paused probe confirms it). A MUTATION on a live paid campaign, guarded like toggle-linkedin-creative-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held for the call. " +
			"THE NEW CREATIVE MUST MATCH THE CAMPAIGN'S FORMAT, decided before anything is created: the campaign's recorded create must be a single image / article one (or a video one, whose new creative must be a video; 409 while LINKEDIN_ADS_VIDEO_ENABLED is off); text ad, carousel, document and boost campaigns are 409. The campaign is then READ: one LinkedIn reports ARCHIVED, COMPLETED or terminal, as another type than Sponsored Content, or with a format or objective that does not match its record is 409. A lead generation campaign's creative gets the Lead Gen Form button its create recorded (call_to_action is then 400; 409 while LINKEDIN_ADS_LEAD_GEN_ENABLED is off). ADOPTED campaigns are 409. A campaign under another ad account than the connection's is 409. " +
			"`activate` true sends ONE intendedStatus ACTIVE on the new creative after it is created. REPLACE: `replaces_creative_id` names a creative of this campaign to pause once the new one is ACTIVE; it needs `activate` true and LINKEDIN_ADS_CREATIVE_STATUS_ENABLED (400 otherwise), and is READ before anything is created (409 when LinkedIn reports it under another campaign, or archived, cancelled or removed). After the new creative is confirmed ACTIVE, the old one is paused exactly as toggle-linkedin-creative-status pauses it, which records the deliberate pause on the row; a failure of that pause is answered with toggle-linkedin-creative-status's status code and a message that says the new creative WAS added and is ACTIVE. So the campaign is never left with no active creative; note LinkedIn reviews the new creative before it serves. " +
			"Every write is sent once and never retried. An image or video LinkedIn is still processing too close to the request's deadline is 503 saying nothing was created (no write is started without time to finish it). A dark post LinkedIn definitely refused is 503 saying nothing was created. A dark post or creative whose outcome is unknown is 503 saying it may exist (no idempotency lookup: check Campaign Manager before retrying) and the write lock is held for a cooldown; a creative LinkedIn refused after its dark post exists is 503 naming the post; an ACTIVE write that failed is 503 naming the new DRAFT creative (UNCONFIRMED when it may have applied). No LinkedIn connection is 404; an unusable connection or one with no ad account or org is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. Any platform but LinkedIn is 400.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Attribute("intro_text", String, "The post commentary: required, cut to 600 characters after normalisation, as at create.", func() {
				MinLength(1)
				MaxLength(3000)
				Example("Join the cloud native community in Amsterdam.")
			})
			Attribute("headline", String, "The headline: required, cut to 200 characters after normalisation, as at create.", func() {
				MinLength(1)
				MaxLength(1000)
				Example("KubeCon + CloudNativeCon Europe: register now")
			})
			Attribute("description", String, "Optional article description (not on a video), cut to 300 characters.", func() { MaxLength(1000) })
			Attribute("call_to_action", String, "Optional call-to-action label, one of the create's. Not on a lead generation campaign.", func() {
				Enum("APPLY", "DOWNLOAD", "VIEW_QUOTE", "LEARN_MORE", "SIGN_UP", "SUBSCRIBE", "REGISTER", "JOIN", "ATTEND", "REQUEST_DEMO", "SEE_MORE", "BUY_NOW", "SHOP_NOW")
				Example("REGISTER")
			})
			Attribute("name", String, "Optional creative name; default \"<event> | variant-<n>\".", func() { MaxLength(1000) })
			Attribute("image_asset_id", String, "Optional image stored for THIS brief (upload-creative-asset), uploaded as the article thumbnail. Not on a video campaign.", func() { Format(FormatUUID) })
			Attribute("video_asset_id", String, "The MP4 stored for THIS brief: required on a video campaign, refused on any other.", func() { Format(FormatUUID) })
			Attribute("thumbnail_asset_id", String, "Optional PNG or JPEG stored for THIS brief, uploaded as the new video's custom thumbnail (#1059), checked as variants[].thumbnailAssetId is at create: only with video_asset_id, not the video itself, and refused with a 400 before anything is created while LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED is off. Absent, LinkedIn picks the thumbnail.", func() { Format(FormatUUID) })
			Attribute("captions_asset_id", String, "Optional SRT caption file stored for THIS brief (content_type application/x-subrip), uploaded as the new video's English captions (#1068), checked as variants[].captionsAssetId is at create: only with video_asset_id, and refused with a 400 before anything is created while LINKEDIN_ADS_VIDEO_CAPTIONS_ENABLED is off. Absent, the video has no captions.", func() { Format(FormatUUID) })
			Attribute("activate", Boolean, "Send intendedStatus ACTIVE on the new creative once it exists. Default false: it stays DRAFT (a later campaign resume activates it).", func() { Default(false) })
			// Interpolated into a LinkedIn path, so the Pattern is the transport's half of the
			// path-injection guard linkedin.ValidateCreativeID repeats.
			Attribute("replaces_creative_id", String, "Optional LinkedIn creative id of this campaign to pause once the new creative is ACTIVE.", func() {
				Pattern(`^[1-9][0-9]*$`)
				MaxLength(19)
				Example("412345678")
			})
			Required("project_id", "brief_id", "campaign_id", "intro_text", "headline")
		})
		Result(LinkedInCreativeAdd)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/linkedin-creatives")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("archive-linkedin-campaign", func() {
		Description("Archive ONE LinkedIn campaign this service created (cs#1040, LinkedIn brief item LC4): set its LinkedIn status to ARCHIVED, which LinkedIn documents as reversible (preferred over deleting; delete-campaign never touches LinkedIn). " +
			"Refused with 400 before anything else unless the deployment sets LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED to exactly \"true\" (off by default until a paused probe confirms it). A MUTATION guarded like toggle-campaign-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held for the call. " +
			"The campaign must be in a toggleable state (409 while it is still provisioning or needs reconciliation) and have a valid platform campaign id (409 otherwise). An ADOPTED campaign is 409 (archive it in Campaign Manager), as is one recorded under another ad account than the connection's. The campaign is then READ: one LinkedIn reports ACTIVE is 409 — pause it first with toggle-campaign-status, then archive it; CANCELED, PENDING_DELETION, REMOVED or no status is 409; ARCHIVED already sends NOTHING (ALREADY_IN_STATE). Otherwise (PAUSED, DRAFT, COMPLETED) ONE PARTIAL_UPDATE {status: ARCHIVED} is sent, never retried: 200 APPLIED when LinkedIn confirms it; a definite refusal is 409; a failed read is 503 saying nothing was changed; an unknown outcome is 503 UNCONFIRMED and the write lock is held for a cooldown. " +
			"Once LinkedIn's read has decided to archive, the campaign row's result records linkedInArchivedAt BEFORE LinkedIn is written (the ETag changes; the row's status is unchanged): if that row write fails nothing is sent (409 when the row was modified meanwhile, 503 otherwise). A refusal the read decides (ACTIVE, terminal, adopted, another account) never touches the row, so the caller's ETag stays valid. The record stays when the archive applied or its outcome is unknown, and is withdrawn when LinkedIn definitely refused the write (that refusal, like any other error, may have changed the ETag: re-read the campaign before retrying). Every success re-checks the row at the version the call left it (409 when it was modified meanwhile). While it stands, toggle-campaign-status reads LinkedIn first: ACTIVE is 409 unless LinkedIn reports a status other than ARCHIVED (resuming would un-archive it: un-archive it in Campaign Manager first), and PAUSED on a campaign LinkedIn reports ARCHIVED sends nothing. No LinkedIn connection is 404; an unusable connection or one with no ad account is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. Any platform but LinkedIn is 400.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(LinkedInCampaignArchive)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/linkedin-archive")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("change-reddit-ad-creative", func() {
		Description("Change the creative of ONE ad of a Reddit campaign (cs#945): author a NEW promoted post the way the create authors an image post (always an IMAGE post, with this headline, call to action and image, from a stored image asset of this brief or an image URL; comments are off and no display URL is sent, whatever the original create set) and point the ad at it with ONE PATCH /ads/{id} {post_id} — plus click_url when `click_url` is supplied. The ad's previous post is not deleted, and other ads may still use it: a split create points the ads of every ad group at the same post. " +
			"Refused with 400 before anything else unless the deployment sets REDDIT_AD_CREATIVE_UPDATE_ENABLED to exactly \"true\" (off by default until a live change is verified on a paused test campaign). A MUTATION on a live paid campaign, guarded like toggle-reddit-ad-status: If-Match carries the campaign row's ETag (428 when missing, 412 when stale) and the campaign's write lock is held for the call. " +
			"EVERY INPUT IS VALIDATED BEFORE ANY REQUEST, with the create path's rules (400, nothing sent): `headline` is required, at most 300 characters; `call_to_action` is one of Reddit's labels (default Learn More); exactly one of `image_url` (a public absolute http(s) URL with no embedded credentials) or `image_asset_id` (an image stored for THIS brief through upload-creative-asset, which needs the stored-asset path enabled); `click_url`, when given, is an absolute http(s) URL with a well-formed query and no embedded credentials, sent as given (no UTM parameters are added). " +
			"The campaign must be in a toggleable state or 'created_degraded' (409 otherwise), must have a platform campaign id (409 when it has none yet), and its stored Reddit campaign id must be valid (409 otherwise). The ad must be one this service RECORDED for the campaign when it created it (the ads toggle-reddit-ad-status accepts); any other id, and anything on an ADOPTED campaign (which records none), is 409 with nothing sent. A campaign recorded as created under another ad account than the connection's is 409. The ad is then READ (GET /ads/{id}) and must be reported under the connection's ad account, THIS campaign and the ad group the campaign records it in (409 otherwise); an ad Reddit reports ARCHIVED or DELETED is 409. Without `click_url` the new post points at the ad's current click URL, and an ad that reports none usable is 400 — all before anything is written. " +
			"Then the post is authored and the ad PATCHed: 200 when Reddit confirms the PATCH. A post Reddit definitely refused is 503 saying nothing was changed. A post whose creation is unconfirmed is 503 saying a post MAY exist and the ad was not changed. A PATCH Reddit refused after the post was authored is 503 naming the new post, which exists attached to no ad, and saying the ad STILL SHOWS its old post; a PATCH whose outcome is unknown is 503 naming the new post and saying the ad may show either — read the ad in Reddit Ads Manager before retrying — and the campaign's write lock is held for a cooldown. A retry after any of these authors another post. " +
			"When the campaign row records the ad's post (`variantAds` of a one-ad-per-variant create), that record is updated to the new post and the ETag changes; if that write fails the answer is 409 (row changed or deleted concurrently) or 503, both stating that the creative WAS changed on Reddit; when the database did not confirm the write, the 503 says the record and the ETag may or may not have changed, so read the campaign for a fresh ETag before changing it again. No Reddit connection is 404; an unusable connection or one with no ad account is 409; a problem with the LF system connection, stored-credential decryption or this service itself is 500. Any platform but Reddit is 400.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			// Interpolated into the Reddit path, so the Pattern is the transport's half of the
			// path-injection guard reddit.ValidateEntityID repeats (TestRedditEntityIDPattern_MatchesPlatformValidator).
			Attribute("ad_id", String, "The Reddit ad id: letters, digits and underscores, at most 64.", func() {
				Pattern(`^[A-Za-z0-9_]+$`)
				MaxLength(64)
				Example("2054937812345678999")
			})
			ifMatchAttr()
			// The bounds mirror reddit.ValidateAdCreative (maxRedditHeadlineRunes); Goa counts runes, and
			// trimming stays a runtime rule.
			Attribute("headline", String, "The new promoted post's headline: required, at most 300 characters.", func() {
				MinLength(1)
				MaxLength(300)
				Example("KubeCon + CloudNativeCon Europe: register now")
			})
			Attribute("call_to_action", String, "The post's call-to-action button label, one of Reddit's labels (case-insensitive, e.g. \"Learn More\", \"Sign Up\", \"Buy Tickets\"). Default Learn More.", func() { Example("Sign Up") })
			Attribute("image_url", String, "The post's image as a public absolute http(s) URL Reddit fetches and re-hosts. Supply exactly one of image_url or image_asset_id.", func() {
				MaxLength(2048)
				Example("https://events.example.org/banner.png")
			})
			Attribute("image_asset_id", String, "The post's image as a creative asset stored for THIS brief (upload-creative-asset): a PNG or JPEG, served to Reddit at a short-lived signed URL. Supply exactly one of image_url or image_asset_id.", func() {
				Format(FormatUUID)
				Example("0b7f6a7e-2c43-4a8e-9a3e-5c1d7f9b2e11")
			})
			Attribute("click_url", String, "Optional new destination: the new post's destination URL AND the ad's new click URL, sent as given. Omit to keep the ad's current click URL.", func() {
				MaxLength(2048)
				Example("https://events.example.org/register?utm_source=reddit")
			})
			// A WHOLE-PAYLOAD example, because the attribute examples above combine into a body carrying
			// BOTH image_url and image_asset_id, which ValidateAdCreative refuses (exactly one image source).
			Example(map[string]any{
				"project_id":     "cncf",
				"brief_id":       "6f1c2b9e-8d4a-4f3b-9c2e-1a7d5e0b3c41",
				"campaign_id":    "9d2e4f6a-1b3c-4d5e-8f7a-0b1c2d3e4f5a",
				"ad_id":          "2054937812345678999",
				"if_match":       "3",
				"headline":       "KubeCon + CloudNativeCon Europe: register now",
				"call_to_action": "Learn More",
				"image_asset_id": "0b7f6a7e-2c43-4a8e-9a3e-5c1d7f9b2e11",
			})
			Required("project_id", "brief_id", "campaign_id", "ad_id", "headline")
		})
		Result(RedditAdCreativeChange)
		commonBriefErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/reddit-ads/{ad_id}/creative")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusOK, func() { Header("etag:ETag") })
			briefErrorResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("delete-campaign", func() {
		Description("Delete a campaign (soft delete, requires If-Match). LOCAL ONLY: this removes the campaign from this service and frees its (brief, platform) slot so the brief can be re-dispatched to that platform. It does NOT delete, pause, or otherwise modify the campaign on the ad platform — a campaign already created upstream keeps running and spending until it is stopped there. Use the status-toggle endpoint to pause it first. A campaign that is mid-dispatch returns 409.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		commonBriefErrors()
		indexWaitErrors()
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			DELETE("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusNoContent)
			briefErrorResponses()
			indexWaitResponses()
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("abandon-campaign", func() {
		Description("Abandon a campaign whose create was left UNRESOLVED (#774), so its slot can be created again. delete-campaign refuses such a row (409) because its status is a reconciliation marker ('pending', 'group_created' or 'unconfirmed'); this accepts ONLY such a row, and only once the job that claimed it has finished, so no create still owns it. A settled campaign, one whose job is still queued or running, or one with no claiming job recorded (nothing proves its create ended), is refused with 409. global_marketing_ops only: the shared ad accounts hold every foundation's campaigns, so giving one up is an operations decision (403 otherwise, 503 when the role cannot be checked). Soft delete with If-Match, exactly as delete-campaign: the row keeps platform_campaign_id and result, so the upstream object stays traceable. LOCAL ONLY: nothing is changed on the ad platform, so whatever the failed create left there (a paused campaign with no ad, a campaign group) stays until someone removes it there. The next create on the slot then follows the usual rules: a versioned slot numbers past every version it has used, and new_version builds on the latest live campaign.")
		Payload(func() {
			bearerToken()
			xSyncAttr()
			projectIDAttr()
			briefIDAttr()
			campaignIDAttr()
			ifMatchAttr()
			Required("project_id", "brief_id", "campaign_id")
		})
		commonBriefErrors()
		indexWaitErrors()
		Error("Forbidden", ForbiddenError, "The caller lacks global_marketing_ops")
		Error("PreconditionFailed", PreconditionFailedError, "ETag mismatch")
		Error("PreconditionRequired", PreconditionRequiredError, "If-Match header required")
		HTTP(func() {
			POST("/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/abandon")
			Header("bearer_token:Authorization")
			Header("if_match:If-Match")
			Response(StatusNoContent)
			briefErrorResponses()
			indexWaitResponses()
			Response("Forbidden", StatusForbidden)
			Response("PreconditionFailed", StatusPreconditionFailed)
			Response("PreconditionRequired", StatusPreconditionRequired)
		})
	})

	Method("get-job", func() {
		Description("Poll campaign-creation job status.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("job_id", String, "Job UUID", func() { Format(FormatUUID) })
			Required("project_id", "job_id")
		})
		Result(JobPollResponse)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/jobs/{job_id}")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	// The email-creation wizard's methods. They belong to THIS service (they are
	// always scoped to a project + brief) but their DSL lives in brief_wizard.go:
	// Goa rejects a second Service block with the same name, so a separate file
	// cannot re-open this one and a helper call is the only way to keep the wizard's
	// surface physically separate from the frozen LFXV2-1940 method set above.
	wizardMethods()

	// The natural-language email configuration's methods (get, resolve, validate, approve and stage).
	// Same reason as wizardMethods: one Service block per name, so a helper call.
	emailConfigMethods()

	// The per-creative performance read (#917). Same reason: a helper call keeps its contract in
	// its own file.
	creativePerformanceMethod()

	// The search terms read (#935). Same reason.
	searchTermsMethod()

	// The per-conversion-rule read (#938). Same reason.
	conversionPerformanceMethod()
	dailyPerformanceMethod()

	// The Google Ads bid strategy read and change (G27, #954). Same reason.
	googleBidStrategyMethods()
	googleAdStatusMethods()
	googleAdGroupStatusMethods()
	googleAdGroupAddMethods()
	googleLocationsMethods()
	googleCampaignAssetsMethods()
	googleSearchThemesMethods()
	googleAdSchedulesMethods()
	googleAdTextMethods()

	// The Google conversions-by-action read (#952). Same reason.
	conversionsByActionMethod()
	// The Google results by channel read (#1026). Same reason.
	resultsByChannelMethod()
	// The Google results per asset read (#1034). Same reason.
	assetResultsMethod()
	// The Google placements read (#1028). Same reason.
	placementsMethod()
	// The Google recommendations read (#1098). Same reason.
	recommendationsMethod()
	// The Google recommendation apply or dismiss (#1098 part 2). Same reason.
	changeGoogleRecommendationMethod()

	// The Google negative keyword edits (G29, #955). Same reason.
	googleNegativesMethods()
})

// ─── shared DSL helpers for briefs ───

func briefIDAttr() {
	Attribute("brief_id", String, "Brief UUID", func() { Format(FormatUUID) })
}

func campaignIDAttr() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Format(FormatUUID) })
}

// creativeAssetIDAttr is the path segment identifying one stored creative asset.
//
// `Format(FormatUUID)` is load-bearing rather than documentation: the repository's
// creative-asset queries bind the id straight into a `::uuid` comparison and the port
// documents validation as the caller's obligation, so the transport layer rejecting a
// malformed id is what keeps a typo out of the database as a 400 instead of a 500.
func creativeAssetIDAttr() {
	Attribute("asset_id", String, "Creative asset UUID", func() { Format(FormatUUID) })
}

// metricsWindowEnum applies the platform-agnostic reporting-window vocabulary
// (model.MetricsWindow's seven values) to the current attribute. Shared between
// get-campaign-metrics' request parameter and CampaignMetrics' result attribute so
// the two stay in lockstep — a window value the request accepts but the result type
// can't represent (or vice versa) would silently diverge otherwise.
func metricsWindowEnum() {
	Enum("today", "yesterday", "last_7_days", "last_14_days", "last_30_days", "this_month", "last_month")
}

// settingsComparisonEnum is the per-field verdict vocabulary for a settings readback,
// applied to CampaignSettingsField's `comparison` attribute (model.SettingsComparison).
//
// `unknown` is a first-class value rather than an absence, and keeping it separate from
// `match` is the point of the whole capability: a field that could not be read on one side
// has NOT been shown to agree, and reporting it as a match would be a fabricated
// "they match" — agreement asserted from an observation nobody made.
func settingsComparisonEnum() {
	Enum("match", "diverged", "unknown")
}

// briefMetricsRowStatusEnum is the per-row outcome vocabulary for a brief-wide metrics read.
//
// The values are DERIVED from the failure modes GetCampaignMetrics already distinguishes as
// separate HTTP responses, collapsed only where the consumer's next action is identical:
//
//   - ok                 — the read succeeded. The only status carrying a measurement.
//   - unsupported        — this platform has no metrics-read dispatcher, or cannot serve the
//     requested window (X Ads caps ranges at 7 days). A 400 on the
//     single-campaign endpoint. Retrying is pointless; narrowing the
//     window may help.
//   - not_ready          — the campaign has no platform campaign id yet, or the platform
//     reported no data for the window. A 409. Common and benign: an
//     email campaign staged as a draft reads this way until a human
//     sends it. NOT an error to surface as a failure.
//   - connection_problem — the connection cannot serve this campaign: no connection row,
//     provenance unknown, a different account than the current connection,
//     undecryptable credentials, or an unusable connection including the
//     LF system fallback. Deliberately does NOT name a single HTTP code —
//     those defects answer 404, 409 and 500 on the single-campaign
//     endpoint. They collapse here because the REMEDY is identical: an
//     operator repairs the connection. Retrying never helps.
//   - failed             — the platform read itself failed. A 5xx on the single-campaign
//     endpoint. Transient; retrying may succeed.
//
// `not_ready` and `failed` are deliberately NOT merged. A staged email draft and an ad-platform
// outage produce the same absence of numbers and want opposite responses — one is the expected
// steady state before a send, the other is an incident.
func briefMetricsRowStatusEnum() {
	Enum("ok", "unsupported", "not_ready", "connection_problem", "failed")
}

// commonBriefErrors declares the standard error set for a brief method.
//
// BadRequest and Unauthorized are both unconditional, and neither takes a parameter
// deciding otherwise. JWTAuth returns this service's own *briefs.UnauthorizedError for any
// refused token — Goa generates one concrete type per service from the shared design type,
// so the connections service's identically-shaped error is a DIFFERENT Go type and naming
// it here would send a reader to the wrong package. Goa builds each method's
// error encoder from its declared list — a method that omits Unauthorized has no case
// for it, so the typed 401 falls out of the generic encoder as a 500 and never appears
// in OpenAPI. That is true of a bodyless GET exactly as much as of a create. An earlier
// revision took a `withBadRequest bool` that had stopped gating anything; it is gone
// rather than retained-and-ignored, because a boolean at 38 call sites that a reader
// must check does nothing is an invitation to make it mean something again.
func commonBriefErrors() {
	Error("BadRequest", BadRequestError, "Bad request")
	// Unauthorized is declared for exactly the reason BadRequest is, and is now what
	// JWTAuth actually returns for a refused token. BadRequest STAYS declared: it is
	// still the status for payload validation, and on the methods that take no body it
	// is still reachable through the generated path/query decoders (a project_id that
	// fails the slug Pattern, a malformed UUID). Dropping it here because auth moved
	// off it would turn those into 500s.
	Error("Unauthorized", UnauthorizedError, "Unauthorized")
	Error("NotFound", NotFoundError, "Resource not found")
	Error("Conflict", ConflictError, "Conflict")
	Error("InternalServerError", InternalServerError, "Internal server error")
	Error("ServiceUnavailable", ConnServiceUnavailableError, "Service unavailable")
	// PayloadTooLarge is produced by middleware.MaxBodyBytesPerRoute, which sits outside the mux
	// and so never reaches a Goa encoder — declaring it here is what gives the generated
	// CLIENT a decode case for 413 (otherwise an oversized upload surfaces as
	// ErrInvalidResponse) and what puts the status in the OpenAPI documents. It is on
	// every method because the cap is global, not upload-specific.
	Error("PayloadTooLarge", PayloadTooLargeError, "Payload too large")
}

// briefErrorResponses maps the standard errors to HTTP responses. Every error
// commonBriefErrors declares is mapped here, unconditionally and in the same order:
// a declared error with no Response mapping is the same 500 as an undeclared one, so
// the two functions only work as a pair if neither can be called with a narrower set
// than the other.
func briefErrorResponses() {
	Response("BadRequest", StatusBadRequest)
	// The Header call is what puts the challenge on the wire: it maps the error type's
	// www_authenticate attribute onto the WWW-Authenticate response header. Without it
	// the field would serialize into the JSON body and the 401 would carry no challenge.
	Response("Unauthorized", StatusUnauthorized, func() {
		Header("www_authenticate:WWW-Authenticate")
	})
	Response("NotFound", StatusNotFound)
	Response("Conflict", StatusConflict)
	Response("InternalServerError", StatusInternalServerError)
	Response("ServiceUnavailable", StatusServiceUnavailable)
	Response("PayloadTooLarge", StatusRequestEntityTooLarge)
}

// indexNotConfirmedAttrs is the body of a write that committed but whose search-index update
// the indexer did not confirm while an X-Sync request waited. The write stands either way, so
// the body names the resource and its new version: a caller must not repeat a create, and may
// repeat an update with the version as If-Match.
func indexNotConfirmedAttrs(codeExample, msgExample string) {
	errorAttrs(codeExample, msgExample)
	Attribute("id", String, "The brief or campaign the write addressed; for a create, the new id", func() {
		Example("7d1f3c2e-5b6a-4f0e-9c8d-2a1b3c4d5e6f")
	})
	Attribute("version", Int64, "The resource's version after the write, the value a success ETag would carry. Absent for a delete.", func() {
		Example(4)
	})
	Required("code", "message", "id")
}

var IndexRejectedError = Type("index-rejected-error", func() {
	indexNotConfirmedAttrs("502", "saved, but the search index rejected the update: ERROR: rejected: index: missing object_id; it will not be retried")
})

var IndexPendingError = Type("index-pending-error", func() {
	indexNotConfirmedAttrs("504", "saved, but the search index did not confirm the update within 10s; it will appear shortly")
})

// xSyncAttr declares the X-Sync request header on a write's payload.
func xSyncAttr() {
	Attribute("x_sync", Boolean, "Answer only after the search index confirms this write's updates, waiting at most INDEXER_SYNC_WAIT (default 10s, at most 30s). Ignored, with the response as without it, when the service does not deliver to the indexer over request/reply, has no indexer service token, or has indexing disabled.", func() {
		Default(false)
		Example(true)
	})
}

// indexWaitErrors declares the two answers an honoured X-Sync wait adds. Both mean the write
// committed; only its index update is unconfirmed.
func indexWaitErrors() {
	Error("IndexRejected", IndexRejectedError, "Saved, but the search index rejected the update; it will not be retried")
	Error("IndexPending", IndexPendingError, "Saved, but the search index did not confirm the update in time; it will appear later")
}

// indexWaitResponses maps the X-Sync header and the indexWaitErrors answers; every method that
// calls indexWaitErrors calls this in its HTTP block, for the reason briefErrorResponses pairs
// with commonBriefErrors.
func indexWaitResponses() {
	Header("x_sync:X-Sync")
	Response("IndexRejected", StatusBadGateway)
	Response("IndexPending", StatusGatewayTimeout)
}
