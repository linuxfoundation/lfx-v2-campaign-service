// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/nameregion"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
)

// Client is a standalone LinkedIn Marketing API client. Construct it with
// NewClient. Its methods are safe to call concurrently, provided the injected
// RuntimeConfig (its slices/maps) is not mutated by the caller after construction.
//
// The client holds mutable TOKEN state — the cached access token and its expiry, the
// rotated refresh token, and the single-flight pointer — all guarded by tokenMu. The
// injected Credentials value is treated as immutable: rotation is written to the
// dedicated fields below, never back into creds, because creds is also read WITHOUT
// tokenMu (validateCredentialShape, the CanRefresh fast path).
//
// Lifetime: this depends on the CALLER, and since LFXV2-3033 the two differ. Dispatch still
// constructs a Client per operation, so its token cache is per-dispatch and coalesces only the
// many calls one dispatch makes. The TOGGLE and METRICS paths instead reuse a client cached per
// connection row+version (internal/dispatch's clientCache, via cachedLinkedInClient), so on
// those paths the token cache legitimately spans requests and outlives a single operation.
// Sharing is safe because every mutable field here is written under tokenMu, which is never held
// across the network call. What remains out of scope is a token store shared across PROCESSES;
// that would still belong elsewhere, not here.
type Client struct {
	creds      Credentials
	cfg        RuntimeConfig
	httpClient *http.Client
	baseURL    string
	apiVersion string
	// now allows tests to control the clock. Defaults to time.Now.
	now func() time.Time
	// retryBaseDelay is the base for exponential 429 backoff. Defaults to the
	// retryBaseDelay const; tests may shrink it to keep runs fast.
	retryBaseDelay time.Duration

	// tokenURL is LinkedIn's OAuth2 token endpoint. Defaults to oauthTokenURL;
	// tests point it at an httptest.Server.
	tokenURL string

	// tokenMu guards the cached access token, its expiry, the adopted rotated
	// refresh token AND the inflight single-flight pointer. It is held only for the
	// brief cache read/write and to publish or clear the inflight refresh — NEVER
	// across the network call (see accessTokenValue), so a slow token endpoint
	// cannot serialize every concurrent call behind the refresher.
	tokenMu     sync.Mutex
	accessToken string
	tokenExpiry time.Time
	// refreshToken and refreshExpiry are the MUTABLE refresh state, seeded from creds
	// in NewClient and updated when LinkedIn rotates the token. They are separate from
	// c.creds because c.creds is read without the lock elsewhere; every access to these
	// two is under tokenMu.
	refreshToken  string
	refreshExpiry time.Time

	// inflight coalesces concurrent token refreshes so N concurrent callers produce
	// ONE exchange. The caller that finds the cache empty/expired becomes the leader
	// and runs the fetch on a detached context; followers wait on the shared
	// tokenRefresh.done. Mirrors the google-ads and microsoft clients.
	inflight *tokenRefresh

	// currencyMu guards accountCurrencies, the memo behind CachedAccountCurrency (#821). A
	// LinkedIn ad account's currency is fixed when the account is created, so a code read once
	// stays true for the life of this client.
	currencyMu        sync.Mutex
	accountCurrencies map[string]string
	// pastCacheCheck, when non-nil, is called by accessTokenValue immediately after
	// the fast-path cache read and while tokenMu is still held. Unexported and nil in
	// production, so it costs one nil check on the token path and nothing else.
	//
	// It exists because the single-flight property CANNOT be tested without it. The
	// test must release the leader's exchange only once every caller has crossed the
	// cache check; any barrier the test can raise on its own side signals BEFORE the
	// call, leaving the caller free to be descheduled between the signal and the cache
	// read. Once the leader is released it populates the cache, so such a straggler
	// finds a WARM cache, returns without consulting inflight, and a non-coalescing
	// implementation reports exchanges == 1 — the test passes its own negation. Only a
	// hook INSIDE the lock, past the read, can order the release after the last
	// caller's cache check. The alternative is a test whose correctness depends on the
	// scheduler, which is not a test.
	pastCacheCheck func()

	// imagePollInterval and imageAvailabilityWait bound the Images API availability poll
	// (images.go). Defaults set in NewClient; WithImagePolling overrides them.
	imagePollInterval     time.Duration
	imageAvailabilityWait time.Duration
	// videoPollInterval and videoAvailabilityWait bound the Videos API availability poll
	// (videos.go). Defaults set in NewClient; WithVideoPolling overrides them.
	videoPollInterval     time.Duration
	videoAvailabilityWait time.Duration
	// documentPollInterval and documentAvailabilityWait bound the Documents API availability
	// poll (documents.go, #665). Defaults set in NewClient; WithDocumentPolling overrides them.
	documentPollInterval     time.Duration
	documentAvailabilityWait time.Duration
}

// Option customizes a Client.
type Option func(*Client)

// noFollow is the CheckRedirect policy for every client this package uses: it
// returns http.ErrUseLastResponse so the client does NOT follow redirects and
// hands the 3xx response back to doRequest, where a non-2xx status is surfaced as
// an error (a 3xx on a mutating request is then classified as an ambiguous
// outcome). The LinkedIn REST API returns JSON directly and never legitimately
// 3xx-redirects these calls; not following keeps outcome classification sound —
// following a redirect could carry an already-committed mutating POST to a
// different target and let a later transport failure be misread as a safe
// pre-send failure, inviting a retry that DUPLICATES a paid campaign
// group/campaign/post/creative. Mirrors the Reddit client's noFollow.
func noFollow(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// WithHTTPClient overrides the default *http.Client (30s timeout). Redirect
// following is force-disabled on whatever client ends up in use (see NewClient),
// so an injected client cannot reintroduce redirect following.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.httpClient = h
		}
	}
}

// WithBaseURL overrides the API base URL. Primarily for tests (httptest.Server).
func WithBaseURL(u string) Option {
	return func(c *Client) {
		if u != "" {
			c.baseURL = strings.TrimRight(u, "/")
		}
	}
}

// withTokenURL overrides LinkedIn's OAuth2 token endpoint. Unexported: only tests
// use it, to point the refresh exchange at an httptest.Server.
func withTokenURL(u string) Option {
	return func(c *Client) {
		if u != "" {
			c.tokenURL = u
		}
	}
}

// withPastCacheCheck installs the hook accessTokenValue calls just after its
// fast-path cache read, with tokenMu held. Unexported: only the single-flight test
// uses it, to release the leader's exchange strictly after every concurrent caller
// has crossed the cache check. See Client.pastCacheCheck for why the property is
// untestable without it.
//
// The hook runs UNDER tokenMu, so it must not call back into the Client.
func withPastCacheCheck(fn func()) Option {
	return func(c *Client) {
		if fn != nil {
			c.pastCacheCheck = fn
		}
	}
}

// WithClock overrides the time source. For tests.
func WithClock(now func() time.Time) Option {
	return func(c *Client) {
		if now != nil {
			c.now = now
		}
	}
}

// withRetryBaseDelay overrides the exponential-backoff base for 429 retries.
// Unexported: only tests use it, to keep retry runs fast.
func withRetryBaseDelay(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.retryBaseDelay = d
		}
	}
}

// NewClient builds a Client from injected credentials and runtime config.
// The package never reads env vars or files; everything comes through here.
func NewClient(creds Credentials, cfg RuntimeConfig, opts ...Option) *Client {
	c := &Client{
		creds:          creds,
		cfg:            cfg,
		httpClient:     &http.Client{Timeout: requestTimeout, CheckRedirect: noFollow},
		baseURL:        baseURL,
		apiVersion:     apiVersion,
		tokenURL:       oauthTokenURL,
		now:            time.Now,
		retryBaseDelay: retryBaseDelay,

		imagePollInterval:     defaultImagePollInterval,
		imageAvailabilityWait: defaultImageAvailabilityWait,
		videoPollInterval:     defaultVideoPollInterval,
		videoAvailabilityWait: defaultVideoAvailabilityWait,

		documentPollInterval:     defaultDocumentPollInterval,
		documentAvailabilityWait: defaultDocumentAvailabilityWait,
	}
	for _, o := range opts {
		o(c)
	}
	// Seed the mutable refresh state from the injected credentials.
	c.refreshToken = strings.TrimSpace(creds.RefreshToken)
	c.refreshExpiry = creds.RefreshTokenExpiresAt
	// Enforce the no-follow redirect policy UNCONDITIONALLY on whatever client ended
	// up on c.httpClient — INCLUDING one supplied via WithHTTPClient, which replaces
	// the default above. Following a redirect would carry an already-committed
	// mutating POST to a different target and muddy outcome classification, so
	// no-follow is a correctness requirement, not a default: even a caller-supplied
	// CheckRedirect is overridden (a callback that returns nil, or follows N hops
	// then stops, would still follow). The override is applied to a SHALLOW COPY so
	// the caller's *http.Client is never mutated (it may be reused elsewhere).
	// Mirrors the Reddit client's NewClient enforcement.
	if c.httpClient != nil {
		hc := *c.httpClient
		hc.CheckRedirect = noFollow
		c.httpClient = &hc
	}
	return c
}

// ---------------------------------------------------------------------------
// Local request / result types (mirror the TS request/result)
// ---------------------------------------------------------------------------

// CreativeVariant is one ad variant. Mirrors LinkedInCreativeVariant.
type CreativeVariant struct {
	IntroText string
	Headline  string
	ImageURN  string // optional
	// ImageAssetID optionally names a stored creative asset whose bytes are uploaded through
	// the Images API and used as this variant's thumbnail (images.go). It is a key into
	// CampaignInput.Images and is MUTUALLY EXCLUSIVE with ImageURN.
	ImageAssetID string
	// VideoAssetID optionally names a stored MP4 creative asset (#586) uploaded through the
	// Videos API and used as this variant's video (videos.go). It is a key into
	// CampaignInput.Videos, is MUTUALLY EXCLUSIVE with ImageURN and ImageAssetID, and is
	// all-or-none across a campaign's variants: a video campaign has format SINGLE_VIDEO.
	VideoAssetID string
	// ThumbnailAssetID optionally names a stored PNG or JPEG creative asset (#1044) uploaded as the
	// thumbnail of this variant's video (videos.go). It is a key into CampaignInput.VideoThumbnails,
	// is refused without VideoAssetID, and variants sharing a video must name the same one: the
	// thumbnail belongs to the video upload. Empty uploads the video as before.
	ThumbnailAssetID string
	// CaptionsAssetID optionally names a stored SRT caption file (#1068) uploaded as the English
	// captions of this variant's video (video_captions.go). It is a key into
	// CampaignInput.VideoCaptions, is refused without VideoAssetID, and variants sharing a video
	// must name the same one or none. Empty uploads the video without captions, as before.
	CaptionsAssetID string
	// Name optionally names this variant's creative (#589); empty keeps "<event> | variant-N".
	// See creativeName. No two variants of one campaign may share a name (ValidateVariantFields).
	Name string
	// CallToAction is optionally one of CallToActionLabels, sent as the dark post's
	// contentCallToActionLabel (#588). Empty sends none, as before.
	CallToAction string
	// Description is the optional article description (#588), normalized and cut to
	// maxDescriptionLen. Empty sends "", as before.
	Description string
}

// CampaignInput is the full campaign-creation request. Mirrors
// LinkedInCampaignCreateRequest (the fields CreateCampaign consumes).
type CampaignInput struct {
	EventName       string
	RegistrationURL string
	HSToken         string // optional
	BudgetUSD       float64
	LifetimeBudget  bool
	// DailyCapUSD is the optional daily spending cap beside a LIFETIME budget (#584), in USD like
	// BudgetUSD. ZERO means no cap. When set, the campaign carries both totalBudget (BudgetUSD)
	// and dailyBudget (this). See ValidateDailyCap.
	DailyCapUSD      float64
	StartDate        string // YYYY-MM-DD
	EndDate          string // YYYY-MM-DD
	GeoTargets       []GeoTarget
	TargetingProfile string
	Variants         []CreativeVariant
	Project          string // required; the canonical LFX project slug (name's Project segment)
	// AdAccountID optionally overrides the default account. Must be in the
	// runtime config's accounts list when set.
	AdAccountID string
	// ManualCPCBid is the manual starting bid (LFXV2-2665), in USD like BudgetUSD (every
	// LinkedIn write here is USD). ZERO means AUTOMATIC bidding — objective WEBSITE_VISIT with
	// MAX_CLICK; a positive value is a manual max CPC under WEBSITE_CONVERSION (or, with Objective
	// ObjectiveWebsiteVisit, under WEBSITE_VISIT, #675). The objective and the campaign name's
	// Objective segment follow the choice. See campaignBidding.
	ManualCPCBid float64
	// Objective is the requested objectiveType (#582): "" lets ManualCPCBid decide, as above,
	// except for FormatDocument (#665), where "" becomes ObjectiveEngagement (MAX_REACH, automatic
	// only) and only ObjectiveEngagement or ObjectiveLeadGeneration is accepted (documentObjective);
	// ObjectiveEngagement for an image, video or carousel create (#836) is "Engagement clicks"
	// (MAX_CLICK, costType CPM, automatic only, no TargetCost) and is refused for text and boost
	// (ValidateEngagement);
	// ObjectiveWebsiteVisit is MAX_CLICK when automatic and a manual CPC (NONE) with a bid (#675;
	// the dispatcher gates that pairing); ObjectiveWebsiteConversion with ManualCPCBid 0 is
	// automatic bidding for conversions (MAX_CONVERSION, costType CPM) and requires Conversions,
	// because LinkedIn will not activate a MAX_CONVERSION campaign without an associated
	// conversion; ObjectiveLeadGeneration (#664) is automatic only (MAX_LEAD) and requires LeadGen.
	// See campaignBidding.
	Objective string
	// AwarenessGoal is linkedInConfig.awarenessGoal (#983): AwarenessGoalReach (MAX_REACH) or
	// AwarenessGoalImpressions (MAX_IMPRESSION), required with ObjectiveBrandAwareness and refused
	// with any other objective. See ValidateBrandAwareness.
	AwarenessGoal string
	// TargetCost is automatic bidding's optional target (#674), in USD at whole cents like
	// ManualCPCBid. ZERO sends no target, exactly as before #674; a positive value is sent as the
	// campaign's unitCost beside MAX_CLICK or MAX_CONVERSION (costType stays CPM). Refused with a
	// manual bid. The dispatcher gates it behind LINKEDIN_ADS_TARGET_COST_ENABLED. See
	// withTargetCost.
	TargetCost float64
	// ManualCostType is linkedInConfig.manualCostType (#1014): "" charges a manual bid per click
	// (costType CPC) as before; ManualCostTypeCPM per 1,000 impressions. See withManualCostType.
	ManualCostType string
	// CostCap is linkedInConfig.costCapUsd (#1014), in USD at whole cents: ZERO sends no cap; a
	// positive value turns automatic bidding into cost cap bidding (CAP_COST_AND_*, costType CPM,
	// unitCost = the cap). See withCostCap.
	CostCap float64
	// Images holds the stored image for every ImageAssetID a variant names, keyed by that
	// id. Each distinct key is uploaded ONCE per CreateCampaign however many variants share it.
	Images map[string]ImageUpload
	// Videos holds the stored video for every VideoAssetID a variant names, keyed by that id
	// (#586). Each distinct key is uploaded ONCE per CreateCampaign.
	Videos map[string]VideoUpload
	// VideoThumbnails holds the stored image for every ThumbnailAssetID a variant names, keyed by
	// that id (#1044). Each is sent with the video it belongs to.
	VideoThumbnails map[string]ImageUpload
	// VideoCaptions holds the stored SRT file for every CaptionsAssetID a variant names, keyed by
	// that id (#1068). Each is sent with the video it belongs to.
	VideoCaptions map[string]CaptionsUpload
	// CampaignGroupID optionally names an existing campaign group of the ad account (#1066), its
	// id or urn:li:sponsoredCampaignGroup:<id>, that the campaign is created in instead of the
	// event's own group. It is read and refused before anything is created unless it belongs to
	// the account, is ACTIVE, PAUSED or DRAFT, and starts no later than the campaign; its end is
	// then checked and widened like a reused group's (campaign_groups.go). Empty finds or creates
	// the event's group as before.
	CampaignGroupID string
	// StageToken, Tactic and SlotToken name a LABELLED or later-slot campaign (multi-campaign
	// cs-4). The dispatcher reads all three from the CLAIMED campaign row (its stored labels and
	// slot version), never from a request. All empty is an unlabelled slot-1 campaign
	// (buildCampaignName; its Region segment comes from GeoTargets, see linkedinRegion):
	//   - StageToken (ToFU, MoFU or BoFU) replaces the fixed "MoFU" in the Funnel Stage segment;
	//   - Tactic (a model.Tactic name token) shapes the Targeting segment (targetingSegment:
	//     "Retargeting" for the retargeting tactic, else "Prospecting <tactic>");
	//   - SlotToken ("#2" from slot 2 on, model.SlotNameToken) is appended to the Targeting
	//     segment too, so a second campaign's name differs from the first's while the name keeps
	//     exactly the 8 segments the data pipeline parses.
	//
	// The composed name is also the key findCampaignByNameInGroup reuses a campaign by, so a
	// slot-2 campaign never finds slot 1's (and never has its creatives pushed onto it). The
	// campaign GROUP name carries none of them: every slot of an event shares one group.
	StageToken string
	Tactic     string
	SlotToken  string
	// BriefID and EditionYear tie the names to one edition of an event (#721), which the dispatcher
	// reads from the stored brief, never from a request, so a retry composes the same names:
	//   - BriefID's first 12 hex characters end the campaign GROUP name (campaignGroupName), the
	//     short id #697 gave Google's names. Every brief (one per edition) gets its own group, and
	//     the campaign lookup is scoped to the group, so another edition's campaign is never reused.
	//   - EditionYear (a 19xx or 20xx year) is appended to the Event segment of the group and
	//     campaign names when the event name names no year (editionEventName), so the 2027 and 2028
	//     editions of "KubeCon Europe" are told apart in reports too.
	//
	// Both empty keeps every name byte for byte as before #721.
	BriefID     string
	EditionYear string
	// Conversions are conversion rule ids (#552) associated with the campaign once it exists,
	// through Campaign Conversions (conversions.go). CreateCampaign runs ValidateConversions on
	// them before any request. A failed association does not stop the create.
	Conversions []string
	// Targeting is the caller's own targetingCriteria (#552). When set it REPLACES the profile
	// clause (TargetingProfile is not read) and the hard-coded jobFunctions and
	// seniorityExclusions; the runtime config's EmployerExclusions still join exclude.employers.
	// CreateCampaign runs ValidateTargeting on it before any request. See targeting_criteria.go.
	Targeting *Targeting
	// LocationFacet is the facet GeoTargets are sent under (#837): "" or FacetLocations (a
	// member's recent or permanent location, the default) or FacetProfileLocations (permanent
	// location only). It applies to the profile and the custom targeting alike. CreateCampaign
	// runs ValidateLocationFacet on it before any request. A campaign found by name is not given
	// FacetProfileLocations: the create stops for reconciliation, as for Targeting.
	LocationFacet string
	// Format is the campaign format (#586): "" or FormatSingleImage creates today's
	// SPONSORED_UPDATES campaign from Variants; FormatText creates a TEXT_AD campaign from
	// TextAds, which requires a manual bid (ManualCPCBid > 0) and no Variants. See text_ads.go.
	// FormatBoost (#673) creates a SPONSORED_UPDATES campaign whose one creative sponsors
	// BoostPost, with no Variants or TextAds. See boost.go.
	Format string
	// TextAds are the Text Ad creatives of a FormatText create; refused under any other format.
	TextAds []TextAd
	// CarouselCards and CarouselIntroText are a FormatCarousel create's cards and post commentary
	// (#665); refused under any other format. Each card's ImageAssetID is a key into Images. See
	// carousel.go.
	CarouselCards     []CarouselCard
	CarouselIntroText string
	// Document, DocumentAssetID, DocumentTitle and DocumentIntroText are a FormatDocument create's
	// stored PDF, its asset id (recorded on the result), the post's media title and its
	// commentary (#665); refused under any other format. A document create's Objective is ""
	// (ObjectiveEngagement) or ObjectiveLeadGeneration. See documents.go.
	Document          *DocumentUpload
	DocumentAssetID   string
	DocumentTitle     string
	DocumentIntroText string
	// BoostPost is the existing organization post a FormatBoost create sponsors (#673):
	// urn:li:share:<id> or urn:li:ugcPost:<id>. Refused under any other format. See boost.go.
	BoostPost string
	// boostVideoPost is set by CreateCampaign once verifyBoostPost has read a video post, so the
	// campaign name's Ad Format segment is "Boost Motion" rather than "Boost". Never set by callers.
	boostVideoPost bool
	// JobFunctions replace the default job functions (urn:li:function:8, 13 and 16) in the
	// profile's own jobFunctions clause (#585). Nil means the default. Not read with Targeting,
	// which brings its own. CreateCampaign runs ValidateJobFunctions on it before any request.
	JobFunctions []string
	// DeliveryOptions are the caller's Audience Expansion and Audience Network choices (#667),
	// written only into the body of a campaign this run creates. The zero value sends what every
	// create has always sent: offsiteDeliveryEnabled false and no audienceExpansionEnabled.
	// CreateCampaign runs ValidateDeliveryOptions on it before any request. See delivery_options.go.
	DeliveryOptions DeliveryOptions
	// CreativeSelection is the caller's creative rotation (#963): CreativeSelectionOptimized,
	// CreativeSelectionRoundRobin, or "" for not chosen (nothing sent, LinkedIn's default). Written
	// only into the body of a campaign this run creates. CreateCampaign runs
	// ValidateCreativeSelection on it before any request. See creative_rotation.go.
	CreativeSelection string
	// LeadGen is a lead generation create's form and button label (#664), with Objective
	// ObjectiveLeadGeneration; nil otherwise. Every creative carries it as leadgenCallToAction.
	// CreateCampaign runs ValidateLeadGen on it and reads the form before any POST. See lead_gen.go.
	LeadGen *LeadGen
}

// CampaignResult is the outcome of CreateCampaign. Mirrors
// LinkedInCampaignCreateResult.
type CampaignResult struct {
	Platform          string `json:"platform"`
	CampaignGroupName string `json:"campaignGroupName"`
	CampaignGroupID   string `json:"campaignGroupId"`
	CampaignName      string `json:"campaignName"`
	CampaignID        string `json:"campaignId"`
	// AccountID is the sponsored ad account the campaign was CREATED under. The
	// dispatcher's linkedInCreationAccountID reads it back so a later read/toggle that
	// resolves to a DIFFERENT account is refused rather than silently addressing the
	// stored campaign id under the wrong account. Omitted when empty so a partial result
	// built before the account was known does not persist a misleading "".
	AccountID     string   `json:"accountId,omitempty"`
	CreativeCount int      `json:"creativeCount"`
	LinkedInURL   string   `json:"linkedInUrl"`
	Steps         []string `json:"steps"`
	// Adopted marks a row bound by adoption (LFXV2-2665) rather than created here. LinkedIn
	// records no child ids to be missing — the toggle DISCOVERS creatives — so this flag is
	// what refuses ACTIVATE and the bid lever on such a row. Omitted on created rows.
	Adopted bool `json:"adopted,omitempty"`
	// ImageURNs records, per stored asset id, the urn:li:image this run minted for it through
	// the Images API — including one that then failed to upload or process, so the result names
	// every image this run created. Omitted when no variant named a stored asset.
	ImageURNs map[string]string `json:"imageUrns,omitempty"`
	// VideoURNs records, per stored asset id, the urn:li:video this run minted for it through the
	// Videos API (#586) — including one that then failed to upload or process. Omitted when no
	// variant named a stored video.
	VideoURNs map[string]string `json:"videoUrns,omitempty"`
	// DocumentURNs records, per stored asset id, the urn:li:document this run minted through the
	// Documents API (#665) — including one that then failed to upload or process. Omitted when the
	// create named no document.
	DocumentURNs map[string]string `json:"documentUrns,omitempty"`
	// BidApplied reports that THIS run created the campaign, which carries the bidding
	// (LFXV2-2665). A campaign reused by name keeps its existing bidding, so the dispatcher records
	// the strategy and starting bid only when this is true. Set only on the successful result.
	BidApplied bool `json:"bidApplied,omitempty"`
	// ObjectiveType and OptimizationTarget are the objectiveType and optimizationTargetType this run
	// created the campaign with (#582), set beside BidApplied and omitted otherwise. The result blob
	// is written only by the service, never by a caller's campaign update, so the settings readback
	// takes the recorded objective from here rather than from the caller-replaceable config snapshot.
	ObjectiveType      string `json:"objectiveType,omitempty"`
	OptimizationTarget string `json:"optimizationTarget,omitempty"`
	// TargetCost is the automatic target (#674) this run created the campaign with, as the USD
	// unitCost amount string it sent; set beside BidApplied, omitted when the create named none.
	TargetCost string `json:"targetCost,omitempty"`
	// CostType and CostCap are the costType this run created the campaign with and, for cost cap
	// bidding (#1014), the cap as the USD unitCost amount string it sent; set beside BidApplied, so
	// a manual CPM or cost cap row is told apart by what this service recorded, not the snapshot.
	CostType string `json:"costType,omitempty"`
	CostCap  string `json:"costCap,omitempty"`
	// LocationFacet is the location facet this run created the campaign with when it is not the
	// default (#837): FacetProfileLocations, recorded so the targeting update lever keeps the
	// permanent-only choice from service-owned data. Omitted for FacetLocations (every row created
	// before #837 sent locations) and on a campaign found by name. Set by the dispatcher beside
	// EmployerExclusions, not CreateCampaign.
	LocationFacet string `json:"locationFacet,omitempty"`
	// EmployerExclusions are the configured employer exclusions this create merged into the
	// targeting (#666), recorded so the targeting update lever re-merges the create-time list from
	// service-owned data rather than from the caller-replaceable config snapshot. Non-nil (possibly
	// empty) on every row whose campaign this run created (CampaignCreated) since #666; nil on a
	// campaign found by name (its targeting is not ours to know) and on older rows, which the lever
	// refuses because their list cannot be established. Set by the dispatcher, not CreateCampaign.
	EmployerExclusions *[]string `json:"employerExclusions,omitempty"`
	// CampaignCreated reports that THIS run created the campaign, so its targetingCriteria (and the
	// employer exclusions merged into it) are the ones this run sent (#666). False for a campaign
	// found by name, which keeps whatever targeting it had. Unlike BidApplied it is set on partial
	// results too (every result built after the campaign exists). Not persisted: the dispatcher
	// reads it to decide whether to record EmployerExclusions.
	CampaignCreated bool `json:"-"`
	// CampaignReused reports that the campaign was found by name in the campaign group rather than
	// created by this run (#722): an earlier attempt's or a hand-made campaign, which keeps its own
	// bid, budget and settings. Set wherever CampaignCreated is, and persisted, so the orchestrator
	// reports the job result as reused (platformResult.Reused) instead of created. ReusedCampaign is
	// what LinkedIn reported about that campaign when it was found; nil when this run created it.
	CampaignReused bool            `json:"campaignReused,omitempty"`
	ReusedCampaign *ReusedCampaign `json:"reusedCampaign,omitempty"`
	// ConversionsAssociated and ConversionsFailed split CampaignInput.Conversions (#552) by
	// whether this run's Campaign Conversions PUT succeeded. Omitted when none were requested.
	// A non-empty ConversionsFailed makes the dispatcher report the campaign created_degraded.
	ConversionsAssociated []string `json:"conversionsAssociated,omitempty"`
	ConversionsFailed     []string `json:"conversionsFailed,omitempty"`
	// TargetingNotApplied marks the stop on a campaign found by name while linkedInConfig.targeting
	// is set (#552): the campaign exists, but its criteria were neither checked nor written and no
	// creative was added. The dispatcher records it as a retained partial (pending, campaign id
	// kept), never created_degraded, which the orchestrator would reuse as complete. Set only on
	// that path's partial, which is always returned with an error.
	TargetingNotApplied bool `json:"targetingNotApplied,omitempty"`
	// BoostCreativeUnverified marks a boost that stopped on a creative failing the author check
	// (#673): one a reused campaign already holds (named, never deleted, nothing posted), or one this
	// call posted without the post read (deleted, or named for removal when it could not be). The
	// dispatcher records it as a retained partial (pending, campaign id kept), never
	// created_degraded, so a retry answers "reconciliation required" instead of posting again. Set
	// only on that path's partial, which is always returned with an error.
	BoostCreativeUnverified bool `json:"boostCreativeUnverified,omitempty"`
	// BoostedPostURN is the existing post a boost create's creative sponsors (#673), recorded once
	// that creative exists (created or found on the reused campaign). Empty on every other create.
	BoostedPostURN string `json:"boostedPostUrn,omitempty"`
}

// ---------------------------------------------------------------------------
// HTTP layer
// ---------------------------------------------------------------------------

