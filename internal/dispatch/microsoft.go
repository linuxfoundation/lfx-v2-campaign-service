// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/microsoft"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// microsoftCreds is the credential shape stored (encrypted) for a Microsoft Advertising
// connection. Microsoft authenticates with an OAuth2 (Microsoft identity platform) app
// (clientId/clientSecret), a developer token, and a refresh token exchanged for short-lived
// access tokens. Field names (no json tags) are the persisted JSON keys, mirroring the sibling
// credential structs.
type microsoftCreds struct {
	ClientID       string
	ClientSecret   string
	DeveloperToken string
	RefreshToken   string
}

// microsoftKeywordConfig is one entry in microsoftConfig.Keywords — the JSON shape a caller
// supplies for a positive Search keyword. Maps 1:1 to microsoft.Keyword; kept as a separate
// JSON-tagged type rather than importing the client's struct directly, mirroring how
// googleAdsKeywordConfig keeps the wire shape and the platform client's Go type
// independently named.
//
// NOTE the matchType vocabulary differs from Google Ads: Microsoft's enum is PascalCase
// ("Exact"/"Phrase"/"Broad"), not SCREAMING_CASE. The client accepts either casing so a
// caller reusing a Google Ads payload is not refused over spelling alone.
type microsoftKeywordConfig struct {
	Text      string `json:"text"`
	MatchType string `json:"matchType"`
}

// microsoftConfig is the per-platform campaign config the caller passes for Microsoft in
// CreateCampaigns' Input.Config (delivered here as the Dispatch `config`).
//
// The Microsoft client creates a PAUSED Search campaign with an ad group + a responsive
// search ad (auto-composed copy), then attaches the keywords supplied here — without them the
// ad group has nothing to match a query against and the campaign can never serve, even once a
// human enables it. Budget is in whole units of the ad ACCOUNT's currency (NOT USD — the
// client does NO FX conversion), applied as the campaign's DAILY budget, mirroring the meta
// client.
type microsoftConfig struct {
	// Budget is whole units of the account currency (e.g. 2500 = 2500 USD/JPY/…), the DAILY
	// budget. Must be finite and > 0; a NaN/Inf or non-positive value is rejected by the client
	// during dispatch (a pre-create job failure, since CreateCampaigns is async).
	Budget float64 `json:"budget"`
	// TimeZone is an OPTIONAL Microsoft Campaign.TimeZone enum value. Microsoft marks the field
	// deprecated but still requires it on Add; when empty the client uses its default.
	TimeZone string `json:"timeZone"`
	// Keywords are the positive Search keywords attached to the created ad group. Left empty,
	// the campaign is created but can NEVER SERVE, and ToggleStatus refuses to activate it —
	// so a caller that wants a servable campaign must supply at least one.
	Keywords []microsoftKeywordConfig `json:"keywords"`
	// CpcBid is the LEGACY spelling of a manual starting bid: an ad-group max cost-per-click in
	// whole units of the account currency (no micros, no FX). Since LFXV2-2665 the bidding choice
	// is Bidding's; a cpcBid sent WITHOUT bidding still means what it always did — the ad group
	// bids cpcBid under EnhancedCpc — and is recorded as manual bidding. See microsoftBidPlan for
	// how the two fields combine.
	CpcBid float64 `json:"cpcBid"`
	// Bidding is the optional per-campaign bidding choice (bidding.go). Omitted (and no cpcBid)
	// means automatic: the campaign is created with the MaxClicks bid strategy.
	Bidding *biddingConfig `json:"bidding,omitempty"`
	// GeoTargets are ISO 3166-1 alpha-2 country codes, the SAME vocabulary
	// redditConfig/metaConfig/googleAdsConfig take (LFXV2-3279). Microsoft's location
	// criteria take numeric LocationIds rather than ISO codes, so the client resolves each
	// code against Microsoft's own geographical-locations file at create time — see
	// internal/platform/microsoft/geo.go.
	//
	// Left EMPTY, the campaign is created with no location criteria and Microsoft serves it
	// EVERYWHERE once enabled. A code that cannot be resolved fails the create BEFORE
	// anything is created, rather than silently producing that untargeted campaign.
	GeoTargets []string `json:"geoTargets"`
	// ImageAssetID is an OPTIONAL creative asset id (from upload-creative-asset on THIS
	// brief) attached to the campaign as a campaign-level Image ad extension (LFXV2-2665).
	// Resolved, sized and validated against Microsoft's image limits BEFORE anything is
	// created; see resolveMicrosoftImage.
	ImageAssetID string `json:"imageAssetId"`
	// ImageAltText is the extension's AlternativeText (at most 35 characters). Optional;
	// defaults to the event name cut to 35 characters. Only meaningful with ImageAssetID.
	ImageAltText string `json:"imageAltText"`
	// StartDate and EndDate are the OPTIONAL flight dates, YYYY-MM-DD — the same keys and
	// format metaConfig takes. Microsoft schedules delivery on the AD GROUP, so the client sends
	// them as its StartDate/EndDate; validated (calendar date, start not in the past, end after
	// start) before anything is created. Omitted, the ad group serves from when a human enables
	// it and runs until stopped — exactly the behaviour before these fields existed.
	StartDate string `json:"startDate"` // YYYY-MM-DD
	EndDate   string `json:"endDate"`   // YYYY-MM-DD
	// Headlines, Descriptions, Path1 and Path2 are the OPTIONAL caller copy of the responsive
	// search ad (#563), sent instead of the auto-composed copy: 3–15 headlines, 2–4 descriptions,
	// and the two display-URL path segments. Refused unless MICROSOFT_AD_COPY_ENABLED is "true";
	// the gate and type check are in microsoft_ad_copy.go, the rules are
	// microsoft.ValidateCallerAdCopy's (internal/platform/microsoft/ad_copy.go). Omitted, the ad is
	// auto-composed from the event name, exactly as before these fields existed.
	Headlines    []string `json:"headlines"`
	Descriptions []string `json:"descriptions"`
	Path1        string   `json:"path1"`
	Path2        string   `json:"path2"`
	// Sitelinks and Callouts are OPTIONAL campaign-level SitelinkAdExtension and
	// CalloutAdExtension entries (#563), behind MICROSOFT_AD_EXTENSIONS_ENABLED
	// (microsoft_text_extensions.go). Validated before anything is created; attached only to a
	// confirmed campaign, and a failure degrades the campaign rather than failing the job.
	Sitelinks []microsoftSitelinkConfig `json:"sitelinks"`
	Callouts  []string                  `json:"callouts"`
	// NegativeKeywords are OPTIONAL campaign-level negatives (#563), {text, matchType} with
	// matchType Exact or Phrase, attached right after the campaign is confirmed through the call
	// the add-negative-keywords lever makes. Gated by MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED;
	// see microsoft_negative_keywords.go.
	NegativeKeywords []microsoftKeywordConfig `json:"negativeKeywords"`
	// AudienceIDs (observed, bid only) and ExcludedAudienceIDs are remarketing list ids for the ad
	// group (#563 gap 4, microsoft_audiences.go); AudienceBidAdjustment is the whole-percent bid
	// adjustment on the observed ones (nil means 0, observe only). Behind
	// MICROSOFT_AUDIENCES_ENABLED, and global_marketing_ops only
	// (service.MicrosoftMarketingOpsInputs): the lists belong to the shared LF account.
	AudienceIDs           []string `json:"audienceIds,omitempty"`
	ExcludedAudienceIDs   []string `json:"excludedAudienceIds,omitempty"`
	AudienceBidAdjustment *float64 `json:"audienceBidAdjustment,omitempty"`
	// ExcludedGeoTargets (ISO 3166-1 alpha-2), ProximityTargets (radius targets) and Languages
	// (Search campaign languages) are the create-time targeting of #563 gaps 5 and 6
	// (microsoft_create_targeting.go), behind MICROSOFT_CREATE_TARGETING_ENABLED. Not role-gated:
	// countries, coordinates and languages name no account resource.
	ExcludedGeoTargets []string                   `json:"excludedGeoTargets,omitempty"`
	ProximityTargets   []microsoftProximityConfig `json:"proximityTargets,omitempty"`
	Languages          []string                   `json:"languages,omitempty"`
	// SearchPartners is the new ad group's search network (#563 gap 11,
	// microsoft_search_network.go): true includes Microsoft's syndicated search partners, false
	// keeps the ads on Microsoft's own sites; nil sends no Network (Microsoft's default). Behind
	// MICROSOFT_SEARCH_NETWORK_ENABLED; not role-gated.
	SearchPartners *bool `json:"searchPartners,omitempty"`
	// AdSchedules are the campaign's day-time windows (#563 gap 10, microsoft_ad_schedule.go),
	// attached before the ad group. Behind MICROSOFT_AD_SCHEDULE_ENABLED; not role-gated.
	AdSchedules []microsoftAdScheduleConfig `json:"adSchedules,omitempty"`
	// DeviceBidAdjustments, AgeBidAdjustments and GenderBidAdjustments are the campaign's bid
	// adjustments (#563 gap 8, microsoft_bid_adjustments.go), segment name to whole percent,
	// attached before the ad group. Behind MICROSOFT_BID_ADJUSTMENTS_ENABLED; not role-gated.
	DeviceBidAdjustments map[string]float64 `json:"deviceBidAdjustments,omitempty"`
	AgeBidAdjustments    map[string]float64 `json:"ageBidAdjustments,omitempty"`
	GenderBidAdjustments map[string]float64 `json:"genderBidAdjustments,omitempty"`
	// SharedNegativeKeywordListIDs are existing account-level negative keyword lists to associate
	// with the confirmed campaign (#563 gap 9, microsoft_shared_negative_lists.go), each verified
	// before anything is created. Behind MICROSOFT_SHARED_NEGATIVE_LISTS_ENABLED, and
	// global_marketing_ops only (service.MicrosoftMarketingOpsInputs): the lists belong to the
	// shared LF account.
	SharedNegativeKeywordListIDs []string `json:"sharedNegativeKeywordListIds,omitempty"`
	// StructuredSnippets are OPTIONAL campaign-level StructuredSnippetAdExtension entries (#563 gap
	// 13, microsoft_structured_snippets.go), {header, values}, attached only to a confirmed
	// campaign. Behind MICROSOFT_STRUCTURED_SNIPPETS_ENABLED; not role-gated.
	StructuredSnippets []microsoftStructuredSnippetConfig `json:"structuredSnippets,omitempty"`
	// LogoAssetID and LogoBusinessName are the OPTIONAL campaign-level LogoAdExtension (#563 gap
	// 13, microsoft_logo_extension.go): a stored PNG/JPEG creative asset of THIS brief, square,
	// 128-2048 px, uploaded as an Image1x1 media, and the BusinessName shown beside it. Behind
	// MICROSOFT_LOGO_EXTENSION_ENABLED; not role-gated.
	LogoAssetID      string `json:"logoAssetId,omitempty"`
	LogoBusinessName string `json:"logoBusinessName,omitempty"`
	// AdGroups asks for up to five ad groups (#563 gap 12, microsoft_ad_groups.go), each with its
	// own nameSuffix, keywords, negativeKeywords, remarketing lists and ad copy, replacing the
	// single-group fields. Behind MICROSOFT_AD_GROUPS_ENABLED; a group's audienceIds and
	// excludedAudienceIds are global_marketing_ops only (service.MicrosoftMarketingOpsInputs).
	AdGroups []microsoftAdGroupConfig `json:"adGroups,omitempty"`
	// ConversionGoalIDs are EXISTING conversion goals set as the new campaign's GoalIds (#563 gap
	// 7, microsoft_conversion_goals.go), each verified before anything is created; they are what
	// bidding.strategy "maxConversions" and "targetCpa" require. Behind
	// MICROSOFT_CONVERSION_GOALS_ENABLED, and global_marketing_ops only
	// (service.MicrosoftMarketingOpsInputs): the goals belong to the shared LF account.
	ConversionGoalIDs []string `json:"conversionGoalIds,omitempty"`
}

