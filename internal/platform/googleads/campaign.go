// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
)

// ---------------------------------------------------------------------------
// Campaign creation (GA-2): campaignBudget:mutate -> campaigns:mutate
// ---------------------------------------------------------------------------

const (
	// microsPerUnit converts a currency amount to Google Ads "micros"
	// (amount * 1,000,000). Budgets are expressed in micros of the account's
	// currency.
	microsPerUnit = 1_000_000

	// maxBudget caps the budget well below the int64 micros-overflow threshold
	// (math.MaxInt64 / 1e6 ≈ 9.2e12) so the *microsPerUnit conversion can never wrap
	// to a negative value. Mirrors the reddit/twitter clients' budget cap. This is a
	// sanity bound on caller input, NOT the account's minimum — Google enforces a
	// currency-dependent minimum server-side and rejects a too-low budget with a
	// campaignBudgetError, which surfaces as a definite failure.
	maxBudget = 1_000_000_000.0

	// maxBudgetNameBytes / maxCampaignNameRunes bound the composed names. Google Ads
	// v23 applies DIFFERENT limits in DIFFERENT UNITS (verified against the v23 System
	// Limits table + the RPC field references):
	//   - CampaignBudget.name: 1..255 inclusive, in UTF-8 BYTES (trimmed).
	//   - Campaign.name:        up to 256 CHARACTERS (StringLengthError.TOO_LONG).
	// The unit difference matters: a multibyte name hits the budget's byte ceiling
	// sooner than 255 characters, while the campaign limit is counted in characters.
	// Each name is validated against its own limit+unit before any create call, so an
	// over-limit name is rejected up front rather than creating the budget and then
	// failing the campaign mutate (which would orphan the budget). (Names must also be
	// unique per account, and an unbounded caller EventName could produce an oversized
	// payload — both reasons to cap.)
	maxBudgetNameBytes   = 255
	maxCampaignNameRunes = 256

	// advertisingChannelSearch is the only channel type this client creates today.
	advertisingChannelSearch = "SEARCH"

	// euPoliticalAdvertisingNo declares a campaign does NOT contain EU political
	// advertising — required on every v23 campaign create (see campaignCreate).
	euPoliticalAdvertisingNo = "DOES_NOT_CONTAIN_EU_POLITICAL_ADVERTISING"

	// errCodeDuplicateBudgetName is Google's CampaignBudgetError code when a
	// non-shared campaign BUDGET name already exists.
	errCodeDuplicateBudgetName = "DUPLICATE_NAME"
	// errCodeDuplicateCampaignName is Google's CampaignError code when a CAMPAIGN
	// name already exists — a DIFFERENT code from the budget's DUPLICATE_NAME. Using
	// the wrong one means the campaign-duplicate branch never fires.
	//
	// Because :mutate has no idempotency key, a retried create that reuses a
	// deterministic name fails with the family-appropriate code — callers treat it as
	// "already exists, reconcile by name" rather than a fresh failure. See
	// isDuplicateBudgetNameErr / isDuplicateCampaignNameErr.
	errCodeDuplicateCampaignName = "DUPLICATE_CAMPAIGN_NAME"
)