// linkedInResponse is the decoded JSON body plus the resource ID promoted from
// the x-restli-id header. Mirrors LinkedInResponse.
type linkedInResponse struct {
	ID     flexibleID `json:"id"`
	Name   string     `json:"name"`
	Status string     `json:"status"`
	// Elements separates "the elements field was absent or null" from "elements was
	// present but empty", which is the difference between a body that CANNOT prove
	// absence (a malformed 2xx like `{}`) and one that can contribute to a not-found
	// (`{"elements":[]}`). Getting that wrong would let a `{}` read as "no elements →
	// not found" and permit a DUPLICATE create. See doRequest's search-presence guard.
	//
	// An empty elements array is NECESSARY but no longer SUFFICIENT for a not-found:
	// since LFXV2-3066 the paginated walks also require a present `metadata` block whose
	// token is empty, because an absent envelope cannot prove the walk reached the end.
	//
	// The pointer is not what MAKES the distinction possible — `encoding/json` already
	// draws it for a plain slice, since a present `[]` decodes to a non-nil EMPTY slice
	// while an absent field is left untouched and a present `null` is SET to nil. Those
	// last two are different operations that happen to agree here: this struct is
	// declared fresh per response, so "untouched" is already nil. (Which is also why the
	// pointer adds no re-use guarantee — an absent key leaves the field alone, pointer or
	// not, so a struct decoded into twice keeps the previous value either way. The
	// protection there is declaring the value per response, which every call site does.)
	// It is here so the distinction cannot be dropped by accident: a plain slice invites
	// a future `len(x) == 0` check that silently merges the two cases, whereas a nil
	// pointer has to be dereferenced and the compiler makes that decision explicit.
	Elements *[]responseElement `json:"elements"`
	// Metadata is a POINTER for the same reason Elements is. A search response is an
	// `elements + metadata` envelope, and metadata carries the cursor. Decoded into a
	// VALUE, an absent or null `metadata` yields a zero NextPageToken — indistinguishable
	// from the server saying "no more pages". Every cursor walk in this package then stops
	// early and reports a partial result as a complete one: a false absence, which is the
	// outcome each of those walks has its own guard against reaching by other routes. A nil
	// pointer forces each walk to decide, and the compiler makes that decision explicit.
	Metadata *linkedInMetadata `json:"metadata"`
	// raw is the 2xx body this response was decoded from, for a caller that must also check it
	// with identityjson (the boost creative lookup, #673): encoding/json keeps the last of two
	// repeated keys without an error. Not part of the wire shape.
	raw []byte
}

// linkedInMetadata carries the cursor-pagination block used by the LinkedIn
// search APIs (cursor paging since LinkedIn-Version 202401, unchanged through
// 202611): the response advertises the next page via metadata.nextPageToken,
// which the client echoes back as the `pageToken` request param. An empty
// nextPageToken means the result set is exhausted.
type linkedInMetadata struct {
	NextPageToken string `json:"nextPageToken"`
}

// flexibleID decodes a LinkedIn resource identifier that the API returns as
// EITHER a JSON number (a long, e.g. campaign/campaign-group search results) or
// a JSON string (e.g. a URN like "urn:li:sponsoredCampaign:200"). Both forms are
// normalized to their string representation. Decoding the numeric form into a Go
// string previously failed json.Unmarshal outright, silently breaking search
// once a real numeric id appeared.
type flexibleID string

// UnmarshalJSON accepts a JSON number or a JSON string and yields the string
// form. A JSON null (or absent field) decodes to the empty string.
func (f *flexibleID) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		*f = ""
		return nil
	}
	// Quoted string form: unquote to strip the JSON escaping.
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*f = flexibleID(s)
		return nil
	}
	// Numeric form (a long): keep the exact digits via json.Number so a large id
	// is never distorted by float64 rounding.
	var n json.Number
	if err := json.Unmarshal(trimmed, &n); err != nil {
		return fmt.Errorf("resource id is neither a JSON string nor number: %w", err)
	}
	*f = flexibleID(n.String())
	return nil
}

// String returns the normalized string form of the id.
func (f flexibleID) String() string { return string(f) }

// responseElement mirrors LinkedInResponseElement. LinkedIn returns an
// element's identifier under any of `id`, `$URN`, or `urn` depending on the
// endpoint, so each is decoded into its own field and the read sites fall back
// through ID → DURN → URN. The `id` field is a flexibleID because search
// results return it as a numeric long while other endpoints return a quoted URN.
type responseElement struct {
	Name   string     `json:"name"`
	Status string     `json:"status"`
	ID     flexibleID `json:"id"`
	URN    string     `json:"urn"`
	DURN   string     `json:"$URN"`
	// CampaignGroup is the parent campaign-group URN a campaign belongs to
	// (e.g. "urn:li:sponsoredCampaignGroup:123"). It is only populated for
	// campaign search results and is used to scope the find-existing-campaign
	// lookup to the resolved group, so a same-name campaign under a DIFFERENT
	// (e.g. archived/replaced) group is not treated as a match.
	CampaignGroup string `json:"campaignGroup"`
	// ObjectiveType is a campaign search result's objectiveType, checked by
	// findCampaignByNameInGroup so a same-name campaign with another objective is not reused.
	ObjectiveType string `json:"objectiveType"`
	// OptimizationTargetType is a campaign search result's bidding target, checked by
	// findCampaignByNameInGroup so a manual campaign is not reused for automatic bidding (#582).
	OptimizationTargetType string `json:"optimizationTargetType"`
	// CostType is a campaign search result's costType, checked by findCampaignByNameInGroup so a
	// manual CPC campaign is not reused for a manual CPM create, nor the reverse (#1014).
	CostType string `json:"costType"`
	// Type is also a campaign search result's campaign type (SPONSORED_UPDATES, TEXT_AD),
	// checked by findCampaignByNameInGroup so a same-name campaign of another type is not
	// reused (#586). Currency, Test, ServingStatuses and Reference are only populated for
	// ad-account search results (ListAdAccounts, accounts.go). An ad account carries two
	// independent health axes — its lifecycle `status`, decoded above, and the
	// `servingStatuses` array below — and the picker needs both.
	Type string `json:"type"`
	// Format is a campaign search result's ad format (e.g. SINGLE_VIDEO), checked by
	// findCampaignByNameInGroup so an image campaign is not reused for a video create, nor the
	// reverse (#586).
	Format          string   `json:"format"`
	Currency        string   `json:"currency"`
	Test            bool     `json:"test"`
	ServingStatuses []string `json:"servingStatuses"`
	// Reference is the URN of the entity the account advertises on behalf of —
	// "urn:li:organization:{id}" or "urn:li:person:{id}" — LinkedIn's own record of the
	// account's sponsoring org, independent of whatever org id a connection has stored.
	// It is optional on LinkedIn's side (absent for some legacy/person-sponsored accounts),
	// so its absence here is inconclusive, never treated as "no organization".
	Reference string `json:"reference"`
	// Account, ApproximateMemberCount and Enabled are read by the picker lookups (#552,
	// lookups.go): the ad account an ad segment or conversion rule belongs to, a segment's
	// approximate size, and whether a conversion rule is enabled. Pointers where absence must
	// not read as zero or false.
	Account                string `json:"account"`
	ApproximateMemberCount *int64 `json:"approximateMemberCount"`
	Enabled                *bool  `json:"enabled"`
	// IsTargetable is a buyer group's (#1047): the adTargetingFacet finder marks an entity that
	// cannot be targeted with false. Absent reads as targetable.
	IsTargetable *bool `json:"isTargetable"`
	// State and Owner are a Lead Gen Form's (#664): DRAFT, PUBLISHED or ARCHIVED, and the
	// sponsored account that owns it. See ListLeadForms.
	State string `json:"state"`
	Owner *struct {
		SponsoredAccount string `json:"sponsoredAccount"`
	} `json:"owner"`
	// TotalBudget, DailyBudget and ChangeAuditStamps are a campaign search result's budgets and
	// creation time, read only to describe a campaign reused by name (#722, reusedCampaignFrom).
	TotalBudget       *searchMoney `json:"totalBudget"`
	DailyBudget       *searchMoney `json:"dailyBudget"`
	ChangeAuditStamps *struct {
		Created struct {
			Time int64 `json:"time"`
		} `json:"created"`
	} `json:"changeAuditStamps"`
}

// searchMoney is a money amount as LinkedIn reports it: a decimal string and its currency.
type searchMoney struct {
	Amount       string `json:"amount"`
	CurrencyCode string `json:"currencyCode"`
}

// pathValidRE allow-lists the characters a built request path may contain. `%` is included
// so a percent-encoded segment (e.g. a creative URN key `urn%3Ali%3AsponsoredCreative%3A123`,
// which LinkedIn requires for single-entity URN keys) passes; the encoding itself is produced
// only by encodeURNForPath from validated URN input, never from arbitrary caller strings.
//
// `(`, `)` and `,` are admitted for one Rest.li compound key, the Campaign Conversions record
// `campaignConversions/(campaign:<urn>,conversion:<urn>)` (#552), built only by
// associateConversion from two digit-only ids.
var pathValidRE = regexp.MustCompile(`^[a-zA-Z0-9/_:%?=&.(),-]*$`)

// apiError is a non-2xx HTTP response from the LinkedIn API. It carries the
// status code, method, and path so an error message names exactly which call
// failed and how. Note: findByName does NOT special-case any status (not even
// 404) — every non-2xx search response is propagated, because a 404 does not
// prove a searched resource is absent (see findByName / findMatch).
type apiError struct {
	StatusCode int
	Method     string
	Path       string
	Body       string
	// raw is the COMPLETE response body (bounded by maxResponseBytes), kept only so a
	// caller can parse LinkedIn's structured error envelope — which routinely runs past
	// Body's 400-character cut. Never surfaced, exactly like Body. See bidAmountRefused.
	raw []byte
}

// UpstreamStatus implements domain.UpstreamStatusCarrier: the HTTP status the platform
// answered with, and nothing else from the response — so the async create job can report it
// (issue #208) without any path that could reach the body.
func (e *apiError) UpstreamStatus() int { return e.StatusCode }

func (e *apiError) Error() string {
	// Deliberately DO NOT include e.Body: the upstream response body is untrusted
	// and can reflect request material (e.g. a destination URL's secret query, or a
	// bearer token echoed in a proxy diagnostic). Body is retained on the struct for
	// internal classification but is never surfaced when the error is stringified
	// into Steps / returned to a caller / logged. Report only the method, path, and
	// status. Mirrors the Reddit client's apiError.Error().
	return fmt.Sprintf("LinkedIn API %s %s -> %d", e.Method, e.Path, e.StatusCode)
}

// authorizedAttempt acquires the bearer token and THEN opens the per-attempt
// deadline, returning both the bounded context and its cancel func.
//
// ORDER IS THE POINT, and it is why this exists as a single constructor rather
// than as two statements repeated at each call site. Token acquisition must run
// on the PARENT ctx: every refresh-capable client performs an OAuth exchange on
// its first request (see accessTokenValue), and that exchange is already
// independently bounded by its own requestTimeout on a detached context (see the
// leader goroutine in token.go). Starting the attempt deadline first would make
// the exchange a charge against the request's budget, so an exchange that
// succeeds near the bound would leave the real LinkedIn call little or no time
// and a healthy refreshed credential would still fail. Mirrors the Google Ads
// and Microsoft clients, which both resolve the token from the parent ctx before
// creating their attempt context.
//
// Every path that sends an authenticated LinkedIn request routes through here,
// so a new call site cannot reintroduce the nested-budget defect by construction.
//
// The caller owns cancel() and must invoke it on every exit path. On error the
// returned cancel is a no-op, so an unconditional defer/call stays safe.
func (c *Client) authorizedAttempt(ctx context.Context) (context.Context, context.CancelFunc, string, error) {
	// Fail CLOSED: an unrefreshable credential aborts before any deadline is
	// opened and before the request is sent, rather than degrading into an
	// unauthenticated or knowingly-expired call.
	token, err := c.accessTokenValue(ctx)
	if err != nil {
		return nil, func() {}, "", err
	}

	// Bound EACH attempt with a per-attempt context deadline, NOT just the
	// http.Client.Timeout: WithHTTPClient can inject an *http.Client whose Timeout
	// is 0 or larger than requestTimeout, and callers may pass context.Background(),
	// so without this a call could hang indefinitely — and the past-start buffer
	// (startTimeBuffer) sizing assumes every attempt is capped by requestTimeout.
	// The caller ctx is the parent, so a real caller cancel/deadline still
	// propagates.
	attemptCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	return attemptCtx, cancel, token, nil
}

// transportError wraps a failure of the HTTP round-trip itself (httpClient.Do)
// that happened AFTER the request was plausibly sent (mid-flight timeout,
// unexpected EOF, connection reset), OR a failure to read/decode a 2xx response:
// the server may or may not have processed the request, so the outcome is
// AMBIGUOUS. This is distinct from a pre-send failure (request build, or a
// pre-connect dial error — see isPreSendDialError), where the request never
// reached LinkedIn and a mutation definitely did not happen. Callers use it to
// decide whether a failed create is "may exist" (ambiguous) vs "not created".
// Mirrors the Reddit/Meta clients.
type transportError struct {
	Method string
	Path   string
	Err    error
}

func (e *transportError) Error() string {
	return fmt.Sprintf("linkedin %s %s: %v", e.Method, e.Path, e.Err)
}
func (e *transportError) Unwrap() error { return e.Err }

// isPreSendDialError reports whether a httpClient.Do error clearly happened
// BEFORE any request bytes could have reached LinkedIn (DNS resolution failure,
// connection refused, or no route/network unreachable). Such a failure means the
// request was NOT sent, so it must NOT be treated as an ambiguous "may exist"
// transportError. A failure AFTER a connection is established (mid-flight
// timeout, unexpected EOF) is genuinely ambiguous and IS wrapped as
// transportError. Mirrors the Reddit/Meta clients.
func isPreSendDialError(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH)
}