// MicrosoftDispatcher creates Microsoft Advertising (Bing) campaigns for the orchestrator.
type MicrosoftDispatcher struct {
	creds *credsSource
	// clients caches the built *microsoft.Client per connection, exactly as GoogleAdsDispatcher
	// does. The credential cache alone does not remove the OAuth exchange: the access token is
	// cached ON the client instance (microsoft.Client's accessToken/tokenExpiry), so a client
	// rebuilt per call re-mints it however cheap the credential lookup became. Entries are
	// validated against the same row id and version as the credential, so a rotated credential
	// cannot be served through a stale client.
	//
	// Sharing one instance across concurrent callers is safe for this client specifically. That
	// needed checking separately from Google Ads rather than assumed: this client is the one
	// with multi-customer discovery, so a CustomerID that VARIED per caller would have made a
	// shared instance serve one caller's request against another's customer.
	//
	// It does not, but not because the id is request-local — it is not. The configured customer
	// is stashed ON the receiver, in c.account.CustomerID, and doCustomerRequest takes no
	// customer argument: it reads that field (client.go doCustomerRequest, and the CustomerId
	// request header). What makes sharing safe is that c.account is an IMMUTABLE AccountConfig
	// fixed at construction, and the cache key pins the connection row id and version — so every
	// caller reaching a given cached client is a caller for that same customer.
	//
	// The genuinely multi-customer path is the OTHER one: accountsInfoForCustomer carries a
	// DISCOVERED customer per call, and its ListAccounts client is built with a ZERO
	// AccountConfig and deliberately BYPASSES this cache (see cachedMicrosoftClient). Discovery
	// and dispatch never share an instance, which is what keeps the immutability argument true.
	//
	// Everything written after construction is mutex-guarded, under TWO separate locks:
	//
	//   - the access token + its in-flight refresh handle, under c.tokenMu
	//     (client.go accessTokenValue/fetchToken); and
	//   - the parsed geo-locations snapshot + its in-flight fetch handle (c.geo.snapshot /
	//     c.geo.inflight), under c.geo.mu (geo.go locationsSnapshot).
	//
	// The two are deliberately separate rather than one lock: a token refresh is a small JSON
	// round trip while a locations refresh is a multi-MiB download, so sharing a mutex would let
	// a slow file fetch stall every token read. Neither lock is held across its network call.
	// The geo cache is the one that only became SHARED state when this cache landed — before it,
	// a per-Dispatch client meant a per-create geo cache — so a future field added to this client
	// must be given the same treatment before it is shared.
	clients *clientCache
	opts    []microsoft.Option
	// settingsNow is the settings readback's ReadAt clock; nil means the wall clock. A field only so
	// tests can pin it.
	settingsNow func() time.Time
	// bidNow is the bid write's clock for microsoftUnconfirmedSettleWindow; nil means the wall
	// clock. A field only so tests can pin it.
	bidNow func() time.Time
	// creatives resolves microsoftConfig.imageAssetId to image bytes at dispatch, and assets
	// bounds the bytes concurrent dispatches hold — the SAME read-only port and process-wide
	// budget the Meta dispatcher uses. Both bound by registerDispatchers; nil in the
	// direct-construction tests, where an image-less dispatch never reads them.
	creatives creativeAssetReader
	assets    *AssetReserver
}

// NewMicrosoftDispatcher builds the adapter from the connection repo + encryptor.
func NewMicrosoftDispatcher(repo connReader, enc domain.Encryptor, opts ...microsoft.Option) *MicrosoftDispatcher {
	return &MicrosoftDispatcher{creds: newCredsSource(repo, enc), clients: newClientCache(), opts: opts}
}