// CampaignInput is the platform-agnostic request to create a Google Ads campaign:
// a PAUSED search-campaign shell (GA-2), an ad group + responsive search ad (GA-3),
// and keyword/audience targeting on that ad group (GA-4).
type CampaignInput struct {
	// EventName is the human-readable campaign subject, folded into the budget and
	// campaign names. Caller-supplied and otherwise unbounded, so it is trimmed and
	// the composed names are length-capped before any create call.
	EventName string
	// EventSlug is the URL-safe event identifier, used (with EventName/Project as
	// fallbacks) to build the ad's utm_campaign click-through param — see
	// buildAdFinalURL in ad_copy.go.
	EventSlug string
	// Project is folded into the composed name alongside EventName.
	Project string
	// RegistrationURL is the event's destination page. Required for the ad group +
	// ad cascade (GA-3): it becomes the ad's final URL, tagged with UTM params via
	// buildAdFinalURL. Mirrors the reddit/microsoft clients' RegistrationURL field.
	RegistrationURL string
	// Headlines / Descriptions are caller-supplied Responsive Search Ad copy.
	// Optional: composeAdCopy pads missing slots with deterministic placeholders
	// derived from EventName/Project up to the platform minimum (3 headlines, 2
	// descriptions), so a caller may leave these nil.
	Headlines    []string
	Descriptions []string
	// HeadlinePins/DescriptionPins pin lines of that copy to positions of the ad (G11, #869),
	// each naming its line by exact trimmed text: HEADLINE_1..3 for a headline,
	// DESCRIPTION_1..2 for a description. Optional; none leaves every line unpinned, as before.
	// A pin naming no line, or pins leaving a position nothing can fill (Google's rule; see
	// resolvePins), is refused before the budget. SEARCH ONLY, refused on every other channel.
	// They go on the campaign-level ad only: an AdSpec carries its own.
	HeadlinePins    []TextPin
	DescriptionPins []TextPin
	// HeadlineCountdown adds one headline counting down to the event (G12, #916) to every
	// responsive search ad this create builds, the campaign-level ad and each AdSpec's alike,
	// unpinned and on top of the ad's own lines. Optional; nil adds none, as before. SEARCH ONLY,
	// refused on every other channel. See resolveHeadlineCountdown.
	HeadlineCountdown *HeadlineCountdown
	// countdownHeadline is HeadlineCountdown resolved once by preflightCampaignInput: the
	// headline text with Google's customizer tag in it, "" when none was asked for.
	countdownHeadline string
	// Path1/Path2 are the responsive search ad's display paths (#473), the segments Google
	// renders after the final URL's domain ("example.com/kubecon"). Optional, each at most 15
	// of Google's display-width units, path2 only with path1 — see validateSearchAdPaths.
	// They go on the campaign-level ad, and on every AdSpec that sets neither path. SEARCH
	// ONLY: refused on every other channel (Performance Max takes its own in
	// PerformanceMaxCreative.Path1/Path2).
	Path1 string
	Path2 string
	// Budget is the campaign daily budget in whole units of the ad ACCOUNT's
	// currency. IMPORTANT: this is NOT a USD amount and the client performs NO
	// foreign-exchange conversion — Google interprets the resulting amountMicros in
	// the account's own currency, so a value of 50 becomes 50 of whatever the account
	// is denominated in (USD, EUR, JPY, …). The caller must supply an amount already
	// denominated in the account currency. Converted to micros (×1,000,000); must be
	// > 0 and <= maxBudget. (Renamed from BudgetUSD, which implied an FX conversion
	// this client does not do — mirrors the meta client's Budget field.)
	Budget float64
	// NameSuffix, when non-empty, is appended to the composed budget/campaign names
	// to make them unique+deterministic per logical campaign. A caller that wants
	// at-most-once retry semantics passes a stable value (e.g. the brief id): a
	// retry then reuses the same name and Google rejects it with DUPLICATE_NAME,
	// which the client reports as UNCONFIRMED-already-exists rather than re-creating.
	NameSuffix string
	// NameBase, when non-blank, is the caller's own name for the campaign (#697): the marketing
	// convention `Events | <event> | <region> | <objective> | <targeting> | <ad format> |
	// <foundation> | <funnel>`, composed by self-serve. ComposeName then builds every name from it in
	// place of the `LFX | <kind> | <project> | <event>` head. Each `|`-separated segment is cleaned by
	// sanitizeNamePart, so the delimiter stays the convention's own and cannot be injected.
	NameBase string
	// IdentityLabel is the Google Ads label that names which brief, channel and slot a
	// convention-named campaign belongs to (#786), `lfx:<brief-id>:<channel>:<slot>`, composed by
	// the dispatcher. With it and a NameBase the campaign's own name is the caller's convention
	// name UNCHANGED (8 segments, no suffix), and identity moves to the label: the create
	// attaches it right after the campaign, and the pre-write check reads it to tell this brief
	// and slot's earlier attempt from any other campaign holding the name (see
	// campaign_identity.go). Without it every name keeps its suffix, exactly as before #786.
	IdentityLabel string
	// StageToken and Tactic, when non-empty, are a LABELLED campaign's funnel-stage token
	// (ToFU, MoFU or BoFU — model.FunnelStage.NameToken) and tactic token (the model.Tactic
	// slug, with content-promotion shortened to content-promo by the dispatcher).
	// ComposeName gives each its own segment, stage first, just before NameSuffix, so a
	// campaign labelled with both composes the 7-segment
	// `LFX | <kind> | <project> | <event> | <stage> | <tactic> | <suffix>`. The dispatcher
	// reads them from the STORED campaign row (model.DispatchLabels), never from a request,
	// so a retry composes the same budget, campaign and ad group names; both are empty for an
	// unlabelled campaign, whose names are byte-identical to the names it had before labels.
	StageToken string
	Tactic     string
	// UTMCampaignFallback is the utm_campaign value the ad, sitelink and extension URLs
	// fall back to when neither EventSlug nor EventName is set. Empty means NameSuffix,
	// the fallback every caller had before slot versions. The dispatcher sets it to the
	// bare brief id because NameSuffix now carries the slot version ("<brief>-2"):
	// utm_campaign is EVENT-level attribution, so a second campaign on the same event must
	// not move it.
	UTMCampaignFallback string
	// HSToken is the edition's HubSpot UTM token (#736), as self-serve sends it: already
	// percent-encoded. When set it is utm_campaign on the ad's final URL and on every sitelink
	// and extension URL, written once-encoded through utm.EncodeQuery, as the LinkedIn, Meta,
	// Reddit, X and Microsoft clients write it. Empty keeps the slug-based utm_campaign.
	HSToken string
	// utmTerm is the utm_term every final URL carries: the composed campaign name through
	// utm.CampaignNameTerm. Set by preflightCampaignInput, which composes the name, so a caller
	// cannot supply it.
	utmTerm string
	// Keywords are positive Search keyword criteria attached to the ad group
	// (GA-4). Optional: an ad group created with none still exists but matches
	// no query, so a caller that wants the campaign to actually serve once
	// enabled must supply at least one. See validateKeywords for the
	// text/match-type/count rules.
	Keywords []Keyword
	// NegativeKeywords are CAMPAIGN-level exclusions: queries this campaign must
	// never pay for, however broadly Keywords match. Optional; see
	// validateNegativeKeywords for the text/match-type/count rules.
	//
	// Campaign level rather than ad group, deliberately — an exclusion expresses
	// intent for the whole campaign and must keep applying to an ad group a human
	// adds later in the UI. An exclusion meant for one theme only goes in that group's
	// AdGroupSpec.NegativeKeywords instead (#473). Search and Performance Max (C7) only,
	// and REFUSED on every other channel rather than ignored — see the guard in
	// preflightCampaignKind.
	//
	// Keywords and AudienceSegments were once accepted-and-ignored off Search and are
	// now refused on the same terms — AudienceSegments on every channel but Display,
	// which attaches them since #462 — so the contrast this comment used to draw between
	// them is gone: the rule is simply that a field refuses on every channel that does
	// not attach it.
	// The reasoning that closed it is worth keeping, because it is why the refusal is
	// the right default rather than a strictness. A dropped exclusion leaves the
	// operator believing the campaign is protected while it pays for exactly the
	// queries they named; a dropped positive keyword leaves them believing the
	// campaign can serve a query it will never see. Neither silence is recoverable
	// from the created campaign, so neither is defensible.
	NegativeKeywords []Keyword
	// SharedNegativeKeywordLists are EXISTING shared negative keyword lists to attach to the
	// campaign (#477), as `customers/<id>/sharedSets/<id>` resource names in THIS account. The
	// client attaches them and never creates or edits one. SEARCH ONLY, refused elsewhere. See
	// shared_negative_lists.go.
	SharedNegativeKeywordLists []string
	// SearchPartners opts a Search campaign into the Search partner network
	// (networkSettings.targetSearchNetwork) as well as Google Search. False, the default,
	// keeps Google Search only, which is what every campaign before #457 was. Search only:
	// the other channels either reject networkSettings or, on Display, pin
	// targetSearchNetwork false, so it is refused there.
	SearchPartners bool
	// SearchSegments is GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED, set by the dispatcher, not the caller
	// (C26, #1091): it lets a Search ad group's AudienceSegments (and each AdGroups entry's) also
	// name userInterests (affinity, in-market) and customAudiences (custom segments), observed
	// like user lists. Off, they are refused as before. See validateSearchAudienceSegments.
	SearchSegments bool
	// CPCBid is the ad group's manual CPC bid in whole units of the ad ACCOUNT's
	// currency — the same no-FX-conversion caveat Budget carries applies here.
	//
	// 0 means UNSET and no bid field is sent, which is exactly what every campaign
	// created before this field existed did; no default is invented. Search, and Display
	// under `manual-cpc` while DisplayManualCPC is set (C9), where it is every Display ad
	// group's bid unless the group sets its own; REFUSED on every other channel — no other
	// channel here has a manual bidding strategy and their ad-group payloads carry no bid
	// field at all. See validateCPCBid (adgroup_ad.go) for the accepted range.
	CPCBid float64
	// DisplayManualCPC is GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED, set by the dispatcher, not the
	// caller (C9, #1006): it adds `manual-cpc` to what a Display create accepts, with CPCBid
	// (and DisplayAdGroup.CPCBid) sent as each ad group's cpcBidMicros. A bid is then REQUIRED on
	// every Display ad group. Ignored on every other channel, and by the live bid strategy
	// change, which never switches a Display campaign to manual CPC (its ad groups may carry no
	// bid).
	DisplayManualCPC bool
	// CPMBid is the viewable CPM bid (C27 part 2, #1104): whole units of the ad ACCOUNT's
	// currency per thousand viewable impressions, sent as every Display ad group's cpmBidMicros
	// unless the group sets its own (DisplayAdGroup.CPMBid). 0 means UNSET. REQUIRED (on every
	// group) under `manual-cpm` and REFUSED under any other strategy, off Display, and while
	// DisplayViewableCPM is off. See validateCPMBid for the range.
	CPMBid float64
	// DisplayViewableCPM is GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED, set by the dispatcher, not
	// the caller (C27 part 2, #1104): it adds `manual-cpm` to what a Display create accepts, sent
	// as campaign.manualCpm. Ignored on every other channel, and by the live bid strategy change,
	// which never switches a campaign to it.
	DisplayViewableCPM bool
	// BiddingStrategy names the campaign's bidding strategy in the caller's
	// vocabulary — the labels the Google Ads UI uses, lower-cased and hyphenated.
	// See bidding.go for the accepted set, which channel takes which, and why
	// `target-cpa`/`target-roas` are accepted alongside the `maximize-` spellings
	// Google folded them into.
	//
	// Empty means the CHANNEL DEFAULT, which is the strategy this client hard-coded
	// before the field existed — manual CPC on Search, maximize clicks on Demand Gen
	// — so an existing caller's payload is unchanged to the byte.
	BiddingStrategy string
	// TargetCPA is the target cost per acquisition in whole units of the ad ACCOUNT's
	// currency, carried only by the conversion-bidding strategies. 0 means UNSET:
	// optional under `maximize-conversions`, REQUIRED under `target-cpa`, and
	// REFUSED under any strategy that cannot bid to it rather than accepted and
	// discarded. On Demand Gen and Display it is sent as the standalone `targetCpa`
	// strategy (#474, #578).
	TargetCPA float64
	// TargetROAS is the target return on ad spend as a RATIO, not a percentage —
	// 4.0 means four units of conversion value per unit spent. Same unset/required/
	// refused rules as TargetCPA, against `maximize-conversion-value` and
	// `target-roas`. Refused on Demand Gen, where it is not verified (#474), unless
	// DemandGenTargetROAS is set (C8), when it is sent as the standalone `targetRoas`.
	TargetROAS float64
	// DemandGenTargetROAS is GOOGLE_ADS_DG_TARGET_ROAS_ENABLED, set by the dispatcher, not the
	// caller (C8, #1002): it adds `target-roas`, and a TargetROAS under
	// `maximize-conversion-value`, to what Demand Gen accepts. Ignored on every other channel.
	DemandGenTargetROAS bool
	// TargetImpressionShare is GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED, set by the
	// dispatcher, not the caller (C27, #1093): it adds `target-impression-share` to what a
	// Search create accepts. Ignored on every other channel and on the live bid strategy change.
	TargetImpressionShare bool
	// ImpressionShareLocation (anywhere-on-page, top-of-page, absolute-top-of-page),
	// ImpressionSharePercent (1..100) and MaxCPCBidLimit (the CPC ceiling, in the account
	// currency) are REQUIRED under `target-impression-share` and refused under any other
	// strategy (validateImpressionShare).
	ImpressionShareLocation string
	ImpressionSharePercent  float64
	MaxCPCBidLimit          float64
	// ConversionActions are the conversion actions this campaign optimizes toward,
	// as bare numeric ids or full `customers/<id>/conversionActions/<id>` resource
	// names. Empty means the campaign inherits the ACCOUNT's conversion goals, which
	// is what every campaign created before this field existed does.
	//
	// Every channel. Applied after the campaign exists as a campaign-level conversion goal
	// (conversion_goal.go, #436); a failure there is a partial result, never reported as
	// applied.
	ConversionActions []string
	// StartDate / EndDate are the campaign's flight window as YYYY-MM-DD, matching
	// the vocabulary the meta and reddit dispatch configs already use. Each is
	// INDEPENDENTLY optional: empty means the field is not sent, so an empty
	// StartDate leaves Google's own default (the campaign starts today) and an empty
	// EndDate leaves it running until someone stops it.
	//
	// They are interpreted in the ad ACCOUNT's timezone, not UTC, because that is
	// what Google does with them — see campaignCreate.StartDateTime. That is also
	// why no "start date is in the past" check exists here, unlike the meta client's:
	// this client does not know the account's timezone, so a UTC "today" would refuse
	// a start date Google accepts for an account several hours behind.
	StartDate string
	EndDate   string
	// LifetimeBudget makes Budget the TOTAL for the whole flight (G16, a campaign total budget:
	// period CUSTOM_PERIOD, total_amount_micros) instead of an average daily amount. False, the
	// default, creates the daily budget exactly as before. Search, Performance Max and Demand Gen
	// only, and it needs StartDate and EndDate; see validateTotalBudget.
	LifetimeBudget bool
	// AudienceSegments are EXISTING Google Ads audience resource names (Customer
	// Match "user list" resources the caller has already built elsewhere — this
	// client does not create audiences — or, on Search with SearchSegments (C26), user
	// interests and custom audiences) attached to the ad group. SEARCH and DISPLAY,
	// and the two use them differently:
	//
	//   - on Search they are observation-only criteria (GA-4): see
	//     validateSearchAudienceSegments for the accepted shapes (user interests and custom audiences too behind SearchSegments, C26) and createAdGroupTargeting
	//     for why they observe rather than restrict;
	//   - on Display they are attached as TARGETING criteria — the ad group is created
	//     with AUDIENCE bidOnly false, accepted by a validateOnly probe — and each must
	//     be on this campaign's own account (#462): see validateDisplayAudienceList and
	//     createDisplayAudienceCriteria. Optimized targeting stays off (the read-back
	//     state of LFX Display ad groups) unless DisplayOptimizedTargeting is set (#830).
	//
	// Refused on every other channel; on Demand Gen, whose ad group is audience-grouped,
	// the segments go inside the Audience named by DemandGenAudience instead.
	AudienceSegments []string
	// CampaignAudienceSegments are EXISTING user lists on this campaign's own account
	// (customers/<id>/userLists/<id>) observed at the CAMPAIGN level (#513): the Search
	// campaign is created with targetingSetting AUDIENCE bidOnly and each list becomes a
	// positive campaign criterion, so it covers every ad group, one added later included.
	// SEARCH ONLY, and refused beside AudienceSegments or any AdGroups entry's
	// AudienceSegments: a list is observed at one level. See search_campaign_audiences.go.
	CampaignAudienceSegments []string
	// DemandGenAudience is ONE existing Google Ads Audience resource
	// (`customers/<this account>/audiences/<id>`) attached to the Demand Gen ad group as
	// an `audience` criterion (#459). This client never creates this Audience: it,
	// and the custom segments and user lists inside it, are built in the Google Ads UI.
	//
	// One string rather than a list because Google admits exactly one: a Demand Gen ad
	// group is AUDIENCE-GROUPED, so a user list or custom audience cannot be attached to
	// it directly (which is why AudienceSegments is refused there), and a second
	// `audience` criterion is refused with ONE_AUDIENCE_ALLOWED_PER_AD_GROUP — both
	// verified by a validateOnly probe on 2026-11-03. DEMAND GEN ONLY, refused on every
	// other channel; see validateDemandGenAudience.
	DemandGenAudience string
	// DemandGenAdGroupName names the single Demand Gen ad group (#781), such as its
	// targeting type (`Prospecting`, `Retargeting`). The whole ad group name on a
	// convention-named campaign, `<event> - Demand Gen | <name>` otherwise; empty keeps
	// that default (`<event> - Demand Gen`). DEMAND GEN ONLY, and refused beside
	// DemandGenAdGroups, which names each group itself. See demandGenSingleGroupName.
	DemandGenAdGroupName string
	// DemandGenDemographics is the Demand Gen campaign's demographic targeting (#498): age,
	// gender, household income and parental status, and optionally existing user lists,
	// built into ONE new Audience before the budget and attached to every Demand Gen ad
	// group, as DemandGenAudience is attached. Refused beside DemandGenAudience or any
	// DemandGenAdGroups[].Audience, since an ad group takes one Audience. A group's own
	// DemandGenAdGroups[].Demographics (#518) override it for that group, so it is refused
	// when every group sets its own. DEMAND GEN ONLY. See validateDemandGenDemographics.
	DemandGenDemographics *DemandGenDemographics
	// DemandGenAudienceSegments is GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED, set by the
	// dispatcher, not the caller (C28, #974): it admits UserInterests, LifeEvents and
	// DetailedDemographics in DemandGenDemographics and each DemandGenAdGroups entry's
	// Demographics. Ignored when none is set.
	DemandGenAudienceSegments bool
	// CustomAudiences, CustomAffinities and UserInterests are the three other segment
	// kinds a Display ad group takes, each a list of EXISTING resource names on this
	// campaign's own account (#462): customers/{id}/customAudiences/{id},
	// customers/{id}/customInterests/{id} (Google's API name for a custom affinity
	// segment) and customers/{id}/userInterests/{id} (Google's affinity and in-market
	// categories). DISPLAY ONLY, refused on every other channel, and attached as
	// targeting criteria with AudienceSegments — see validateDisplayAudienceList.
	//
	// Three typed lists rather than one list whose kind is read off the resource name:
	// the name already says its kind, so a tagged list would add nothing, and a typed
	// field turns a name pasted into the wrong list into a preflight error that names
	// the right one rather than a criterion of a kind the caller did not mean.
	CustomAudiences  []string
	CustomAffinities []string
	UserInterests    []string
	// CombinedAudiences are EXISTING combined audiences on this campaign's own account
	// (customers/{id}/combinedAudiences/{id}), targeted on the Display ad group as
	// combinedAudience criteria next to the lists above (#972). The client creates none.
	// DISPLAY ONLY, refused on every other channel; same shape and account rules as
	// CustomAudiences (validateDisplayAudienceList).
	CombinedAudiences []string
	// ExcludedPlacements are websites a Display campaign must never appear on, as bare
	// domains ("example.com"), attached as CAMPAIGN-level negative placement criteria
	// so they cover every ad group (#462). DISPLAY ONLY, refused on every other
	// channel. A scheme, path, query or port is refused rather than stripped — see
	// validateExcludedPlacements.
	ExcludedPlacements []string
	// DisplayPlacements, DisplayTopics and DisplayKeywords are the Display ad group's POSITIVE
	// content targeting (C25, #1088): websites as bare domains (the ExcludedPlacements shape
	// rules), Google topic constants as topicConstants/{id}, and contextual keyword texts sent
	// BROAD. Each becomes a targeting criterion on the single Display ad group. DISPLAY ONLY,
	// refused beside DisplayAdGroups, and refused unless DisplayContentTargeting is set. See
	// display_content_targeting.go.
	DisplayPlacements []string
	DisplayTopics     []string
	DisplayKeywords   []string
	// DisplayContentTargeting is GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED, set by the
	// dispatcher, not the caller (C25): without it the three lists above are refused before the
	// budget.
	DisplayContentTargeting bool
	// ExcludedAudienceSegments are EXISTING user lists on this campaign's own account
	// (customers/{id}/userLists/{id}) excluded from the whole campaign, as CAMPAIGN-level
	// negative user-list criteria, so they cover every ad group (#475). DISPLAY AND SEARCH
	// (#762), refused on every other channel. On Display a list also targeted by an ad group is
	// refused, and a named ad group can exclude lists of its own
	// (DisplayAdGroup.ExcludedAudienceSegments; see display_adgroups.go); on Search a list the
	// campaign or an ad group also observes is refused (search_audience_exclusions.go).
	// Account-checked. The dispatch adapter gates Display's with the Display audience lists
	// (GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED, a per-deployment opt-in); Search's are not gated.
	ExcludedAudienceSegments []string
	// GeoTargets are ISO 3166-1 alpha-2 country codes the campaign should serve
	// in (LFXV2-3283), resolved to Google's numeric geo target constants by
	// validateGeoTargets and attached as location criteria.
	//
	// Optional at this layer, and the default is the pre-LFXV2-3283 behaviour:
	// left empty, NO location criteria are created and the campaign serves
	// wherever the ACCOUNT's defaults allow — which for an event campaign is
	// usually the whole world, and is the defect this field exists to let a
	// caller fix. It is optional rather than required because this client is
	// also used to adopt/manage campaigns whose targeting a human set in the
	// Google Ads UI; the DISPATCHER is where a missing geo is worth warning
	// about, since only it knows the campaign was created from a brief.
	//
	// The ATTACH LEVEL differs per channel and is not a detail the caller
	// controls: Search takes campaign-level criteria, Demand Gen rejects those
	// and takes ad-group-level ones. See geo.go.
	//
	// Entries are ISO alpha-2 country codes OR raw numeric geo target constant ids
	// from Google's published table, which is how a CITY, region, metro or postal
	// code is addressed — see resolveGeoList.
	GeoTargets []string
	// ExcludedGeoTargets are locations this campaign must NOT serve in, in the same
	// vocabulary as GeoTargets. Optional.
	//
	// Exclusions are not merely the inverse of inclusions: an event campaign
	// routinely targets a country and carves out the regions a different campaign
	// already covers, which no inclusion list can express. They are attached in the
	// SAME atomic mutate as the inclusions — see createCampaignGeoTargeting for why
	// that is load-bearing rather than an optimisation.
	//
	// A location present in both lists is REFUSED at preflight: Google lets the
	// exclusion win, so the campaign would silently not serve where the caller
	// plainly asked it to.
	ExcludedGeoTargets []string
	// GeoTargetType chooses who a location criterion reaches (Google Ads review finding I8):
	// GeoTargetTypePresence ("presence", or empty) serves only people IN the targeted locations,
	// GeoTargetTypePresenceOrInterest ("presence-or-interest") also serves people elsewhere who
	// show interest in them. Empty keeps PRESENCE, as every campaign before this field; see
	// geoTargetTypeSetting for why the permissive reading is never the silent default. Any other
	// value is refused at preflight.
	GeoTargetType string
	// ProximityTargets are radius targets — "within N miles of this point" —
	// expressed as decimal degrees plus a radius and an explicit unit. Optional.
	//
	// Refused at preflight on DEMAND GEN only, because that channel attaches location
	// criteria at the ad group level and this client has not verified a proximity
	// criterion there. Accepted on Search, on Performance Max and on Video, all three
	// of which attach location at the campaign level. Refusing locally is free; discovering it after the
	// campaign exists is not. See validateGeoPlan.
	ProximityTargets []ProximityTarget
	// Languages are the languages the campaign serves in, as ISO 639-1 codes
	// (EN, DE, JA) or raw numeric language constant ids. Optional; left empty the
	// campaign serves in EVERY language, which is Google's default and rarely what
	// an event campaign wants.
	//
	// The ATTACH LEVEL differs per channel, as it does for GeoTargets: campaign
	// criteria on Performance Max, Video and Display, and AD GROUP criteria on
	// Demand Gen (#459), which refuses a campaign-level language. On SEARCH they are
	// validated and then NOT SENT, with a step saying so, because Google ends language
	// targeting there in January 2027 (#977). See validateCriteriaPlan and
	// createDemandGenAdGroupTargeting.
	Languages []string
	// AdSchedules restrict WHEN the campaign serves, one interval per day of week,
	// optionally each with its own bid modifier. Optional; left empty the campaign
	// runs around the clock. Campaign criteria on every channel, Demand Gen included
	// (#474), where a bid modifier is refused because only an unmodified schedule was
	// verified.
	AdSchedules []AdSchedule
	// DeviceBidModifiers adjust the bid per device, or exclude a device outright
	// with a modifier of 0. Optional. On Demand Gen (#474) they are campaign criteria
	// that take only the 0 exclusion, and CONNECTED_TV joins the vocabulary there. On
	// Performance Max (#500) they also take only the 0 exclusion, with CONNECTED_TV in
	// the vocabulary, and are sent as updates of the device rows Google creates on the
	// campaign; excluding all four devices is refused.
	DeviceBidModifiers []DeviceBidModifier
	// ExcludedAgeRanges and ExcludedGenders are demographic EXCLUSIONS ("18-24", "MALE",
	// …): campaign criteria on Search and Video, and on Display negative ad-group criteria
	// on every ad group, beside the income and parental-status exclusions (#829). Optional.
	// Exclusion-only is Google's own shape, not a narrowing — see campaign_criteria.go. Refused on
	// Demand Gen: Google refuses demographics on its audience-grouped ad group, so they
	// belong inside the Audience DemandGenAudience references. On Performance Max only the age
	// ranges are taken, as campaign criteria, and only while PMaxAgeExclusions is set (C10);
	// genders stay refused there.
	ExcludedAgeRanges []string
	ExcludedGenders   []string
	// PMaxAgeExclusions is GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED, set by the dispatcher, not the
	// caller (C10, #1010): it lets a Performance Max create send ExcludedAgeRanges as negative
	// ageRange campaign criteria. Off, PMax refuses them as before. Ignored on other channels.
	PMaxAgeExclusions bool
	// PMaxCallAssets, PMaxPromotionAssets, PMaxPriceAssets and PMaxLeadFormAssets are the C15 flags
	// (#1102), set by the dispatcher from GOOGLE_ADS_PMAX_{CALL,PROMOTION,PRICE,LEAD_FORM}_ASSETS_ENABLED,
	// not the caller. Each lets a Performance Max create send that extension type as a campaign
	// asset; off, PMax refuses it as before. Ignored on other channels.
	PMaxCallAssets      bool
	PMaxPromotionAssets bool
	PMaxPriceAssets     bool
	PMaxLeadFormAssets  bool
	// ExcludedContentLabels are Google content labels to keep the campaign's ads away from
	// (G15): ContentLabelType names such as SEXUALLY_SUGGESTIVE, TRAGEDY or SOCIAL_ISSUES, sent
	// as negative CONTENT_LABEL campaign criteria. Optional; empty sends nothing, as before G15.
	// Display and Demand Gen only: refused at preflight on every other channel. See
	// validateContentLabelExclusions.
	ExcludedContentLabels []string
	// ExcludedIPAddresses (Search, Display, Performance Max) and ExcludedMobileAppCategories
	// (Display) are the C14 exclusions (#1100), sent as negative campaign criteria. The
	// dispatcher gates each behind its own flag. See ip_app_exclusions.go.
	ExcludedIPAddresses         []string
	ExcludedMobileAppCategories []string
	// ExcludedIncomeRanges and ExcludedParentalStatuses are demographic EXCLUSIONS too
	// (#473), but attached as negative AD GROUP criteria on every ad group the cascade
	// creates — the level the validateOnly probes verified. Income ranges are taken on
	// Search and Display; parental status on Display only, because Google refuses it on a
	// Search ad group. Both are refused on every other channel. See
	// validateAdGroupDemographicExclusions.
	ExcludedIncomeRanges     []string
	ExcludedParentalStatuses []string
	// ObservedDemographics puts whole demographic DIMENSIONS ("AGE_RANGE", "GENDER",
	// "INCOME_RANGE") in observation mode on every Search ad group (#497): the ad group's
	// targetingSetting declares each one bidOnly, and every value of it not excluded above
	// becomes a positive criterion, for reporting and bid adjustments without narrowing
	// reach. SEARCH ONLY; PARENTAL_STATUS is refused because Google refuses that criterion
	// on a Search ad group. See validateObservedDemographics.
	ObservedDemographics []string
	// Sitelinks, Callouts and StructuredSnippets are the campaign's ad extensions.
	// All optional, all created as account-level assets that are then linked to the
	// campaign — see assets.go — and accepted on Search, on Performance Max (#461), and,
	// for Sitelinks alone, on Demand Gen (#474), linking at the campaign level exactly as
	// on Search. Refused at preflight on every other channel. Left empty the ad serves as
	// a bare headline+description, which costs more per click than the same bid with
	// extensions attached.
	Sitelinks          []Sitelink
	Callouts           []string
	StructuredSnippets []StructuredSnippet
	// CallExtensions, Promotions and Prices are the other three extension types
	// this client creates, under the same rules as the three above except the
	// channel: optional, account-level assets linked to the campaign, and SEARCH ONLY,
	// except on Performance Max while that type's PMax flag is set (C15, #1102; the
	// PMax*Assets fields below).
	// Their shapes and validators live in assets_extended.go, which also says
	// why location extensions are not here. Image assets are SearchAssets below.
	CallExtensions []CallExtension
	Promotions     []PromotionExtension
	Prices         []PriceExtension
	// LeadForms is the seventh extension type, and the only one that changes
	// WHERE THE LEAD GOES: a lead form collects the user's details inside Google
	// instead of sending them to the registration URL. Optional, SEARCH ONLY (and
	// Performance Max while PMaxLeadFormAssets is set, C15 #1102), and at most one
	// per campaign — see assets_leadform.go.
	LeadForms []LeadFormExtension
	// AdGroups splits the campaign into one ad group per theme, each with its own
	// keywords, bid and up to three responsive search ads. Optional and SEARCH
	// ONLY (refused at preflight on Demand Gen, which builds its own ad group and
	// no ad).
	//
	// Left empty, the campaign gets exactly the single ad group with a single ad
	// this client has always built, from Headlines/Descriptions/Keywords/CPCBid
	// above — and those same fields remain the per-group fallback when a spec
	// omits one. See adgroup_plan.go for why more than one group is worth having:
	// Google scores Ad Rank per keyword against the ad that would serve for it.
	AdGroups []AdGroupSpec
	// DemandGenCreative is the image-and-text creative for the Demand Gen ad, and
	// is the mirror image of the three fields above: optional and DEMAND GEN ONLY,
	// refused at preflight on Search, which takes its creative as RSA copy plus
	// campaign-level extension assets instead.
	//
	// Left empty the Demand Gen cascade creates no ad at all — the behaviour this
	// client had before the creative existed, kept so that campaigns already in the
	// database still validate. A Demand Gen campaign with no ad cannot serve; the
	// closing steps say so. See demandgen_creative.go.
	DemandGenCreative DemandGenCreative
	// DemandGenVideoCreative is the Demand Gen VIDEO responsive ad (#460): YouTube videos,
	// a logo and text. DEMAND GEN ONLY, and the alternative to DemandGenCreative on the
	// same ad group, never beside it. See demandgen_video_creative.go.
	DemandGenVideoCreative DemandGenVideoCreative
	// DemandGenAds gives the single Demand Gen ad group several ads (#474), each named and
	// each its own image or video creative, in place of DemandGenCreative and
	// DemandGenVideoCreative. DEMAND GEN ONLY, and refused beside DemandGenAdGroups, whose
	// entries take their own Ads. See demandgen_ads.go.
	DemandGenAds []DemandGenAd
	// DemandGenAdGroups names several Demand Gen ad groups, each with its own creative (or
	// Ads) and Audience (#460). Empty keeps the single ad group built from DemandGenCreative,
	// DemandGenVideoCreative (or DemandGenAds) and DemandGenAudience. DEMAND GEN ONLY. See
	// demandgen_adgroups.go.
	DemandGenAdGroups []DemandGenAdGroup
	// PerformanceMaxCreative is the asset group for a Performance Max campaign, and
	// is the third member of the same family: optional and PERFORMANCE MAX ONLY,
	// refused at preflight on every other channel.
	//
	// Left empty the Performance Max cascade creates the campaign and no asset group
	// — which is a campaign that cannot serve, said so in the closing steps. That is
	// kept rather than refused because it is also what ADOPTION of a campaign whose
	// asset group was built by hand upstream looks like. See pmax_creative.go.
	PerformanceMaxCreative PerformanceMaxCreative
	// PerformanceMaxSearchThemes and PerformanceMaxAudienceSignal are the asset group's
	// SIGNALS (#461): search themes are free text telling Google which searches the
	// campaign is for, and the audience signal is an EXISTING Audience resource
	// (`customers/<id>/audiences/<id>` or the bare numeric id) whose people Google treats
	// as a starting point. Both are hints, not targeting — Performance Max may serve
	// beyond them. Both optional, PERFORMANCE MAX ONLY, and refused when no asset group
	// will be created (an empty PerformanceMaxCreative), because a signal hangs off an
	// asset group and there would be nothing to attach it to. ONE audience signal at
	// most, which is why it is a string and not a list: Google allows one per asset
	// group. See pmax_signals.go.
	PerformanceMaxSearchThemes   []string
	PerformanceMaxAudienceSignal string
	// VideoCreative is the responsive video ad for a Video (YouTube) campaign, and
	// is the fourth member of the same family: optional and VIDEO ONLY, refused at
	// preflight on every other channel.
	//
	// Left empty the Video cascade creates the campaign and its ad group and no ad —
	// a campaign that cannot serve, said so in the closing steps, kept for the same
	// reason the three above are kept: that shape is also what adoption of a campaign
	// whose ad was built by hand upstream looks like.
	//
	// Unlike its three siblings it carries no image URLs at all: a YouTube video is
	// referenced by id and stays on YouTube, so nothing here is fetched. See
	// video_creative.go.
	VideoCreative VideoCreative
	// DisplayCreative is the responsive display ad for a Display campaign, and is the
	// fifth member of the same family: optional and DISPLAY ONLY, refused at preflight
	// on every other channel.
	//
	// Left empty the Display cascade creates the campaign and its ad group and no ad —
	// a campaign that cannot serve, said so in the closing steps, kept for the same
	// reason the four above are kept: that shape is also what adoption of a campaign
	// whose ad was built by hand upstream looks like.
	//
	// Like the Demand Gen and Performance Max creatives and unlike the Video one, it
	// carries image URLs, so its bytes ARE fetched before the budget mutate. See
	// display_creative.go.
	DisplayCreative DisplayCreative
	// DisplayAdGroups names several Display ad groups, each with its own responsive display
	// ad, audience lists and user-list exclusions (#475). Empty keeps the single ad group
	// built from DisplayCreative and the four campaign-level audience lists, which must then
	// be empty when this list is set. DISPLAY ONLY. See display_adgroups.go.
	DisplayAdGroups []DisplayAdGroup
	// DisplayAdGroupName names the single Display ad group (#810), such as its targeting type
	// (`Prospecting`, `Retargeting`), as DemandGenAdGroupName does for Demand Gen. The whole
	// ad group name on a convention-named campaign, `<event> - Display Network | <name>`
	// otherwise; empty keeps that default (`<event> - Display Network`). DISPLAY ONLY, and
	// refused beside DisplayAdGroups, which names each group itself. See
	// displaySingleGroupName.
	DisplayAdGroupName string
	// DisplayDemographics is positive demographic TARGETING on every Display ad group (#499):
	// the dimensions it names restrict who sees the ad to the listed values. DISPLAY ONLY,
	// and a value may not also be in its exclusion list above. See
	// validateDisplayDemographics.
	DisplayDemographics DisplayDemographics
	// DisplayOptimizedTargeting, when true, sends optimizedTargetingEnabled true on every
	// Display ad group (#830), letting Google widen reach beyond the named audiences. False,
	// the default, sends nothing, exactly as before #830; a read-back of three LFX Display ad
	// groups created that way showed optimized targeting off. DISPLAY ONLY: true on any other
	// channel is refused at preflight.
	DisplayOptimizedTargeting bool
	// DemandGenOptimizedTargeting, when true, sends optimizedTargetingEnabled true on every Demand
	// Gen ad group (C16, #1106), letting Google widen reach beyond the ad group's audience. False,
	// the default, sends nothing, exactly as before. DEMAND GEN ONLY: true on any other channel
	// is refused at preflight. The dispatcher sets it only while
	// GOOGLE_ADS_DEMAND_GEN_OPTIMIZED_TARGETING_ENABLED is "true".
	DemandGenOptimizedTargeting bool
	// DemandGenChannels names the channels a Demand Gen campaign's ad groups serve on (G14):
	// YOUTUBE_IN_STREAM, YOUTUBE_IN_FEED, YOUTUBE_SHORTS, DISCOVER, GMAIL and DISPLAY, sent on
	// every ad group as demandGenAdGroupSettings.channelControls.selectedChannels. nil, the
	// default, sends nothing, so Google serves on all channels exactly as before G14. DEMAND GEN
	// ONLY: set on any other channel it is refused at preflight. See validateDemandGenChannels.
	DemandGenChannels []string
	// FrequencyCap caps how often one user sees this campaign's ads (G13): impressions per day,
	// week or month, sent as the Display campaign's frequencyCaps. nil, the default, sends
	// nothing, exactly as before G13. DISPLAY ONLY, and Demand Gen while DemandGenFrequencyCap is
	// set (C16, #1106): set on any other channel it is refused at preflight. See
	// validateFrequencyCap.
	FrequencyCap *FrequencyCap
	// DemandGenFrequencyCap lets FrequencyCap through on a Demand Gen create (C16, #1106), sent as
	// that campaign's frequencyCaps exactly as on Display. It is
	// GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED, set by the dispatcher, not the caller.
	DemandGenFrequencyCap bool
	// Tracking is the campaign's caller-set tracking template, final URL suffix and custom
	// parameters (G34), on every channel. The zero value sends nothing, exactly as before G34.
	// See validateURLTracking.
	Tracking URLTracking
	// DisplayResume lets a Display create whose campaign already exists finish it (#839): when
	// the campaign is this brief's own, PAUSED, every ad group the input names is there and the
	// budget and criteria match the brief, the responsive display ad goes on each ad group that has none.
	// Anything else is refused exactly as without it. Set by the dispatcher from
	// GOOGLE_ADS_DISPLAY_RESUME_ENABLED; off, the default, keeps the refusal. Read only on
	// Display. See display_resume.go.
	DisplayResume bool
	// ReserveCampaignID binds the campaign the resume found to the dispatch's claim before its
	// first write (#898), under the rule adoption uses, so a campaign another brief has adopted
	// is refused before an ad is added to it. The dispatcher sets it from the orchestrator's
	// model.DispatchCampaignReservation when DisplayResume is on; nil with DisplayResume on
	// refuses the resume. Read only by the Display resume.
	ReserveCampaignID func(ctx context.Context, campaignID string) error
	// DisplayResumeOnly, when set, is the campaign id a RECLAIMED retry holds (#898): the create
	// may only finish that campaign. It refuses, with nothing written, when the account holds no
	// campaign of this brief's name (it would otherwise create a new one the row cannot record)
	// or holds another one. Set by the dispatcher only with DisplayResume on.
	DisplayResumeOnly string
	// PerformanceMaxFinalURLExpansion opts a Performance Max campaign IN to final-URL
	// expansion (#830). False, the default, keeps the opt-out every create has sent since
	// v23 (assetAutomationOptedOut); see the constants at the top of pmax.go for why it is
	// off by default. PERFORMANCE MAX ONLY: true on any other channel is refused at
	// preflight.
	PerformanceMaxFinalURLExpansion bool
	// PerformanceMaxURLExclusions are pages final-URL expansion must not reach (C11, #1085), sent
	// as negative WEBPAGE campaign criteria in the Step 4 batch. PERFORMANCE MAX ONLY, and only
	// with PerformanceMaxFinalURLExpansion true; refused at preflight otherwise. The dispatcher
	// gates the field behind GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED. See pmax_url_exclusions.go.
	PerformanceMaxURLExclusions []URLExclusion
	// PerformanceMaxPageFeed is the Performance Max page feed (C11 part 2, #1092): pages created
	// as PAGE_FEED assets in one asset set linked to the campaign, before the asset group.
	// PERFORMANCE MAX ONLY, refused at preflight elsewhere. The dispatcher gates it behind
	// GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED. See pmax_page_feed.go.
	PerformanceMaxPageFeed []PageFeedPage
	// SearchAssets are the Search campaign's image, business-logo and business-name assets
	// (#477), linked to the CAMPAIGN. SEARCH ONLY, refused at preflight on every other channel.
	// Like the image-bearing creatives above, its images are fetched (or taken from
	// ResolvedImages) before the budget mutate. See search_assets.go.
	SearchAssets SearchCampaignAssets

	// ResolvedImages supplies the bytes for creative image entries the caller has ALREADY
	// resolved, keyed by the exact slot entry string it put in the creative above.
	//
	// It exists because an image may come from the caller's own asset library rather than
	// from a URL (LFXV2-2665): the dispatcher loads those bytes under its own memory budget
	// and hands them over here, and the entry string for one of them is not a URL at all but
	// `lfx-asset:<uuid>`. A slot entry present in this map is NOT fetched; a slot entry
	// absent from it is a URL and is fetched exactly as before.
	//
	// What it does NOT do is skip validation. A pre-resolved image runs through the same
	// per-image size cap, the same image.DecodeConfig (decode, never a Content-Type sniff)
	// and the same slot minimum-size and aspect-ratio check as a downloaded one, in the same
	// phase, before the budget mutate. None of those checks is a property of HTTP, and an
	// image that skipped them would be the one way to get a wrong-ratio asset past the
	// preflight and into the ad mutate, which runs after the campaign exists.
	//
	// Nil is the ordinary case: a creative made entirely of URLs supplies no map.
	ResolvedImages map[string][]byte
}

