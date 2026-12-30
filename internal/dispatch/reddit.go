// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/assetsign"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
	"golang.org/x/sync/singleflight"
)

// redditCreds is the credential shape stored (encrypted) for a Reddit connection —
// Reddit uses OAuth2 with a long-lived refresh token. This adapter unmarshals the
// decrypted blob into this struct itself (credential shapes differ per platform, so
// there is no shared typed-credentials abstraction).
// redditCreds mirrors the generated RedditAdsCredentials field names EXACTLY (no json
// tags). The connection service persists credentials via json.Marshal on the
// tag-less generated struct, so the stored JSON keys are the Go field names
// (PascalCase: ClientID/ClientSecret/RefreshToken). Matching them field-for-field
// avoids relying on encoding/json's case-insensitive fallback.
type redditCreds struct {
	ClientID     string
	ClientSecret string
	RefreshToken string
}

// redditConfig is the per-platform campaign config the caller passes for Reddit in
// CreateCampaigns' Input.Config (delivered here as the Dispatch `config` argument).
// The brief supplies event identity (name/slug/project/registration URL); this
// supplies the Reddit-specific campaign shape.
type redditConfig struct {
	BudgetUSD float64 `json:"budgetUsd"`
	// BudgetType is the pacing of BudgetUSD (#549 gap 9): "lifetime" (the default) or "daily".
	// Gated by REDDIT_DAILY_BUDGET_ENABLED and validated by checkRedditBudgetType
	// (reddit_budget_type.go). omitempty: an omitted type stays ABSENT in the persisted
	// ConfigSnapshot, so a snapshot replays through the gate exactly as the request did.
	BudgetType string   `json:"budgetType,omitempty"`
	StartDate  string   `json:"startDate"` // YYYY-MM-DD
	EndDate    string   `json:"endDate"`   // YYYY-MM-DD
	Objective  string   `json:"objective"` // awareness|traffic|conversions|video_views|lead_generation
	GeoTargets []string `json:"geoTargets"`
	Subreddits []string `json:"subreddits"`
	Interests  []string `json:"interests"`
	Keywords   []string `json:"keywords"`
	// NegativeKeywords (#901, behind REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED) are sent as the
	// excluded_keywords of the ad group that carries Keywords, and need Keywords
	// (reddit_negative_keywords_create.go). omitempty keeps an omitted list ABSENT in the persisted
	// ConfigSnapshot, so a snapshot replays through the gate.
	NegativeKeywords []redditNegativeKeywordConfig `json:"negativeKeywords,omitempty"`
	// ExcludedSubreddits and ExcludedGeoTargets are the ad group's excluded_communities and
	// excluded_geolocations (#549), behind REDDIT_TARGETING_EXCLUSIONS_ENABLED
	// (reddit_targeting_exclusions.go).
	ExcludedSubreddits []string `json:"excludedSubreddits"`
	ExcludedGeoTargets []string `json:"excludedGeoTargets"`
	// ExcludedSubCountryGeoTargets are Reddit region, city and DMA ids excluded inside a country
	// targeted as a whole (#865), behind REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED
	// (reddit_subcountry_exclusions.go). omitempty keeps an omitted list ABSENT in the persisted
	// ConfigSnapshot, so a snapshot replays through the gate.
	ExcludedSubCountryGeoTargets []string           `json:"excludedSubCountryGeoTargets,omitempty"`
	Variants                     []reddit.AdVariant `json:"variants"`
	PostURL                      string             `json:"postUrl"`
	// ImageURL, when set and PostURL is empty, makes the client AUTHOR a promoted
	// image post itself (brief->servable ad without a hand-made post). CallToAction
	// is that post's button label (defaults to "Learn More"). Both are ignored when
	// PostURL is supplied. See reddit.CampaignInput.ImageURL/CallToAction.
	ImageURL string `json:"imageUrl"`
	// ImageAssetID names a creative asset uploaded against THIS brief, the alternative to
	// ImageURL (exactly one of the two; not with PostURL). The dispatch proves the asset
	// belongs to the brief and hands Reddit a short-lived signed URL at which this service
	// serves it (reddit_asset.go). Refused when the feature is not configured.
	ImageAssetID string `json:"imageAssetId"`
	// VideoAssetID and ThumbnailAssetID (#549 gap 5, behind REDDIT_VIDEO_ENABLED) name a stored
	// video/mp4 and a stored PNG/JPEG of THIS brief, authored as a VIDEO post (reddit_video.go).
	// Set together, and never with imageUrl, imageAssetId or postUrl. omitempty keeps an image or
	// post-URL campaign's persisted snapshot exactly as before.
	VideoAssetID     string `json:"videoAssetId,omitempty"`
	ThumbnailAssetID string `json:"thumbnailAssetId,omitempty"`
	// CarouselCards (#661, behind REDDIT_CAROUSEL_ENABLED) are 2 to 6 cards, each a stored
	// PNG/JPEG of THIS brief with a headline and a destination URL, authored as one CAROUSEL post
	// (reddit_carousel.go). Never with imageUrl, imageAssetId, postUrl or a video. omitempty keeps
	// every other campaign's persisted snapshot exactly as before.
	CarouselCards []redditCarouselCard `json:"carouselCards,omitempty"`
	// TextBody (#1215, behind REDDIT_TEXT_ADS_ENABLED) is the plain text of one TEXT post (reddit_text_ads.go). Never with
	// another creative. A pointer, so a blank text is refused rather than read as absent.
	TextBody          *string `json:"textBody,omitempty"`
	CallToAction      string  `json:"callToAction"`
	ConversionPixelID string  `json:"conversionPixelId"`
	// ConversionEvent is the pixel event a conversions campaign optimizes toward (#549); empty
	// keeps PURCHASE. Gated by REDDIT_CONVERSION_EVENT_ENABLED and validated, synchronously, by
	// checkRedditConversionEvent (reddit_conversion_event.go).
	// omitempty: an omitted event must stay ABSENT in the persisted ConfigSnapshot, because the
	// validator refuses an explicit "" and a stored snapshot must replay as a valid config.
	ConversionEvent string `json:"conversionEvent,omitempty"`
	// AttributionWindow is a conversions campaign's view_through_conversion_type (#854); empty
	// keeps SEVEN_DAY_CLICKS_ONE_DAY_VIEW. Gated by REDDIT_ATTRIBUTION_WINDOW_ENABLED and validated,
	// synchronously, by checkRedditAttributionWindow (reddit_attribution_window.go). omitempty, like
	// ConversionEvent, so a persisted ConfigSnapshot replays through the validator.
	AttributionWindow string `json:"attributionWindow,omitempty"`
	// TrafficGoal is a traffic campaign's optimization goal (#942); empty keeps CLICKS. Gated by
	// REDDIT_TRAFFIC_GOAL_ENABLED and validated, synchronously, by checkRedditTrafficGoal
	// (reddit_traffic_goal.go). omitempty, like ConversionEvent, so a persisted ConfigSnapshot replays
	// through the validator.
	TrafficGoal string `json:"trafficGoal,omitempty"`
	VideoGoal   string `json:"videoGoal"`
	// Bidding is the optional per-campaign bidding choice (bidding.go). Omitted means automatic
	// (BIDLESS, unchanged); manual puts a MANUAL_BIDDING bid on the ad groups and needs
	// adGroupBudgets (#881); "targetCost" and
	// "costCap" (#880, behind REDDIT_BID_STRATEGIES_ENABLED) create a TARGET_CPX or MAXIMIZE_VOLUME
	// campaign — see redditBidPlan.
	Bidding *biddingConfig `json:"bidding,omitempty"`
	// CustomAudienceIDs / ExcludedCustomAudienceIDs are custom audiences on the ad account to
	// target and to exclude (#549, reddit_custom_audiences.go). Admitted only behind
	// REDDIT_CUSTOM_AUDIENCES_ENABLED, and only from global_marketing_ops
	// (service.RedditMarketingOpsInputs), because the audiences belong to the shared ad account.
	CustomAudienceIDs         []string `json:"customAudienceIds"`
	ExcludedCustomAudienceIDs []string `json:"excludedCustomAudienceIds"`
	// Placements, Platforms and ExpandTargeting are the ad group's targeting.locations,
	// targeting.platforms and targeting.expand_targeting (#549 gap 7), behind
	// REDDIT_PLACEMENT_TARGETING_ENABLED (reddit_placement_targeting.go). omitempty: an omitted
	// choice stays ABSENT in the persisted ConfigSnapshot, so a snapshot replays through the gate
	// exactly as the request did.
	Placements      []string `json:"placements,omitempty"`
	Platforms       []string `json:"platforms,omitempty"`
	ExpandTargeting *bool    `json:"expandTargeting,omitempty"`
	// AllowComments is the authored post's allow_comments (#852), behind
	// REDDIT_ALLOW_COMMENTS_ENABLED (reddit_allow_comments.go). omitempty keeps an omitted choice
	// ABSENT in the persisted ConfigSnapshot, so a snapshot replays through the gate.
	AllowComments *bool `json:"allowComments,omitempty"`
	// DisplayURL is the authored post's display_url (#856), behind REDDIT_DISPLAY_URL_ENABLED
	// (reddit_display_url.go). omitempty keeps an omitted choice ABSENT in the persisted
	// ConfigSnapshot, so a snapshot replays through the gate.
	DisplayURL string `json:"displayUrl,omitempty"`
	// EventTrackers are the ads' third-party trackers (#861), behind REDDIT_EVENT_TRACKERS_ENABLED
	// and checked by checkRedditEventTrackers (reddit_event_trackers.go). omitempty keeps an
	// omitted list ABSENT in the persisted ConfigSnapshot, so a snapshot replays through the gate.
	EventTrackers []reddit.EventTracker `json:"eventTrackers,omitempty"`
	// Gender, Languages and Schedule are gender, language and dayparting targeting (#549 gap 13),
	// gated by REDDIT_GENDER_LANGUAGE_DAYPARTING_ENABLED and validated by
	// checkRedditDemographicTargeting (reddit_demographic_targeting.go). omitempty keeps an
	// omitted choice ABSENT in the persisted ConfigSnapshot, so a snapshot replays through the gate.
	Gender    *string                 `json:"gender,omitempty"`
	Languages []string                `json:"languages,omitempty"`
	Schedule  []reddit.ScheduleWindow `json:"schedule,omitempty"`

	// SubCountryGeoTargets are Reddit region, city and DMA geolocation ids (#549 gap 11), behind
	// REDDIT_SUBCOUNTRY_GEO_ENABLED (reddit_subcountry_geo.go). omitempty keeps an omitted list
	// ABSENT in the persisted ConfigSnapshot, so a snapshot replays through the gate.
	SubCountryGeoTargets []string `json:"subCountryGeoTargets,omitempty"`

	// AdGroupBudgets turns campaign budget optimization off (#902): each ad group gets its own
	// budget, and budgetUsd must be their total. SpendCap is the campaign's spend_cap. Each is
	// behind its own flag (REDDIT_ADGROUP_BUDGETS_ENABLED, REDDIT_SPEND_CAP_ENABLED) and checked
	// on the raw key by checkRedditAdGroupBudgets / checkRedditSpendCap
	// (reddit_adgroup_budgets.go). omitempty keeps an omitted choice ABSENT in the persisted
	// ConfigSnapshot, so a snapshot replays through the gate.
	AdGroupBudgets *reddit.AdGroupBudgets `json:"adGroupBudgets,omitempty"`
	SpendCap       *float64               `json:"spendCap,omitempty"`
}