// isMutatingMethod reports whether an HTTP method mutates server state (POST,
// PUT, PATCH, DELETE). A failure on a non-mutating method (GET/HEAD) created
// nothing, so it can never be an ambiguous create. Used by
// createOutcomeAmbiguous to scope ambiguity to the calls that actually POST.
func isMutatingMethod(m string) bool {
	switch m {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// createOutcomeAmbiguous reports whether a failed MUTATING request MAY have been
// applied by LinkedIn despite the error — i.e. a POST/PUT/PATCH/DELETE plausibly
// reached the server and its outcome is unknowable. It is the single source of
// truth shared by the create paths so they classify identically:
//   - transportError from a mutating method: the round-trip failed AFTER a
//     connection was established (a pre-connect dial error is NOT wrapped as
//     transportError, so it never reaches here), or a 2xx body could not be
//     read/decoded — so the mutation may have been received and committed;
//   - *apiError with a 5xx status from a mutating method: LinkedIn received it and
//     may have committed the mutation before erroring.
//   - *apiError with a 3xx status from a mutating method: redirect following is
//     force-disabled (see noFollow), so a 3xx is surfaced here rather than
//     followed. A 3xx on a POST is NOT a definite rejection — LinkedIn may have
//     committed the create and then returned a redirect — so it is ambiguous just
//     like a 5xx, not a clean failure a blind retry could duplicate.
//   - *apiError with a 429 status from a mutating method: a POST is NOT retried on
//     429 (only GET/HEAD are, see doRequest) precisely because the create endpoints
//     have no idempotency key and the rate-limited attempt may have already been
//     received and committed upstream. Since the retry is suppressed for exactly
//     that "may have succeeded" reason, the outcome is ambiguous — not a clean
//     failure the orchestrator should report as definite (which would invite a
//     retry that duplicates a paid resource).
//   - *credentialsExpiredError carrying a mutating method: a 401 is normally read as
//     "reconnect this connection", and it IS that — but LinkedIn "reserves the right
//     to revoke Refresh Tokens or Access Tokens at any time", so a revocation can
//     take effect between LinkedIn committing a create POST and writing its
//     response. A 401 answering a POST therefore says nothing about whether the
//     write landed, which is the same position a mutating 5xx leaves the caller in.
//     Treating it as a definite failure would release the create claim on a campaign
//     group that may already exist and be billing. The PRE-SEND expiry arms (a
//     known-past access-token expiry, an expired refresh token, a rejected token
//     exchange) leave Method zero, so they stay definite failures here — nothing was
//     sent, so nothing can have landed.
//
// The METHOD gate is essential: a GET search that times out, returns a 5xx/3xx/429,
// or yields an undecodable/oversized 2xx body ran NO POST — nothing was created — so
// it must NOT read as an ambiguous create ("a campaign may exist"). A GET failure
// surfaces to the find-or-create caller as a plain error, which correctly aborts
// the flow before any create rather than reporting a phantom resource. Only a
// mutating-method failure can be an ambiguous create.
//
// A definite non-429 4xx (LinkedIn rejected it), any pre-send failure (request
// build, a pre-connect dial error), or ANY non-mutating-method failure means NOT
// applied → returns false so the caller reports a clean "failed" rather than "may
// exist". The transportError/apiError types both carry the request Method (set at
// every wrap site alongside Path), so the classification needs no extra plumbing.
func createOutcomeAmbiguous(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return isMutatingMethod(te.Method)
	}
	var ae *apiError
	// A mutating 3xx (redirect, not followed), 429 (POST retry suppressed because the
	// attempt may have committed), or 5xx may follow a committed create.
	if errors.As(err, &ae) && isMutatingMethod(ae.Method) {
		return (ae.StatusCode >= 300 && ae.StatusCode < 400) ||
			ae.StatusCode == http.StatusTooManyRequests ||
			ae.StatusCode >= 500
	}
	// A mid-flight token revocation answering a MUTATING request: the create may
	// already have committed upstream (see the godoc). Gated on the method exactly
	// like the apiError arm, so a GET 401 and every pre-send expiry (Method == "")
	// stay definite failures.
	var ce *credentialsExpiredError
	if errors.As(err, &ce) {
		return isMutatingMethod(ce.Method)
	}
	return false
}

// isInReviewPauseRejection reports whether err is the specific HTTP 400 LinkedIn returns when
// PAUSE is applied to an in-review creative — the ONLY 400 the PAUSE cascade tolerates. Per the
// v202xx creatives contract "You can't pause an ad creative in review. This endpoint returns a
// 400 error if you attempt to change the status of an in-review ad creative to paused", but the
// error table publishes NO dedicated serviceErrorCode for it (unlike CANNOT_UPDATE_CANCELED_-
// CREATIVE etc.), so it cannot be matched by code. We therefore classify on the response body's
// review signal: a genuine in-review rejection names the review state, whereas a STRUCTURAL 400
// (INVALID_URN_TYPE, EMPTY_FIELD, IMMUTABLE_FIELD, a malformed patch) does not. Matching this
// narrowly means a systematic request bug 400s HARD on the FIRST creative instead of being
// silently skipped — addressing the "all-400 masks a request defect" gap. The body is read for
// internal classification only and is NEVER surfaced (apiError.Error omits it), preserving the
// no-untrusted-body-in-errors contract.
func isInReviewPauseRejection(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadRequest {
		return false
	}
	b := strings.ToLower(ae.Body)
	// Match EXPLICIT review-state markers, never a bare "review" substring: an unrelated
	// structural 400 ("review the submitted fields") or an innocent token ("preview") would
	// otherwise be misread as an in-review rejection and silently skipped, letting the service
	// persist a "paused" the creative never applied. Covers the documented review-state enums
	// (UNDER_REVIEW / NEEDS_REVIEW / PENDING_REVIEW, in either underscore or spaced form), the
	// human "in review" phrasing, and the "not been reviewed" serving-hold wording.
	for _, marker := range []string{
		"under_review", "under review",
		"needs_review", "needs review",
		"pending_review", "pending review",
		"in_review", "in review",
		"not been reviewed", "awaiting review",
	} {
		if strings.Contains(b, marker) {
			return true
		}
	}
	return false
}

// ErrCampaignNotServable marks an ACTIVATE refused BEFORE any mutating call because the
// campaign cannot serve (e.g. it has zero creatives). It is a local/state condition, not a
// platform failure — the caller (dispatcher) maps it to a client 409, not a 503. Exposed as a
// sentinel so the dispatcher can classify it across the package boundary via IsNotServable.
var ErrCampaignNotServable = errors.New("campaign cannot be made servable")

// IsNotServable reports whether err is (or wraps) ErrCampaignNotServable — an activate refused
// up front because the campaign has nothing to serve.
func IsNotServable(err error) bool { return errors.Is(err, ErrCampaignNotServable) }

// IsOutcomeUnconfirmed reports whether a mutating-request error (e.g. from
// UpdateCampaignStatus) leaves the outcome UNKNOWABLE — the request may have been applied by
// LinkedIn even though it errored (a transport failure, a mutating 3xx/429/5xx). A definite
// 4xx or a pre-send failure returns false. It also honors any error reporting Unconfirmed()
// bool — a partialCascadeError (campaign applied, a creative then failed) is partially applied
// and must be treated as unconfirmed even if its underlying error is a definite 4xx. Exposes
// the same classifier the create paths use so a toggle caller can distinguish "may already
// reflect the change" from "definitely not applied". Mirrors reddit/meta.IsOutcomeUnconfirmed.
func IsOutcomeUnconfirmed(err error) bool {
	var u interface{ Unconfirmed() bool }
	if errors.As(err, &u) && u.Unconfirmed() {
		return true
	}
	return createOutcomeAmbiguous(err)
}

// Campaign run states for UpdateCampaignStatus (LinkedIn's Campaign.status enum values).
const (
	StatusActive = "ACTIVE"
	StatusPaused = "PAUSED"
)

// validateToggleInput runs the shared status-toggle preflight — a missing/whitespace access
// token (doRequest does not validate it and CreateCampaign's preflight is bypassed here), an
// empty/non-numeric campaign id (so it can't alter the request path), and an unsupported
// status — returning the trimmed campaign id. It is a pure, no-HTTP check so a bad input fails
// cleanly BEFORE any creative discovery or mutation, regardless of cascade ordering.
func (c *Client) validateToggleInput(campaignID, status string) (string, error) {
	// Reject an empty OR surrounding-whitespace access token, matching CreateCampaign's preflight
	// — a padded " token " would otherwise be sent verbatim as `Authorization: Bearer  token `.
	// (Unreachable in practice: the token comes from the create path, which already rejects
	// padding; this keeps the two preflights consistent rather than implying a stricter check.)
	if err := c.validateCredentialShape(); err != nil {
		return "", err
	}
	campaignID = strings.TrimSpace(campaignID)
	if campaignID == "" {
		return "", fmt.Errorf("linkedin: campaign id is required")
	}
	if !accountIDRE.MatchString(campaignID) {
		return "", fmt.Errorf("linkedin: invalid campaign id %q: must be numeric", campaignID)
	}
	if status != StatusActive && status != StatusPaused {
		return "", fmt.Errorf("linkedin: status must be %q or %q, got %q", StatusActive, StatusPaused, status)
	}
	return campaignID, nil
}

// UpdateCampaignStatus sets an existing campaign's status to ACTIVE or PAUSED via LinkedIn's
// RestLi PARTIAL_UPDATE: POST /adAccounts/{acct}/adCampaigns/{id} with header
// X-Restli-Method: PARTIAL_UPDATE and body {"patch":{"$set":{"status": ...}}}. The account id
// is resolved+validated from the runtime config; campaignID is validated numeric (via
// validateToggleInput) so it can't alter the request path. This toggles the CAMPAIGN alone —
// UpdateCampaignAndCreativesStatus is the full cascade used by the dispatcher.
func (c *Client) UpdateCampaignStatus(ctx context.Context, campaignID, status string) error {
	campaignID, err := c.validateToggleInput(campaignID, status)
	if err != nil {
		return err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return fmt.Errorf("linkedin: %w", err)
	}
	path := fmt.Sprintf("adAccounts/%s/adCampaigns/%s", accountID, campaignID)
	body := map[string]any{"patch": map[string]any{"$set": map[string]any{"status": status}}}
	headers := map[string]string{"X-Restli-Method": "PARTIAL_UPDATE"}
	// A PARTIAL_UPDATE returns no useful body; pass noResponseBody so a 2xx with an
	// unreadable body is a success, not a false-unconfirmed transportError.
	if _, err := c.doRequest(ctx, http.MethodPost, path, body, nil, headers, true); err != nil {
		return fmt.Errorf("linkedin: update campaign %s status to %s: %w", campaignID, status, err)
	}
	return nil
}

// UpdateCampaignAndCreativesStatus sets the campaign status AND cascades the equivalent
// intendedStatus to every creative under the campaign — the platform side of the status
// toggle. CreateCampaign leaves creatives DRAFT (and the campaign PAUSED), so activating only
// the campaign would not serve: a DRAFT creative is "development incomplete" and never serves,
// and per LinkedIn a creative's EFFECTIVE status is the stricter of its own intendedStatus and
// the parent campaign status. So a full ACTIVATE must lift each creative DRAFT→ACTIVE too.
//
// Ordering is status-dependent so a PARTIAL cascade never leaves paid delivery running
// unattended — LinkedIn makes the CAMPAIGN status the effective gate over its creatives:
//   - ACTIVATE: lift the CREATIVES first (they can't serve yet — the campaign is still
//     PAUSED and gates them), THEN flip the campaign to ACTIVE last. If a creative update
//     fails, the campaign is still paused, so NOTHING is serving — abort safely. (Doing the
//     campaign first would let already-activated creatives serve while a later creative
//     failure returns unconfirmed — paid delivery running with the DB unchanged.)
//   - PAUSE: flip the CAMPAIGN first (delivery stops immediately at the gate), THEN pause the
//     creatives. A creative that is in review can't be paused (LinkedIn 400) — tolerated,
//     since the campaign gate already stopped it.
//
// Creatives are DISCOVERED via the creatives FINDER (LinkedIn persists only a creative COUNT,
// not ids). Any non-tolerated failure after a first successful mutation is a
// partialCascadeError (Unconfirmed) so the caller verifies rather than reporting "not
// modified"; a retry re-runs the idempotent cascade.
func (c *Client) UpdateCampaignAndCreativesStatus(ctx context.Context, campaignID, status string) error {
	// Validate inputs FIRST, before any HTTP work (discovery or mutation), regardless of the
	// cascade ordering below — a bad campaign id / status / token fails cleanly, not after a
	// round of creative discovery.
	campaignID, err := c.validateToggleInput(campaignID, status)
	if err != nil {
		return err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return fmt.Errorf("linkedin: %w", err)
	}
	if status == StatusActive {
		// Creatives first (still gated by the paused campaign), campaign last. NOTHING has
		// mutated yet, so a discovery/creative failure here is a CLEAN failure (mutatedBefore
		// = false) — not "unconfirmed", which would wrongly tell the caller a change may have
		// applied when none did.
		if err := c.updateCreativesStatus(ctx, accountID, campaignID, status, false); err != nil {
			return err
		}
		if err := c.UpdateCampaignStatus(ctx, campaignID, status); err != nil {
			// Creatives were already lifted (but still gated by the paused campaign, so not
			// serving) — the tree is partially applied, so this is Unconfirmed.
			return &partialCascadeError{stage: "campaign activate", err: err}
		}
		return nil
	}
	// PAUSE: campaign gate first (stops delivery now), then creatives — the campaign HAS
	// mutated before creative discovery, so a later failure is Unconfirmed (mutatedBefore = true).
	if err := c.UpdateCampaignStatus(ctx, campaignID, status); err != nil {
		return err
	}
	return c.updateCreativesStatus(ctx, accountID, campaignID, status, true)
}

// updateCreativesStatus discovers the campaign's creatives and PARTIAL_UPDATEs each one's
// intendedStatus to match the run status. mutatedBefore says whether an upstream change has
// ALREADY committed (the PAUSE path flips the campaign first): when true, a discovery or
// creative failure is a partialCascadeError (Unconfirmed — the tree is partially applied);
// when false (the ACTIVATE path, creatives-first, nothing mutated yet), the DISCOVERY failure
// is returned as-is (a clean, definite failure). Once ANY creative has been updated, a
// subsequent failure is always Unconfirmed. On a PAUSE, the specific 400 LinkedIn returns for
// an in-review creative (which cannot be paused) is tolerated — the campaign gate stops it.
func (c *Client) updateCreativesStatus(ctx context.Context, accountID, campaignID, status string, mutatedBefore bool) error {
	creativeURNs, err := c.listCreativeURNs(ctx, accountID, campaignID)
	if err != nil {
		if mutatedBefore {
			return &partialCascadeError{stage: "creative discovery", err: err}
		}
		return fmt.Errorf("linkedin: creative discovery for campaign %s: %w", campaignID, err)
	}
	// On ACTIVATE (mutatedBefore==false → the campaign hasn't been flipped yet), a campaign
	// with ZERO creatives can never serve — refuse before the campaign flip rather than report
	// success for a campaign that cannot deliver (mirrors the Meta zero-ads guard). PAUSE with
	// zero creatives is fine (nothing to pause; the campaign gate stops delivery anyway).
	if !mutatedBefore && status == StatusActive && len(creativeURNs) == 0 {
		return fmt.Errorf("%w: linkedin campaign %s has no creatives", ErrCampaignNotServable, campaignID)
	}
	return c.applyCreativesStatus(ctx, accountID, creativeURNs, status, mutatedBefore)
}

// applyCreativesStatus PARTIAL_UPDATEs each of creativeURNs' intendedStatus to match the run
// status, with updateCreativesStatus's failure classification (mutatedBefore, the in-review
// tolerance on a PAUSE and the all-skipped guard). ActivateCampaignAndCreativesHolding (cs#982)
// calls it with the creatives that are not held.
func (c *Client) applyCreativesStatus(ctx context.Context, accountID string, creativeURNs []string, status string, mutatedBefore bool) error {
	creativeStatus := creativeIntendedStatus(status)
	mutated := mutatedBefore
	// Track how many creatives were tolerated as an in-review 400 skip vs actually paused. LinkedIn
	// uses 400 for MANY errors (malformed patch, bad URN, wrong field), not only the documented
	// in-review-creative case, so only the 400 whose body carries a REVIEW signal is tolerated
	// (isInReviewPauseRejection) — a STRUCTURAL 400 (bad URN, empty field, malformed patch) is a
	// hard failure on the FIRST creative, so a systematic request bug surfaces immediately instead
	// of being silently skipped. The COUNT guard below is a secondary net: even if every creative
	// legitimately reports in-review, an all-skipped/none-updated PAUSE is still suspicious enough
	// to fail closed (partialCascadeError → the caller verifies) rather than claim a clean pause.
	skipped400 := 0
	for _, urn := range creativeURNs {
		path := fmt.Sprintf("adAccounts/%s/creatives/%s", accountID, encodeURNForPath(urn))
		body := map[string]any{"patch": map[string]any{"$set": map[string]any{"intendedStatus": creativeStatus}}}
		headers := map[string]string{"X-Restli-Method": "PARTIAL_UPDATE"}
		if _, uerr := c.doRequest(ctx, http.MethodPost, path, body, nil, headers, true); uerr != nil {
			if creativeStatus == StatusPaused && isInReviewPauseRejection(uerr) {
				skipped400++
				continue // in-review creative can't be paused; the campaign gate already stopped it
			}
			// If an upstream change may already have landed (mutatedBefore, an earlier
			// successful creative, or an AMBIGUOUS outcome here) the result is Unconfirmed.
			// Otherwise — the activate path, before the campaign flip, with a DEFINITE (4xx)
			// rejection — nothing is serving yet, so it is a clean, definite failure.
			if mutated || createOutcomeAmbiguous(uerr) {
				return &partialCascadeError{stage: "creative", err: uerr}
			}
			return fmt.Errorf("linkedin: creative update failed: %w", uerr)
		}
		mutated = true
	}
	// Every discovered creative 400-skipped and none was updated: the campaign is already paused
	// (the gate stops delivery), but a systematic 400 across ALL creatives is far more likely a
	// request/code defect than every creative genuinely being in review. Fail closed so the
	// caller verifies rather than persisting a "paused" the creatives never actually reflected.
	if creativeStatus == StatusPaused && len(creativeURNs) > 0 && skipped400 == len(creativeURNs) {
		return &partialCascadeError{stage: "creative", err: fmt.Errorf("all %d creative pause updates were rejected with 400; the creatives may not be paused (verify)", len(creativeURNs))}
	}
	return nil
}

// creativeIntendedStatus maps a campaign run status to the creative intendedStatus value.
// ACTIVE lifts a DRAFT creative so it can serve; PAUSED holds it.
func creativeIntendedStatus(campaignStatus string) string {
	if campaignStatus == StatusActive {
		return StatusActive
	}
	return StatusPaused
}

// maxCreativesPageSize is the LinkedIn Creatives finder's maximum (and default) pageSize.
// The docs cap it at 100 ("The max allowed pageSize is 100"), and a campaign holds at most
// 100 creatives, so 100 fetches every creative in a single page in the common case while a
// larger value would be rejected with a 4xx.
const maxCreativesPageSize = 100

// listCreativeURNs discovers the creative URNs under a campaign via the creatives FINDER
// (GET /adAccounts/{acct}/creatives?q=criteria&campaigns=List(urn:li:sponsoredCampaign:{id})
// with X-RestLi-Method: FINDER). It follows cursor pagination (bounded by maxListPages) and
// returns each element's id (a sponsoredCreative URN). The campaign id is Rest.li-encoded
// inside the List(...) so it can't break out of the literal.
func (c *Client) listCreativeURNs(ctx context.Context, accountID, campaignID string) ([]string, error) {
	return c.queryCreativeURNs(ctx, accountID, campaignID, "", false)
}

// listBoostCreativeURNs is listCreativeURNs for a boost's check of a reused campaign (#673): every
// page must pass identityjson, since a page hiding a creative would leave it unchecked beside the
// new one. The status cascades keep listCreativeURNs: a creative a page hid there stays DRAFT and
// never serves, the fail-safe direction, and the cascades have no boost-specific trust to uphold.
func (c *Client) listBoostCreativeURNs(ctx context.Context, accountID, campaignID string) ([]string, error) {
	return c.queryCreativeURNs(ctx, accountID, campaignID, "", true)
}

// findCreativeURNs is listCreativeURNs narrowed to the creatives whose content.reference is the
// post URN contentRef (the finder's contentReferences filter, #673), with every page held to
// identityjson. contentRef is trusted to be a validated share/ugcPost URN; it is Rest.li-encoded
// like the campaign.
func (c *Client) findCreativeURNs(ctx context.Context, accountID, campaignID, contentRef string) ([]string, error) {
	return c.queryCreativeURNs(ctx, accountID, campaignID, contentRef, true)
}

// queryCreativeURNs runs the creatives finder for campaignID, narrowed to contentRef when it is
// not empty. strict holds every page to identityjson.
func (c *Client) queryCreativeURNs(ctx context.Context, accountID, campaignID, contentRef string, strict bool) ([]string, error) {
	nestedPath := fmt.Sprintf("adAccounts/%s/creatives", accountID)
	campaignURN := "urn:li:sponsoredCampaign:" + campaignID
	var urns []string
	pageToken := ""
	seen := make(map[string]struct{})
	for page := 0; page < maxListPages; page++ {
		params := map[string]string{
			"q":         "criteria",
			"campaigns": "List(" + restliEncode(campaignURN) + ")",
			// The Creatives finder caps pageSize at 100 (LinkedIn docs: "The max allowed
			// pageSize is 100", and a campaign holds at most 100 creatives). Sending a
			// larger value (e.g. 1000) makes discovery fail with a 4xx, which would abort
			// BOTH status cascades. We request the max (100) and follow pageToken.
			"pageSize": strconv.Itoa(maxCreativesPageSize),
		}
		if contentRef != "" {
			params["contentReferences"] = "List(" + restliEncode(contentRef) + ")"
		}
		if pageToken != "" {
			params["pageToken"] = pageToken
		}
		headers := map[string]string{"X-Restli-Method": "FINDER"}
		resp, err := c.doRequest(ctx, http.MethodGet, nestedPath, nil, params, headers)
		if err != nil {
			return nil, fmt.Errorf("find creatives for campaign %s: %w", campaignID, err)
		}
		// A boost (#673) acts on what these pages say: its lookup answers "no creative for this
		// post" with a creative POST, and its reused-campaign check passes the creatives listed. So
		// a page it reads must be one identityjson trusts, as the post GET is: a repeated key or
		// malformed UTF-8 could otherwise decode to an empty or different element list. A refused
		// page is a failed lookup, never an absence.
		if strict {
			if err := identityjson.Check(resp.raw); err != nil {
				return nil, fmt.Errorf("find creatives for campaign %s: the response could not be trusted: %w", campaignID, err)
			}
		}
		if resp.Elements != nil {
			for _, el := range *resp.Elements {
				urn := creativeURN(el)
				if urn == "" {
					// The finder returned a creative element but we can't extract a usable
					// sponsoredCreative URN from it. Silently skipping would let the cascade
					// report success and persist ACTIVE while this creative stays DRAFT — the
					// same fail-open trap the fail-not-truncate guards close. Fail instead.
					return nil, fmt.Errorf("creative discovery for campaign %s returned an element with no usable id", campaignID)
				}
				urns = append(urns, urn)
			}
		}
		// An ABSENT metadata block is not an exhausted cursor. The value-typed field made
		// the two indistinguishable — a response carrying elements with no cursor envelope
		// decoded to an empty NextPageToken, so a truncated enumeration reported itself as
		// a complete one. That is the same false absence the id guard above rejects,
		// arriving through the pagination door.
		//
		// The cost here is a partial creative list reported as complete: the cascade then
		// reports success and the service persists ACTIVE while the undiscovered creatives
		// stay DRAFT and never serve. Fail instead, exactly as the repeated-cursor arm
		// below already does for the same reason.
		if resp.Metadata == nil {
			return nil, fmt.Errorf("creative discovery for campaign %s returned a response with no metadata; cannot confirm every creative was enumerated", campaignID)
		}
		next := resp.Metadata.NextPageToken
		if next == "" {
			return urns, nil // fully enumerated
		}
		if _, dup := seen[next]; dup {
			// A stuck cursor means discovery is INCOMPLETE — returning the partial set as
			// success would let the cascade report success and the service persist ACTIVE
			// while undiscovered creatives stay DRAFT (not serving). Fail instead.
			return nil, fmt.Errorf("creative discovery for campaign %s did not terminate (repeated page cursor)", campaignID)
		}
		seen[next] = struct{}{}
		pageToken = next
	}
	// Reached the page cap with a non-empty cursor still pending: discovery is INCOMPLETE, so
	// fail rather than silently truncate (which would leave undiscovered creatives DRAFT while
	// the service records the campaign ACTIVE).
	return nil, fmt.Errorf("creative discovery for campaign %s exceeded %d pages; too many creatives to enumerate", campaignID, maxListPages)
}

// encodeURNForPath percent-encodes a LinkedIn URN for use as a single-entity path key. The
// Marketing API expects the URN's reserved characters encoded in the path
// (urn:li:sponsoredCreative:123 → urn%3Ali%3AsponsoredCreative%3A123); url.PathEscape does
// NOT escape ':' in a path segment, so the colons are encoded explicitly. Only ':' needs
// encoding for a well-formed sponsoredCreative URN (letters/digits are path-safe); the input
// is a URN produced by creativeURN (already prefix-validated), not an arbitrary string.
func encodeURNForPath(urn string) string {
	return strings.ReplaceAll(urn, ":", "%3A")
}

// creativeURN returns a CANONICAL sponsoredCreative URN for a finder element. The FINDER can
// return the id in EITHER form — a full URN string ("urn:li:sponsoredCreative:123") or a bare
// numeric long ("123") via flexibleID. In BOTH cases the numeric trailing id is extracted and
// validated (digits only) and the URN is rebuilt from it, so a malformed value (a suffix
// containing '?', '/', percent-encoding, or path traversal) is REJECTED rather than flowing
// into encodeURNForPath (which escapes only colons) and, via the broadened path allow-list,
// altering the request URL. Returns "" if no usable numeric id can be extracted.
func creativeURN(el responseElement) string {
	for _, cand := range []string{el.URN, el.DURN, el.ID.String()} {
		if urn := canonicalCreativeURN(cand); urn != "" {
			return urn
		}
	}
	return ""
}

// canonicalCreativeURN is creativeURN for one value: a sponsoredCreative URN or a bare numeric id,
// rebuilt as "urn:li:sponsoredCreative:<digits>", or "" when it is neither. Only a pure positive
// integer is accepted as the trailing id, so a path-altering or malformed suffix ('?', '/',
// percent-encoding) is rejected rather than reaching encodeURNForPath.
func canonicalCreativeURN(value string) string {
	const prefix = "urn:li:sponsoredCreative:"
	id := strings.TrimPrefix(strings.TrimSpace(value), prefix)
	if !creativeNumericIDRE.MatchString(id) {
		return ""
	}
	return prefix + id
}

// creativeNumericIDRE matches a bare numeric creative id (the flexibleID numeric form) so it
// can be reconstructed into a sponsoredCreative URN. A positive integer only — no sign,
// decimal, or exponent — so a malformed id can't produce a bogus URN.
var creativeNumericIDRE = regexp.MustCompile(`^[0-9]+$`)

// partialCascadeError marks a status cascade that is PARTIALLY applied. Because the cascade
// ordering is status-dependent — on PAUSE the campaign is updated first, on ACTIVATE the
// creatives are updated first and the campaign last — it deliberately does NOT assert WHICH node
// changed: it can wrap a creative failure after the campaign was updated (pause) OR a campaign
// failure after creatives were lifted (activate). Its Unconfirmed() reports true so
// IsOutcomeUnconfirmed treats it as "may be applied — verify before retrying" rather than
// "not modified"; a retry re-runs the idempotent cascade. Mirrors the reddit/meta clients.
type partialCascadeError struct {
	stage string
	err   error
}

func (e *partialCascadeError) Error() string {
	// Deliberately does NOT assert WHICH entity changed: with the status-dependent ordering a
	// partial cascade can occur before OR after the campaign flip (e.g. a creative failure on
	// the activate path happens before the campaign is touched). It states only that the
	// status change is partially applied / unconfirmed, which is what a reconciler needs.
	return "linkedin: status change partially applied (" + e.stage + " step failed; verify before retrying): " + e.err.Error()
}
func (e *partialCascadeError) Unwrap() error     { return e.err }
func (e *partialCascadeError) Unconfirmed() bool { return true }

// doRequest performs one API call. It honors ctx, sets the OAuth2 bearer and
// LinkedIn headers, applies the client timeout, and promotes x-restli-id into
// the returned ID. Mirrors linkedInRequest().
// doRequest performs one Marketing API call. When the caller ignores the response
// (noResponseBody, used by status updates that decode nothing), a 2xx whose body is
// unreadable/oversized/undecodable is treated as SUCCESS — there is nothing to parse, so an
// unreadable body must NOT downgrade a server-confirmed mutation to an ambiguous
// transportError (which would report the toggle unconfirmed and leave the DB stale). For a
// caller that needs the body (the default), those cases stay ambiguous as before.
func (c *Client) doRequest(ctx context.Context, method, path string, body map[string]any, params, headers map[string]string, noResponseBody ...bool) (*linkedInResponse, error) {
	skipBody := len(noResponseBody) > 0 && noResponseBody[0]
	sanitized := strings.TrimPrefix(path, "/")
	if !pathValidRE.MatchString(sanitized) || strings.Contains(sanitized, "..") {
		return nil, fmt.Errorf("invalid LinkedIn API path: %q", sanitized)
	}

	u, err := url.Parse(c.baseURL + "/" + sanitized)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	if len(params) > 0 {
		u.RawQuery = buildRawQuery(params)
	}

	var encoded []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}
		encoded = b
	}

	// LinkedIn answers 414 to a query string over 4 KB, and a finder with long targeting (the
	// audience forecast's 100 geos plus a facet list, #985) can exceed it. Such a GET is sent as
	// LinkedIn's documented query tunnel: a POST carrying `X-HTTP-Method-Override: GET`, the form
	// content type and the unchanged query string as its body. It stays a GET for every other
	// purpose (retries, errors), since LinkedIn serves it as one.
	wireMethod := method
	tunneled := method == http.MethodGet && body == nil && len(u.RawQuery) > maxQueryStringBytes
	if tunneled {
		encoded = []byte(u.RawQuery)
		u.RawQuery = ""
		wireMethod = http.MethodPost
	}

	// A 429 is retried up to retryMax times with a bounded backoff (honoring
	// Retry-After when present), since CreateCampaign drives several sequential
	// Marketing API calls (campaign group, campaign, dark post, creative) that
	// can trip a per-account rate limit mid-flow.
	//
	// SAFE/idempotent methods (GET, HEAD) are retried on a 429. So are PARTIAL_UPDATE
	// requests — LinkedIn tunnels them over POST with an `X-Restli-Method: PARTIAL_UPDATE`
	// header, but a `$set` of a field (e.g. intendedStatus) is a SET-STATE operation:
	// re-applying it yields the same result, so a 429-retry cannot create a duplicate or
	// otherwise diverge. This matters for the status cascade, which issues up to 100
	// sequential per-creative PARTIAL_UPDATEs; without retry a single normal rate-limit 429
	// would abort the whole toggle as unconfirmed. Plain create POSTs (campaign-group,
	// campaign, post, creative — no PARTIAL_UPDATE header) stay NON-idempotent: those
	// endpoints carry no idempotency key, so a 429 whose first attempt may already have
	// committed upstream must NOT be re-sent (it would create a DUPLICATE resource).
	//
	// A caller that must SEND ONCE (the bid write, withSendOnce) opts out: a 429 then comes
	// back as itself, which createOutcomeAmbiguous classifies UNCONFIRMED, rather than a
	// retry's definite answer standing in for the first attempt's unknown one.
	// A PUT is idempotent by definition: the one PUT sent through here is the Campaign
	// Conversions association (#552), which writes the same record on its compound key however
	// often it is repeated, so its 429 is retried like a GET's.
	idempotent := (method == http.MethodGet || method == http.MethodHead || method == http.MethodPut ||
		strings.EqualFold(headers["X-Restli-Method"], "PARTIAL_UPDATE")) && !sendOnce(ctx)
	for attempt := 0; attempt <= retryMax; attempt++ {
		var reqBody *bytes.Reader
		if encoded != nil {
			reqBody = bytes.NewReader(encoded)
		} else {
			reqBody = bytes.NewReader(nil)
		}

		// Resolve the bearer token per attempt so a long 429 backoff cannot send a
		// just-expired token on the resumed attempt, then open the per-attempt
		// deadline. authorizedAttempt owns that ORDER: the token exchange runs on the
		// parent ctx under its own independent bound, so it cannot eat this request's
		// budget. cancel() is invoked on every exit path (return AND the 429 continue)
		// to avoid leaking the timer.
		attemptCtx, cancel, token, err := c.authorizedAttempt(ctx)
		if err != nil {
			cancel()
			return nil, err
		}

		req, err := http.NewRequestWithContext(attemptCtx, wireMethod, u.String(), reqBody)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("new request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("LinkedIn-Version", c.apiVersion)
		req.Header.Set("X-RestLi-Protocol-Version", "2.0.0")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tunneled {
			req.Header.Set("X-HTTP-Method-Override", http.MethodGet)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		// Optional per-call headers (e.g. X-Restli-Method: PARTIAL_UPDATE for a campaign
		// status update). Set AFTER the defaults so a caller can override if ever needed.
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			cancel()
			// A Do error that clearly happened BEFORE the request could be sent (DNS
			// failure, connection refused, no route) means NOT sent — return it plain
			// so callers treat a create as "not applied". A failure after a connection
			// was established (mid-flight timeout, EOF) is genuinely ambiguous: wrap it
			// as transportError so callers treat a create as "may exist". Mirrors the
			// Reddit/Meta clients.
			if isPreSendDialError(err) {
				return nil, fmt.Errorf("linkedin %s %s: %w", method, path, err)
			}
			return nil, &transportError{Method: method, Path: path, Err: err}
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt < retryMax && idempotent {
			wait := c.parseRetryAfter(resp)
			// Drain (bounded) before closing so net/http can reuse the connection
			// for the retry instead of opening a fresh one while already rate-limited.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
			_ = resp.Body.Close()
			cancel() // release the per-attempt deadline before backing off / retrying
			if wait <= 0 {
				wait = c.retryBaseDelay * time.Duration(1<<uint(attempt))
			}
			if wait > maxRetryWait {
				wait = maxRetryWait
			}
			if err := sleepCtx(ctx, wait); err != nil {
				// The 429 arrived AFTER the request was sent. For a MUTATING retryable request
				// (PARTIAL_UPDATE, tunneled over POST), that request may have COMMITTED upstream
				// before the 429, so a context cancellation during the backoff must NOT surface as
				// a plain (clean/cancel) error — it is AMBIGUOUS. Wrap it as a transportError so the
				// caller treats the mutation as "may be applied" (Unconfirmed). A non-mutating
				// GET/HEAD retryable request commits nothing, so its plain context error is correct.
				if isMutatingMethod(method) {
					return nil, &transportError{Method: method, Path: path, Err: err}
				}
				return nil, err
			}
			continue
		}

		// Bound the response body read so an unexpectedly large response can't
		// exhaust memory. Read ONE byte past the cap so a body of exactly
		// maxResponseBytes can be distinguished from a larger one truncated at the
		// limit: io.LimitReader returns EOF (not an error) at the limit, so a plain
		// LimitReader(cap) would silently accept a truncated body (or valid JSON plus
		// excess data) as a complete response. Reject when the read EXCEEDS the cap.
		// Mirrors the Meta/Reddit clients' maxResponseBody+1 boundary.
		buf := new(bytes.Buffer)
		if _, err := buf.ReadFrom(io.LimitReader(resp.Body, maxResponseBytes+1)); err != nil {
			_ = resp.Body.Close()
			cancel()
			// A read failure on a 2xx is AMBIGUOUS: LinkedIn may have committed the
			// mutation but we couldn't read the result — wrap it so a create is treated
			// as "may exist". A read failure on a NON-2xx is not a definite abort either:
			// on a 5xx from a mutating POST, LinkedIn may still have committed the create
			// before erroring, so the outcome is ambiguous too. Carry the StatusCode+Method
			// via *apiError so createOutcomeAmbiguous classifies a POST 5xx as ambiguous
			// (UNCONFIRMED) while a GET or a definite 4xx read-failure stays non-ambiguous
			// (a plain failure), instead of dropping the status/method into a plain error
			// that would always read as a safe non-create. Mirrors the Reddit/Meta clients.
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if skipBody {
					return nil, nil // 2xx success; caller decodes no body
				}
				return nil, &transportError{Method: method, Path: path, Err: fmt.Errorf("read response body: %w", err)}
			}
			// A 401 is classified BEFORE the generic apiError, exactly as the readable-body
			// arm below does. An unreadable body does not make the 401 any less a 401: the
			// status alone carries both facts (reconnect this connection; on a mutating
			// method the outcome is unknowable), and isTokenExpiryResponse treats an
			// unparseable body as an expiry anyway. Routing it here keeps the cache
			// invalidation and the ambiguity classification identical on both arms.
			if ce := c.expiredCredentialsError(resp.StatusCode, "", method); ce != nil {
				return nil, ce
			}
			return nil, &apiError{StatusCode: resp.StatusCode, Method: method, Path: path, Body: fmt.Sprintf("read response body: %v", err)}
		}
		if int64(buf.Len()) > maxResponseBytes {
			_ = resp.Body.Close()
			cancel()
			// An oversized 2xx body is AMBIGUOUS just like a read/decode failure: the
			// mutation may already be committed but we can't read the confirmation
			// (id/elements). Wrap it as transportError so a mutating request is treated
			// as "may exist" (createOutcomeAmbiguous → UNCONFIRMED) rather than a clean
			// failure a blind retry would duplicate. The Method is carried so FIX 1's
			// method gate still classifies a GET overflow as NOT-a-create. An oversized
			// NON-2xx body is ALSO not a definite non-create: an oversized 5xx to a
			// mutating POST may follow a committed create, so carry StatusCode+Method via
			// *apiError so createOutcomeAmbiguous classifies a POST 5xx as ambiguous while
			// a GET / definite 4xx stays a plain failure — rather than discarding the
			// status into a plain error. Mirrors the Reddit/Meta clients.
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if skipBody {
					return nil, nil // 2xx success; caller decodes no body
				}
				return nil, &transportError{Method: method, Path: path, Err: fmt.Errorf("response exceeds %d bytes", maxResponseBytes)}
			}
			// Same reasoning as the read-failure arm above: an oversized body does not
			// un-401 a 401. Classify it here so the cached token is invalidated and a
			// mutating request stays outcome-ambiguous.
			if ce := c.expiredCredentialsError(resp.StatusCode, "", method); ce != nil {
				return nil, ce
			}
			return nil, &apiError{StatusCode: resp.StatusCode, Method: method, Path: path, Body: fmt.Sprintf("response exceeds %d bytes", maxResponseBytes)}
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			text := buf.String()
			if len(text) > 400 {
				text = text[:400]
			}
			_ = resp.Body.Close()
			cancel()
			// A 401 means the bearer token was not accepted — expired, revoked, or
			// invalid. LinkedIn "reserves the right to revoke Refresh Tokens or Access
			// Tokens at any time", so this can happen mid-flight to a token that was
			// valid when the request was built, which no expiry timestamp predicts.
			// Invalidate the cached token so a later call re-exchanges rather than
			// replaying the rejected one, and surface the actionable expiry error naming
			// the connection instead of a bare "LinkedIn API ... -> 401".
			//
			// Method and StatusCode are carried so the 401 keeps the SECOND fact it
			// states. A mid-flight revocation can land AFTER LinkedIn committed a create
			// POST, so a 401 answering a mutating request is outcome-ambiguous in exactly
			// the way a mutating 5xx is: createOutcomeAmbiguous reads these fields and
			// classifies a POST 401 as "may exist — verify before recreating", while a GET
			// 401 (which created nothing) stays a plain expiry. Without them the create
			// cascade returned nil,err and released the claim on a campaign group that may
			// already be billing upstream.
			if ce := c.expiredCredentialsError(resp.StatusCode, text, method); ce != nil {
				return nil, ce
			}
			return nil, &apiError{StatusCode: resp.StatusCode, Method: method, Path: path, Body: text, raw: append([]byte(nil), buf.Bytes()...)}
		}

		// A 2xx SUCCESS when the caller decodes no body (status updates): return without
		// touching the body, so an unreadable/undecodable payload can't downgrade a
		// server-confirmed mutation to ambiguous.
		if skipBody {
			_ = resp.Body.Close()
			cancel()
			return nil, nil
		}

		out := &linkedInResponse{}
		// Decode EVERY non-empty 2xx body regardless of the exact Content-Type. Gating
		// the decode on Content-Type == "application/json" meant a 2xx search response
		// with a missing Content-Type, a `+json` media type (e.g.
		// application/vnd.linkedin.normalized+json), or any non-exact match was left
		// UNDECODED — yielding an empty linkedInResponse. findMatch then saw no
		// elements and no cursor and reported a false "not found", triggering a
		// DUPLICATE create POST of a paid resource. So decode the body whenever it is
		// non-empty; a genuinely-JSON body is parsed regardless of the advertised type.
		if buf.Len() > 0 {
			if err := json.Unmarshal(buf.Bytes(), out); err != nil {
				_ = resp.Body.Close()
				cancel()
				// A 2xx we can't decode is AMBIGUOUS: the server returned success but we
				// can't read the payload (id/elements). Wrap it so a create is treated as
				// "may exist" rather than a definite failure. Mirrors the Reddit/Meta
				// clients wrapping a 2xx decode failure as transportError.
				return nil, &transportError{Method: method, Path: path, Err: fmt.Errorf("decode response: %w", err)}
			}
		} else if method == http.MethodGet {
			// An EMPTY 2xx body on a GET is a search response with no usable payload. A
			// search MUST return a JSON envelope (elements + metadata); an empty body
			// carries neither, so it cannot prove absence. Treating it as an empty
			// result set would make findMatch report a false "not found" and let the
			// find-or-create caller create a DUPLICATE paid resource. Reject it as
			// ambiguous rather than decode it into a misleading empty result. (POST
			// creates are exempt: they legitimately return an empty body with the id in
			// the x-restli-id header, handled by the header fallback below.)
			_ = resp.Body.Close()
			cancel()
			return nil, &transportError{Method: method, Path: path, Err: fmt.Errorf("search response had an empty body (no elements/metadata) — cannot confirm absence")}
		}

		// A GET search MUST carry the `elements` field to prove a result set. A
		// non-empty but malformed 2xx body like `{}` or `null` decodes cleanly yet
		// leaves Elements == nil (field absent/null): that CANNOT confirm absence, so
		// treating it as an empty result set would make findMatch report a false "not
		// found" and let the find-or-create caller create a DUPLICATE paid resource.
		// An intentional empty result `{"elements":[]}` decodes to a non-nil, len-0
		// slice and CAN form part of a confirmed absence, so it is allowed through — the
		// paginated walks additionally require a present `metadata` block whose token is
		// empty before they will answer "not found" (LFXV2-3066). Reject only
		// the field-absent/null case, as a transportError — with FIX 1's method gate a
		// GET surfaces this as a plain error (correct: a GET that can't confirm absence
		// must fail, not create). POST/other mutations are exempt: a create legitimately
		// returns an id-only body (e.g. {"id":...}) with no elements.
		if method == http.MethodGet && out.Elements == nil {
			_ = resp.Body.Close()
			cancel()
			return nil, &transportError{Method: method, Path: path, Err: fmt.Errorf("search response missing elements field — cannot confirm absence")}
		}

		out.raw = buf.Bytes()

		// Promote the resource ID header when the body carried no id. Mirrors the
		// x-restli-id fallback in linkedInRequest().
		if out.ID == "" {
			// http.Header.Get canonicalizes the key, so a single lookup covers any
			// casing the server used (x-restli-id / X-RestLi-Id → X-Restli-Id).
			if rid := resp.Header.Get("x-restli-id"); rid != "" {
				out.ID = flexibleID(rid)
			}
		}

		_ = resp.Body.Close()
		cancel()
		return out, nil
	}

	// Unreachable: the bounded loop always returns from within its body — success,
	// a non-2xx *apiError (including a final-attempt 429, which doesn't satisfy the
	// attempt<retryMax retry guard and so falls through to the non-2xx return), or
	// an error. A panic documents the invariant instead of a misleading
	// "exhausted retries" string that can't occur.
	panic("linkedin doRequest: unreachable post-loop return")
}