// AdGroupResult is one ad group the cascade attempted, and everything created
// under it. ID empty means the ad group's own mutate failed or was unconfirmed;
// AdIDs empty means the group exists but its ads did not get created. On a Demand
// Gen group (#474) AdIDs SHORTER than PlannedAds means the same for the ads past
// its end: ad j failed, was unconfirmed or was never reached, and ads 1..j-1 exist.
type AdGroupResult struct {
	Name  string   `json:"name"`
	ID    string   `json:"id,omitempty"`
	AdIDs []string `json:"adIds,omitempty"`
	// PlannedAds is how many ads the Demand Gen cascade meant to create in this group
	// (#474), set when the entry is appended, before any ad exists. It is what lets the
	// launch toggle tell a group whose ad 2 failed — AdIDs ["444"] of 2 planned — from a
	// complete one-ad group. 0 on every other channel and on rows written before it
	// existed, where the toggle keeps reading a non-empty AdIDs as complete: the Search
	// ads of a group are created by one atomic mutate, so its AdIDs is all or nothing.
	PlannedAds int `json:"plannedAds,omitempty"`
	// Ads is every Demand Gen ad of this group the cascade attempted, in order (#474),
	// each with its OWN creative assets. An entry is appended before the ad's requests,
	// so an ad that failed is present with an empty ID and whatever assets it got, and
	// an ad never reached has no entry. It is the per-ad record a reconciler needs:
	// CreativeAssetIDs below is the FIRST ad's alone, as the scalar fields are.
	Ads []DemandGenAdResult `json:"ads,omitempty"`
	// KeywordCriteriaIDs/AudienceCriteriaIDs are this group's own criteria, with
	// the same three-way ambiguity on empty that CampaignResult.GeoCriterionIDs
	// documents: none asked for, the mutate failed, or it was unconfirmed.
	KeywordCriteriaIDs  []string `json:"keywordCriteriaIds,omitempty"`
	AudienceCriteriaIDs []string `json:"audienceCriteriaIds,omitempty"`
	// NegativeKeywordCriteriaIDs are this group's own negative keyword criteria
	// (AdGroupSpec.NegativeKeywords) and DemographicCriteriaIDs its income/parental
	// exclusions, with the same three-way ambiguity on empty (#473).
	NegativeKeywordCriteriaIDs []string `json:"negativeKeywordCriteriaIds,omitempty"`
	DemographicCriteriaIDs     []string `json:"demographicCriteriaIds,omitempty"`
	// ObservedDemographicCriteriaIDs are this group's positive observed demographic
	// criteria (#497), with the same three-way ambiguity on empty.
	ObservedDemographicCriteriaIDs []string `json:"observedDemographicCriteriaIds,omitempty"`
	// DemographicTargetingCriteriaIDs are this Display group's positive demographic
	// targeting criteria (#499), with the same three-way ambiguity on empty.
	DemographicTargetingCriteriaIDs []string `json:"demographicTargetingCriteriaIds,omitempty"`
	// GeoCriterionIDs and TargetingCriterionIDs are this group's own, set on a Demand Gen
	// campaign built from DemandGenAdGroups (#460), with the meanings the CampaignResult
	// fields of the same names document.
	GeoCriterionIDs       []string `json:"geoCriterionIds,omitempty"`
	TargetingCriterionIDs []string `json:"targetingCriterionIds,omitempty"`
	// CreativeAssetIDs are this group's own creative assets, with the meaning
	// CampaignResult.CreativeAssetIDs documents. Set on a Demand Gen campaign built from
	// DemandGenAdGroups (#460), where it is the group's FIRST ad's (with several ads, #474,
	// Ads holds each ad's), and on a Display campaign built from DisplayAdGroups (#475),
	// where it is the group's one responsive display ad's image assets.
	CreativeAssetIDs []string `json:"creativeAssetIds,omitempty"`
	// ExcludedAudienceCriteriaIDs are this group's negative user-list criteria
	// (adGroupCriterion ids), set on a Display campaign built from DisplayAdGroups (#475),
	// with the three-way ambiguity on empty above.
	ExcludedAudienceCriteriaIDs []string `json:"excludedAudienceCriteriaIds,omitempty"`
}

// DemandGenAdResult is one Demand Gen ad the cascade attempted (#474). Name is the ad's
// label, empty for the single unnamed ad a group's creative fields describe. ID empty
// with CreativeAssetIDs non-empty is the orphan case CampaignResult.CreativeAssetIDs
// documents, for THIS ad: its assets exist account-wide and no ad references them.
type DemandGenAdResult struct {
	Name             string   `json:"name,omitempty"`
	ID               string   `json:"id,omitempty"`
	CreativeAssetIDs []string `json:"creativeAssetIds,omitempty"`
}

// CampaignResult reports what CreateCampaign created. The Google Ads hierarchy is
// campaignBudget -> campaign, so both names and both IDs are surfaced for
// reconcile/cleanup. The NAMES matter on an ambiguous/duplicate failure BEFORE an id
// is known: the budget and campaign have DIFFERENT deterministic names (LFX | Budget
// | … vs LFX | Search Campaign | …), so a caller reconciling a possibly-orphaned
// budget must look it up by CampaignBudgetName — CampaignName would not find it.
type CampaignResult struct {
	Platform     string `json:"platform"`
	AccountLabel string `json:"accountLabel,omitempty"`
	// CustomerID is the ad account this campaign was created under. CampaignID is unique
	// only WITHIN a customer, so a later account-scoped request (a metrics read, a status
	// toggle) must confirm the connection it resolves still points here — the project's
	// Google Ads connection can be re-pointed at another account, and the same id under a
	// different customer reads as "no such campaign" or, worse, another account's campaign.
	// Persisted with the rest of the blob; absent on rows created before this field existed,
	// where the caller falls back to the ocid in GoogleAdsURL.
	CustomerID         string `json:"customerId,omitempty"`
	CampaignName       string `json:"campaignName"`
	CampaignBudgetName string `json:"campaignBudgetName"`
	CampaignID         string `json:"campaignId"`
	CampaignBudgetID   string `json:"campaignBudgetId"`
	// AdGroupName/AdGroupID/AdID are set by the GA-3 ad group + ad cascade
	// (createAdGroupAndAd in adgroup_ad.go). AdGroupID/AdID are empty on a
	// pre-ad-group failure; AdID alone is empty if the ad group was created but
	// the ad step failed/is unconfirmed.
	//
	// On a campaign with several ad groups these describe the FIRST one only, and
	// AdID the first ad of it. They are kept populated so every reader that
	// predates multi-group support keeps resolving to a real ad group rather than
	// an empty string; AdGroups below is the complete picture. That holds for a Demand
	// Gen campaign built from DemandGenAdGroups (#460) and a Display campaign built from
	// DisplayAdGroups (#475) too: these, and the criteria, audience and creative fields
	// below, are its FIRST group's.
	AdGroupName string `json:"adGroupName,omitempty"`
	AdGroupID   string `json:"adGroupId,omitempty"`
	AdID        string `json:"adId,omitempty"`
	// AdGroups is every ad group this cascade attempted, in creation order.
	//
	// It is the only field that says how far a multi-group cascade got: an entry
	// is appended BEFORE the group's mutate is sent, so a group that failed is
	// present with an empty ID, and a group never reached has no entry at all.
	// On Search, always at least one entry once the ad group stage started, including for
	// a single-group campaign. On Demand Gen, set when the caller named DemandGenAdGroups
	// (#460) or gave the single group several DemandGenAds (#474), whose ad ids only this
	// list can hold; a single group with one ad is reported by the scalar fields alone, as
	// it was before the list existed. On Display, set only when the caller named
	// DisplayAdGroups (#475): a single Display group is reported by the scalar fields
	// alone, as it was before the list existed. No other channel sets it.
	AdGroups []AdGroupResult `json:"adGroups,omitempty"`
	// KeywordCriteriaIDs/AudienceCriteriaIDs are set by the GA-4 targeting step
	// (createAdGroupTargeting in targeting.go) when the corresponding input list
	// was non-empty. Both are empty if targeting was never attempted or failed
	// before any criterion resource name could be parsed.
	//
	// Like the scalar ad group fields above, on a multi-group campaign these are
	// the FIRST group's criteria; each group's own are in its AdGroups entry.
	//
	// On Demand Gen, AudienceCriteriaIDs holds instead the one `audience` criterion
	// created for CampaignInput.DemandGenAudience by createDemandGenAdGroupTargeting
	// (#459), and KeywordCriteriaIDs is always empty.
	//
	// On a DISPLAY campaign AudienceCriteriaIDs is instead set by
	// createDisplayAudienceCriteria (#462): the ad group's user list, custom audience,
	// custom affinity and user interest criteria, in that order, and they TARGET rather
	// than observe — the first group's on a campaign built from DisplayAdGroups (#475).
	// Empty is ambiguous in the three ways GeoCriterionIDs documents below.
	KeywordCriteriaIDs  []string `json:"keywordCriteriaIds,omitempty"`
	AudienceCriteriaIDs []string `json:"audienceCriteriaIds,omitempty"`
	// ContentCriteriaIDs are the Display ad group's placement, topic and keyword criteria
	// (C25, #1088), set by createDisplayContentCriteria.
	ContentCriteriaIDs []string `json:"contentCriteriaIds,omitempty"`
	// DemandGenDemographicAudience is the resource name of the Audience created, or reused
	// from an earlier attempt, for CampaignInput.DemandGenDemographics (#498), before the
	// budget. Set on every partial past that step, so a reconciler can find it; each Demand
	// Gen ad group's AudienceCriteriaIDs hold its attachment. A step line says which.
	DemandGenDemographicAudience string `json:"demandGenDemographicAudience,omitempty"`
	// DemandGenDemographicAudienceName is the planned Audience's deterministic name, set on
	// every result once the Audience step has run, including the UNCONFIRMED partial whose
	// Audience may exist without a resource name. It is the key to find that Audience by.
	DemandGenDemographicAudienceName string `json:"demandGenDemographicAudienceName,omitempty"`
	// DemandGenAdGroupAudiences are the Audiences created, or reused, for each
	// DemandGenAdGroups entry that sets Demographics (#518), in entry order, before the budget.
	// Set on every partial past that step. An entry whose create is UNCONFIRMED carries its
	// planned name and no resource name.
	DemandGenAdGroupAudiences []DemandGenAdGroupAudience `json:"demandGenAdGroupAudiences,omitempty"`
	// GeoCriterionIDs are the location criteria created for CampaignInput.GeoTargets
	// (LFXV2-3283).
	//
	// EMPTY IS AMBIGUOUS ON ITS OWN, and a reconciler must not read it as "no targets were
	// asked for". Three states produce an empty slice:
	//
	//   - the caller supplied no geo targets, so the campaign is deliberately UNTARGETED and
	//     serves wherever the account allows;
	//   - the criteria mutate FAILED, so the campaign exists untargeted but that was not the
	//     intent;
	//   - the mutate was UNCONFIRMED, so criteria may exist upstream with ids this run could
	//     not read — the case where a blind retry would double-create them.
	//
	// The returned ERROR is what distinguishes them: a nil error with an empty slice is the
	// first case and only the first. The second and third always arrive alongside a non-nil
	// error, and the third says UNCONFIRMED in its text. `CampaignInput.GeoTargets` tells a
	// caller what was asked for, if it needs to compare.
	//
	// The criteria live at DIFFERENT levels per channel (campaign for Search, ad group for
	// Demand Gen), so these ids are campaignCriterion ids on the Search path and
	// adGroupCriterion ids on the Demand Gen path; reconcile against the level the campaign's
	// channel uses.
	GeoCriterionIDs []string `json:"geoCriterionIds,omitempty"`
	// PositiveGeoCriterionIDs are the subset of GeoCriterionIDs that BOUND where the campaign
	// serves — the location and proximity criteria, not the excluded locations — recorded on
	// Display and Demand Gen (#812) once their geo step succeeds. The activation gate reads it
	// to tell a targeted campaign from one carrying exclusions alone.
	//
	// A pointer because nil and empty say different things. nil: not recorded (a row written
	// before this field, another channel, a partial that stopped before the geo step, or a geo
	// step that failed), so a reader can only fall back to GeoCriterionIDs. Empty: nothing
	// bounds the campaign — no geo was asked for, or only exclusions were created. Demand Gen
	// records the first ad group's, as GeoCriterionIDs does; every group carries the same geo.
	PositiveGeoCriterionIDs *[]string `json:"positiveGeoCriterionIds,omitempty"`
	// NegativeKeywordCriteriaIDs are the campaign-level negative keyword criteria
	// created for CampaignInput.NegativeKeywords. Empty is ambiguous in exactly the
	// three ways GeoCriterionIDs documents above — none asked for, the mutate failed,
	// or the mutate was unconfirmed — and the returned ERROR is likewise what tells
	// them apart: a nil error with an empty slice is the first case and only the first.
	//
	// Always campaignCriterion ids: unlike the geo criteria, these exist on the Search and
	// Performance Max paths only (C7), since Demand Gen has no keyword criteria.
	NegativeKeywordCriteriaIDs []string `json:"negativeKeywordCriteriaIds,omitempty"`
	// PageFeedAssetIDs and PageFeedAssetSetID are the Performance Max page feed's page assets
	// and its PAGE_FEED asset set (C11, #1092). Set on success, and with whatever well-formed
	// ids a 2xx carried when the outcome is UNCONFIRMED; empty otherwise.
	PageFeedAssetIDs   []string `json:"pageFeedAssetIds,omitempty"`
	PageFeedAssetSetID string   `json:"pageFeedAssetSetId,omitempty"`
	// TargetingCriterionIDs are the language, ad schedule, device and demographic
	// criteria created for the corresponding CampaignInput fields, in that order. On
	// Performance Max the device entries are the ids of the rows Google created and this
	// client updated (30000 desktop, 30001 mobile, 30002 tablet, 30004 connected TV; #500).
	// Empty is ambiguous in exactly the three ways GeoCriterionIDs documents — none
	// asked for, the mutate failed, or the mutate was unconfirmed — and the returned
	// ERROR is what tells them apart.
	//
	// The level differs per channel exactly as GeoCriterionIDs' does: campaignCriterion
	// ids on every channel but Demand Gen, which takes its languages on the ad group
	// (#459), so there they are adGroupCriterion ids — and the languages alone; its
	// campaign-level criteria are in CampaignTargetingCriterionIDs.
	TargetingCriterionIDs []string `json:"targetingCriterionIds,omitempty"`
	// AdGroupDemographicCriteriaIDs are the income-range and parental-status exclusions
	// (#473), and on a Display campaign its age-range and gender exclusions too (#829).
	// They are adGroupCriterion ids, not campaignCriterion ids like Search's and Video's age
	// and gender exclusions in TargetingCriterionIDs, because they attach to the ad group.
	// On a Display campaign they belong to its FIRST ad group, with each group's own in
	// AdGroups; on a Search campaign they are the FIRST group's, as
	// KeywordCriteriaIDs are, with each group's own in AdGroups. Empty is ambiguous in the
	// three ways GeoCriterionIDs documents, and the returned ERROR tells them apart.
	AdGroupDemographicCriteriaIDs []string `json:"adGroupDemographicCriteriaIds,omitempty"`
	// AdGroupObservedDemographicCriteriaIDs are the FIRST Search group's observed
	// demographic criteria (#497), adGroupCriterion ids like the field above; each group's
	// own are in AdGroups.
	AdGroupObservedDemographicCriteriaIDs []string `json:"adGroupObservedDemographicCriteriaIds,omitempty"`
	// AdGroupDemographicTargetingCriteriaIDs are the FIRST Display group's positive
	// demographic targeting criteria (#499), adGroupCriterion ids; each group's own are in
	// AdGroups.
	AdGroupDemographicTargetingCriteriaIDs []string `json:"adGroupDemographicTargetingCriteriaIds,omitempty"`
	// ExcludedPlacementCriteriaIDs are the campaign-level negative placement criteria
	// created for CampaignInput.ExcludedPlacements (#462) — campaignCriterion ids, on the
	// Display path only. Empty is ambiguous in exactly the three ways GeoCriterionIDs
	// documents, and the returned ERROR is what tells them apart.
	ExcludedPlacementCriteriaIDs []string `json:"excludedPlacementCriteriaIds,omitempty"`
	// CampaignTargetingCriterionIDs are a Demand Gen campaign's CAMPAIGN-level ad schedule
	// and device criteria (#474), in that order — campaignCriterion ids, kept apart from
	// TargetingCriterionIDs because on this channel that field holds the first ad group's
	// language criteria. Empty on every other channel, whose campaign criteria are all in
	// TargetingCriterionIDs; empty is ambiguous in the three ways GeoCriterionIDs documents.
	CampaignTargetingCriterionIDs []string `json:"campaignTargetingCriterionIds,omitempty"`
	// ExcludedAudienceCriteriaIDs are the campaign-level negative user-list criteria created
	// for CampaignInput.ExcludedAudienceSegments (#475) — campaignCriterion ids, on the
	// Display and Search paths (#762), with the same three-way ambiguity on empty. A named ad group's own
	// exclusions are in its AdGroups entry.
	ExcludedAudienceCriteriaIDs []string `json:"excludedAudienceCriteriaIds,omitempty"`
	// CampaignAudienceCriteriaIDs are the Search campaign's positive campaign-level
	// user-list criteria, created for CampaignInput.CampaignAudienceSegments (#513) and
	// observation-only — campaignCriterion ids, in input order after dedupe. Empty is
	// ambiguous in the three ways GeoCriterionIDs documents, and the returned ERROR is what
	// tells them apart.
	CampaignAudienceCriteriaIDs []string `json:"campaignAudienceCriteriaIds,omitempty"`
	// ExtensionAssetIDs are the sitelink/callout/structured-snippet ASSETS created
	// for this campaign, in that order; ExtensionLinkIDs are the asset ids Google
	// confirmed LINKED to the campaign.
	//
	// They are reported separately because the two can legitimately differ: assets
	// are created account-wide by one mutate and linked by a second, so a failure
	// between them leaves created-but-unlinked assets, and a caller reconciling the
	// campaign needs to know they exist. ExtensionAssetIDs non-empty with
	// ExtensionLinkIDs empty is exactly that case, and the returned error says so.
	ExtensionAssetIDs []string `json:"extensionAssetIds,omitempty"`
	ExtensionLinkIDs  []string `json:"extensionLinkIds,omitempty"`
	// SearchAssetIDs are the Search campaign's image, business-logo and business-name ASSETS
	// (#477), in the order sent: ad images, the logo, then the name. The assets and their
	// campaign links are created in one atomic request, so a nil error means every one is
	// linked. With an error, the ids are the assets the 2xx response did describe — they
	// exist, and a link may not; a definite refusal or an ambiguous failure records none.
	SearchAssetIDs []string `json:"searchAssetIds,omitempty"`
	// SharedNegativeKeywordListIDs are the shared sets (#477) whose attach to this campaign
	// Google confirmed, in the order asked. Empty is ambiguous in the three ways
	// GeoCriterionIDs documents, and the returned ERROR tells them apart.
	SharedNegativeKeywordListIDs []string `json:"sharedNegativeKeywordListIds,omitempty"`
	// CreativeAssetIDs are the IMAGE assets created for a Demand Gen ad — marketing
	// images, then logos, in the order demandGenImageSlots lists them.
	//
	// Kept separate from ExtensionAssetIDs rather than folded into it, even though both are
	// account-level `assets` ids created by an `assets:mutate`: the two come from different
	// inputs (extensions, on Search, Performance Max and, for sitelinks, Demand Gen; these,
	// Demand Gen's creatives) and are attached to different things — an extension is linked
	// to the CAMPAIGN by a second mutate, an image is referenced by the AD itself. A
	// reconciler chasing one would look in the wrong place for the other.
	//
	// Non-empty with AdID empty is the Demand Gen counterpart of the
	// created-but-unlinked case ExtensionAssetIDs documents: the images exist
	// account-wide and no ad references them. The returned error says so.
	// On a Performance Max campaign the same field carries the ASSET GROUP's assets —
	// text, then images in slot order, then videos — because they are created by the
	// same assets:mutate and have the same reconcile story. What differs is the
	// unlinked case: here it is AssetGroupID, not AdID, that is empty when the assets
	// exist with nothing referencing them.
	// On a Demand Gen VIDEO ad (#460) it carries the logo image, then the YouTube video
	// assets, then the call-to-action asset.
	// On Demand Gen it is the FIRST group's FIRST ad's, beside AdID, so the orphan signal
	// above holds for that ad. A group with several ads (#474) records every ad's own
	// assets in AdGroups[].Ads, where an entry with an empty ID is the same signal for
	// that ad; a flat list of every ad's assets could not say which ones are orphaned.
	CreativeAssetIDs []string `json:"creativeAssetIds,omitempty"`
	// AssetGroupID is the Performance Max asset group, empty on every other channel
	// and on a Performance Max campaign created without a creative. Non-empty with a
	// returned error means the group exists but some or all of its asset LINKS do not
	// — the state that most needs finding, because an empty asset group looks
	// finished in the Google Ads UI.
	AssetGroupID string `json:"assetGroupId,omitempty"`
	// AssetGroupAssetLinks is how many assetGroupAssets links Google CONFIRMED, and it
	// exists because AssetGroupID alone cannot answer "can this campaign serve?".
	//
	// The group and its links are created in one atomic request, so a refusal sets neither
	// field. But a 2xx whose links cannot all be confirmed sets the field above — the id is
	// deliberately kept on the result, because the group exists and an operator needs to
	// find it — with this count at zero, and rows written by the earlier three-call cascade
	// can hold an id whose link step failed with NOTHING attached. An activation gate reading
	// only AssetGroupID therefore says "provisioned" about a group with no confirmed assets,
	// un-pauses a campaign that cannot serve, and reports success.
	//
	// A POINTER, not a bare int, and the distinction is the whole value of the field. Nil
	// means "this row predates the field" — every Performance Max campaign created before
	// it has no such key, and reading absence as zero would refuse activation on campaigns
	// that are provisioned correctly. Non-nil zero means "this client asked and Google
	// confirmed none", which is the refusal. An ambiguous link outcome records zero rather
	// than nothing, deliberately: links may exist, this client cannot say they do, and the
	// safe reading of "cannot say" is to send the operator to the Google Ads UI rather than
	// to claim a launch.
	AssetGroupAssetLinks *int `json:"assetGroupAssetLinks,omitempty"`
	// AssetGroupSignalIDs are the criterion ids of the asset group signals created for
	// CampaignInput.PerformanceMaxSearchThemes and PerformanceMaxAudienceSignal (#461):
	// the search themes in input order, then the audience signal. Empty is ambiguous in
	// the three ways GeoCriterionIDs documents — none asked for, the mutate failed, or it
	// was unconfirmed — and the returned ERROR tells them apart. Every signal goes in one
	// atomic request, so a definite failure means none exists.
	AssetGroupSignalIDs []string `json:"assetGroupSignalIds,omitempty"`
	GoogleAdsURL        string   `json:"googleAdsUrl"`
	Steps               []string `json:"steps"`
	// Warnings are the operator warnings of a SUCCESSFUL create (#812, #813): no location
	// targeting on Display or Demand Gen, or Display bidding toward the shared account's own
	// conversion goals. Each also stays in Steps; this key is the one job polling reads
	// (PlatformResult.warnings), so only fixed warning text goes here, never arbitrary steps.
	Warnings []string `json:"warnings,omitempty"`
}