// redditBidPlan resolves redditConfig's bidding choice. Manual bidding needs adGroupBudgets
// (campaign budget optimization off), because Reddit takes a manual bid only on the ad groups
// (#881): on traffic each ad group is MANUAL_BIDDING with bid_type CPC and its bid_value, the shape
// the bid lever accepts (reddit.ManualCPCBidSupported). Behind REDDIT_MANUAL_CPM_CPV_ENABLED it
// also takes awareness (CPM, within Reddit's documented 3.50 to 100, reddit.CheckManualBidRange)
// and video_views with VIDEO_VIEW_15S (CPV15) (#943); such a plan is recorded manual with no max_cpc_bid (nonCPC), since the bid lever
// re-bids CPC only. Reddit sets bids in micro-units, so the generic whole-micro rule is its
// precision rule too; beyond the CPM range Reddit's refusal fails the job.
//
// "targetCost" and "costCap" (#880) are resolved by redditCampaignBidPlan before resolveBidding,
// which knows only automatic and manual.
func redditBidPlan(cfg redditConfig) (bidPlan, error) {
	const key = "redditConfig"
	if cfg.Bidding != nil {
		if strategy, ok := redditCampaignBidStrategies[cfg.Bidding.Strategy]; ok {
			return redditCampaignBidPlan(key, cfg, strategy)
		}
		// With the flag on, an unknown strategy names all four; off, the message is unchanged.
		switch cfg.Bidding.Strategy {
		case "", biddingStrategyAutomatic, biddingStrategyManual:
		default:
			if redditBidStrategiesEnabled() {
				return bidPlan{}, biddingInvalid(key, "strategy must be \"automatic\", \"manual\", \"targetCost\" or \"costCap\" (exact spelling)")
			}
		}
	}
	plan, err := resolveBidding(key, cfg.Bidding)
	if err != nil || !plan.manual() {
		return plan, err
	}
	if reddit.ManualCPCBidSupported(cfg.Objective) {
		if err := reddit.CheckManualBidBudgets(cfg.AdGroupBudgets != nil); err != nil {
			return bidPlan{}, biddingInvalid(key, "%s%s", err.Error(), redditAdGroupBudgetsOffHint())
		}
		return plan, nil
	}
	// A manual CPM (awareness) or CPV15 (VIDEO_VIEW_15S) bid (#943) needs per-ad-group budgets,
	// because MANUAL_BIDDING is an ad-group strategy, and REDDIT_MANUAL_CPM_CPV_ENABLED.
	if redditManualCPMCPVEnabled() {
		bidType, ok := reddit.ManualBidSupported(cfg.Objective, cfg.VideoGoal, cfg.AdGroupBudgets != nil)
		if !ok {
			return bidPlan{}, biddingInvalid(key, "manual bidding needs adGroupBudgets, with objective \"traffic\" (cost per click), \"awareness\" (cost per thousand impressions) or \"video_views\" with videoGoal VIDEO_VIEW_15S (cost per 15-second view); use automatic bidding for this objective%s", redditAdGroupBudgetsOffHint())
		}
		if err := reddit.CheckManualBidRange(bidType, plan.amount); err != nil {
			return bidPlan{}, biddingInvalid(key, "%s", err.Error())
		}
		plan.nonCPC = bidType != reddit.BidTypeCPC
		return plan, nil
	}
	return bidPlan{}, biddingInvalid(key, "manual bidding sets a cost-per-click bid, which needs objective \"traffic\" and adGroupBudgets; use automatic bidding for this objective%s", redditAdGroupBudgetsOffHint())
}

// redditVideoCPV15Enabled reports whether this deployment sends bid_type CPV15 for a
// VIDEO_VIEW_15S create (#882). Read per call, like the other Reddit gates.
func redditVideoCPV15Enabled() bool {
	return os.Getenv(constants.EnvRedditVideoCPV15Enabled) == "true"
}

// redditManualCPMCPVEnabled reports whether this deployment opted in to manual CPM and CPV15 bids
// (#943). Read per call, like the other Reddit gates, so it flips without a rebuild.
func redditManualCPMCPVEnabled() bool {
	return os.Getenv(constants.EnvRedditManualCPMCPVEnabled) == "true"
}

// briefFields is the subset of a brief's JSON blobs the adapters read. The brief
// stores event data as opaque JSON (EventDetails/Copy). Project is deliberately NOT
// here — it must come from the authenticated brief.ProjectID, not caller JSON.
type briefFields struct {
	EventName string `json:"eventName"`
	// Name is the SAME value under the spelling the UI actually writes. `event_details` is
	// typed `Any` in the design (design/brief.go:37), so nothing arbitrates the key, and the
	// UI's own `CampaignEventDetails` interface has spelled it `name` all along — the persist
	// path spreads that object verbatim. Every paid create therefore decoded EventName as ""
	// and was refused before reaching the ad platform. Accepting both spellings fixes the
	// briefs ALREADY STORED, which a writer-side change could not.
	//
	// `lenientEventName` (hubspot.go) is lenient about PRESENCE — it returns "" rather than
	// erroring, because an email must still stage without a name — but it was not lenient
	// about SPELLING, so it too missed the UI's `name` and labelled every cloned email from
	// the fallback. Both now read both keys.
	Name            string `json:"name"`
	RegistrationURL string `json:"registrationUrl"`
	HSToken         string `json:"hsToken"`
}

// RedditDispatcher creates Reddit campaigns for the orchestrator. It resolves the
// project's Reddit connection, builds a reddit.Client from the decrypted creds, maps
// the brief + config onto reddit.CampaignInput, and returns the created campaign.
type RedditDispatcher struct {
	creds *credsSource
	// clients caches the built *reddit.Client per connection, exactly as GoogleAdsDispatcher
	// does. The credential cache alone does not remove the OAuth exchange: the access token is
	// cached ON the client instance (reddit.Client's cachedToken/tokenExpireAt), so a client
	// rebuilt per call re-mints it however cheap the credential lookup became. Entries are
	// validated against the same row id and version as the credential, so a rotated credential
	// cannot be served through a stale client.
	//
	// Sharing one instance across concurrent callers is safe for this client specifically: the
	// only fields written after construction are the token cache and the in-flight refresh
	// handle, both exclusively under c.mu (client.go refreshToken/fetchToken), and no method
	// stores per-call state on the receiver — the account config is written once at construction
	// and thereafter read-only.
	clients *clientCache
	// opts are extra reddit.Client options (e.g. WithBaseURL/WithTokenURL in tests).
	opts []reddit.Option
	// reportBudgets is the reporting-attempt ledger every client this dispatcher builds spends
	// from (clientOptions): the SHARED ledger, which refuses every report until the container
	// binds Postgres to it (SetRedditReportLedger), so replicas share one account-wide budget
	// (#380). A reddit.WithReportBudgets in opts overrides it (tests, cmd/verify-metrics).
	reportBudgets *reddit.ReportBudgets
	// settingsNow is the settings readback's ReadAt clock; nil means the wall clock. A field only so
	// tests can pin it.
	settingsNow func() time.Time
	// audience de-duplicates identical concurrent audience reads and briefly reuses a successful
	// one (reddit_report_guard.go), so refreshes do not each spend the ad account's reporting
	// budget.
	audience *redditReportGuard[reddit.AudienceInsights]
	// keywords is the same guard for the keyword performance read.
	keywords *redditReportGuard[reddit.KeywordPerformance]
	// assets and assetURLs back redditConfig.imageAssetId (reddit_asset.go): the store that
	// proves the asset belongs to the brief, and the signer that mints the URL Reddit fetches.
	// A nil assetURLs is the feature OFF.
	assets    redditAssetSizer
	assetURLs *assetsign.Signer
	// targetingLock serializes the whole-targeting keyword writes (RemoveKeywordTargeting,
	// AddNegativeKeywords) per ad group: in-process by default, the Postgres advisory lock once
	// the container binds it (SetKeywordTargetingWriteLock), so replicas serialize too.
	targetingLock domain.KeywordTargetingWriteLock
	// targetingCooldown is how long the lock is kept after an UNCONFIRMED whole-targeting write
	// (releaseRedditTargeting): domain.KeywordTargetingUnconfirmedCooldown; a field only so tests
	// can shorten it.
	targetingCooldown time.Duration
	// interests caches GET /targeting/interests for the targeting search (#870,
	// reddit_targeting_search.go); built on first use by interestCache.
	interests     *redditTaxonomyCache[[]reddit.Interest]
	interestsOnce sync.Once
	// interestsFlight coalesces concurrent interest-cache misses into one GET
	// /targeting/interests walk (redditInterests).
	interestsFlight singleflight.Group
	// interestsFlightJoined, when set, is called once a caller's interest walk is registered with
	// interestsFlight (started or joined). A test hook only: nil in production.
	interestsFlightJoined func()
	// geoListings caches each country's GET /targeting/geolocations listing for the targeting
	// search (#884); built on first use by geolocationListingCache.
	geoListings    *redditTaxonomyCache[redditGeolocationListing]
	geoListingOnce sync.Once
	// geoListingFlight coalesces concurrent misses of one country's listing into one walk
	// (redditGeolocationListing).
	geoListingFlight singleflight.Group
	// geoListingFlightJoined is geoListingFlight's interestsFlightJoined. A test hook only: nil in
	// production.
	geoListingFlightJoined func()
}

// newRedditReportBudgets builds each dispatcher's reporting budget: the shared ledger. A var only
// so this package's test binary can make it unlimited (reddit_report_budget_main_test.go), the
// way the reddit package's own tests make its default ledger unlimited.
var newRedditReportBudgets = reddit.NewSharedReportBudgets

// NewRedditDispatcher builds the adapter from the connection repo + encryptor.
func NewRedditDispatcher(repo connReader, enc domain.Encryptor, opts ...reddit.Option) *RedditDispatcher {
	return &RedditDispatcher{creds: newCredsSource(repo, enc), clients: newClientCache(), opts: opts,
		audience: newRedditReportGuard[reddit.AudienceInsights](), keywords: newRedditReportGuard[reddit.KeywordPerformance](),
		targetingLock: newLocalTargetingLock(domain.KeywordTargetingLockWait), targetingCooldown: domain.KeywordTargetingUnconfirmedCooldown,
		reportBudgets: newRedditReportBudgets()}
}

// SetRedditReportLedger binds the shared ledger the dispatcher's reporting budget records its
// slots in (see domain.RedditReportLedger). The container binds the Postgres one on both wiring
// paths; until then every Reddit report attempt is refused (reddit.ErrReportBudgetUnavailable),
// never sent unbudgeted. Clients already built see the binding: they hold the same budget.
func (d *RedditDispatcher) SetRedditReportLedger(l domain.RedditReportLedger) {
	d.reportBudgets.BindLedger(l)
}

// RedditReportLedgerBound reports whether the dispatcher's reporting budget has its shared
// ledger bound — for the container's wiring tests.
func (d *RedditDispatcher) RedditReportLedgerBound() bool {
	return d.reportBudgets.LedgerBound()
}

// clientOptions is the option list for a client this dispatcher builds: its shared reporting
// budget first, so a WithReportBudgets in d.opts (applied later) overrides it, then d.opts, then
// extra. Copied rather than appended in place: d.opts is shared by every call on this dispatcher,
// and appending to it could publish one caller's extra options to the next through a reused
// backing array.
func (d *RedditDispatcher) clientOptions(extra ...reddit.Option) []reddit.Option {
	opts := make([]reddit.Option, 0, 1+len(d.opts)+len(extra))
	opts = append(opts, reddit.WithReportBudgets(d.reportBudgets))
	opts = append(opts, d.opts...)
	return append(opts, extra...)
}