// parseRetryAfter returns how long to wait before retrying a 429, or 0 if no
// usable header is present. LinkedIn returns Retry-After either as a delay in
// seconds or as an HTTP-date; both forms are honored. Never returns a negative
// duration.
func (c *Client) parseRetryAfter(resp *http.Response) time.Duration {
	v := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		// A purely numeric Retry-After that overflows int64 (ErrRange) is still a
		// numeric value, not an HTTP-date. ParseInt returns the clamped bound
		// (MaxInt64 on positive overflow, MinInt64 on negative overflow) alongside
		// ErrRange, so use the sign to stay consistent with the finite handling
		// below: a positive-overflow is a "wait a very long time" delay → clamp to
		// the ceiling; a negative-overflow mirrors a finite-negative value → no wait.
		// Only a non-numeric value should fall through and be tried as an HTTP-date.
		if errors.Is(err, strconv.ErrRange) {
			if n == math.MaxInt64 {
				return maxRetryWait
			}
			return 0
		}
	} else if n > 0 {
		// Cap before converting to Duration: a huge Retry-After (e.g.
		// 10000000000) would overflow time.Duration(n)*time.Second into a
		// negative value, defeating the maxRetryWait cap. maxRetryWait is the
		// ceiling anyway, so clamp seconds first.
		if n > int64(maxRetryWait/time.Second) {
			return maxRetryWait
		}
		return time.Duration(n) * time.Second
	} else {
		// A well-formed non-positive numeric value (0 or negative): no wait.
		return 0
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(c.now()); d > 0 {
			return d
		}
	}
	return 0
}

// sleepCtx waits for d, returning early if ctx is cancelled.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// maxListPages bounds how many pages findByName will walk before giving up — a
// safety valve against an infinite loop if the API ever returned a non-empty
// nextPageToken forever. The cap exists ONLY for that runaway case; it must be
// large enough that no realistic account ever legitimately reaches it, because
// name-based idempotency depends on actually walking the whole collection to
// confirm a same-name resource is absent.
//
// A mature ad account whose matching collection exceeds the cap — while the API
// still hands back a cursor — would hit the cap on EVERY lookup that isn't
// answered by the server-side name filter, and the inconclusive-cap error below
// would then make it unable to create anything. The cap is therefore set to 1000
// pages, which at the maximum pageSize of 1000 (see findMatch) covers ~1,000,000
// entries — comfortably beyond any realistic campaign-group/campaign collection
// while still bounding the loop. Reaching this cap with a next-page token still
// present is reported as an error (see findMatch), NOT a silent no-match — a
// false no-match would let the caller create a DUPLICATE.
const maxListPages = 1000

// findByName searches a nested resource path for a live element matching name.
// It returns the trailing numeric ID, or "" ONLY when a SUCCESSFUL (2xx) search
// exhausts the result set with no match — i.e. the resource is provably absent.
// Statuses in skipStatuses are ignored. Mirrors findByName() (paginated search
// across all statuses).
//
// Since LinkedIn-Version 202401 (and still at 202611) the search APIs use
// CURSOR pagination, not offset pagination: each response carries
// metadata.nextPageToken, and the client echoes that token back as the
// `pageToken` request param to fetch the next page. Pagination stops when
// nextPageToken comes back empty. An offset-based
// walk (start/count) or a "full page" heuristic is the wrong model for this API
// version and can miss results or loop, so it is not used.
//
// Unlike the TypeScript original, NO search failure is swallowed — not even a
// 404. A 404 does not prove the searched resource is absent: it can equally mean
// the finder/collection/account PATH is wrong, so treating it as a clean
// no-match would let the find-or-create caller proceed to a create POST despite a
// real error. Only an empty 2xx result set means "absent, safe to create". Every
// error (404, other HTTP status, network, decode) is returned so the caller
// aborts instead of creating a duplicate. Pagination is followed to exhaustion
// (up to maxListPages); reaching the cap with a next-page token still present
// also returns an error rather than a false no-match.
func (c *Client) findByName(ctx context.Context, nestedPath, name string) (string, error) {
	return c.findMatch(ctx, nestedPath, name, func(el responseElement) (bool, error) {
		return el.Name == name, nil
	})
}

// findCampaignByNameInGroup searches the campaign collection for a live campaign
// whose name matches AND whose parent campaignGroup URN resolves to groupID. The
// group constraint is essential: the campaign search is account-wide, so a
// same-name campaign under a DIFFERENT (e.g. archived/replaced) group would
// otherwise be returned as an idempotent match and the new campaign would never
// be created under the correct group.
//
// A same-name element whose campaignGroup is MISSING or MALFORMED is ambiguous,
// not a clean non-match: the server returned a campaign with this exact name but
// we cannot confirm which group it belongs to, so it cannot prove the campaign is
// absent from THIS group. Folding it into a false (non-match) boolean would let
// findMatch exhaust the set and report absence, and the caller would POST a
// DUPLICATE. So this case returns an error to abort, consistent with the
// fail-closed handling for matched-but-id-less elements inside findMatch.
func (c *Client) findCampaignByNameInGroup(ctx context.Context, campaignsPath, name, groupID, objectiveType, optimizationTarget, campaignType, campaignFormat, costType string) (string, error) {
	id, _, err := c.findCampaignInGroup(ctx, campaignsPath, name, groupID, objectiveType, optimizationTarget, campaignType, campaignFormat, costType)
	return id, err
}

// findCampaignInGroup is findCampaignByNameInGroup that also returns what LinkedIn reported about
// the campaign it found (#722): its status, budget and creation time, where the search result
// carries them. The facts are nil exactly when the id is "".
func (c *Client) findCampaignInGroup(ctx context.Context, campaignsPath, name, groupID, objectiveType, optimizationTarget, campaignType, campaignFormat, costType string) (string, *ReusedCampaign, error) {
	// findMatch returns on the first element the matcher accepts, so the one recorded here is the
	// one whose id it returns.
	var found responseElement
	id, err := c.findMatch(ctx, campaignsPath, name, func(el responseElement) (bool, error) {
		if el.Name != name {
			return false, nil
		}
		// Same name, but no usable parent group URN → cannot confirm scope. Abort
		// rather than treat as absent (which would allow a duplicate create).
		if el.CampaignGroup == "" || trailingID(el.CampaignGroup) == "" {
			return false, fmt.Errorf("campaign %q has a missing or malformed campaignGroup %q — cannot confirm group scope; aborting to avoid creating a duplicate", el.Name, el.CampaignGroup)
		}
		if trailingID(el.CampaignGroup) != groupID {
			return false, nil
		}
		// Same name in the same group, but a DIFFERENT objective (LFXV2-2665: the objective
		// follows the bidding strategy). Reusing it would run the other strategy while the row
		// records this one, and creating a second same-name campaign beside it is the duplicate
		// this lookup exists to prevent — so abort. The name's Objective segment already differs
		// between the two strategies, so this is reachable only through a hand-made campaign. An
		// unreported objectiveType cannot contradict, so it does not block the reuse.
		if objectiveType != "" && el.ObjectiveType != "" && el.ObjectiveType != objectiveType {
			return false, fmt.Errorf("campaign %q already exists in this campaign group with objectiveType %s, not %s — it was not created for this bidding strategy; aborting rather than reuse it or create a duplicate", el.Name, el.ObjectiveType, objectiveType)
		}
		// Same name and objective, but the other bidding MODE (#582). Automatic and manual
		// Website conversions campaigns share the "Conversions" name segment (and, since #675,
		// automatic and manual Website visits campaigns the "Traffic" one), so the objective no
		// longer tells them apart: a manual campaign (NONE / ENHANCED_CONVERSION) is never reused
		// for MAX_CONVERSION, nor the reverse. Only manual-vs-automated is compared, so a manual
		// campaign moved between NONE and ENHANCED_CONVERSION in Campaign Manager is still reused.
		// Under WEBSITE_CONVERSION an UNREPORTED optimizationTargetType is ambiguous for an AUTOMATIC
		// request — the campaign could be a manual one, and reuse keeps its existing strategy — so
		// that aborts too (PR #637 review). A manual request still reuses it: before #582 every
		// WEBSITE_CONVERSION campaign this service created was manual, and whether LinkedIn echoes
		// NONE in the search response is unverified, so aborting would strand a manual retry.
		// Under WEBSITE_VISIT an unreported target aborts in BOTH directions (#675, PR #676 review):
		// manual and automated Website visits campaigns share the "Traffic" segment, and once this
		// service can create manual ones (and keeps them after the flag is switched off), a
		// same-name campaign with no reported target may be either. Reusing it for an automatic
		// MAX_CLICK request would attach creatives to a campaign still bidding its manual CPC, and
		// for a manual request to one LinkedIn bids automatically — so neither reuses it.
		// An image, video or carousel ENGAGEMENT create (#836) bids MAX_CLICK. LinkedIn also allows
		// TARGET_COST_PER_CLICK, CAP_COST_AND_MAXIMIZE_CLICKS, ENHANCED_CONVERSION and NONE under
		// ENGAGEMENT, which the manual-vs-automated check below would not all tell apart, so a
		// same-name ENGAGEMENT campaign is reused only when it reports exactly MAX_CLICK AND objectiveType
		// ENGAGEMENT (MAX_CLICK is Website visits' target too, and the objective check above lets an
		// unreported objectiveType through); a different or unreported target or objective aborts. A
		// document's ENGAGEMENT (MAX_REACH) is unchanged.
		if objectiveType == ObjectiveEngagement && optimizationTarget == OptimizationTargetMaxClick &&
			(el.OptimizationTargetType != OptimizationTargetMaxClick || el.ObjectiveType != ObjectiveEngagement) {
			reported := el.OptimizationTargetType
			if reported == "" {
				reported = "no optimizationTargetType"
			}
			if el.ObjectiveType == "" {
				reported += " and no objectiveType"
			}
			return false, fmt.Errorf("campaign %q already exists in this campaign group with objectiveType %s and %s, not %s — it was not created for this bidding strategy; aborting rather than reuse it or create a duplicate — check its bidding in Campaign Manager", el.Name, objectiveType, reported, optimizationTarget)
		}
		// A Brand awareness create (#983) is reused only when the campaign reports BRAND_AWARENESS
		// and exactly the requested goal: reach and impressions share the "Awareness" name segment,
		// and both are automatic, so the manual-vs-automated check below would not tell them apart.
		// A different or unreported target or objective aborts.
		// A Video views create (#1000) likewise: reused only when the campaign reports VIDEO_VIEW and
		// MAX_VIDEO_VIEW, so a same-name video campaign bidding a target cost, a cost cap or manually
		// is never taken over.
		if (objectiveType == ObjectiveBrandAwareness || objectiveType == ObjectiveVideoView) &&
			(el.OptimizationTargetType != optimizationTarget || el.ObjectiveType != objectiveType) {
			reported := el.OptimizationTargetType
			if reported == "" {
				reported = "no optimizationTargetType"
			}
			if el.ObjectiveType == "" {
				reported += " and no objectiveType"
			}
			return false, fmt.Errorf("campaign %q already exists in this campaign group with objectiveType %s and %s, not %s — it was not created for this goal; aborting rather than reuse it or create a duplicate — check its bidding in Campaign Manager", el.Name, objectiveType, reported, optimizationTarget)
		}
		// Cost cap (#1014): a cost cap create is reused only when the campaign reports exactly the
		// same CAP_COST_AND_* target AND the same objectiveType (CAP_COST_AND_MAXIMIZE_CLICKS is both
		// Website visits' and Engagement's, and the objective check above lets an unreported
		// objectiveType through), and any other create never reuses one that reports a cost cap.
		// Automatic and cost cap campaigns share a name segment and are both non-manual, so the
		// manual-vs-automated check below would not tell them apart.
		if optimizationTarget != "" && (isCostCapTarget(optimizationTarget) || isCostCapTarget(el.OptimizationTargetType)) &&
			(el.OptimizationTargetType != optimizationTarget || (isCostCapTarget(optimizationTarget) && el.ObjectiveType != objectiveType)) {
			reported := el.OptimizationTargetType
			if reported == "" {
				reported = "no optimizationTargetType"
			}
			if el.ObjectiveType == "" {
				reported += " and no objectiveType"
			}
			return false, fmt.Errorf("campaign %q already exists in this campaign group with %s, not %s — it was not created for this bidding strategy; aborting rather than reuse it or create a duplicate — check its bidding in Campaign Manager", el.Name, reported, optimizationTarget)
		}
		// Manual CPM (#1014): manual CPC and CPM campaigns share a name segment and a target, so a
		// manual CPM create is reused only when the campaign reports costType CPM AND a manual
		// optimizationTargetType (CPM is also every automatic campaign's costType, and the
		// unreported-target exemption below for manual conversions predates CPM), and a manual CPC
		// create never reuses one reporting CPM. An unreported costType keeps a CPC retry reusing
		// it, as before #1014.
		if manualBiddingTarget(optimizationTarget) && costType != "" &&
			((costType == costTypeCPM && (el.CostType != costTypeCPM || !manualBiddingTarget(el.OptimizationTargetType))) ||
				(costType != costTypeCPM && el.CostType == costTypeCPM)) {
			reported := el.CostType
			if reported == "" {
				reported = "no costType"
			}
			if el.OptimizationTargetType == "" {
				reported += " and no optimizationTargetType"
			}
			return false, fmt.Errorf("campaign %q already exists in this campaign group with %s, not costType %s — it was not created for this bidding strategy; aborting rather than reuse it or create a duplicate — check its bidding in Campaign Manager", el.Name, reported, costType)
		}
		if optimizationTarget != "" && el.OptimizationTargetType == "" &&
			(objectiveType == ObjectiveWebsiteVisit ||
				(objectiveType == ObjectiveWebsiteConversion && !manualBiddingTarget(optimizationTarget))) {
			return false, fmt.Errorf("campaign %q already exists in this campaign group with objectiveType %s but LinkedIn did not report its optimizationTargetType, so it cannot be confirmed to bid %s; aborting rather than reuse it or create a duplicate — check its bidding in Campaign Manager", el.Name, objectiveType, optimizationTarget)
		}
		if optimizationTarget != "" && el.OptimizationTargetType != "" &&
			manualBiddingTarget(el.OptimizationTargetType) != manualBiddingTarget(optimizationTarget) {
			return false, fmt.Errorf("campaign %q already exists in this campaign group with optimizationTargetType %s, not %s — it was not created for this bidding strategy; aborting rather than reuse it or create a duplicate", el.Name, el.OptimizationTargetType, optimizationTarget)
		}
		// Same name in the same group, but a DIFFERENT campaign type (#586): a TEXT_AD campaign
		// cannot hold single-image creatives nor a SPONSORED_UPDATES one text ads, so reusing it
		// fails at the first creative. The Ad Format name segment already differs between the
		// two, so this too is reachable only through a hand-made campaign; an unreported type
		// cannot contradict.
		if campaignType != "" && el.Type != "" && el.Type != campaignType {
			return false, fmt.Errorf("campaign %q already exists in this campaign group with type %s, not %s — aborting rather than reuse it or create a duplicate", el.Name, el.Type, campaignType)
		}
		// Same name and type, but the other FORMAT (#586): image and video campaigns are both
		// SPONSORED_UPDATES, so the type cannot tell them apart. A SINGLE_VIDEO campaign takes only
		// video creatives and an image campaign none, so reusing the wrong one would upload the
		// videos and post the dark posts before LinkedIn refused the first creative. Refused here,
		// before any upload. An unreported format cannot contradict: a campaign with no creative
		// yet takes its format from the first one. Nor can UNSUPPORTED, which LinkedIn reports for
		// a document campaign until its creative is attached (#690), whatever format is requested.
		// A CAROUSEL campaign (#665) is told apart the same way: it takes only carousel creatives.
		if el.Format != "" && el.Format != campaignFormatUnsupported && campaignType == campaignTypeSponsoredUpdates && sponsoredFormatKind(el.Format) != sponsoredFormatKind(campaignFormat) {
			want := "an image format"
			if campaignFormat != "" {
				want = campaignFormat
			}
			return false, fmt.Errorf("campaign %q already exists in this campaign group with format %s, not %s — aborting rather than reuse it or create a duplicate", el.Name, el.Format, want)
		}
		found = el
		return true, nil
	})
	if err != nil || id == "" {
		return id, nil, err
	}
	return id, reusedCampaignFrom(found), nil
}

// findMatch runs the cursor-paginated search-by-name walk shared by findByName
// and findCampaignByNameInGroup, returning the trailing numeric ID of the first
// element for which match reports true (and whose status is not in
// skipStatuses), or "" when no such element exists. Error handling and the
// max-pages guard match the findByName contract documented above.
//
// The search request carries a SERVER-SIDE name filter
// (search=(name:(values:List(<name>)))), so the API returns only same-name
// elements rather than the whole account. This narrows a lookup from O(account)
// to O(same-name matches): a miss now costs ~one page instead of walking every
// campaign/campaign-group in the account. The match callback is still applied
// client-side because the server filters on name alone — findCampaignByNameInGroup
// additionally scopes to the parent campaign group, and both callers still enforce
// the exact-name and non-skipStatuses checks. pageSize is set to the API maximum
// (1000) so any account that legitimately has many same-name resources is covered
// in as few round-trips as possible. The cursor/repeated-token/page-cap guards
// below remain the correctness backstop.
// match reports whether el is the sought element. It returns (false, err) for an
// element that is AMBIGUOUS — e.g. a same-name campaign whose parent group can't be
// confirmed — so findMatch aborts with that error instead of treating the element
// as a non-match and reporting a false absence (which would trigger a duplicate
// create). A clean non-match is (false, nil); a match is (true, nil).
func (c *Client) findMatch(ctx context.Context, nestedPath, name string, match func(responseElement) (bool, error)) (string, error) {
	// The LinkedIn Marketing API caps search pageSize at 1000; request the max so
	// the (rare) case of many same-name matches resolves in the fewest pages.
	const pageSize = 1000
	pageToken := ""
	// Guard against a server that returns the same non-empty cursor repeatedly:
	// without this, a stuck token would replay the same GET up to maxListPages
	// times (each with its own retries), burning quota and stalling the request.
	seenTokens := make(map[string]struct{})
	for page := 0; page < maxListPages; page++ {
		params := map[string]string{
			"q": "search",
			// Server-side name filter: the adCampaigns/adCampaignGroups `search`
			// finder supports search.name.values, so only elements whose name equals
			// the lookup name are returned. This keeps the lookup O(matches), not
			// O(account). restliEncode produces the FINAL bytes: names containing
			// reserved characters (parens, commas, colons) can't break out of the
			// List(...) literal, and spaces/pipes are percent-encoded here rather
			// than by url.Values.Encode(), which renders a space as "+" and 400s.
			// buildRawQuery writes this value through untouched — see
			// preEncodedParams.
			"search": "(name:(values:List(" + restliEncode(name) + ")))",
			// Cursor pagination (202401 onward, incl. 202611) uses `pageSize` (paired
			// with `pageToken`), NOT the legacy offset param `count`. Sending
			// `count` here was ignored by the cursor contract, so the page size the
			// caller asked for silently did not take effect. No offset param
			// (`start`/`count`) is sent — the cursor token alone advances pages.
			"pageSize": strconv.Itoa(pageSize),
		}
		if pageToken != "" {
			params["pageToken"] = pageToken
		}
		resp, err := c.doRequest(ctx, http.MethodGet, nestedPath, nil, params, nil)
		if err != nil {
			// ANY search error propagates — including a 404. A 404 on the search
			// call does NOT prove the named resource is absent: it can equally mean
			// the finder/collection/account PATH is wrong (e.g. a mistyped or
			// unauthorized adAccounts/<id>/... path), and treating that as a clean
			// "not found" would let the subsequent create POST run despite a real
			// error, silently creating a resource under the wrong assumptions.
			// Only a SUCCESSFUL (2xx) search whose result set is empty proves the
			// resource is absent; that case is handled below via an exhausted cursor.
			// So every error here (404, 401/429/5xx, network, decode) is surfaced so
			// the find-or-create caller aborts rather than proceeding to create.
			return "", fmt.Errorf("search %q by name: %w", nestedPath, err)
		}
		// resp.Elements is guaranteed non-nil here for a GET: doRequest rejects a
		// search whose elements field is absent/null (see the search-presence guard).
		// A non-nil, len-0 slice (`{"elements":[]}`) is a confirmed-empty page.
		var elements []responseElement
		if resp.Elements != nil {
			elements = *resp.Elements
		}
		for _, el := range elements {
			// Skip terminal-status elements (ARCHIVED/DELETED) BEFORE invoking the
			// matcher: such a resource is explicitly ignored for idempotency, so it must
			// neither count as a match NOR raise the matcher's ambiguity error. Checking
			// skipStatuses after the matcher let an ARCHIVED/DELETED same-name campaign
			// with an omitted campaignGroup trigger findCampaignByNameInGroup's ambiguity
			// abort, which could permanently block creating/reconciling the LIVE campaign.
			if _, skip := skipStatuses[el.Status]; skip {
				continue
			}
			matched, ambErr := match(el)
			if ambErr != nil {
				// The matcher found a same-name (non-skipped) element it cannot classify
				// safely (e.g. a campaign with an unconfirmable parent group). Treating it
				// as a non-match would risk a false absence and a duplicate create, so abort.
				return "", fmt.Errorf("search %q by name: %w", nestedPath, ambErr)
			}
			if !matched {
				continue
			}
			raw := el.ID.String()
			if raw == "" {
				raw = el.DURN
			}
			if raw == "" {
				raw = el.URN
			}
			if raw == "" {
				// An element that SATISFIES the match (same name, right group, not a
				// skipped status) but carries no usable id under id/$URN/urn PROVES a
				// same-name resource already exists — the search found it. We just
				// can't extract its id to return. Reporting a false "" no-match here
				// would let the find-or-create caller proceed to a create POST and
				// produce a DUPLICATE, defeating fail-closed idempotency. So this is an
				// ERROR, not a not-found (mirrors the Twitter client's findByName fix).
				return "", fmt.Errorf("search %q by name: matched element %q has no usable id (id/$URN/urn all empty) — aborting to avoid creating a duplicate", nestedPath, el.Name)
			}
			// Validate the EXTRACTED id, not just the raw field. A URN like
			// "urn:li:sponsoredCampaignGroup:" is non-empty above, yet trailingID
			// returns "" (empty trailing segment). Returning that empty id would look
			// like ABSENCE to the find-or-create caller and trigger a DUPLICATE create
			// POST. The element MATCHED, so a same-name resource exists; we just can't
			// extract its id. Report an ERROR to abort, mirroring the id-less case above.
			id := trailingID(raw)
			if id == "" {
				return "", fmt.Errorf("search %q by name: matched element %q has an id %q with an empty trailing segment — aborting to avoid creating a duplicate", nestedPath, el.Name, raw)
			}
			return id, nil
		}
		// Cursor pagination: an empty nextPageToken marks the end of the result set.
		// Otherwise carry the token into the next request.
		//
		// An ABSENT metadata block is not an exhausted cursor, and this is the walk where
		// conflating them is most expensive. A missing envelope used to decode to an empty
		// token, which reads as "searched everything, found nothing" — and for a
		// find-or-create caller a false no-match is the LICENCE TO CREATE. A dropped cursor
		// envelope on an intermediate page therefore produces a DUPLICATE PAID CAMPAIGN.
		//
		// Refuse, with the same inconclusive-search wording the repeated-token arm below
		// uses: both mean the search could not be completed, and neither may be reported as
		// an absence.
		//
		// Deliberately placed AFTER the element scan, so a page that CONTAINS the match
		// returns the id above without ever reaching this check. That is not a gap: the
		// guard exists to stop an unconfirmed walk being reported as an ABSENCE, and a hit
		// is not an absence — the resource was found, so no amount of unread pages could
		// change the answer.
		//
		// The cost of hoisting it above the scan is availability, not correctness: both
		// find-or-create callers propagate this error rather than creating (see
		// findOrCreateCampaignGroup and findOrCreateCampaign), so an early check would
		// ABORT a create whose lookup had already succeeded, not duplicate anything. Still
		// the wrong trade — it fails a fully answered question over an envelope that could
		// no longer affect the answer. The guard therefore covers exactly the path where
		// the envelope DOES decide the outcome: no match on this page, so the walk must
		// prove it is finished before answering "not found".
		// The wording differs from the sibling guards in listCreativeURNs and
		// accounts.go ListAdAccounts on purpose, and a shared helper would flatten the
		// distinction: each names the CALLER-facing consequence of an unconfirmed walk.
		// Here that is a duplicate create, so this borrows the repeated-token arm's
		// phrasing below; there it is an unenumerated list. Same rule, different cost.
		if resp.Metadata == nil {
			return "", fmt.Errorf("search %q by name: response carried no metadata block, so the search could not be confirmed complete — aborting to avoid creating a duplicate", nestedPath)
		}
		nextToken := resp.Metadata.NextPageToken
		if nextToken == "" {
			return "", nil
		}
		if _, seen := seenTokens[nextToken]; seen {
			// The server handed back a cursor we've already followed: pagination is
			// looping. Abort with the inconclusive-search error rather than replaying
			// the same page — reporting a false no-match would let the caller create a
			// duplicate.
			return "", fmt.Errorf("search %q by name: pagination returned a repeated page token — aborting to avoid creating a duplicate", nestedPath)
		}
		seenTokens[nextToken] = struct{}{}
		pageToken = nextToken
	}
	// Cap reached with a next-page token still present: refuse to report a false
	// no-match, which would let the caller create a duplicate resource.
	return "", fmt.Errorf("search %q by name: exceeded %d pages without exhausting results — aborting to avoid creating a duplicate", nestedPath, maxListPages)
}

// preEncodedParams are query parameters whose values arrive ALREADY percent-
// encoded by restliEncode and must be written to RawQuery verbatim. Passing
// one through url.Values.Encode() would re-encode its "%" escapes ("%20" ->
// "%2520"), producing a filter that matches a literally-different name and
// returns a clean-looking empty result set.
// Membership is derived from ONE property: the value was produced by
// restliEncode. EVERY restliEncode call site must appear here, or its "%"
// escapes are re-encoded ("%3A" -> "%253A") and the literal reaches LinkedIn
// as text. Adding a call site without adding its key here is exactly the
// failure this map exists to prevent, so grep restliEncode when changing
// either one.
var preEncodedParams = map[string]struct{}{
	"search":    {}, // findMatch — the name filter
	"campaigns": {}, // listCreativeURNs — the creatives finder's campaign List()
	// findCreativeURNs — the creatives finder's contentReferences List() (#673)
	"contentReferences": {},
	"accounts":          {}, // ListAdSegments — the ad segments finder's account List() (#552)
	"query":             {}, // SearchTargetingEntities — the typeahead text, %20 not "+" (#585)
	"owner":             {}, // ListLeadForms — the lead form finder's (sponsoredAccount:urn) owner (#664)
	"urns":              {}, // ResolveTargetingEntityNames — the URN finder's List() of restliEncode'd URNs (#887)
	"targetingCriteria": {}, // AudienceCount — the Rest.li criteria literal restliValue renders (#985)
	"dailyBudget":       {}, // BidPricing — the (amount:…,currencyCode:USD) literal restliValue renders (#1005)
}

// maxQueryStringBytes is the longest query string doRequest sends on the URL. LinkedIn refuses a
// query string over 4 KB with 414 (Query Tunneling Migration Guide); 4000 stays under it however
// "KB" is counted. A longer GET is tunneled over POST.
const maxQueryStringBytes = 4000

// buildRawQuery renders params as a query string, percent-encoding every value
// EXCEPT those in preEncodedParams, which are emitted verbatim. Keys are sorted
// so the resulting URL is deterministic (Go map iteration order is randomized).
//
// It takes only params, not the parsed base URL's values: baseURL is a constant with
// no query string, and every caller passes query data through the params map rather
// than embedded in the path — so there is never anything on the base to merge.
// (WithBaseURL itself only trims a trailing slash; it does not strip a query string,
// so it is the constant and the calling convention that make this safe, not the
// option.) An earlier version accepted a url.Values base and read it with Get(),
// which returns only the FIRST value — a repeated key would have been silently
// truncated with no way to notice.
func buildRawQuery(params map[string]string) string {
	// No capacity hint: params holds a handful of query parameters, so pre-sizing
	// buys nothing measurable, and a len()+len() sum is an addition CodeQL flags
	// as a potential allocation-size overflow (go/allocation-size-overflow).
	var keys []string
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		v := params[k]
		if b.Len() > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(k))
		b.WriteByte('=')
		if _, pre := preEncodedParams[k]; pre {
			b.WriteString(v)
		} else {
			b.WriteString(url.QueryEscape(v))
		}
	}
	return b.String()
}