// mutateOperation is one {create: <resource>} entry in a :mutate request.
type mutateOperation struct {
	// omitempty so an UPDATE operation doesn't emit "create":null — a :mutate operation
	// must carry exactly ONE of create/update/remove, and a null create alongside an update
	// is an invalid (and confusing) payload.
	Create any `json:"create,omitempty"`
	// Update + UpdateMask carry an UPDATE operation (e.g. a status flip). Both are omitted
	// on a create so the payload stays exactly as the create path sends it today.
	Update     any    `json:"update,omitempty"`
	UpdateMask string `json:"updateMask,omitempty"`
	// Remove carries a REMOVE operation by resource name (the live asset change, #1069, removes
	// campaignAsset links in its googleAds:mutate). Omitted on every create and update.
	Remove string `json:"remove,omitempty"`
}

// mutateRequest is the POST body for a *:mutate endpoint. partialFailure is left
// false (default): each call carries a single operation, so the request either
// wholly succeeds or wholly fails — there is no partial state to report.
type mutateRequest struct {
	Operations []mutateOperation `json:"operations"`
}

// mutateResponse is the (subset of the) :mutate response we consume. results is
// index-aligned with the request operations; each carries the created resource's
// resourceName (RESOURCE_NAME_ONLY is the default responseContentType).
type mutateResponse struct {
	Results []struct {
		ResourceName string `json:"resourceName"`
	} `json:"results"`
}

// ValidateBudgetMicros validates a budget amount and converts it to Google's micros.
//
// Named for what it does rather than for the field it feeds, because it feeds TWO that are
// mutually exclusive: a DAILY budget's amount_micros and a CUSTOM_PERIOD one's
// total_amount_micros. (It is deliberately not called BudgetAmountMicros — that is already
// the name of CampaignSettings' daily-only field, and a helper sharing that name would read
// as belonging to it.)
//
// EXTRACTED rather than duplicated: the create path (CreateCampaign) and the update path
// (UpdateCampaignBudget) must agree exactly on what a valid budget is, and the failure mode
// of two copies is the one that matters here — an amount the create path refuses but the
// update path accepts would let an operator set, through an edit, a budget the service
// would never have created. One definition makes that impossible rather than merely
// unlikely.
//
// The four checks are each load-bearing, and the first is the least obvious:
//
//   - NaN and Inf are rejected EXPLICITLY, because NaN fails every ordered comparison. A
//     bare `> 0` / `<= maxBudget` pair passes NaN straight through, and it converts to 0
//     micros — a zero budget nobody asked for.
//   - maxBudget bounds the value before the multiply, so the conversion cannot overflow.
//   - Round, never truncate: float64(2.01)*1e6 is 2009999.99…, which int64() would truncate
//     to 2009999, silently dropping a micro on ordinary budgets.
//   - <= 0 micros is checked AFTER the conversion, not before it: a sub-micro amount like
//     0.0000001 is genuinely > 0 yet rounds to 0 micros, and only the post-conversion check
//     catches it.
func ValidateBudgetMicros(budget float64) (int64, error) {
	if math.IsNaN(budget) || math.IsInf(budget, 0) {
		return 0, fmt.Errorf("google-ads campaign budget must be a finite number, got %v", budget)
	}
	if budget > maxBudget {
		return 0, fmt.Errorf("google-ads campaign budget %.2f exceeds the maximum %.0f", budget, maxBudget)
	}
	micros := int64(math.Round(budget * microsPerUnit))
	if micros <= 0 {
		return 0, fmt.Errorf("google-ads campaign budget must be > 0 (rounds to %d micros), got %.6f", micros, budget)
	}
	return micros, nil
}

// campaignBudgetCreate is the create payload for campaignBudgets:mutate.
type campaignBudgetCreate struct {
	Name string `json:"name"`
	// AmountMicros is the DAILY amount. omitempty because a total budget (G16, withTotal)
	// carries TotalAmountMicros instead and the two are mutually exclusive; a daily amount is
	// always > 0, so the daily body is unchanged.
	AmountMicros int64 `json:"amountMicros,omitempty"`
	// Period and TotalAmountMicros are set only on a campaign total budget (G16): CUSTOM_PERIOD
	// and the whole-flight amount. Both omitted on a daily budget, whose period Google defaults
	// to DAILY.
	Period            string `json:"period,omitempty"`
	TotalAmountMicros *int64 `json:"totalAmountMicros,omitempty"`
	DeliveryMethod    string `json:"deliveryMethod"`
	// ExplicitlyShared=false makes this a non-shared budget bound to one campaign
	// (Google defaults budgets to shared). A pointer so the false value is always
	// emitted rather than omitted.
	ExplicitlyShared *bool `json:"explicitlyShared"`
}

// campaignCreate is the create payload for campaigns:mutate. Exactly one bidding
// strategy is required, and which one is now the caller's choice — see biddingFields
// and validateBiddingPlan. manualCpc{} remains the DEFAULT because it is the
// dependency-free choice for a PAUSED shell: every maximize-* strategy needs
// conversion tracking configured on the account, which a generic broker cannot
// assume, and it is also what this payload sent before the strategy was selectable.
//
// containsEuPoliticalAdvertising is REQUIRED on every v23 create: omitting it fails
// with FieldError.REQUIRED, and since 2026-04-01 an account with any undeclared
// campaign has ALL mutate calls rejected with
// MutateError.EU_POLITICAL_ADVERTISING_DECLARATION_REQUIRED. These are non-political
// ad campaigns, so we declare DOES_NOT_CONTAIN_EU_POLITICAL_ADVERTISING. v26 makes the
// field optional for some campaigns that do not target the EU; it is still sent on
// every create, because it remains required for the ones that do and sending it is
// always accepted.
//
// networkSettings must be set for a SEARCH create: a Campaign that targets NO network
// (which is what an omitted networkSettings resolves to — proto3 bools default false)
// is rejected with CampaignError.CAMPAIGN_MUST_TARGET_AT_LEAST_ONE_NETWORK, AFTER the
// budget mutate has committed (an avoidable orphan). Google documents no protective
// default, and every official create sample sets it. We target Google Search, and the
// Search partner network only when the caller asks (CampaignInput.SearchPartners, #457):
// targetSearchNetwork requires targetGoogleSearch, and a broker shouldn't opt a campaign
// into partners it didn't ask for.
type campaignCreate struct {
	Name                           string               `json:"name"`
	Status                         string               `json:"status"`
	AdvertisingChannelType         string               `json:"advertisingChannelType"`
	CampaignBudget                 string               `json:"campaignBudget"`
	ContainsEuPoliticalAdvertising string               `json:"containsEuPoliticalAdvertising"`
	NetworkSettings                networkSettings      `json:"networkSettings"`
	GeoTargetTypeSetting           geoTargetTypeSetting `json:"geoTargetTypeSetting"`
	// biddingFields is embedded ANONYMOUSLY so its keys flatten into the campaign
	// object. It replaced a fixed `manualCpc` field: the strategy is a oneof, so the
	// payload must be able to name a different one, and a struct that always sent
	// manualCpc could only ever create a manually-bid campaign. Exactly one of its
	// strategy pointers is non-nil — see biddingPlan.fields.
	biddingFields
	// trackingFields is embedded ANONYMOUSLY, like biddingFields: the caller's tracking
	// template, final URL suffix and custom parameters (G34), all omitempty.
	trackingFields
	// StartDateTime/EndDateTime are campaign.start_date_time / campaign.end_date_time,
	// formatted 'yyyy-MM-dd HH:mm:ss' and interpreted by Google in the ad ACCOUNT's
	// timezone — NOT UTC and NOT the bare YYYY-MM-DD this service's config uses.
	//
	// These are the v23 field names and the OLD ONES WILL NOT WORK: `campaign.start_date`
	// and `campaign.end_date` were REPLACED in v23, and sending either is rejected as an
	// unrecognized field — after the budget mutate has already committed. The pre-v23
	// 2037-12-30 "no end date" sentinel went with them; no end date is now an ABSENT
	// field, which is what omitempty gives us.
	StartDateTime string `json:"startDateTime,omitempty"`
	EndDateTime   string `json:"endDateTime,omitempty"`
	// TargetingSetting is set only when the campaign observes campaign-level user lists
	// (CampaignAudienceSegments, #513): AUDIENCE bidOnly. omitempty, so every other Search
	// create sends exactly the payload it sent before.
	TargetingSetting *targetingSetting `json:"targetingSetting,omitempty"`
}

// geoTargetTypeSetting decides what a location criterion actually MEANS, and Google's default
// is the permissive reading.
//
// With no setting, positiveGeoTargetType defaults to PRESENCE_OR_INTEREST: a user anywhere in
// the world who merely shows INTEREST in the targeted country stays eligible. A campaign
// "targeted at the US" therefore still serves globally, which is exactly the out-of-region spend
// LFXV2-3283 exists to prevent — the criterion would be attached and the budget would still
// leak.
//
// PRESENCE restricts delivery to people actually in the targeted locations. This is the same
// class of trap as targetingSetting above: Google's default is the looser one, so silence is a
// choice rather than an absence of one. Every create therefore sends PRESENCE unless the caller
// opts in to PRESENCE_OR_INTEREST through CampaignInput.GeoTargetType; the permissive reading is
// never the silent default.
type geoTargetTypeSetting struct {
	PositiveGeoTargetType string `json:"positiveGeoTargetType"`
}

// geoTargetPresence restricts delivery to users physically present in the targeted locations.
const geoTargetPresence = "PRESENCE"

// geoTargetPresenceOrInterest also serves users elsewhere who show interest in the targeted
// locations. Sent only when the caller asks for it through CampaignInput.GeoTargetType.
const geoTargetPresenceOrInterest = "PRESENCE_OR_INTEREST"

// The CampaignInput.GeoTargetType values a caller may send.
const (
	GeoTargetTypePresence           = "presence"
	GeoTargetTypePresenceOrInterest = "presence-or-interest"
)

// positiveGeoTargetType is the Google value for in.GeoTargetType. Preflight has already refused
// anything else, so every value but presence-or-interest reads as PRESENCE.
func (in CampaignInput) positiveGeoTargetType() string {
	if in.GeoTargetType == GeoTargetTypePresenceOrInterest {
		return geoTargetPresenceOrInterest
	}
	return geoTargetPresence
}

// validateGeoTargetType refuses a GeoTargetType this client does not know, rather than letting a
// misspelling fall back to PRESENCE while the caller believes they widened the campaign.
func validateGeoTargetType(in CampaignInput) error {
	switch in.GeoTargetType {
	case "", GeoTargetTypePresence, GeoTargetTypePresenceOrInterest:
		return nil
	}
	return fmt.Errorf("google-ads: geoTargetType %q is not supported; send %q, %q, or omit it", in.GeoTargetType, GeoTargetTypePresence, GeoTargetTypePresenceOrInterest)
}

// targetingSetting / targetRestriction declare, per targeting dimension, whether
// a criterion of that dimension RESTRICTS delivery or only observes it (bids/
// reports without narrowing reach). Google reads targetingSetting at the SAME
// level the criterion is attached to: a campaign-level setting has no effect on
// ad-group-level criteria (see Google's UpdateAudienceTargetRestriction sample,
// which reads/writes ad_group, not campaign, targeting_setting). Both levels may
// carry one at once: validateOnly probes on 2026-11-06 (#513) accepted a Search
// campaign created with AUDIENCE bidOnly beside an ad group declaring its own
// restrictions, and the live KubeCon NA 2026 Search campaign has both. GA-4's
// audience criteria are created as AdGroupCriterions (createAdGroupAndAd), so
// their setting is on the AD GROUP create — see adGroupCreate in adgroup_ad.go;
// campaign-level lists (CampaignAudienceSegments) set it on the campaign create
// (campaignCreate.TargetingSetting). With
// no targetingSetting at all, Google's default for a Search ad group's
// AUDIENCE dimension is TARGETING (restrictive) — an audience segment added
// for bid/reporting purposes would otherwise silently narrow delivery to that
// segment alone, a serious, easy-to-miss behavior change. bidOnly=true keeps
// AUDIENCE observation-only so keyword targeting (GA-4's other half) remains
// the thing that actually controls reach. Since #497 a Search ad group may also
// declare AGE_RANGE, GENDER and INCOME_RANGE bidOnly true, for its observed
// demographics — see adGroupObservationPlan.restrictions.
type targetingSetting struct {
	TargetRestrictions []targetRestriction `json:"targetRestrictions"`
}

type targetRestriction struct {
	TargetingDimension string `json:"targetingDimension"`
	BidOnly            bool   `json:"bidOnly"`
}

// networkSettings selects which networks a campaign's ads serve on. Exactly TWO of this
// client's five channels send it: SEARCH, where targetGoogleSearch MUST be true (see
// campaignCreate), and DISPLAY, where targetContentNetwork must be (see
// displayCampaignCreate). The other three — Demand Gen, Performance Max and Video —
// REJECT the field outright, because their network is implied by the channel. The
// remaining flags are sent explicitly as false rather than omitted so the payload is
// unambiguous, and because an all-false networkSettings is itself an error
// (CAMPAIGN_MUST_TARGET_AT_LEAST_ONE_NETWORK) rather than a harmless default.
type networkSettings struct {
	TargetGoogleSearch   bool `json:"targetGoogleSearch"`
	TargetSearchNetwork  bool `json:"targetSearchNetwork"`
	TargetContentNetwork bool `json:"targetContentNetwork"`
}

// googleAdsErrorEnvelope is the error body shape: the machine-readable error codes
// live at error.details[<GoogleAdsFailure>].errors[].errorCode, which is a
// single-key object (category -> enum). errorCode is parsed for internal
// classification (parseErrorCodes). message and the field path are parsed only for
// the WARN log (parseErrorSummaries, #577) and never reach Error() or the job result.
// requestId is not captured.
type googleAdsErrorEnvelope struct {
	Error struct {
		Details []struct {
			Type   string `json:"@type"`
			Errors []struct {
				ErrorCode map[string]json.RawMessage `json:"errorCode"`
				Message   string                     `json:"message"`
				Location  struct {
					FieldPathElements []struct {
						FieldName string `json:"fieldName"`
					} `json:"fieldPathElements"`
				} `json:"location"`
			} `json:"errors"`
		} `json:"details"`
	} `json:"error"`
}

// parseErrorCodes extracts Google's enum error codes from a non-2xx body, e.g.
// "DUPLICATE_NAME" or "REQUIRED". Each errorCode is a single-key object whose VALUE
// is the enum constant; we retain the values (the enum constants) for matching.
// Over-long values and codes beyond the cap are dropped: they are used only for
// enum classification, never surfaced, so bounding them keeps a hostile body from
// being retained even internally. Returns nil on a malformed/absent body.
func parseErrorCodes(body []byte) []string {
	if len(body) == 0 {
		return nil
	}
	var env googleAdsErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil
	}
	var codes []string
	for _, d := range env.Error.Details {
		if !strings.HasSuffix(d.Type, "GoogleAdsFailure") {
			continue
		}
		for _, e := range d.Errors {
			for _, raw := range e.ErrorCode {
				var v string
				if err := json.Unmarshal(raw, &v); err != nil || v == "" {
					continue
				}
				if len(v) > maxErrorCodeLen {
					continue
				}
				codes = append(codes, v)
				if len(codes) >= maxRetainedErrorCodes {
					return codes
				}
			}
		}
	}
	return codes
}

const (
	maxRetainedErrorCodes = 16
	maxErrorCodeLen       = 128
	// maxLoggedErrorMessageRunes bounds each logged Google error message. Google's messages
	// are short fixed sentences ("Invalid call to action text."); the cap only keeps a hostile
	// or malformed body from writing an unbounded line.
	maxLoggedErrorMessageRunes = 200
	// maxLoggedFieldPathElements bounds the logged field path, for the same reason: each
	// element is also capped at maxErrorCodeLen, so no part of a summary is unbounded.
	maxLoggedFieldPathElements = 32
)

// parseErrorSummaries renders each Google error in a non-2xx body as one log line:
// "<category>.<CODE>: <message> (<field path>)", e.g.
// "adError.INVALID_CALL_TO_ACTION_TEXT: Invalid call to action text.
// (operations.create.ad.responsive_display_ad.call_to_action_text)" (#577).
//
// For LOGS only. These are Google's own codes, messages and field paths, which carry no
// credential; they never reach Error() or the job result, which keep to the fixed sentences
// of service.DispatchFailureMessage (#208). Bounded like parseErrorCodes: at most
// maxRetainedErrorCodes entries, each message capped and stripped of control characters so
// a body cannot forge log lines. Returns nil on a malformed or absent body.
func parseErrorSummaries(body []byte) []string {
	if len(body) == 0 {
		return nil
	}
	var env googleAdsErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil
	}
	var out []string
	for _, d := range env.Error.Details {
		if !strings.HasSuffix(d.Type, "GoogleAdsFailure") {
			continue
		}
		for _, e := range d.Errors {
			code := "unknown"
			for category, raw := range e.ErrorCode {
				var v string
				if json.Unmarshal(raw, &v) == nil && v != "" && len(category)+len(v) <= maxErrorCodeLen {
					code = logSafe(category + "." + v)
				}
				break
			}
			line := code
			if msg := logSafe(e.Message); msg != "" {
				if r := []rune(msg); len(r) > maxLoggedErrorMessageRunes {
					msg = string(r[:maxLoggedErrorMessageRunes]) + "…"
				}
				line += ": " + msg
			}
			var path []string
			for i, el := range e.Location.FieldPathElements {
				if i == maxLoggedFieldPathElements {
					path = append(path, "…")
					break
				}
				if f := logSafe(el.FieldName); f != "" && len(f) <= maxErrorCodeLen {
					path = append(path, f)
				}
			}
			if len(path) > 0 {
				line += " (" + strings.Join(path, ".") + ")"
			}
			out = append(out, line)
			if len(out) >= maxRetainedErrorCodes {
				return out
			}
		}
	}
	return out
}

// maxLoggedRetryAfterRunes bounds the logged Retry-After header. The raw value still drives
// retry parsing; only the copy written to the log is capped.
const maxLoggedRetryAfterRunes = 64

// loggedRetryAfter is the Retry-After header as it may be logged: control characters
// stripped and capped, so an oversized header cannot bloat or forge the line.
func loggedRetryAfter(raw string) string {
	v := logSafe(raw)
	if r := []rune(v); len(r) > maxLoggedRetryAfterRunes {
		v = string(r[:maxLoggedRetryAfterRunes]) + "…"
	}
	return v
}

// logSafe drops control characters (newlines included) and trims, so a value from a
// response body cannot start a forged log line.
func logSafe(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
}

// hasErrorCode reports whether the apiError carried the given Google Ads enum
// error code. It reads the ErrorCodes parsed from the FULL body in doRequest — NOT
// the truncated Body — so classification works for error payloads longer than
// maxErrorBodyChars.
func (e *apiError) hasErrorCode(code string) bool {
	for _, c := range e.ErrorCodes {
		if strings.EqualFold(c, code) {
			return true
		}
	}
	return false
}

// isDefiniteClientError reports whether ae is a definite 4xx client-error rejection
// that is NOT ambiguous — i.e. a 4xx EXCEPT 429. A 429 is excluded because
// createOutcomeAmbiguous classifies a mutating 429 as possibly-committed regardless of
// whether it was retried (the create path never retries one; the toggle path's bounded
// retries can still EXHAUST after a request was received), so a duplicate-name code on a 429
// must NOT be read as a known prior create — the throttled request itself may be
// the one that created it. Keeping this exclusion here (the duplicate predicates run
// BEFORE createOutcomeAmbiguous on the create path) preserves the ambiguity contract.
func isDefiniteClientError(ae *apiError) bool {
	return ae.StatusCode >= 400 && ae.StatusCode < 500 &&
		ae.StatusCode != http.StatusTooManyRequests
}