// Dispatch implements service.PlatformDispatcher for Reddit.
func (d *RedditDispatcher) Dispatch(ctx context.Context, brief *model.CampaignBrief, platform model.Provider, config json.RawMessage) (camp *model.Campaign, err error) {
	// Resolve creds + build the client FIRST (pre-create): a missing/undecryptable/
	// inactive connection is a not-created error → the orchestrator releases the claim.
	// resolveRedditClient is shared with ToggleStatus so both accept EXACTLY the same
	// connections; here its (bare) error is wrapped as notCreated for the claim contract.
	// The credsSource.resolve error is already a preCreateError, so it is passed through
	// untouched; the post-resolve validation errors are wrapped.
	// d.creds.resolve, not an existingResolver: Dispatch CREATES, so it is governed by the
	// forced-system flag rather than by an account a campaign was previously created under.
	client, res, err := d.resolveRedditClientWithCreds(ctx, brief.ProjectID, platform, d.creds.resolve)
	// Record WHICH ACCOUNT served this campaign on every exit that returns a row —
	// including the UNCONFIRMED/degraded paths that return a campaign alongside an error.
	// See stampProvenance for why this is a defer on the named return, not a per-return call.
	defer func() { res.stampProvenance(camp) }()
	if err != nil {
		// resolve() already returns a preCreateError (NoUpstreamCreate); the post-resolve
		// validation errors are bare and must be wrapped so the orchestrator still releases
		// the claim (nothing was created either way).
		var nuc interface{ NoUpstreamCreate() bool }
		if errors.As(err, &nuc) && nuc.NoUpstreamCreate() {
			return nil, err
		}
		return nil, notCreated(err)
	}

	// A mistyped custom audience list fails the decode below as a plain decoding error; check
	// its type on the raw config first so a path that skipped PreflightCreate still reports the
	// field-specific refusal (#549).
	if err := checkRedditCustomAudienceShape(config); err != nil {
		return nil, notCreated(err)
	}
	// Likewise a mistyped placements, platforms or expandTargeting (#549 gap 7).
	if err := checkRedditPlacementShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a mistyped allowComments (#852).
	if err := checkRedditAllowCommentsShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a mistyped gender, languages or schedule (#549 gap 13).
	if err := checkRedditDemographicShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a mistyped videoAssetId or thumbnailAssetId (#549 gap 5).
	if err := checkRedditVideoShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a mistyped carouselCards (#661).
	if err := checkRedditCarouselShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a mistyped textBody (#1215).
	if err := checkRedditTextShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a mistyped subCountryGeoTargets (#549 gap 11).
	if err := checkRedditSubCountryGeoShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a mistyped, null, empty or case-variant excludedSubCountryGeoTargets (#865).
	if err := checkRedditExcludedSubCountryGeoShape(config); err != nil {
		return nil, notCreated(err)
	}
	// And a mistyped, null, empty or case-variant negativeKeywords (#901).
	if err := checkRedditNegativeKeywordsShape(config); err != nil {
		return nil, notCreated(err)
	}
	var cfg redditConfig
	if err := unmarshalPlatformConfig(config, "redditConfig", &cfg); err != nil {
		// A wrong-typed conversionEvent also fails this decode; report it by its own field-specific
		// refusal (checkRedditConversionEvent reads the raw key) rather than as the generic decode
		// failure, exactly as PreflightCreate would have.
		if cerr := checkRedditConversionEvent(config, cfg); cerr != nil {
			return nil, notCreated(cerr)
		}
		// Likewise a wrong-typed attributionWindow (#854).
		if aerr := checkRedditAttributionWindow(config, cfg); aerr != nil {
			return nil, notCreated(aerr)
		}
		// Likewise a wrong-typed trafficGoal (#942).
		if terr := checkRedditTrafficGoal(config, cfg); terr != nil {
			return nil, notCreated(terr)
		}
		// Likewise a gated lead_generation objective (#946).
		if lerr := checkRedditLeadGeneration(config, cfg); lerr != nil {
			return nil, notCreated(lerr)
		}
		// Likewise a wrong-typed displayUrl (#856).
		if derr := checkRedditDisplayURL(config, cfg); derr != nil {
			return nil, notCreated(derr)
		}
		// Likewise wrong-typed eventTrackers (#861).
		if terr := checkRedditEventTrackers(config); terr != nil {
			return nil, notCreated(terr)
		}
		// Likewise a wrong-typed budgetType (#549 gap 9).
		if berr := checkRedditBudgetType(config); berr != nil {
			return nil, notCreated(berr)
		}
		// Likewise a wrong-typed adGroupBudgets or spendCap (#902).
		if gerr := checkRedditAdGroupBudgets(config, cfg, time.Now()); gerr != nil {
			return nil, notCreated(gerr)
		}
		if serr := checkRedditSpendCap(config, cfg); serr != nil {
			return nil, notCreated(serr)
		}
		return nil, notCreated(err)
	}
	// The bidding choice, validated before any upstream call (PreflightCreate normally refused a
	// bad one already, as a 400). Recorded on every row this dispatch returns.
	if err := checkBiddingShape(config, "redditConfig"); err != nil {
		return nil, notCreated(err)
	}
	plan, err := redditBidPlan(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// Custom audiences (#549): the deployment gate and the id rules, before any Reddit call
	// (PreflightCreate normally refused a bad list already, as a 400). Their type was checked on
	// the raw config above, before the decode.
	if err := checkRedditCustomAudiences(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The exclusions' deployment gate and rules, re-checked here for any path that skipped
	// PreflightCreate (which normally refused a bad or gated one as a synchronous 400).
	if err := checkRedditTargetingExclusions(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Sub-country locations (#549 gap 11): the gate and rules, for any path that skipped
	// PreflightCreate.
	if err := checkRedditSubCountryGeo(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Sub-country exclusions (#865): the same, for any path that skipped PreflightCreate.
	if err := checkRedditExcludedSubCountryGeo(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Negative keywords (#901): the gate and rules, for any path that skipped PreflightCreate. The
	// normalized texts are what the client sends.
	negativeKeywords, err := checkRedditNegativeKeywords(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// Placements, platforms and expansion (#549 gap 7): the same, for any path that skipped
	// PreflightCreate.
	if err := checkRedditPlacementTargeting(cfg); err != nil {
		return nil, notCreated(err)
	}
	// Comments on the authored post (#852): the same, for any path that skipped PreflightCreate.
	if err := checkRedditAllowComments(cfg); err != nil {
		return nil, notCreated(err)
	}
	// The budget's pacing (#549 gap 9): the same, for any path that skipped PreflightCreate.
	if err := checkRedditBudgetType(config); err != nil {
		return nil, notCreated(err)
	}
	// Per-ad-group budgets and the spend cap (#902): the same, for any path that skipped
	// PreflightCreate.
	if err := checkRedditAdGroupBudgets(config, cfg, time.Now()); err != nil {
		return nil, notCreated(err)
	}
	if err := checkRedditSpendCap(config, cfg); err != nil {
		return nil, notCreated(err)
	}
	// Gender, languages and dayparting (#549 gap 13): the gate and rules, for any path that
	// skipped PreflightCreate.
	if err := checkRedditDemographicTargeting(cfg); err != nil {
		return nil, notCreated(err)
	}
	// One ad per variant (#549 gap 6): the cap and headlines, for any path that skipped
	// PreflightCreate. The flag is read once here, passed to the check and handed to the client,
	// so the check and the create agree on the path.
	adPerVariant := redditAdPerVariantEnabled()
	if err := checkRedditAdPerVariant(cfg, adPerVariant); err != nil {
		return nil, notCreated(err)
	}
	// Recorded ONLY on a successful dispatch whose client confirms it created the entity that
	// carries the bid (result.BidApplied). A reused entity keeps its existing bidding, and a
	// partial may not have reached it, so both leave the strategy and bid NULL ("not recorded").
	var bidApplied bool
	defer func() {
		if err == nil && bidApplied {
			plan.stamp(camp)
		}
	}()
	// The conversion event, checked again here for any path that skipped PreflightCreate: the
	// deployment gate, the exact key and a string value, and the value against the objective.
	if err := checkRedditConversionEvent(config, cfg); err != nil {
		return nil, notCreated(err)
	}
	// The attribution window (#854): the same, for any path that skipped PreflightCreate.
	if err := checkRedditAttributionWindow(config, cfg); err != nil {
		return nil, notCreated(err)
	}
	// The traffic goal (#942): the same, for any path that skipped PreflightCreate.
	if err := checkRedditTrafficGoal(config, cfg); err != nil {
		return nil, notCreated(err)
	}
	// The lead generation objective (#946): the same, for any path that skipped PreflightCreate.
	if err := checkRedditLeadGeneration(config, cfg); err != nil {
		return nil, notCreated(err)
	}
	// The display URL (#856): the same, for any path that skipped PreflightCreate.
	if err := checkRedditDisplayURL(config, cfg); err != nil {
		return nil, notCreated(err)
	}
	// The trackers (#861): the same, for any path that skipped PreflightCreate.
	if err := checkRedditEventTrackers(config); err != nil {
		return nil, notCreated(err)
	}
	bf, err := decodeBriefFields(brief)
	if err != nil {
		return nil, notCreated(err)
	}
	// And its domain, which needs the brief's registration URL, before any Reddit call.
	if err := checkRedditDisplayURLDomain(cfg, bf.RegistrationURL); err != nil {
		return nil, notCreated(err)
	}

	// hsToken is a documented TOP-LEVEL field of the config envelope (docs/api-catalog.md
	// — sibling to redditConfig, NOT nested inside it), so read it from the envelope. A
	// request-supplied hsToken takes precedence; the brief's EventDetails/Copy token is
	// only a fallback. Without this a valid hsToken is silently ignored and the client
	// falls back to the event slug for utm_campaign, losing the HubSpot attribution.
	hsToken, err := envelopeHSToken(config)
	if err != nil {
		return nil, notCreated(err) // a wrong-typed hsToken is a caller error (pre-create)
	}
	if hsToken == "" {
		hsToken = bf.HSToken
	}

	// A stored creative asset is CHECKED here — after the config is parsed and BEFORE any
	// Reddit call — so a refused or foreign asset fails the platform pre-create and releases
	// the claim. Its signed URL is NOT minted here: the client mints it through
	// ImageURLSource immediately before the post request that hands it to Reddit, so the
	// account verification and any throttle wait in between cannot expire it. cfg itself is
	// left untouched, so the persisted config snapshot records imageAssetId and never a URL.
	// signedURLs holds every URL minted for this create (one image per post, or a video post's
	// video and thumbnail), each appended by its source when the client calls it, so all are
	// scrubbed.
	var signedURLs []string
	var imageURLSource, videoURLSource, thumbURLSource func(context.Context) (string, error)
	// The video choice (#549 gap 5) runs first: it refuses a video next to an image or a post,
	// and its deployment gate must not depend on the image rules.
	videoID, thumbID, err := d.checkRedditVideoChoice(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// The carousel choice (#661) likewise refuses a carousel beside any other creative.
	carouselIDs, err := d.checkRedditCarouselChoice(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	// And the text ad (#1215).
	textBody, err := checkRedditTextChoice(cfg)
	if err != nil {
		return nil, notCreated(err)
	}
	assetID, err := d.checkRedditAssetChoice(cfg)
	if err != nil {
		// Fixed, caller-safe texts (domain.ErrCreateConfigInvalid's contract), raised before any
		// Reddit call: the async job may surface them verbatim (issue #208).
		return nil, notCreated(domain.WrapPreflightRefusal(err))
	}
	if assetID != "" {
		if err := d.checkRedditAsset(ctx, brief, assetID); err != nil {
			return nil, notCreated(err)
		}
		imageURLSource = d.lateAssetURL(brief, assetID, &signedURLs)
	}
	if videoID != "" {
		// Both assets are proven before any Reddit call; the URLs are minted late by the client,
		// the video as a kind=video URL (video/mp4 only) and the thumbnail as an image URL.
		if err := d.checkRedditVideoAssets(ctx, brief, videoID, thumbID); err != nil {
			return nil, notCreated(err)
		}
		videoURLSource = d.lateAssetURLKind(assetsign.KindVideo, brief, videoID, &signedURLs)
		thumbURLSource = d.lateAssetURLKind(assetsign.KindImage, brief, thumbID, &signedURLs)
	}
	var carouselCards []reddit.CarouselCard
	if len(carouselIDs) > 0 {
		// Every card's image is proven before any Reddit call; the URLs are minted late by the
		// client, in card order, as image URLs.
		if err := d.checkRedditCarouselAssets(ctx, brief, carouselIDs); err != nil {
			return nil, notCreated(err)
		}
		carouselCards = d.redditCarouselInput(brief, cfg.CarouselCards, carouselIDs, &signedURLs)
	}

	// Community and interest resolution (#549 gaps 4 and 8), before anything is created and
	// fail-closed: a value Reddit does not offer, or a lookup that cannot be read, fails the job
	// with nothing created. The create then sends Reddit's community spelling and interest ids.
	subreddits, interests := cfg.Subreddits, cfg.Interests
	if needsRedditTargetingResolution(cfg) {
		subreddits, interests, err = resolveRedditTargeting(ctx, client, cfg)
		if err != nil {
			var refusal *domain.PreflightRefusal
			if errors.As(err, &refusal) {
				return nil, notCreated(err)
			}
			return nil, notCreated(fmt.Errorf("reddit targeting could not be confirmed (nothing was created): %w", err))
		}
	}
	// Sub-country locations (#549 gap 11) and sub-country exclusions (#865), confirmed the same
	// way in one read: fail-closed, before anything is created.
	if needsRedditSubCountryGeoValidation(cfg) {
		if err := validateRedditSubCountryGeo(ctx, client, cfg); err != nil {
			var refusal *domain.PreflightRefusal
			if errors.As(err, &refusal) {
				return nil, notCreated(err)
			}
			return nil, notCreated(fmt.Errorf("reddit geolocations could not be confirmed (nothing was created): %w", err))
		}
	}

	stageToken, tacticToken := model.DispatchLabels(ctx).NameTokens()
	in := reddit.CampaignInput{
		EventName:       bf.EventName,
		EventSlug:       brief.EventSlug,
		RegistrationURL: bf.RegistrationURL,
		HSToken:         hsToken,
		// Project is stamped from the AUTHENTICATED project scope (brief.ProjectID),
		// never from caller-controlled brief JSON — the Project name segment is the
		// data pipeline's attribution join key (docs/api-catalog.md), so it must be
		// the canonical LFX slug, not free text.
		Project:            brief.ProjectID,
		BudgetUSD:          cfg.BudgetUSD,
		BudgetType:         cfg.BudgetType,
		StartDate:          cfg.StartDate,
		EndDate:            cfg.EndDate,
		Objective:          cfg.Objective,
		GeoTargets:         cfg.GeoTargets,
		Subreddits:         subreddits,
		Interests:          interests,
		Keywords:           cfg.Keywords,
		NegativeKeywords:   negativeKeywords,
		ExcludedSubreddits: cfg.ExcludedSubreddits,
		ExcludedGeoTargets: cfg.ExcludedGeoTargets,
		Variants:           cfg.Variants,
		PostURL:            cfg.PostURL,
		ImageURL:           cfg.ImageURL,
		ImageURLSource:     imageURLSource,
		VideoURLSource:     videoURLSource,
		ThumbnailURLSource: thumbURLSource,
		CarouselCards:      carouselCards,
		TextBody:           textBody,
		CallToAction:       cfg.CallToAction,
		ConversionPixelID:  cfg.ConversionPixelID,
		ConversionEvent:    cfg.ConversionEvent,
		AttributionWindow:  cfg.AttributionWindow,
		TrafficGoal:        cfg.TrafficGoal,
		EventTrackers:      cfg.EventTrackers,
		VideoGoal:          cfg.VideoGoal,
		ManualCPCBid:       plan.amount,
		VideoCPV15:         redditVideoCPV15Enabled(),
		BidStrategy:        plan.redditBidStrategy,
		BidValue:           plan.redditBidValue,

		// Gated and checked above (checkRedditAdGroupBudgets, checkRedditSpendCap, #902).
		AdGroupBudgets: cfg.AdGroupBudgets,
		SpendCap:       derefFloat(cfg.SpendCap),

		CustomAudienceIDs:         cfg.CustomAudienceIDs,
		ExcludedCustomAudienceIDs: cfg.ExcludedCustomAudienceIDs,

		Placements:      cfg.Placements,
		Platforms:       cfg.Platforms,
		ExpandTargeting: cfg.ExpandTargeting,

		AllowComments: cfg.AllowComments != nil && *cfg.AllowComments,
		DisplayURL:    cfg.DisplayURL,

		AdPerVariant: adPerVariant,

		Gender:    cfg.Gender,
		Languages: cfg.Languages,
		Schedule:  cfg.Schedule,

		// Gated and confirmed above (checkRedditSubCountryGeo, validateRedditSubCountryGeo).
		SubCountryGeoTargets: cfg.SubCountryGeoTargets,
		// Gated and confirmed above (checkRedditExcludedSubCountryGeo, validateRedditSubCountryGeo).
		ExcludedSubCountryGeoTargets: cfg.ExcludedSubCountryGeoTargets,

		// The name labels of the CLAIMED row (multi-campaign cs-3): its stored funnel stage and
		// tactic (model.DispatchLabels) and its slot version, never the request's. A retry of
		// that row composes the same name; an unlabelled slot-1 row composes its legacy name
		// byte for byte; slot 2 on gets a "#<n>" token, so it never shares slot 1's name.
		StageToken: stageToken,
		Tactic:     tacticToken,
		SlotToken:  model.SlotNameToken(model.DispatchSlotVersion(ctx)),
	}

	// The reddit client's contract: (nil, err) ONLY when NOTHING was (or may have
	// been) created — a validation/pre-send/definite-4xx failure. Otherwise it
	// returns a NON-NIL partial result alongside the error (an ambiguous create, or a
	// 2xx with no id, gives a name-only result whose CampaignID is EMPTY but which
	// still means "may exist"). So the release decision keys on result==nil ALONE —
	// NOT on an empty CampaignID, which would wrongly release the claim on an
	// ambiguous partial and risk a duplicate on retry.
	//   - (nil, err)      → pre-create; notCreated releases the claim.
	//   - (result, err)   → may exist; return the (possibly id-less) campaign + error
	//                       so the orchestrator RETAINS THE CLAIM (blocking a duplicate
	//                       on retry) AND persists the partial for reconciliation — it
	//                       writes the row whenever the campaign carries an upstream id
	//                       OR a Result reconcile blob (so an id-less ambiguous partial
	//                       with its name/blob is recorded as a pending orphan, not a
	//                       bare anonymous claim). A retry then classifies that pending
	//                       orphan as reconciliation-required, not a false success.
	//   - (result, nil)   → success.
	result, cerr := client.CreateCampaign(ctx, in)
	cerr = scrubRedditOutcome(cerr, result, signedURLs...)
	if cerr != nil {
		if result == nil {
			return nil, notCreated(fmt.Errorf("reddit campaign creation failed before any upstream create: %w", cerr))
		}
		return campaignFromReddit(ctx, result, cfg), fmt.Errorf("reddit campaign creation UNCONFIRMED: %w", cerr)
	}
	// A nil error with a non-empty AdWarning is a DEGRADED success: the campaign + ad
	// group were created, but the promoted-post ad failed or is unconfirmed
	// (client.go sets AdWarning on that path). We do NOT return an error — the campaign
	// IS created, so failing the job would mislead (the paid campaign exists) and be
	// unrecoverable by retry anyway (the orchestrator persists PlatformCampaignID and a
	// re-dispatch short-circuits on idempotency, never re-running the ad step). Instead
	// the degraded state is made VISIBLE in the persisted row: a distinct
	// `created_degraded` status (the warning text is already carried in Result). A
	// human/monitor reconciles the ad; the campaign is not silently "succeeded".
	// Mirrors the twitter adapter's PromotedTweetWarning handling.
	bidApplied = result.BidApplied
	camp = campaignFromReddit(ctx, result, cfg)
	if strings.TrimSpace(result.AdWarning) != "" {
		camp.Status = campaignStatusCreatedDegraded
	}
	return camp, nil
}

// resolveRedditClient runs the shared pre-flight both Dispatch and ToggleStatus need:
// resolve the connection, require it ACTIVE, decode + completeness-check the credentials,
// require an account id, and build the reddit client. Centralising it keeps the credential
// shape / active-status rule in ONE place so a create and a toggle can never diverge on
// which connections they accept (the block was previously duplicated).
//
// Every defect below is tagged for its AUDIENCE here, at the point of detection, following
// validateGoogleAdsCredentials. Untagged, all four fell to each handler's default arm and
// answered 503 — "the platform did not respond" about a platform that was never contacted,
// with a remedy (retry) that no amount of waiting can satisfy, since only a human editing
// the connection can fix it. The 409 arm at internal/service/brief.go is the correct answer.
// The named return plus defer means a return site added later cannot forget to re-attribute
// the error to the LF system row; systemScoped is a no-op for project-owned rows and
// idempotent, so a caller that also tags costs nothing.
//
// resolveCreds selects the credential entry point (see credsResolver): Dispatch creates and is
// governed by the forced-system flag; the toggle and metrics paths operate on an existing
// campaign and resolve the account it was CREATED under (redditCreationAccountID), which is
// the LF system account for a campaign created while the flag was on.
func (d *RedditDispatcher) resolveRedditClient(ctx context.Context, projectID string, platform model.Provider, resolveCreds credsResolver) (c *reddit.Client, err error) {
	c, _, err = d.resolveRedditClientWithCreds(ctx, projectID, platform, resolveCreds)
	return c, err
}

// resolveRedditClientWithCreds is resolveRedditClient plus the resolved credential it built
// the client from. Dispatch needs it to record WHICH ACCOUNT served the campaign
// (stampProvenance); the read-only callers (ToggleStatus, ReadMetrics) do not, and keep the
// narrower signature so a caller cannot accidentally depend on credential internals it has
// no use for. The resolved is returned even alongside an error: a defect found after the
// fallback was taken still came from the system row, and a caller stamping provenance on a
// partially-built campaign needs to know that.
//
// resolveCreds is threaded through unchanged rather than being pinned to d.creds.resolve: the
// entry point is the CALLER's choice (see credsResolver), and collapsing it here would make
// every reddit path — including the toggle and metrics paths that must follow the account the
// campaign was CREATED under — silently authenticate as the creation resolver instead.
func (d *RedditDispatcher) resolveRedditClientWithCreds(ctx context.Context, projectID string, platform model.Provider, resolveCreds credsResolver) (c *reddit.Client, res *resolved, err error) {
	return d.resolveRedditClientWithCredsCache(ctx, projectID, platform, resolveCreds, true)
}

// resolveRedditClientWithCredsCache is resolveRedditClientWithCreds with the client cache made a
// caller's choice rather than an invariant.
//
// useCache is false for exactly one caller, ProbeConnection, and the parameter exists rather than
// a second copy of this function because every validation above the build is the part a probe
// most needs to keep. reddit.Client holds its OAuth access token for the token's lifetime
// (refreshToken's fast path at internal/platform/reddit/client.go returns cachedToken whenever it
// is still inside the expiry buffer), and d.clients.buildOnce holds the CLIENT for the life of the
// connection row version. Composed, a probe served from that cache authenticates with an access
// token minted by some earlier dispatch and never presents the stored refresh token at all — so a
// refresh token revoked an hour ago answers OK: true until the access token ages out. That is the
// exact production failure this endpoint was built to catch, which is why the one probe that
// shared a cached client is the one probe that must not.
//
// The other five probes never had this to fix: googleads, meta, hubspot, microsoft and twitter
// each construct a client inside ProbeConnection already. Reddit was the outlier, not the rule.
func (d *RedditDispatcher) resolveRedditClientWithCredsCache(ctx context.Context, projectID string, platform model.Provider, resolveCreds credsResolver, useCache bool) (c *reddit.Client, res *resolved, err error) {
	res, err = resolveCreds(ctx, projectID, platform)
	if err != nil {
		return nil, nil, err
	}
	defer func() { err = res.systemScoped(err) }()
	creds, err := validateRedditCredentials(projectID, res)
	if err != nil {
		return nil, res, err
	}
	if strings.TrimSpace(res.accountID) == "" {
		// BOTH sentinels: ErrConnectionNotUsable decides the HTTP status, ErrAccountNotSelected
		// names the reason for the log line's fixed vocabulary (unusableConnectionReason).
		return nil, res, fmt.Errorf("%w: %w: reddit connection for project %s has no account id",
			domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected, projectID)
	}
	// Build through the client cache, so a dispatch burst or a polling dashboard reuses ONE
	// client — and therefore ONE OAuth token — instead of re-minting per call. Every check
	// above still runs on every call against the FRESH row: only the construction is cached,
	// so a connection that has gone inactive or lost its account id is refused here exactly as
	// before rather than being served a live client from the cache.
	key, connID, version := res.cacheIdentity(projectID, platform)
	// ONE construction, called from both the cache closure and the fallback below, matching
	// cachedMicrosoftClient's shape. Written twice, the two copies can drift: a later
	// AccountConfig change (a new field, a different pixel source) has to be made in both, and
	// the compiler cannot notice if it is not.
	//
	// extra is how the two branches below differ: the cached client is shared and long-lived,
	// the probe's is used once and dropped, and they want opposite token-refresh lifetimes.
	build := func(extra ...reddit.Option) *reddit.Client {
		return reddit.NewClient(
			reddit.Credentials{ClientID: creds.ClientID, ClientSecret: creds.ClientSecret, RefreshToken: creds.RefreshToken},
			// The pixel travels with the ACCOUNT, matching where it is stored. An absent key
			// yields "", which CreateCampaign refuses with a message naming the connection --
			// the empty case is a connection saved before the column existed, and guessing a
			// value would attribute conversions to a pixel that is not this advertiser's.
			reddit.AccountConfig{
				AccountID:         res.accountID,
				Label:             res.label,
				ConversionPixelID: res.providerConfig["conversion_pixel_id"],
			},
			d.clientOptions(extra...)...,
		)
	}
	if !useCache {
		// Deliberately does not WRITE the cache either. Seeding it here would hand the next
		// dispatch a token minted for a probe, and a probe is the one caller whose client is
		// built to be thrown away.
		//
		// Which is also why its token refresh stays bound to the probe's context: with no
		// other waiter to protect and no later caller to serve, a detached refresh would only
		// outlive the probe, running on redditRequestTimeout after the orchestrator's shorter
		// bound has already released the caller.
		return build(reddit.WithCallerScopedTokenRefresh()), res, nil
	}
	built, err := d.clients.buildOnce(key, connID, version, func() (any, error) {
		return build(), nil
	})
	if err != nil {
		return nil, res, err
	}
	client, isClient := built.(*reddit.Client)
	if !isClient {
		// Unreachable: this cache is written only by the closure above. Rebuild rather than
		// assert, so a future second writer cannot turn a type confusion into a panic.
		return build(), res, nil
	}
	return client, res, nil
}

// validateRedditCredentials is the part of the client resolution that does not depend on an
// account having been chosen: the connection is active, and its decrypted blob decodes with
// every credential field set. Shared by resolveRedditClientWithCredsCache (which then also
// requires the account id) and ListAccounts (which must not), so discovery cannot accept a
// credential dispatch would refuse. Each failure carries ErrConnectionNotUsable plus its reason
// sentinel; the caller applies res.systemScoped.
func validateRedditCredentials(projectID string, res *resolved) (redditCreds, error) {
	if res.status != model.StatusActive {
		return redditCreds{}, fmt.Errorf("%w: %w: reddit connection for project %s is %s, not active",
			domain.ErrConnectionNotUsable, domain.ErrConnectionInactive, projectID, res.status)
	}
	var creds redditCreds
	if err := json.Unmarshal(res.plaintext, &creds); err != nil {
		// The unmarshal error is DROPPED, not wrapped: it is derived from the DECRYPTED
		// credential blob and encoding/json quotes its input. Full rationale on
		// validateGoogleAdsCredentials, which this follows.
		return redditCreds{}, fmt.Errorf("%w: %w: reddit credentials for project %s are not valid JSON",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsUndecodable, projectID)
	}
	if creds.ClientID == "" || creds.ClientSecret == "" || creds.RefreshToken == "" {
		return redditCreds{}, fmt.Errorf("%w: %w: reddit credentials are incomplete (need clientId, clientSecret, refreshToken)",
			domain.ErrConnectionNotUsable, domain.ErrCredentialsIncomplete)
	}
	return creds, nil
}

// ListAccounts discovers the Reddit ad accounts reachable via the project's stored credential
// (LFXV2-2665), returning each account id in the form the connection's account_id stores, plus a
// display label. It satisfies the service-side AccountLister interface.
//
// It deliberately does NOT require an account id — discovery exists to answer "which account
// should this connection use?", so validateRedditCredentials is applied and the account-id
// check is not. Every other refusal dispatch makes is made here too, with the same sentinels.
//
// d.creds.resolve, the same entry point as the X, Meta, LinkedIn and Microsoft discovery paths:
// discovery answers "what could this project use?", including through the LF system fallback.
//
// The client is built fresh with a ZERO AccountConfig and is not cached: ListAdAccounts asks
// what the CREDENTIAL reaches and never reads the account config, and a throwaway client keeps
// its token refresh bound to this call (WithCallerScopedTokenRefresh) rather than seeding the
// dispatch cache with it.
func (d *RedditDispatcher) ListAccounts(ctx context.Context, projectID string, platform model.Provider) (accounts []model.AccessibleAccount, err error) {
	res, err := d.creds.resolve(ctx, projectID, platform)
	if err != nil {
		return nil, err
	}
	creds, verr := validateRedditCredentials(projectID, res)
	if verr != nil {
		return nil, res.systemScoped(verr)
	}
	client := reddit.NewClient(
		reddit.Credentials{ClientID: creds.ClientID, ClientSecret: creds.ClientSecret, RefreshToken: creds.RefreshToken},
		reddit.AccountConfig{},
		d.clientOptions(reddit.WithCallerScopedTokenRefresh())...,
	)
	adAccounts, lerr := client.ListAdAccounts(ctx)
	if lerr != nil {
		return nil, lerr
	}
	// make(..., 0, n), never nil: Orchestrator.ReadAccounts rejects a nil result so that an
	// empty list keeps meaning "the credential reaches no ad accounts".
	accounts = make([]model.AccessibleAccount, 0, len(adAccounts))
	for _, a := range adAccounts {
		accounts = append(accounts, model.AccessibleAccount{ID: a.ID, Label: redditAccountLabel(a)})
	}
	return accounts, nil
}

// redditAccountLabel builds the picker label for one Reddit ad account: its name (falling back
// to the id, since a blank row is unpickable), the currency in brackets when reported — a
// property that distinguishes otherwise identically named accounts, as linkedInAccountLabel
// renders it — and the business it was listed under, since one credential can reach several.
func redditAccountLabel(a reddit.AdAccount) string {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = a.ID
	}
	if cur := strings.TrimSpace(a.Currency); cur != "" {
		name += " [" + cur + "]"
	}
	if biz := strings.TrimSpace(a.BusinessName); biz != "" {
		name += " (" + biz + ")"
	}
	return name
}

// ToggleStatus pauses or resumes an existing reddit campaign on the platform. It resolves
// the connection (same pre-check as Dispatch: an inactive/undecryptable connection is a
// clean error), builds the client, and PATCHes configured_status on the campaign AND its
// child ad group + ad. status is model.CampaignRunActive or model.CampaignRunPaused;
// returns nil only when the platform confirms every change.
//
// The cascade matters because CreateCampaign sets configured_status to PAUSED on all THREE
// entities (campaign, ad group, ad). Toggling only the campaign to ACTIVE would leave the
// ad group/ad PAUSED, so the campaign would not actually serve. The child ids are read from
// the persisted CampaignResult blob (Result), which the create path stored; if they are
// absent (a degraded/partial create) only the campaign is toggled — such campaigns are
// already rejected as non-toggleable by the service guard, so this is just defensive.
func (d *RedditDispatcher) ToggleStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, status string) error {
	redditStatus, err := redditRunStatus(status)
	if err != nil {
		return err
	}
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.existingResolver(redditCreationAccountID(campaign)))
	if err != nil {
		return err
	}
	// Provenance BEFORE the provisioning guard below, deliberately. A campaign id is unique
	// only within an ad account, so a connection re-pointed since create would address an
	// unrelated campaign — and this path CHANGES delivery, so a collision pauses or activates
	// something this project does not own. "This row has no fully-created ad group + ad" is
	// only a meaningful answer once the row is known to belong to the resolved account: on a
	// re-pointed connection the persisted child ids describe a campaign in a DIFFERENT
	// account, so answering 409-not-provisioned there would explain the wrong campaign.
	// Ordering the two the other way makes a foreign-account ACTIVATE report missing children
	// instead of the mismatch — the trap microsoft.go records at the same seam.
	if err := verifyRedditAccountMatch("toggle reddit campaign status", campaign, client); err != nil {
		return err
	}
	adGroupIDs, adIDs := redditChildIDs(campaign)
	// ACTIVATE requires the FULL servable tree. A reddit create can legitimately land a
	// campaign + ad group but NO ad (the no-PostURL path returns AdCount 0 / empty AdID) and
	// the dispatcher still persists that row as "created" — which passes the service's
	// toggleability guard. Activating it would PATCH the campaign + ad group, silently skip
	// the absent ad, and report "active" even though the campaign cannot serve (no ad). Refuse
	// unless BOTH child ids are known, and return ErrCampaignNotProvisioned so the service
	// classifies it as a 409 state error (the platform is never called), not a 503. Pausing
	// needs no child ids — pausing the parent already stops delivery.
	if redditStatus == reddit.StatusActive && (len(adGroupIDs) == 0 || len(adIDs) == 0) {
		return fmt.Errorf("%w: reddit campaign %s cannot be activated because this service has no record of a fully-created ad group + ad — either they were never fully provisioned, or the campaign was ADOPTED, which records no serving resources and leaves un-pausing to Reddit Ads Manager", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID)
	}
	// Deliberate per-entity pauses made through toggle-reddit-ad-group-status and
	// toggle-reddit-ad-status (cs#900) survive a campaign resume, as Meta's do: ACTIVATE leaves each
	// held ad group and ad PAUSED, after reading Reddit to prove it is (fail closed). A PAUSE
	// cascades to every entity as always.
	var heldAdGroups, heldAds []string
	if redditStatus == reddit.StatusActive {
		heldAdGroups, heldAds = redditHeldEntities(campaign, adGroupIDs, adIDs)
	}
	var uerr error
	if len(heldAdGroups) > 0 || len(heldAds) > 0 {
		if herr := verifyRedditHeldPaused(ctx, client, res, campaign, heldAdGroups, heldAds); herr != nil {
			return herr
		}
		slog.InfoContext(ctx, "reddit campaign activate leaves its deliberately paused ad groups and ads paused",
			"project_id", projectID, "platform_campaign_id", campaign.PlatformCampaignID, "held_ad_groups", len(heldAdGroups), "held_ads", len(heldAds))
		uerr = client.ActivateCampaignTreeHolding(ctx, campaign.PlatformCampaignID, adGroupIDs, adIDs, heldAdGroups, heldAds)
	} else {
		uerr = client.UpdateCampaignTreeStatus(ctx, campaign.PlatformCampaignID, adGroupIDs, adIDs, redditStatus)
	}
	if uerr != nil {
		// An UNCONFIRMED outcome (transport/5xx/3xx-mutating) means the PATCH MAY have
		// applied upstream — wrap it in an error that reports Unconfirmed() so the caller
		// (across the package boundary, via errors.As on the behavioral interface — same
		// pattern as NoUpstreamCreate) reports "verify before retry", not a flat "not
		// applied". A definite rejection passes through as an ordinary error.
		if reddit.IsOutcomeUnconfirmed(uerr) {
			return &unconfirmedToggleError{err: uerr}
		}
		// cs#800: the toggle's ownership read found an entity Reddit reports under ANOTHER
		// account. Nothing was sent (a definite refusal), and the remedy is the same as for a
		// re-pointed connection, so it is the provenance check's 409.
		if mismatch := redditForeignAccount(uerr); mismatch != nil {
			return fmt.Errorf("toggle reddit campaign status: %s %s is reported under ad account %s, not the connection's account %s: %w",
				mismatch.Entity, mismatch.ID, mismatch.Reported, mismatch.Expected, domain.ErrCampaignAccountMismatch)
		}
		return uerr
	}
	return nil
}

// ReadMetrics returns live campaign metrics from Reddit's Ads v3 reporting endpoint for
// the given campaign during the specified time window.
//
// The request/response shape this calls is now taken from Reddit's official public
// OpenAPI spec rather than guessed — see the contract note on
// reddit.Client.GetCampaignMetrics (LFXV2-3282). That supersedes the LFXV2-2995 finding
// that no public documentation existed, which was the original reason for this gate.
//
// The gate nevertheless STAYS ON, because the remaining unknown is a different one: no
// request has ever been made against a live Reddit ad account. Matching a published
// schema does not establish what the endpoint actually returns for a campaign with no
// activity, whether ends_at is inclusive of its final hour, or whether the account's
// attribution window shifts the figures. Merely declaring this method is the capability
// switch — Orchestrator.ReadCampaignMetrics discovers MetricsReader by type assertion,
// and the published endpoint then calls it — so without the flag an unexercised read
// would ship as production metrics that return 200 and look authoritative. Nothing in the
// response carries the caveats. The gate is checked here rather than at construction so a
// deployment can flip it without a rebuild, and so the disabled path costs nothing but an
// env read.
//
// Disabled reads answer domain.ErrMetricsUnsupported, which the service maps to the same 400
// a platform with no metrics support at all returns — the accurate answer while no read has
// been exercised. Delete the gate once the shape is confirmed against a live ad account:
// that is now the ONLY thing standing between this and general availability.
func (d *RedditDispatcher) ReadMetrics(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, window model.MetricsWindow) (*model.CampaignMetrics, error) {
	if os.Getenv(constants.EnvRedditMetricsEnabled) != "true" {
		return nil, fmt.Errorf("reddit metrics reads are disabled (%s is not \"true\") until the reporting contract is exercised against a live ad account: %w",
			constants.EnvRedditMetricsEnabled, domain.ErrMetricsUnsupported)
	}
	if campaign.PlatformCampaignID == "" {
		return nil, fmt.Errorf("campaign has no platform campaign ID")
	}
	// Validated BEFORE credential resolution, and this order is load-bearing — the same
	// order linkedin.go and twitter.go use, and the order reddit.ValidateMetricsWindow was
	// made package-level and clock-free to allow. An unsupported window is a permanent 400
	// whatever the connection looks like, and it names the one thing the caller can actually
	// change. Resolving first answers a connection error instead, sending the caller to
	// repair a connection when the request would still be rejected on the window.
	if werr := reddit.ValidateMetricsWindow(window); werr != nil {
		return nil, fmt.Errorf("get campaign metrics from reddit: %w", errors.Join(domain.ErrMetricsWindowUnsupported, werr))
	}
	client, err := d.resolveRedditClient(ctx, projectID, platform, d.creds.existingResolver(redditCreationAccountID(campaign)))
	if err != nil {
		return nil, err
	}
	// Prove the persisted campaign belongs to the account this read is scoped to.
	// resolveRedditClient returns the project's CURRENT connection, which can have been
	// re-pointed since create; reading the stored campaign id under a different account
	// yields either a false "no data" or ANOTHER campaign's numbers presented as this
	// campaign's measurement.
	if err := verifyRedditAccountMatch("read reddit campaign metrics", campaign, client); err != nil {
		return nil, err
	}
	// Conversions (#857): only for a campaign created with the conversions objective, counted
	// for its own pixel event, and only while REDDIT_CONVERSIONS_METRICS_ENABLED is "true".
	// Every other campaign reports conversions as unavailable, as before. Never a guessed event:
	// a wrong one would publish a false zero, which the no_conversions rule would flag.
	// Reach, frequency, engaged clicks and the video counters (#868) only while
	// REDDIT_EXTENDED_METRICS_ENABLED is "true"; off, the request is the plain one.
	metrics, err := client.ReadCampaignMetrics(ctx, campaign.PlatformCampaignID, window, reddit.MetricsReadOptions{
		ConversionEvent: redditMetricsConversionEvent(campaign),
		Extended:        os.Getenv(constants.EnvRedditExtendedMetricsEnabled) == "true",
	})
	if err != nil {
		if errors.Is(err, reddit.ErrUnsupportedWindow) {
			return nil, fmt.Errorf("get campaign metrics from reddit: %w: %w", domain.ErrMetricsWindowUnsupported, err)
		}
		return nil, fmt.Errorf("get campaign metrics from reddit: %w", err)
	}
	return metrics, nil
}

// ListAccountCampaignMetrics implements service.AccountMetricsReader for Reddit, porting
// getRedditAnalytics' campaign fan-out (reddit-ads.service.ts). Reddit's client is bound to
// exactly ONE ad account per connection (see the RedditDispatcher doc comment and the
// package-level note on why Reddit, unlike every other platform's dispatcher, has no
// ListAccounts: there is no second account to discover) — so accountID is validated against
// the resolved connection's own account rather than used to build an account-agnostic client
// the way Meta/GoogleAds/LinkedIn's monitor methods do.
//
// It makes NO ad-account read: the currency costs Reddit one extra call, which only
// ReadAccountMonitor (the monitor's path) pays.
func (d *RedditDispatcher) ListAccountCampaignMetrics(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) ([]model.AccountCampaignMetrics, error) {
	read, err := d.readAccountMonitor(ctx, projectID, platform, accountID, days, false, false, nil)
	if err != nil {
		return nil, err
	}
	return read.Rows, nil
}

var _ service.AccountMonitorReader = (*RedditDispatcher)(nil)

// ReadAccountMonitor implements service.AccountMonitorReader: ListAccountCampaignMetrics' read
// (the body of both, with every guard described above), plus the ad account's currency from one
// identity-checked account read (reddit.Client.ListAccountCampaignsWithCurrency), best-effort and
// run beside the report fan-out on its own short budget.
func (d *RedditDispatcher) ReadAccountMonitor(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.AccountMonitorRead, error) {
	return d.readAccountMonitor(ctx, projectID, platform, accountID, days, true, false, nil)
}

var _ service.ScopedAccountMonitorReader = (*RedditDispatcher)(nil)

// ReadAccountMonitorIn implements service.ScopedAccountMonitorReader: ReadAccountMonitor with a
// report sent only for the campaigns in campaignIDs (#659). See reddit.Client.ListAccountCampaignsIn.
func (d *RedditDispatcher) ReadAccountMonitorIn(ctx context.Context, projectID string, platform model.Provider, accountID string, days int, campaignIDs map[string]bool) (*model.AccountMonitorRead, error) {
	if campaignIDs == nil {
		campaignIDs = map[string]bool{} // nil means "every campaign" below; an empty scope means none
	}
	return d.readAccountMonitor(ctx, projectID, platform, accountID, days, true, false, campaignIDs)
}

var _ service.EnabledAccountMonitorReader = (*RedditDispatcher)(nil)

// ReadEnabledAccountMonitor implements service.EnabledAccountMonitorReader: ReadAccountMonitor with
// a report sent only for the ACTIVE campaigns (#1178). See
// reddit.Client.ListActiveAccountCampaignsInWindow; the paused campaigns' delivery is in
// ReadAccountDeliveryTotals.
func (d *RedditDispatcher) ReadEnabledAccountMonitor(ctx context.Context, projectID string, platform model.Provider, accountID string, days int) (*model.AccountMonitorRead, error) {
	return d.readAccountMonitor(ctx, projectID, platform, accountID, days, true, true, nil)
}

// readAccountMonitor is the body of ListAccountCampaignMetrics, ReadAccountMonitor,
// ReadAccountMonitorIn and ReadEnabledAccountMonitor: withCurrency also reads the account's
// currency, activeOnly limits the reports to every ACTIVE campaign (only is then not read), and
// otherwise a non-nil only limits them to those campaign ids (nil reads every campaign) — see
// reddit.Client.ListAccountCampaignsIn.
func (d *RedditDispatcher) readAccountMonitor(ctx context.Context, projectID string, platform model.Provider, accountID string, days int, withCurrency, activeOnly bool, only map[string]bool) (*model.AccountMonitorRead, error) {
	// Validated up front, before any credential is resolved — mirrors googleads.ValidateCustomerID's
	// ordering (internal/dispatch/googleads.go): an unauthenticated malformed-id caller should never
	// cost a credential decrypt.
	if err := reddit.ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrAccountIDMalformed, err)
	}
	if err := validateMonitorDays(days); err != nil {
		return nil, err
	}
	client, err := d.resolveMonitorClient(ctx, projectID, platform, accountID)
	if err != nil {
		return nil, err
	}
	// Resolved once and reported on the read, so the account-wide totals read the same days
	// (ReadAccountDeliveryTotals, #784).
	window := client.MonitorWindow(days)
	var rows []reddit.AccountCampaignRow
	var currency string
	var lerr error
	if activeOnly {
		rows, currency, lerr = client.ListActiveAccountCampaignsInWindow(ctx, accountID, window, withCurrency)
	} else {
		rows, currency, lerr = client.ListAccountCampaignsInWindow(ctx, accountID, window, withCurrency, only)
	}
	if lerr != nil {
		// Defense in depth only: reachable if ListAccountCampaignsIn's own shape check ever
		// diverges from ValidateAccountID's above it.
		if errors.Is(lerr, reddit.ErrInvalidAccountID) {
			return nil, fmt.Errorf("%w: %w", domain.ErrAccountIDMalformed, lerr)
		}
		return nil, lerr
	}
	// The ad review read (#858) runs only when there is a row to report it on.
	var review map[string]reddit.AdReview
	if len(rows) > 0 {
		review = readRedditAdReview(ctx, client, projectID, accountID)
	}
	out := make([]model.AccountCampaignMetrics, 0, len(rows))
	for _, r := range rows {
		// Conversions is left nil: this read never asks Reddit for conversions, so it has
		// nothing to report. The BFF set campaignMetrics[].conversions to a literal 0
		// (reddit-ads.service.ts:300) and the port copied it, which is a measurement claim
		// nothing here can support — and monitor_reddit.go's "clicks but 0 conversions"
		// rule then fired for every campaign past its click floor, since a real nonzero
		// count could never arrive to suppress it. linuxfoundation/lfx-self-serve#3020.
		//
		// nil is what AccountMonitorCampaign's design-layer comment already prescribes for
		// this case — "ABSENT when this platform/row could not measure conversions, not a
		// measured 0" — and matches the sibling reader in internal/platform/reddit/
		// metrics.go, which leaves the brief path's Conversions nil for the same reason and
		// says so.
		out = append(out, model.AccountCampaignMetrics{
			PlatformCampaignID: r.CampaignID,
			Name:               r.Name,
			Status:             r.Status,
			Spend:              r.SpendUSD,
			Impressions:        r.Impressions,
			Clicks:             r.Clicks,
			Ctr:                r.Ctr,
			// goal_value routed by goal_type (reddit.AccountCampaignRow.TotalBudget's doc
			// comment): a DAILY_SPEND campaign is paced as a daily budget, and an unknown
			// goal_type sets neither, so the rule engine reports pacing as unknown.
			BudgetDay:     r.DailyBudget,
			TotalBudget:   r.TotalBudget,
			StartDate:     r.StartDate,
			EndDate:       r.EndDate,
			FlightLastDay: r.FlightLastDay,
			FetchFailed:   r.FetchFailed,
			FailureClass:  r.FailureClass,
		})
		applyRedditAdReview(&out[len(out)-1], review)
	}
	return &model.AccountMonitorRead{Rows: out, Currency: currency, Window: &window}, nil
}

var _ service.AccountDeliveryTotalsReader = (*RedditDispatcher)(nil)

// ReadAccountDeliveryTotals implements service.AccountDeliveryTotalsReader for the account-wide
// monitor (#784): one unfiltered account report over window, the one the account read reported
// (reddit.Client.ReadAccountDeliveryTotals), because the account-wide read reports only on
// ACTIVE campaigns. Same guards and credential as readAccountMonitor.
func (d *RedditDispatcher) ReadAccountDeliveryTotals(ctx context.Context, projectID string, platform model.Provider, accountID string, window model.MonitorWindow) (*model.AccountDeliveryTotals, error) {
	if err := reddit.ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrAccountIDMalformed, err)
	}
	client, err := d.resolveMonitorClient(ctx, projectID, platform, accountID)
	if err != nil {
		return nil, err
	}
	return client.ReadAccountDeliveryTotals(ctx, accountID, window)
}

// resolveMonitorClient resolves the Reddit credential for the account-monitor read of accountID
// and its client, then confirms accountID names the SAME account the resolved connection is
// configured for. A raw ad account id that does not match is refused rather than silently served
// the connection's own account's data under a different label, or silently ignored — either of
// which would misattribute whichever account the caller thought it was reading.
//
// The credential follows credsSource.monitorResolver (#615), the rule Google's monitor adopted in
// #591: the project's own connection when it is configured for accountID; otherwise the LF system
// row when THAT is configured for it; otherwise the project's own connection again, which the
// equality check below then refuses as before. So a project whose campaigns were created on the
// LF system account — every project with no Reddit connection of its own, every project that
// disconnected its own, and every project while forced-system creation is on — can monitor them.
//
// Trust boundary (round-17 review): the account-id equality check alone did NOT close the
// credential-scope gap, because the read then returned every campaign on the account, and any
// caller who knew the shared LF system account's id (recoverable from its own past campaigns'
// result blobs, see redditCreationAccountID) was served every foundation's campaigns on it. That
// is why the system fallback was refused outright. Orchestrator.ReadAccountCampaignMetrics now
// reduces the read to the campaigns this service recorded for the project before anything leaves
// the service (scopeAccountMonitor, filterMonitorRows), and MonitorScopeForAccount refuses a
// campaign recorded under another account, or under none, with a 409. The rule kept from the
// refusal: the LF system credential reads only the account the LF system row is configured for;
// any other account is a 404 (noOwnConnection) before any client is built or request is sent,
// unless the system row's stored account id is malformed, which is the system-row defect (#709,
// credsSource.monitorResolver).
func (d *RedditDispatcher) resolveMonitorClient(ctx context.Context, projectID string, platform model.Provider, accountID string) (*reddit.Client, error) {
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.monitorResolver(accountID))
	if err != nil {
		return nil, err
	}
	// Both sides are already guaranteed non-empty by this point — reddit.ValidateAccountID
	// (called by every caller of this method before it resolves any credential) rejects an
	// empty accountID, and resolveRedditClientWithCreds above already refused an empty
	// res.accountID as ErrAccountNotSelected — so this is a plain equality check, not a guard
	// against either side being blank.
	want := strings.TrimSpace(accountID)
	got := strings.TrimSpace(res.accountID)
	if want != got {
		// domain.ErrAccountNotManagedByConnection, not ErrConnectionNotUsable (round-18
		// review): the stored connection is fine, the REQUEST named a different account.
		// ErrConnectionNotUsable's classification tells the caller to check that the stored
		// credential is active and valid, which is the wrong remedy for a request mismatch.
		return nil, fmt.Errorf("%w: reddit connection for project %s resolves to account %s, not the requested account %s",
			domain.ErrAccountNotManagedByConnection, projectID, got, want)
	}
	return client, nil
}

// ProbeConnection verifies the project's stored Reddit connection against Reddit itself: it
// refreshes the stored credential and reads the configured ad account.
//
// It satisfies the service-side ConnectionProber interface, type-asserted by
// Orchestrator.ProbeConnection for the connection-test endpoint. Read-only: it creates,
// changes and deletes nothing.
//
// d.creds.resolveOwned, never d.creds.resolve — see GoogleAdsDispatcher.ProbeConnection for
// the shared rationale.
//
// Reddit's probe addresses the configured account DIRECTLY (GET /ad_accounts/{id}) instead of
// enumerating and checking membership, because that read already exists as CreateCampaign's
// Step 1. That is the stronger form of the check — it proves reachability of the account this
// connection will actually dispatch to, rather than that the account appears in a list — and it
// is why this arm needed no account enumeration endpoint to be built first. X makes the same
// choice for the same reason (TwitterDispatcher.ProbeConnection), against its account root, so
// this is one of two direct probes rather than the only one. The verdict for a 404 is decided by
// reddit.ProbeAccountUnreachable, asked below BEFORE probeClass: it explains why a 404 is
// Reddit answering the question asked here and a defect anywhere else, and it answers with the
// account id rather than the credential. reddit.ProbeCredentialRejected documents the other
// half of the same split — why a 404 is deliberately not a rejection — but decides nothing
// here.
//
// An account-less connection is converted to the probe path's own confirmed verdict rather
// than passed through as ErrAccountNotSelected. The two sentinels disagree about what the
// caller should do, and for a connection TEST this one is right: there is nothing to verify
// and campaign creation on this connection cannot succeed, which is the question being asked,
// so reporting it as a failed test beats reporting a setup state the test arm would have to
// translate anyway.
func (d *RedditDispatcher) ProbeConnection(ctx context.Context, projectID string, platform model.Provider) error {
	subject := probeSubject{platform: platform}
	// useCache=false: a probe must present the STORED refresh token, not a live access token some
	// earlier dispatch left in a cached client. See resolveRedditClientWithCredsCache.
	client, res, err := d.resolveRedditClientWithCredsCache(ctx, projectID, platform, d.creds.resolveOwned, false)
	if err != nil {
		if errors.Is(err, domain.ErrAccountNotSelected) {
			return subject.noAccountConfigured()
		}
		return err
	}
	subject.accountID = res.accountID
	if verr := client.VerifyAccount(ctx); verr != nil {
		// Raised by the client's own guard before any request is built, so Reddit never saw
		// the credential. Answered here rather than by either predicate: the rejection arm
		// would blame the credential, and the inconclusive default would blame Reddit's
		// availability for an id no Reddit request can address.
		if errors.Is(verr, reddit.ErrInvalidAccountID) {
			return subject.accountIDNotUsable()
		}
		// A 404 on the account resource: the credential was accepted, the account was not
		// found. Answered before probeClass because it is a confirmed failure neither standard
		// predicate can state correctly. ProbeCredentialRejected used to claim it, which read
		// as "reddit ads rejected the stored credential" and sent the operator to re-authorise
		// a credential Reddit had just honoured. Dropping it from that predicate without this
		// arm is no better in a different way: it then matches NEITHER predicate, which is the
		// service-defect arm — a typed 500 paging us about an account id the operator needs to
		// repoint. The remedy is the account id, and only this verdict says so.
		if reddit.ProbeAccountUnreachable(verr) {
			return subject.accountNotReachable()
		}
		return subject.probeClass(verr, reddit.ProbeCredentialRejected, reddit.ProbeInconclusive, reddit.ProbeNotSent)
	}
	// The credential authenticates and reaches the account — and a connection that names no
	// conversion pixel still fails on first use. reddit.Client.CreateCampaign refuses EVERY
	// objective without a pixel (confirmed against the live API on 2026-08-13, not just the
	// documented conversions case), before any upstream call, so this is a certainty rather
	// than a prediction. Reporting OK: true here would recreate the exact failure this endpoint
	// exists to catch: a connection that tests clean and fails on first use.
	//
	// Strictly, the connection is not unusable for EVERY campaign: reddit.CampaignInput carries
	// a per-campaign ConversionPixelID that the client prefers when set, and Dispatch above
	// passes redditConfig.conversionPixelId straight into it (reddit.go:178), so a brief that
	// carries its own pixel dispatches fine on this connection. That override keeps working and
	// is pinned by TestCreateCampaign_CampaignPixelOverridesAnAccountWithNone — this verdict
	// does not narrow it, and must not be read as saying the override is dead.
	//
	// The verdict is still OK: false, because the override is the exception and not the
	// configuration. The pixel identifies the advertiser and belongs to the ad ACCOUNT; the
	// service supplies no default for it, so every brief that omits the optional override —
	// which is what "optional" means at docs/api-catalog.md — is rejected by Reddit before any
	// upstream call on a connection configured this way. Reporting such a connection healthy
	// on the strength of a field each individual brief would have to re-supply is the "tests
	// clean, fails on first use" false positive this endpoint exists to remove, and the
	// verdict's text names the field and where the operator finds it.
	//
	// Read from the same place the client reads it — the account config on the connection row —
	// rather than from providerConfig directly, so the probe cannot disagree with the create
	// path about what "configured" means.
	if strings.TrimSpace(client.ConversionPixelID()) == "" {
		return subject.requiredConfigMissing("conversion pixel id",
			"Reddit Ads → Events Manager lists the account's pixel")
	}
	return nil
}

// redditCreationAccountID reports the ad account the campaign was CREATED under, or "" when
// the persisted result blob does not record it.
//
// Unlike the google-ads, microsoft, linkedin and meta siblings there is NO recoverable
// fallback: reddit.CampaignResult's RedditURL is the bare ads-manager constant
// ("https://ads.reddit.com") and has never carried an account id, so a row written before the
// explicit accountId field existed records no provenance anywhere and cannot be checked. Such
// a row is waved through as "unknown"; only a re-dispatch can give it a provenance.
//
// An EMPTY return means "unknown, proceed": absence must not become a new failure signal for
// pre-existing rows, so only a present-AND-different id is treated as a mismatch by callers.
func redditCreationAccountID(campaign *model.Campaign) string {
	if campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var blob struct {
		AccountID string `json:"accountId"`
	}
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return ""
	}
	return strings.TrimSpace(blob.AccountID)
}

// verifyRedditAccountMatch refuses an operation on a campaign that was created under a
// DIFFERENT ad account than the project's current connection resolves to.
//
// Reddit campaign ids are unique only WITHIN an ad account, and a project's connection can be
// re-pointed between create and a later read/toggle. Without this check the stored
// PlatformCampaignID is addressed against the NEW account, where it either matches nothing —
// rendered on the read path as a campaign with genuinely zero activity — or collides with an
// unrelated campaign, whose numbers become this campaign's measurement or whose delivery is
// changed by the toggle.
//
// Shared by ReadMetrics and ToggleStatus so the two cannot drift, and returns
// domain.ErrCampaignAccountMismatch exactly as the google-ads and microsoft adapters do.
func verifyRedditAccountMatch(op string, campaign *model.Campaign, client *reddit.Client) error {
	created := redditCreationAccountID(campaign)
	current := strings.TrimSpace(client.AccountID())
	// Neither unknown is a mismatch. An absent CREATED id is the pre-existing-row case. An
	// empty CURRENT id cannot prove anything either — "not selected" is an absence, not a
	// different account, and reporting one would render as "resolves to account " with an
	// empty name. resolveRedditClient already refuses an account-less connection with
	// ErrAccountNotSelected, so this arm is unreachable today; it is stated rather than relied
	// upon so the guard stays correct if that precondition is ever relaxed, as it is on meta.
	if created == "" || current == "" || created == current {
		return nil
	}
	return fmt.Errorf("%s: campaign %s was created under reddit ad account %s but the project's current connection resolves to account %s: %w",
		op, campaign.PlatformCampaignID, created, current, domain.ErrCampaignAccountMismatch)
}

// redditResultBlob is the part of the persisted CampaignResult blob the toggle, bid and keyword
// paths read back.
type redditResultBlob struct {
	AdGroupID string                 `json:"adGroupId"`
	AdGroups  []reddit.AdGroupResult `json:"adGroups"`
	AdID      string                 `json:"adId"`
	AdIDs     []string               `json:"adIds"`
}

// readRedditResult decodes the persisted CampaignResult blob; false when it is missing or
// unparseable.
func readRedditResult(campaign *model.Campaign) (redditResultBlob, bool) {
	var blob redditResultBlob
	if campaign == nil || len(campaign.Result) == 0 || json.Unmarshal(campaign.Result, &blob) != nil {
		return redditResultBlob{}, false
	}
	return blob, true
}

// redditAdGroups returns every ad group the create path recorded with an id, in creation order:
// the adGroups list (#804), else the one adGroupId of a row written before it existed, with no
// targeting type. A missing/unparseable blob yields none.
func redditAdGroups(campaign *model.Campaign) []reddit.AdGroupResult {
	blob, ok := readRedditResult(campaign)
	if !ok {
		return nil
	}
	var groups []reddit.AdGroupResult
	for _, g := range blob.AdGroups {
		if strings.TrimSpace(g.ID) != "" {
			groups = append(groups, g)
		}
	}
	if len(groups) == 0 && strings.TrimSpace(blob.AdGroupID) != "" {
		groups = []reddit.AdGroupResult{{ID: blob.AdGroupID}}
	}
	return groups
}

// redditChildIDs pulls the ad group + ad ids the create path stored in the persisted
// CampaignResult blob: every ad group (redditAdGroups), and every ad of a one-ad-per-variant
// create (adIds, #549 gap 6) or of any ad group, else the one adId. A missing/unparseable blob
// yields empty ids (only the campaign is toggled) rather than an error — the service already
// blocks toggling a degraded campaign.
func redditChildIDs(campaign *model.Campaign) (adGroupIDs, adIDs []string) {
	blob, ok := readRedditResult(campaign)
	if !ok {
		return nil, nil
	}
	seen := map[string]bool{}
	add := func(id string) {
		if strings.TrimSpace(id) != "" && !seen[id] {
			seen[id] = true
			adIDs = append(adIDs, id)
		}
	}
	for _, id := range blob.AdIDs {
		add(id)
	}
	for _, g := range redditAdGroups(campaign) {
		adGroupIDs = append(adGroupIDs, g.ID)
		for _, id := range g.AdIDs {
			add(id)
		}
	}
	if len(adIDs) == 0 {
		add(blob.AdID)
	}
	return adGroupIDs, adIDs
}

// unconfirmedToggleError wraps a toggle whose platform outcome is unknowable (the change may
// have been applied). Callers detect it via the Unconfirmed() behavioral interface with
// errors.As — no shared sentinel needed across the dispatch/service package boundary (mirrors
// preCreateError / NoUpstreamCreate).
type unconfirmedToggleError struct{ err error }

func (e *unconfirmedToggleError) Error() string {
	return "status change outcome is unconfirmed (it may have been applied): " + e.err.Error()
}
func (e *unconfirmedToggleError) Unwrap() error     { return e.err }
func (e *unconfirmedToggleError) Unconfirmed() bool { return true }

// redditRunStatus maps the service-level run state (active/paused) to the reddit client's
// configured_status enum.
func redditRunStatus(status string) (string, error) {
	switch status {
	case model.CampaignRunActive:
		return reddit.StatusActive, nil
	case model.CampaignRunPaused:
		return reddit.StatusPaused, nil
	default:
		return "", fmt.Errorf("unsupported campaign run status %q (want %q or %q)", status, model.CampaignRunActive, model.CampaignRunPaused)
	}
}

// redditSnapshotConfig returns the copy of cfg that is persisted to config_snapshot (stored
// UNENCRYPTED and indexed).
//
// PostURL and ImageURL go through sanitizeSnapshotURL: either may carry secrets (a post URL,
// or a signed image URL — the client's step log redacts them via redactURL for exactly this
// reason).
//
// Every other caller string the client does not shape-check goes through
// sanitizeSnapshotText — the helper X's tweetText and Microsoft's keywords use — which
// reduces any link-shaped run to scheme+host and drops one carrying userinfo. The fields that
// matter are Variants[].Headline and Body, and TextBody (#1215): operator-authored ad copy where a link gets pasted,
// and a password-reset URL keeps its secret in the PATH as readily as in the query. Keywords
// (caller-typed targeting terms, exactly as Microsoft's are) and each NegativeKeywords text, GeoTargets, SubCountryGeoTargets, ExcludedSubCountryGeoTargets, Subreddits,
// Interests, ConversionPixelID, and CallToAction and VideoGoal (each validated only when it is
// USED — CallToAction is ignored once PostURL is set, VideoGoal unless the objective is
// video_views — so an unused one reaches the snapshot as typed) get the same treatment; an
// ordinary term, name, id or enum value passes through unchanged.
//
// Kept verbatim: Objective (refused by the client unless it names a known objective),
// ImageAssetID, VideoAssetID, ThumbnailAssetID and each CarouselCards[].ImageAssetID (stored
// asset keys, validated as UUIDs before the create), numbers and dates. A carousel card's
// Headline is ad copy (sanitizeSnapshotText) and its DestinationURL a caller URL
// (sanitizeSnapshotURL), like a variant's headline and the post URL. The display URL (#856) is a
// caller URL too, kept as scheme and host only; that still replays through checkRedditDisplayURL
// and its domain check.
// Bidding is kept verbatim too: redditBidPlan refuses a strategy other than automatic, manual,
// targetCost or costCap (the last two only behind REDDIT_BID_STRATEGIES_ENABLED, #880) before
// anything is sent, and bidAmount is a number
// (TestConfigSnapshot_BiddingRoundTripsThroughTheValidator replays the stored copy).
//
// cfg is passed by value but its slices share backing arrays with the config Dispatch sends,
// so every slice that is rewritten is REALLOCATED first: the FULL url and text must still
// reach Reddit, and only the stored copy is redacted.
func redditSnapshotConfig(cfg redditConfig) redditConfig {
	snapshot := cfg
	snapshot.PostURL = sanitizeSnapshotURL(cfg.PostURL)
	snapshot.ImageURL = sanitizeSnapshotURL(cfg.ImageURL)
	snapshot.DisplayURL = sanitizeSnapshotURL(cfg.DisplayURL)
	snapshot.GeoTargets = sanitizeSnapshotTexts(cfg.GeoTargets)
	snapshot.SubCountryGeoTargets = sanitizeSnapshotTexts(cfg.SubCountryGeoTargets)
	snapshot.ExcludedSubCountryGeoTargets = sanitizeSnapshotTexts(cfg.ExcludedSubCountryGeoTargets)
	snapshot.Subreddits = sanitizeSnapshotTexts(cfg.Subreddits)
	snapshot.Interests = sanitizeSnapshotTexts(cfg.Interests)
	snapshot.Keywords = sanitizeSnapshotTexts(cfg.Keywords)
	if cfg.NegativeKeywords != nil {
		snapshot.NegativeKeywords = make([]redditNegativeKeywordConfig, len(cfg.NegativeKeywords))
		for i, k := range cfg.NegativeKeywords {
			snapshot.NegativeKeywords[i] = redditNegativeKeywordConfig{Text: sanitizeSnapshotText(k.Text), MatchType: k.MatchType}
		}
	}
	snapshot.CallToAction = sanitizeSnapshotText(cfg.CallToAction)
	snapshot.ConversionPixelID = sanitizeSnapshotText(cfg.ConversionPixelID)
	snapshot.VideoGoal = sanitizeSnapshotText(cfg.VideoGoal)
	// Tracker URLs carry a measurement provider's account parameters: the snapshot keeps each
	// type and only its URL's scheme and host (path, query and fragment dropped, #861).
	if cfg.EventTrackers != nil {
		snapshot.EventTrackers = make([]reddit.EventTracker, len(cfg.EventTrackers))
		for i, t := range cfg.EventTrackers {
			snapshot.EventTrackers[i] = reddit.EventTracker{Type: t.Type, URL: sanitizeSnapshotURL(t.URL)}
		}
	}
	if cfg.CarouselCards != nil {
		snapshot.CarouselCards = make([]redditCarouselCard, len(cfg.CarouselCards))
		for i, c := range cfg.CarouselCards {
			snapshot.CarouselCards[i] = redditCarouselCard{
				ImageAssetID:   c.ImageAssetID,
				Headline:       sanitizeSnapshotText(c.Headline),
				DestinationURL: sanitizeSnapshotURL(c.DestinationURL),
			}
		}
	}
	if cfg.TextBody != nil {
		body := sanitizeSnapshotText(*cfg.TextBody)
		snapshot.TextBody = &body
	}
	if cfg.Variants != nil {
		snapshot.Variants = make([]reddit.AdVariant, len(cfg.Variants))
		copy(snapshot.Variants, cfg.Variants)
		for i := range snapshot.Variants {
			snapshot.Variants[i].Headline = sanitizeSnapshotText(cfg.Variants[i].Headline)
			snapshot.Variants[i].Body = sanitizeSnapshotText(cfg.Variants[i].Body)
		}
	}
	return snapshot
}

// campaignFromReddit maps the client result to the persistence model. The
// orchestrator fills project/brief/job/platform (and, for a retained ambiguous
// orphan, status); this sets what only the dispatcher knows — upstream id, name, the
// provider result blob, and a "created" status on the success path (the orchestrator
// does not set one on success, and UpsertCampaign writes Status verbatim).
func campaignFromReddit(ctx context.Context, r *reddit.CampaignResult, cfg redditConfig) *model.Campaign {
	c := &model.Campaign{
		PlatformCampaignID: r.CampaignID,
		CampaignName:       r.CampaignName,
		Status:             campaignStatusCreated,
	}
	// Persist the budget/schedule/config the caller supplied. The Reddit client creates
	// campaigns with goal_type LIFETIME_SPEND (client.go) — budgetUsd is a LIFETIME spend cap —
	// unless budgetType is "daily" (#549 gap 9), which sends DAILY_SPEND, so the persisted
	// budget_type follows the same resolution. ConfigSnapshot captures the validated config for
	// reconciliation, with its caller URLs and free text redacted — see redditSnapshotConfig.
	goalType, _ := reddit.ResolveBudgetGoalType(cfg.BudgetType) // validated before the create
	lifetime := goalType != reddit.GoalTypeDailySpend
	applyCampaignConfig(ctx, c, cfg.BudgetUSD, lifetime, cfg.StartDate, cfg.EndDate, redditSnapshotConfig(cfg))
	if raw, err := json.Marshal(r); err == nil {
		c.Result = raw
	}
	return c
}

// decodeBriefFields pulls the shared event fields out of the brief. EventName is
// required by every platform's create contract.
func decodeBriefFields(brief *model.CampaignBrief) (briefFields, error) {
	var bf briefFields
	// The event/course destination is the brief's TOP-LEVEL url field (design/brief.go),
	// not a nested JSON key — use it as the RegistrationURL.
	bf.RegistrationURL = strings.TrimSpace(brief.URL)
	// EventDetails is the primary source for the remaining fields; Copy may also carry
	// a token; a nested registrationUrl is a fallback only if the top-level url is empty.
	for _, blob := range []json.RawMessage{brief.EventDetails, brief.Copy} {
		if len(blob) == 0 {
			continue
		}
		var partial briefFields
		if err := json.Unmarshal(blob, &partial); err != nil {
			continue // a blob that isn't this shape is fine; skip it
		}
		// TRIMMED on assignment, matching decodeEventDetails (audience_build.go). Storing the
		// raw value and trimming only at the emptiness gate below left the two decoders
		// disagreeing on the same blob: `{"eventName":"  Foo  "}` yielded "  Foo  " here and
		// "Foo" there, and this value becomes the upstream campaign NAME.
		if bf.EventName == "" {
			bf.EventName = strings.TrimSpace(partial.EventName)
		}
		// `eventName` wins where both are present; `name` is the fallback rather than an
		// equal, so a blob that carries the explicit spelling is never overridden by the
		// generic one.
		//
		// Emptiness is SEMANTIC (TrimSpace), matching the final validation below and the
		// sibling decoders. A plain `== ""` let `{"eventName":" ","name":"Valid UI name"}`
		// skip the fallback and then fail that validation — a usable name discarded because
		// the other key held a space.
		if bf.EventName == "" {
			bf.EventName = strings.TrimSpace(partial.Name)
		}
		// `eventName` wins where both are present; `name` is the fallback rather than an
		// equal, so a blob that carries the explicit spelling is never overridden by the
		// generic one.
		//
		// Emptiness is SEMANTIC (TrimSpace), matching the final validation below and the
		// sibling decoders. A plain `== ""` let `{"eventName":" ","name":"Valid UI name"}`
		// skip the fallback and then fail that validation — a usable name discarded because
		// the other key held a space.
		if strings.TrimSpace(bf.EventName) == "" {
			bf.EventName = partial.Name
		}
		if bf.RegistrationURL == "" {
			bf.RegistrationURL = partial.RegistrationURL
		}
		if bf.HSToken == "" {
			bf.HSToken = partial.HSToken
		}
	}
	if strings.TrimSpace(bf.EventName) == "" {
		return bf, fmt.Errorf("brief %s has no eventName in its details", brief.ID)
	}
	return bf, nil
}

// redditMetricsConversionEvent returns the pixel event whose conversions the metrics read counts
// for campaign (#857), or "" when conversions are not read: the gate is off, the stored result
// cannot be read or records no event (a campaign created with neither the conversions nor the
// lead_generation objective, or one created before the event was recorded). It reads the service-written Result, never the
// ConfigSnapshot: a later config edit replaces the snapshot without a create, so the event it
// names need not be the one the campaign optimises toward.
func redditMetricsConversionEvent(campaign *model.Campaign) string {
	if os.Getenv(constants.EnvRedditConversionsMetricsEnabled) != "true" || campaign == nil || len(campaign.Result) == 0 {
		return ""
	}
	var result reddit.CampaignResult
	if err := json.Unmarshal(campaign.Result, &result); err != nil {
		return ""
	}
	// Re-checked so a stored value outside the pixel list keeps the plain read rather than
	// failing it: CountedConversionEvent of the conversions objective returns "" for one.
	if result.ConversionEvent == "" {
		return ""
	}
	return reddit.CountedConversionEvent("conversions", result.ConversionEvent)
}