// Dispatch implements service.PlatformDispatcher for Microsoft Advertising. It builds the FULL
// Campaign -> AdGroup -> Ad hierarchy (all PAUSED) via the client, so the result is a usable
// paused campaign rather than an empty shell — mirroring the reddit/meta/googleads adapters.
func (d *MicrosoftDispatcher) Dispatch(ctx context.Context, brief *model.CampaignBrief, platform model.Provider, config json.RawMessage) (camp *model.Campaign, err error) {
	// Resolve creds FIRST (pre-create): a missing/undecryptable connection is a not-created
	// error → the orchestrator releases the claim.
	res, err := d.creds.resolve(ctx, brief.ProjectID, platform)
	if err != nil {
		return nil, err // already a preCreateError
	}
	// Record WHICH ACCOUNT served this campaign on every exit that returns a row —
	// including the UNCONFIRMED/degraded paths that return a campaign alongside an error.
	// See stampProvenance for why this is a defer on the named return, not a per-return call.
	defer func() { res.stampProvenance(camp) }()
	// validateMicrosoftConnection is shared with ToggleStatus so a create and a toggle accept
	// EXACTLY the same connections and cannot drift. Its failures are wrapped with notCreated
	// HERE — create-only claim semantics the toggle path must not apply.
	creds, accountID, err := validateMicrosoftConnection(brief.ProjectID, res)
	if err != nil {
		return nil, notCreated(err)
	}

	// A wrong-typed caller ad copy field (#563) is refused as the config-invalid refusal
	// PreflightCreate gives, not left to the generic decode error below.
	if err := checkMicrosoftAdCopyShape(config); err != nil {
		return nil, notCreated(err)
	}
	// Likewise a wrong-typed remarketing list input (#563 gap 4).
	if err := checkMicrosoftAudiencesShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed excludedGeoTargets, proximityTargets or languages (#563 gaps 5-6).
	if err := checkMicrosoftCreateTargetingShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a non-boolean searchPartners (#563 gap 11).
	if err := checkMicrosoftSearchNetworkShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed adSchedules (#563 gap 10).
	if err := checkMicrosoftAdScheduleShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed device, age or gender bid adjustment object (#563 gap 8).
	if err := checkMicrosoftBidAdjustmentsShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed sharedNegativeKeywordListIds (#563 gap 9).
	if err := checkMicrosoftSharedNegativeListsShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed structuredSnippets (#563 gap 13).
	if err := checkMicrosoftStructuredSnippetsShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed logoAssetId or logoBusinessName (#563 gap 13).
	if err := checkMicrosoftLogoShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed adGroups (#563 gap 12).
	if err := checkMicrosoftAdGroupsShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a wrong-typed conversionGoalIds (#563 gap 7).
	if err := checkMicrosoftConversionGoalsShape(config); err != nil {
		return nil, notCreated(err)
	}
	var cfg microsoftConfig
	if err := unmarshalPlatformConfig(config, "microsoftConfig", &cfg); err != nil {
		return nil, notCreated(err)
	}
	// The bidding choice, validated BEFORE any upstream call (PreflightCreate has normally
	// refused a bad one already, as a 400). Recorded on every row this dispatch returns.
	if err := checkBiddingShape(config, "microsoftConfig"); err != nil {
		return nil, notCreated(err)
	}
	plan, err := microsoftBidPlan(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// Caller ad copy (#563): gated and validated BEFORE any upstream call (PreflightCreate has
	// normally refused a bad or gated one already, as a 400). The type check ran before the
	// decode, above.
	if err := checkMicrosoftAdCopy(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Create-time negatives (#563): gated and validated BEFORE any upstream call, exactly as
	// PreflightCreate checks them, so a refused list fails the job with nothing created.
	negatives, err := checkMicrosoftNegativeKeywords(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// The snapshot records what is sent: the normalized list, not the caller's spelling.
	cfg.NegativeKeywords = microsoftNegativeKeywordConfigs(negatives)
	// Recorded ONLY on a successful dispatch whose client confirms it created the entity that
	// carries the bid (result.BidApplied). A reused entity keeps its existing bidding, and a
	// partial may not have reached it, so both leave the strategy and bid NULL ("not recorded").
	var bidApplied bool
	defer func() {
		if err == nil && bidApplied {
			plan.stamp(camp)
		}
	}()
	// Sitelinks and callouts (#563): gated and validated BEFORE any upstream call (PreflightCreate
	// has normally refused a bad or gated one already, as a 400).
	if err := checkMicrosoftTextExtensions(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Remarketing lists (#563 gap 4): gated and validated BEFORE any upstream call. The role
	// check ran before the job existed (service.MicrosoftMarketingOpsInputs).
	if err := checkMicrosoftAudiences(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Excluded countries, radius targets and languages (#563 gaps 5-6): gated and validated
	// BEFORE any upstream call.
	if err := checkMicrosoftCreateTargeting(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The search network (#563 gap 11): gated BEFORE any upstream call.
	if err := checkMicrosoftSearchNetwork(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The ad schedule (#563 gap 10): gated and validated BEFORE any upstream call.
	if err := checkMicrosoftAdSchedule(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The bid adjustments (#563 gap 8): gated and validated BEFORE any upstream call.
	if err := checkMicrosoftBidAdjustments(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Shared negative keyword lists (#563 gap 9): gated and validated BEFORE any upstream call.
	// The role check ran before the job existed (service.MicrosoftMarketingOpsInputs).
	if err := checkMicrosoftSharedNegativeLists(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Structured snippets (#563 gap 13): gated and validated BEFORE any upstream call.
	if err := checkMicrosoftStructuredSnippets(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The logo extension's config-level rules (#563 gap 13), BEFORE any upstream call; the asset
	// itself is resolved with the campaign image below.
	if err := checkMicrosoftLogo(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Several ad groups (#563 gap 12): gated and validated BEFORE any upstream call, each group's
	// fields under its single-group twin's rules and gate.
	groupNegatives, err := checkMicrosoftAdGroups(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// The snapshot records what is sent: each group's normalized negatives.
	for i := range cfg.AdGroups {
		cfg.AdGroups[i].NegativeKeywords = microsoftNegativeKeywordConfigs(groupNegatives[i])
	}
	// Conversion goals (#563 gap 7): gated and validated BEFORE any upstream call. The role check
	// ran before the job existed (service.MicrosoftMarketingOpsInputs); the conversion strategies
	// were checked with the bid plan above.
	if err := checkMicrosoftConversionGoals(cfg); err != nil {
		return nil, notCreated(err)
	}
	bf, err := decodeBriefFields(brief)
	if err != nil {
		return nil, notCreated(err)
	}
	// The HubSpot UTM token (#730) the ad's final URL carries as utm_campaign: the documented
	// top-level envelope hsToken (docs/api-catalog.md) when the request sets it, the brief's
	// otherwise, as LinkedIn, Meta, Reddit and X read it. Empty leaves the slug. A wrong-typed
	// hsToken is a caller error, before anything is created.
	hsToken, err := requestHSToken(config, bf)
	if err != nil {
		return nil, notCreated(err)
	}

	// The campaign image, when one is requested, is resolved and validated against
	// Microsoft's limits HERE — before any upstream call — so an unusable or foreign asset
	// fails the job with nothing created rather than leaving an image-less campaign behind.
	// The reservation it takes is held to the end of the dispatch, because the bytes are
	// uploaded after the campaign is created; the defer sits above the error check for the
	// reason Meta's does (resolveMicrosoftImage unwinds its own reservation on failure, so
	// release is never nil and never double-released).
	img, releaseImage, err := d.resolveMicrosoftImage(ctx, brief, &cfg, bf.EventName)
	defer releaseImage()
	if err != nil {
		return nil, notCreated(err)
	}
	// The logo (#563 gap 13) on the same terms: loaded and checked against the logo limits
	// (bytes, PNG/JPEG, square, 128-2048 px) here, so an unusable asset creates nothing.
	logo, releaseLogo, err := d.resolveMicrosoftLogo(ctx, brief, &cfg)
	defer releaseLogo()
	if err != nil {
		return nil, notCreated(err)
	}

	in := microsoft.CampaignInput{
		EventName: bf.EventName,
		EventSlug: brief.EventSlug,
		HSToken:   hsToken,
		// Project is stamped from the AUTHENTICATED project scope (brief.ProjectID), never from
		// caller JSON — the Project name segment is the data pipeline's attribution join key
		// (docs/api-catalog.md), so it must be the canonical LFX slug (matches the siblings).
		Project:         brief.ProjectID,
		Budget:          cfg.Budget,
		TimeZone:        cfg.TimeZone,
		RegistrationURL: bf.RegistrationURL,
		Keywords:        microsoftKeywords(cfg.Keywords),
		CpcBid:          plan.amount,
		BiddingScheme:   microsoftBiddingScheme(plan),
		// The conversion strategies' target CPA and the existing goals they bid toward (#563 gap
		// 7), checked by microsoftBidPlan and checkMicrosoftConversionGoals above.
		TargetCPA:         plan.targetCPA,
		ConversionGoalIDs: cfg.ConversionGoalIDs,
		GeoTargets:        cfg.GeoTargets,
		StartDate:         cfg.StartDate,
		EndDate:           cfg.EndDate,
		Headlines:         cfg.Headlines,
		Descriptions:      cfg.Descriptions,
		Path1:             cfg.Path1,
		Path2:             cfg.Path2,
		// Create-time targeting (#563 gaps 5-6), validated above by checkMicrosoftCreateTargeting.
		ExcludedGeoTargets: cfg.ExcludedGeoTargets,
		ProximityTargets:   microsoftProximityTargets(cfg.ProximityTargets),
		Languages:          cfg.Languages,
		// The ad group's search network (#563 gap 11), gated above by checkMicrosoftSearchNetwork.
		SearchPartners: cfg.SearchPartners,
		// The campaign's ad schedule (#563 gap 10), validated above by checkMicrosoftAdSchedule.
		AdSchedules: microsoftAdSchedules(cfg.AdSchedules),
		// The campaign's bid adjustments (#563 gap 8), validated above by
		// checkMicrosoftBidAdjustments.
		BidAdjustments: microsoftBidAdjustments(cfg),
		// The ad groups (#563 gap 12), validated above by checkMicrosoftAdGroups.
		AdGroups: microsoftAdGroupInputs(cfg.AdGroups),
		// NameSuffix = the brief id gives deterministic, at-most-once-retry names: Microsoft
		// enforces case-insensitive campaign-name uniqueness, so a retry composes the SAME name
		// and the client's find-first lookup cleanly REUSES the existing campaign
		// (`AlreadyExisted=true`, no error) rather than creating a second paid campaign — a
		// poor-man's idempotency key until LFXV2-2665 lands provider idempotency keys. (An
		// UNCONFIRMED partial is the distinct case below: a non-nil result WITH an error.)
		//
		// The slot version extends the suffix for a deliberate SECOND campaign on the same
		// slot (model.SlotNameSuffix): slot 1 keeps the bare brief id, so every existing
		// campaign's name — and every retry of one — is unchanged, while slot 2 gets a name
		// the first campaign does not hold. Without it the second campaign would compose the
		// first one's name and be refused as a duplicate or matched to the first by name.
		NameSuffix: model.SlotNameSuffix(brief.ID, model.DispatchSlotVersion(ctx)),
		// The funnel-stage token of a LABELLED campaign (cs-1), read from the claimed row's
		// stored stage (model.DispatchLabels), never from the request: a retry of that row
		// composes the same name, and an unlabelled (legacy) row composes no stage segment at
		// all (the edition year and Region segment below apply to every row, #731).
		StageToken: microsoftStageToken(model.DispatchLabels(ctx)),
		// The edition year joins the name's Event segment when the event name has none (#731),
		// read from the stored brief so a retry composes the same name. The name's Region segment
		// is the one input taken from the request (GeoTargets above); a retry whose first listed
		// country moved to another region still finds its campaign, because the client's
		// find-first checks the name under every region.
		EditionYear: briefEditionYear(brief),
	}

	// customer_id is the OPTIONAL parent manager (MCC) account the ad account is accessed
	// through; it lives in the connection's ProviderConfig (not the credential blob). NOTE the
	// key is `customer_id` — the Microsoft connection service persists it there
	// (connection.go buildMicrosoftAdsResult / CreateMicrosoftAds), NOT `login_customer_id`
	// (that is the Google Ads key). Reading the wrong key would silently drop the CustomerId
	// header and break MCC-scoped accounts. Trimmed for the same reason as the account id.
	//
	// Built through the client cache (see cachedMicrosoftClient), so a dispatch burst reuses ONE
	// client — and therefore ONE OAuth token — instead of re-minting per call. Every validation
	// above still runs on the FRESH row on every dispatch; only construction is cached.
	client := d.cachedMicrosoftClient(brief.ProjectID, platform, res, creds, accountID)

	// The remarketing lists must each be a remarketing list on this account BEFORE anything is
	// created (one GetAudiencesByIds read), so an unknown or wrong-typed id fails the job with
	// nothing created rather than degrading a campaign that already exists.
	if len(cfg.AudienceIDs) > 0 || len(cfg.ExcludedAudienceIDs) > 0 {
		if err := client.CheckRemarketingLists(ctx, cfg.AudienceIDs, cfg.ExcludedAudienceIDs); err != nil {
			return nil, notCreated(err)
		}
	}
	// Likewise every shared negative keyword list must be one on this account BEFORE anything is
	// created (one GetSharedEntities read), so an unknown id fails the job with nothing created.
	if len(cfg.SharedNegativeKeywordListIDs) > 0 {
		if err := client.CheckSharedNegativeKeywordLists(ctx, cfg.SharedNegativeKeywordListIDs); err != nil {
			return nil, notCreated(err)
		}
	}
	// And every ad group's remarketing lists (#563 gap 12), one read per group naming any.
	if err := checkMicrosoftAdGroupLists(ctx, client, cfg); err != nil {
		return nil, notCreated(err)
	}
	// And every conversion goal must exist on this account, usable, BEFORE anything is created
	// (one GetConversionGoalsByIds read): LFX never creates a goal, so a miss fails the job with
	// nothing created.
	if len(cfg.ConversionGoalIDs) > 0 {
		if err := client.CheckConversionGoals(ctx, cfg.ConversionGoalIDs); err != nil {
			return nil, notCreated(err)
		}
	}

	// The Microsoft client's contract (mirrors the siblings): a non-nil result with an error is
	// an UNCONFIRMED partial (the campaign/tree MAY exist upstream — verify before retrying),
	// while (nil, err) means NOTHING was created. Release the claim ONLY when result==nil; a
	// partial whose CampaignID may be empty still means "may exist", so gating on an empty
	// CampaignID would wrongly release the claim and invite a duplicate.
	result, cerr := client.CreateCampaign(ctx, in)
	if cerr != nil {
		if result == nil {
			return nil, notCreated(fmt.Errorf("microsoft campaign creation failed before any upstream create: %w", cerr))
		}
		// A non-nil result means the create got far enough to have produced upstream state
		// (a campaign, or a campaign + ad group), so the outcome is UNCONFIRMED and the claim
		// is RETAINED for reconcile rather than released.
		//
		// This deliberately does NOT try to separate "definitely rejected" from "genuinely
		// ambiguous". The client sets AlreadyExisted only on the SUCCESS path
		// (adgroup_ad.go:363, immediately before `return r, nil`), so it is always false here
		// — a check on it would be dead code that reads like a real distinction. Making that
		// separation real needs the client to classify its own partials, which is its own
		// change.
		return campaignFromMicrosoft(ctx, result, cfg), fmt.Errorf("microsoft campaign creation UNCONFIRMED (a partial campaign may exist — verify before retrying): %w", cerr)
	}
	// The image extension is attached only to a CONFIRMED campaign, and its failure degrades
	// the campaign rather than failing the job: the campaign exists, so an error here would
	// retain the claim for a reconcile that cannot re-run this step (see attachMicrosoftImage).
	bidApplied = result.BidApplied
	degraded := d.attachMicrosoftImage(ctx, client, result, img)
	if d.attachMicrosoftTextExtensions(ctx, client, result, cfg) {
		degraded = true
	}
	// The structured snippets follow the same rule (attachMicrosoftStructuredSnippets).
	if attachMicrosoftStructuredSnippets(ctx, client, result, cfg) {
		degraded = true
	}
	// And the logo extension (attachMicrosoftLogo): one per campaign, none added on a retry onto
	// a campaign that already has one.
	if attachMicrosoftLogo(ctx, client, result, logo) {
		degraded = true
	}
	// The negatives follow the same rule: only on a CONFIRMED campaign, and a shortfall degrades
	// it rather than failing the job (applyMicrosoftNegativeKeywords).
	if applyMicrosoftNegativeKeywords(ctx, client, result, negatives) {
		degraded = true
	}
	// And the shared negative keyword lists, on the confirmed campaign
	// (applyMicrosoftSharedNegativeLists).
	if applyMicrosoftSharedNegativeLists(ctx, client, result, cfg) {
		degraded = true
	}
	// And the remarketing lists, on the confirmed ad group (applyMicrosoftAudiences).
	if applyMicrosoftAudiences(ctx, client, result, cfg) {
		degraded = true
	}
	// And, for several ad groups (#563 gap 12), the groups not created and each created group's
	// negatives and lists (applyMicrosoftAdGroupExtras).
	if applyMicrosoftAdGroupExtras(ctx, client, result, cfg, groupNegatives) {
		degraded = true
	}
	camp = campaignFromMicrosoft(ctx, result, cfg)
	if degraded {
		camp.Status = campaignStatusCreatedDegraded
	}
	return camp, nil
}

// PreflightCreate refuses, before the create job exists, a microsoftConfig whose bidding cannot be
// created as asked (see microsoftBidPlan), whose caller ad copy (#563: headlines, descriptions,
// path1, path2) is wrong-typed, gated off by MICROSOFT_AD_COPY_ENABLED or breaks
// microsoft.ValidateCallerAdCopy, whose sitelinks or callouts are gated off or break their rules
// (#563, checkMicrosoftTextExtensions), or whose negativeKeywords are gated off or break their
// rules (#563, checkMicrosoftNegativeKeywords). It never calls Microsoft, so every other outcome
// is ErrPreflightNotApplicable; a config that does not decode is left to Dispatch (except a
// wrong-typed `bidding`, copy field, `sitelinks`, `callouts` or `negativeKeywords`, refused here
// by checkBiddingShape, checkMicrosoftAdCopyShape, checkMicrosoftTextExtensionsShape and
// checkMicrosoftNegativeKeywordsShape), which reports it as the job failure, as Reddit's
// pre-check does.
func (d *MicrosoftDispatcher) PreflightCreate(_ context.Context, _ string, _ model.Provider, config json.RawMessage) error {
	// A wrong-typed `bidding` is a synchronous 400 even though other type errors are not.
	if err := checkBiddingShape(config, "microsoftConfig"); err != nil {
		return err
	}
	// So is a wrong-typed caller ad copy field (#563).
	if err := checkMicrosoftAdCopyShape(config); err != nil {
		return err
	}
	// So is a wrong-typed sitelinks or callouts (#563).
	if err := checkMicrosoftTextExtensionsShape(config); err != nil {
		return err
	}
	// So is a wrong-typed `negativeKeywords` (#563), for the same reason.
	if err := checkMicrosoftNegativeKeywordsShape(config); err != nil {
		return err
	}
	// So is a wrong-typed remarketing list input (#563 gap 4).
	if err := checkMicrosoftAudiencesShape(config); err != nil {
		return err
	}
	// And a wrong-typed excludedGeoTargets, proximityTargets or languages (#563 gaps 5-6).
	if err := checkMicrosoftCreateTargetingShape(config); err != nil {
		return err
	}
	// And a non-boolean searchPartners (#563 gap 11).
	if err := checkMicrosoftSearchNetworkShape(config); err != nil {
		return err
	}
	// And a wrong-typed adSchedules (#563 gap 10).
	if err := checkMicrosoftAdScheduleShape(config); err != nil {
		return err
	}
	// And a wrong-typed bid adjustment object (#563 gap 8).
	if err := checkMicrosoftBidAdjustmentsShape(config); err != nil {
		return err
	}
	// And a wrong-typed sharedNegativeKeywordListIds (#563 gap 9).
	if err := checkMicrosoftSharedNegativeListsShape(config); err != nil {
		return err
	}
	// And a wrong-typed structuredSnippets (#563 gap 13).
	if err := checkMicrosoftStructuredSnippetsShape(config); err != nil {
		return err
	}
	// And a wrong-typed logoAssetId or logoBusinessName (#563 gap 13).
	if err := checkMicrosoftLogoShape(config); err != nil {
		return err
	}
	// And a wrong-typed adGroups (#563 gap 12).
	if err := checkMicrosoftAdGroupsShape(config); err != nil {
		return err
	}
	// And a wrong-typed conversionGoalIds (#563 gap 7).
	if err := checkMicrosoftConversionGoalsShape(config); err != nil {
		return err
	}
	// BEST-EFFORT decode (PR #332 review): encoding/json fills every field it can and skips a
	// field with the wrong type, so an unrelated broken field (a string budget) must not let an
	// invalid bidding fail open into a 202. The bid plan runs on what decoded; a field that did
	// not decode is its zero value, which no plan rule reads as a refusal. The decode error itself
	// stays "not applicable" — only bidding, the caller ad copy, sitelinks/callouts,
	// negativeKeywords, the remarketing lists, the create-time targeting, the search network, the ad
	// schedule, the bid adjustments, the shared negative keyword lists, the structured snippets,
	// the ad groups, the conversion goals and the logo extension are promised as synchronous 400s.
	var cfg microsoftConfig
	_ = unmarshalPlatformConfig(config, "microsoftConfig", &cfg)
	if _, err := microsoftBidPlan(cfg); err != nil {
		return err
	}
	// Caller ad copy (#563): the deployment gate and microsoft.ValidateCallerAdCopy, as a 400.
	if err := checkMicrosoftAdCopy(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftTextExtensions(cfg); err != nil {
		return err
	}
	if _, err := checkMicrosoftNegativeKeywords(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftAudiences(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftCreateTargeting(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftSearchNetwork(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftAdSchedule(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftBidAdjustments(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftSharedNegativeLists(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftStructuredSnippets(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftLogo(cfg); err != nil {
		return err
	}
	if _, err := checkMicrosoftAdGroups(cfg); err != nil {
		return err
	}
	if err := checkMicrosoftConversionGoals(cfg); err != nil {
		return err
	}
	return domain.ErrPreflightNotApplicable
}

// microsoftBidPlan resolves microsoftConfig's bidding choice.
//
//   - bidding omitted, no cpcBid: AUTOMATIC — the campaign gets the MaxClicks strategy and its
//     ad group no bid.
//   - bidding omitted, cpcBid set: MANUAL at cpcBid. This is the legacy field keeping the
//     meaning it had before LFXV2-2665 (an EnhancedCpc campaign whose ad group bids cpcBid), now
//     recorded as manual so the row and the bid lever agree with what was created.
//   - bidding manual: bidAmount is the ad-group CpcBid. A cpcBid alongside it must be the same
//     amount — two different starting bids are refused rather than one silently winning.
//   - bidding automatic with any cpcBid: refused, since MaxClicks ignores the ad group bid.
//
// A manual amount must also be within the bounds the bid lever applies on Microsoft
// (microsoft.ValidateMaxCPCBid), so a campaign this path creates can always be re-bid there.
func microsoftBidPlan(cfg microsoftConfig) (bidPlan, error) {
	const key = "microsoftConfig"
	if cfg.Bidding != nil && (cfg.Bidding.Strategy == biddingStrategyMaxConversions || cfg.Bidding.Strategy == biddingStrategyTargetCpa) {
		return microsoftConversionPlan(cfg)
	}
	if cfg.Bidding == nil && cfg.CpcBid != 0 {
		amount := cfg.CpcBid
		return microsoftManualPlan(key, &biddingConfig{Strategy: biddingStrategyManual, BidAmount: &amount}, "cpcBid")
	}
	plan, err := resolveBidding(key, cfg.Bidding)
	if err != nil {
		return bidPlan{}, err
	}
	if !plan.manual() {
		if cfg.CpcBid != 0 {
			return bidPlan{}, biddingInvalid(key, "cpcBid sets a manual ad group bid, which the automatic (MaxClicks) strategy ignores; remove cpcBid, or choose strategy \"manual\" with bidAmount")
		}
		return plan, nil
	}
	if cfg.CpcBid != 0 && cfg.CpcBid != plan.amount {
		return bidPlan{}, biddingInvalid(key, "cpcBid %s and bidAmount %s name two different starting bids; send bidAmount only", formatBid(cfg.CpcBid), formatBid(plan.amount))
	}
	return microsoftManualPlan(key, cfg.Bidding, "bidding.bidAmount")
}

// microsoftManualPlan validates a manual starting bid against the generic rules and Microsoft's.
//
// PRECISION: at most two decimal places, mirroring metaBidPlan. A Microsoft bid is a plain decimal
// in the account currency (Bid.Amount), and the bid is sent as the ad group's CpcBid only AFTER the
// campaign POST, so an amount Microsoft cannot hold must be refused here, before anything exists,
// rather than rounded or refused mid-tree. Two decimals is the finest minor unit of the currencies
// these accounts use; the account currency is not known before dispatch (the create path never
// reads it), so a zero-decimal account (JPY) is not checked for whole units here — Microsoft's own
// validation of the account currency decides that, as ValidateMaxCPCBid's comment already states.
func microsoftManualPlan(key string, b *biddingConfig, field string) (bidPlan, error) {
	plan, err := resolveBidding(key, b)
	if err != nil {
		return bidPlan{}, err
	}
	if _, ok := exactScaled(plan.amount, 100); !ok {
		return bidPlan{}, biddingInvalid(key, "%s %s has more than two decimal places; Microsoft Advertising bids are set in the account currency to at most two, so it is refused rather than rounded", field, formatBid(plan.amount))
	}
	if verr := microsoft.ValidateMaxCPCBid(plan.amount); verr != nil {
		reason, ok := microsoft.BidAmountReason(verr)
		if !ok {
			reason = "the bid is not accepted by Microsoft Advertising"
		}
		return bidPlan{}, biddingInvalid(key, "%s: %s", field, reason)
	}
	return plan, nil
}

// microsoftBiddingScheme maps a plan to the campaign BiddingScheme the client sends.
func microsoftBiddingScheme(plan bidPlan) string {
	if plan.conversions {
		return microsoft.BidSchemeMaxConversions
	}
	if plan.manual() {
		return microsoft.BidSchemeEnhancedCpc
	}
	return microsoft.BidSchemeMaxClicks
}

// microsoftKeywords maps the wire-shaped keyword config to the platform client's Keyword
// type. Returns nil for an empty input so an omitted "keywords" field stays nil rather than
// becoming an empty non-nil slice (which would read as "targeting was requested and produced
// nothing"). Mirrors googleAdsKeywords.
//
// No validation here: the client owns it (microsoft.validateKeywords), so a create and any
// future caller cannot drift apart on what a valid keyword is.
func microsoftKeywords(in []microsoftKeywordConfig) []microsoft.Keyword {
	if len(in) == 0 {
		return nil
	}
	out := make([]microsoft.Keyword, len(in))
	for i, kw := range in {
		out[i] = microsoft.Keyword{Text: kw.Text, MatchType: kw.MatchType}
	}
	return out
}

// microsoftSnapshotConfig returns the copy of cfg that is persisted to config_snapshot
// (stored UNENCRYPTED and indexed).
//
// microsoftConfig carries NO URL field: the ad's destination (FinalUrls) is the BRIEF's
// registration URL plus the client's utm_* params and is never part of this struct, so it
// never reaches the snapshot. The one field reduced here is TimeZone: it is meant to be a
// Microsoft enum value but the client does NOT validate it (it is forwarded as-is), so it is
// effectively caller free text, and it goes through sanitizeSnapshotText — the helper X's
// tweetText uses — which reduces any link-shaped run to scheme+host. Every real enum value is
// a bare identifier and passes through unchanged.
//
// Keywords[].Text goes through sanitizeSnapshotText too. A keyword is caller text bound for the
// unencrypted snapshot — validateKeywords only trims, length-checks and validates the match
// type, so `https://example.test/reset/SECRET?token=VALUE` or `example.org/reset/SECRET` is a
// valid keyword — and a link's PATH can carry a token as readily as its query
// (knowledge base: caller-url-must-be-redacted-before-errors-steps-and-snapshots). So the
// snapshot is a REDACTED record, not a verbatim one: a path-like targeting term is reduced too
// (`k8s.io/docs tutorial` is stored as `k8s.io tutorial`). What Microsoft receives is not
// snapshot-redacted; it is subject only to the client's own validation (trimmed, match type
// canonicalized, case-insensitive duplicates dropped).
//
// Also kept verbatim, because they cannot carry a URL by construction: Budget and CpcBid
// (numbers), StartDate/EndDate (YYYY-MM-DD, validated by the client before anything is
// created), Keywords[].MatchType (only Exact/Phrase/Broad gets past the client, and a
// snapshot is only written once it has) and GeoTargets (ISO 3166-1 alpha-2 codes,
// shape-checked by the client before anything is sent).
//
// cfg is passed by value and Keywords is REALLOCATED before any element is rewritten, so the
// returned copy shares nothing that is mutated: the config Dispatch sends is untouched.
func microsoftSnapshotConfig(cfg microsoftConfig) microsoftConfig {
	snapshot := cfg
	snapshot.TimeZone = sanitizeSnapshotText(cfg.TimeZone)
	// ImageAltText is caller free text like TimeZone. ImageAssetID needs no reduction: by the
	// time a snapshot is written resolveMicrosoftImage has replaced it with the canonical uuid.
	snapshot.ImageAltText = sanitizeSnapshotText(cfg.ImageAltText)
	// The logo's business name (#563 gap 13) likewise; LogoAssetID is the canonical uuid by then
	// (resolveMicrosoftLogo).
	snapshot.LogoBusinessName = sanitizeSnapshotText(cfg.LogoBusinessName)
	// The caller ad copy (#563) is caller free text bound for the same unencrypted column, so it
	// is reduced the same way. Both slices are REALLOCATED before they are rewritten.
	snapshot.Headlines = sanitizeSnapshotTexts(cfg.Headlines)
	snapshot.Descriptions = sanitizeSnapshotTexts(cfg.Descriptions)
	snapshot.Path1 = sanitizeSnapshotText(cfg.Path1)
	snapshot.Path2 = sanitizeSnapshotText(cfg.Path2)
	if cfg.Keywords != nil {
		snapshot.Keywords = make([]microsoftKeywordConfig, len(cfg.Keywords))
		copy(snapshot.Keywords, cfg.Keywords)
		for i := range snapshot.Keywords {
			snapshot.Keywords[i].Text = sanitizeSnapshotText(snapshot.Keywords[i].Text)
		}
	}
	// Sitelinks and callouts (#563) are copied before they are reduced, because the caller's
	// slices share their backing arrays with the config sent to Microsoft. The destination is
	// reduced as googleAdsConfig.sitelinks' is; the copy is free text like the keywords.
	if cfg.Sitelinks != nil {
		snapshot.Sitelinks = make([]microsoftSitelinkConfig, len(cfg.Sitelinks))
		for i, s := range cfg.Sitelinks {
			snapshot.Sitelinks[i] = microsoftSitelinkConfig{
				Text:         sanitizeSnapshotText(s.Text),
				Description1: sanitizeSnapshotText(s.Description1),
				Description2: sanitizeSnapshotText(s.Description2),
				FinalURL:     sanitizeSnapshotURL(s.FinalURL),
			}
		}
	}
	snapshot.Callouts = sanitizeSnapshotTexts(cfg.Callouts)
	// Structured snippets (#563 gap 13) are caller free text too, copied before they are reduced
	// for the same reason.
	if cfg.StructuredSnippets != nil {
		snapshot.StructuredSnippets = make([]microsoftStructuredSnippetConfig, len(cfg.StructuredSnippets))
		for i, s := range cfg.StructuredSnippets {
			snapshot.StructuredSnippets[i] = microsoftStructuredSnippetConfig{
				Header: sanitizeSnapshotText(s.Header),
				Values: sanitizeSnapshotTexts(s.Values),
			}
		}
	}
	// A radius target's name (#563) is caller free text too: copied before it is reduced, since
	// the caller's slice shares its backing array with the config sent to Microsoft.
	if cfg.ProximityTargets != nil {
		snapshot.ProximityTargets = make([]microsoftProximityConfig, len(cfg.ProximityTargets))
		copy(snapshot.ProximityTargets, cfg.ProximityTargets)
		for i := range snapshot.ProximityTargets {
			snapshot.ProximityTargets[i].Name = sanitizeSnapshotText(snapshot.ProximityTargets[i].Name)
		}
	}
	// The ad groups (#563 gap 12) carry the same caller free text per group, copied before they
	// are reduced. Their negatives are the validated lists, as below.
	if cfg.AdGroups != nil {
		snapshot.AdGroups = make([]microsoftAdGroupConfig, len(cfg.AdGroups))
		for i, g := range cfg.AdGroups {
			sg := g
			sg.NameSuffix = sanitizeSnapshotText(g.NameSuffix)
			sg.Headlines = sanitizeSnapshotTexts(g.Headlines)
			sg.Descriptions = sanitizeSnapshotTexts(g.Descriptions)
			sg.Path1 = sanitizeSnapshotText(g.Path1)
			sg.Path2 = sanitizeSnapshotText(g.Path2)
			if g.Keywords != nil {
				sg.Keywords = make([]microsoftKeywordConfig, len(g.Keywords))
				copy(sg.Keywords, g.Keywords)
				for j := range sg.Keywords {
					sg.Keywords[j].Text = sanitizeSnapshotText(sg.Keywords[j].Text)
				}
			}
			snapshot.AdGroups[i] = sg
		}
	}
	// NegativeKeywords (#563) needs no reduction: by the time a snapshot is written Dispatch has
	// replaced the list with the VALIDATED one, whose text is letters, digits, spaces and & ' - .
	// only, so it cannot carry a link (no ':' or '/').
	return snapshot
}

// campaignFromMicrosoft maps the client result to the persistence model.
func campaignFromMicrosoft(ctx context.Context, r *microsoft.CampaignResult, cfg microsoftConfig) *model.Campaign {
	c := &model.Campaign{
		PlatformCampaignID: r.CampaignID,
		CampaignName:       r.CampaignName,
		Status:             campaignStatusCreated,
	}
	// Persist the budget/type/config the caller supplied (Microsoft uses a DAILY budget).
	// ConfigSnapshot captures the validated config; parity with the sibling adapters (a NULL
	// budget/type/config_snapshot row would lose the configuration). It is built from a
	// SANITIZED COPY (microsoftSnapshotConfig), never cfg itself: config_snapshot is stored
	// UNENCRYPTED, and the unvalidated free-text timeZone is scrubbed of any link it carries
	// before it gets there.
	// The flight dates are recorded as Meta's are, so the brief view paces the campaign over its
	// flight — but ONLY when the client confirms it created the ad group carrying them
	// (r.FlightApplied, set on a successful result only). A reused ad group keeps its existing
	// schedule and a partial may never have reached the ad group, so both record no dates, as
	// absent dates do; the snapshot still keeps what was asked for.
	startDate, endDate := "", ""
	if r.FlightApplied {
		startDate, endDate = cfg.StartDate, cfg.EndDate
	}
	applyCampaignConfig(ctx, c, cfg.Budget, false, startDate, endDate, microsoftSnapshotConfig(cfg))
	if raw, err := json.Marshal(r); err != nil {
		// Near-impossible for this plain struct, but do NOT swallow it: on an ambiguous-orphan
		// path Result is the sole carrier of the reconcile-by-name payload (campaign/ad-group/ad
		// names + Steps), so a silently-empty Result loses reconciliation data precisely when
		// it's most needed. Log it (the row is still persisted with its id/status). Mirrors the
		// meta/linkedin adapters.
		slog.WarnContext(ctx, "failed to marshal microsoft campaign result blob (Result left empty)",
			"campaign_id", c.PlatformCampaignID, "error", err)
	} else {
		c.Result = raw
	}
	return c
}

// validateMicrosoftConnection checks a resolved connection is usable and returns the decoded
// credentials + trimmed account id. Shared by Dispatch and ToggleStatus so a create and a
// toggle accept EXACTLY the same connections; each caller applies its own error wrapping
// (Dispatch wraps with notCreated for claim semantics, the toggle path does not).
//
// The account id is trimmed ONCE and the trimmed value returned, so a whitespace-padded id
// can't pass the empty check here and then fail the client's digits-only validation as a
// confusing downstream error.
// Every defect below is tagged for its AUDIENCE here, at the point of detection, following
// validateGoogleAdsCredentials. Untagged, all four fell to each handler's default arm and
// answered 503 — "the platform did not respond" about a platform that was never contacted,
// with a remedy (retry) that no amount of waiting can satisfy, since only a human editing
// the connection can fix it. The 409 arm at internal/service/brief.go is the correct answer.
// Tagging HERE rather than in each caller is what keeps Dispatch and ToggleStatus from
// having to agree about it; the named return plus defer means a return site added later
// cannot forget to re-attribute the error to the LF system row.
func validateMicrosoftConnection(projectID string, res *resolved) (creds microsoftCreds, accountID string, err error) {
	defer func() { err = res.systemScoped(err) }()
	if res.status != model.StatusActive {
		return creds, "", fmt.Errorf("%w: %w: microsoft connection for project %s is %s, not active",
			domain.ErrConnectionNotUsable, domain.ErrConnectionInactive, projectID, res.status)
	}
	if err := json.Unmarshal(res.plaintext, &creds); err != nil {
		// The unmarshal error is DROPPED, not wrapped: it is derived from the DECRYPTED
		// credential blob and encoding/json quotes its input. Full rationale on
		// validateGoogleAdsCredentials, which this follows.
		return creds, "", fmt.Errorf("%w: %w: microsoft credentials for project %s are not valid JSON",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsUndecodable, projectID)
	}
	// TRIM before the completeness check and RETURN the trimmed values. Without the trim a
	// whitespace-only credential passes as "present", so CreateCampaign runs and its first
	// lookup fails on the bad credential — a failure that returns a non-nil partial and is
	// therefore classified UNCONFIRMED, RETAINING the claim for what is really a local config
	// error where nothing was ever created upstream.
	creds.ClientID = strings.TrimSpace(creds.ClientID)
	creds.ClientSecret = strings.TrimSpace(creds.ClientSecret)
	creds.DeveloperToken = strings.TrimSpace(creds.DeveloperToken)
	creds.RefreshToken = strings.TrimSpace(creds.RefreshToken)
	if creds.ClientID == "" || creds.ClientSecret == "" || creds.DeveloperToken == "" || creds.RefreshToken == "" {
		return creds, "", fmt.Errorf("%w: %w: microsoft credentials are incomplete (need clientId, clientSecret, developerToken, refreshToken)",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsIncomplete)
	}
	accountID = strings.TrimSpace(res.accountID)
	if accountID == "" {
		// BOTH sentinels: ErrConnectionNotUsable decides the HTTP status, ErrAccountNotSelected
		// names the reason for the log line's fixed vocabulary (unusableConnectionReason).
		// creds is returned ALONGSIDE the error rather than zeroed: by this point the
		// credential has passed every other check, and the discovery path needs exactly
		// that — a valid credential on a connection that has chosen no account. Every
		// dispatch caller checks err first and so cannot observe the value.
		return creds, "", fmt.Errorf("%w: %w: microsoft connection for project %s has no account id (customer account id)",
			domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected, projectID)
	}
	return creds, accountID, nil
}

// ListAccounts discovers the Microsoft Advertising accounts reachable via the project's
// stored, encrypted connection credential, across every customer that credential can reach.
//
// It satisfies the service-side AccountLister interface, which Orchestrator.ReadAccounts
// type-asserts on the dispatcher for the requested platform.
//
// It deliberately does NOT require an account id. Discovery exists to answer "which ad
// account should this connection use?", so demanding one would make the endpoint reachable
// only by connections that no longer need it — the account-less connection it is meant to
// rescue is exactly the one it would refuse. Meta's discovery path draws the same
// distinction; see resolveMetaDiscoveryClient.
func (d *MicrosoftDispatcher) ListAccounts(ctx context.Context, projectID string, platform model.Provider) ([]model.AccessibleAccount, error) {
	res, err := d.creds.resolve(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	// Shares validateMicrosoftConnection with the dispatch path rather than repeating its
	// status/decode/completeness rules: duplicating them would let the two drift, so a
	// credential rejected at dispatch could be accepted here — which makes a discovery
	// endpoint actively misleading rather than merely permissive. Only the account-id
	// outcome is tolerated, and only because it is the state this endpoint serves.
	creds, _, verr := validateMicrosoftConnection(projectID, res)
	if verr != nil && !errors.Is(verr, domain.ErrAccountNotSelected) {
		return nil, res.systemScoped(verr)
	}
	// AccountConfig is left ZERO — no AccountID and, deliberately, no CustomerID.
	//
	// Naming an ACCOUNT would narrow the response to a subset of the question, which is the
	// same reason meta's discovery client carries a zero AccountConfig. CustomerID is the
	// less obvious half: passing the connection's stored one looks like harmless scoping,
	// but discoveryCustomerIDs treats a configured customer as the COMPLETE answer and
	// returns early without enumerating any other. An ordinary configured connection would
	// therefore have listed only that one customer's accounts while this endpoint's own
	// description promises every customer the credential reaches — the endpoint would have
	// contradicted itself for exactly the connections most likely to use it.
	//
	// Empty means "discover them", which is the question being asked.
	client := microsoft.NewClient(
		microsoft.Credentials{
			ClientID:       creds.ClientID,
			ClientSecret:   creds.ClientSecret,
			DeveloperToken: creds.DeveloperToken,
			RefreshToken:   creds.RefreshToken,
		},
		microsoft.AccountConfig{},
		d.opts...,
	)
	adAccounts, lerr := client.ListAdAccounts(ctx)
	if lerr != nil {
		return nil, lerr
	}
	// make(..., 0, n), never nil: a credential that legitimately reaches zero accounts is
	// an empty ANSWER, not an error, and Orchestrator.ReadAccounts rejects a nil result as
	// a contract violation precisely so empty keeps its meaning.
	accounts := make([]model.AccessibleAccount, 0, len(adAccounts))
	for _, a := range adAccounts {
		accounts = append(accounts, model.AccessibleAccount{ID: a.ID, Label: microsoftAccountLabel(a)})
	}
	return accounts, nil
}

// microsoftAccountLabel builds the string a picker shows for one account.
//
// It never returns "" for an account carrying any identifying information: Name is nillable
// in Microsoft's schema, so it falls back to the account Number and then to the id — a blank
// row in a picker is unpickable, and the id is what actually gets stored. The Number is
// appended when both are present because it is what the Microsoft Advertising UI shows, so
// a user recognises the account by it rather than by the id.
//
// Unusable accounts are LABELLED, not filtered — the same discipline meta's discovery uses.
// Dropping them would answer "your credential reaches no accounts" about an account sitting
// right there; returning them unmarked is worse still, because a suspended, paused or
// viewer-only account then looks exactly as selectable as a writable one and the refusal
// arrives later at dispatch, with no way back to this list.
//
// The client carries purpose-built renderings for exactly this: StatusLabel() maps a
// KNOWN-BAD lifecycle status ("" for a good or unrecognised one, so an unexpected value is
// never labelled as a defect), and PauseLabel() names who paused it, rendering an
// undocumented flag verbatim rather than guessing. Role is reported separately because it is
// a different question — an ACTIVE, unpaused account the credential can only READ is still
// unusable for a create, and Usable() already encodes that deny-list.
func microsoftAccountLabel(a microsoft.AdAccount) string {
	name := strings.TrimSpace(a.Name)
	number := strings.TrimSpace(a.Number)
	switch {
	case name != "" && number != "":
		name += " (" + number + ")"
	case name == "" && number != "":
		name = number
	case name == "":
		name = a.ID
	}

	var notes []string
	if s := a.StatusLabel(); s != "" {
		notes = append(notes, s)
	}
	if p := a.PauseLabel(); p != "" {
		notes = append(notes, p)
	}
	// Only when nothing above already explains it. Usable() is false for TWO independent
	// reasons and they are not the same message to an operator: a status that is not "Active"
	// (including an ABSENT or unrecognised one, which StatusLabel renders as nothing), and a
	// role with no evidence of write. Blaming the role for a missing status sends someone to
	// check permissions that are fine — {Status:"", RoleID:41} is writable and unconfirmed,
	// not read-only. Saying "read-only" twice for an account that is also suspended would be
	// noise, which is why this arm runs only when nothing above spoke.
	if len(notes) == 0 && !a.Usable() {
		// The SAME comparison Usable() makes, deliberately — not a trimmed one. This arm's only
		// job is to explain a decision Usable() already took, so any predicate that can disagree
		// with it explains the wrong thing: for Status " Active " the exact gate denies (padding
		// is not "Active") while a trimmed test reads it as Active and blames the role instead —
		// reintroducing precisely the role-blaming mislabel this arm exists to remove. Padding is
		// unlikely (Status is unmarshalled from AccountLifeCycleStatus with no normalization) but
		// the coupling is the point: if Usable() ever starts trimming, this must trim with it.
		if a.Status != "Active" {
			notes = append(notes, "account status could not be confirmed")
		} else {
			notes = append(notes, "not writable with this credential")
		}
	}
	if len(notes) > 0 {
		return name + " — " + strings.Join(notes, ", ")
	}
	return name
}

// ProbeConnection verifies the project's stored Microsoft Advertising connection against
// Microsoft itself: it refreshes the stored credential and enumerates every ad account that
// credential reaches, then checks the configured account is among them.
//
// It satisfies the service-side ConnectionProber interface, type-asserted by
// Orchestrator.ProbeConnection for the connection-test endpoint. Read-only: it creates,
// changes and deletes nothing.
//
// d.creds.resolveOwned, never d.creds.resolve — see GoogleAdsDispatcher.ProbeConnection for
// the shared rationale. This is a different resolver from ListAccounts above, which keeps the
// forced-system entry point because discovery and a connection test ask different questions.
//
// Membership in ListAdAccounts' answer is a real verdict here because that method fails a
// partial enumeration rather than returning a short list — its own doc states the rule ("an
// incomplete answer is an ERROR, never a short list") — so an account absent from a list that
// was returned at all is genuinely not reachable by this credential.
//
// The configured customer_id is checked twice, against two different authorities. Its SHAPE is
// checked here before anything is sent (customerIDNotUsable, below); whether Microsoft will
// enumerate under it at all is checked by Microsoft, and a refusal comes back as a 400 that
// microsoft.ProbeConfiguredCustomerRejected claims ahead of probeClass. Both answer with
// customer_id, because both are that field — one says it cannot name a customer, the other that
// it names one these credentials do not reach.
//
// Accounts that are suspended, paused or draft are RETURNED by ListAdAccounts, each carrying
// the reason it is unusable, and this probe deliberately accepts them. The test asks whether
// the stored credential authenticates and reaches the configured account; the account's own
// lifecycle state is a separate fact, already surfaced in the picker's label, and failing the
// connection over it would send an operator to repair a credential that is perfectly good.
func (d *MicrosoftDispatcher) ProbeConnection(ctx context.Context, projectID string, platform model.Provider) error {
	subject := probeSubject{platform: platform}
	res, err := d.creds.resolveOwned(ctx, projectID, platform)
	if err != nil {
		return err
	}
	creds, accountID, verr := validateMicrosoftConnection(projectID, res)
	if verr != nil {
		if errors.Is(verr, domain.ErrAccountNotSelected) {
			return subject.noAccountConfigured()
		}
		return res.systemScoped(verr)
	}
	subject.accountID = accountID
	// Held to the identity rule before anything is sent, for the reason the customer_id arm
	// below states at length — and it needs its own arm because the discovery client is built
	// with CustomerID only, so Client.validateAccountIDs (which calls this same function on
	// dispatch) never runs on the probe path. validateMicrosoftConnection proves the id
	// present, not that it names an account: a stored "0", or a 19-digit value above MaxInt64,
	// would otherwise cost an upstream enumeration and — if that enumeration timed out or
	// 5xx'd — take ProbeInconclusive's default and report "microsoft could not be reached" for
	// a connection every campaign request deterministically rejects: an outage to wait out
	// instead of a field on the row to correct.
	if verr := microsoft.ValidateAccountID(accountID); verr != nil {
		return subject.accountIDNotUsable()
	}
	// The probe enumerates under the SAME customer dispatch will use, and that is the whole
	// point of carrying the configured id here.
	//
	// discoveryCustomerIDs treats a configured CustomerID as the complete answer and skips
	// every other customer — which is exactly what cachedMicrosoftClient does for dispatch,
	// where the id is stashed on the receiver and rides every request as the CustomerId
	// header. A probe that left AccountConfig zero enumerated EVERY customer the credential
	// reaches, so a connection whose customer_id is stale or simply wrong still passed its
	// test whenever the account happened to be reachable under some other customer — and
	// then failed at campaign creation, under the customer actually stored. customer_id is
	// operator-settable through the connection config API, so that is a reachable state and
	// not a theoretical one.
	//
	// This is NOT the narrowing Google Ads' probe refuses. There the filter belonged to the
	// account PICKER and had nothing to do with dispatch, so absence from it proved nothing.
	// Here the narrowing IS dispatch's, so absence from the enumeration is the true statement
	// "not reachable as this connection is configured" — the verdict the operator needs.
	//
	// With no customer configured the zero AccountConfig is still right, and for the reason
	// ListAccounts documents at length: the credential is then the whole question, and only
	// walking every CustomerRole from User/Query covers the set.
	// A configured customer_id that is not an identity is a VERDICT, decided before anything
	// is sent — the same class as noAccountConfigured, and for the same reason. customer_id is
	// operator-settable through the connection config API and validateMicrosoftConnection does
	// not constrain it, so "abc" or "0" is a storable state. No request can be built from it,
	// which means the platform never evaluates the credential: the error surfaced from
	// discoveryCustomerIDs used to reach probeClass unrecognised and take ProbeInconclusive's
	// default — originally reporting OK: true, and since the `ok` contract moved, "microsoft
	// could not be reached". Both are wrong in the same way: the platform was never the
	// problem, and neither answer names the operator-settable field that is. Reporting a
	// connection unusable-as-configured is the answer the test exists to give.
	customerID := strings.TrimSpace(res.providerConfig["customer_id"])
	if verr := microsoft.ValidateCustomerID(customerID); verr != nil {
		return subject.customerIDNotUsable()
	}
	client := microsoft.NewClient(
		microsoft.Credentials{
			ClientID:       creds.ClientID,
			ClientSecret:   creds.ClientSecret,
			DeveloperToken: creds.DeveloperToken,
			RefreshToken:   creds.RefreshToken,
		},
		microsoft.AccountConfig{CustomerID: customerID},
		// This client is built here, used for one enumeration and dropped, so its
		// token refresh has no other waiter to protect and no later caller to serve.
		// Left detached it would run on the platform's own request timeout — longer
		// than the bound ProbeConnection puts on the probe — and keep a goroutine and
		// its socket alive past a probe the orchestrator already gave up on.
		append(append([]microsoft.Option(nil), d.opts...), microsoft.WithCallerScopedTokenRefresh())...,
	)
	adAccounts, lerr := client.ListAdAccounts(ctx)
	if lerr != nil {
		// Microsoft refusing the CONFIGURED customer id: the credential authenticated and
		// AccountsInfo/Query answered 400 about the customer this connection scopes everything
		// to. Answered before probeClass because it is a confirmed failure neither standard
		// predicate can state correctly — the rejection arm would blame a credential Microsoft
		// just honoured, and neither predicate claiming it is the service-defect arm, a typed
		// 500 paging us about a field the operator can see and correct. The remedy is
		// customer_id, and only this verdict says so. See
		// microsoft.ProbeConfiguredCustomerRejected for why a 400 about a DISCOVERED customer
		// deliberately stays in the defect arm.
		if microsoft.ProbeConfiguredCustomerRejected(lerr) {
			// The verdict is decided by the status and the id's provenance, never by a code —
			// see microsoft.ConfiguredCustomerRejectionCodes for why no allowlist is applied.
			// The codes are logged rather than read, so the one way this verdict can be wrong
			// (a 400 Microsoft raised about something other than the customer) leaves evidence
			// instead of silently reading as an operator's bad field. They are bounded,
			// machine-readable, and carry no upstream body text; customer_id itself is NOT
			// logged, because it is the operator's own identifier and the verdict already names
			// the field.
			slog.WarnContext(ctx, "microsoft refused the connection's configured customer_id; reporting the customer as not reachable",
				"platform", platform,
				"error_codes", microsoft.ConfiguredCustomerRejectionCodes(lerr),
			)
			return subject.customerNotReachable()
		}
		return subject.probeClass(lerr, microsoft.ProbeCredentialRejected, microsoft.ProbeInconclusive, microsoft.ProbeNotSent)
	}
	reachable := make([]string, 0, len(adAccounts))
	for _, a := range adAccounts {
		reachable = append(reachable, a.ID)
	}
	return subject.probeMembership(reachable, nil)
}

// resolveMicrosoftClient resolves + validates the project's connection and builds a client
// for the TOGGLE and METRICS paths (see validateMicrosoftConnection for the shared rules).
//
// Both callers operate on an ALREADY-CREATED campaign, so it resolves via resolveExisting,
// which follows the account the campaign was CREATED under (microsoftCreationAccountID): the
// campaign lives in that account whether it was the project's or — with the forced-system flag
// on at creation — the LF system one, and verifyMicrosoftAccountMatch below refuses any other.
func (d *MicrosoftDispatcher) resolveMicrosoftClient(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*microsoft.Client, error) {
	res, err := d.creds.resolveExisting(ctx, projectID, platform, microsoftCreationAccountID(campaign))
	if err != nil {
		return nil, err
	}
	creds, accountID, err := validateMicrosoftConnection(projectID, res)
	if err != nil {
		return nil, err
	}
	return d.cachedMicrosoftClient(projectID, platform, res, creds, accountID), nil
}

// cachedMicrosoftClient returns the client for this connection, building it only when there is no
// live entry for the row identity the credential just resolved from.
//
// Reusing the CLIENT is what removes the OAuth exchange — the token is cached on the instance, so
// a client rebuilt per call re-mints it however cheap the credential lookup became. The validation
// is the credential's own (row id + version), so a rotation invalidates the client in the same
// step that invalidates the credential; a stale client is a stale credential.
//
// It takes the already-validated creds and account id rather than re-deriving them, so the
// status/decode/completeness rules still run on the FRESH row on every call: only construction is
// cached, and a connection that has since gone inactive is refused by its caller before it ever
// reaches this cache.
//
// Not applied to the DISCOVERY path, which deliberately builds a client with a ZERO AccountConfig
// — no account and no customer — because naming either narrows the answer discovery exists to give.
// That client is a different object under the same connection identity, so caching it under this
// key would let a discovery call and a dispatch call serve each other's client.
func (d *MicrosoftDispatcher) cachedMicrosoftClient(projectID string, platform model.Provider, res *resolved, creds microsoftCreds, accountID string) *microsoft.Client {
	key, connID, version := res.cacheIdentity(projectID, platform)
	build := func() *microsoft.Client {
		return microsoft.NewClient(
			microsoft.Credentials{
				ClientID:       creds.ClientID,
				ClientSecret:   creds.ClientSecret,
				DeveloperToken: creds.DeveloperToken,
				RefreshToken:   creds.RefreshToken,
			},
			microsoft.AccountConfig{
				AccountID:  accountID,
				CustomerID: strings.TrimSpace(res.providerConfig["customer_id"]),
				Label:      res.label,
			},
			d.opts...,
		)
	}
	built, err := d.clients.buildOnce(key, connID, version, func() (any, error) {
		return build(), nil
	})
	if err != nil {
		// Unreachable: the closure above never returns an error. Build directly rather than
		// propagating, so this helper keeps its total signature.
		return build()
	}
	client, isClient := built.(*microsoft.Client)
	if !isClient {
		// Unreachable: this cache is written only by the closure above. Rebuild rather than
		// assert, so a future second writer cannot turn a type confusion into a panic.
		return build()
	}
	return client
}

// microsoftRunStatus maps the service's run-state vocabulary to Microsoft's Status enum.
func microsoftRunStatus(status string) (string, error) {
	switch status {
	case model.CampaignRunActive:
		return microsoft.StatusActive, nil
	case model.CampaignRunPaused:
		return microsoft.StatusPaused, nil
	default:
		return "", fmt.Errorf("unsupported campaign run status %q (want %q or %q)", status, model.CampaignRunActive, model.CampaignRunPaused)
	}
}

// microsoftChildIDs pulls the ad-group and ad ids out of the persisted result blob. The blob
// is campaignFromMicrosoft's marshal of microsoft.CampaignResult, whose json tags are
// lowerCamel; the shape is pinned by a round-trip test.
func microsoftChildIDs(campaign *model.Campaign) (adGroupID, adID string) {
	if campaign == nil || len(campaign.Result) == 0 {
		return "", ""
	}
	var blob struct {
		AdGroupID string `json:"adGroupId"`
		AdID      string `json:"adId"`
	}
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return "", ""
	}
	return blob.AdGroupID, blob.AdID
}

// microsoftCreationAccountID reports the ad account the campaign was CREATED under, or ""
// when the persisted result blob does not record it.
//
// Prefers the explicit accountId the create path now stamps (microsoft.CampaignResult), and
// falls back to the aid= query parameter of the microsoftAdsUrl the blob has always carried —
// so rows written BEFORE the explicit field existed are still checkable rather than silently
// unguarded. Mirrors googleAdsCreationCustomerID, including its customerId/ocid fallback.
//
// An EMPTY return means "unknown, proceed": absence must not become a new failure signal for
// pre-existing rows, so only a present-AND-different id is treated as a mismatch by callers.
func microsoftCreationAccountID(campaign *model.Campaign) string {
	if campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var blob struct {
		AccountID       string `json:"accountId"`
		MicrosoftAdsURL string `json:"microsoftAdsUrl"`
	}
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return ""
	}
	if id := strings.TrimSpace(blob.AccountID); id != "" {
		return id
	}
	u, err := url.Parse(blob.MicrosoftAdsURL)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("aid"))
}

// verifyMicrosoftAccountMatch refuses an operation on a campaign that was created under a
// DIFFERENT ad account than the project's current connection resolves to.
//
// Microsoft campaign ids are unique only WITHIN an account, and UpdateMicrosoftAds can
// re-point a project's connection between create and a later read/toggle. Without this check
// the stored PlatformCampaignID is addressed against the NEW account, where it either matches
// nothing or — worse — collides with an unrelated campaign, whose numbers would be rendered
// as this campaign's measurement (on the read path) or whose delivery would be changed (on
// the toggle path).
//
// Shared by ReadMetrics and ToggleStatus so the two cannot drift, and returns
// domain.ErrCampaignAccountMismatch exactly as the google-ads adapter does.
func verifyMicrosoftAccountMatch(op string, campaign *model.Campaign, client *microsoft.Client) error {
	created := microsoftCreationAccountID(campaign)
	if created == "" || created == client.AccountID() {
		return nil
	}
	return fmt.Errorf("%s: campaign %s was created under microsoft ad account %s but the project's current connection resolves to account %s: %w",
		op, campaign.PlatformCampaignID, created, client.AccountID(), domain.ErrCampaignAccountMismatch)
}

// microsoftActivateKeywordReadBudget bounds ALL the live-keyword reads ACTIVATE makes before its
// cascade TOGETHER — the first ad group's and every further group's (#563 gap 12), each one
// attempt plus any 429 retries — not each read on its own. It is a slice of toggleCallTimeout
// (45s, internal/service), deliberately well under half of it, so however many ad groups the
// campaign has, the reads can never leave the status PUTs without time to run. A per-read
// budget did not: five 10s reads alone exceed 45s. microsoftActivateReadContext further caps it
// at half of whatever the caller's deadline has left.
var microsoftActivateKeywordReadBudget = 10 * time.Second // a var only so tests can shorten it

// microsoftActivateReadContext derives the ONE context every ACTIVATE keyword read shares: the
// smaller of microsoftActivateKeywordReadBudget and half the time left on ctx's deadline, so the
// status PUTs that follow keep at least the other half. The reads all run before any write, so a
// read that runs out of this budget refuses the activate with nothing changed.
func microsoftActivateReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := microsoftActivateKeywordReadBudget
	if dl, ok := ctx.Deadline(); ok {
		if half := time.Until(dl) / 2; half < budget {
			budget = half
		}
	}
	return context.WithTimeout(ctx, budget)
}

// microsoftKeywordIDs pulls the persisted keyword ids out of the result blob, using the same
// lowerCamel json tags campaignFromMicrosoft marshalled (pinned by a round-trip test). Empty
// means keyword targeting was never provisioned — either none was supplied or the step failed
// before any id could be parsed.
func microsoftKeywordIDs(campaign *model.Campaign) []string {
	if campaign == nil || len(campaign.Result) == 0 {
		return nil
	}
	var blob struct {
		KeywordIDs []string `json:"keywordIds"`
	}
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return nil
	}
	return blob.KeywordIDs
}

// ToggleStatus implements service.StatusToggler for Microsoft Advertising.
//
// FULL CASCADE, like reddit: the create path builds the whole Campaign -> AdGroup -> Ad tree
// PAUSED, so toggling only the campaign would leave the children paused and nothing serving.
// ACTIVATE requires BOTH child ids — a missing child would stay Paused while the row claimed
// "active". Pausing needs no child ids, EXCEPT that an ad id with no ad-group id is refused:
// the Ads PUT is scoped by AdGroupId, so the ad cannot be addressed at all.
//
// Both refusals are ErrCampaignNotProvisioned, so the service maps them to a 409 STATE error
// rather than a platform failure — they are facts about the persisted row, not about
// Microsoft. Both are checked BEFORE resolving credentials, so a row that can never be
// toggled costs no decrypt and no upstream call.
func (d *MicrosoftDispatcher) ToggleStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, status string) error {
	msStatus, err := microsoftRunStatus(status)
	if err != nil {
		return err
	}
	adGroupID, adID := microsoftChildIDs(campaign)
	adGroupID, adID = strings.TrimSpace(adGroupID), strings.TrimSpace(adID)
	if msStatus == microsoft.StatusActive {
		if adGroupID == "" || adID == "" {
			return fmt.Errorf("%w: microsoft campaign %s cannot be activated because this service has no record of a fully-created ad group + ad — either they were never fully provisioned, or the campaign was ADOPTED, which records no serving resources and leaves un-pausing to the Microsoft Advertising UI", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID)
		}
		// Refuse ACTIVATE when no keyword was ever provisioned. A Search campaign with no
		// keywords has nothing to match a query against, so enabling it would report success
		// for a campaign that cannot deliver — the exact false claim ErrCampaignNotProvisioned
		// exists to prevent. Raised locally, without calling Microsoft: it is a fact about the
		// persisted row, so the service maps it to a 409 STATE error rather than a platform
		// failure. Mirrors the google-ads sibling's keyword-criteria gate.
	}
	// An ad with no known parent cannot be changed (the client refuses the pair), and sending
	// the campaign anyway would report success while the ad's status remained unchanged.
	if adID != "" && adGroupID == "" {
		return fmt.Errorf("%w: microsoft campaign %s records ad %s but no ad group id, so the orphaned ad cannot be addressed in a status update", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID, adID)
	}
	client, err := d.resolveMicrosoftClient(ctx, projectID, platform, campaign)
	if err != nil {
		return err
	}
	// Provenance BEFORE the mutation: a campaign id is unique only within an ad account, so a
	// connection re-pointed since create would address an unrelated campaign — and this path
	// CHANGES delivery, so a collision pauses or activates someone else's campaign.
	if err := verifyMicrosoftAccountMatch("toggle microsoft campaign status", campaign, client); err != nil {
		return err
	}
	// AFTER provenance, deliberately. "This row's keywords were never provisioned" is only a
	// meaningful answer once the row is known to belong to the resolved account: on a
	// re-pointed connection the keyword ids describe a campaign in a DIFFERENT account, so
	// answering 409-not-provisioned there would explain the wrong campaign. Ordering the two
	// the other way made TestMicrosoft_ToggleStatus_ForeignAccountIs409AndNeverMutates report
	// a missing-keyword error for a foreign-account campaign.
	if msStatus == microsoft.StatusActive && len(microsoftKeywordIDs(campaign)) == 0 {
		return fmt.Errorf("%w: microsoft campaign %s cannot be activated because keyword targeting is not yet provisioned (at least one keyword is required for a search campaign to serve)", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID)
	}
	// Every further ad group a multi-ad-group create made (#563 gap 12) follows the first: on
	// ACTIVATE each must record its ad and keywords (a group missing them would stay Paused while
	// the row claimed active), checked here before anything changes. Groups the create did not
	// make are not addressed; the create's steps named them.
	extras := microsoftExtraAdGroups(campaign.Result)
	if msStatus == microsoft.StatusActive {
		for _, g := range extras {
			if g.adGroupID == "" || g.adID == "" || len(g.keywordIDs) == 0 {
				return fmt.Errorf("%w: microsoft campaign %s cannot be activated because its ad group %s has no recorded ad or keywords", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID, g.adGroupID)
			}
		}
	}
	// Keyword ids come from the SAME persisted result blob as the child ids. They are passed
	// on BOTH the activate and pause paths: keywords are created Paused, so an activate that
	// skipped them would enable a campaign with nothing eligible to match a query.
	//
	// On ACTIVATE they are first narrowed to the keywords still LIVE in each ad group
	// (LFXV2-2665): keyword REMOVE deletes keywords upstream without touching this row, and a
	// deleted id in the cascade's UpdateKeywords would fail every later activation.
	//
	// EVERY group's read — the first group's and each further group's — runs BEFORE ANY status
	// write, all under ONE shared budget (microsoftActivateReadContext), so the reads together
	// cannot consume the toggle's deadline the mutations need however many groups there are. A
	// failed or timed-out read, or a group with no live keyword left, REFUSES the activate —
	// definite, because nothing has been changed yet.
	//
	// PAUSE NEVER READS. Stopping delivery must not wait on, or be starved by, a read: the
	// recorded ids are sent as they are, the campaign gate flips FIRST, and a keyword-stage
	// failure after it (a deleted keyword's rejection among them) is handled below.
	keywordIDs := microsoftKeywordIDs(campaign)
	var extraLive [][]string
	if msStatus == microsoft.StatusActive && len(keywordIDs) > 0 && adGroupID != "" {
		readCtx, cancel := microsoftActivateReadContext(ctx)
		live, lerr := microsoftLiveKeywordIDs(readCtx, client, adGroupID, keywordIDs)
		if lerr != nil {
			cancel()
			return fmt.Errorf("toggle microsoft campaign status: read the ad group's keywords before activating (nothing was changed): %w", lerr)
		}
		if len(live) == 0 {
			cancel()
			return fmt.Errorf("%w: microsoft campaign %s cannot be activated because every keyword it was created with has since been removed (at least one keyword is required for a search campaign to serve)", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID)
		}
		keywordIDs = live
		for _, g := range extras {
			gl, gerr := microsoftLiveKeywordIDs(readCtx, client, g.adGroupID, g.keywordIDs)
			if gerr != nil {
				cancel()
				return fmt.Errorf("toggle microsoft campaign status: read ad group %s's keywords before activating (nothing was changed): %w", g.adGroupID, gerr)
			}
			if len(gl) == 0 {
				cancel()
				return fmt.Errorf("%w: microsoft campaign %s cannot be activated because every keyword ad group %s was created with has since been removed", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID, g.adGroupID)
			}
			extraLive = append(extraLive, gl)
		}
		cancel()
	}
	// ACTIVATE: the further ad groups first, each with its live keywords read above, while the
	// campaign gate is still Paused, so nothing serves until every group is ready; the gate opens
	// last in UpdateCampaignAndChildrenStatus below.
	//
	// activated names the further ad groups Microsoft already confirmed Active. Once it is
	// non-empty, every later failure — a definite rejection of a later group's or the first
	// group's write — is a PARTIAL toggle, reported through unconfirmedToggleError so the service
	// holds the write lock for its cooldown and says "verify before retrying" rather than
	// "nothing was changed". The gate may not be the safety net either: an already-active
	// campaign reaches this loop too, so an activated group may already be serving. While
	// activated is empty, every failure is as definite as before.
	var activated []string
	partialAfter := func(err error) error {
		if len(activated) == 0 {
			return err
		}
		// %v, not %w: the cause can carry a sentinel (ErrCampaignNotProvisioned) that the
		// service's switch matches BEFORE its unconfirmed arm, which would answer a definite 409
		// and release the lock for a campaign this call already partly changed.
		return &unconfirmedToggleError{err: fmt.Errorf("microsoft campaign %s: ad group(s) %s were already activated before this step failed, so the campaign is partly changed: %v",
			campaign.PlatformCampaignID, strings.Join(activated, ", "), err)}
	}
	if msStatus == microsoft.StatusActive {
		for i, g := range extras {
			if gerr := client.UpdateAdGroupChildrenStatus(ctx, campaign.PlatformCampaignID, g.adGroupID, g.adID, extraLive[i], msStatus); gerr != nil {
				if microsoft.IsOutcomeUnconfirmed(gerr) {
					return &unconfirmedToggleError{err: gerr}
				}
				return partialAfter(fmt.Errorf("toggle microsoft campaign status: activate ad group %s (the campaign gate stayed Paused): %w", g.adGroupID, gerr))
			}
			activated = append(activated, g.adGroupID)
		}
	}
	if uerr := client.UpdateCampaignAndChildrenStatus(ctx, campaign.PlatformCampaignID, adGroupID, adID, keywordIDs, msStatus); uerr != nil {
		// A PAUSE whose gate (and ad group and ad) Microsoft confirmed Paused, failing only at
		// the trailing keyword housekeeping, IS a paused campaign: nothing under the gate can
		// serve. Reported as success, with the keyword failure logged, rather than as an
		// unconfirmed toggle that would tell the operator it might still be spending.
		if microsoft.IsPausedBeforeKeywordStage(uerr) {
			slog.WarnContext(ctx, "microsoft campaign paused; the keyword status update after the campaign gate did not complete (a keyword removed upstream is rejected here) — delivery is stopped by the paused campaign",
				"project_id", projectID, "platform_campaign_id", campaign.PlatformCampaignID, "error", uerr.Error())
			pauseMicrosoftExtraAdGroups(ctx, client, projectID, campaign.PlatformCampaignID, extras)
			return nil
		}
		if microsoft.IsOutcomeUnconfirmed(uerr) {
			return &unconfirmedToggleError{err: uerr}
		}
		return partialAfter(uerr)
	}
	if msStatus == microsoft.StatusPaused {
		pauseMicrosoftExtraAdGroups(ctx, client, projectID, campaign.PlatformCampaignID, extras)
	}
	return nil
}

// pauseMicrosoftExtraAdGroups pauses every further ad group (#563 gap 12) AFTER the campaign gate
// is confirmed Paused. Delivery has already stopped, so this is housekeeping that leaves the tree
// all-Paused as a create does; a failure is logged, never reported as an unpaused campaign.
func pauseMicrosoftExtraAdGroups(ctx context.Context, client *microsoft.Client, projectID, campaignID string, extras []microsoftAdGroupRef) {
	for _, g := range extras {
		if g.adGroupID == "" || g.adID == "" {
			continue
		}
		if err := client.UpdateAdGroupChildrenStatus(ctx, campaignID, g.adGroupID, g.adID, g.keywordIDs, microsoft.StatusPaused); err != nil {
			slog.WarnContext(ctx, "microsoft campaign paused; pausing a further ad group after the campaign gate did not complete — delivery is stopped by the paused campaign",
				"project_id", projectID, "platform_campaign_id", campaignID, "ad_group_id", g.adGroupID, "error", err.Error())
		}
	}
}

// ReadMetrics implements the OPTIONAL service.MetricsReader capability for Microsoft
// Advertising, reading campaign performance through the v13 Reporting service.
//
// Microsoft's reporting pipeline is asynchronous — submit a report request, poll until it
// builds, then download a zipped CSV — unlike every other platform here, which answers with
// one synchronous JSON call. The client bounds the submit+poll phase well under the platform
// ingress timeout and returns microsoft.ErrReportNotReady rather than hanging the caller;
// that propagates as an ordinary error below rather than either metrics sentinel, because a
// report still building is a timing condition, NOT a campaign with no data. Reporting it as
// zeroes would turn that timing condition into a measurement. Note the retry it invites
// restarts the report rather than resuming it — the error message says so explicitly, and
// microsoft.ErrReportNotReady explains why.
//
// Because of that, this capability is OFF unless MICROSOFT_METRICS_ENABLED is set to "true".
// Merely declaring this method is the capability switch — Orchestrator.ReadCampaignMetrics
// discovers MetricsReader by type assertion, and the published endpoint then calls it — so
// without the flag an UNVERIFIED request/response shape would ship as production metrics that
// return 200 and look authoritative. The v13 Reporting contract this client implements was
// written from Microsoft's published documentation and has not been exercised against a live
// Microsoft Advertising account; nothing in the response carries that caveat. The gate is
// checked here rather than at construction so a deployment can flip it without a rebuild.
//
// Disabled reads answer domain.ErrMetricsUnsupported, which the service maps to the same 400
// a platform with no metrics support at all returns — the accurate answer while the contract
// is unverified. Delete the gate once the shape is confirmed against a live ad account.
func (d *MicrosoftDispatcher) ReadMetrics(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.CampaignMetrics, error) {
	if os.Getenv(constants.EnvMicrosoftMetricsEnabled) != "true" {
		return nil, fmt.Errorf("microsoft metrics reads are disabled (%s is not \"true\") while the reporting contract is unverified: %w",
			constants.EnvMicrosoftMetricsEnabled, domain.ErrMetricsUnsupported)
	}
	if campaign == nil || campaign.PlatformCampaignID == "" {
		return nil, fmt.Errorf("campaign has no platform campaign ID")
	}
	client, err := d.resolveMicrosoftClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	// Prove the persisted campaign belongs to the account the report will be scoped to.
	// resolveMicrosoftClient returns the project's CURRENT connection, which UpdateMicrosoftAds
	// can have re-pointed since create; querying the stored id against a different account
	// yields either a false "no metrics" or ANOTHER campaign's numbers presented as this
	// campaign's measurement — the failure-as-measurement class this path refuses throughout.
	if err := verifyMicrosoftAccountMatch("read microsoft campaign metrics", campaign, client); err != nil {
		return nil, err
	}
	metrics, err := client.GetCampaignMetrics(ctx, campaign.PlatformCampaignID, window)
	if err != nil {
		// Classify the two conditions the caller must NOT read as "no data":
		// an unsupported window, and a report that had not finished building.
		if errors.Is(err, microsoft.ErrUnsupportedWindow) {
			return nil, fmt.Errorf("get campaign metrics from microsoft: %w: %w", domain.ErrMetricsWindowUnsupported, err)
		}
		// A report still building is deliberately NOT mapped to either metrics sentinel:
		// both mean 400 ("this cannot work"), and a retryable timing condition is neither
		// unsupported nor permanent. It propagates as an ordinary error, which the service
		// layer's metrics switch answers from its default arm — a 503, not a 500 (see the
		// ConnServiceUnavailableError default in internal/service/brief.go). That is the
		// right code for this condition: a 503 promises that waiting might help, and for a
		// report whose build time varies around the poll budget it genuinely might. It
		// stays on the default arm until a distinct retryable sentinel exists (there is
		// none today; see internal/domain/errors.go, which defines only
		// ErrMetricsUnsupported, ErrMetricsWindowUnsupported and ErrNoMetricsInWindow).
		// Returning zeroes here instead would be the worse failure: a timing condition
		// rendered as a measurement.
		// Success-with-no-rows: the platform answered, but the adapter cannot tell "no
		// activity" from "no such campaign in scope". Same mapping hubspot.go uses.
		if errors.Is(err, microsoft.ErrNoRowsInReport) {
			return nil, fmt.Errorf("get campaign metrics from microsoft: %w", errors.Join(domain.ErrNoMetricsInWindow, err))
		}
		if errors.Is(err, microsoft.ErrReportDataIncomplete) {
			// Microsoft flagged the report's own data as still aggregating. Like
			// ErrReportNotReady this is a TIMING condition, not a campaign with no data, so
			// it must not become either metrics sentinel — both mean 400, and a 400 tells
			// the caller to stop asking. It rides the default 503 arm instead, which is the
			// honest code here: waiting genuinely does help, because the same window
			// re-read after Microsoft finishes processing returns complete numbers.
			//
			// What it must NOT do is return the partial totals. They would be a 200 that
			// under-counts, indistinguishable from a complete measurement of a smaller
			// number — the failure-as-measurement class this pipeline refuses throughout.
			return nil, fmt.Errorf("get campaign metrics from microsoft (microsoft flagged the report data as "+
				"incomplete, so the totals would under-count; re-read once the window has finished processing): %w", err)
		}
		if errors.Is(err, microsoft.ErrReportNotReady) {
			// State the retry's real semantics rather than an encouraging "retry shortly":
			// the pending ReportRequestId does not survive the call (see
			// microsoft.ErrReportNotReady), so a retry SUBMITS A NEW REPORT and never
			// collects the one that has since finished. A campaign whose report reliably
			// outlasts the client's poll budget is therefore unreadable through this path
			// no matter how often it is retried.
			return nil, fmt.Errorf("get campaign metrics from microsoft (the report was still building when the poll budget expired; "+
				"retrying SUBMITS A NEW REPORT and will not pick up the pending one, so a report that reliably takes longer than the "+
				"budget stays unreadable here): %w", err)
		}
		return nil, fmt.Errorf("get campaign metrics from microsoft: %w", err)
	}
	return metrics, nil
}

// microsoftStageToken is the name token for the claimed row's funnel stage, or "" for an
// unlabelled row (cs-1).
func microsoftStageToken(l model.CampaignLabels) string {
	if l.FunnelStage == nil {
		return ""
	}
	return l.FunnelStage.NameToken()
}