// isDuplicateBudgetNameErr reports whether err is Google's CampaignBudgetError
// DUPLICATE_NAME rejection on a definite 4xx (excluding 429). A 3xx/5xx/429 carrying
// the code stays ambiguous via createOutcomeAmbiguous, so a create that may have
// committed is not mislabeled a known duplicate.
func isDuplicateBudgetNameErr(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) &&
		isDefiniteClientError(ae) &&
		ae.hasErrorCode(errCodeDuplicateBudgetName)
}

// isDuplicateCampaignNameErr reports whether err is Google's CampaignError
// DUPLICATE_CAMPAIGN_NAME rejection on a definite 4xx (excluding 429) — the
// campaign-name analogue of isDuplicateBudgetNameErr (the two families use different
// codes).
func isDuplicateCampaignNameErr(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) &&
		isDefiniteClientError(ae) &&
		ae.hasErrorCode(errCodeDuplicateCampaignName)
}

// createOutcomeAmbiguous reports whether a failed MUTATING request MAY have been
// committed upstream (so a caller must reconcile/verify before retrying, to avoid a
// duplicate — :mutate has no idempotency key). A 5xx apiError or any transportError
// is ambiguous regardless of method; a 3xx is ambiguous only on a mutating method
// (a GET redirect is not a create). A 429 on a mutating call is ALSO ambiguous,
// whether or not doRequest retried it: the CREATE path passes idempotent=false and
// never retries (a throttled create may already have committed), while the status
// TOGGLE passes true and its bounded retries can still EXHAUST — in both cases a
// request reached Google, so the caller must reconcile rather than blind-retry. A definite 4xx (Google
// rejected it) and a pre-send error are NOT ambiguous. Mirrors the sibling clients.
func createOutcomeAmbiguous(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	if ae.StatusCode >= 500 || ae.StatusCode == http.StatusTooManyRequests {
		return true
	}
	return ae.StatusCode >= 300 && ae.StatusCode < 400 && isMutatingMethod(ae.Method)
}

// isMutatingMethod reports whether an HTTP method can create/modify server state,
// so a 3xx on it may hide a committed mutation. Mirrors the sibling clients.
func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// resourceID returns the trailing id segment of a Google Ads resourceName, e.g.
// "customers/123/campaigns/456" -> "456". Empty if the name is empty or malformed.
func resourceID(resourceName string) string {
	if resourceName == "" {
		return ""
	}
	i := strings.LastIndex(resourceName, "/")
	if i < 0 || i == len(resourceName)-1 {
		return ""
	}
	return resourceName[i+1:]
}

// campaignPreflight is everything CreateCampaign validates and computes BEFORE its first
// mutate. It exists as a type so the checks can have a second caller without being written
// twice — see ValidateCampaignInput.
type campaignPreflight struct {
	amountMicros int64
	budgetName   string
	campaignName string
	// identity is how this create recognises its own earlier attempt (#786): the identity
	// label and the pre-#786 campaign name, both empty on a create that has no label.
	identity         campaignIdentity
	finalURL         string
	adGroupName      string
	headlines        []string
	descriptions     []string
	keywords         []Keyword
	audienceSegments []string
	// campaignAudienceSegments are the validated Search campaign-level observed user lists
	// (#513); empty when none were asked for.
	campaignAudienceSegments []string
	// searchExcludedUserLists are the validated Search campaign-level user-list exclusions
	// (#762); empty when none were asked for, and on every other channel.
	searchExcludedUserLists []string
	// demandGenAudience is the validated Audience resource name for the Demand Gen ad
	// group's single `audience` criterion, empty when none was asked for. Checked here
	// for shape and for THIS account, because Google refuses a foreign customer id only
	// at the criteria mutate, after the budget. See validateDemandGenAudience.
	demandGenAudience string
	// demandGenDemographics is the Audience CreateDemandGenCampaign creates (or reuses)
	// before the budget for CampaignInput.DemandGenDemographics (#498); nil when unset.
	demandGenDemographics *demandGenDemographicPlan
	// geo is the whole resolved location intent — inclusions, exclusions and
	// proximity — with every country code already mapped to its Google geo target
	// constant id. Resolved during the preflight so an unmapped country code, a
	// contradictory include/exclude pair or an out-of-range radius fails BEFORE the
	// budget mutate, rather than after a paid campaign exists. See validateGeoPlan.
	geo geoPlan
	// criteria is the resolved non-location targeting intent — languages, ad
	// schedules, device bid modifiers and demographic exclusions — resolved here for
	// the same reason geo is: an unmapped language, an inverted schedule or an
	// out-of-range bid modifier must fail before anything is paid for. See
	// validateCriteriaPlan.
	criteria criteriaPlan
	// adGroupDemographics are the income-range and parental-status exclusions, and on
	// Display the age-range and gender exclusions too (#829), resolved here for the same
	// reason and attached to every ad group the cascade creates — on Search through each
	// adGroups entry, on Display directly. See validateAdGroupDemographicExclusions and
	// displayAdGroupDemographicExclusions.
	adGroupDemographics adGroupDemographicPlan
	// displayDemographics is the Display demographic targeting (#499), attached to every
	// Display ad group beside the exclusions above. See validateDisplayDemographics.
	displayDemographics adGroupDemographicTargetingPlan
	// assets are the validated ad extensions — sitelinks, callouts and structured
	// snippets — resolved here for the same reason the criteria are: an over-long
	// callout or a sitelink with no destination must fail before anything is paid
	// for. See validateAssetPlan.
	assets assetPlan
	// creative is the validated Demand Gen ad creative — image URLs, headlines,
	// descriptions and business name. Everything LOCALLY decidable is resolved here
	// with the rest; the image bytes themselves are fetched by the Demand Gen
	// cascade in a separate step that still runs before the budget mutate, because
	// whether a URL serves a 600x314 JPEG is not knowable from the string. See
	// validateDemandGenCreative and fetchDemandGenGroupImages.
	creative demandGenCreativePlan
	// demandGenSettings is every Demand Gen ad group's channel controls (G14), nil for all
	// channels and off Demand Gen. See validateDemandGenChannels.
	demandGenSettings *demandGenAdGroupSettings
	// demandGenGroups are the Demand Gen ad groups the cascade creates, each with its
	// Audience and its ads (#474), each ad an image or video creative — the single
	// campaign-level group when DemandGenAdGroups is empty, nil off Demand Gen. See
	// validateDemandGenAdGroups.
	demandGenGroups []demandGenGroupPlan
	// pmax is the validated Performance Max asset group — image URLs bucketed by
	// slot, the three text field types, the business name and the group's own name
	// and display paths. Resolved here with everything else for the same reason
	// creative is, and its image bytes are fetched by the Performance Max cascade in
	// the same pre-budget step. See validatePerformanceMaxCreative.
	pmax performanceMaxPlan
	// pmaxSignals are the validated asset group signals — search themes and at most one
	// audience — resolved here so an over-long theme or another account's audience is
	// refused before the budget mutate rather than at a mutate that runs after the asset
	// group exists. See validatePerformanceMaxSignals.
	pmaxSignals performanceMaxSignalPlan
	// video is the validated responsive video ad — YouTube video ids and the four
	// text field types. Resolved here with everything else, and unlike creative and
	// pmax it needs no later fetch step at all, because this channel holds no binary
	// assets. See validateVideoCreative.
	video videoCreativePlan
	// display is the validated responsive display ad — image URLs bucketed by slot,
	// the short headlines, the single long headline, the descriptions and the business
	// name. Resolved here with everything else, and like creative and pmax — but unlike
	// video — its image bytes are fetched by the Display cascade in the same pre-budget
	// step. See validateDisplayCreative and fetchDisplayGroupImages.
	display displayCreativePlan
	// displayTargeting is the validated Display audience segments and placement
	// exclusions, every resource name already checked against this account. Empty off
	// Display, where those inputs are refused. See validateDisplayTargeting.
	displayTargeting displayTargetingPlan
	// displayGroups are the Display ad groups the cascade creates, each with its audiences,
	// its user-list exclusions and its creative — the single campaign-level group when
	// DisplayAdGroups is empty, nil off Display. See validateDisplayAdGroups.
	displayGroups []displayGroupPlan
	// displayOptimizedTargeting is whether every Display ad group sends optimizedTargetingEnabled
	// true, and
	// pmaxFinalURLExpansion whether the Performance Max create opts IN to final-URL expansion
	// (#830). Both false by default, and false off their channel. See
	// validateGoogleChannelSettings.
	displayOptimizedTargeting bool
	pmaxFinalURLExpansion     bool
	// frequencyCaps is the Display or Demand Gen campaign's frequencyCaps (G13; Demand Gen behind
	// DemandGenFrequencyCap, C16 #1106), nil for no cap and on every other channel. See
	// validateFrequencyCap.
	frequencyCaps []frequencyCapEntry
	// tracking is the campaign's validated caller tracking (G34), zero for none. See
	// validateURLTracking.
	tracking trackingFields
	// searchAssets are the validated Search campaign assets (#477); their image bytes are
	// fetched by the Search cascade before the budget mutate. sharedNegativeLists are the
	// validated shared set resource names to attach. See search_assets.go and
	// shared_negative_lists.go.
	searchAssets        searchAssetPlan
	sharedNegativeLists []string
	// adGroups are the ad groups the cascade will create, always at least one. When
	// the caller asked for none, it holds exactly the single group the fields above
	// describe, so the cascade has one shape to walk rather than two. A duplicate
	// group name or a fourth ad in a group fails here, before the budget mutate —
	// discovering either mid-cascade strands the groups already created. See
	// validateAdGroupPlans.
	adGroups []adGroupPlan
	// negativeKeywords are the validated campaign-level exclusions, and cpcBidMicros
	// the validated ad-group bid already converted to micros (0 = unset). Both are
	// computed here, with everything else, so a bad exclusion or an out-of-range bid
	// fails before the budget mutate rather than after a paid campaign exists.
	negativeKeywords []Keyword
	cpcBidMicros     int64
	// pageFeed is the validated Performance Max page feed (C11, #1092), empty off PMax.
	pageFeed pageFeedPlan
	// bidding is the resolved bidding strategy, its target if it takes one, and the
	// conversion actions the campaign optimizes toward. Resolved here for the same
	// reason everything else is: an unknown strategy name or a conversion action
	// naming another account is rejected by Google AFTER the budget mutate, and a
	// target silently dropped by the wrong strategy is never rejected at all. See
	// validateBiddingPlan.
	bidding biddingPlan
	// startDateTime/endDateTime are the caller's YYYY-MM-DD flight window already
	// rendered into the 'yyyy-MM-dd HH:mm:ss' form campaignCreate sends; empty means
	// the corresponding field is omitted.
	startDateTime string
	endDateTime   string
}

// campaignDateRE pins the flight-window format BEFORE time.Parse sees it.
//
// time.Parse("2006-01-02", …) is more permissive than the layout suggests — it
// accepts single-digit months and days, so "2026-1-5" parses cleanly and would then
// be rendered back as a date the caller never wrote. The meta client pairs its own
// parse with exactly this kind of regex for the same reason.
var campaignDateRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// campaignDateOnlyLayout is the Go layout for the YYYY-MM-DD dates CampaignInput
// carries — the calendar-date half of what Google is sent, not the wire format.
const campaignDateOnlyLayout = "2006-01-02"

// validateFlightWindow validates the optional start/end dates and renders them into
// the 'yyyy-MM-dd HH:mm:ss' strings campaign.start_date_time/end_date_time take.
//
// Each date is independently optional: an empty one yields an empty string, which
// campaignCreate omits. The day boundaries are explicit — 00:00:00 for a start and
// 23:59:59 for an end — so a one-day window covers that whole day rather than
// collapsing to a zero-length instant at midnight.
//
// Only ONE cross-field rule is enforced, and only when both dates are present: the
// end must not be BEFORE the start. The same day on both sides is accepted on
// purpose — with the boundaries above it is a well-defined 24-hour flight, which is
// what a one-day event promo wants, and rejecting it would contradict the whole
// reason those boundaries are explicit.
//
// There is deliberately no "start date is in the past" check, which the meta client
// does have. Google interprets these in the ad ACCOUNT's timezone; this client does
// not know that timezone, so a UTC "today" would refuse a start date that is still
// today for an account several hours behind — refusing a create Google would have
// accepted.
func validateFlightWindow(startDate, endDate string) (startDateTime, endDateTime string, err error) {
	var start, end time.Time
	if startDate != "" {
		if !campaignDateRE.MatchString(startDate) {
			return "", "", fmt.Errorf("google-ads campaign start date %q is not in YYYY-MM-DD format", startDate)
		}
		start, err = time.Parse(campaignDateOnlyLayout, startDate)
		if err != nil {
			return "", "", fmt.Errorf("google-ads campaign start date %q is not a valid calendar date: %w", startDate, err)
		}
		startDateTime = startDate + " 00:00:00"
	}
	if endDate != "" {
		if !campaignDateRE.MatchString(endDate) {
			return "", "", fmt.Errorf("google-ads campaign end date %q is not in YYYY-MM-DD format", endDate)
		}
		end, err = time.Parse(campaignDateOnlyLayout, endDate)
		if err != nil {
			return "", "", fmt.Errorf("google-ads campaign end date %q is not a valid calendar date: %w", endDate, err)
		}
		endDateTime = endDate + " 23:59:59"
	}
	if startDate != "" && endDate != "" && end.Before(start) {
		return "", "", fmt.Errorf("google-ads campaign end date %s must not be before start date %s", endDate, startDate)
	}
	return startDateTime, endDateTime, nil
}

// flightWindowStep renders the flight window for the campaign-created step log.
//
// The step log is what an operator reconciles a campaign against the account with,
// so an omitted date is reported as the DEFAULT IT LEAVES IN PLACE rather than as a
// blank: "starts today" and "no end date" are Google's behaviour for an absent
// start_date_time/end_date_time, and a reader should not have to know that to
// interpret the line. The times are the account-timezone boundaries actually sent,
// not reformatted, so the line can be compared against the campaign directly.
func flightWindowStep(startDateTime, endDateTime string) string {
	start := "starts immediately (no start date set)"
	if startDateTime != "" {
		start = "starts " + startDateTime
	}
	end := "no end date"
	if endDateTime != "" {
		end = "ends " + endDateTime
	}
	return start + ", " + end + ", account timezone"
}

// ValidateCampaignInput runs exactly the input validation CreateCampaign runs before it
// touches Google, and reports the first failure. It mutates nothing and sends nothing.
//
// It exists for the ADOPTION path. A dispatch that finds an existing campaign by name
// returns before CreateCampaign is ever called, so without this the same input would be
// accepted or rejected depending on whether a same-name campaign happened to exist — a
// bad budget or an invalid registration URL would fail cleanly on a first dispatch and
// silently succeed on a retry. Validity is a property of the request; it cannot depend on
// hidden state at the far end.
//
// It delegates to the SAME helper CreateCampaign uses rather than repeating the checks,
// because a second copy would pass review once and drift on the next change to either.
func (c *Client) ValidateCampaignInput(in CampaignInput) error {
	return c.ValidateCampaignInputKind(CampaignKindSearch, in)
}

// ValidateCampaignInputKind is ValidateCampaignInput for a caller that already knows
// which channel the request is for. Prefer it: ValidateCampaignInput assumes Search.
//
// The kind is load-bearing now in a way it was not when this entry point was written.
// preflightCampaignKind used to take kind only to compose the name, so validating as
// Search was harmless for every channel. It now GATES refusals, and those refusals are
// PER CHANNEL rather than Search-versus-everything. Demand Gen refuses the widest set:
// proximity targeting, the demographic exclusions (it takes languages on its ad group,
// and ad schedules and device exclusions at the campaign level, #474), every extension
// asset but sitelinks, the ad-group list, the CPC bid, keywords, audience segments, and
// Display's custom audiences, custom affinities, user interests, placement and audience
// exclusions and ad-group list. Performance Max refuses only the half it genuinely cannot
// carry — non-zero device bid modifiers, gender exclusions, and age exclusions unless
// PMaxAgeExclusions (C10), plus the
// Search-only and Display-only targeting fields — and accepts proximity, languages, ad
// schedules, the sitelink, callout and structured-snippet extensions at the campaign
// level like Search (#461), and campaign negative keywords (C7). Video refuses the Search targeting fields (keywords, audience
// segments, the CPC bid, negative keywords, Search partners, the extension assets and the
// ad-group list) and Display's own audience lists, exclusions and ad-group list, because
// it carries its location and its other campaign criteria at the campaign level exactly
// as Search does. Display refuses the narrowest set of the four: the same Search fields
// minus audience segments, which it attaches with its own lists (#462), and with its own
// ad-group list in place of Search's (#475). (Each channel also refuses the other
// channels' creative fields, every channel but Demand Gen refuses DemandGenAudience, and
// every channel but Performance Max refuses the asset group signals.) So a Demand Gen
// request carrying one of the fields Demand Gen refuses validates clean as Search and is
// then refused by CreateDemandGenCampaign. On the create path that is merely a late
// error; on the ADOPTION path, which returns before any create runs, it is the exact
// defect this function exists to prevent: the same request accepted when a campaign
// happens to exist and refused when it does not.
//
// The ad-group income and parental-status exclusions (#473) cut across all of this:
// every channel but Search and Display refuses income ranges, and every channel but
// Display refuses parental status, Search included. The Search campaign assets and shared
// negative keyword lists (#477) are Search only: every other channel refuses both.
//
// Unknown kinds are not rejected here. The dispatch layer refuses an unrecognised
// channel before it reaches the client at all, and a kind this package does not know
// gates nothing — it simply gets the un-restricted Search treatment, which is the
// pre-existing behaviour and cannot refuse something upstream would have accepted,
// except where a guard names the channels it accepts.
func (c *Client) ValidateCampaignInputKind(kind string, in CampaignInput) error {
	_, err := c.preflightCampaignKind(kind, in)
	return err
}

// campaignKind is the name segment that distinguishes one channel's campaign from
// another's on the SAME brief. Google rejects a duplicate campaign name within an
// account, and (more importantly) two channels sharing a name are indistinguishable
// to anyone reconciling them by name after an ambiguous create.
// Exported because the DISPATCH layer must compose the same name this client will, before
// it calls a create: adoption looks a campaign up BY NAME, so a dispatch that composed the
// name itself from a local literal would look up a name the client never writes the moment
// the two drift. One definition, both callers.
const (
	CampaignKindSearch         = "Search Campaign"
	CampaignKindDemandGen      = "DemandGen Campaign"
	CampaignKindPerformanceMax = "PerformanceMax Campaign"
	// CampaignKindVideo is a Video (YouTube) campaign — advertisingChannelType VIDEO
	// with sub-type VIDEO_ACTION. See video.go for why the sub-type is pinned rather
	// than offered as an input.
	CampaignKindVideo = "Video Campaign"
	// CampaignKindDisplay is a standard Display campaign — advertisingChannelType
	// DISPLAY with NO sub-type. See display.go for why omitting the sub-type is a
	// choice rather than the oversight the Video constant above would suggest.
	CampaignKindDisplay = "Display Campaign"
)

// Unexported aliases retained so this package's own call sites read unchanged.
const (
	campaignKindSearch         = CampaignKindSearch
	campaignKindDemandGen      = CampaignKindDemandGen
	campaignKindPerformanceMax = CampaignKindPerformanceMax
	campaignKindVideo          = CampaignKindVideo
	campaignKindDisplay        = CampaignKindDisplay
)

// preflightCampaign validates the input and composes the names, for the given campaign
// KIND. The kind is a parameter rather than a constant because Demand Gen and Search are
// separate campaigns under one brief: composing both as "Search Campaign" made them
// collide upstream and become indistinguishable in a reconcile. The legacy Express path
// draws the same distinction (buildCampaignName(body, 'Search' | 'DemandGen')).
func (c *Client) preflightCampaign(in CampaignInput) (*campaignPreflight, error) {
	return c.preflightCampaignKind(campaignKindSearch, in)
}

// budgetKindFor returns the name segment distinguishing one channel's BUDGET from another's
// on the same brief. The mapping is deliberately ASYMMETRIC — Search keeps the bare "Budget"
// it has always used, and only Demand Gen gets a channel-specific one.
//
// The asymmetry is the point, not an oversight. A non-shared budget's name is this client's
// idempotency key: ComposeName is deterministic in the brief, so a retry recomposes the same
// name and Google refuses it with DUPLICATE_NAME, which the caller reports as
// already-exists rather than creating a second budget. Renaming SEARCH's budget would break
// that for every Search campaign already in flight — its budget is named the old way
// upstream, so a retry would compose a name that does NOT collide and would create a second
// budget for the same campaign. Demand Gen has no such history: nothing has been created
// under a Demand Gen budget name yet, so it is free to take a distinct one.
//
// Without this, both channels composed "LFX | Budget | <project> | <event> | <brief id>" —
// identical, because every other segment is the same for one brief. Demand Gen on a brief
// that already had a Search campaign therefore failed at the BUDGET step with DUPLICATE_NAME
// and never reached the campaign create at all.
func budgetKindFor(campaignKind string) string {
	switch campaignKind {
	case campaignKindDemandGen:
		return "DemandGen Budget"
	case campaignKindPerformanceMax:
		// Same reasoning as Demand Gen's, and it applies to every channel added after
		// Search: nothing has been created under this name yet, so it is free to take a
		// distinct one, and sharing Search's would make the two collide on one brief.
		return "PerformanceMax Budget"
	case campaignKindVideo:
		// Same reasoning again, and the same freedom: this channel has created nothing
		// yet, so a distinct segment costs nothing and keeps a Video campaign on a brief
		// that already has a Search one from colliding at the budget step.
		return "Video Budget"
	case campaignKindDisplay:
		// Same reasoning once more: this channel has created nothing yet, so a distinct
		// segment costs nothing and keeps a Display campaign on a brief that already has
		// a Search one from colliding at the budget step.
		return "Display Budget"
	default:
		return "Budget"
	}
}