// restliEncode percent-encodes name for embedding inside a Rest.li
// List(...)/(key:value) literal. The caller supplies the structural syntax raw
// — `(name:(values:List(` … `)))` — and everything that came from a resource
// NAME goes through here, so a name containing a comma or paren stays data
// rather than breaking out of the literal and corrupting the filter.
//
// This encoding is FINAL: the result is written to url.URL.RawQuery verbatim by
// buildRawQuery, NOT passed through url.Values.Encode(). Two reasons, both
// verified against the live Marketing API at LinkedIn-Version 202602:
//
//  1. url.Values.Encode() encodes a space as "+", which the Rest.li parser reads
//     as a literal plus inside List(...) rather than a space. EVERY lookup whose
//     name contains a space — i.e. every name this client generates — came back
//     400 PARAM_INVALID on fieldPath "search".
//  2. Running it over an already-encoded value would turn each "%" into "%25",
//     so "%20" becomes "%2520" and the filter silently matches a literal
//     "%20"-containing name — a 200 with an empty result set that looks like a
//     clean "not found" and drives a duplicate create.
//
// It encodes the COMPLETE query component rather than an enumerated list of
// characters. An allow-list is what shipped first, and it was wrong twice over:
// it missed "&" (which splits the value into another query parameter, so a
// lookup for "R&D Summit" searched for "R") and "#" (which starts a fragment, so
// "C# Conf" truncated the filter and leaked the tail into url.URL.Fragment).
// Both silently corrupt the lookup into a FALSE ABSENCE — the outcome this
// whole encoding path exists to prevent. Any list would need extending again for
// the next delimiter; encoding everything cannot go stale.
//
// url.QueryEscape is that complete encoder, with one correction: it renders a
// space as "+" for form encoding, which is hazard 1 above, so those are
// rewritten to %20. Rest.li's structural characters are not exempt — a name
// containing "(" or "," must stay data, or it breaks out of the literal.

func restliEncode(name string) string {
	return strings.ReplaceAll(url.QueryEscape(name), "+", "%20")
}

// trailingID returns the segment after the last colon of a URN, or the input
// unchanged when it contains no colon. Mirrors `id.split(':').pop()`.
func trailingID(raw string) string {
	if i := strings.LastIndex(raw, ":"); i >= 0 {
		return raw[i+1:]
	}
	return raw
}

// ---------------------------------------------------------------------------
// Timestamp helpers (milliseconds since epoch)
// ---------------------------------------------------------------------------

var dateRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// toMs converts a YYYY-MM-DD date to epoch milliseconds. Mirrors toMs():
//   - eod=false: start-of-day UTC; if in the past, returns now+startTimeBuffer.
//   - eod=true: end-of-day UTC (23:59:59.999); errors if in the past.
func (c *Client) toMs(dateStr string, eod bool) (int64, error) {
	if !dateRE.MatchString(dateStr) {
		return 0, fmt.Errorf("invalid date format: %s — expected YYYY-MM-DD", domain.CallerValue(dateStr))
	}
	t, err := time.ParseInLocation("2006-01-02", dateStr, time.UTC)
	if err != nil {
		return 0, fmt.Errorf("invalid date: %s", domain.CallerValue(dateStr))
	}
	nowMs := c.now().UTC().UnixMilli()
	if eod {
		end := time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, int(999*time.Millisecond), time.UTC)
		endMs := end.UnixMilli()
		if endMs <= nowMs {
			return 0, fmt.Errorf("end date %s is in the past", domain.CallerValue(dateStr))
		}
		return endMs, nil
	}
	startMs := t.UnixMilli()
	if startMs <= nowMs {
		// Nudge a today/past start forward by startTimeBuffer so it isn't already in
		// the past by the time LinkedIn receives the (possibly retried) POST. The
		// buffer must exceed doRequest's worst-case lookup+retry budget — see
		// startTimeBuffer's godoc — or a long-running create flow could still POST a
		// past start and be rejected, orphaning the campaign group.
		return nowMs + startTimeBuffer.Milliseconds(), nil
	}
	return startMs, nil
}

// validateSchedule enforces the start/end date contract ONCE, up front in
// CreateCampaign, before any idempotency lookup or mutating POST, and RETURNS the
// computed epoch-millisecond start/end. It mirrors what toMs (plus the
// endMs<=startMs guard) enforces: both dates must parse as YYYY-MM-DD, the end
// date must not be in the past, and the end must be strictly after the start.
//
// This up-front computation is necessary because toMs is otherwise only reached
// AFTER the create helpers' find-existing idempotency lookups: if a same-name
// group AND campaign already exist, malformed/past/reversed dates would bypass
// toMs entirely and the flow would still proceed to create dark posts and
// creatives on a broken schedule.
//
// The returned startMs is used ONLY for up-front validation (end<=start, and the
// fixed-schedule lifetime floor's day count, #633), and NEITHER create reuses it. Both
// findOrCreateCampaignGroup and createSponsoredCampaign recompute their own
// now+startTimeBuffer start immediately before their POST, because each create runs
// after its own (worst-case ~5min) find-existing lookup, by which time a
// once-computed today/past start could have slipped into the past (see
// startTimeBuffer, findOrCreateCampaignGroup, and createSponsoredCampaign). endMs
// is a fixed calendar instant that does not drift, so it IS threaded through to
// both creates unchanged.
func (c *Client) validateSchedule(startDate, endDate string) (startMs, endMs int64, err error) {
	startMs, err = c.toMs(startDate, false)
	if err != nil {
		return 0, 0, err
	}
	endMs, err = c.toMs(endDate, true)
	if err != nil {
		return 0, 0, err
	}
	if endMs <= startMs {
		return 0, 0, fmt.Errorf("end date (%s) must be after start date (%s)", domain.CallerValue(endDate), domain.CallerValue(startDate))
	}
	return startMs, endMs, nil
}

// ---------------------------------------------------------------------------
// Hierarchy creation
// ---------------------------------------------------------------------------

// findOrCreateCampaignGroup returns an existing ACTIVE-eligible group's ID or
// creates a new ACTIVE campaign group. Mirrors findOrCreateCampaignGroup():
// campaign groups are always created with status ACTIVE.
//
// reused reports that the group already existed. Its runSchedule is whatever its creating call
// set, so the caller widens it with ensureCampaignGroupCoversEnd before creating a campaign that
// may run past it (multi-campaign: every slot of an event shares the group).
//
// Unexported by design: accountID is trusted to have already passed the
// cross-tenant fail-closed check (resolveAccountID) in CreateCampaign. Exposing
// it would let a caller create resources under an arbitrary, unvalidated account
// id, bypassing that check. All hierarchy helpers are internal for this reason.
//
// NOT ATOMIC: the find-then-create is best-effort, not an atomic upsert (LinkedIn
// exposes no upsert primitive). This is a GET-then-POST: two concurrent
// CreateCampaign calls for the same name can both observe "not found" and both
// POST, creating duplicate campaign groups. The client does NOT attempt to close
// this window and provides NO single-flight guarantee: this find-or-create is
// best-effort and re-POSTs on a repeat call. An orchestrator per-(brief, platform)
// single-flight claim is PLANNED but NOT provided here (tracked separately as
// LFXV2-2665); until it exists, callers MUST NOT rely on any dedup guarantee and
// must serialize concurrent calls for the same name on their own.
func (c *Client) findOrCreateCampaignGroup(ctx context.Context, accountID, name, startDate string, endMs int64) (id string, reused bool, err error) {
	groupsPath := fmt.Sprintf("adAccounts/%s/adCampaignGroups", accountID)

	existing, err := c.findByName(ctx, groupsPath, name)
	if err != nil {
		return "", false, err
	}
	if existing != "" {
		return existing, true, nil
	}

	// Re-derive the group's start JUST BEFORE this mutating POST, rather than reusing
	// the value validateSchedule computed at the top of CreateCampaign. For a
	// today/past start, toMs returns now+startTimeBuffer; that preflight value was
	// computed BEFORE this group find-existing lookup (findByName above, worst-case
	// ~5min over its retries), so by the time this POST fires a once-computed start
	// could already be in the PAST — LinkedIn would reject the POST. Recomputing here
	// guarantees the start is `now + startTimeBuffer` at the moment of the mutation,
	// mirroring createSponsoredCampaign. endMs is a fixed calendar instant that does
	// not drift, so it is threaded through from validateSchedule unchanged.
	startMs, err := c.toMs(startDate, false)
	if err != nil {
		return "", false, err
	}
	// Guard the recomputed start against the (fixed) end: a start nudged forward by
	// the buffer must still precede the end, or LinkedIn would reject the schedule.
	// This can only trip for an end date very close to now; fail closed rather than
	// POST an invalid schedule.
	if endMs <= startMs {
		return "", false, fmt.Errorf("campaign group start (now+%s buffer) is not before the end date — the run window is too short", startTimeBuffer)
	}

	body := map[string]any{
		"account": accountURN(accountID),
		"name":    name,
		"status":  "ACTIVE",
		"runSchedule": map[string]any{
			"start": startMs,
			"end":   endMs,
		},
	}

	resp, err := c.doRequest(ctx, http.MethodPost, groupsPath, body, nil, nil)
	if err != nil {
		return "", false, err
	}
	if resp.ID == "" {
		// A 2xx with no id is a malformed SUCCESS: LinkedIn may have created the group
		// but we can't read its id. Wrap as transportError so the caller classifies it
		// as "may exist" (createOutcomeAmbiguous → UNCONFIRMED) rather than a definite
		// failure that a retry would treat as safe-to-recreate. Mirrors the Meta client.
		return "", false, &transportError{Method: http.MethodPost, Path: groupsPath, Err: fmt.Errorf("campaign group creation returned no ID")}
	}
	// Validate the EXTRACTED id, not just the raw field: a create response like
	// "urn:li:sponsoredCampaignGroup:" passes the non-empty check above yet
	// trailingID returns "" (empty trailing segment). Proceeding would build an
	// invalid group URN ("urn:li:sponsoredCampaignGroup:") for the campaign and
	// lose the identifier of the group just created. The create response is
	// malformed; abort rather than continue. Wrap as transportError (2xx malformed
	// success → "may exist") for the same reason as the no-id case above.
	groupID := trailingID(resp.ID.String())
	if groupID == "" {
		return "", false, &transportError{Method: http.MethodPost, Path: groupsPath, Err: fmt.Errorf("campaign group creation returned an ID %q with an empty trailing segment", resp.ID.String())}
	}
	return groupID, false, nil
}

// campaignGroupScheduleWire is the part of a campaign group a schedule check reads.
type campaignGroupScheduleWire struct {
	ID flexibleID `json:"id"`
	// Name is read by the end-date update (#873) to take the event's group lock.
	Name        *string `json:"name"`
	RunSchedule *struct {
		End *int64 `json:"end"`
	} `json:"runSchedule"`
}

// groupScheduleAttempts bounds ensureCampaignGroupCoversEnd's write-then-verify rounds. Each
// round only ever widens, so the rounds converge on the latest end any caller needs; the bound
// stops a group another writer keeps shortening from looping forever.
const groupScheduleAttempts = 3

// groupScheduleLocks serializes ensureCampaignGroupCoversEnd per (API base URL, account, group)
// across every client in this PROCESS: the dispatcher builds a client per create, so a
// per-client lock would serialize nothing. Replicas do not share it; the verify read covers them.
var groupScheduleLocks = newKeyedLocks()

// eventGroupLocks serializes, per (API base URL, account, campaign group NAME), a create's span
// from the group's find-or-create through the campaign POST, across every client in this
// PROCESS (see CreateCampaign). It is keyed on the name because a group this create makes has no
// id yet, and the name is what every create of the event finds the group by. It is a separate
// lock set from groupScheduleLocks, always taken first, so the two cannot deadlock. Replicas do
// not share it: cross-replica serialization of same-group creates is LFXV2-2665's.
var eventGroupLocks = newKeyedLocks()

// ensureCampaignGroupCoversEnd makes campaign group groupID's runSchedule end no earlier than
// endMs, and reports whether it wrote. A group with no end, or one already ending on or after
// endMs, is left alone, so the end never moves earlier through this call.
//
// DAILY-CAPPED LIFETIME CAMPAIGNS (#584) have no runSchedule.end of their own, so the group's end
// is what stops them, and the group is shared by every campaign of the event. Two guards keep
// such a campaign's flight ending at its own end date:
//
//   - capped (this create is one): a group with no end, or one ending after endMs, is refused
//     with ErrCampaignGroupScheduleConflict rather than accepted as "covered" — the campaign would
//     serve to the group's end. A group ending before endMs is widened to exactly endMs.
//   - before the FIRST widening write, one adCampaigns search of the group
//     (findUnboundedCappedCampaignInGroup) looks for a campaign carrying both budgets and no
//     end; if there is one the widening is refused with ErrCampaignGroupScheduleConflict and
//     nothing is written, because moving the group's end would move that campaign's. A search
//     that fails is an error, also before any write.
//
// Both refusals before a write are PreflightRefusals (see ErrCampaignGroupScheduleConflict).
//
// CONCURRENCY. Every campaign of an event shares the group and different briefs dispatch
// independently, so two creates can widen it at once; a write from a stale read could put back
// a shorter end than a sibling just wrote. Within this process the read, write and verify run
// under groupScheduleLocks, so a second caller reads the first one's end and writes nothing.
// Across replicas each write is followed by a re-read, and a group found ending before endMs
// again is widened again (each caller only ever writes its own, later, end, so the rounds
// converge on the latest end needed); still short on the read after groupScheduleAttempts writes is an error. A
// sibling's campaign created between another replica's stale write and its own re-widen can
// still see a shorter group for that moment: cross-replica serialization of same-group
// dispatches is LFXV2-2665's.
//
// THE WRITE is a Rest.li PARTIAL_UPDATE of runSchedule.end alone (a nested $set), so the group's
// start, usually already in the past for a reused group, is never re-sent.
//
// Fails closed: a read that cannot be trusted (non-2xx, a duplicate key, a body describing
// another group) is an error, never "covered", because the caller answers "covered" with a
// campaign create.
func (c *Client) ensureCampaignGroupCoversEnd(ctx context.Context, accountID, groupID string, endMs int64, capped bool) (bool, error) {
	return c.ensureCampaignGroupCoversEndThen(ctx, accountID, groupID, endMs, capped, nil)
}

// errStopBeforeGroupWrite is CreateCampaign's beforeWrite answer for a same-name campaign it will
// not reuse (caller targeting): the widening is abandoned with nothing written.
var errStopBeforeGroupWrite = errors.New("same-name campaign found before widening the group; stopping without a write")

// ensureCampaignGroupCoversEndThen is ensureCampaignGroupCoversEnd with beforeWrite, which, when
// non-nil, runs once, under the group lock, only when a widening write is about to be made, BEFORE
// the capped-sibling search (so that search is the last read before the write): an error from it abandons the widening with nothing written and is
// returned as is. CreateCampaign runs its same-name campaign lookup there (PR #849 review).
func (c *Client) ensureCampaignGroupCoversEndThen(ctx context.Context, accountID, groupID string, endMs int64, capped bool, beforeWrite func() error) (bool, error) {
	path := fmt.Sprintf("adAccounts/%s/adCampaignGroups/%s", accountID, groupID)
	release, err := groupScheduleLocks.acquire(ctx, c.baseURL+"\x00"+accountID+"\x00"+groupID)
	if err != nil {
		return false, fmt.Errorf("campaign group %s schedule check aborted before any write: %w", groupID, err)
	}
	defer release()

	// Every write is followed by a read, the last one included, so a final write that sticks
	// is reported as covered rather than as exhaustion.
	wrote := false
	for writes := 0; ; writes++ {
		end, err := c.readCampaignGroupEnd(ctx, path, groupID)
		if err != nil {
			return wrote, err
		}
		// A capped campaign needs the group to end exactly at its end: later, or never, and it
		// would serve past it. After a write of ours this can only be another writer's later end.
		if capped && (end == nil || *end > endMs) {
			return wrote, cappedGroupEndRefusal(wrote, groupID, end, endMs)
		}
		if end == nil || *end >= endMs {
			return wrote, nil
		}
		if writes == groupScheduleAttempts {
			return wrote, fmt.Errorf("campaign group %s still ends before this campaign after %d widening writes; another writer keeps shortening it, so no campaign is created", groupID, groupScheduleAttempts)
		}
		// Widening moves the end of every campaign in the group that has none of its own. Check
		// once, before the first write; later rounds re-write the same end this check approved.
		if writes == 0 {
			// beforeWrite (CreateCampaign's same-name lookup) runs FIRST, so the capped-sibling
			// search below is the last read before the write and sees a campaign added meanwhile.
			if beforeWrite != nil {
				if err := beforeWrite(); err != nil {
					return false, err
				}
			}
			holder, err := c.findUnboundedCappedCampaignInGroup(ctx, accountID, groupID)
			if err != nil {
				return false, fmt.Errorf("campaign group %s could not be checked for a daily-capped lifetime campaign before widening its end; nothing was changed: %w", groupID, err)
			}
			if holder != "" {
				return false, cappedSiblingWidenRefusal(groupID, holder, end, endMs)
			}
		}
		body := map[string]any{"patch": map[string]any{"runSchedule": map[string]any{
			"$set": map[string]any{"end": endMs},
		}}}
		headers := map[string]string{"X-Restli-Method": "PARTIAL_UPDATE"}
		if _, err := c.doRequest(ctx, http.MethodPost, path, body, nil, headers, true); err != nil {
			return wrote, fmt.Errorf("extend campaign group %s end date: %w", groupID, err)
		}
		wrote = true
	}
}

// readCampaignGroupEnd reads the group at path and returns its runSchedule.end (nil: none).
func (c *Client) readCampaignGroupEnd(ctx context.Context, path, groupID string) (*int64, error) {
	_, end, err := c.readCampaignGroupSchedule(ctx, path, groupID)
	return end, err
}

// readCampaignGroupSchedule reads the group at path and returns its name ("" when not reported)
// and runSchedule.end (nil: none), under readCampaignGroupEnd's trust rules.
func (c *Client) readCampaignGroupSchedule(ctx context.Context, path, groupID string) (string, *int64, error) {
	raw, err := c.doEntityGET(ctx, path)
	if err != nil {
		return "", nil, fmt.Errorf("read campaign group %s: %w", groupID, err)
	}
	if err := identityjson.Check(raw); err != nil {
		return "", nil, fmt.Errorf("read campaign group %s: %w", groupID, err)
	}
	var wire campaignGroupScheduleWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", nil, fmt.Errorf("read campaign group %s: the response is not a campaign group object", groupID)
	}
	// The id is the bare group id or exactly its sponsoredCampaignGroup URN. Any other URN type
	// (a sponsoredCampaign with the same number, say) names a different entity whose schedule
	// says nothing about this group's.
	got := wire.ID.String()
	if id, ok := urnTrailingID(got, "sponsoredCampaignGroup"); ok {
		got = id
	}
	if got != groupID {
		return "", nil, fmt.Errorf("read campaign group %s: the response does not describe the requested group, so its schedule cannot be trusted", groupID)
	}
	name := ""
	if wire.Name != nil {
		name = *wire.Name
	}
	if wire.RunSchedule == nil {
		return name, nil, nil
	}
	return name, wire.RunSchedule.End, nil
}

// createSponsoredCampaign returns an existing campaign's ID (idempotent by
// name) or creates a new PAUSED sponsored-updates campaign. Budget is sent as a
// decimal string (not micros); timestamps are milliseconds. Mirrors
// createCampaign().
//
// Unexported by design (see findOrCreateCampaignGroup): accountID is trusted to
// have passed resolveAccountID in CreateCampaign.
//
// NOT ATOMIC: like findOrCreateCampaignGroup, the find-then-create here is
// best-effort, not an atomic upsert. The findCampaignByNameInGroup lookup and the
// subsequent create POST are separate calls, so two concurrent CreateCampaign
// runs for the same (name, group) can both miss and both create a duplicate
// campaign. LinkedIn offers no upsert primitive to close this window client-side,
// and this client provides NO single-flight guarantee: the find-or-create is
// best-effort and re-POSTs on a repeat call. An orchestrator per-(brief, platform)
// single-flight claim is PLANNED but NOT provided here (tracked separately as
// LFXV2-2665); until it exists, callers MUST NOT rely on any dedup guarantee and
// must serialize concurrent calls for the same name on their own.
//
// format is the campaign's ad format: empty (LinkedIn sets it from the first creative, the
// behaviour every image campaign has always had) or campaignFormatSingleVideo for a video
// campaign, which LinkedIn requires to be set at creation (#586).
func (c *Client) createSponsoredCampaign(ctx context.Context, accountID, groupID, name, startDate string, endMs int64, budgetUSD float64, geoURNs []string, locationFacet, targetingProfile string, jobFns []string, custom *Targeting, lifetimeBudget bool, bidding campaignBiddingPlan, dailyCap, campaignType, format string, delivery DeliveryOptions, creativeSelection string) (id string, reused *ReusedCampaign, groupsOmitted bool, err error) {
	campaignsPath := fmt.Sprintf("adAccounts/%s/adCampaigns", accountID)

	// Scope the idempotency lookup to the resolved campaign group: the campaign
	// search is account-wide by name, so a same-name campaign under a DIFFERENT
	// (e.g. archived/replaced) group must NOT be treated as a match — otherwise a
	// new campaign is never created under the correct group. The lookup also refuses a
	// same-name campaign reporting a DIFFERENT objectiveType (LFXV2-2665): reusing it would
	// silently run the other bidding strategy.
	// A campaign found here is reused, and what LinkedIn reported about it (#722) is returned so the
	// result can say so: non-nil exactly when the campaign was found rather than created.
	existing, found, err := c.findCampaignInGroup(ctx, campaignsPath, name, groupID, bidding.objectiveType, bidding.optimizationTarget, campaignType, format, bidding.costType())
	if err != nil {
		return "", nil, false, err
	}
	if existing != "" {
		return existing, found, false, nil
	}

	// Re-derive the campaign's start JUST BEFORE this mutating POST, rather than
	// reusing the value computed by validateSchedule at the top of CreateCampaign.
	// For a today/past start, toMs returns now+startTimeBuffer; that value was
	// computed BEFORE the (worst-case ~5min) campaign-group lookup + group create +
	// (worst-case ~5min) campaign lookup ran, so by the time this POST fires the
	// preflight start could already be in the PAST — LinkedIn would reject the POST
	// and orphan the just-created ACTIVE group. Recomputing here guarantees the
	// start is `now + startTimeBuffer` at the moment of the mutation, independent of
	// how long the preceding lookups took. The endMs was validated up front (end is
	// a fixed calendar instant that does not drift) and threaded through unchanged.
	startMs, err := c.toMs(startDate, false)
	if err != nil {
		return "", nil, false, err
	}
	// Guard the recomputed start against the (fixed) end: a start nudged forward by
	// the buffer must still precede the end, or LinkedIn would reject the schedule
	// only after the group already exists. This can only trip for an end date very
	// close to now, but fail closed rather than POST an invalid schedule.
	if endMs <= startMs {
		return "", nil, false, fmt.Errorf("campaign start (now+%s buffer) is not before the end date — the run window is too short", startTimeBuffer)
	}

	var targeting map[string]any
	if custom != nil {
		targeting, err = c.buildCustomTargetingCriteria(custom, geoURNs, locationFacet)
	} else {
		targeting, err = c.buildTargetingCriteria(targetingProfile, geoURNs, jobFns, locationFacet)
	}
	if err != nil {
		return "", nil, false, err
	}

	// Budget as a decimal string, e.g. "100.00" — not micros. Mirrors toFixed(2).
	amount := strconv.FormatFloat(budgetUSD, 'f', 2, 64)
	budgetField := "dailyBudget"
	if lifetimeBudget {
		budgetField = "totalBudget"
	}

	body := map[string]any{
		"account":       accountURN(accountID),
		"campaignGroup": "urn:li:sponsoredCampaignGroup:" + groupID,
		"name":          name,
		"status":        "PAUSED",
		// SPONSORED_UPDATES, or TEXT_AD for a text create (#586, campaignTypeFor).
		"type": campaignType,
		// objectiveType, costType, optimizationTargetType and (manual only) unitCost come from
		// campaignBidding and are merged below: WEBSITE_VISIT + MAX_CLICK for automatic,
		// WEBSITE_CONVERSION + MAX_CONVERSION for automatic conversions (#582),
		// WEBSITE_CONVERSION + NONE + unitCost for manual, and WEBSITE_VISIT + NONE + unitCost for
		// manual traffic (#675). Before LFXV2-2665 this body sent
		// WEBSITE_CONVERSION, costType CPC and NO optimizationTargetType, which LinkedIn defaults
		// to NONE — manual bidding — with unitCost 0, under which "the campaign does not deliver".
		"locale":          map[string]any{"country": "US", "language": "en"},
		"politicalIntent": "NOT_POLITICAL",
		budgetField:       map[string]any{"amount": amount, "currencyCode": "USD"},
	}
	// offsiteDeliveryEnabled false keeps delivery on LinkedIn itself; true opts the campaign into
	// the LinkedIn Audience Network (placements on third-party sites). It is a media-buying
	// decision, so it is sent false unless the caller chose it (#667), and audienceExpansionEnabled
	// is sent only when chosen. See delivery_options.go.
	delivery.apply(body)
	// creativeSelection (#963) is sent only when the caller chose one; omitted, LinkedIn applies its
	// default. See creative_rotation.go.
	applyCreativeSelection(body, creativeSelection)
	runSchedule := map[string]any{"start": startMs, "end": endMs}
	body["runSchedule"] = runSchedule
	// A lifetime budget may also carry a daily cap (#584). dailyCap is ValidateDailyCap's wire
	// string, so it is set only beside a lifetime budget, at or under it. Both budgets together are
	// LinkedIn's "Use a Daily Budget and a Total Budget with a Continuous Schedule" option:
	// dailyBudget, totalBudget and runSchedule.start, with NO end (Create and Manage Campaigns,
	// Lifetime Pacing; since 2020 a total and a daily budget on a fixed schedule is not accepted
	// without it). The end moves to the campaign group, and LinkedIn serves under the more
	// restrictive of the group's and the campaign's schedules. The group is shared by the event's
	// campaigns, so CreateCampaign only gets here with a group ending exactly at endMs — created by
	// this call, or reused and ending there (widened to it if it ended earlier) — and
	// ensureCampaignGroupCoversEnd refuses any later widening of a group holding this campaign.
	// CreateCampaign holds eventGroupLocks from the group's find-or-create through this POST, so
	// within this process no other create of the event can widen the group between the check and
	// the campaign existing. What it cannot stop is a hand edit of the group's end in Campaign
	// Manager, or a widening from a create on ANOTHER replica in that window (LFXV2-2665). The
	// guard is Misha Rautela's, from her #584 branch.
	if dailyCap != "" && lifetimeBudget {
		body["dailyBudget"] = map[string]any{"amount": dailyCap, "currencyCode": "USD"}
		delete(runSchedule, "end")
	}
	// Merge the bidding fields, then the targetingCriteria block.
	for k, v := range bidding.fields {
		body[k] = v
	}
	if bidding.objectiveType != "" {
		body["objectiveType"] = bidding.objectiveType
	}
	// A document campaign's format is never sent: LinkedIn documents no campaign format for it and
	// takes the format from the first creative (#665, documents.go).
	if format != "" && format != campaignFormatDocument {
		body["format"] = format
	}
	for k, v := range targeting {
		body[k] = v
	}

	resp, err := c.doRequest(ctx, http.MethodPost, campaignsPath, body, nil, nil)
	if err != nil && custom == nil && eeaGroupsRefused(err) && sendsGroups(targeting) {
		// LinkedIn refused the profile's groups beside an EEA location (#696, eea_groups.go). A
		// definite 400 created nothing, so the same POST is resent once with the profile's
		// skills, job functions and exclusions but no groups. Custom targeting never gets here:
		// the caller chose its groups, so its refusal stays a definite failure.
		// The resend needs the profile's skills: without them a groups-only profile would go out
		// with no interest facet at all, a far broader paid audience than the profile names. That
		// profile keeps the definite failure, as caller targeting does.
		retry, rerr := c.buildProfileTargeting(targetingProfile, geoURNs, jobFns, locationFacet, true)
		if rerr != nil {
			return "", nil, false, rerr
		}
		if sendsSkills(retry) {
			for k, v := range retry {
				body[k] = v
			}
			groupsOmitted = true
			resp, err = c.doRequest(ctx, http.MethodPost, campaignsPath, body, nil, nil)
		}
	}
	if err != nil {
		return "", nil, groupsOmitted, err
	}
	if resp.ID == "" {
		// A 2xx with no id is a malformed SUCCESS: the campaign may exist but its id is
		// unreadable. Wrap as transportError so the caller classifies it as "may exist"
		// (UNCONFIRMED) rather than a definite failure. Mirrors the Meta client.
		return "", nil, groupsOmitted, &transportError{Method: http.MethodPost, Path: campaignsPath, Err: fmt.Errorf("campaign creation returned no ID")}
	}
	// Validate the EXTRACTED id, not just the raw field: a create response like
	// "urn:li:sponsoredCampaign:" passes the non-empty check above yet trailingID
	// returns "" (empty trailing segment). Returning "" here would let CreateCampaign
	// proceed to build the dark post + creative against "urn:li:sponsoredCampaign:",
	// leaving an orphaned post. The create response is malformed; abort before any
	// downstream resource is created. Wrap as transportError (2xx malformed success →
	// "may exist") for the same reason as the no-id case above.
	campaignID := trailingID(resp.ID.String())
	if campaignID == "" {
		return "", nil, groupsOmitted, &transportError{Method: http.MethodPost, Path: campaignsPath, Err: fmt.Errorf("campaign creation returned an ID %q with an empty trailing segment", resp.ID.String())}
	}
	return campaignID, nil, groupsOmitted, nil
}