// preflightCampaignKind runs every check a create makes before its first request, for one
// campaign kind.
//
// The connection's own account ids are checked first and returned as they are: a bad stored
// customer id is the connection's fault, not the operator's input. Every refusal after that is
// the operator's input, judged by this client's own rules before anything is sent, so it is
// marked operator-safe (#494): before that, all of them reached the job result as "platform
// campaign creation failed", including the ones that name the exact rule broken (a Performance
// Max create with no 60-character description failed in prod that way). Those validators quote
// caller values with %q, and WrapQuotedPreflightRefusal re-renders each quoted value through
// domain.CallerValue for the job result, so a URL or free text in one is withheld there.
func (c *Client) preflightCampaignKind(kind string, in CampaignInput) (*campaignPreflight, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	pf, err := c.preflightCampaignInput(kind, in)
	if err != nil {
		return nil, domain.WrapQuotedPreflightRefusal(err)
	}
	return pf, nil
}

// preflightCampaignInput is preflightCampaignKind's input checks, after the connection's
// account ids are known good. Every error it returns is a refusal of the caller's input raised
// before any request, and every caller value it formats is quoted (%q); keep both true, because
// preflightCampaignKind marks its errors operator-safe on that basis.
func (c *Client) preflightCampaignInput(kind string, in CampaignInput) (*campaignPreflight, error) {
	// Require BOTH attribution fields (mirrors the meta/twitter/reddit clients, which
	// require Project and EventName independently). Project is the canonical
	// attribution key the data pipeline parses out of the campaign name, so a campaign
	// with no Project segment is mis-attributed even if EventName is present.
	//
	// Validate the SANITIZED values, not the raw input: composeName only includes a
	// segment when its sanitizeNamePart is non-empty, so a delimiter-only value like
	// "|||" passes a raw TrimSpace check yet sanitizes to nothing — which would drop
	// the Project segment while still creating a paid budget/campaign. Checking the
	// sanitized value here keeps validation and composition consistent.
	if sanitizeNamePart(in.Project) == "" {
		return nil, fmt.Errorf("google-ads campaign requires a non-empty Project")
	}
	if sanitizeNamePart(in.EventName) == "" {
		return nil, fmt.Errorf("google-ads campaign requires a non-empty EventName")
	}
	// Validate the budget and compute amountMicros ONCE. Reject NaN/Inf explicitly
	// (NaN passes every ordered comparison, so `> 0`/`<= max` alone would let it
	// through and create a 0 budget), and reject anything that rounds to <= 0 micros
	// (a sub-micro budget like 0.0000001 is > 0 but converts to 0 amountMicros).
	amountMicros, err := ValidateBudgetMicros(in.Budget)
	if err != nil {
		return nil, err
	}

	budgetName := ComposeName(budgetKindFor(kind), in)
	campaignName := ComposeName(kind, in)
	identity, err := identityFor(kind, in)
	if err != nil {
		return nil, err
	}
	// utm_term on every final URL (#736) is this campaign's own name, as LinkedIn's is. Set
	// before the ad and asset URLs below are built, which both read it from in.
	in.utmTerm = utm.CampaignNameTerm(campaignName)
	// Budget name is limited in UTF-8 BYTES (len is the byte count); campaign name in
	// CHARACTERS (utf8.RuneCountInString). See maxBudgetNameBytes/maxCampaignNameRunes.
	if err := validateEntityName("budget", budgetName, len(budgetName), maxBudgetNameBytes, "UTF-8 bytes", nameFieldsToShorten(in)); err != nil {
		return nil, err
	}
	if err := validateEntityName("campaign", campaignName, utf8.RuneCountInString(campaignName), maxCampaignNameRunes, "characters", nameFieldsToShorten(in)); err != nil {
		return nil, err
	}
	// Responsive search ad display paths (#473) are refused off Search, as every Search-only
	// field is: only the Search cascade builds a responsive search ad. Refused here, before
	// precomputeAdGroupAdInputs validates them, so an off-Search caller hears about the
	// channel rather than a path length. Checked on the trimmed value, which is what
	// validateSearchAdPaths treats as unset.
	if (strings.TrimSpace(in.Path1) != "" || strings.TrimSpace(in.Path2) != "") && kind != campaignKindSearch {
		return nil, fmt.Errorf("google-ads: responsive search ad display paths are not supported on %s (only the Search cascade builds a responsive search ad; Performance Max takes its own in PerformanceMaxCreative.Path1/Path2); omit Path1 and Path2, or create a Search campaign", kind)
	}
	// Validate the ad-group/ad inputs (destination URL, ad copy, ad-group name,
	// keywords/audience segments) BEFORE the first (budget) mutate: a failure
	// here is purely local input validation, and surfacing it only after the
	// budget+campaign already committed (inside createAdGroupAndAd, which runs
	// last) would orphan a real paid campaign for what amounts to a bad
	// RegistrationURL, over-length name, or invalid targeting value.
	//
	// Top-level Headlines/Descriptions are Search's responsive search ad copy, judged only where
	// they can be sent (#441). Off Search they never are, and on Search they are not when every
	// requested ad group brings its own Ads, since each group's ads then replace them
	// (validateAdGroupPlans). Composing them there could refuse a create over copy nothing
	// sends. EventName is required above, so the defaults always compose.
	// Pins (G11) are refused off Search like the display paths: only the Search cascade builds a
	// responsive search ad, so a pin anywhere else would be validated and never sent.
	if (len(in.HeadlinePins) > 0 || len(in.DescriptionPins) > 0) && kind != campaignKindSearch {
		return nil, fmt.Errorf("google-ads: responsive search ad pins are not supported on %s (only the Search cascade builds a responsive search ad); omit HeadlinePins and DescriptionPins, or create a Search campaign", kind)
	}
	// The countdown headline (G12) is refused off Search for the same reason, and resolved once
	// here, before the budget mutate, so every ad below adds the same line.
	if in.HeadlineCountdown != nil && kind != campaignKindSearch {
		return nil, fmt.Errorf("google-ads: the countdown headline is not supported on %s (only the Search cascade builds a responsive search ad); omit HeadlineCountdown, or create a Search campaign", kind)
	}
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	if in.countdownHeadline, err = resolveHeadlineCountdown(in.HeadlineCountdown, now()); err != nil {
		return nil, err
	}
	adIn := in
	if kind != campaignKindSearch || everyAdGroupBringsAds(in.AdGroups) {
		// The pins go with the copy they name: unsent copy has nothing to pin.
		adIn.Headlines, adIn.Descriptions = nil, nil
		adIn.HeadlinePins, adIn.DescriptionPins = nil, nil
	}
	// Display's AudienceSegments are judged by validateDisplayTargeting below, not by the
	// Search validator here: its messages speak for Search, and it does not check the
	// account, which a Display segment must be on (#462).
	if kind == campaignKindDisplay {
		adIn.AudienceSegments = nil
	}
	finalURL, ad, adGroupName, keywords, audienceSegments, err := precomputeAdGroupAdInputs(adIn, utmMediumFor(kind))
	if err != nil {
		return nil, err
	}
	// Resolve geo BEFORE the first (budget) mutate, for the same reason as the ad-group
	// inputs above: an unmapped country code is pure local input validation, and refusing
	// it only after the budget and campaign have committed would orphan a real paid
	// campaign over a typo like "USA".
	geo, err := validateGeoPlan(kind, in)
	if err != nil {
		return nil, err
	}
	criteria, err := validateCriteriaPlan(kind, in)
	if err != nil {
		return nil, err
	}
	adGroupDemographics, err := validateAdGroupDemographicExclusions(kind, in)
	if err != nil {
		return nil, err
	}
	// After both exclusion plans, because an observed dimension covers every value of it
	// that is NOT excluded.
	observedDemographics, err := validateObservedDemographics(kind, in.ObservedDemographics, criteria, adGroupDemographics)
	if err != nil {
		return nil, err
	}
	// After both exclusion plans, because a value may not be targeted and excluded at once.
	displayDemographics, err := validateDisplayDemographics(kind, in.DisplayDemographics, criteria, adGroupDemographics)
	if err != nil {
		return nil, err
	}
	// Display's age and gender exclusions go on its ad groups, not its campaign (#829).
	// After validateDisplayDemographics, which reads them from the campaign plan.
	criteria, adGroupDemographics = displayAdGroupDemographicExclusions(kind, criteria, adGroupDemographics)
	assets, err := validateAssetPlan(kind, in)
	if err != nil {
		return nil, err
	}
	// The Demand Gen creative is the mirror of the extension assets above: refused
	// on Search for the same capability reason most of them are refused on Demand Gen. Only
	// its locally decidable half is settled here — counts, display widths, business
	// name, URL shape — so ValidateCampaignInputKind refuses exactly what the create
	// cascade refuses. The bytes are fetched by that cascade, still before the budget
	// mutate. See demandgen_creative.go.
	creative, err := validateDemandGenCreative(kind, in)
	if err != nil {
		return nil, err
	}
	// The Performance Max asset group is the same shape of check on the third
	// channel, and refuses off Performance Max exactly as the two above refuse off
	// theirs. Its image bytes are fetched by that cascade, still before the budget
	// mutate. See pmax_creative.go.
	pmax, err := validatePerformanceMaxCreative(kind, in)
	if err != nil {
		return nil, err
	}
	// The asset group's signals ride on the plan above: they are refused off Performance
	// Max, and refused on it when that plan creates no asset group to attach them to.
	pmaxSignals, err := validatePerformanceMaxSignals(kind, c.account.CustomerID, in, pmax.present)
	if err != nil {
		return nil, err
	}
	video, err := validateVideoCreative(kind, in)
	if err != nil {
		return nil, err
	}
	// The Demand Gen video ad (#460) is Demand Gen's second creative, refused off Demand
	// Gen like the rest and refused beside the image creative. See
	// demandgen_video_creative.go.
	demandGenVideo, err := validateDemandGenVideoCreative(kind, in)
	if err != nil {
		return nil, err
	}
	// The responsive display ad is the fifth of these, and refuses off Display exactly
	// as the four above refuse off their own channels. Its image bytes are fetched by
	// that cascade, still before the budget mutate. See display_creative.go.
	display, err := validateDisplayCreative(kind, in)
	if err != nil {
		return nil, err
	}
	// Display's audiences and placement exclusions (#462): refused off Display, and on
	// Display every resource name is checked for shape and for THIS account, because a
	// malformed one — or a foreign one, which is not expected to be accepted (not probed)
	// — would be refused only at a mutate that runs after the ad group exists.
	displayTargeting, err := validateDisplayTargeting(kind, c.account.CustomerID, in)
	if err != nil {
		return nil, err
	}
	// The three remaining inputs join the same pre-mutate block for the same
	// orphan-avoidance reason: each is purely local, and each would otherwise be
	// rejected by Google only at a mutate that runs after the budget and campaign have
	// committed — the negatives at a campaignCriteria:mutate two steps later, the bid
	// at the adGroups:mutate after that, and a malformed date at the campaign create
	// itself, which is already one paid resource too late.
	// REFUSED on Demand Gen rather than dropped, for the same reason the CPC bid below
	// is. The negatives are attached only by the Search and PMax cascades (createCampaignNegativeKeywords
	// and createPerformanceMaxNegativeKeywords, both over mutateCampaignNegativeKeywords);
	// CreateDemandGenCampaign never reads pf.negativeKeywords, so accepting the list
	// there would validate every term and then discard the lot — and the operator would
	// read "campaign created" and believe the exclusions are live while the campaign
	// keeps paying for exactly the queries they named. A silent drop is worse here than
	// anywhere else in this preflight precisely because the field's whole purpose is to
	// STOP spend. Every other input in this block Demand Gen cannot take already refuses
	// (proximity, demographic exclusions, every extension but sitelinks, the ad-group
	// list, the bid); this was the one that neither refused nor applied.
	//
	// The fence names the channels that ATTACH the list rather than the ones that do
	// not: the list is attached only by the Search cascade (createCampaignNegativeKeywords)
	// and, since C7, the Performance Max one (createPerformanceMaxNegativeKeywords; Google
	// allows up to 10,000 campaign negative keywords there), so the drop this refusal exists to prevent happens on every
	// other channel, and a fence naming one refused channel would silently admit the
	// next one added.
	if len(in.NegativeKeywords) > 0 && kind != campaignKindSearch && kind != campaignKindPerformanceMax {
		return nil, fmt.Errorf("google-ads: campaign-level negative keywords are not supported on %s (this client attaches them only on the Search cascade and, where the deployment enables it, the Performance Max one); omit NegativeKeywords, or create a Search campaign to exclude queries", kind)
	}
	negativeKeywords, err := validateNegativeKeywords(in.NegativeKeywords)
	if err != nil {
		return nil, err
	}
	// Shared lists (#477) are refused off Search and checked for this account here, before the
	// budget: Google refuses another customer's set only at the attach. Their TYPE needs a read,
	// so CreateCampaign checks it next (checkSharedNegativeKeywordListTypes, #548).
	sharedNegativeLists, err := validateSharedNegativeKeywordLists(
		kind, c.account.CustomerID, in.SharedNegativeKeywordLists)
	if err != nil {
		return nil, err
	}
	// The Search campaign assets (#477): refused off Search, locally checked here, fetched by
	// the Search cascade before the budget mutate.
	searchAssets, err := validateSearchAssets(kind, in)
	if err != nil {
		return nil, err
	}
	if err := validateGeoTargetType(in); err != nil {
		return nil, err
	}
	// Search partners are a Search network setting (#457): refused off Search, as the other
	// Search-only fields are, so asking for them never validates and then does nothing.
	if in.SearchPartners && kind != campaignKindSearch {
		return nil, fmt.Errorf("google-ads: Search partners are not supported on %s (the Search partner network is a Search campaign setting); omit SearchPartners, or create a Search campaign", kind)
	}
	// The bid is REFUSED on Demand Gen rather than dropped. demandGenAdGroupCreate has
	// no cpcBidMicros field and demandgen.go never reads this value, so accepting the
	// bid there would validate it, convert it, and then silently discard it — the same
	// defect LFXV2-3283 fixed for geo, and the reason every other Search-only input in
	// this preflight refuses instead of ignoring. The refusal costs nothing upstream:
	// Demand Gen has no manual CPC strategy here (demandGenBiddingStrategies), so no bid
	// supplied here could ever have reached a Google call that wanted it.
	// Widened from a Demand Gen test to every non-Search channel for the same reason
	// the negatives above were: no other channel's payload carries an ad-group bid, and
	// none of them has manual bidding at all (except Display under C9, below), so accepting a
	// bid there would validate a number and then discard it.
	// Display under manual CPC (C9) is the one other channel that sends the bid, on each ad
	// group; whether the strategy is manual CPC is the bidding plan's check below.
	// A per-group Display bid is fenced here too, so a flag-off caller hears the flag rather
	// than the bidding plan's "use manual-cpc", which the flag would then refuse.
	if (in.CPCBid != 0 || displayAdGroupsCarryCPCBid(in.DisplayAdGroups)) && kind != campaignKindSearch && (kind != campaignKindDisplay || !in.DisplayManualCPC) {
		if kind == campaignKindDisplay {
			return nil, fmt.Errorf("google-ads: a CPC bid is not supported on %s on this deployment (manual CPC on Display is off: GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED); omit CPCBid and every DisplayAdGroups CPCBid, or create a Search campaign for manual bidding", kind)
		}
		return nil, fmt.Errorf("google-ads: a CPC bid is not supported on %s (only Search bids manually here, and Display where the deployment enables manual CPC; the other channels have no manual bidding strategy and their ad-group payloads carry no bid); omit CPCBid, or create a Search campaign for manual bidding", kind)
	}
	cpcBidMicros, err := validateCPCBid(in.CPCBid)
	if err != nil {
		return nil, err
	}
	// A viewable CPM bid (C27 part 2) is Display's alone, and only while the deployment enables
	// it; fenced here, campaign and group alike, so a flag-off caller hears the flag rather than
	// the bidding plan's "use manual-cpm", which the flag would then refuse.
	if (in.CPMBid != 0 || displayAdGroupsCarryCPMBid(in.DisplayAdGroups)) && (kind != campaignKindDisplay || !in.DisplayViewableCPM) {
		if kind == campaignKindDisplay {
			return nil, fmt.Errorf("google-ads: a CPM bid is not supported on %s on this deployment (viewable CPM on Display is off: GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED); omit cpmBid and every displayAdGroups cpmBid", kind)
		}
		return nil, fmt.Errorf("google-ads: a CPM bid is not supported on %s (viewable CPM is a Display strategy); omit cpmBid", kind)
	}
	cpmBidMicros, err := validateCPMBid(in.CPMBid)
	if err != nil {
		return nil, err
	}
	// Each Display group's own bid is range-checked here too, before the bidding plan, so a
	// range error comes before a strategy one as for the campaign bid; validateDisplayAdGroups
	// converts it again when it builds the group plan.
	for i, g := range in.DisplayAdGroups {
		if _, err := validateCPCBid(g.CPCBid); err != nil {
			return nil, fmt.Errorf("google-ads: Display ad group %d: %w", i+1, err)
		}
		if _, err := validateCPMBid(g.CPMBid); err != nil {
			return nil, fmt.Errorf("google-ads: Display ad group %d: %w", i+1, err)
		}
	}
	// Ad-group keywords are REFUSED on every non-Search channel, and audience segments on
	// every channel but Search and Display, for the same reason the fences above are;
	// they were the last pair in this preflight that still validated and then dropped.
	// createAdGroupTargeting is called only from createAdGroupAndAd, which is on
	// CreateCampaign's Search cascade; CreateDemandGenCampaign and
	// CreatePerformanceMaxCampaign never read
	// pf.keywords/pf.audienceSegments — Demand Gen has no keyword criteria and its
	// audience-grouped ad group refuses a user list (it gets location, language and one
	// Audience criterion instead), and Performance Max has no ad group to hang them on.
	// Accepting them there would check every term and resource name and then discard
	// the lot, leaving an operator who named an audience believing their campaign is
	// targeted when it is not.
	// `!= campaignKindSearch` rather than a per-channel list, for the same reason: the
	// drop is a property of not being on the Search cascade, so a fence naming one
	// channel would silently admit the next one added.
	//
	// Display is the one exception for audience segments (#462), and it needs no clause
	// here: on Display adIn.AudienceSegments was cleared above, so audienceSegments is
	// empty by construction and the list is judged — and attached — by the Display path
	// instead (validateDisplayTargeting, createDisplayAudienceCriteria).
	if len(keywords) > 0 && kind != campaignKindSearch {
		return nil, fmt.Errorf("google-ads: ad-group keywords are not supported on %s (this client attaches keyword criteria only on the Search cascade); omit Keywords, or create a Search campaign to target queries", kind)
	}
	// Demand Gen gets its own sentence, because there the refusal is Google's rather than
	// this client's: a Demand Gen ad group is AUDIENCE-GROUPED, and Google refuses a user
	// list attached to it directly, with or without useAudienceGrouped=false
	// (CANNOT_ADD_AUDIENCE_SEGMENT_CRITERION_WHEN_AUDIENCE_GROUPED_IS_SET — verified by a
	// validateOnly probe on 2026-11-03). The segments have to sit inside an Audience, which the caller
	// references through DemandGenAudience, so the message names that field.
	if len(audienceSegments) > 0 && kind == campaignKindDemandGen {
		return nil, fmt.Errorf("google-ads: audience segments are not supported on %s (a Demand Gen ad group is audience-grouped, so Google refuses a user list attached to it directly); omit AudienceSegments, and set DemandGenAudience to an existing customers/<id>/audiences/<id> Audience that contains the segments", kind)
	}
	if len(audienceSegments) > 0 && kind != campaignKindSearch {
		return nil, fmt.Errorf("google-ads: audience segments are not supported on %s (this client attaches audience criteria only on the Search and Display cascades); omit AudienceSegments, or create a Search or Display campaign to target audiences", kind)
	}
	// The Demand Gen Audience is the converse of the fence above: Demand Gen only, refused
	// on every other channel, and checked against THIS account before any request.
	demandGenAudience, err := validateDemandGenAudience(kind, c.account.CustomerID, in.DemandGenAudience)
	if err != nil {
		return nil, err
	}
	// Search's campaign-level observed user lists (#513), checked against THIS account like
	// the Demand Gen Audience above, before any request.
	campaignAudienceSegments, err := validateCampaignAudienceSegments(kind, c.account.CustomerID, in)
	if err != nil {
		return nil, err
	}
	// Search's campaign-level user-list exclusions (#762), under the same account rule.
	searchExcludedUserLists, err := validateSearchExcludedUserLists(kind, c.account.CustomerID, in)
	if err != nil {
		return nil, err
	}
	// AFTER validateCPCBid, because the bidding plan refuses a CPC bid under an
	// automated strategy and the caller is better served by hearing that their bid is
	// out of range than that it is incompatible with a strategy they would then fix
	// only to meet the range error on the next attempt.
	bidding, err := validateBiddingPlan(kind, c.account.CustomerID, in)
	if err != nil {
		return nil, err
	}
	startDateTime, endDateTime, err := validateFlightWindow(in.StartDate, in.EndDate)
	if err != nil {
		return nil, err
	}
	if err := validateTotalBudget(kind, in.LifetimeBudget, in.StartDate, in.EndDate); err != nil {
		return nil, err
	}
	// The ad group list is resolved LAST of the pre-mutate block because it is the
	// only validator that needs other preflight results: every per-group fallback
	// — the composed name, the bid, the keywords, the audiences, the ad copy —
	// comes from the single group the campaign-level fields already produced, so
	// "inherit" means exactly what the single-group path would have done.
	adGroups, err := validateAdGroupPlans(kind, in, adGroupPlan{
		name:             adGroupName,
		cpcBidMicros:     cpcBidMicros,
		keywords:         keywords,
		audienceSegments: audienceSegments,
		ads:              []adPlan{ad},
	})
	if err != nil {
		return nil, err
	}
	// The C26 segments (#1091) must be on this campaign's own account, as Display's are: a
	// foreign custom audience would be refused only at the adGroupCriteria:mutate, after the
	// budget, campaign and ad group exist. Every group's list, the inherited one included.
	for _, g := range adGroups {
		if err := refuseForeignSearchSegments(c.account.CustomerID, g.name, g.audienceSegments); err != nil {
			return nil, err
		}
	}
	// The income/parental exclusions apply to every ad group, so each plan carries them
	// into its own criteria mutate.
	for i := range adGroups {
		adGroups[i].demographics = adGroupDemographics
		adGroups[i].observed = observedDemographics
	}
	// The Demand Gen ad groups (#460): the single group the campaign-level fields above
	// describe, named by DemandGenAdGroupName when set (#781), or the caller's named list.
	// After every validator it draws on.
	demandGenGroupName, err := demandGenSingleGroupName(kind, in)
	if err != nil {
		return nil, err
	}
	demandGenGroups, err := validateDemandGenAdGroups(kind, c.account.CustomerID, in, demandGenGroupPlan{
		name:     demandGenGroupName,
		audience: demandGenAudience,
		ads:      singleDemandGenAd(demandGenGroupName, creative, demandGenVideo),
	})
	if err != nil {
		return nil, err
	}
	// The Demand Gen channel controls (G14), after the ad groups because the image-ad check
	// reads each group's ads.
	demandGenSettings, err := validateDemandGenChannels(kind, in.DemandGenChannels, demandGenGroups)
	if err != nil {
		return nil, err
	}
	// The Demand Gen demographic Audience (#498), after the ad groups so its refusals of a
	// group's own Audience come after that group's own checks.
	demandGenDemographics, err := validateDemandGenDemographics(kind, c.account.CustomerID, campaignName, in)
	if err != nil {
		return nil, err
	}
	// Each Demand Gen ad group's own demographic Audience (#518), after the campaign-level one
	// so a refusal of the two together is the campaign-level field's.
	if err := validateDemandGenGroupDemographics(c.account.CustomerID, campaignName, in, demandGenGroups); err != nil {
		return nil, err
	}
	// The Display ad groups (#475): the single group the campaign-level creative and
	// audience lists describe, named by DisplayAdGroupName when set (#810), or the caller's
	// named list. After every validator it draws on, like the Search and Demand Gen lists
	// above.
	displayGroupName, err := displaySingleGroupName(kind, in)
	if err != nil {
		return nil, err
	}
	if err := validateGoogleChannelSettings(kind, in); err != nil {
		return nil, err
	}
	pageFeed, err := validatePerformanceMaxPageFeed(kind, in)
	if err != nil {
		return nil, err
	}
	frequencyCaps, err := validateFrequencyCap(kind, in.FrequencyCap, in.DemandGenFrequencyCap)
	if err != nil {
		return nil, err
	}
	tracking, err := validateURLTracking(in.Tracking)
	if err != nil {
		return nil, err
	}
	displayGroups, err := validateDisplayAdGroups(kind, c.account.CustomerID, in, displayGroupPlan{
		name: displayGroupName,
		targeting: displayTargetingPlan{
			userLists:         displayTargeting.userLists,
			customAudiences:   displayTargeting.customAudiences,
			customAffinities:  displayTargeting.customAffinities,
			userInterests:     displayTargeting.userInterests,
			combinedAudiences: displayTargeting.combinedAudiences,
			placements:        displayTargeting.placements,
			topics:            displayTargeting.topics,
			contentKeywords:   displayTargeting.contentKeywords,
		},
		creative:     display,
		cpcBidMicros: cpcBidMicros,
		cpmBidMicros: cpmBidMicros,
	}, displayTargeting.excludedUserLists)
	if err != nil {
		return nil, err
	}
	// Display under manual CPC (C9) REQUIRES a bid on every ad group: a manual-CPC group with
	// no cpcBidMicros would serve on whatever Google defaults to, a number nobody supplied.
	// Refused here, before the budget, rather than defaulted.
	if kind == campaignKindDisplay && bidding.strategy == biddingManualCPC {
		for _, g := range displayGroups {
			if g.cpcBidMicros == 0 {
				return nil, fmt.Errorf("google-ads: Display ad group %q has no CPC bid, which the %q bidding strategy requires; set CPCBid, or the group's own CPCBid", g.name, biddingManualCPC)
			}
		}
	}
	// Viewable CPM (C27 part 2) REQUIRES a bid on every ad group for the same reason.
	if kind == campaignKindDisplay && bidding.strategy == biddingManualCPM {
		for _, g := range displayGroups {
			if g.cpmBidMicros == 0 {
				return nil, fmt.Errorf("google-ads: Display ad group %q has no CPM bid, which the %q bidding strategy requires; set cpmBid, or the group's own cpmBid", g.name, biddingManualCPM)
			}
		}
	}
	return &campaignPreflight{
		amountMicros:              amountMicros,
		budgetName:                budgetName,
		campaignName:              campaignName,
		identity:                  identity,
		finalURL:                  finalURL,
		adGroupName:               adGroupName,
		headlines:                 ad.headlines,
		descriptions:              ad.descriptions,
		keywords:                  keywords,
		audienceSegments:          audienceSegments,
		demandGenAudience:         demandGenAudience,
		campaignAudienceSegments:  campaignAudienceSegments,
		searchExcludedUserLists:   searchExcludedUserLists,
		demandGenGroups:           demandGenGroups,
		demandGenSettings:         demandGenSettings,
		geo:                       geo,
		criteria:                  criteria,
		adGroupDemographics:       adGroupDemographics,
		displayDemographics:       displayDemographics,
		assets:                    assets,
		creative:                  creative,
		pmax:                      pmax,
		pmaxSignals:               pmaxSignals,
		video:                     video,
		display:                   display,
		displayTargeting:          displayTargeting,
		displayGroups:             displayGroups,
		displayOptimizedTargeting: in.DisplayOptimizedTargeting,
		pmaxFinalURLExpansion:     in.PerformanceMaxFinalURLExpansion,
		frequencyCaps:             frequencyCaps,
		tracking:                  tracking,
		searchAssets:              searchAssets,
		sharedNegativeLists:       sharedNegativeLists,
		adGroups:                  adGroups,
		negativeKeywords:          negativeKeywords,
		cpcBidMicros:              cpcBidMicros,
		pageFeed:                  pageFeed,
		bidding:                   bidding,
		startDateTime:             startDateTime,
		endDateTime:               endDateTime,

		demandGenDemographics: demandGenDemographics,
	}, nil
}

// CreateCampaign creates a PAUSED Google Ads search campaign as a four-resource
// cascade: a non-shared campaign budget, a campaign referencing that budget, an ad
// group under the campaign, and a responsive search ad in that ad group. Everything
// is created PAUSED so nothing serves until a human enables it.
//
// Each stage may leave a PARTIAL result: the returned *CampaignResult is populated
// as far as the cascade got, and past the campaign stage a failure is returned
// ALONGSIDE a non-nil result rather than as (nil, err), so the caller can record
// what exists upstream. See the ad group/ad stage below for that contract.
//
// Because :mutate has no idempotency key, every failure is classified by whether
// the request may have committed upstream (createOutcomeAmbiguous). An ambiguous
// budget/campaign failure — a mutating 3xx/5xx or a transport error, or a 2xx with
// no resourceName — is reported UNCONFIRMED (verify before retrying) rather than a
// clean failure, and once the budget exists its id is returned in a partial result
// so the orphan is reconcilable. A definite 4xx means only THAT mutate was rejected,
// NOT that nothing was created: a 4xx on the SECOND (campaign) mutate still leaves
// the budget from the FIRST mutate committed, and the returned partial result
// carries that budget id so the caller can reconcile the orphan. (Only a 4xx on the
// first/budget mutate means nothing was created.) A DUPLICATE_NAME 4xx on a retry
// with a stable NameSuffix is surfaced as UNCONFIRMED-already-exists (the resource
// likely exists from a prior attempt; reconcile by name rather than treating it as
// created here).
func (c *Client) CreateCampaign(ctx context.Context, in CampaignInput) (*CampaignResult, error) {
	pf, err := c.preflightCampaign(in)
	if err != nil {
		return nil, err
	}
	// The shared negative keyword lists' types (#548): one read-only query, before the image
	// fetch and the budget mutate, so a list that is not an ENABLED NEGATIVE_KEYWORDS set of
	// this account is refused with nothing created. Google itself accepts a NEGATIVE_PLACEMENTS
	// or BRANDS set in the attach (#536), so this is the only place it is caught.
	if err := c.checkSharedNegativeKeywordListTypes(ctx, pf.sharedNegativeLists); err != nil {
		return nil, err
	}
	// The Search campaign asset images (#477) are fetched BEFORE the first mutate, in one
	// bounded pass, as Display, Demand Gen and Performance Max fetch theirs: a 404, an
	// over-sized file or a non-square image costs an error and nothing else.
	searchImages, err := c.fetchSearchAssetImages(ctx, pf.searchAssets)
	if err != nil {
		return nil, imageFetchRefusal(ctx, err) // pre-create: nothing was sent
	}
	amountMicros, budgetName, campaignName := pf.amountMicros, pf.budgetName, pf.campaignName
	// The ad group, its bid, its copy and its targeting are no longer read
	// individually here: validateAdGroupPlans has already folded them into
	// pf.adGroups as the first (and, absent CampaignInput.AdGroups, only) group,
	// and the cascade walks that list rather than the scalars.
	finalURL := pf.finalURL
	geo := pf.geo
	negativeKeywords := pf.negativeKeywords
	startDateTime, endDateTime := pf.startDateTime, pf.endDateTime

	var steps []string
	googleAdsURL := "https://ads.google.com/aw/campaigns?ocid=" + c.account.CustomerID

	// campaignNamePartial carries BOTH deterministic names (no ids yet) so an
	// ambiguous/duplicate budget or campaign create is reconcilable by name rather
	// than discarded. CampaignBudgetName is the reliable reconcile key ONLY for a
	// PRE-ATTACHMENT (budget-stage) failure — before the campaign attaches, the budget
	// carries `budgetName`. Once the campaign attaches, a non-shared
	// (explicitlyShared=false) budget's name SYNCHRONIZES to the campaign name, so at a
	// campaign-stage ambiguous failure the budget's current name is unknown (it may be
	// campaignName). That is why the budget-stage partial (`budgetPartial`) also carries
	// CampaignBudgetID: past attachment, reconcile the budget by ID, not name. Mirrors
	// the meta/twitter name-only partials.
	campaignNamePartial := func() *CampaignResult {
		return &CampaignResult{
			Platform:     platformGoogleAds,
			AccountLabel: c.account.Label,
			// Stamped on the PARTIAL, not just the success result: every returned result —
			// including every ambiguous/duplicate partial — descends from this closure, so a
			// caller reconciling a possibly-created campaign knows which account to look in.
			CustomerID:         c.account.CustomerID,
			CampaignName:       campaignName,
			CampaignBudgetName: budgetName,
			GoogleAdsURL:       googleAdsURL,
			Steps:              steps,
		}
	}

	// If the caller's context is ALREADY cancelled/expired before the first mutate,
	// nothing has been sent — return a clean (nil, err) rather than firing the request.
	// doRequest would otherwise fail inside httpClient.Do and classify it as an
	// ambiguous transportError → UNCONFIRMED, wrongly implying the budget MIGHT exist.
	// (This is only observable when the OAuth token is already cached: with no cached
	// token the token fetch surfaces the ctx error pre-send anyway, but the cached-token
	// path reaches httpClient.Do directly, so guard it explicitly here.)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("google-ads campaign creation aborted before any request (context already done): %w", ctxErr)
	}

	// Before the first write: a campaign of this name already in the account means a retry
	// of a create that got past the campaign step, and the budget create below would succeed
	// and orphan a second budget (#540). See refuseIfCampaignExists.
	r, err := c.refuseIfCampaignExists(ctx, "search", campaignName, pf.identity, campaignNamePartial)
	if err != nil {
		return r, err
	}

	// Step 1: create the campaign budget.
	shared := false
	budgetReq := mutateRequest{Operations: []mutateOperation{{Create: campaignBudgetCreate{
		Name:             budgetName,
		AmountMicros:     amountMicros,
		DeliveryMethod:   "STANDARD",
		ExplicitlyShared: &shared,
	}.withTotal(in.LifetimeBudget)}}}
	budgetPath := c.customerPath("campaignBudgets:mutate")
	budgetResp, err := c.doRequest(ctx, http.MethodPost, budgetPath, budgetReq, false)
	// The arms are a single switch rather than `if err != nil { switch }` so the
	// DUPLICATE_NAME arm can resolve to a usable budget instead of only to an error; see
	// reuseBudgetAfterDuplicateName.
	var budgetResource, budgetID string
	switch {
	case err == nil:
		// A 2xx with no/malformed resourceName is a malformed success: the budget WAS
		// created and only its id is lost, so budgetFromCreateResponse goes and finds it
		// rather than dead-ending on an orphan nobody can see. A total budget is refused
		// instead (budgetFromTotalCreateResponse).
		var recovered string
		budgetResource, budgetID, recovered, err = c.budgetFromTotalCreateResponse(ctx, "campaign", budgetName, amountMicros, budgetResp, in.LifetimeBudget)
		if err != nil {
			return campaignNamePartial(), err
		}
		steps = append(steps, fmt.Sprintf("Campaign budget created: %s (%s in account currency, STANDARD delivery, non-shared)", budgetID, budgetAmountLabel(in.Budget, in.LifetimeBudget)))
		if recovered != "" {
			steps = append(steps, recovered)
		}
	case isDuplicateBudgetNameErr(err):
		// A retry with a stable NameSuffix hit a name that already exists: the budget was
		// (almost certainly) created by a prior attempt whose campaign step failed. If it
		// can be PROVED to be that orphan — ours, non-shared, unattached, same shape — the
		// campaign attaches to it, which is the only way a brief in this state can ever be
		// dispatched again: a non-shared budget with no campaign on it has no Google Ads UI
		// surface the operator could delete it from. Anything short of proof keeps the
		// original refusal, with the reason the reuse was declined carried in it.
		resource, id, reuseSteps, reuseErr := c.reuseBudgetForCreate(ctx, budgetName, amountMicros, in.Budget, in.LifetimeBudget)
		if reuseErr != nil {
			// BOTH errors are wrapped, and the DUPLICATE_NAME refusal goes FIRST
			// because that order is load-bearing: isDuplicateBudgetNameErr (and every
			// other errors.As predicate) stops at the FIRST *apiError in the chain, so
			// wrapping the reuse failure ahead of it would let an apiError from the
			// lookup READ shadow the duplicate code and cost this failure its precise
			// create-outcome token. carriesUnconfirmedWrite searches the whole chain,
			// so the reuse side is still read for a write that may have landed.
			return campaignNamePartial(), fmt.Errorf("google-ads campaign budget %q already exists (DUPLICATE_NAME): %w — and could not be safely reused: %w — a prior attempt likely created it; verify in Google Ads before retrying", budgetName, err, reuseErr)
		}
		budgetResource, budgetID = resource, id
		steps = append(steps, reuseSteps...)
	case createOutcomeAmbiguous(err):
		// Resolved against the account rather than reported as unknown — see
		// ambiguousBudgetCreateOutcome; every channel takes this arm identically.
		return c.ambiguousBudgetCreateOutcome(ctx, "campaign", budgetName, campaignNamePartial, err)
	default:
		return nil, fmt.Errorf("google-ads campaign budget creation failed: %w", err)
	}

	// budgetPartial carries this brief's budget id — created by this attempt, or adopted
	// after a DUPLICATE_NAME — plus the campaign name, so an ambiguous/failed CAMPAIGN
	// create leaves the budget reconcilable, not orphaned anonymously.
	budgetPartial := func() *CampaignResult {
		r := campaignNamePartial()
		r.CampaignBudgetID = budgetID
		return r
	}

	// The budget is now committed. If the caller's context has already been
	// cancelled/timed out, do NOT fire the campaign :mutate — surface the created
	// budget as a reconcilable partial + UNCONFIRMED, so a retry reconciles the
	// orphan budget by name rather than blind-proceeding on a dead context.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return budgetPartial(), fmt.Errorf("google-ads campaign creation aborted after budget %s was created or reused (context done before campaign create; the budget may need reconciling): %w", budgetID, ctxErr)
	}

	// Step 2: create the campaign referencing the budget.
	campaignCreateVal := campaignCreate{
		Name:                           campaignName,
		Status:                         "PAUSED",
		AdvertisingChannelType:         advertisingChannelSearch,
		CampaignBudget:                 budgetResource,
		ContainsEuPoliticalAdvertising: euPoliticalAdvertisingNo,
		NetworkSettings:                networkSettings{TargetGoogleSearch: true, TargetSearchNetwork: in.SearchPartners},
		// Always set, not only when geo targets are supplied: an untargeted campaign is
		// unaffected (there are no location criteria for it to qualify), and a campaign that
		// gains criteria later — by adoption, or by a human adding them in the Google Ads UI —
		// then restricts by presence rather than silently reverting to the permissive default.
		// PRESENCE_OR_INTEREST only when the caller asked for it (CampaignInput.GeoTargetType).
		GeoTargetTypeSetting: geoTargetTypeSetting{PositiveGeoTargetType: in.positiveGeoTargetType()},
		// Resolved in the preflight. With no BiddingStrategy supplied this is
		// `manualCpc:{}` and nothing else — the exact payload this create sent before
		// the strategy was selectable.
		biddingFields:  pf.bidding.fields(),
		trackingFields: pf.tracking,
		// Both omitempty: an empty string here is "the caller gave no such date", and the
		// field disappears rather than being sent empty — which Google rejects outright.
		StartDateTime: startDateTime,
		EndDateTime:   endDateTime,
	}
	// Campaign-level observed user lists (#513) need the campaign's own AUDIENCE bidOnly, or
	// Google's restrictive default would narrow delivery to the lists alone.
	if len(pf.campaignAudienceSegments) > 0 {
		campaignCreateVal.TargetingSetting = campaignAudienceTargetingSetting()
	}
	campaignReq := mutateRequest{Operations: []mutateOperation{{Create: campaignCreateVal}}}
	campaignPath := c.customerPath("campaigns:mutate")
	campaignResp, err := c.doRequest(ctx, http.MethodPost, campaignPath, campaignReq, false)
	if err != nil {
		switch {
		case isDuplicateCampaignNameErr(err):
			return budgetPartial(), fmt.Errorf("google-ads campaign %q already exists (DUPLICATE_CAMPAIGN_NAME; budget %s in place) — %s: %w", campaignName, budgetID, duplicateCampaignNameHint(pf.identity), err)
		case createOutcomeAmbiguous(err):
			return budgetPartial(), fmt.Errorf("google-ads campaign creation UNCONFIRMED (budget %s in place; campaign %q may exist — verify in Google Ads before retrying): %w", budgetID, campaignName, err)
		default:
			return budgetPartial(), fmt.Errorf("google-ads campaign creation failed (budget %s in place): %w", budgetID, err)
		}
	}
	campaignResource, campaignID, err := firstResourceName(campaignResp)
	if err != nil {
		return budgetPartial(), fmt.Errorf("google-ads campaign creation UNCONFIRMED (budget %s in place; 2xx with no/malformed resource name — a campaign may exist; verify in Google Ads before retrying): %w", budgetID, err)
	}
	// Validate that the campaign resource is in the exact current-account campaign shape
	// before forwarding it to createAdGroupAndAd. A malformed 2xx such as
	// customers/1234567890/adGroups/222 would be treated as a confirmed campaign and
	// only fail after the real campaign has been created, persisting an untrustworthy ID.
	if err := c.validateCampaignResource(campaignResource); err != nil {
		return budgetPartial(), fmt.Errorf("google-ads campaign creation UNCONFIRMED (budget %s in place; malformed campaign resource name %q — verify in Google Ads before retrying): %w", budgetID, campaignResource, err)
	}
	// The strategy is named from the PLAN, not from a literal: a step line that said
	// "manual CPC" on a campaign created with maximize-conversions would be the only
	// record of the bid an operator ever reads, and it would be wrong.
	steps = append(steps, fmt.Sprintf("Campaign created: %s (PAUSED, SEARCH, %s, %s)", campaignID, pf.bidding.describe(), flightWindowStep(startDateTime, endDateTime)))
	if line := trackingStep(pf.tracking); line != "" {
		steps = append(steps, line)
	}

	res := budgetPartial()
	res.CampaignID = campaignID
	res.Steps = steps

	// The identity label (#786), first after the campaign: the step that makes a convention-named
	// campaign recognisably this brief and slot's own. A failure returns the campaign as a partial
	// with nothing else built on it. See labelCreatedCampaign.
	if labelStep, labelErr := c.labelCreatedCampaign(ctx, "search", campaignResource, campaignID, pf.identity); labelErr != nil {
		return res, labelErr
	} else if labelStep != "" {
		steps = append(steps, labelStep)
		res.Steps = steps
	}

	// The campaign-level conversion goal (#436), first of the post-create steps so a failure
	// leaves as little built on the campaign as possible. Same partial-result contract as geo.
	goalStep, goalErr := c.applyCampaignConversionGoal(ctx, campaignID, pf.bidding)
	if goalErr != nil {
		return res, goalErr
	}
	if goalStep != "" {
		steps = append(steps, goalStep)
		res.Steps = steps
	}

	// Location criteria go on the CAMPAIGN for Search (Demand Gen differs — see
	// geo.go). Attached here, immediately after the campaign create and BEFORE the
	// ad group, so a geo failure surfaces with as little built on top of it as
	// possible. Like every step past the campaign create, a failure is returned
	// ALONGSIDE the non-nil res: the campaign exists and is PAUSED either way.
	if !geo.empty() {
		geoIDs, geoErr := c.createCampaignGeoTargeting(ctx, campaignResource, campaignID, geo)
		if geoErr != nil {
			return res, geoErr
		}
		res.GeoCriterionIDs = geoIDs
		steps = append(steps, fmt.Sprintf("Geo targeting applied: %d location criteria (%s)", len(geoIDs), geoStep(in, geo)))
		res.Steps = steps
	}

	// Negative keywords are campaign-level criteria, so they are attached here —
	// after geo, still before the ad group — for the same reason geo is: the less
	// that has been built on top of a failure, the easier it is to reconcile. Same
	// partial-result contract as every step past the campaign create.
	if len(negativeKeywords) > 0 {
		negIDs, negErr := c.createCampaignNegativeKeywords(ctx, campaignResource, campaignID, negativeKeywords)
		if negErr != nil {
			return res, negErr
		}
		res.NegativeKeywordCriteriaIDs = negIDs
		steps = append(steps, fmt.Sprintf("Negative keywords applied: %d campaign-level exclusions", len(negIDs)))
		res.Steps = steps
	}

	// Shared negative keyword lists (#477) are exclusions too, so they follow the campaign's
	// own negatives. Same partial-result contract: the confirmed ids are kept with the error.
	if len(pf.sharedNegativeLists) > 0 {
		setIDs, setErr := c.attachSharedNegativeKeywordLists(
			ctx, campaignResource, campaignID, pf.sharedNegativeLists)
		res.SharedNegativeKeywordListIDs = setIDs
		if setErr != nil {
			return res, setErr
		}
		steps = append(steps,
			fmt.Sprintf("Shared negative keyword lists attached: %d", len(setIDs)))
		res.Steps = steps
	}

	// Search languages are never sent (#977); say so before the mutate below can fail.
	if line := searchLanguagesNotSentStep(pf.criteria); line != "" {
		steps = append(steps, line)
		res.Steps = steps
	}

	// Ad schedule, device and demographic criteria are campaign-level too,
	// and go in last of the three criteria steps — still before the ad group, so a
	// failure has as little built on top of it as possible. Separate mutate from both
	// of the above, for the reason createCampaignTargetingCriteria documents. Same
	// partial-result contract: the campaign exists either way.
	if !pf.criteria.empty() {
		critIDs, critErr := c.createCampaignTargetingCriteria(ctx, campaignResource, campaignID, pf.criteria)
		if critErr != nil {
			return res, critErr
		}
		res.TargetingCriterionIDs = critIDs
		steps = append(steps, fmt.Sprintf("Campaign targeting applied: %d criteria (%s)", len(critIDs), criteriaStep(pf.criteria)))
		res.Steps = steps
	}

	// The campaign-level observed user lists (#513), last of the criteria steps and in their
	// own mutate, so a failure names only the lists. Same partial-result contract.
	if len(pf.campaignAudienceSegments) > 0 {
		audIDs, audErr := c.createCampaignAudienceObservation(ctx, campaignResource, campaignID, pf.campaignAudienceSegments)
		if audErr != nil {
			return res, audErr
		}
		res.CampaignAudienceCriteriaIDs = audIDs
		steps = append(steps, fmt.Sprintf("Campaign audiences observed: %d user list(s), observation only (AUDIENCE bidOnly on the campaign)", len(audIDs)))
		res.Steps = steps
	}

	// The campaign-level user-list exclusions (#762), after the observed lists and in their own
	// mutate, so a failure names only the exclusions. Same partial-result contract.
	if len(pf.searchExcludedUserLists) > 0 {
		exclIDs, exclErr := c.createCampaignAudienceExclusions(ctx, campaignResource, campaignID, pf.searchExcludedUserLists)
		res.ExcludedAudienceCriteriaIDs = exclIDs
		if exclErr != nil {
			return res, exclErr
		}
		steps = append(steps, fmt.Sprintf("Audience exclusions applied: %d campaign negative user list criteria", len(exclIDs)))
		res.Steps = steps
	}

	// Ad extensions are the last campaign-level step but one (the Search campaign assets
	// follow them) before the ad group. They go
	// AFTER the criteria rather than before because they are the only step here
	// that takes two mutates and can leave something behind (unlinked assets) —
	// the less that is already built when that happens, the cheaper the
	// reconciliation. Same partial-result contract: the campaign exists either way,
	// and the asset ids are reported even when the linking half fails.
	if !pf.assets.empty() {
		assetIDs, linkIDs, assetErr := c.createCampaignAssets(ctx, campaignResource, campaignID, pf.assets)
		res.ExtensionAssetIDs = assetIDs
		if assetErr != nil {
			return res, assetErr
		}
		res.ExtensionLinkIDs = linkIDs
		steps = append(steps, fmt.Sprintf("Ad extensions applied: %d assets (%s)", len(linkIDs), assetStep(pf.assets)))
		res.Steps = steps
	}

	// The Search campaign assets (#477) are campaign-level too, and go last of the campaign
	// steps, after the extensions, for the reason the extensions go last: the less already
	// built on a failure, the cheaper the reconcile. One atomic request; the asset ids a 2xx
	// described are kept with any error.
	if pf.searchAssets.present {
		searchIDs, searchErr := c.createSearchCampaignAssets(
			ctx, campaignResource, campaignID, pf.searchAssets, searchImages)
		res.SearchAssetIDs = searchIDs
		if searchErr != nil {
			return res, searchErr
		}
		steps = append(steps, fmt.Sprintf("Search campaign assets linked: %d (%s)",
			len(searchIDs), searchAssetStep(pf.searchAssets)))
		res.Steps = steps
	}

	// The campaign+budget are now committed. GA-3: extend the shell with a PAUSED
	// ad group + responsive search ad per planned group. Any failure here
	// (ambiguous, duplicate, or definite) is returned ALONGSIDE the now-non-nil
	// res — the campaign/budget exist regardless, so this can never become a
	// (nil, err) return past this point. The caller (GoogleAdsDispatcher.Dispatch)
	// treats a non-nil result + error as "retain the claim, record the partial" —
	// the same contract already used for an ambiguous/duplicate budget or campaign.
	//
	// The plan line is recorded BEFORE the cascade runs, not after: a failure on
	// the third of four groups returns a partial result, and the operator reading
	// it needs to know four were intended. res.Steps is appended to directly from
	// here on — createAdGroupAndAd and the targeting step do the same, so the
	// local `steps` slice is no longer the live one past this point.
	if len(pf.adGroups) > 1 {
		res.Steps = append(res.Steps, "Ad group split planned: "+adGroupPlanStep(pf.adGroups))
	}
	if err := c.createAdGroupsAndAds(ctx, campaignResource, campaignID, finalURL, pf.adGroups, res); err != nil {
		return res, err
	}
	return res, nil
}