// createDarkPost creates an unpublished-to-feed sponsored post
// (feedDistribution NONE) and returns its share URN. Mirrors createDarkPost().
//
// The post uses an article content block. The dark-post nature comes from
// distribution.feedDistribution = "NONE". description is the article description
// (empty sends "", as the TS did). callToAction, when set, is sent as
// contentCallToActionLabel with contentLandingPage = destURL, the page the button
// opens (#588); when empty neither field is sent, the shape the TS sent for every
// article ad. callToAction is trusted to have passed ValidateCallToAction in
// CreateCampaign.
//
// Unexported by design (see findOrCreateCampaignGroup): accountID is trusted to
// have passed resolveAccountID in CreateCampaign.
func (c *Client) createDarkPost(ctx context.Context, accountID, introText, headline, destURL, imageURN, description, callToAction string) (string, error) {
	author, err := c.orgURN(accountID)
	if err != nil {
		return "", err
	}

	// Normalize (trim + strip dashes) so the text sent matches what up-front
	// validation checked; bare stripDashes would leave surrounding whitespace.
	intro := normalizeCreativeText(introText)
	// LinkedIn single-image ad intro/primary (commentary) text is capped at 600
	// characters; the TS source truncates intro_text too. Truncate rune-safely so
	// a multi-byte rune is never split into invalid UTF-8.
	if len([]rune(intro)) > 600 {
		intro = truncateRunes(intro, 600)
	}
	head := normalizeCreativeText(headline)
	if len([]rune(head)) > 200 {
		head = truncateRunes(head, 200)
	}

	article := map[string]any{
		"source":      destURL,
		"title":       head,
		"description": normalizeDescription(description),
	}
	if imageURN != "" {
		article["thumbnail"] = imageURN
	}

	body := darkPostEnvelope(author, intro, accountID)
	body["content"] = map[string]any{"article": article}
	if callToAction != "" {
		body["contentCallToActionLabel"] = callToAction
		body["contentLandingPage"] = destURL
	}
	return c.postDarkPost(ctx, body)
}

// campaignFormatSingleVideo is the campaign format of a video Sponsored Content campaign (#586).
const campaignFormatSingleVideo = "SINGLE_VIDEO"

// darkPostEnvelope is every dark post's body except its content: an organization author,
// PUBLIC visibility with feedDistribution NONE (which is what makes it dark), PUBLISHED, and the
// sponsored account as adContext. The article and video posts add their own content.
func darkPostEnvelope(author, intro, accountID string) map[string]any {
	return map[string]any{
		"author":     author,
		"commentary": intro,
		"visibility": "PUBLIC",
		"distribution": map[string]any{
			"feedDistribution":               "NONE",
			"targetEntities":                 []any{},
			"thirdPartyDistributionChannels": []any{},
		},
		"lifecycleState": "PUBLISHED",
		"adContext":      map[string]any{"dscAdAccount": accountURN(accountID)},
	}
}

// postDarkPost POSTs a dark post body and returns its validated post URN.
func (c *Client) postDarkPost(ctx context.Context, body map[string]any) (string, error) {
	resp, err := c.doRequest(ctx, http.MethodPost, "posts", body, nil, nil)
	if err != nil {
		return "", err
	}
	if resp.ID == "" {
		// A 2xx with no id is a malformed SUCCESS: the dark post may exist but its id
		// is unreadable. A dark post has no reconciliation lookup, so wrap as
		// transportError → the caller reports UNCONFIRMED (may exist) rather than a
		// definite failure a retry would duplicate. Mirrors the Meta client.
		return "", &transportError{Method: http.MethodPost, Path: "posts", Err: fmt.Errorf("dark post creation returned no ID")}
	}
	// Validate the FULL returned URN shape, not just a non-empty trailing segment.
	// createCreative uses this value verbatim as content.reference, which LinkedIn
	// requires to be a full post URN (urn:li:share:<id> or urn:li:ugcPost:<id>). A
	// malformed 2xx like "urn:li:share:" (empty id), a bare "300" (no prefix), or a
	// wrong-type URN would pass a mere non-empty check, then create the dark post
	// and GUARANTEE the downstream creative fails — leaving an orphaned post. Reject
	// any value that isn't a well-formed share/ugcPost URN and wrap as transportError
	// (2xx malformed success → "may exist"), consistent with the empty-id case above.
	if !isValidPostURN(resp.ID.String()) {
		return "", &transportError{Method: http.MethodPost, Path: "posts", Err: fmt.Errorf("dark post creation returned an ID %q that is not a valid urn:li:share/ugcPost URN", resp.ID.String())}
	}
	return resp.ID.String(), nil
}

// postURNRe matches a full LinkedIn post URN usable as a creative's
// content.reference: urn:li:share:<id> or urn:li:ugcPost:<id>, where <id> is a
// non-empty run of digits (LinkedIn post ids are numeric).
var postURNRe = regexp.MustCompile(`^urn:li:(share|ugcPost):\d+$`)

// isValidPostURN reports whether raw is a well-formed share/ugcPost post URN.
func isValidPostURN(raw string) bool {
	return postURNRe.MatchString(raw)
}

// buildCampaignName composes the 8-segment campaign name the data pipeline (lf-dbt
// parse_campaign_name) parses positionally:
// Program | Event | Region | Objective | Targeting | Ad Format | Project | Funnel. eventName and
// project arrive trimmed and pipe-stripped from CreateCampaign.
//
// lf-dbt reads every segment of an 8-segment name BY POSITION and stores it as-is (its substring
// parsers are only fallbacks for other names), so each segment must already be the vocabulary
// word. Since #587 two segments are:
//   - Region (3) is the campaign's region (linkedinRegion: NA, EMEA, APAC, India, LATAM, or Global;
//     from the first target's URN, else its location name, linkedinLabelRegion), as the Meta and
//     Reddit names have it, where the literal "LinkedIn" was stored as the region.
//   - Targeting (5) is "Retargeting" for a retargeting campaign (targetingSegment), where
//     "Prospecting retargeting" was stored as the targeting value.
//
// The Region segment comes from the request's geo targets, not the claimed row, so a retry whose
// first resolved geo maps to a different region composes a different name and is not reused by
// it — the same as a retry that changes the bidding objective (the Objective segment).
//
// The stage, tactic and slot tokens still change only the Targeting and Funnel segments; they
// never become a segment of their own, and never touch the Event (2) or Project (7) segments the
// pipeline joins on (the Event segment carries the edition year since #721, as the convention's
// base name already does, "KubeCon NA 2025"). A campaign created under the earlier shape is still
// found on a retry: CreateCampaign falls back to legacyCampaignName.
//
// Since #721 the Event segment carries the edition year when the event name names none
// (editionEventName), so two editions of one event never share a campaign name. In a chosen
// campaign group (#1066) the name ends with " | <brief short id>".
func buildCampaignName(eventName, nameObjective, project string, in CampaignInput) string {
	funnel := "MoFU"
	if st := nameToken(in.StageToken); st != "" {
		funnel = st
	}
	name := fmt.Sprintf("Events | %s | %s | %s | %s | %s | %s | %s", editionEventName(eventName, in.EditionYear), linkedinRegion(in.GeoTargets), nameObjective, targetingSegment(in.Tactic, in.SlotToken), adFormatNameSegment(in), project, funnel)
	// A chosen campaign group (#1066) carries no brief id, unlike the event's own group, so the
	// campaign name ends with it: another brief's campaign there is never found by name, and every
	// URL tagged from this name (carousel cards included) carries it too. CreateCampaign refuses a
	// chosen group without a brief id.
	if strings.TrimSpace(in.CampaignGroupID) != "" {
		if short := briefShortID(in.BriefID); short != "" {
			name += " | " + short
		}
	}
	return name
}

// legacyCampaignName is the name buildCampaignName composed before #587, byte for byte: Region
// "LinkedIn", and the tactic appended to "Prospecting". CreateCampaign looks it up in a reused
// campaign group so a campaign created before the change is reused on a retry, not duplicated.
func legacyCampaignName(eventName, nameObjective, project string, in CampaignInput) string {
	funnel := "MoFU"
	if st := nameToken(in.StageToken); st != "" {
		funnel = st
	}
	targeting := "Prospecting"
	for _, p := range []string{in.Tactic, in.SlotToken} {
		if p = nameToken(p); p != "" {
			targeting += " " + p
		}
	}
	return fmt.Sprintf("Events | %s | LinkedIn | %s | %s | Static | %s | %s", eventName, nameObjective, targeting, project, funnel)
}

// targetingSegment composes the Targeting segment (#587): "Retargeting" for the retargeting
// tactic, otherwise "Prospecting" with any other tactic appended ("Prospecting lookalike"); a
// later slot's token is appended to either ("Retargeting #2"). lf-dbt reads an 8-segment name by
// position and stores this segment as-is, so it must already carry the vocabulary word.
func targetingSegment(tactic, slot string) string {
	segment := "Prospecting"
	if t := nameToken(tactic); strings.EqualFold(t, "retargeting") {
		segment = "Retargeting"
	} else if t != "" {
		segment += " " + t
	}
	if s := nameToken(slot); s != "" {
		segment += " " + s
	}
	return segment
}

// linkedinGeoCountry maps the geo URNs this package resolves (geoResolveMap) to their ISO country
// code, whose region comes from the country table Meta and Reddit share (nameregion, #726), so all
// three platforms report one region per country.
var linkedinGeoCountry = map[string]string{
	"urn:li:geo:103644278": "US", // United States
	"urn:li:geo:101282230": "DE", // Germany
	"urn:li:geo:101165590": "GB", // United Kingdom
	"urn:li:geo:102713980": "IN", // India
	"urn:li:geo:101355337": "JP", // Japan
	"urn:li:geo:102454443": "SG", // Singapore
	"urn:li:geo:105149562": "KR", // South Korea
	"urn:li:geo:101452733": "AU", // Australia
	"urn:li:geo:104441761": "TW", // Taiwan
	"urn:li:geo:103291313": "HK", // Hong Kong
}

// linkedinRegion is the Region segment (#587): the region of the first geo target that carries a
// URN — the first one the campaign actually targets, since CreateCampaign drops a target the
// resolver left without one. Unlike Meta and Reddit, which since #726 pass over a country the
// nameregion table does not list (nameregion.OfCodes), only that first target decides, as since #720.
// Its URN is looked up in linkedinGeoCountry first; a URN outside it (any country or city picked
// from LinkedIn's location search) is named from its LinkedIn location name instead (#720,
// linkedinLabelRegion), so a Spain or Madrid target is EMEA rather than Global. "Global" when
// there is no such target or neither lookup knows it.
func linkedinRegion(geo []GeoTarget) string {
	for _, g := range geo {
		urn := strings.TrimSpace(g.URN)
		if urn == "" {
			continue
		}
		if code, ok := linkedinGeoCountry[urn]; ok {
			if r, ok := nameregion.OfCode(code); ok {
				return r
			}
		}
		return linkedinLabelRegion(g.Label)
	}
	return nameregion.Global
}

// nameToken trims and pipe-strips one label token, so it can never add a name segment.
func nameToken(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "|", "-"))
}

// createCreative creates a DRAFT creative referencing a share URN and returns
// its ID. Mirrors createCreative().
//
// Unexported by design (see findOrCreateCampaignGroup): accountID is trusted to
// have passed resolveAccountID in CreateCampaign.
func (c *Client) createCreative(ctx context.Context, accountID, campaignID, shareURN, adName string, leadGen *LeadGen) (string, error) {
	return c.postCreative(ctx, accountID, campaignID, map[string]any{"reference": shareURN}, adName, leadGen)
}

// postCreative POSTs a DRAFT creative with the given content block — {"reference": <post>} for an
// article, image, video or carousel post, {"documentAd": {"reference": <post>}} for a document
// (#665) — and returns its URN. createCreative's contract applies to both.
func (c *Client) postCreative(ctx context.Context, accountID, campaignID string, content map[string]any, adName string, leadGen *LeadGen) (string, error) {
	body := map[string]any{
		"campaign":       "urn:li:sponsoredCampaign:" + campaignID,
		"intendedStatus": "DRAFT",
		"content":        content,
	}
	// A lead generation creative's button opens the form (#664). It can be set only while the
	// creative is DRAFT, which is how every creative here is created.
	if leadGen != nil {
		body["leadgenCallToAction"] = leadGen.leadgenCallToAction()
	}
	if adName != "" {
		if len([]rune(adName)) > 255 {
			adName = truncateRunes(adName, 255)
		}
		body["name"] = adName
	}

	resp, err := c.doRequest(ctx, http.MethodPost, fmt.Sprintf("adAccounts/%s/creatives", accountID), body, nil, nil)
	if err != nil {
		return "", err
	}
	creativesPath := fmt.Sprintf("adAccounts/%s/creatives", accountID)
	// The returned id is what later steps act on (a boost reads that creative back to check its
	// author, #673), so a body encoding/json would read loosely (a repeated or case-folded id
	// key, malformed UTF-8) is not trusted: the creative may exist, but which one is unknown, so
	// it is UNCONFIRMED like any malformed 2xx. An empty body (the id in x-restli-id) has nothing
	// to check.
	if len(bytes.TrimSpace(resp.raw)) > 0 {
		if err := identityjson.Check(resp.raw); err != nil {
			return "", &transportError{Method: http.MethodPost, Path: creativesPath, Err: fmt.Errorf("creative creation returned a body that could not be trusted: %w", err)}
		}
	}
	if resp.ID == "" {
		// A 2xx with no id is a malformed SUCCESS: the creative may exist but its id is
		// unreadable. A creative has no reconciliation lookup, so wrap as
		// transportError → the caller reports UNCONFIRMED (may exist) rather than a
		// definite failure a retry would duplicate. Mirrors the Meta client.
		return "", &transportError{Method: http.MethodPost, Path: creativesPath, Err: fmt.Errorf("creative creation returned no ID")}
	}
	// Reject a malformed URN with an empty trailing segment (e.g.
	// "urn:li:sponsoredCreative:") that passes the non-empty check but carries no
	// id, mirroring the group/campaign creates. Wrap as transportError (2xx malformed
	// success → "may exist") as above.
	if trailingID(resp.ID.String()) == "" {
		return "", &transportError{Method: http.MethodPost, Path: creativesPath, Err: fmt.Errorf("creative creation returned an ID %q with an empty trailing segment", resp.ID.String())}
	}
	return resp.ID.String(), nil
}

// ---------------------------------------------------------------------------
// UTM helper
// ---------------------------------------------------------------------------

// BuildUTMURL appends LinkedIn UTM params to baseURL for a given variant.
// Mirrors buildLinkedInUtmUrl().
//
// The URL is parsed so UTM params merge into the query and the fragment stays at
// the end: naive string concatenation on "https://x.org/reg#tickets" would yield
// "https://x.org/reg#tickets?utm_..." (query inside the fragment, which browsers
// drop). Any existing query params are preserved.
//
// Mirroring the TS source, a single trailing slash is stripped from the path
// before the UTM query is appended (so ".../reg/" becomes ".../reg?utm_...").
// The strip operates on the escaped path so an encoded "%2F" is not corrupted,
// and it only removes a literal, unencoded trailing "/". Query and fragment are
// preserved.
func BuildUTMURL(baseURL, hsToken, campaignName string, variantIndex int) string {
	return buildUTMURLWithContent(baseURL, hsToken, campaignName, fmt.Sprintf("variant-%d", variantIndex))
}

// buildUTMURLWithContent is BuildUTMURL with the utm_content value given: "variant-<n>" for a
// variant, "card-<k>" for a carousel card (#665).
func buildUTMURLWithContent(baseURL, hsToken, campaignName, content string) string {
	term := utm.CampaignNameTerm(campaignName)

	u, err := url.Parse(baseURL)
	if err != nil {
		// Fall back to concatenation if the URL is unparseable; better a slightly
		// malformed URL than dropping the UTM params entirely.
		trimmed := strings.TrimRight(baseURL, "/")
		sep := "?"
		if strings.Contains(baseURL, "?") {
			sep = "&"
		}
		return trimmed + sep + utm.EncodeQuery(utmValues(hsToken, term, content), hsToken)
	}

	// Strip one literal trailing slash from the path, mirroring the TS source.
	// Operate on EscapedPath so an encoded "%2F" (which is NOT a real path
	// separator) is preserved rather than being treated as a strippable slash.
	if esc := u.EscapedPath(); strings.HasSuffix(esc, "/") {
		trimmed := esc[:len(esc)-1]
		// Re-decode into Path/RawPath so the URL re-marshals consistently.
		if decoded, derr := url.PathUnescape(trimmed); derr == nil {
			u.Path = decoded
			u.RawPath = trimmed
		}
	}

	q := u.Query()
	for k, vals := range utmValues(hsToken, term, content) {
		for _, val := range vals {
			q.Set(k, val)
		}
	}
	// utm.EncodeQuery writes the HubSpot token as sent rather than through
	// Encode, which would escape its own escapes a second time (#734). Without a token it is
	// exactly q.Encode().
	u.RawQuery = utm.EncodeQuery(q, hsToken)
	return u.String()
}

// utmValues builds the LinkedIn UTM query parameters.
func utmValues(hsToken, term, content string) url.Values {
	v := url.Values{}
	v.Set("utm_source", "linkedin")
	v.Set("utm_medium", "paid-social")
	if hsToken != "" {
		v.Set("utm_campaign", hsToken)
	}
	v.Set("utm_term", term)
	v.Set("utm_content", content)
	return v
}

// truncateRunes returns at most n runes of s, never splitting a multi-byte rune
// (byte-slicing would corrupt non-ASCII text into invalid UTF-8 that json.Marshal
// replaces with U+FFFD). Mirrors the TS substring behavior.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// normalizeCreativeText applies the same normalization createDarkPost/createCreative
// perform on a variant's user-supplied text before it is sent to LinkedIn: trim
// surrounding whitespace, then collapse em/en dashes to commas (stripDashes).
// CreateCampaign uses it to validate up front that a mandatory field does not
// normalize to empty, so a variant that LinkedIn would reject (e.g. a
// whitespace-only or dash-only headline) is caught before the first mutating POST
// rather than after the campaign group and campaign already exist.
func normalizeCreativeText(text string) string {
	return strings.TrimSpace(stripDashes(strings.TrimSpace(text)))
}

// stripDashes normalizes em/en dashes to commas. Mirrors the TS stripDashes.
func stripDashes(text string) string {
	// " — "/" – " (with surrounding spaces) -> ", "
	text = strings.ReplaceAll(text, " — ", ", ")
	text = strings.ReplaceAll(text, " – ", ", ")
	// bare em/en dashes -> ", "
	text = strings.ReplaceAll(text, "—", ", ")
	text = strings.ReplaceAll(text, "–", ", ")
	// trim a leading or trailing ", "
	text = strings.TrimPrefix(text, ", ")
	text = strings.TrimSuffix(text, ", ")
	return text
}

// ---------------------------------------------------------------------------
// Orchestration
// ---------------------------------------------------------------------------

// validatePrerequisites probes runtime-config-dependent lookups before any
// side-effecting call, so a config gap can't leave orphan LinkedIn artifacts.
// Mirrors validateLinkedInPrerequisites().
//
// Beyond confirming the targeting profile EXISTS, it validates that the resolved
// profile actually yields usable targeting — i.e. that the FINAL assembled
// targeting criteria would be non-empty. Mirroring the TS source, an empty
// skills/groups config is acceptable AS LONG AS the resulting include criteria
// is non-empty: buildTargetingCriteria always adds a jobFunctions clause (the
// default three, or the caller's non-empty list), so a profile with empty skills
// AND groups still yields real targeting (locations AND jobFunctions) and is accepted. The rejection
// keys off the ASSEMBLED include facets being empty, not merely off skills/groups
// being empty. Because jobFunctions is always present, a config-only-blank
// skills/groups profile is accepted, exactly as the TS does.
//
// The "custom" profile aliases "cloud-native": both are normalized to the same
// lookup and evaluated identically. validatePrerequisites REQUIRES the resolved
// profile to EXIST (it errors when absent, exactly like any other profile). The
// non-empty-criteria check keys on the normalized profile (after custom ->
// cloud-native aliasing) plus the always-present jobFunctions, so custom and
// cloud-native are provably equivalent here: both are accepted when jobFunctions
// keep the criteria non-empty, and both are rejected only if the assembled
// criteria would be truly empty. (The lower-level buildTargetingCriteria
// additionally tolerates the aliased profile being absent, but that branch is
// unreachable via this public flow, which fails closed here first.)
func (c *Client) validatePrerequisites(accountID, profile string) error {
	if _, err := c.orgURN(accountID); err != nil {
		return err
	}
	lookup := profile
	if profile == "custom" {
		lookup = "cloud-native"
	}
	for i := range c.cfg.TargetingProfiles {
		p := &c.cfg.TargetingProfiles[i]
		if p.ID != lookup {
			continue
		}
		// Profile found: require the FINAL assembled include targeting criteria to be
		// non-empty. Count only NON-BLANK skill/group entries — a config-supplied
		// slice can contain blank strings (e.g. []string{""} or {"  "}) that are not
		// usable facets and are dropped by buildTargetingCriteria before the wire —
		// then add the always-present default jobFunctions that buildTargetingCriteria
		// sends as their own include clause (a caller's list is non-empty too). Mirroring
		// the TS source, empty skills AND groups is acceptable so long as the
		// assembled criteria is non-empty: because jobFunctions is always non-empty,
		// the include criteria is never empty and such a profile is ACCEPTED. Only a
		// truly-empty assembled criteria (no skills, no groups, AND no jobFunctions)
		// is rejected.
		//
		// This check operates on the NORMALIZED profile (the resolved lookup after
		// custom->cloud-native aliasing) plus the shared jobFunctions, so it does NOT
		// special-case the ORIGINAL name: custom and cloud-native resolve to the same
		// lookup and the same TargetingProfileConfig (p) and are evaluated
		// identically. Both are accepted when jobFunctions keep the criteria
		// non-empty; both are rejected only if the assembled criteria would be truly
		// empty. (Absence of the aliased profile is still enforced in the not-found
		// branch below for both names.)
		assembledIncludeFacets := len(nonBlankFacets(p.Skills)) + len(nonBlankFacets(p.Groups)) + len(nonBlankFacets(jobFunctions))
		if assembledIncludeFacets == 0 {
			return fmt.Errorf("LinkedIn targeting profile %s would yield empty targeting criteria (no skills, groups, or job functions) — refusing to create a campaign with no targeting", domain.CallerValue(lookup))
		}
		// Validate facet URN shapes up front (skills, groups, employer exclusions),
		// so a malformed value fails here rather than after the campaign group is
		// created inside buildTargetingCriteria.
		if _, err := validFacets("skills", p.Skills); err != nil {
			return err
		}
		if _, err := validFacets("groups", p.Groups); err != nil {
			return err
		}
		if _, err := validFacets("employer-exclusions", c.cfg.EmployerExclusions); err != nil {
			return err
		}
		return nil
	}
	// Not found. Matching the TS validateLinkedInPrerequisites contract, the
	// aliased "cloud-native" profile must exist even for "custom" here — only the
	// lower-level builder tolerates its absence. So do NOT special-case custom:
	// require the (aliased) profile to be present in the runtime config.
	return fmt.Errorf("LinkedIn targeting profile %s not found in runtime config — refusing to start campaign creation", domain.CallerValue(lookup))
}

// validateRegistrationURL rejects a registration URL before any permanent
// resource is created. LinkedIn's ad API only surfaces a bad landing-page URL
// AFTER the campaign group and campaign already exist, orphaning them; catching
// it up front keeps CreateCampaign side-effect-free on invalid input. The URL
// must parse, be absolute, and use an http/https scheme.
func validateRegistrationURL(raw string) error {
	return validateLandingURL(raw, "registration URL")
}

// validateLandingURL holds validateRegistrationURL's rules for any landing page; what names the
// URL in each refusal ("registration URL", or a carousel card's destinationUrl, #665), and no
// refusal quotes the URL.
func validateLandingURL(raw, what string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%s is required", what)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		// Do NOT echo the raw/trimmed URL (nor wrap the *url.Error, which embeds the
		// full raw URL in its own message): the caller URL can carry secrets in its
		// userinfo or query string, and this error is logged/persisted. Report a
		// generic message. Mirrors the Reddit client (validateRegistrationURL), which
		// never surfaces the raw URL.
		return fmt.Errorf("%s is not a valid URL", what)
	}
	// Require a real host: url.Parse accepts "https://:443/path" (Host=":443")
	// where Hostname() is empty, so check Hostname() not just Host.
	if !u.IsAbs() || u.Hostname() == "" {
		return fmt.Errorf("%s must be absolute (include scheme and host)", what)
	}
	// url.Parse does NOT validate percent-encoding in the query. A URL like
	// ".../reg?ticket=%zz" parses fine here, but u.Query() (used by BuildUTMURL)
	// silently DROPS the malformed pair, so the paid ad would be created with a
	// different destination than the caller supplied. Reject a malformed query up
	// front, before any mutating call. Mirrors the Reddit client.
	if _, qerr := url.ParseQuery(u.RawQuery); qerr != nil {
		return fmt.Errorf("%s has a malformed query string", what)
	}
	// Reject embedded userinfo (user[:password]@host): an ad destination never
	// needs URL credentials, and BuildUTMURL would otherwise forward the password
	// to LinkedIn and echo it downstream, leaking it. Mirrors the Reddit client.
	if u.User != nil {
		return fmt.Errorf("%s must not contain embedded credentials (userinfo)", what)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	default:
		// Do NOT echo the raw URL or the scheme value (a bespoke scheme could itself
		// reflect caller material); report a generic message.
		return fmt.Errorf("%s must use an http or https scheme", what)
	}
}

// CreateCampaign runs the full campaign-creation flow: verify prerequisites,
// find/create the ACTIVE campaign group, create the PAUSED campaign, then for
// each variant create a dark post and a DRAFT creative. Mirrors
// executeLinkedInCampaignCreation().
//
// Intentional divergences from the TypeScript source. All of these make the
// contract stricter than the TS original in exactly one direction — they FAIL
// FAST, before the first mutating POST, rather than after the campaign group
// and/or campaign (permanent, paid resources) already exist. Failing before any
// permanent resource is created is the safer contract, so these are deliberate:
//   - Geo resolution is a pure, cache-only function: ResolveGeoTargets performs
//     NO network fallback and REPORTS names it could not resolve to the caller
//     (see ResolveGeoTargets) instead of dropping them silently; any unresolved
//     geo the caller still forwards (an empty-URN GeoTarget) is surfaced here as
//     a Step rather than silently narrowing the audience.
//   - An input whose geo targets ALL resolve to nothing (empty URN set) is
//     rejected up front. The TS source would proceed and create a campaign with
//     empty geo targeting; here that is refused before the first create POST so
//     no orphaned, un-targeted campaign is ever created.
//   - Up-front validation of budget (finite, > 0, and non-zero at 2dp),
//     registration URL, schedule (parseable/non-past/end-after-start), event
//     name, project, per-variant mandatory content, and a non-empty variant set
//     — each rejected before any POST rather than surfaced by LinkedIn only
//     after permanent resources exist.
//   - Transient/unexpected search failures during find-by-name idempotency
//     lookups are NOT swallowed (see findByName), so a duplicate is never
//     created off a hidden failure.
//
// Resumability limitation: creative creation is NOT idempotent, and neither is
// the per-variant dark-post/creative loop as a whole. Unlike the campaign group
// and campaign — which are found idempotently by name (see
// findOrCreateCampaignGroup / createSponsoredCampaign) — dark posts and creatives
// have NO name-based lookup and LinkedIn exposes no upsert primitive, so every
// CreateCampaign re-call RE-CREATES all dark posts and creatives, duplicating
// them. This is the same inherent client-level non-atomicity documented on
// findOrCreateCampaignGroup and createSponsoredCampaign. The client does NOT
// attempt per-creative idempotency. A PLANNED orchestrator per-(brief, platform)
// single-flight claim (LFXV2-2665) is intended to be the authoritative dedup so
// the creative loop isn't re-executed against an already-populated campaign, but
// that claim is NOT implemented/enforced yet — this client provides no dedup
// guarantee of its own. Until it lands, a caller must serialize CreateCampaign
// per (brief, platform) itself to avoid duplicate dark posts/creatives.
//
// If a later variant fails after earlier ones succeeded, the group and campaign
// are found (idempotent by name) on a retry, but each already-created dark post is
// recreated because dark posts have no name-based lookup — a blind retry would
// duplicate the surviving creatives. To keep the caller from retrying blindly,
// a mid-variant failure returns an error that states how many variants
// succeeded versus failed AND still returns a *CampaignResult carrying the
// group/campaign IDs and the steps completed so far (including the created
// creatives). Callers should inspect the partial result rather than re-invoking
// CreateCampaign unchanged. A full idempotent-resume implementation is out of
// scope for this fix.
func (c *Client) CreateCampaign(ctx context.Context, in CampaignInput) (*CampaignResult, error) {
	// Fail fast on a missing or malformed token rather than sending an invalid
	// "Authorization: Bearer <...>" and getting a less actionable API error after
	// network round-trips. A bearer token cannot contain surrounding whitespace,
	// so a padded value (e.g. " token ") is a configuration error, not something
	// to silently trim — reject it explicitly.
	// A connection that CAN refresh needs no access token up front — the refresh
	// exchange mints one. Only a connection with neither is unusable.
	if err := c.validateCredentialShape(); err != nil {
		return nil, err
	}

	// The refusals from here to the first findOrCreateCampaignGroup call are raised before any
	// LinkedIn request and are service-authored (runtime config, caller config scalars, this
	// client's own limits), so they are marked operator-safe for the async create job (issue
	// #208). The credential-shape check above and the registration-URL check below are NOT:
	// the first is about credential material and the second can quote a URL.
	accountID, err := c.resolveAccountID(in.AdAccountID)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}

	// Caller targeting (#552) replaces the profile, so the profile prerequisites are not read;
	// the org and the configured employer exclusions still are, since both still reach the wire.
	var targeting *Targeting
	var jobFns []string
	// The location facet (#837): locations by default, profileLocations as asked, never both.
	locationFacet, err := ValidateLocationFacet(in.LocationFacet)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	if in.Targeting != nil {
		if in.JobFunctions != nil {
			return nil, domain.WrapPreflightRefusal(targetingInvalid("jobFunctions is not read with targeting; put them in a targeting clause instead"))
		}
		if targeting, err = ValidateTargeting(in.Targeting, c.cfg.EmployerExclusions); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		if _, err := c.orgURN(accountID); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
	} else {
		if jobFns, err = ValidateJobFunctions(in.JobFunctions); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		if err := c.validatePrerequisites(accountID, in.TargetingProfile); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
	}

	// EventName is semantically required: it is the sole distinguishing token in
	// both the campaign-group name ("Events | <EventName> | <Project>") and the
	// campaign name, so an empty or whitespace-only value collapses every campaign
	// to the same idempotency key (e.g. "Events |  | TLF"). Reject it up front,
	// before any POST that would create a permanent, mislabeled resource.
	//
	// Trim ONCE here and use the trimmed value everywhere downstream (group name,
	// campaign name, ad name / idempotency keys): validating a trimmed value but
	// then building resources from the original untrimmed field let a value like
	// "  KubeCon  " pass validation yet produce resources with leading/trailing
	// whitespace and an inconsistent idempotency key.
	eventName := normalizeEventName(in.EventName)
	if eventName == "" {
		return nil, domain.PreflightRefusalf("event name is required and must not be empty or whitespace-only")
	}
	// The campaign-group/campaign names are pipe-delimited ("Events | <name> | ..."),
	// so a caller value containing "|" would inject extra fields and corrupt the
	// naming schema / project attribution and name-based idempotency. Replace "|"
	// with "-" before composing names, matching the other platform clients.

	// Trim the registration URL ONCE up front and use the trimmed value both for
	// validation and everywhere downstream (BuildUTMURL). Validating a trimmed
	// value but then building the UTM URL from the original untrimmed field let a
	// value with surrounding whitespace pass validation yet produce a malformed
	// UTM URL (embedded spaces).
	reg := strings.TrimSpace(in.RegistrationURL)

	// Validate the registration URL BEFORE any POST so an empty/relative/malformed
	// URL is rejected up front rather than after the campaign group and campaign
	// (permanent resources) already exist.
	//
	// A document create (#665) is the exception: its post carries the PDF and no landing page, and
	// a gated one opens a Lead Gen Form, so nothing reads the registration URL and a brief without
	// one may still run a document ad. Every other format sends it (an article link, a text ad's or a
	// video's landing page, a carousel card's default destination), so it stays required there.
	if f, ferr := NormalizeFormat(in.Format); ferr != nil || f != FormatDocument {
		if err := validateRegistrationURL(reg); err != nil {
			return nil, err
		}
	}

	// Validate the budget BEFORE any POST. BudgetUSD is formatted straight into
	// the campaign body, so a non-positive, NaN, or Inf value would otherwise be
	// rejected by LinkedIn only AFTER the campaign group (a permanent resource)
	// already exists, orphaning it.
	//
	// Every rule — finite, positive, non-zero at wire precision, and LinkedIn's
	// $10 daily / $100 lifetime minimums checked against the ROUNDED wire value —
	// now lives in ValidateBudgetAmount, which the budget-WRITE path calls too.
	// Sharing it is what makes it impossible to EDIT a campaign to an amount this
	// path would have refused to CREATE it with. The rules and their error texts
	// are unchanged by the extraction.
	if _, _, err := ValidateBudgetAmount(in.BudgetUSD, in.LifetimeBudget); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	// The optional daily cap (#584), checked here for the same reason: an amount LinkedIn would
	// refuse must be refused before the campaign group exists. Its wire string is what is sent.
	dailyCap := ""
	if in.DailyCapUSD != 0 {
		if dailyCap, err = ValidateDailyCap(in.DailyCapUSD, in.BudgetUSD, in.LifetimeBudget); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
	}
	// The bidding fields, resolved BEFORE any POST: a manual bid that is not a whole number of cents
	// is refused here, with nothing created, rather than after the campaign group exists. The plan
	// also decides the objective and the campaign name's Objective segment.
	// A document create's objective (#665): ENGAGEMENT by default, LEAD_GENERATION as asked, and
	// nothing else. ENGAGEMENT for an image, video or carousel create (#836) is "Engagement
	// clicks" (MAX_CLICK, automatic, no target cost) and refused for text and boost (engagement.go).
	normFormat, _ := NormalizeFormat(in.Format)
	var bidding campaignBiddingPlan
	if in.Objective, bidding, err = createBidding(normFormat, in.Objective, in.AwarenessGoal, isVideoInput(in), in.ManualCPCBid, in.TargetCost); err != nil {
		return nil, err
	}
	// More bidding (#1014): manual CPM and cost cap, then LinkedIn's allowable combinations and a
	// non-zero unitCost on every plan, all before any POST.
	if bidding, err = withManualCostType(bidding, in.ManualCostType, normFormat); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	if bidding, err = withCostCap(bidding, in.CostCap); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	if err := checkBiddingCombination(bidding); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}

	// Conversion rule ids (#552), checked before any POST like the bid.
	conversions, err := ValidateConversions(in.Conversions)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	// MAX_CONVERSION (#582) "must have a conversion associated with it to be activated": refused
	// before any POST without one, so this service never creates a campaign that cannot run.
	if bidding.optimizationTarget == OptimizationTargetMaxConversion && len(conversions) == 0 {
		return nil, domain.WrapPreflightRefusal(ErrAutomaticConversionsNeedConversion)
	}

	// The format (#586), resolved before any POST. A text create needs a manual bid (LinkedIn
	// offers Text Ads no automated bidding), its own creatives and no single-image variants; a
	// single-image create takes no text ads. Every sentence here is service-authored.
	format, err := NormalizeFormat(in.Format)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	in.Format = format
	// Delivery options (#667): the Audience Network is refused on a Text Ad campaign here, before
	// the first POST, rather than by LinkedIn after the campaign group exists.
	if err := ValidateDeliveryOptions(in.DeliveryOptions, format); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	// Creative rotation (#963): a value LinkedIn does not document is refused before the first POST.
	if err := ValidateCreativeSelection(in.CreativeSelection); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	// Lead generation (#664): the form, its label, and what a lead gen campaign cannot be (text,
	// the Audience Network, a post-level call to action), before the first POST.
	if in.LeadGen, err = ValidateLeadGen(in.LeadGen, bidding.objectiveType, format, in.DeliveryOptions, in.Variants); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	if format == FormatText {
		if in.ManualCPCBid == 0 {
			return nil, domain.WrapPreflightRefusal(errTextNeedsManualBid())
		}
		if len(in.Variants) > 0 {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: a text create takes its creatives from textAds, not variants", ErrFormatInvalid))
		}
		if err := ValidateTextAds(in.TextAds); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		for i, ad := range in.TextAds {
			if ad.ImageAssetID == "" {
				continue
			}
			img, ok := in.Images[ad.ImageAssetID]
			if !ok {
				return nil, domain.PreflightRefusalf("text ad %d names stored image asset %s, which was not supplied", i+1, domain.CallerValue(ad.ImageAssetID))
			}
			if err := ValidateTextAdImage(img); err != nil {
				return nil, domain.WrapPreflightRefusal(fmt.Errorf("text ad %d image asset %s: %w", i+1, domain.CallerValue(ad.ImageAssetID), err))
			}
		}
	} else if len(in.TextAds) > 0 {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: textAds are accepted only with format %q", ErrFormatInvalid, FormatText))
	}
	// A carousel create (#665) takes its one creative from CarouselCards: every card an image
	// this create uploads, checked here against the carousel image rules before any POST.
	if format == FormatCarousel {
		if len(in.Variants) > 0 {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: a carousel create takes its creative from carouselCards, not variants", ErrFormatInvalid))
		}
		if err := ValidateCarousel(in.CarouselCards, in.CarouselIntroText); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		for i, card := range in.CarouselCards {
			img, ok := in.Images[card.ImageAssetID]
			if !ok {
				return nil, domain.PreflightRefusalf("carousel card %d names stored image asset %s, which was not supplied", i+1, domain.CallerValue(card.ImageAssetID))
			}
			if err := ValidateCarouselImage(img); err != nil {
				return nil, domain.WrapPreflightRefusal(fmt.Errorf("carousel card %d image asset %s: %w", i+1, domain.CallerValue(card.ImageAssetID), err))
			}
		}
	} else if len(in.CarouselCards) > 0 || in.CarouselIntroText != "" {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: carouselCards and carouselIntroText are accepted only with format %q", ErrFormatInvalid, FormatCarousel))
	}
	// A document create (#665) takes its one creative from the stored PDF, checked here before
	// any POST; its objective was resolved with the bidding above.
	if format == FormatDocument {
		if len(in.Variants) > 0 || len(in.CarouselCards) > 0 {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: a document create takes its creative from the document, not variants or carouselCards", ErrFormatInvalid))
		}
		if err := ValidateDocumentFields(in.DocumentAssetID, in.DocumentTitle, in.DocumentIntroText); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		if in.Document == nil {
			return nil, domain.PreflightRefusalf("the document create names stored document asset %s, which was not supplied", domain.CallerValue(in.DocumentAssetID))
		}
		if err := ValidateDocument(*in.Document); err != nil {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("document asset %s: %w", domain.CallerValue(in.DocumentAssetID), err))
		}
	} else if in.Document != nil || in.DocumentAssetID != "" || in.DocumentTitle != "" || in.DocumentIntroText != "" {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: a document is accepted only with format %q", ErrFormatInvalid, FormatDocument))
	}
	// A boost (#673) sponsors one existing post: a well-formed post URN, and no creative of its
	// own to author. Whether LinkedIn will sponsor that post is read below, before any POST.
	if format == FormatBoost {
		if len(in.Variants) > 0 {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: a boost create sponsors boostPost and takes no variants", ErrFormatInvalid))
		}
		if err := ValidateBoostPostURN(in.BoostPost); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
	} else if in.BoostPost != "" {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: boostPost is accepted only with format %q", ErrFormatInvalid, FormatBoost))
	}

	// Refuse to create a campaign with no creatives: LinkedIn campaign-group and
	// campaign creation are permanent side effects, so an empty variant set would
	// leave an orphaned, un-adorned campaign upstream.
	if format == FormatSingleImage && len(in.Variants) == 0 {
		return nil, domain.PreflightRefusalf("at least one creative variant is required")
	}

	// Validate every variant's mandatory CONTENT up front, before any POST.
	// Checking only the NUMBER of variants (len > 0) let a variant whose Headline
	// or IntroText is empty / whitespace-only / dash-only slip through: those
	// fields are rejected by LinkedIn only AFTER the campaign group and campaign
	// (permanent resources) already exist, orphaning them. Normalize each field
	// exactly the way createDarkPost/createCreative will (trim + stripDashes) so a
	// value that normalizes to empty — e.g. a lone em dash "—" that stripDashes
	// collapses away — is caught here rather than upstream. Both the article
	// headline (title) and the primary/commentary text (introText) are required
	// for the article dark post, so both are validated.
	videoThumb := map[string]string{}    // video asset -> the thumbnail asset its variants name (#1044)
	videoCaptions := map[string]string{} // video asset -> the captions asset its variants name (#1068)
	for i, variant := range in.Variants {
		if err := validateVariantContent(i, variant, in); err != nil {
			return nil, err
		}
		// A stored thumbnail (#1044) belongs to the video upload, so it needs a video, and every
		// variant sharing that video must name the same one.
		if variant.ThumbnailAssetID != "" {
			if variant.VideoAssetID == "" {
				return nil, domain.PreflightRefusalf("variant-%d names a video thumbnail without a video; a thumbnail is only for a video variant", i+1)
			}
			img, ok := in.VideoThumbnails[variant.ThumbnailAssetID]
			if !ok {
				return nil, domain.PreflightRefusalf("variant-%d names stored thumbnail asset %s, which was not supplied", i+1, domain.CallerValue(variant.ThumbnailAssetID))
			}
			if err := ValidateVideoThumbnail(img); err != nil {
				return nil, domain.WrapPreflightRefusal(fmt.Errorf("variant-%d thumbnail asset %s: %w", i+1, domain.CallerValue(variant.ThumbnailAssetID), err))
			}
		}
		if variant.VideoAssetID != "" {
			if prev, ok := videoThumb[variant.VideoAssetID]; ok && prev != variant.ThumbnailAssetID {
				return nil, domain.PreflightRefusalf("variant-%d names video asset %s with a different thumbnail from an earlier variant; a video has one thumbnail, so variants sharing it must name the same one or none", i+1, domain.CallerValue(variant.VideoAssetID))
			}
			videoThumb[variant.VideoAssetID] = variant.ThumbnailAssetID
		}
		// Stored captions (#1068) belong to the video upload exactly as the thumbnail does.
		if variant.CaptionsAssetID != "" {
			if variant.VideoAssetID == "" {
				return nil, domain.PreflightRefusalf("variant-%d names video captions without a video; captions are only for a video variant", i+1)
			}
			capt, ok := in.VideoCaptions[variant.CaptionsAssetID]
			if !ok {
				return nil, domain.PreflightRefusalf("variant-%d names stored captions asset %s, which was not supplied", i+1, domain.CallerValue(variant.CaptionsAssetID))
			}
			if err := ValidateCaptionsSRT(capt.Data); err != nil {
				return nil, domain.WrapPreflightRefusal(fmt.Errorf("variant-%d captions asset %s: %w", i+1, domain.CallerValue(variant.CaptionsAssetID), err))
			}
		}
		if variant.VideoAssetID != "" {
			if prev, ok := videoCaptions[variant.VideoAssetID]; ok && prev != variant.CaptionsAssetID {
				return nil, domain.PreflightRefusalf("variant-%d names video asset %s with different captions from an earlier variant; a video has one caption file, so variants sharing it must name the same one or none", i+1, domain.CallerValue(variant.VideoAssetID))
			}
			videoCaptions[variant.VideoAssetID] = variant.CaptionsAssetID
		}
		if (variant.VideoAssetID != "") != isVideoInput(in) {
			return nil, domain.PreflightRefusalf("variant-%d mixes video and non-video variants; a LinkedIn video campaign (format SINGLE_VIDEO) takes only video creatives, so give every variant a videoAssetId or none", i+1)
		}
	}
	campaignFormat := ""
	if isVideoInput(in) {
		campaignFormat = campaignFormatSingleVideo
	}
	if format == FormatCarousel {
		campaignFormat = campaignFormatCarousel
	}
	// A document campaign is created without a format (documents.go); campaignFormatDocument is
	// what the reuse lookup expects LinkedIn to report for one.
	if format == FormatDocument {
		campaignFormat = campaignFormatDocument
	}

	// The optional call to action and creative name (#588, #589) are checked here too: an
	// unknown label is refused by LinkedIn only on the dark post, after the campaign exists.
	if err := ValidateVariantFields(in.Variants); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	if err := distinctCreativeNames(eventName, in.Variants); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}

	// Project is the campaign-name Project segment the data pipeline joins on for
	// foundation attribution. Require the caller's canonical LFX slug rather than
	// silently defaulting (a hardcoded default mis-attributes every non-TLF
	// campaign), matching the api-catalog contract and the twitter/reddit clients.
	// Trim once (a whitespace-only value is treated as empty and rejected), and
	// sanitize "|" -> "-" so it can't inject extra pipe-delimited name fields.
	project := strings.ReplaceAll(strings.TrimSpace(in.Project), "|", "-")
	if project == "" {
		return nil, domain.PreflightRefusalf("project is required: supply the canonical LFX project slug for the campaign name's Project segment")
	}

	steps := []string{}

	// Build the geo URN set and refuse to create anything with no usable geo
	// targeting BEFORE the first create POST. ResolveGeoTargets (the pure, cache-only
	// resolver the caller runs to build in.GeoTargets) reports names it could not
	// resolve to the caller rather than dropping them silently; an unresolved name
	// that the caller still forwards arrives here as a GeoTarget with an EMPTY URN.
	// Rather than silently narrow the audience, SURFACE each dropped (empty-URN) geo
	// as a Step (mirroring how the Meta client surfaces dropped geos), so the
	// narrowing is visible in the result. A caller passing only unresolved geos
	// arrives with an empty URN set; creating the group/campaign anyway (both
	// permanent side effects) would leave an orphaned campaign with empty geo
	// targeting, so that is refused below.
	geoURNs := make([]string, 0, len(in.GeoTargets))
	droppedGeos := make([]string, 0, len(in.GeoTargets))
	for _, g := range in.GeoTargets {
		if g.URN == "" {
			// Prefer the human-readable Label for the surfaced Step; fall back to a
			// placeholder when even the label is blank so the count is still visible.
			label := strings.TrimSpace(g.Label)
			if label == "" {
				label = "(unnamed)"
			}
			droppedGeos = append(droppedGeos, label)
			continue
		}
		// A non-empty URN isn't necessarily valid: GeoTarget is public input, so a
		// caller can pass a malformed URN. Reject it up front rather than sending an
		// invalid location to LinkedIn only after the campaign group is created.
		if !geoURNRE.MatchString(g.URN) {
			return nil, domain.PreflightRefusalf("invalid geo target URN %s: expected urn:li:geo:<id>", domain.CallerValue(g.URN))
		}
		geoURNs = append(geoURNs, g.URN)
	}
	if len(geoURNs) == 0 {
		return nil, domain.PreflightRefusalf("no usable geo targets: all supplied geos resolved to nothing — refusing to create a campaign with empty geo targeting")
	}
	if len(droppedGeos) > 0 {
		steps = append(steps, fmt.Sprintf("Geo targets not resolved (omitted from targeting — not in the resolver map): %s", strings.Join(droppedGeos, ", ")))
	}

	// Validate the schedule ONCE up front, before the first idempotency lookup or
	// POST, so a malformed/past/reversed date fails fast regardless of idempotency
	// state (the create helpers only reach toMs AFTER their find-existing lookups).
	// Only endMs is threaded onward: it is a fixed calendar instant that does not
	// drift. The START is NOT reused from this preflight — both the group create
	// (findOrCreateCampaignGroup) and the campaign create (createSponsoredCampaign)
	// RECOMPUTE their own now+startTimeBuffer start immediately before their POST,
	// because toMs is non-deterministic for a today/past start (a moving
	// now+startTimeBuffer) and the intervening find-existing lookups (each worst-case
	// ~5min) could otherwise push a once-computed start into the past by POST time.
	startMs, endMs, err := c.validateSchedule(in.StartDate, in.EndDate)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	// A lifetime budget on a fixed schedule must cover $10 for every day of the flight (#633),
	// or LinkedIn creates a campaign it will not activate. Checked against the schedule just
	// validated, before any POST. A capped lifetime budget (#584) runs on a continuous schedule
	// and sends its own dailyBudget, so it is exempt.
	if in.LifetimeBudget && dailyCap == "" {
		if err := ValidateFixedScheduleLifetime(in.BudgetUSD, startMs, endMs); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
	}

	groupName := campaignGroupName(eventName, project, in)
	// The Objective segment follows the bidding plan (LFXV2-2665): "Conversions" for a
	// WEBSITE_CONVERSION campaign, manual — the name every campaign had before — or automatic
	// MAX_CONVERSION (#582), and "Traffic" for a WEBSITE_VISIT one, automatic or (#675) manual. A retry of one can
	// never reuse a campaign of another bidding: findCampaignByNameInGroup refuses an objective
	// mismatch and a manual-vs-automated optimizationTargetType mismatch.
	//
	// The stage, tactic and slot tokens (multi-campaign cs-4) come from the claimed row; see
	// buildCampaignName. The 255-character check below covers the labelled name too, before any
	// request.
	campaignName := buildCampaignName(eventName, bidding.nameObjective, project, in)
	// LinkedIn limits campaign-group and campaign names to 255 characters. Validate
	// both generated names before the first create so an over-long event name/project
	// fails fast instead of after the group is created.
	if n := len([]rune(groupName)); n > maxNameLen {
		return nil, domain.PreflightRefusalf("campaign group name is %d characters, exceeds the %d-character limit; shorten the event name or project", n, maxNameLen)
	}
	if n := len([]rune(campaignName)); n > maxNameLen {
		return nil, domain.PreflightRefusalf("campaign name is %d characters, exceeds the %d-character limit; shorten the event name or project", n, maxNameLen)
	}

	// Each carousel card's tagged landing page (#665) is composed now, against the final campaign
	// name, so one over LinkedIn's length limit is refused before the campaign group exists.
	var carouselLanding []string
	if format == FormatCarousel {
		if carouselLanding, err = carouselLandingPages(in.CarouselCards, reg, in.HSToken, campaignName); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
	}

	// The lead gen form (#664) is read before the campaign group exists: a form of another
	// account, an archived one or a wrong id is refused with nothing created.
	if in.LeadGen != nil {
		if err := c.checkLeadForm(ctx, accountID, *in.LeadGen); err != nil {
			if errors.Is(err, ErrLeadGenInvalid) {
				return nil, domain.WrapPreflightRefusal(err)
			}
			return nil, fmt.Errorf("%w; nothing was created", err)
		}
	}

	// A chosen campaign group (#1066) is read and checked before anything is created: one of another
	// account, archived or removed, or starting after the campaign is refused with nothing created.
	// The lock below is then taken on the group's own name, the key every other create of that group
	// (and the end-date update, #873) takes, so a create choosing an event's group serializes with
	// that event's creates.
	chosenGroupID := ""
	if in.CampaignGroupID != "" {
		id, err := NormalizeCampaignGroupID(in.CampaignGroupID)
		if err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		// The event's own group carries the brief's short id, which keeps one brief's campaigns
		// from meeting another's by name (#721). A chosen group may hold any brief's campaigns, so
		// the campaign name carries that id instead (buildCampaignName); without a brief id nothing
		// would keep them apart, so the create is refused.
		if briefShortID(in.BriefID) == "" {
			return nil, domain.PreflightRefusalf("linkedInConfig.campaignGroupId needs the brief's id, which keeps this brief's campaigns apart from others in the chosen group; none was supplied, and nothing was created")
		}
		name, err := c.checkChosenCampaignGroup(ctx, accountID, id, startMs)
		if err != nil {
			if errors.Is(err, ErrCampaignGroupUnusable) {
				return nil, domain.WrapPreflightRefusal(err)
			}
			return nil, fmt.Errorf("%w; nothing was created", err)
		}
		chosenGroupID, groupName = id, name
	}

	// Hold the event's group from its find-or-create through the campaign POST (#584). Between a
	// create's group check and its campaign existing, another create of the same event could
	// otherwise widen the group: a daily-capped campaign has no end of its own, so a widening that
	// lands before it exists (its sibling search cannot see it yet) would let it serve to the new,
	// later end. Same-event creates in this process therefore run that span one at a time, and
	// the next one's sibling search sees the campaign. A group THIS create makes is covered too,
	// because the lock is taken before the group exists. A wait is bounded by ctx. Released as
	// soon as createSponsoredCampaign returns: the dark post and creatives do not touch the
	// group's schedule. A boost (#673) keeps it through finishBoost instead: its creative has a
	// natural key (the post), and a same-name create that reuses the campaign looks that creative
	// up, so the lookup and the POST must not interleave with another's or both would see no
	// creative and post two ads for one post. Other replicas are not covered (LFXV2-2665).
	releaseGroup, err := eventGroupLocks.acquire(ctx, c.baseURL+"\x00"+accountID+"\x00"+groupName)
	if err != nil {
		return nil, fmt.Errorf("campaign group %q: waiting for another create of this event was aborted before any LinkedIn write; nothing was created: %w", groupName, err)
	}
	groupHeld := true
	unlockGroup := func() {
		if groupHeld {
			groupHeld = false
			releaseGroup()
		}
	}
	defer unlockGroup()

	// A boost (#673) reads its post before the campaign group exists: a post LinkedIn would refuse
	// to sponsor from this account fails the creative POST only after the group and the campaign
	// exist. The read creates nothing, so any failure here returns (nil, err). It runs under the
	// group lock, after every local check, so a refused input costs no request. The post's
	// content also decides the campaign format (SINGLE_VIDEO for a video post). A connection that
	// cannot read posts (a 403) skips the checks and sends no format: LinkedIn infers it from the
	// creative, the creative POST decides whether the post can be sponsored, and finishBoost then
	// reads the creative back and refuses it unless orgURN authored the post (boostOrgURN and
	// boostPostChecked carry the outcome there).
	var boostOrgURN string
	var boostPostChecked bool
	if format == FormatBoost {
		orgURN, err := c.orgURN(accountID)
		if err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		var checked bool
		if campaignFormat, checked, err = c.verifyBoostPost(ctx, accountID, orgURN, in.BoostPost); err != nil {
			return nil, err
		}
		boostOrgURN, boostPostChecked = orgURN, checked
		if campaignFormat == campaignFormatSingleVideo {
			// The name was composed before the post was read: a video post's campaign is
			// SINGLE_VIDEO, so it gets its own name and never meets a non-video boost's campaign
			// by name. Re-checked against the limit, since the segment is longer.
			named := in
			named.boostVideoPost = true
			campaignName = buildCampaignName(eventName, bidding.nameObjective, project, named)
			if n := len([]rune(campaignName)); n > maxNameLen {
				return nil, domain.PreflightRefusalf("campaign name is %d characters, exceeds the %d-character limit; shorten the event name or project", n, maxNameLen)
			}
		}
		if checked {
			steps = append(steps, fmt.Sprintf("Boost post %s verified: published by %s, public, organic, sponsorable", in.BoostPost, orgURN))
		} else {
			steps = append(steps, fmt.Sprintf("Boost post %s not pre-checked: this connection cannot read posts (LinkedIn answered 403; it lacks r_organization_social), so LinkedIn decides at the creative whether the post can be sponsored, and the creative's author is checked once it exists; a video post gets no SINGLE_VIDEO format on this path, which is unverified", in.BoostPost))
		}
	}

	// A chosen group (#1066) is used as it is, never created: it is a reused group from here on, so
	// its end goes through ensureCampaignGroupCoversEnd below like any other.
	groupID, groupReused, err := chosenGroupID, true, error(nil)
	if chosenGroupID == "" {
		groupID, groupReused, err = c.findOrCreateCampaignGroup(ctx, accountID, groupName, in.StartDate, endMs)
	}
	if err != nil {
		// An AMBIGUOUS failure (transport/timeout after send, a 5xx, or an
		// undecodable 2xx) can occur AFTER LinkedIn committed the group create: the
		// possibly-created ACTIVE group carries the deterministic groupName, so report
		// an UNCONFIRMED outcome and a partial result carrying the name rather than a
		// definite failure that could let a retry duplicate it. On retry the group is
		// found idempotently by name (reconcile-by-name), so this is recoverable. A
		// clearly non-ambiguous error (a 4xx rejection, or a search error before the
		// create POST) means nothing was created — keep the plain (nil, err). Mirrors
		// the Meta client's createOutcomeAmbiguous handling.
		//
		// A CALLER cancellation that interrupts the in-flight group POST is NOT a clean
		// abort: once the request bytes reached LinkedIn, the server may commit the group
		// AFTER Do returns context.Canceled, so the outcome is OUTCOME-AMBIGUOUS. doRequest
		// wraps that context.Canceled as a transportError, so it flows through
		// createOutcomeAmbiguous → UNCONFIRMED below like any other ambiguous create — we
		// do NOT intercept it with a nil clean-abort. A cancellation BEFORE any POST
		// surfaces as the find lookup's plain (non-ambiguous) error and falls through to
		// the clean (nil, err). Mirrors the Reddit/Meta clients.
		if createOutcomeAmbiguous(err) {
			steps = append(steps, fmt.Sprintf("Campaign group creation outcome is UNCONFIRMED (timeout, server error, or an in-flight cancellation); an ACTIVE group %q may exist — verify by name in Campaign Manager before recreating", groupName))
			return c.buildResult(accountID, groupName, "", campaignName, "", 0, steps),
				fmt.Errorf("campaign group creation UNCONFIRMED (an ACTIVE group %q may exist — on retry it is found idempotently by name): %w", groupName, err)
		}
		return nil, err
	}
	if chosenGroupID != "" {
		steps = append(steps, fmt.Sprintf("Campaign group: %s (ID: %s), chosen by the caller", groupName, groupID))
	} else {
		steps = append(steps, fmt.Sprintf("Campaign group: %s (ID: %s)", groupName, groupID))
	}

	// A campaign created before #587 carries the legacy name (Region "LinkedIn", tactic appended
	// to "Prospecting"). In a reused group, look that name up first: when it exists, keep using
	// it, so a retry spanning the change reuses that campaign instead of creating a second one
	// beside it. A new group cannot hold one, so it needs no lookup. A failed lookup returns
	// (nil, err): the group existed before this call and nothing was created.
	// A text or video campaign (#586), or a boost (#673), postdates #587, so none can carry the
	// legacy name (always Static): skip the lookup, which could otherwise bind it to a
	// single-image campaign.
	// A chosen group (#1066) was never named by an event, so it holds no legacy-named campaign of it.
	if groupReused && chosenGroupID == "" && format != FormatText && format != FormatBoost && campaignFormat == "" {
		if legacy := legacyCampaignName(eventName, bidding.nameObjective, project, in); legacy != campaignName {
			found, err := c.findCampaignByNameInGroup(ctx, fmt.Sprintf("adAccounts/%s/adCampaigns", accountID), legacy, groupID, bidding.objectiveType, bidding.optimizationTarget, campaignTypeFor(format), campaignFormat, bidding.costType())
			if err != nil {
				return nil, fmt.Errorf("campaign group %q: looking up a campaign under its pre-#587 name failed; nothing was created, and a retry looks again: %w", groupID, err)
			}
			if found != "" {
				campaignName = legacy
				steps = append(steps, fmt.Sprintf("Found campaign %s under its earlier name %q; reusing it under that name", found, legacy))
			}
		}
	}

	// Caller targeting that only a campaign this run creates can carry — custom targeting, caller
	// job functions, an explicit location facet (#837) — stops a create that finds a same-name
	// campaign (see the reuse stop below). When a reused group must be widened, the same-name
	// lookup, with all its reuse refusals (objective, bidding mode, ENGAGEMENT / MAX_CLICK), runs
	// BEFORE the schedule write (PR #849 review): a create that is about to stop or be refused would
	// otherwise first move a schedule it then leaves no campaign or creative under. A group that
	// needs no write gets no early lookup, so that create searches once, in createSponsoredCampaign.
	callerTargetingField := ""
	switch {
	case targeting != nil:
		callerTargetingField = "linkedInConfig.targeting"
	case jobFns != nil:
		callerTargetingField = "linkedInConfig.jobFunctions"
	case in.LocationFacet != "":
		// An explicit location choice (#837), either value, is caller targeting too: the name does
		// not tell the facets apart, so the found campaign may match members by the other one. An
		// omitted facet keeps the pre-#837 reuse.
		callerTargetingField = "linkedInConfig.locationFacet"
	}
	stopForReuse := func(campaignID string, reused *ReusedCampaign) (*CampaignResult, error) {
		steps = append(steps, fmt.Sprintf("Stopped before the creatives: campaign %s was found by name (an earlier attempt or an operator made it), and %s is applied only to a campaign this run creates; check its targeting in Campaign Manager and finish the campaign there", campaignID, callerTargetingField))
		r := c.buildResult(accountID, groupName, groupID, campaignName, campaignID, 0, steps)
		r.TargetingNotApplied = true
		r.CampaignReused, r.ReusedCampaign = true, reused
		return r, fmt.Errorf("linkedin targeting NOT applied to reused campaign %s (%s is set only on a campaign this run creates; no conversion, image, dark post or creative was added): verify the campaign's targeting in Campaign Manager", campaignID, callerTargetingField)
	}
	// A reused group keeps the schedule its creating call set, and LinkedIn refuses a campaign
	// whose run window falls outside its group's. Every campaign of an event shares this group
	// (multi-campaign), so a later one can end after it: widen the group's end first (see
	// ensureCampaignGroupCoversEnd for the concurrency rules). Only the end is written.
	//
	// A failure here returns (nil, err), not a partial: the group existed before this call and
	// no campaign was sent, so this call created nothing. A partial would be persisted as an
	// orphan the orchestrator refuses to retry ("reconciliation required"), when a plain retry,
	// which re-reads the group, is exactly what recovers it. A widening write whose outcome is
	// unknown is safe to repeat.
	//
	// A daily-capped lifetime campaign (#584) has no end of its own, so for it the reused group
	// must end exactly at this campaign's end: a group ending later, or never, is refused before
	// anything is created (ErrCampaignGroupScheduleConflict), and so is widening a group that
	// already holds such a campaign. A group THIS call created carries endMs and needs no check.
	if groupReused {
		var earlyID string
		var earlyFound *ReusedCampaign
		var lookupErr error
		beforeWrite := func() error {
			existing, found, err := c.findCampaignInGroup(ctx, fmt.Sprintf("adAccounts/%s/adCampaigns", accountID), campaignName, groupID, bidding.objectiveType, bidding.optimizationTarget, campaignTypeFor(format), campaignFormat, bidding.costType())
			if err != nil {
				lookupErr = fmt.Errorf("campaign group %q: looking up campaign %q before widening the group failed or refused reuse; nothing was changed or created: %w", groupID, campaignName, err)
				return lookupErr
			}
			if existing != "" && callerTargetingField != "" {
				earlyID, earlyFound = existing, found
				return errStopBeforeGroupWrite
			}
			return nil
		}
		extended, err := c.ensureCampaignGroupCoversEndThen(ctx, accountID, groupID, endMs, dailyCap != "" && in.LifetimeBudget, beforeWrite)
		if errors.Is(err, errStopBeforeGroupWrite) {
			return stopForReuse(earlyID, earlyFound)
		}
		if lookupErr != nil {
			return nil, lookupErr
		}
		if errors.Is(err, ErrCampaignGroupScheduleConflict) {
			return nil, err
		}
		if err != nil {
			return nil, fmt.Errorf("campaign group %q (%q) could not be confirmed to cover the campaign's end date; nothing was created, and a retry re-reads the group: %w", groupID, groupName, err)
		}
		if extended {
			steps = append(steps, fmt.Sprintf("Campaign group %s end date extended to %s to cover this campaign", groupID, time.UnixMilli(endMs).UTC().Format(time.RFC3339)))
		}
	}

	campaignID, reusedCampaign, groupsOmitted, err := c.createSponsoredCampaign(ctx, accountID, groupID, campaignName, in.StartDate, endMs, in.BudgetUSD, geoURNs, locationFacet, in.TargetingProfile, jobFns, targeting, in.LifetimeBudget, bidding, dailyCap, campaignTypeFor(format), campaignFormat, in.DeliveryOptions, in.CreativeSelection)
	// A campaign found by name (#722) is reused, never created: reusedCampaign carries what LinkedIn
	// reported about it.
	campaignReused := reusedCampaign != nil
	if groupsOmitted {
		steps = append(steps, fmt.Sprintf("LinkedIn refused targeting profile %s's groups beside a European Economic Area location (%s); sent the campaign again with the profile's skills and job functions and no groups", domain.CallerValue(in.TargetingProfile), eeaGroupsRefusedCode))
	}
	if format != FormatBoost {
		unlockGroup() // a boost releases it when CreateCampaign returns (the deferred unlock)
	}
	if err != nil {
		// findOrCreateCampaignGroup may have just created a PERMANENT campaign group
		// (groupID) whose creation is a real side effect. Returning nil,err here
		// would discard that known id, leaving the caller unable to see or reconcile
		// the created group. Mirror the partial-variant-failure path: return a
		// non-nil partial *CampaignResult carrying the created CampaignGroupID and
		// the steps so far (campaignID is still empty), alongside the error, so no
		// created permanent resource is silently orphaned. On the next retry the
		// group is found idempotently by name, so surfacing it is safe.
		//
		// An AMBIGUOUS failure (transport/timeout after send, a 5xx, or an
		// undecodable 2xx) can occur AFTER LinkedIn committed the campaign create: the
		// possibly-created PAUSED campaign carries the deterministic campaignName and
		// is found idempotently by name-in-group on retry, so report an UNCONFIRMED
		// outcome rather than a definite failure that could let a retry duplicate it.
		// A definite (4xx / pre-send / search) error means the campaign was not
		// created. Mirrors the Meta client's createOutcomeAmbiguous handling.
		//
		// A CALLER cancellation that interrupts the in-flight campaign POST is NOT a
		// clean abort: LinkedIn may commit the campaign AFTER Do returns context.Canceled,
		// so the outcome is OUTCOME-AMBIGUOUS. Returning nil here would ALSO discard the
		// already-created groupID (partial-result contract violation). doRequest wraps the
		// context.Canceled as a transportError, so it flows through createOutcomeAmbiguous
		// → UNCONFIRMED + a partial result carrying groupID below, like any other ambiguous
		// create — we do NOT intercept it with a nil clean-abort. Mirrors Reddit/Meta.
		if createOutcomeAmbiguous(err) {
			steps = append(steps, fmt.Sprintf("Campaign creation outcome is UNCONFIRMED (timeout, server error, or an in-flight cancellation); a PAUSED campaign %q may exist — verify by name before recreating", campaignName))
			return c.buildResult(accountID, groupName, groupID, campaignName, "", 0, steps),
				fmt.Errorf("campaign creation UNCONFIRMED for campaign group %q (%q) (a PAUSED campaign %q may exist and is found idempotently by name on retry): %w — inspect the returned partial result", groupID, groupName, campaignName, err)
		}
		return c.buildResult(accountID, groupName, groupID, campaignName, "", 0, steps),
			fmt.Errorf("campaign creation failed for campaign group %q (%q) (the group was created or already existed): %w — on retry the group is found idempotently by name; inspect the returned partial result", groupID, groupName, err)
	}
	// Neutral wording: createSponsoredCampaign is find-or-create, so campaignID may
	// be a NEWLY-created campaign (which is PAUSED) OR an existing same-name campaign
	// found idempotently in this group, which can be in any non-terminal status
	// (including ACTIVE). Reporting "created ... (PAUSED)" would be false on the
	// found path, so the step states only that the campaign is ensured to exist.
	steps = append(steps, fmt.Sprintf("Campaign ensured: %s (ID: %s)", campaignName, campaignID))
	if campaignReused {
		// The campaign carries its own bidding (objectiveType, optimizationTargetType, costType,
		// unitCost) and a reused one keeps what it had (LFXV2-2665).
		steps = append(steps, fmt.Sprintf("Warning: bid NOT applied to reused campaign %s; its existing bidding is unchanged — verify its bidding in Campaign Manager", campaignID))
		// Audience Expansion and the Audience Network (#667) are create-time body fields too.
		if in.DeliveryOptions.Set() {
			steps = append(steps, fmt.Sprintf("Warning: %s and %s NOT applied to reused campaign %s; its existing settings are unchanged — verify them in Campaign Manager", FieldAudienceExpansionEnabled, FieldOffsiteDeliveryEnabled, campaignID))
		}
		// Creative rotation (#963) likewise.
		if in.CreativeSelection != "" {
			steps = append(steps, fmt.Sprintf("Warning: %s NOT applied to reused campaign %s; its existing creative rotation is unchanged — verify it in Campaign Manager", FieldCreativeSelection, campaignID))
		}
	}

	// Caller targeting (#552) is written only into the body of a campaign THIS RUN creates. A
	// campaign found by name keeps whatever targetingCriteria it has: an earlier attempt's, or
	// an operator's edit, and nothing here reads it back to compare. Attaching creatives to it
	// could serve them without the requested matched audiences or registrant exclusions while
	// the row records the requested targeting, and rewriting a possibly-serving campaign's
	// audience is not a retry's call. So the create stops here, before the conversions, images,
	// dark posts and creatives, and returns the campaign for reconciliation — the conservative
	// choice internal/platform/microsoft/campaign.go makes for its create-time-only targeting.
	//
	// Caller job functions (#585) are per-campaign caller input too: they reach only the
	// profile criteria of a campaign this run creates, so a found campaign with them set stops
	// here in the same way. A profile create with the default job functions keeps reusing the
	// campaign as before: its criteria are derived from the service's own targeting profile
	// rather than per-campaign caller input, and that retry path predates #552. A permanent-only
	// location choice (LocationFacet FacetProfileLocations, #837) stops here the same way; the
	// default locations facet keeps reusing, as before #837.
	//
	// The partial carries TargetingNotApplied so the dispatcher records it as pending rather than
	// created_degraded: a campaign id with no creatives would otherwise read as a degraded success,
	// which the orchestrator reuses, and a repeated request would report success for targeting that
	// was never applied (#557 review).
	// The stop for a campaign found by createSponsoredCampaign's lookup. This is the NORMAL path
	// when a reused group already covers the end (beforeWrite never runs then, and the campaign may
	// simply have been there all along); otherwise it is reached for a group this call created, or
	// when another replica creates the campaign after beforeWrite's lookup. Only an omitted
	// locationFacet keeps the pre-#837 reuse: an explicit one, "locations" included, stops here.
	if campaignReused && callerTargetingField != "" {
		return stopForReuse(campaignID, reusedCampaign)
	}

	// Conversions (#552) are associated as soon as the campaign exists, on a reused campaign too
	// (the PUT is idempotent). withConversions records the split on every result from here on;
	// a failure does not stop the create (see associateConversions).
	var convAssociated, convFailed []string
	if len(conversions) > 0 {
		var convSteps []string
		convAssociated, convFailed, convSteps = c.associateConversions(ctx, campaignID, conversions, campaignReused)
		steps = append(steps, convSteps...)
	}
	withConversions := func(r *CampaignResult) *CampaignResult {
		r.ConversionsAssociated = convAssociated
		r.ConversionsFailed = convFailed
		return r
	}

	// Stored images are uploaded once each, after the campaign exists and before the first
	// dark post (see uploadVariantImages for why that window). withImages records the minted
	// URNs on every result returned from here on.
	imageURNs, imageSteps, err := c.uploadVariantImages(ctx, accountID, in)
	steps = append(steps, imageSteps...)
	// Stored videos (#586) follow in the same window, for the same reasons; a campaign carries
	// images or videos, never both, so at most one of the two uploads does anything.
	var videoURNs map[string]string
	withImages := func(r *CampaignResult) *CampaignResult {
		// Every result from here on names a campaign that exists; record whether THIS run created
		// it, and so sent its targeting (with the configured employer exclusions), on the partial
		// paths too (#666).
		r.CampaignCreated = !campaignReused
		// And whether it was found by name instead, with what LinkedIn said about it (#722), so the
		// job result reports a reused campaign rather than a created one.
		r.CampaignReused, r.ReusedCampaign = campaignReused, reusedCampaign
		if len(imageURNs) > 0 {
			r.ImageURNs = imageURNs
		}
		if len(videoURNs) > 0 {
			r.VideoURNs = videoURNs
		}
		return withConversions(r)
	}
	if err != nil {
		return withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, 0, steps)),
			fmt.Errorf("variant images failed after campaign %q was ensured (no dark post or creative was created): %w", campaignID, err)
	}
	var videoSteps []string
	videoURNs, videoSteps, err = c.uploadVariantVideos(ctx, accountID, in)
	steps = append(steps, videoSteps...)
	if err != nil {
		return withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, 0, steps)),
			fmt.Errorf("variant videos failed after campaign %q was ensured (no dark post or creative was created): %w", campaignID, err)
	}

	// NOT idempotent: dark posts and creatives have no name-based lookup and
	// LinkedIn has no upsert, so re-running this loop duplicates every dark post
	// and creative. A single-flight guard one layer up (the PLANNED orchestrator
	// per-(brief, platform) claim, LFXV2-2665) is intended to prevent re-runs, but
	// it is NOT implemented yet — this loop provides no dedup itself; see the
	// CreateCampaign godoc.
	// finish is the success result of either creative path: one copy, so the text path cannot
	// drift from the single-image one (the objective and optimization target are stamped beside
	// BidApplied on both, #582).
	finish := func(count int) *CampaignResult {
		result := withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, count, steps))
		result.BidApplied = !campaignReused
		if result.BidApplied {
			result.ObjectiveType = bidding.objectiveType
			result.OptimizationTarget = bidding.optimizationTarget
			result.TargetCost = bidding.targetCost
			result.CostType = bidding.costType()
			result.CostCap = bidding.costCap
		}
		return result
	}
	if format == FormatBoost {
		return c.finishBoost(ctx, accountID, groupName, groupID, campaignName, campaignID, campaignReused, eventName, in.BoostPost, boostOrgURN, boostPostChecked, steps, withImages, finish)
	}
	if format == FormatDocument {
		count, docURN, docSteps, derr := c.createDocumentAd(ctx, accountID, campaignID, eventName, in)
		steps = append(steps, docSteps...)
		withDocument := func(r *CampaignResult) *CampaignResult {
			if docURN != "" {
				r.DocumentURNs = map[string]string{in.DocumentAssetID: docURN}
			}
			return r
		}
		if derr != nil {
			return withDocument(withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, count, steps))),
				fmt.Errorf("%w — group %q and campaign %q already exist", derr, groupID, campaignID)
		}
		return withDocument(finish(count)), nil
	}
	if format == FormatCarousel {
		count, carouselSteps, cerr := c.createCarousel(ctx, accountID, campaignID, eventName, in, carouselLanding, imageURNs)
		steps = append(steps, carouselSteps...)
		if cerr != nil {
			return withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, count, steps)),
				fmt.Errorf("%w — group %q and campaign %q already exist", cerr, groupID, campaignID)
		}
		return finish(count), nil
	}
	if format == FormatText {
		count, textSteps, terr := c.createTextAds(ctx, accountID, campaignID, campaignName, eventName, reg, in, imageURNs)
		steps = append(steps, textSteps...)
		if terr != nil {
			return withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, count, steps)),
				fmt.Errorf("%w — group %q and campaign %q already exist", terr, groupID, campaignID)
		}
		return finish(count), nil
	}

	creativeCount := 0
	for i, variant := range in.Variants {
		destURL := BuildUTMURL(reg, in.HSToken, campaignName, i+1)
		imageURN := variant.ImageURN
		if variant.ImageAssetID != "" {
			imageURN = imageURNs[variant.ImageAssetID]
		}
		var shareURN string
		if variant.VideoAssetID != "" {
			shareURN, err = c.createVideoDarkPost(ctx, accountID, variant.IntroText, variant.Headline, destURL, videoURNs[variant.VideoAssetID], variant.CallToAction)
		} else {
			shareURN, err = c.createDarkPost(ctx, accountID, variant.IntroText, variant.Headline, destURL, imageURN, variant.Description, variant.CallToAction)
		}
		if err != nil {
			// Dark posts have NO name-based reconciliation lookup and LinkedIn exposes
			// no upsert, so an AMBIGUOUS failure (transport/timeout after send, a 5xx,
			// or an undecodable 2xx) is especially dangerous: the post MAY already have
			// been created, and a blind retry would orphan a duplicate that can't be
			// found and cleaned up by name. Report an UNCONFIRMED outcome (verify before
			// recreating) rather than a definite failure. A definite (4xx / pre-send)
			// error means nothing was created. Mirrors the Meta client's ambiguous ad/
			// creative handling.
			//
			// A CALLER cancellation that interrupts the in-flight dark-post POST is NOT a
			// clean abort: LinkedIn may commit the post AFTER Do returns context.Canceled,
			// so the outcome is OUTCOME-AMBIGUOUS. Returning nil here would discard the
			// already-created group+campaign hierarchy AND lose the fact an orphaned dark
			// post MAY exist (which has no name-based lookup to reconcile it), so it must
			// instead return the partial result + an UNCONFIRMED step. doRequest wraps the
			// context.Canceled as a transportError, so it flows through
			// createOutcomeAmbiguous → UNCONFIRMED + partial below like any other ambiguous
			// create — we do NOT intercept it with a nil clean-abort. Mirrors Reddit/Meta.
			if createOutcomeAmbiguous(err) {
				steps = append(steps, fmt.Sprintf("Dark post variant-%d outcome UNCONFIRMED (timeout, server error, or an in-flight cancellation); it may have been created — verify before recreating (a dark post has no idempotency lookup)", i+1))
				return withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, creativeCount, steps)),
					fmt.Errorf("variant-%d dark post UNCONFIRMED after %d of %d variant(s) created: %w — group %q and campaign %q already exist; the dark post MAY have been created and has no idempotency lookup, so do NOT blindly retry (would duplicate it); inspect the returned partial result", i+1, creativeCount, len(in.Variants), err, groupID, campaignID)
			}
			return withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, creativeCount, steps)),
				fmt.Errorf("variant-%d dark post failed after %d of %d variant(s) created: %w — group %q and campaign %q already exist; do NOT blindly retry (would duplicate the %d created creative(s)); inspect the returned partial result", i+1, creativeCount, len(in.Variants), err, groupID, campaignID, creativeCount)
		}
		steps = append(steps, fmt.Sprintf("Dark post variant-%d: %s", i+1, shareURN))

		adName := creativeName(eventName, i, variant)
		creativeID, err := c.createCreative(ctx, accountID, campaignID, shareURN, adName, in.LeadGen)
		if err != nil {
			// The creative failed but this variant's dark post (shareURN) was
			// already created. Report it explicitly: a blind retry would duplicate
			// not just the previously-completed creatives but ALSO this orphaned
			// dark post, which has no name-based idempotency lookup. Surfacing the
			// shareURN keeps recovery state clear even for the first variant, where
			// creativeCount is still 0 yet a dark post already exists upstream.
			//
			// Creatives ALSO have no name-based reconciliation lookup, so an AMBIGUOUS
			// failure (transport/timeout after send, a 5xx, or an undecodable 2xx) means
			// the creative MAY already exist: report an UNCONFIRMED outcome rather than a
			// definite failure, since a blind retry would orphan a duplicate. A definite
			// (4xx / pre-send) error means the creative was not created. Mirrors the Meta
			// client's ambiguous ad/creative handling.
			//
			// A CALLER cancellation that interrupts the in-flight creative POST is NOT a
			// clean abort: LinkedIn may commit the creative AFTER Do returns
			// context.Canceled, so the outcome is OUTCOME-AMBIGUOUS. Returning nil here
			// would discard the already-created group+campaign hierarchy AND drop this
			// variant's share URN (the orphaned dark post already created upstream), so it
			// must instead return the partial result + an UNCONFIRMED step carrying the
			// shareURN. doRequest wraps the context.Canceled as a transportError, so it
			// flows through createOutcomeAmbiguous → UNCONFIRMED + partial below like any
			// other ambiguous create — we do NOT intercept it with a nil clean-abort.
			// Mirrors Reddit/Meta.
			if createOutcomeAmbiguous(err) {
				steps = append(steps, fmt.Sprintf("Creative variant-%d outcome UNCONFIRMED (timeout, server error, or an in-flight cancellation); it may have been created — verify before recreating (orphaned dark post: %s)", i+1, shareURN))
				return withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, creativeCount, steps)),
					fmt.Errorf("variant-%d creative UNCONFIRMED after %d of %d variant(s) created: %w — group %q and campaign %q already exist AND this variant's dark post %q was already created; the creative MAY have been created and has no idempotency lookup, so do NOT blindly retry (would duplicate the creative and the dark post %q); inspect the returned partial result", i+1, creativeCount, len(in.Variants), err, groupID, campaignID, shareURN, shareURN)
			}
			return withImages(c.buildResult(accountID, groupName, groupID, campaignName, campaignID, creativeCount, steps)),
				fmt.Errorf("variant-%d creative failed after %d of %d variant(s) created: %w — group %q and campaign %q already exist AND this variant's dark post %q was already created; do NOT blindly retry (would duplicate the %d created creative(s) and the dark post %q, which has no idempotency lookup); inspect the returned partial result", i+1, creativeCount, len(in.Variants), err, groupID, campaignID, shareURN, creativeCount, shareURN)
		}
		steps = append(steps, fmt.Sprintf("Creative (DRAFT): %s", creativeID))
		creativeCount++
	}

	return finish(creativeCount), nil
}