// firstResourceName decodes a :mutate response and returns
// (results[0].resourceName, its trailing id). It errors if the body is malformed,
// carries no result/resourceName, OR the resourceName is present but MALFORMED
// (e.g. "customers/123/campaigns/" or "noslash") such that no id can be extracted —
// accepting that would let creation continue with an empty, unreconcilable id or
// report success with a blank id.
//
// The campaign- and ad-group-side callers treat the error as UNCONFIRMED. The
// five budget-side callers do NOT: they hand it to budgetFromCreateResponse,
// which looks the budget up by the name this client composed and, when the
// account settles which budget it is, continues with a RECOVERED id — because
// the create that produced this unreadable body answered 2xx, so the budget's
// existence is settled and only its identity is not.
func firstResourceName(body []byte) (resourceName, id string, err error) {
	var mr mutateResponse
	if uErr := json.Unmarshal(body, &mr); uErr != nil {
		return "", "", fmt.Errorf("decode mutate response: %w", uErr)
	}
	if len(mr.Results) == 0 || mr.Results[0].ResourceName == "" {
		return "", "", fmt.Errorf("mutate response carried no resource name")
	}
	rn := mr.Results[0].ResourceName
	rid := resourceID(rn)
	if rid == "" {
		return "", "", fmt.Errorf("mutate response resource name %q is malformed (no id segment)", rn)
	}
	return rn, rid, nil
}

// validateCampaignResource validates that a resource name is exactly the
// current-account campaign resource shape: customers/{currentCustomerID}/campaigns/{numericID}.
// A malformed 2xx such as customers/1234567890/adGroups/222 could otherwise be
// accepted as a confirmed campaign and only fail later when forwarded to adGroups:mutate,
// after the real campaign has been created. This guard ensures that only a trustworthy
// campaign resource is persisted.
func (c *Client) validateCampaignResource(resourceName string) error {
	return c.validateResourceKind("campaigns", resourceName, true)
}

// validateResourceKind validates that resourceName is exactly the current-account
// resource shape customers/{currentCustomerID}/{kind}/{id}, checking segment count,
// resource kind, and that the resource belongs to THIS account. A malformed or
// wrong-account 2xx (e.g. a different customer's adGroups resource, or a campaigns
// resource returned where an adGroups resource was expected) could otherwise be
// accepted as confirmed and persisted, or forwarded into a later mutate/resourceName
// only to fail confusingly downstream.
//
// requireNumericID validates the trailing id segment is a plain numeric id — set
// false for composite trailing segments (e.g. adGroupAds' "{adGroupId}~{adId}"),
// whose shape is validated separately by adGroupAdID, the only composite splitter
// in this package.
func (c *Client) validateResourceKind(kind, resourceName string, requireNumericID bool) error {
	pathParts := strings.Split(resourceName, "/")
	// Require exactly 4 segments: customers, {id}, {kind}, {id}
	if len(pathParts) != 4 {
		return fmt.Errorf("%s resource name %q has %d segments, want exactly 4", kind, resourceName, len(pathParts))
	}
	if pathParts[0] != "customers" || pathParts[2] != kind {
		return fmt.Errorf("%s resource name %q has wrong resource kind (want customers/.../%s/...)", kind, resourceName, kind)
	}
	if pathParts[1] != c.account.CustomerID {
		return fmt.Errorf("%s resource name %q is from a different account (want customers/%s/...)", kind, resourceName, c.account.CustomerID)
	}
	if requireNumericID && !numericID(pathParts[3]) {
		return fmt.Errorf("%s resource name %q has a non-numeric id", kind, resourceName)
	}
	return nil
}

// ComposeName builds a deterministic budget/campaign name from the input. The
// NameSuffix (when supplied) makes it unique+stable per logical campaign so a retry
// collides on DUPLICATE_NAME rather than silently double-creating. It is exported so
// the dispatcher can compute the campaign name before calling FindCampaignByName, for
// adopt-on-create idempotency (LFXV2-3042).
//
// With a NameBase (#697) the head is the caller's convention name instead, and the kind is kept only
// for the names that are not the campaign's own (its budget, its ad groups), so those stay distinct
// from the campaign and from each other: `<base> | <suffix>` for the campaign, `<base> | Budget |
// <suffix>` for a Search budget. The stage and tactic segments are left out, since the convention's
// own funnel and targeting segments carry them. Keeping two channels of one brief apart is the
// suffix's job (the dispatcher folds the channel into it), not the caller's text.
//
// With a NameBase AND an IdentityLabel (#786) the campaign's own name is the convention name alone:
// LF Ads asked for exactly 8 segments, and identity no longer needs the name because the label
// carries it. The budget and ad group names keep the suffix, so the budget-step retry key
// (DUPLICATE_NAME and its reuse) is unchanged. legacyCampaignName is the name the same input
// composed before #786, which the pre-write check still recognises.
func ComposeName(kind string, in CampaignInput) string {
	if isCampaignKind(kind) && in.IdentityLabel != "" && HasNameBase(in.NameBase) {
		return strings.Join(nameBaseParts(in.NameBase), " | ")
	}
	parts := nameBaseParts(in.NameBase)
	if len(parts) > 0 {
		if !isCampaignKind(kind) {
			parts = append(parts, kind)
		}
	} else {
		parts = []string{"LFX", kind}
		if p := sanitizeNamePart(in.Project); p != "" {
			parts = append(parts, p)
		}
		if e := sanitizeNamePart(in.EventName); e != "" {
			parts = append(parts, e)
		}
	}
	// A labelled campaign's stage and tactic segments, between the event and the suffix.
	// Absent on an unlabelled campaign, so its names keep the exact legacy shape. Left out of a
	// convention name, whose own funnel and targeting segments already say them (#697).
	if len(nameBaseParts(in.NameBase)) == 0 {
		if st := sanitizeNamePart(in.StageToken); st != "" {
			parts = append(parts, st)
		}
		if t := sanitizeNamePart(in.Tactic); t != "" {
			parts = append(parts, t)
		}
	}
	if s := sanitizeNamePart(in.NameSuffix); s != "" {
		parts = append(parts, s)
	}
	return strings.Join(parts, " | ")
}

// nameBaseParts splits a caller's NameBase on the convention's "|" delimiter and cleans each
// segment with sanitizeNamePart, dropping the empty ones. A blank base yields none, which keeps the
// legacy head.
func nameBaseParts(base string) []string {
	var parts []string
	for _, segment := range strings.Split(base, "|") {
		if s := sanitizeNamePart(segment); s != "" {
			parts = append(parts, s)
		}
	}
	return parts
}

// HasNameBase reports whether base holds a convention name ComposeName will use (#697): at least one
// segment left after cleaning. The dispatcher asks the same question when it picks the suffix, so a
// base of only `|` or control characters keeps both the legacy head and the legacy suffix.
func HasNameBase(base string) bool {
	return len(nameBaseParts(base)) > 0
}

// nameFieldsToShorten names the caller fields a composed name is built from, for a length refusal:
// the convention name when there is one (#697), EventName and Project otherwise.
func nameFieldsToShorten(in CampaignInput) string {
	if HasNameBase(in.NameBase) {
		return "campaignName"
	}
	return "EventName/Project"
}

// isCampaignKind reports whether kind names a campaign itself, rather than its budget or an ad group.
func isCampaignKind(kind string) bool {
	switch kind {
	case CampaignKindSearch, CampaignKindDemandGen, CampaignKindPerformanceMax, CampaignKindVideo, CampaignKindDisplay:
		return true
	}
	return false
}

// utmCampaignFallback is the utm_campaign value used when the input has neither an event
// slug nor an event name: UTMCampaignFallback when set, otherwise NameSuffix (see
// CampaignInput.UTMCampaignFallback).
func (in CampaignInput) utmCampaignFallback() string {
	if in.UTMCampaignFallback != "" {
		return in.UTMCampaignFallback
	}
	return in.NameSuffix
}

// sanitizeNamePart trims a caller-supplied name segment and strips the "|"
// delimiter: a raw "|" in Project/EventName/NameSuffix would inject extra fields
// into the pipe-delimited composed name and break project attribution / name-based
// reconciliation (which split on "|"). Mirrors the meta/twitter/reddit builders'
// delimiter sanitization. It also replaces ANY control character (incl. NUL, which
// Google Ads v23 explicitly forbids in a name; strings.Fields only folds the
// whitespace control chars like CR/LF, not NUL) with a space, so an embedded control
// char can't reach a paid :mutate as a guaranteed-invalid name. All runs of the
// resulting whitespace are collapsed to a single space.
func sanitizeNamePart(s string) string {
	s = strings.ReplaceAll(s, "|", " ")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimSpace(s)
}

// validateEntityName rejects an empty or over-length composed name before any
// create call. Google enforces DIFFERENT length units per resource (Campaign.name in
// characters, CampaignBudget.name in UTF-8 bytes), so the caller passes the measured
// length and the unit label; measuring in the wrong unit would let a multibyte name
// slip past the budget's byte ceiling (or reject a valid campaign name early).
//
// shorten names the caller fields the name is built from (nameFieldsToShorten), so the advice points
// at something the caller can cut.
func validateEntityName(kind, name string, measuredLen, maxLen int, unit, shorten string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("google-ads %s name is empty", kind)
	}
	if measuredLen > maxLen {
		return fmt.Errorf("google-ads %s name exceeds %d %s (%d): shorten %s (the stage, tactic and brief-id suffix are fixed)", kind, maxLen, unit, measuredLen, shorten)
	}
	return nil
}

// Campaign run states in the Google Ads vocabulary. Note ENABLED (not "ACTIVE") — the
// create path uses PAUSED from this same enum.
const (
	// StatusEnabled lets a campaign serve.
	StatusEnabled = "ENABLED"
	// StatusPaused stops a campaign serving.
	StatusPaused = "PAUSED"
	// StatusRemoved is Google's tombstone state. A removed campaign still matches a
	// name query and can never serve or be re-enabled, so FindCampaignByName must not
	// adopt one or read it as an idempotent create hit.
	StatusRemoved = "REMOVED"
)

// campaignStatusUpdate is the update payload for campaigns:mutate. resourceName identifies
// the campaign; only the fields named in the operation's updateMask are applied.
type campaignStatusUpdate struct {
	ResourceName string `json:"resourceName"`
	Status       string `json:"status"`
}

// IsOutcomeUnconfirmed reports whether err leaves the mutation's outcome AMBIGUOUS — Google
// may have applied it despite the error, so the caller must VERIFY before retrying rather
// than assume "not applied". Exported so the dispatcher can classify across the package
// boundary (mirrors the reddit/twitter clients' helper of the same name).
func IsOutcomeUnconfirmed(err error) bool {
	// An explicit NOT-ATTEMPTED marker wins over everything below, including the
	// Unconfirmed() check: it is set only by a call site that knows no request was sent, and
	// it is the one fact the shape-based inference cannot recover. Without this arm a
	// pre-mutation read failure (resolveKeywordCriteria's GAQL query, which fails as a
	// transportError or 5xx just like a mutate does) would be reported as "the changes may
	// have been applied" even though adGroupCriteria:mutate was never built.
	var na interface{ NotAttempted() bool }
	if errors.As(err, &na) && na.NotAttempted() {
		return false
	}
	var u interface{ Unconfirmed() bool }
	if errors.As(err, &u) && u.Unconfirmed() {
		return true
	}
	return createOutcomeAmbiguous(err)
}

// UpdateCampaignStatus toggles a campaign between ENABLED and PAUSED via campaigns:mutate
// with an updateMask of "status".
//
// This method flips ONLY the campaign — it does not cascade to the ad group/ad. The cascade
// is implemented in GoogleAdsDispatcher.ToggleStatus (dispatch/googleads.go), and the two
// directions cascade in OPPOSITE order so neither leaves a parent enabled ahead of its
// children: PAUSE goes campaign-first (stopping delivery immediately) then the ad group/ad;
// ACTIVATE goes children-first, campaign last, so the campaign only reports ENABLED once its
// ad group and ad already do.
//
// Kept as two client methods (rather than one combined call) because the ad group/ad may
// legitimately not exist (a duplicate-name orphan from GA-3b's create path — see
// createAdGroupAndAd) — the dispatcher's activate guard (ErrCampaignNotProvisioned) checks
// for that BEFORE calling either method. Additionally, keeping them separate lets a caller
// pause a campaign whose children failed to create, without that call depending on child ids
// it may not have. ACTIVATE is no longer rejected unconditionally: with GA-4's targeting
// provisioning in place, the dispatcher's guard now rejects only a campaign that is actually
// missing its ad group/ad ids or its keyword criteria (ErrCampaignNotProvisioned), and
// activates every campaign that has them.
//
// The mutate IS sent as idempotent (doRequest's last arg), unlike the create path. That flag
// gates only bounded 429 retries, and the create path's reason for declining them (no
// idempotency key, so a throttled retry could DOUBLE-CREATE) does not apply to a status flip:
// re-applying the same ENABLED/PAUSED converges on identical state. See the call site below.
func (c *Client) UpdateCampaignStatus(ctx context.Context, campaignID, status string) error {
	if err := c.validateAccountIDs(); err != nil {
		return err
	}
	if status != StatusEnabled && status != StatusPaused {
		return fmt.Errorf("google-ads: unsupported campaign status %q (want %s or %s)", status, StatusEnabled, StatusPaused)
	}
	id := strings.TrimSpace(campaignID)
	if id == "" {
		return fmt.Errorf("google-ads: cannot update status: campaign id is empty")
	}
	// The id is interpolated into a resourceName, so keep it strictly numeric — Google
	// campaign ids are digits, and anything else could alter the resource path.
	if !customerIDRE.MatchString(id) {
		return fmt.Errorf("google-ads: campaign id %q is not numeric", campaignID)
	}

	// NOTE on an already-done context: no explicit guard is needed here. doRequest ->
	// accessTokenValue checks ctx.Err() FIRST, before the cached-token fast path, so a
	// cancelled caller never reaches httpClient.Do and the error surfaces as a clean
	// context error rather than an ambiguous transportError. (CreateCampaign's own guard
	// predates that check and is now belt-and-braces.) Pinned by
	// TestGoogleAds_ToggleStatus_AlreadyCanceledContextSendsNothing, which primes the token
	// cache so it exercises exactly the cached path this note describes.

	campaignResource := "customers/" + c.account.CustomerID + "/campaigns/" + id
	req := mutateRequest{Operations: []mutateOperation{{
		Update: campaignStatusUpdate{
			ResourceName: campaignResource,
			Status:       status,
		},
		UpdateMask: "status",
	}}}
	// idempotent=TRUE, unlike the create path. That flag gates ONLY bounded 429 retries, and
	// the create path's reason for declining them (no idempotency key, so a 429 whose first
	// attempt may have committed would DOUBLE-CREATE) does not apply here: re-applying the
	// same ENABLED/PAUSED value converges on the identical state. Passing false would turn
	// ordinary Google throttling into an avoidable UNCONFIRMED failure. A cancellation while
	// waiting to retry is WRAPPED by doRequest as a transportError and stays UNCONFIRMED,
	// which is correct: by then a mutation HAS been sent. That path is reachable without any
	// user cancellation, since the orchestrator wraps every toggle in a toggleCallTimeout —
	// pinned by TestUpdateCampaignStatus_CancelDuringBackoffIsUnconfirmed.
	resp, retries, err := c.doRequestCounted(ctx, http.MethodPost, c.customerPath("campaigns:mutate"), req, true)
	if err != nil {
		return retriedUnconfirmed("campaign status update", retries,
			fmt.Errorf("google-ads campaign %s status update to %s failed: %w", id, status, err))
	}
	// A 2xx that does not acknowledge the one operation is UNCONFIRMED, the same standard
	// the ad group and ad stages hold their own mutates to (checkStatusMutateResults in
	// adgroup_ad.go). Holding the CAMPAIGN stage to it matters most of the three: on PAUSE
	// it runs FIRST and its success is what gates the child cascade, so an unacknowledged
	// campaign flip taken as confirmed would send the children on from a state nobody
	// verified. Wrapped in a dedicated type rather than partialCascadeError, which asserts
	// the preceding stages succeeded — on PAUSE there are none, and the claim would be false.
	if cErr := c.checkStatusMutateResults(resp, "campaigns", "campaign", []string{campaignResource}, true); cErr != nil {
		return &unconfirmedCampaignStatusError{err: fmt.Errorf("google-ads campaign %s status update to %s: %w", id, status, cErr)}
	}
	return nil
}

// unconfirmedCampaignStatusError marks a campaign status mutate Google ACCEPTED but did not
// acknowledge usably. The flip may well have been applied, so it satisfies the same
// Unconfirmed() behavioral interface IsOutcomeUnconfirmed honors — exactly as
// unconfirmedBudgetMutateError and partialCascadeError do — and the dispatcher carries it
// through as "verify upstream before retrying" rather than "nothing was modified", which
// keeps the claim RETAINED. A retry re-applies the same idempotent status.
type unconfirmedCampaignStatusError struct{ err error }

func (e *unconfirmedCampaignStatusError) Error() string     { return e.err.Error() }
func (e *unconfirmedCampaignStatusError) Unwrap() error     { return e.err }
func (e *unconfirmedCampaignStatusError) Unconfirmed() bool { return true }