// campaignManagerURL returns the Campaign Manager deep link. When no campaign was
// created (empty id, e.g. a group-created-but-campaign-failed partial result), it
// links to the account's campaigns list rather than a dangling /campaigns/ URL.
func campaignManagerURL(accountID, campaignID string) string {
	base := fmt.Sprintf("https://www.linkedin.com/campaignmanager/accounts/%s/campaigns", accountID)
	if campaignID == "" {
		return base
	}
	return base + "/" + campaignID
}

// buildResult assembles a CampaignResult from the created hierarchy pieces.
func (c *Client) buildResult(accountID, groupName, groupID, campaignName, campaignID string, creativeCount int, steps []string) *CampaignResult {
	return &CampaignResult{
		Platform:          "linkedin-ads",
		CampaignGroupName: groupName,
		CampaignGroupID:   groupID,
		CampaignName:      campaignName,
		CampaignID:        campaignID,
		AccountID:         accountID,
		CreativeCount:     creativeCount,
		LinkedInURL:       campaignManagerURL(accountID, campaignID),
		Steps:             steps,
	}
}

// validateCredentialShape runs the shared credential preflight for both the create
// and status-toggle paths: it rejects a connection that can neither present a
// bearer token nor mint one, and rejects a padded token (a bearer token cannot
// contain surrounding whitespace, so " token " is a configuration error rather
// than something to silently trim). It performs no I/O.
func (c *Client) validateCredentialShape() error {
	if c.creds.AccessToken != "" && c.creds.AccessToken != strings.TrimSpace(c.creds.AccessToken) {
		return fmt.Errorf("linkedin: access token must not have leading or trailing whitespace")
	}
	if strings.TrimSpace(c.creds.AccessToken) == "" && !c.creds.CanRefresh() {
		return fmt.Errorf("linkedin: access token is required")
	}
	return nil
}

// validateVariantContent is the create's up-front check of ONE variant's content (i is its zero-based
// position): the headline and intro text must survive normalisation, an image URN must have the
// Images API shape, and a stored image or video must be supplied and pass LinkedIn's limits. The
// create runs it on every variant before any POST; AddCreative (cs#1035) runs it on the one it adds.
func validateVariantContent(i int, variant CreativeVariant, in CampaignInput) error {
	if normalizeCreativeText(variant.Headline) == "" {
		return domain.PreflightRefusalf("variant-%d headline is required and must not be empty, whitespace-only, or dash-only after normalization", i+1)
	}
	if normalizeCreativeText(variant.IntroText) == "" {
		return domain.PreflightRefusalf("variant-%d intro text is required and must not be empty, whitespace-only, or dash-only after normalization", i+1)
	}
	// ImageURN is optional public/AI-derived input. When non-empty it is sent
	// verbatim as the article thumbnail by createDarkPost, so validate its
	// digital-asset URN shape up front: unlike geo URNs, an unchecked malformed
	// value would otherwise reach LinkedIn only AFTER the campaign group and
	// campaign (permanent resources) already exist. An empty ImageURN stays
	// allowed.
	if variant.ImageURN != "" && !imageURNRE.MatchString(variant.ImageURN) {
		return domain.PreflightRefusalf("variant-%d image URN %s is malformed: expected an Images-API urn:li:image:<id> (the legacy urn:li:digitalmediaAsset form is not accepted by the Posts API)", i+1, domain.CallerValue(variant.ImageURN))
	}
	// A stored image is validated here too, so it is refused before any POST however the
	// client is called (images.go).
	if variant.ImageAssetID != "" {
		if variant.ImageURN != "" {
			return domain.PreflightRefusalf("variant-%d names both an image URN and a stored image asset; supply one", i+1)
		}
		img, ok := in.Images[variant.ImageAssetID]
		if !ok {
			return domain.PreflightRefusalf("variant-%d names stored image asset %s, which was not supplied", i+1, domain.CallerValue(variant.ImageAssetID))
		}
		if err := ValidateImage(img); err != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("variant-%d image asset %s: %w", i+1, domain.CallerValue(variant.ImageAssetID), err))
		}
	}
	// A stored video (#586) is validated here too. A video campaign is created with format
	// SINGLE_VIDEO, which takes only video creatives, so every variant must carry a video or
	// none may; the first variant decides which (isVideoInput).
	if variant.VideoAssetID != "" {
		if variant.ImageURN != "" || variant.ImageAssetID != "" {
			return domain.PreflightRefusalf("variant-%d names both a video and an image; a video variant carries no image", i+1)
		}
		// The description is the ARTICLE's (#588); a video post has no article to carry it.
		if strings.TrimSpace(variant.Description) != "" {
			return domain.PreflightRefusalf("variant-%d names a video and a description; the description is an article field and a video post has none", i+1)
		}
		vid, ok := in.Videos[variant.VideoAssetID]
		if !ok {
			return domain.PreflightRefusalf("variant-%d names stored video asset %s, which was not supplied", i+1, domain.CallerValue(variant.VideoAssetID))
		}
		if err := ValidateVideo(vid); err != nil {
			return domain.WrapPreflightRefusal(fmt.Errorf("variant-%d video asset %s: %w", i+1, domain.CallerValue(variant.VideoAssetID), err))
		}
	}
	return nil
}
