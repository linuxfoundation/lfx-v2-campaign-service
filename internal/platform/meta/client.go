// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package meta implements a Go client for the Meta (Facebook/Instagram) Ads
// platform, ported from the upstream TypeScript meta-ads.service.ts.
//
// The client speaks to the Meta Graph API using a Bearer access token and
// creates a Campaign -> Ad Set -> Ad(s) hierarchy. Credentials and account
// configuration are injected via NewClient; nothing in this package reads the
// process environment.
package meta

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/nameregion"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
)

// ---------------------------------------------------------------------------
// Constants (mirrored from meta.constants.ts and @lfx-one/shared/constants)
// ---------------------------------------------------------------------------

const (
	// DefaultBaseURL is the Meta Graph API base URL (mirrors META_BASE_URL).
	// Meta ends Marketing API v25.0 on 23 February 2027 (#1223); WithGraphV27 moves a client off it.
	DefaultBaseURL = "https://graph.facebook.com/v25.0"
	// graphV27BaseURL is the version WithGraphV27 calls.
	graphV27BaseURL = "https://graph.facebook.com/v27.0"
	// DefaultAdsManagerURL is the Meta Ads Manager base URL (mirrors META_ADS_MANAGER_URL).
	DefaultAdsManagerURL = "https://adsmanager.facebook.com"
	// DefaultRequestTimeout mirrors META_REQUEST_TIMEOUT_MS (30s).
	DefaultRequestTimeout = 30 * time.Second

	// retryMax is the number of times a 429 (rate-limited) request is retried
	// before giving up. Mirrors the resilience the Twitter client applies.
	retryMax = 3
	// retryBaseDelay is the base for exponential backoff when the API returns a
	// 429 without a usable Retry-After header (1s, 2s, 4s, ...).
	retryBaseDelay = 1 * time.Second
	// maxRetryWait caps how long a single 429 backoff waits, so an outsized
	// Retry-After value can't stall a request past the point of usefulness.
	maxRetryWait = 60 * time.Second
	// maxResponseBody bounds how much of any response body is read into memory,
	// far above any legitimate Graph API response, to prevent memory exhaustion
	// while not truncating a normal success or error body.
	maxResponseBody = 10 << 20 // 10 MiB
	// adSetStartBuffer is added to "now" when a campaign starts today, so the ad
	// set start_time isn't already in the past by the time Meta receives it.
	//
	// It MUST comfortably exceed doRequest's worst-case retry budget: with the
	// default client a single doRequest can span up to (retryMax+1)=4 attempts,
	// each bounded by DefaultRequestTimeout (30s), plus up to retryMax=3
	// Retry-After waits each capped at maxRetryWait (60s) — i.e. roughly
	// 4×30s + 3×60s ≈ 5 minutes. If the buffer were only ~5 minutes, the ad-set
	// POST on the LAST retry could carry a start_time that has already slipped
	// into the past (or, at a day boundary, onto the wrong day), which Meta
	// rejects. 10 minutes clears that ~5-minute worst case with headroom for
	// scheduling/network latency before the request actually reaches Meta.
	adSetStartBuffer = 10 * time.Minute
	// Per-variant copy limits (in runes), mirroring the repo contract in
	// docs/api-catalog.md. Over-limit copy is rejected up front so it fails before
	// any paid campaign/ad-set resource is created rather than at creative
	// creation (which is non-fatal and would leave an orphaned paid campaign).
	maxPrimaryTextChars = 125
	maxHeadlineChars    = 40
	maxDescriptionChars = 30
	// maxCreativeNameChars is Meta's cap on an ad-creative name. The creative name
	// is composed ("<EventName> - Variant N"), so the COMPOSED value is validated
	// up front against this before any mutating call.
	maxCreativeNameChars = 255
	// maxLabelledCampaignNameRunes bounds the composed name of a LABELLED or later-slot campaign
	// (multi-campaign cs-3). Meta documents no campaign-name limit, so this is the service's
	// own bound — the ad-creative name cap above — and it applies ONLY to such names: an
	// unlabelled slot-1 campaign composes its legacy name, unbounded as before, so no create that
	// worked before cs-3 is refused now. Checked before any request is sent.
	maxLabelledCampaignNameRunes = maxCreativeNameChars
)

// ---------------------------------------------------------------------------
// Objective -> parameter mapping (mirrors META_OBJECTIVE_PARAMS)
// ---------------------------------------------------------------------------

// PromotedObjectType identifies which promoted_object shape an objective needs.
type PromotedObjectType string

const (
	// PromotedObjectNone means the objective needs no promoted_object.
	PromotedObjectNone PromotedObjectType = ""
	// PromotedObjectPageID means the promoted_object carries a page_id.
	PromotedObjectPageID PromotedObjectType = "page_id"
	// PromotedObjectPixelID means the promoted_object carries a pixel_id, or a custom_conversion_id in
	// its place (#1139).
	PromotedObjectPixelID PromotedObjectType = "pixel_id"
)

// ObjectiveParams describes the Meta API parameters for a marketing objective.
type ObjectiveParams struct {
	CampaignObjective  string
	OptimizationGoal   string
	PromotedObjectType PromotedObjectType
}

// objectiveParams maps the user-facing objective to Meta Graph API v25.0
// ODAX outcome objectives, optimization goals, and promoted-object needs.
// Mirrors META_OBJECTIVE_PARAMS from @lfx-one/shared/constants, WITH ONE
// INTENTIONAL EXCEPTION: "leads" maps to OUTCOME_TRAFFIC/LINK_CLICKS/none here
// rather than the shared LEAD_GENERATION/page_id, because this client builds only
// a website-click creative and never constructs an on-Facebook instant lead form
// (see the "leads" entry's comment and LFXV2-2665).
var objectiveParams = map[string]ObjectiveParams{
	"awareness": {
		CampaignObjective:  "OUTCOME_AWARENESS",
		OptimizationGoal:   "REACH",
		PromotedObjectType: PromotedObjectNone,
	},
	"traffic": {
		CampaignObjective:  "OUTCOME_TRAFFIC",
		OptimizationGoal:   "LINK_CLICKS",
		PromotedObjectType: PromotedObjectNone,
	},
	"engagement": {
		CampaignObjective:  "OUTCOME_ENGAGEMENT",
		OptimizationGoal:   "POST_ENGAGEMENT",
		PromotedObjectType: PromotedObjectPageID,
	},
	// "leads" without a form INTENTIONALLY DIVERGES from the @lfx-one/shared TS contract
	// (campaign.constants.ts META_OBJECTIVE_PARAMS), which maps leads -> LEAD_GENERATION with a
	// page_id promoted object. LEAD_GENERATION requires every creative to reference an instant
	// form (lead_gen_form_id), so this entry — the mapping used when the caller names no form —
	// runs a WEBSITE-TRAFFIC campaign instead: OUTCOME_TRAFFIC optimizing for LINK_CLICKS to the
	// registration (lead-capture) URL, with no promoted object. OUTCOME_TRAFFIC supports
	// LINK_CLICKS with NO pixel/promoted-object requirement, so the ad-set POST always succeeds.
	// OUTCOME_LEADS + LINK_CLICKS is avoided because Meta requires a pixel_id + custom_event_type
	// for that pairing, which would create the campaign then fail at the ad set, orphaning a paid
	// resource.
	//
	// A caller that names a conversion event and a pixel (#1134) gets a website leads campaign
	// instead: websiteLeadObjectiveParams (website_leads.go) replaces this entry for that create. The
	// TS contract has no such mapping. A custom conversion (#1139) does the same, without a pixel.
	//
	// A caller that names an existing Instant Form (metaConfig.leadFormId, #550 gap 8)
	// gets the real lead ad instead: leadFormObjectiveParams (lead_forms.go) replaces
	// this entry for that create.
	"leads": {
		CampaignObjective:  "OUTCOME_TRAFFIC",
		OptimizationGoal:   "LINK_CLICKS",
		PromotedObjectType: PromotedObjectNone,
	},
	"conversions": {
		CampaignObjective:  "OUTCOME_SALES",
		OptimizationGoal:   "OFFSITE_CONVERSIONS",
		PromotedObjectType: PromotedObjectPixelID,
	},
}

// objectiveLabels mirrors OBJECTIVE_LABELS.
var objectiveLabels = map[string]string{
	"awareness":   "Awareness",
	"traffic":     "Traffic",
	"engagement":  "Engagement",
	"leads":       "Leads",
	"conversions": "Conversions",
}

// ObjectiveParamsFor returns the Meta parameters for the given objective and
// whether the objective is known. Exposed to support mapping-correctness tests.
func ObjectiveParamsFor(objective string) (ObjectiveParams, bool) {
	p, ok := objectiveParams[objective]
	return p, ok
}

// ---------------------------------------------------------------------------
// Placements (mirrors MetaPlacement + META_DEFAULT_PLACEMENTS)
// ---------------------------------------------------------------------------

// Placement toggles the ad placements requested for an ad set. Each field is a
// pointer so callers can leave a placement unset and fall back to the default.
type Placement struct {
	FacebookFeed    *bool
	InstagramFeed   *bool
	Stories         *bool
	Reels           *bool
	AudienceNetwork *bool
	MessengerInbox  *bool
	// Automatic is Advantage+ placements (#1037): Meta chooses among all of them, so no placement may
	// be set beside it (CheckAutomaticPlacements). The dispatcher sets it from
	// metaConfig.advantagePlacements; it is not a key of metaConfig.placements.
	Automatic bool `json:"-"`
	// MorePlacements are the placements of #1145, read from the same metaConfig.placements object.
	MorePlacements
}

// defaultPlacements mirrors META_DEFAULT_PLACEMENTS: feed placements on,
// stories/reels/audience-network/messenger off.
var defaultPlacements = Placement{
	FacebookFeed:    boolPtr(true),
	InstagramFeed:   boolPtr(true),
	Stories:         boolPtr(false),
	Reels:           boolPtr(false),
	AudienceNetwork: boolPtr(false),
	MessengerInbox:  boolPtr(false),
}

func boolPtr(b bool) *bool { return &b }

// mergePlacements applies caller overrides on top of the defaults, matching
// the TS spread `{ ...META_DEFAULT_PLACEMENTS, ...placements }`.
func mergePlacements(over Placement) Placement {
	out := defaultPlacements
	if over.FacebookFeed != nil {
		out.FacebookFeed = over.FacebookFeed
	}
	if over.InstagramFeed != nil {
		out.InstagramFeed = over.InstagramFeed
	}
	if over.Stories != nil {
		out.Stories = over.Stories
	}
	if over.Reels != nil {
		out.Reels = over.Reels
	}
	if over.AudienceNetwork != nil {
		out.AudienceNetwork = over.AudienceNetwork
	}
	if over.MessengerInbox != nil {
		out.MessengerInbox = over.MessengerInbox
	}
	out.MorePlacements = over.MorePlacements // off unless set
	return out
}

func deref(b *bool) bool { return b != nil && *b }

// ---------------------------------------------------------------------------
// Credentials, account config, and client
// ---------------------------------------------------------------------------

// Credentials holds the Meta Graph API Bearer access token. Injected, never
// read from the environment.
type Credentials struct {
	AccessToken string
}

// AccountConfig identifies the Meta ad account and Facebook Page to operate on.
type AccountConfig struct {
	// AccountID is the ad account id, e.g. "act_193556282970417".
	AccountID string
	// PageID is the Facebook Page id used for creatives and promoted objects.
	PageID string
	// Label is an optional human-readable account label.
	Label string
	// CurrencyOffset is an OPTIONAL override of the ad account's minor-unit
	// offset: the factor that converts a whole-currency-unit budget into
	// the minor units Meta expects. Meta budgets are ALWAYS expressed in minor
	// units scaled by the ACCOUNT's currency, which is NOT universally 100 —
	// zero-decimal currencies such as JPY, KRW, and CLP use an offset of 1 (no
	// minor unit), while most (USD, EUR, GBP) use 100.
	//
	// When left unset (zero), CreateCampaign fetches the account's ISO 4217 currency
	// CODE from Meta during the account preflight (GET on the ad-account object with
	// fields=name,account_status,currency) BEFORE any mutating call and DERIVES the
	// offset from it via a reference table (100 for two-decimal currencies, 1 for
	// zero-decimal ones like JPY/KRW/CLP). The AdAccount node does NOT expose a
	// currency_offset field — only the ISO code — so the scale is derived, not
	// fetched. If the currency is unknown or absent, CreateCampaign fails BEFORE
	// mutation rather than guessing 100 — a silent default would encode a
	// zero-decimal-currency (JPY/KRW/CLP) budget 100× too high, and a warning after
	// resource creation cannot prevent that budget from being activated.
	//
	// A caller MAY set this field to a positive value as a FALLBACK for when the
	// account preflight can't identify the currency. The account currency is
	// authoritative: if the preflight returns a RECOGNIZED currency whose true
	// offset DIFFERS from this explicit value, CreateCampaign REJECTS the request
	// (a stale override would mis-scale the budget, e.g. 100 on a JPY account). The
	// explicit value is only used when the preflight fails or its currency is not
	// in the supported-currency map. The preflight GET always runs (it also
	// verifies account access). A negative value is rejected as malformed.
	CurrencyOffset int64
}

// Client is a Meta Ads Graph API client.
type Client struct {
	creds         Credentials
	account       AccountConfig
	httpClient    *http.Client
	baseURL       string
	adsManagerURL string
	// graphV27 is set by WithGraphV27: rules Meta applies from a later version than v25.0 follow it.
	graphV27 bool
	// timeNow is this client's clock: 429 backoff timing and, since the account-monitor
	// endpoints landed, the production time_range window fetchAccountCampaignInsights
	// builds for every insights query. Defaults to time.Now; tests override it to control
	// both consumers.
	timeNow func() time.Time
	// retryBaseDelay is the base for exponential 429 backoff. Defaults to the
	// retryBaseDelay const; tests may shrink it to keep runs fast.
	retryBaseDelay time.Duration
	// onRetrySleep, when set, fires just before the client blocks to retry a throttled request.
	// Test-only; nil in production, so the check costs a nil compare on an already-slow path.
	onRetrySleep func()
	// sleepFn is the wait used between throttle retries. Defaults to sleepCtx.
	// Tests replace it to OBSERVE the requested delays without spending them: the
	// backoff schedule is then asserted as a sequence of values rather than as
	// elapsed wall time, which no timing threshold could distinguish from a
	// goroutine that simply was not scheduled.
	sleepFn func(context.Context, time.Duration) error
	// videoPollInterval and videoReadyWait bound the video readiness poll (#550, video.go): the
	// interval between status reads and the total wait shared by every video of one
	// CreateCampaign. WithVideoPolling overrides them.
	videoPollInterval time.Duration
	videoReadyWait    time.Duration
	// videoWaitReserve and videoAdReserve are videoDeadlineReserve and videoAdReserve (video.go);
	// fields only so a test can shrink them.
	videoWaitReserve time.Duration
	videoAdReserve   time.Duration
	// imageUploadRetries is how many times a throttled /adimages upload is sent again: retryMax,
	// or none with WithSingleImageUpload.
	imageUploadRetries int
}

// Option customizes a Client.
type Option func(*Client)

// noFollow is the CheckRedirect policy for every client this package uses: it
// returns http.ErrUseLastResponse so the client does NOT follow redirects and
// hands the 3xx response back to the request layer, where a non-2xx status is
// surfaced as an error. The Graph API returns JSON directly and never legitimately
// 3xx-redirects these calls; not following keeps outcome classification sound — a
// redirect can't carry an already-sent mutating POST to a different target and be
// misclassified. It is shared by the built-in client and the caller-supplied-
// client enforcement in NewClient. Mirrors the reddit/linkedin/googleads clients.
func noFollow(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// WithHTTPClient overrides the HTTP client (useful for tests / timeouts). Redirect
// following is force-disabled on whatever client ends up in use (see NewClient),
// so an injected client cannot reintroduce redirect following.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		// Ignore a nil client so the safe default installed by NewClient isn't
		// replaced with nil (which would panic on the next request).
		if h != nil {
			c.httpClient = h
		}
	}
}

// WithBaseURL overrides the Graph API base URL (useful for tests).
func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithGraphV27 makes every call on Graph API v27.0 (#1223).
func WithGraphV27() Option {
	return func(c *Client) { c.baseURL, c.graphV27 = graphV27BaseURL, true }
}

// WithAdsManagerURL overrides the Ads Manager base URL.
func WithAdsManagerURL(u string) Option {
	return func(c *Client) { c.adsManagerURL = strings.TrimRight(u, "/") }
}

// WithClock overrides the client's clock (see timeNow's doc comment: 429 backoff and the
// account-monitor insights time_range window both read it). For tests.
func WithClock(now func() time.Time) Option {
	return func(c *Client) {
		if now != nil {
			c.timeNow = now
		}
	}
}

// withOnRetrySleep registers a callback invoked immediately before the client blocks waiting to
// retry a throttled request.
//
// Unexported and test-only. It exists so a test can cancel exactly when the client is known to be
// entering the sleep, instead of sleeping an arbitrary wall-clock interval first and hoping the
// client got there. That hope is what made the regression test flaky: a descheduled goroutine
// pushes the cancel past the window and the test fails without the code being wrong.
func withOnRetrySleep(fn func()) Option {
	return func(c *Client) {
		c.onRetrySleep = fn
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

// withSleepFn overrides the inter-retry wait. Unexported: only tests use it, to
// capture the backoff schedule the retry loops REQUEST without actually waiting.
func withSleepFn(f func(context.Context, time.Duration) error) Option {
	return func(c *Client) {
		if f != nil {
			c.sleepFn = f
		}
	}
}

// NewClient constructs a Client from injected credentials and account config.
func NewClient(creds Credentials, account AccountConfig, opts ...Option) *Client {
	// Trim credential/account fields once at construction so validation (which
	// uses TrimSpace) and request building (which used the raw values in URLs like
	// "/"+accountID) can't disagree — surrounding whitespace would otherwise pass
	// validation but produce malformed requests.
	creds.AccessToken = strings.TrimSpace(creds.AccessToken)
	account.AccountID = strings.TrimSpace(account.AccountID)
	account.PageID = strings.TrimSpace(account.PageID)
	// NOTE: CurrencyOffset is NOT coerced here. It is not defaulted in NewClient so
	// the zero value remains distinguishable as "unset": when unset, CreateCampaign
	// derives the offset from the account's ISO currency code fetched during the
	// account preflight (see AccountConfig.CurrencyOffset). A negative offset is
	// rejected as malformed at budget-conversion time.
	c := &Client{
		creds:          creds,
		account:        account,
		httpClient:     &http.Client{Timeout: DefaultRequestTimeout, CheckRedirect: noFollow},
		baseURL:        DefaultBaseURL,
		adsManagerURL:  DefaultAdsManagerURL,
		timeNow:        time.Now,
		retryBaseDelay: retryBaseDelay,
		sleepFn:        sleepCtx,

		videoPollInterval: defaultVideoPollInterval,
		videoReadyWait:    defaultVideoReadyWait,
		videoWaitReserve:  videoDeadlineReserve,
		videoAdReserve:    videoAdReserve,

		imageUploadRetries: retryMax,
	}
	for _, o := range opts {
		o(c)
	}
	// Enforce the no-follow redirect policy UNCONDITIONALLY on whatever client ended
	// up on c.httpClient — INCLUDING one supplied via WithHTTPClient, which replaces
	// the default above. Following a redirect would carry an already-sent mutating
	// POST to a different target and muddy outcome classification, so no-follow is a
	// correctness requirement, not a default.
	//
	// Build a FRESH *http.Client rather than value-copying the caller's: an
	// http.Client must not be copied after first use (a value copy duplicates its
	// internal mutex while sharing the request-cancellation map, so concurrent use
	// of the caller's client and our copy can race). We carry over only the exported,
	// reusable fields (Transport, Jar, Timeout) — the shareable connection pool /
	// cookie jar / deadline — and set our own CheckRedirect. The caller's client is
	// never mutated and is safe to keep using elsewhere.
	if c.httpClient != nil {
		c.httpClient = &http.Client{
			Transport:     c.httpClient.Transport,
			CheckRedirect: noFollow,
			Jar:           c.httpClient.Jar,
			Timeout:       c.httpClient.Timeout,
		}
	}
	return c
}

// ---------------------------------------------------------------------------
// HTTP helper (mirrors metaRequest)
// ---------------------------------------------------------------------------

// createResponse mirrors the TS MetaCreateResponse: every create call returns
// at least an id field.
type createResponse struct {
	ID string `json:"id"`
}

// findCampaignByName looks up an existing campaign in the ad account by exact
// name match. Meta enforces no name-uniqueness constraint and exposes no create
// idempotency key (see CreateCampaign's doc comment), so this is OUR safeguard —
// mirroring the isDuplicateCampaignNameErr reconcile pattern used by the
// googleads/microsoft clients — run BEFORE the create call rather than reactively
// after a duplicate-name rejection, since Meta would silently create a second
// paid campaign with the same name instead of rejecting it.
//
// Returns ("", nil) when no campaign with that name exists. A non-nil error means
// the lookup itself failed — the caller cannot tell absence from a failed check,
// so it must NOT proceed to create as if the name were confirmed free.
//
// NOTE: Name matching alone does NOT guarantee idempotency. buildCampaignName
// is deterministic but does not include brief identity and collapses geos
// broadly (e.g., US and CA both become NA), so distinct briefs can generate
// the same name. A full solution requires embedding a stable per-brief
// idempotency discriminator in the campaign (tracked in LFXV2-2665). For now,
// we do basic property validation (status=PAUSED, objective match) to reduce
// the chance of reusing an unrelated campaign, but a name collision across
// distinct briefs remains possible and is accepted as a known limitation.
//
// REACHABILITY — which retries actually reach this lookup, and which do not:
//
//	REACHED: a retry after a CLEAN dispatch failure. The claim is released, so the
//	orchestrator re-dispatches, CreateCampaign runs again, and the lookup finds whatever
//	the failed attempt may nevertheless have created. This is the path that used to
//	duplicate paid campaigns, and the one this lookup closes.
//
//	NOT REACHED: a retry that finds a RETAINED PARTIAL orphan (a row carrying a
//	PlatformCampaignID or a Result reconcile blob). ProcessJob reports those as
//	"reconciliation required" and never calls the dispatcher — deliberately, since a
//	human may already be reconciling the row upstream. Making Meta's name-idempotent
//	create re-dispatch such a row is a change to the SHARED retry path (it must not
//	re-dispatch a platform whose create is not idempotent), so it is its own piece of
//	work, not part of this lookup. Tracked under LFXV2-2665.
//
// errLookupAmbiguous marks every lookup outcome that leaves ABSENCE UNCONFIRMED,
// which createOutcomeAmbiguous then classifies like a 5xx rather than a clean
// failure. That covers a malformed-but-2xx body (missing data field, a matched row
// with no usable id or a non-numeric one) AND an enumeration we could not finish
// (a next link with no cursor, or the page cap reached with pages still pending):
// in both cases Meta DID respond and unexamined matches may remain.
//
// The classification is what makes the lookup worth having. A clean failure lets
// the dispatcher release the claim, and the retry re-POSTs the same deterministic
// name into an account where Meta enforces no uniqueness — a duplicate PAID
// campaign, the exact defect this lookup exists to prevent. Only a definite answer
// ("this name is absent", or "it exists but is unusable for a stated reason") may
// be a clean failure.
var errLookupAmbiguous = errors.New("meta lookup outcome ambiguous; cannot confirm absence")

// errLookupConflict marks the exact opposite outcome: the lookup SUCCEEDED and found the
// name occupied by a resource this create cannot adopt (a match that is not PAUSED, or
// whose objective differs from the requested one). Absence is not unconfirmed here —
// PRESENCE is confirmed, with a stated reason. Nothing was created, nothing can be
// adopted, and a retry re-reads the very same conflict rather than POSTing a duplicate, so
// this is a CLEAN failure. Wrapping it in errLookupAmbiguous would tell an operator to go
// verify in Ads Manager something the error already states, and would leave the dispatcher
// holding a partial for a create that provably never happened.
var errLookupConflict = errors.New("meta lookup found the name already in use by a resource that cannot be reused")

func (c *Client) findCampaignByName(ctx context.Context, accountID, name, expectedObjective string) (string, error) {
	filtering, err := json.Marshal([]map[string]string{{"field": "name", "operator": "EQUAL", "value": name}})
	if err != nil {
		return "", fmt.Errorf("meta campaign lookup: encoding name filter: %w", err)
	}
	basePath := "/" + accountID + "/campaigns?fields=id,status,objective&filtering=" + url.QueryEscape(string(filtering))

	// Follow pagination like listAdIDs does, so an empty first page with a next link
	// doesn't trick us into missing a match on a later page. Meta's Graph API can
	// return an empty first page under filtering (visibility/privacy constraints)
	// but still have results on subsequent pages.
	// Accumulate all matches across all pages before deciding if the lookup is
	// ambiguous or returns a unique campaign ID.
	var allMatches []struct {
		ID        string `json:"id"`
		Status    string `json:"status"`
		Objective string `json:"objective"`
	}
	after := ""
	page := 0
	for page < adDiscoveryMaxPages {
		path := basePath
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		var resp struct {
			// Data is a pointer slice so an absent `data` field (malformed 2xx) is
			// distinguishable from a present-but-empty `{"data":[]}` — see listAdIDs'
			// identical reasoning. A malformed body must NOT be read as "no match".
			Data *[]struct {
				ID        string `json:"id"`
				Status    string `json:"status"`
				Objective string `json:"objective"`
			} `json:"data"`
			Paging struct {
				Cursors struct {
					After string `json:"after"`
				} `json:"cursors"`
				Next string `json:"next"`
			} `json:"paging"`
		}
		if err := c.doRequest(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return "", err
		}
		if resp.Data == nil {
			return "", fmt.Errorf("meta campaign lookup for %q returned a 2xx response with no data field; cannot confirm absence: %w", name, errLookupAmbiguous)
		}
		if len(*resp.Data) > 0 {
			allMatches = append(allMatches, *resp.Data...)
		}
		// Empty page or final page; check for more pages.
		if resp.Paging.Next == "" {
			break // fully enumerated
		}
		after = strings.TrimSpace(resp.Paging.Cursors.After)
		if after == "" {
			// Ambiguous, not a clean failure: Meta says more pages exist and we cannot
			// read them, so unexamined matches may remain. Reporting a clean failure
			// releases the claim and lets a retry re-POST the same name.
			return "", fmt.Errorf("meta campaign lookup for %q has more pages but no cursor; cannot guarantee the campaign name is absent: %w", name, errLookupAmbiguous)
		}
		page++
	}
	if page >= adDiscoveryMaxPages && after != "" {
		// Reached page cap with pagination still pending: fail closed.
		return "", fmt.Errorf("meta campaign lookup for %q exceeded %d pages; too many campaigns with that name to enumerate: %w", name, adDiscoveryMaxPages, errLookupAmbiguous)
	}

	// No matches found.
	if len(allMatches) == 0 {
		return "", nil
	}

	// Multiple matches mean name is not a unique identifier — we can't
	// tell which is the intended campaign. Fail closed rather than
	// silently pick the first one, which could attach to an unrelated
	// campaign.
	if len(allMatches) > 1 {
		return "", fmt.Errorf("meta campaign lookup for %q matched %d existing campaigns; cannot disambiguate which is intended: %w", name, len(allMatches), errLookupAmbiguous)
	}

	// Single match: validate status=PAUSED and objective matches, then return the campaign ID.
	id := strings.TrimSpace(allMatches[0].ID)
	if id == "" {
		return "", fmt.Errorf("meta campaign lookup for %q matched an existing campaign with no usable id: %w", name, errLookupAmbiguous)
	}
	// Non-empty is not the same as safe to interpolate. The caller splices this id
	// straight into "/{campaignID}/adsets", so it gets the same numericIDRE gate every
	// other id-interpolating path in this client applies (UpdateCampaignStatus,
	// createAdSet). Ambiguous rather than a clean failure: a campaign with this name DOES
	// exist upstream — we just cannot address it — and reporting "nothing here" would let
	// a retry create a duplicate.
	if !numericIDRE.MatchString(id) {
		return "", fmt.Errorf("meta campaign lookup for %q matched an existing campaign with a non-numeric id %q; cannot use it: %w", name, id, errLookupAmbiguous)
	}
	// Validate the matched campaign is in PAUSED state. A non-PAUSED campaign is a
	// definite conflict (name already taken by a live campaign), not an ambiguous
	// lookup — a name match with ACTIVE status means the name IS taken and cannot
	// be reused. Return a definite error (not errLookupAmbiguous) so
	// createOutcomeAmbiguous treats it as a clean failure, not UNCONFIRMED.
	status := strings.TrimSpace(allMatches[0].Status)
	if status != "PAUSED" {
		return "", fmt.Errorf("meta campaign lookup for %q matched an existing campaign with status=%q (expected PAUSED); campaign name is already in use and cannot be reused: %w", name, status, errLookupConflict)
	}
	// Validate the matched campaign's objective matches the requested one. A
	// mismatch is a definite conflict (name already taken by a differently-
	// configured campaign), not an ambiguous lookup. Return a definite error (not
	// errLookupAmbiguous) so createOutcomeAmbiguous treats it as a clean failure.
	objective := strings.TrimSpace(allMatches[0].Objective)
	if objective != expectedObjective {
		return "", fmt.Errorf("meta campaign lookup for %q matched an existing campaign with objective=%q (expected %q); campaign name is already in use with a different objective and cannot be reused: %w", name, objective, expectedObjective, errLookupConflict)
	}
	return id, nil
}

// findAdSetByName mirrors findCampaignByName, scoped to the ad sets under a
// single already-resolved campaignID (the campaign's own name match already
// disambiguates the account, so no separate accountID filter is needed).
func (c *Client) findAdSetByName(ctx context.Context, campaignID, name string) (string, error) {
	filtering, err := json.Marshal([]map[string]string{{"field": "name", "operator": "EQUAL", "value": name}})
	if err != nil {
		return "", fmt.Errorf("meta ad set lookup: encoding name filter: %w", err)
	}
	basePath := "/" + campaignID + "/adsets?fields=id,status&filtering=" + url.QueryEscape(string(filtering))

	// Follow pagination like listAdIDs does, so an empty first page with a next link
	// doesn't trick us into missing a match on a later page.
	// Accumulate all matches across all pages before deciding if the lookup is
	// ambiguous or returns a unique ad set ID.
	var allMatches []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	after := ""
	page := 0
	for page < adDiscoveryMaxPages {
		path := basePath
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		var resp struct {
			Data *[]struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"data"`
			Paging struct {
				Cursors struct {
					After string `json:"after"`
				} `json:"cursors"`
				Next string `json:"next"`
			} `json:"paging"`
		}
		if err := c.doRequest(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return "", err
		}
		if resp.Data == nil {
			return "", fmt.Errorf("meta ad set lookup for %q returned a 2xx response with no data field; cannot confirm absence: %w", name, errLookupAmbiguous)
		}
		if len(*resp.Data) > 0 {
			allMatches = append(allMatches, *resp.Data...)
		}
		// Empty page or final page; check for more pages.
		if resp.Paging.Next == "" {
			break // fully enumerated
		}
		after = strings.TrimSpace(resp.Paging.Cursors.After)
		if after == "" {
			// Same reasoning as findCampaignByName: pagination we cannot follow leaves
			// absence unconfirmed, so this is ambiguous, not a clean failure.
			return "", fmt.Errorf("meta ad set lookup for %q has more pages but no cursor; cannot guarantee the ad set name is absent: %w", name, errLookupAmbiguous)
		}
		page++
	}
	if page >= adDiscoveryMaxPages && after != "" {
		// Reached page cap with pagination still pending: fail closed.
		return "", fmt.Errorf("meta ad set lookup for %q exceeded %d pages; too many ad sets with that name to enumerate: %w", name, adDiscoveryMaxPages, errLookupAmbiguous)
	}

	// No matches found.
	if len(allMatches) == 0 {
		return "", nil
	}

	// Multiple matches mean name is not a unique identifier — we can't
	// tell which is the intended ad set. Fail closed rather than
	// silently pick the first one, which could attach newly created ads
	// to an unrelated ad set.
	if len(allMatches) > 1 {
		return "", fmt.Errorf("meta ad set lookup for %q matched %d existing ad sets; cannot disambiguate which is intended: %w", name, len(allMatches), errLookupAmbiguous)
	}

	// Single match: validate status=PAUSED and return the ad set ID.
	id := strings.TrimSpace(allMatches[0].ID)
	if id == "" {
		return "", fmt.Errorf("meta ad set lookup for %q matched an existing ad set with no usable id: %w", name, errLookupAmbiguous)
	}
	// Same gate as the campaign lookup above: this id is interpolated into ad-create
	// paths, and an ad set with this name existing but being unaddressable is ambiguous,
	// not absent.
	if !numericIDRE.MatchString(id) {
		return "", fmt.Errorf("meta ad set lookup for %q matched an existing ad set with a non-numeric id %q; cannot use it: %w", name, id, errLookupAmbiguous)
	}
	// Validate the matched ad set is in PAUSED state. A non-PAUSED ad set is a
	// definite conflict (name already taken by a live ad set), not an ambiguous
	// lookup — a name match with ACTIVE status means the name IS taken and cannot
	// be reused. Return a definite error (not errLookupAmbiguous) so
	// createOutcomeAmbiguous treats it as a clean failure, not UNCONFIRMED.
	status := strings.TrimSpace(allMatches[0].Status)
	if status != "PAUSED" {
		return "", fmt.Errorf("meta ad set lookup for %q matched an existing ad set with status=%q (expected PAUSED); ad set name is already in use and cannot be reused: %w", name, status, errLookupConflict)
	}
	return id, nil
}

// accountPreflight models the fields read from the ad-account object during the
// account preflight (GET /act_<id>?fields=name,account_status,currency). The
// AdAccount node exposes the ISO 4217 currency CODE only — it does NOT expose a
// currency_offset field (only the separate Currency node does). The minor-unit
// multiplier used to encode the budget is derived from this code via
// currencyMinorUnitOffset before any mutating call.
type accountPreflight struct {
	Name          string `json:"name"`
	AccountStatus int    `json:"account_status"`
	Currency      string `json:"currency"`
}

// metaAccountStatusActive is Meta's account_status value for an ACTIVE ad account.
const metaAccountStatusActive = 1

// inactiveAccountStatusLabels maps the well-known non-active Meta account_status
// values to a human-readable reason. A campaign created against an account in one
// of these states would only fail at a later mutating call, so CreateCampaign
// refuses BEFORE any paid resource is created when the preflight reports one of
// these. account_status 0 (absent/unreported) and any value not listed here are
// treated as "not known-bad" and allowed through — this is a conservative block
// on definitively-disabled accounts, not a positive allowlist.
var inactiveAccountStatusLabels = map[int]string{
	2:   "disabled",
	3:   "unsettled",
	7:   "pending risk review",
	8:   "pending settlement",
	9:   "in grace period",
	100: "pending closure",
	101: "closed",
	// NOTE: 201 (ANY_ACTIVE) and 202 (ANY_CLOSED) are Meta AGGREGATE/filter values,
	// not per-account statuses — a real ad-account's account_status is never 201/202.
	// 201 in particular denotes an ACTIVE aggregate, so listing it here would reject
	// an active account. They are intentionally omitted from this known-bad map.
}

// currencyMinorUnitOffset is the AUTHORITATIVE map of the Meta ad-account
// currencies this client supports, each mapped to the factor that converts a
// whole-currency-unit budget into the minor units Meta expects. This map — NOT a
// default — is the single source of truth: a code that is not present is treated
// as UNSUPPORTED and fails before any mutating call (see currencyOffsetFor).
//
// The AdAccount node exposes only the ISO 4217 currency CODE (not a
// currency_offset field), so the offset is derived from this map rather than
// fetched. Two groups of entries:
//
//   - offset 1: the zero-decimal (no minor unit) currencies. Meta bills these in
//     whole units, so a budget must NOT be multiplied by 100 for them (the
//     JPY/KRW 100× over-spend bug).
//   - offset 100: the common two-decimal currencies Meta supports.
//
// A blank/absent code, or a well-formed-but-unrecognized one (e.g. a new or
// malformed code like "ZZZ"), returns ok=false from currencyOffsetFor so the
// caller fails BEFORE mutation instead of guessing 100 — which could silently
// encode a zero-decimal budget 100× too high. When a genuinely-supported currency
// is missing here, add it to this map (with the correct factor) rather than
// relying on a fall-through default.
//
// Three-decimal currencies are intentionally NOT special-cased: Meta bills ads in
// whole minor units, so two-decimal vs zero-decimal is the distinction that
// matters for budget encoding here — a three-decimal code is simply absent (and
// therefore rejected) until it is added deliberately with a verified factor.
var currencyMinorUnitOffset = map[string]int64{
	// Zero-decimal currencies (offset 1): no minor unit, billed in whole units.
	"BIF": 1, // Burundian Franc
	"CLP": 1, // Chilean Peso
	"DJF": 1, // Djiboutian Franc
	"GNF": 1, // Guinean Franc
	"ISK": 1, // Icelandic Krona
	"JPY": 1, // Japanese Yen
	"KMF": 1, // Comorian Franc
	"KRW": 1, // South Korean Won
	"MGA": 1, // Malagasy Ariary (5-subunit, but Meta treats as integer minor)
	"PYG": 1, // Paraguayan Guarani
	"RWF": 1, // Rwandan Franc
	"UGX": 1, // Ugandan Shilling
	"VND": 1, // Vietnamese Dong
	"VUV": 1, // Vanuatu Vatu
	"XAF": 1, // Central African CFA Franc
	"XOF": 1, // West African CFA Franc
	"XPF": 1, // CFP Franc
	// These are ALSO offset-1 for the Meta Marketing API despite having minor
	// units in general ISO usage — Meta bills ad amounts in whole units for them.
	// Verified against developers.facebook.com/docs/marketing-api/currencies.
	"IDR": 1, // Indonesian Rupiah
	"HUF": 1, // Hungarian Forint
	"COP": 1, // Colombian Peso
	"CRC": 1, // Costa Rican Colon
	"TWD": 1, // New Taiwan Dollar

	// Two-decimal currencies (offset 100): the common ISO 4217 codes Meta
	// supports as ad-account currencies. A code outside this set is rejected, not
	// assumed to be two-decimal.
	"USD": 100, // US Dollar
	"EUR": 100, // Euro
	"GBP": 100, // Pound Sterling
	"AUD": 100, // Australian Dollar
	"CAD": 100, // Canadian Dollar
	"CHF": 100, // Swiss Franc
	"CNY": 100, // Chinese Yuan
	"DKK": 100, // Danish Krone
	"HKD": 100, // Hong Kong Dollar
	"INR": 100, // Indian Rupee
	"MXN": 100, // Mexican Peso
	"NOK": 100, // Norwegian Krone
	"NZD": 100, // New Zealand Dollar
	"PLN": 100, // Polish Zloty
	"SEK": 100, // Swedish Krona
	"SGD": 100, // Singapore Dollar
	"THB": 100, // Thai Baht
	"TRY": 100, // Turkish Lira
	"ZAR": 100, // South African Rand
	"BRL": 100, // Brazilian Real
	"ILS": 100, // Israeli New Shekel
	"PHP": 100, // Philippine Peso
	"MYR": 100, // Malaysian Ringgit
	"AED": 100, // UAE Dirham
	"SAR": 100, // Saudi Riyal
	"CZK": 100, // Czech Koruna
	"RON": 100, // Romanian Leu
	"ARS": 100, // Argentine Peso
	"BDT": 100, // Bangladeshi Taka
	"BOB": 100, // Bolivian Boliviano
	"DZD": 100, // Algerian Dinar
	"EGP": 100, // Egyptian Pound
	"GTQ": 100, // Guatemalan Quetzal
	"HNL": 100, // Honduran Lempira
	"KES": 100, // Kenyan Shilling
	"MOP": 100, // Macanese Pataca
	"NGN": 100, // Nigerian Naira
	"NIO": 100, // Nicaraguan Cordoba
	"PEN": 100, // Peruvian Sol
	"PKR": 100, // Pakistani Rupee
	"QAR": 100, // Qatari Riyal
	"UYU": 100, // Uruguayan Peso
}

// currencyOffsetFor derives the minor-unit multiplier for an ISO 4217 currency
// code returned by the account preflight, using currencyMinorUnitOffset as the
// authoritative supported-currency set. It returns (offset, true) only for a code
// present in that map, and (0, false) for a blank/absent code OR a well-formed
// code that is not in the map (an unknown/malformed currency such as "ZZZ"). The
// caller must fail before mutation on a false result rather than guessing 100 —
// which for a zero-decimal currency would over-encode the budget 100×.
func currencyOffsetFor(currency string) (int64, bool) {
	code := strings.ToUpper(strings.TrimSpace(currency))
	if code == "" {
		return 0, false
	}
	off, ok := currencyMinorUnitOffset[code]
	return off, ok
}

// copyEnvelope carries a parsed Graph error's structured fields onto e. It is the ONE place every
// non-2xx path does this — do()'s normal one, its truncated-body one (a complete envelope followed
// by a connection closed on a mismatched Content-Length) and its Retry-After-over-cap abort, and
// the /adimages upload's non-2xx parse — so none can drop a field another keeps (the upload's
// over-cap abort in throttleWait copies the same fields from the APIError it was handed): a bid
// refusal blaming bid_amount must classify the same whether or not the read ended cleanly.
// Message is deliberately not copied; each path sets it.
func (e *APIError) copyEnvelope(g *graphError) {
	e.Type = g.Type
	e.Code = g.Code
	e.FBTraceID = g.FBTraceID
	e.ErrorSubcode = g.ErrorSubcode
	e.blameFields = g.blameFieldSpecs()
	e.IsTransient = g.IsTransient
	// Only an envelope the identity check accepted counts as read (see do(), uploadVideo and
	// uploadImageAttempt).
	e.EnvelopeParsed = g.trusted
}

// graphErrorEnvelope models the Graph API error body: {"error": {...}}.
type graphErrorEnvelope struct {
	Error *graphError `json:"error"`
}

type graphError struct {
	Message   string `json:"message"`
	Type      string `json:"type"`
	Code      int    `json:"code"`
	FBTraceID string `json:"fbtrace_id"`
	// ErrorSubcode is the Marketing API's finer-grained error number, 0 when absent.
	ErrorSubcode int `json:"error_subcode"`
	// ErrorData carries error_data, whose blame_field_specs names the request field(s) at
	// fault. Kept raw and read only through blameFieldSpecs, which bounds it.
	ErrorData json.RawMessage `json:"error_data"`
	// IsTransient is Graph's own "retrying may succeed" flag. Read only to CLASSIFY a write.
	IsTransient bool `json:"is_transient"`
	// trusted records that the raw body this envelope was decoded from passed
	// identityjson.Check. Set by do() and the two uploads, never decoded.
	trusted bool
}

// Bounds on what blameFieldSpecs retains from an untrusted body: a real spec names one or two
// short field paths, so anything past these is dropped rather than held.
const (
	maxBlameFieldSpecs    = 16
	maxBlameFieldDepth    = 8
	maxBlameFieldNameSize = 128
)

// blameFieldSpecs reads error_data.blame_field_specs — documented in the Marketing API error
// reference (https://developers.facebook.com/docs/marketing-api/error-reference) as "an array,
// where each element of the array is a blame_field_spec which indicates a single field from the
// API spec that is at fault", each spec itself an array naming the field and its location, e.g.
// [["daily_budget"]]. error_data is documented as an object; a JSON-encoded string carrying the
// same object is accepted too. Anything else, or anything past the bounds above, yields nothing.
func (g *graphError) blameFieldSpecs() [][]string {
	if g == nil || len(g.ErrorData) == 0 {
		return nil
	}
	raw := []byte(g.ErrorData)
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		raw = []byte(encoded)
	}
	var data struct {
		BlameFieldSpecs []json.RawMessage `json:"blame_field_specs"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return nil
	}
	var out [][]string
	for _, specRaw := range data.BlameFieldSpecs {
		if len(out) >= maxBlameFieldSpecs {
			break
		}
		var spec []string
		if json.Unmarshal(specRaw, &spec) != nil || len(spec) == 0 || len(spec) > maxBlameFieldDepth {
			continue
		}
		ok := true
		for _, name := range spec {
			if name == "" || len(name) > maxBlameFieldNameSize {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, spec)
		}
	}
	return out
}

// graphRateLimitCodes are Graph/Marketing API error codes that indicate
// throttling, which Meta commonly returns as an HTTP 400 (not a 429): 4 =
// application request-limit reached, 17 = user request-limit reached, 32 =
// page-level throttling, 341 = temporary app-level limit, 613 = ad-account
// rate limit, 80004 = ad-account/business-use-case throttling (Marketing API).
// These are retried with the same backoff as a 429.
var graphRateLimitCodes = map[int]bool{4: true, 17: true, 32: true, 341: true, 613: true, 80004: true}

// APIError is returned when the Meta API responds with a non-2xx status.
type APIError struct {
	StatusCode int
	Method     string
	Path       string
	// Message is the Graph API error message when present, else the raw body.
	Message string
	// Type, Code, and FBTraceID carry the Graph error envelope's diagnostic
	// fields. They let callers distinguish invalid-params from auth failures
	// (which often share HTTP 400/400) and quote Meta's trace id in support
	// tickets. They are zero-valued when the body isn't a Graph error envelope.
	Type      string
	Code      int
	FBTraceID string
	// ErrorSubcode is the envelope's error_subcode, 0 when absent.
	ErrorSubcode int
	// IsTransient is the envelope's is_transient flag. EnvelopeParsed records that a Graph error
	// envelope was actually read onto this error (copyEnvelope), so a classifier can tell "Meta
	// said X" from "we never read what Meta said". Both are read only to classify a write
	// (ClassifyAdSetWrite); every other caller ignores them.
	IsTransient    bool
	EnvelopeParsed bool
	// blameFields is error_data.blame_field_specs, bounded (see blameFieldSpecs). Unexported and
	// never rendered by Error(): it is read only to CLASSIFY a refusal — which request field
	// Meta blamed — never to describe one.
	blameFields [][]string
	// EnvelopeUnreadable marks a non-2xx whose Graph error envelope could NOT be read —
	// the body was oversized or the read failed, so Code is absent because we never got
	// it, not because Meta omitted it. The two are indistinguishable from the fields
	// above, and the difference decides a create's fate: Meta reports rate limiting as an
	// HTTP 400 carrying a rate-limit Code far more often than as a 429, so a 400 with no
	// Code reads as a clean semantic rejection. Classify an unread envelope that way and
	// a shed create — which Meta may already have committed — is reported as definitely
	// failed, the claim is released, and the retry duplicates a PAID campaign.
	// createOutcomeAmbiguous treats this as ambiguous for exactly that reason.
	EnvelopeUnreadable bool
}

// UpstreamStatus implements domain.UpstreamStatusCarrier: the HTTP status the platform
// answered with, and nothing else from the response — so the async create job can report it
// (issue #208) without any path that could reach the body.
func (e *APIError) UpstreamStatus() int { return e.StatusCode }

func (e *APIError) Error() string {
	// Mirror the TS behavior of not leaking full bodies to callers while still
	// surfacing status; include the parsed message when available, plus the Graph
	// diagnostic fields (type/code/fbtrace_id) when present — fbtrace_id in
	// particular is essential when opening a Meta support ticket.
	var b strings.Builder
	if e.Message != "" {
		fmt.Fprintf(&b, "meta API %s %s failed (%d): %s", e.Method, e.Path, e.StatusCode, e.Message)
	} else {
		fmt.Fprintf(&b, "meta API %s %s failed (%d) with no error details in the response body", e.Method, e.Path, e.StatusCode)
	}
	if e.Type != "" {
		fmt.Fprintf(&b, " (type: %s", e.Type)
		if e.Code != 0 {
			fmt.Fprintf(&b, ", code: %d", e.Code)
		}
		b.WriteString(")")
	} else if e.Code != 0 {
		fmt.Fprintf(&b, " (code: %d)", e.Code)
	}
	if e.FBTraceID != "" {
		fmt.Fprintf(&b, " [fbtrace_id: %s]", e.FBTraceID)
	}
	return b.String()
}

// transportError wraps a failure of the HTTP round-trip itself (httpClient.Do)
// that happened AFTER the request was plausibly sent (mid-flight timeout,
// unexpected EOF, connection reset): the server may or may not have processed
// it, so the outcome is AMBIGUOUS. This is distinct from a pre-send failure
// (access token missing, body encode, request build, or a pre-connect dial
// error — see isPreSendDialError), where the request never reached Meta and a
// mutation definitely did not happen. Callers use it to decide whether a failed
// create is "may exist" (ambiguous) vs "not created". Mirrors the reddit client.
type transportError struct {
	Method string
	Path   string
	Err    error
}

func (e *transportError) Error() string {
	return fmt.Sprintf("meta API %s %s: %v", e.Method, e.Path, e.Err)
}
func (e *transportError) Unwrap() error { return e.Err }

// isPreSendDialError reports whether a httpClient.Do error clearly happened
// BEFORE any request bytes could have reached Meta (DNS resolution failure,
// connection refused, or no route/network unreachable). Such a failure means the
// request was NOT sent, so it must NOT be treated as an ambiguous "may exist"
// transportError. A failure AFTER a connection is established (mid-flight
// timeout, unexpected EOF) is genuinely ambiguous and IS wrapped as
// transportError. Mirrors the reddit client.
func isPreSendDialError(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	return false
}

// uploadStageError marks a variant failure that happened during the /adimages upload,
// BEFORE any adcreative or ad request was attempted.
//
// The distinction is about which object the ambiguity applies to. createOutcomeAmbiguous asks
// "may this request have been applied?", and for the upload the honest answer is yes — but the
// object it may have applied to is a library IMAGE, not an ad. The upload is content-addressed
// and idempotent, so REPEATING THE UPLOAD re-derives the same hash and a landed image costs
// nothing. Stated as a property of repeating the upload, not as a promise about re-dispatch:
// an upload shortfall persists as a terminal created_degraded campaign, which the orchestrator
// reuses as-is, so a normal re-dispatch never reaches this call again.
// The ad and creative, by contrast, are definitely absent at this point.
//
// It deliberately does NOT implement the ambiguity interface: the caller checks for this type
// FIRST and words the step for the stage that actually failed.
type uploadStageError struct {
	variant int
	err     error
}

func (e *uploadStageError) Error() string {
	return fmt.Sprintf("upload image for variant %d: %v", e.variant, e.err)
}

func (e *uploadStageError) Unwrap() error { return e.err }

// createOutcomeAmbiguous reports whether a failed mutating request MAY have been
// applied by Meta despite the error — i.e. the request plausibly reached the
// server and its outcome is unknowable. It is the single source of truth shared
// by the campaign and ad/creative create paths so they classify identically:
//   - transportError: the round-trip failed AFTER a connection was established
//     (a pre-connect dial error is NOT wrapped as transportError, so it never
//     reaches here), so the request may have been received;
//   - *APIError with a 5xx status: Meta received it and may have committed the
//     mutation before erroring.
//   - *APIError with a 3xx status: redirect following is force-disabled (see
//     noFollow), so a 3xx is surfaced here rather than followed. A 3xx on a
//     mutating request is NOT a definite rejection — Meta may have committed the
//     create and then returned a redirect — so it is ambiguous like a 5xx.
//
// A 429 that survives the retry budget is ambiguous too: it is a throttle, not a
// rejection, so it establishes neither "not applied" nor "the name is absent".
//
// A definite 4xx (Meta rejected it), or any pre-send failure (token missing,
// body encode/build, a pre-connect dial error), means NOT applied → returns
// false so the caller returns a clean (nil, err) / "failed" rather than "may
// exist". Mirrors the reddit client's createOutcomeAmbiguous.
func createOutcomeAmbiguous(err error) bool {
	// A malformed-but-2xx lookup response (missing data field, or a matched row
	// with no usable id) means Meta DID respond — it just can't be read as a
	// confirmed absence — so it is ambiguous exactly like a 5xx, not a clean
	// failure. See findCampaignByName/findAdSetByName.
	if errors.Is(err, errLookupAmbiguous) {
		return true
	}
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	// A 5xx may follow a committed create.
	if ae.StatusCode >= 500 {
		return true
	}
	// 429 is the one 4xx that is NOT a semantic rejection. Reaching here means the
	// bounded retry in doRequest was EXHAUSTED (or aborted on an over-cap
	// Retry-After), so this is a throttle we never got past — and a throttle says
	// nothing about what happened to the request. Two distinct callers need that:
	//   - a mutating call may have been shed AFTER Meta committed the node, so a
	//     clean-failure classification invites a blind retry that duplicates a PAID
	//     campaign;
	//   - the name LOOKUP exists to confirm ABSENCE, and a throttled lookup confirms
	//     nothing, so the caller must be told to verify in Ads Manager rather than
	//     be handed a bare failure.
	// Unlike the 3xx case below this is deliberately NOT gated on the method: the
	// 3xx gate asks "could this have created something?", while 429 also has to
	// answer "did we establish absence?", and a GET cannot answer that either.
	// The HTTP status alone does not identify a Meta throttle. Meta reports rate
	// limiting as an HTTP 429 OR, commonly, as an HTTP 400 carrying a Graph error
	// envelope with a known rate-limit code — doRequest already treats both as
	// retryable for exactly that reason, and preserves the code on the APIError it
	// finally returns. Recognising only 429 here would classify an exhausted
	// HTTP-400 throttle as a clean rejection, which is the more common shape of the
	// two on the Marketing API, so the whole guard would miss its main case.
	if ae.StatusCode == http.StatusTooManyRequests || graphRateLimitCodes[ae.Code] {
		return true
	}
	// The rate-limit-code check above can only fire on an envelope we actually read. When
	// the body was oversized or unreadable there is no Code to test, and the absence is
	// evidence of nothing: the most common throttle shape on the Marketing API is a 400
	// whose rate-limit code lives in that very body. Treating it as a clean rejection is
	// the same duplicate-a-paid-campaign failure the check above exists to prevent, just
	// reached by a different route — so an unread envelope is ambiguous, not clean.
	if ae.EnvelopeUnreadable {
		return true
	}
	// A 3xx on a MUTATING request reached a responder and may have committed a
	// resource before redirecting — UNCONFIRMED. A 3xx on a GET is not a create, so
	// it stays non-ambiguous. Gating on the method (rather than treating every 3xx
	// as ambiguous) keeps this helper's contract correct for any caller, not just
	// the create path — and makes it genuinely identical to the reddit client.
	return ae.StatusCode >= 300 && ae.StatusCode < 400 && isMutatingMethod(ae.Method)
}

// blamesField reports whether Meta's error_data.blame_field_specs names field as a top-level
// request field (a spec whose first element is field).
func (e *APIError) blamesField(field string) bool {
	for _, spec := range e.blameFields {
		if len(spec) > 0 && spec[0] == field {
			return true
		}
	}
	return false
}

// ErrCampaignNotServable marks an ACTIVATE refused BEFORE any mutating call because the
// campaign cannot serve (e.g. its ad set has zero ads). It is a local/state condition, not a
// platform failure — the dispatcher maps it to a client 409, not a 503. Exposed as a sentinel
// so the dispatcher can classify it across the package boundary via IsNotServable. Mirrors the
// LinkedIn client's sentinel of the same name.
var ErrCampaignNotServable = errors.New("campaign cannot be made servable")

// IsNotServable reports whether err is (or wraps) ErrCampaignNotServable — an activate refused
// up front because the campaign has nothing to serve.
func IsNotServable(err error) bool { return errors.Is(err, ErrCampaignNotServable) }

// IsOutcomeUnconfirmed reports whether a mutating-request error (e.g. from
// UpdateCampaignStatus) leaves the outcome UNKNOWABLE — the request may have been applied by
// Meta even though it errored (a transportError, a 5xx, or a 3xx on a mutating method). A
// definite 4xx or a proven pre-send failure returns false. Exposes the same classifier the
// create paths use so a toggle caller can distinguish "may already reflect the change" from
// "definitely not applied". It also honors any error reporting Unconfirmed() bool — a
// partialCascadeError (campaign applied, a child then failed) is partially applied and must be
// treated as unconfirmed even if its underlying child error is a definite 4xx. Mirrors
// reddit.IsOutcomeUnconfirmed.
func IsOutcomeUnconfirmed(err error) bool {
	var u interface{ Unconfirmed() bool }
	if errors.As(err, &u) && u.Unconfirmed() {
		return true
	}
	return createOutcomeAmbiguous(err)
}

// Campaign run states for UpdateCampaignStatus (Meta's Campaign.status enum values).
const (
	StatusActive = "ACTIVE"
	StatusPaused = "PAUSED"

	// adDiscoveryPageSize is the per-page limit for GET /{adSetID}/ads when discovering ads
	// to cascade a status change to. A broker ad set holds only a handful of ads, so one page
	// almost always suffices; the value is a comfortable upper bound.
	adDiscoveryPageSize = 100
	// adDiscoveryMaxPages bounds the paging loop as a runaway guard (a pathological ad set or
	// a paging cursor that never terminates can't spin forever). 100 pages × 100 ads is far
	// beyond any real broker-created ad set.
	adDiscoveryMaxPages = 100
)

// UpdateCampaignStatus sets an existing campaign's status to ACTIVE or PAUSED. Meta's Graph
// API updates a node via POST to the node id itself with the changed field, so this POSTs
// /{campaignID} with {"status": ...} (the same status enum the create path sets). campaignID
// is validated numeric (numericIDRE) before interpolation to prevent path/query injection.
func (c *Client) UpdateCampaignStatus(ctx context.Context, campaignID, status string) error {
	campaignID = strings.TrimSpace(campaignID)
	if campaignID == "" {
		return fmt.Errorf("meta: campaign id is required")
	}
	if !numericIDRE.MatchString(campaignID) {
		return fmt.Errorf("meta: invalid campaign id %q: must be numeric", campaignID)
	}
	if status != StatusActive && status != StatusPaused {
		return fmt.Errorf("meta: status must be %q or %q, got %q", StatusActive, StatusPaused, status)
	}
	if err := c.doRequest(ctx, http.MethodPost, "/"+campaignID, map[string]any{"status": status}, nil); err != nil {
		return fmt.Errorf("meta: update campaign %s status to %s: %w", campaignID, status, err)
	}
	return nil
}

// UpdateCampaignAndChildrenStatus sets status on the campaign and, when an ad set id is
// supplied, on the ad set AND each ad under it — the platform side of the campaign status
// toggle. CreateCampaign PAUSES the campaign, ad set, and every ad, so toggling only the
// campaign to ACTIVE would leave the ad set/ads PAUSED and the campaign would not serve.
//
// The ads are DISCOVERED via GET /{adSetID}/ads and each is POSTed to ACTIVE/PAUSED. Since
// LFXV2-3295 the campaign result ALSO records the created ad ids (CampaignResult.Ads), so this
// discovery is now a deliberate choice rather than a necessity: the persisted list names only
// the ads THIS service created at dispatch, while the live enumeration also picks up ads added
// to the ad set afterwards — and an ad left serving because the toggle never knew about it is
// exactly the partial activation this cascade exists to prevent. Discovery is also self-healing
// against a result blob written by an older version, which carries no Ads at all. Meta gates a
// child's serving by its parent's status ("all the objects below it automatically inherit"
// a paused/archived parent), so ordering is STATUS-DEPENDENT to avoid a partial activation
// leaving paid delivery running:
//   - ACTIVATE: the ad-set-and-ads step FIRST (the ad set, THEN each discovered ad), and the
//     campaign flipped ACTIVE LAST — the still-paused campaign gates every child until that
//     final flip, so a failure BEFORE any child mutation leaves NOTHING serving (a clean,
//     definite failure). But once the FIRST child mutation may have landed (the ad set POST, or
//     a later ad), the outcome is Unconfirmed even though the paused campaign still prevents
//     serving — a reconciler cannot assume the change was rolled back. classifyCascadeErr
//     encodes exactly this: mutatedBefore || ambiguous → partial/Unconfirmed.
//   - PAUSE: campaign FIRST (delivery stops at the gate immediately), then the ad set, then ads.
//
// An empty adSetID toggles the campaign alone — but this is allowed only on PAUSE (a degraded
// create can still be paused); ACTIVATE with no ad set id is REJECTED, since a campaign with no
// ad set cannot serve.
func (c *Client) UpdateCampaignAndChildrenStatus(ctx context.Context, campaignID, adSetID, status string) error {
	return c.updateCampaignTree(ctx, campaignID, adSetID, status, false, nil)
}

// ActivateCampaignHolding is the ACTIVATE cascade with both holds (#550, gap 14). holdAdSet leaves
// the ad set's own status untouched, so an ad set a user deliberately paused stays PAUSED
// (LFXV2-2665 product decision, 2026-10-13): its ads are still activated and the campaign flipped
// last, so a later resume of that ad set alone is enough to serve. And every discovered ad whose
// id is in heldAdIDs — an ad an operator paused through the per-ad lever, still on record — is NOT
// posted, so it stays PAUSED while its siblings, the ad set (unless held) and the campaign are
// activated. An empty heldAdIDs and a false holdAdSet is exactly UpdateCampaignAndChildrenStatus's
// ACTIVATE. Every other rule is the full cascade's.
func (c *Client) ActivateCampaignHolding(ctx context.Context, campaignID, adSetID string, holdAdSet bool, heldAdIDs []string) error {
	held := make(map[string]bool, len(heldAdIDs))
	for _, id := range heldAdIDs {
		held[id] = true
	}
	return c.updateCampaignTree(ctx, campaignID, adSetID, StatusActive, holdAdSet, held)
}

// updateCampaignTree is the shared body of the cascades. holdAdSet leaves the ad set's own status
// untouched on ACTIVATE, and heldAds names ads it leaves untouched on ACTIVATE; neither is set on
// PAUSE.
func (c *Client) updateCampaignTree(ctx context.Context, campaignID, adSetID, status string, holdAdSet bool, heldAds map[string]bool) error {
	if status == StatusActive && strings.TrimSpace(adSetID) == "" {
		return fmt.Errorf("meta: cannot activate campaign %s: no ad set id is known, so the tree cannot be made servable", campaignID)
	}
	// Validate ids BEFORE any HTTP (pre-flight): a malformed persisted id is a definite,
	// retry-won't-help failure, so fail cleanly with NOTHING applied.
	campaignID = strings.TrimSpace(campaignID)
	if !numericIDRE.MatchString(campaignID) {
		return fmt.Errorf("meta: invalid campaign id %q: must be numeric", campaignID)
	}
	adSetID = strings.TrimSpace(adSetID)
	if adSetID != "" && !numericIDRE.MatchString(adSetID) {
		return fmt.Errorf("meta: invalid ad set id %q: must be numeric", adSetID)
	}
	if status == StatusActive {
		// Children first (still gated by the paused campaign), campaign last.
		if err := c.updateAdSetAndAds(ctx, adSetID, status, false, holdAdSet, heldAds); err != nil {
			return err
		}
		if err := c.UpdateCampaignStatus(ctx, campaignID, status); err != nil {
			return &partialCascadeError{stage: "campaign activate", err: err}
		}
		return nil
	}
	// PAUSE: campaign gate first (stops delivery now), then the children.
	if err := c.UpdateCampaignStatus(ctx, campaignID, status); err != nil {
		return err
	}
	return c.updateAdSetAndAds(ctx, adSetID, status, true, false, nil)
}

// updateAdSetAndAds POSTs the status to the ad set and each discovered ad. mutatedBefore says
// whether an upstream change has already committed (the PAUSE path flips the campaign first):
// when false (the ACTIVATE path, before the campaign flip), a DEFINITE 4xx or a discovery
// failure is a CLEAN error (nothing serving yet); an ambiguous failure (5xx/transport) is
// Unconfirmed. When true, any failure is Unconfirmed. An empty adSetID is a no-op. holdAdSet
// skips the ad set's own POST (its ads are still updated) — see ActivateCampaignHolding.
// heldAds skips each named ad's POST on ACTIVATE (#550, gap 14) — see ActivateCampaignHolding.
func (c *Client) updateAdSetAndAds(ctx context.Context, adSetID, status string, mutatedBefore, holdAdSet bool, heldAds map[string]bool) error {
	if adSetID == "" {
		return nil
	}
	activating := !mutatedBefore && status == StatusActive
	// DISCOVER-FIRST: list the ads BEFORE mutating anything. Discovery is a GET (no side
	// effect), so on the activate path (mutatedBefore==false) a discovery failure or the
	// zero-ads guard below is still a CLEAN, nothing-mutated error — matching the LinkedIn
	// sibling (discover creatives, refuse zero before touching the campaign). The previous
	// order (ad set POST first, then discover) turned a legitimately-degraded zero-ads campaign
	// into a non-converging 503 loop: it re-POSTed the ad set ACTIVE and then returned an
	// Unconfirmed partial every retry. Discovering first lets zero ads return a deterministic
	// not-servable error the dispatcher maps to 409 ("reprovision"), and re-POSTs nothing.
	adIDs, err := c.listAdIDs(ctx, adSetID)
	if err != nil {
		// Discovery is a READ that runs before any mutation on the activate path, so it is NOT
		// classified through createOutcomeAmbiguous (which treats every 5xx/transport as
		// ambiguous — correct only for a MUTATING call that may have committed). A pre-mutation
		// read failure applied nothing, so it is CLEAN; it is only a partial (Unconfirmed) when a
		// prior mutation already landed (mutatedBefore — e.g. the PAUSE path flipped the campaign
		// first). Mirrors the LinkedIn finder path exactly.
		if mutatedBefore {
			return &partialCascadeError{stage: "ad discovery", err: err}
		}
		// Render the cause with %v, NOT %w: a pre-mutation READ failure is CLEAN, but the
		// underlying error is often a transportError/5xx that createOutcomeAmbiguous (which
		// unwraps via errors.As) would treat as ambiguous → IsOutcomeUnconfirmed → a spurious
		// 503. Stringizing the cause breaks the unwrap chain so this stays a clean, definite
		// failure. (The mutatedBefore branch above intentionally KEEPS it ambiguous/partial.)
		return fmt.Errorf("meta: ad discovery for ad set %s failed (nothing was mutated): %v", adSetID, err)
	}
	// On ACTIVATE, a tree with ZERO ads can never serve — Meta creation treats per-variant ad
	// failures as non-fatal, so a degraded broker campaign can legitimately have an ad set but
	// no ads. Refuse BEFORE any mutation so this is a clean not-servable error (nothing changed
	// upstream → the dispatcher returns a deterministic 409, not a transient 503). PAUSE with
	// zero ads is fine (nothing to pause) and passes through.
	if activating && len(adIDs) == 0 {
		return fmt.Errorf("%w: meta ad set %s has no ads, so the campaign cannot serve", ErrCampaignNotServable, adSetID)
	}
	// Mutate BOTTOM-UP: ads first, then the ad set. Every child stays gated by the still-paused
	// campaign on the activate path, so the ordering contract ("children before the campaign
	// flip") holds. Once the FIRST ad POST may have committed, subsequent failures are partial
	// applications (mutatedBefore=true).
	for _, adID := range adIDs {
		// An ad an operator deliberately paused stays PAUSED on ACTIVATE (#550, gap 14): only what
		// this cascade (or the create) paused is switched back on.
		if status == StatusActive && heldAds[adID] {
			continue
		}
		if err := c.doRequest(ctx, http.MethodPost, "/"+adID, map[string]any{"status": status}, nil); err != nil {
			return classifyCascadeErr("ad", err, mutatedBefore)
		}
		mutatedBefore = true
	}
	if holdAdSet {
		return nil
	}
	if err := c.doRequest(ctx, http.MethodPost, "/"+adSetID, map[string]any{"status": status}, nil); err != nil {
		return classifyCascadeErr("ad set", err, mutatedBefore)
	}
	return nil
}

// classifyCascadeErr decides whether a cascade-step error is Unconfirmed. Once an upstream
// change may have committed (mutatedBefore, or an ambiguous outcome), it is a
// partialCascadeError (Unconfirmed). Otherwise — the activate path before the campaign flip,
// with a DEFINITE failure (a 4xx / clean rejection) — nothing is serving yet, so it is a clean
// error the caller may treat as "not applied".
func classifyCascadeErr(stage string, err error, mutatedBefore bool) error {
	if mutatedBefore || createOutcomeAmbiguous(err) {
		return &partialCascadeError{stage: stage, err: err}
	}
	return fmt.Errorf("meta: %s update failed: %w", stage, err)
}

// listAdIDs discovers the ad ids under an ad set via GET /{adSetID}/ads (the Graph API ads
// edge returns {"data":[{"id":...}], "paging":{...}}). It follows paging (via the opaque
// after cursor) so a large ad set is fully covered, bounded by adDiscoveryMaxPages. A returned
// ad with a missing/non-numeric id FAILS discovery (fail-closed) rather than being skipped —
// a skipped ad would make discovery look complete and let the cascade persist ACTIVE while
// that ad stays PAUSED.
func (c *Client) listAdIDs(ctx context.Context, adSetID string) ([]string, error) {
	var ids []string
	after := ""
	seen := make(map[string]struct{})
	for page := 0; page < adDiscoveryMaxPages; page++ {
		// Build the request path OURSELVES from the cursor. Do NOT reuse Meta's absolute
		// paging.next URL: it carries the access_token (and appsecret_proof) as query params,
		// which would then be sent in the URL and copied into apiError/transportError — and the
		// toggle service logs those errors. Passing only the opaque `after` cursor keeps the
		// credential out of any persisted/logged path.
		path := "/" + adSetID + "/ads?fields=id&limit=" + strconv.Itoa(adDiscoveryPageSize)
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		var resp struct {
			// Data is a POINTER slice so an ABSENT/null `data` field is distinguishable from a
			// present-but-empty `{"data":[]}`. A malformed 2xx body like `{}` or `null` decodes
			// with Data == nil (field absent) and CANNOT prove the ad set has no ads, whereas an
			// intentional empty page is `{"data":[]}` (Data non-nil, len 0). Decoding both to a
			// plain nil slice would let a `{}` body read as "fully enumerated, zero ads" and flip
			// the campaign ACTIVE while ads stay PAUSED — the fail-open trap this cascade forbids.
			// Mirrors the LinkedIn discovery path's `Elements *[]...` presence check.
			Data *[]struct {
				ID string `json:"id"`
			} `json:"data"`
			Paging struct {
				Cursors struct {
					After string `json:"after"`
				} `json:"cursors"`
				Next string `json:"next"`
			} `json:"paging"`
		}
		if err := c.doRequest(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, err
		}
		if resp.Data == nil {
			// 2xx but no `data` field: the body is malformed and we cannot prove the ad set's ads
			// were enumerated. Fail closed rather than report a spurious complete-empty result.
			return nil, fmt.Errorf("ad discovery for ad set %s returned a 2xx response with no data field; cannot confirm all ads were enumerated", adSetID)
		}
		for _, a := range *resp.Data {
			id := strings.TrimSpace(a.ID)
			if !numericIDRE.MatchString(id) {
				// The edge returned an ad but its id is missing/non-numeric — we can't PATCH
				// it. Silently skipping would make discovery look complete and let the cascade
				// persist ACTIVE while this ad stays PAUSED (the fail-open trap the
				// fail-not-truncate guards close). Fail instead.
				return nil, fmt.Errorf("ad discovery for ad set %s returned an ad with no usable id", adSetID)
			}
			ids = append(ids, id)
		}
		// No `next` link means this was the last page; an empty `after` cursor with a `next`
		// link present is malformed (can't advance) → treat as incomplete.
		if resp.Paging.Next == "" {
			return ids, nil // fully enumerated
		}
		after = strings.TrimSpace(resp.Paging.Cursors.After)
		if after == "" {
			return nil, fmt.Errorf("ad discovery for ad set %s has more pages but no cursor; cannot guarantee all ads were enumerated", adSetID)
		}
		if _, dup := seen[after]; dup {
			return nil, fmt.Errorf("ad discovery for ad set %s did not terminate (repeated paging cursor)", adSetID)
		}
		seen[after] = struct{}{}
	}
	// Reached the page cap with a cursor still pending: discovery is INCOMPLETE, so fail
	// rather than silently truncate.
	return nil, fmt.Errorf("ad discovery for ad set %s exceeded %d pages; too many ads to enumerate", adSetID, adDiscoveryMaxPages)
}

// partialCascadeError marks a status cascade that applied to SOME of the campaign/ad set/ads
// but then failed on another entity: the run state is PARTIALLY applied. Because the cascade
// order is status-dependent (on ACTIVATE the ad set/ads are flipped BEFORE the campaign; on
// PAUSE the campaign first), a partial error does NOT imply the campaign itself changed — only
// that the tree is not uniformly at the requested status. Its Unconfirmed() reports true so
// IsOutcomeUnconfirmed treats it as "may be applied — verify before retrying" rather than
// "not modified"; a retry re-runs the idempotent cascade. Mirrors the reddit client.
type partialCascadeError struct {
	stage string
	err   error
}

func (e *partialCascadeError) Error() string {
	// Does NOT assert which entity changed: with the status-dependent ordering a partial
	// cascade can occur before OR after the campaign flip. States only that the status change
	// is partially applied / unconfirmed.
	return "meta: status change partially applied (" + e.stage + " step failed; verify before retrying): " + e.err.Error()
}
func (e *partialCascadeError) Unwrap() error     { return e.err }
func (e *partialCascadeError) Unconfirmed() bool { return true }

// isMutatingMethod reports whether an HTTP method can create/modify server state,
// so a 3xx on it may hide a committed mutation. Mirrors the reddit client.
func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// rawBody is an `out` for do that receives a 2xx body's bytes UNDECODED. Every other `out` is
// json.Unmarshal'd inside do, where a syntax-invalid 2xx becomes a transportError — the right
// answer for a create (it may have committed) but not for a read whose caller can degrade an
// unreadable answer more narrowly than failing the whole call. fetchAccountAdSetBudgets is that
// caller: a body it cannot decode leaves only the ad-set budgets unknown (PR #316 review).
// Everything before the decode — status, throttle, size and read-error classification — is
// unchanged.
type rawBody struct{ b []byte }

// doRequest performs a Graph API call and decodes the JSON body into out.
// It honors ctx via http.NewRequestWithContext. A 429 (rate-limited) response is
// retried up to retryMax times with a bounded backoff (honoring Retry-After when
// present), since CreateCampaign issues several sequential Graph API calls that
// can trip Meta's per-app/account rate limits mid-flow.
func (c *Client) doRequest(ctx context.Context, method, path string, body map[string]any, out any) error {
	return c.do(ctx, method, path, body, out, true)
}

// doCreate is doRequest for a POST that CREATES a node, where repeating the request
// is not safe.
//
// The retry loop cannot repeat a create on a throttle. This client's own premise —
// the one createOutcomeAmbiguous is built on — is that a throttle may arrive AFTER
// Meta committed the node: that is why an exhausted 429, and the far more common
// HTTP-400-with-rate-limit-code form, are classified as UNCONFIRMED rather than as
// clean rejections. Retrying inside doRequest would act on the opposite premise and
// re-POST a create that may already exist, producing two campaigns (or ad sets, or
// ads) with the same name inside ONE call. The find-by-name reconciliation that makes
// creates idempotent runs at the START of the flow, not between retry attempts, so it
// cannot see or clean up the duplicate — and a duplicate the caller never learns about
// is exactly the outcome this whole file exists to prevent.
//
// So a throttled create returns the rate-limit error immediately, and the caller
// classifies it through createOutcomeAmbiguous as UNCONFIRMED so the operator is told
// to verify the campaign in Ads Manager before retrying.
//
// It does NOT self-heal on the next run. findCampaignByName / findAdSetByName are
// gated on CampaignInput.ReconcileByName, which nothing in internal/dispatch sets —
// the reconciliation this file adds is dormant infrastructure awaiting a safe-resume
// signal through the orchestrator (see internal-platform-meta.md). Until that is
// wired, an UNCONFIRMED create is resolved by a person looking at Ads Manager, not by
// a later pass adopting the node. Losing the in-call retry still costs only an extra
// round trip on a throttle that was a clean pre-commit rejection; keeping it would
// risk a duplicate inside ONE call that no later pass — dormant or not — could
// distinguish from the original.
//
// Idempotent POSTs — the status updates in UpdateCampaignStatus and friends, which
// assert a desired state rather than creating a node — keep using doRequest and its
// retry, since repeating them changes nothing.
func (c *Client) doCreate(ctx context.Context, path string, body map[string]any, out any) error {
	return c.do(ctx, http.MethodPost, path, body, out, false)
}

// readCappedBody reads at most maxResponseBody+1 bytes (one past the cap, so a truncation is
// detectable: io.LimitReader signals EOF, not an error, at its limit), then DRAINS whatever
// remains — bounded — before closing.
//
// The drain is what lets net/http return the connection to the idle pool. A body that is
// closed with bytes still unread cannot be reused, so the transport opens a fresh TCP+TLS
// connection for the next call. On the RETRY path that is precisely backwards: an oversized
// or throttled response is followed by another request to the same host, so each retry would
// pay a new handshake at the moment Meta is already rate-limiting the service — more load on
// the endpoint asking us to slow down. The sibling clients (googleads, linkedin, reddit,
// twitter, hubspot, microsoft) all drain-then-close for this reason; this client did not.
//
// The drain is BOUNDED by the same cap rather than an unbounded io.Copy: a hostile or
// runaway body must not be read into the process just to be discarded, which is the memory
// problem this service bounds everywhere else. A body larger than the drain limit simply
// does not get connection reuse — the correct trade, since the alternative is unbounded read.
func readCappedBody(body io.ReadCloser) ([]byte, error) {
	raw, readErr := io.ReadAll(io.LimitReader(body, maxResponseBody+1))
	// Drain regardless of readErr: a read error still leaves bytes buffered, and discarding
	// them costs nothing when there are none.
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxResponseBody))
	_ = body.Close()
	return raw, readErr
}

// errRequestContextAlreadyDone marks a request this client never attempted because the
// CALLER's context was already cancelled or past its deadline when do was entered.
//
// It is attached at THAT check and nowhere else. A context error observed any later — out
// of http.Client.Do, or on a retry attempt after the first — can land with bytes already on
// the wire, and this marker's whole value is that it PROVES the failing request never left
// this process. Widening it to any context error would turn that proof into a guess.
//
// It mirrors googleads.errTokenContextAlreadyDone, which guards that client's token leg for
// the same reason. Meta has no token leg — the access token is long-lived and carried as a
// header — so the entry to do is where the equivalent check belongs, and do is the single
// path every Graph call in this client takes.
//
// It WRAPS the context error rather than replacing it, so errors.Is(err, context.Canceled)
// and context.DeadlineExceeded keep answering for every existing caller.
var errRequestContextAlreadyDone = errors.New("meta: the request was not attempted; the caller's context was already done")

// do is the shared workhorse. retryThrottle=false suppresses ONLY the throttle retry;
// every other classification (transport ambiguity, oversized/unreadable bodies, the
// Retry-After abort) is identical, so a create and a read disagree about repeating a
// request and about nothing else.
func (c *Client) do(ctx context.Context, method, path string, body map[string]any, out any, retryThrottle bool) error {
	// Entry-time only — see errRequestContextAlreadyDone. Without it a caller that had
	// already cancelled got the context error back out of http.Client.Do wrapped as a
	// transportError, which ProbeNotSent does not recognise: the probe then charged Meta's
	// upstream-call series with an error sample for a request Meta never received.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errRequestContextAlreadyDone, err)
	}

	if c.creds.AccessToken == "" {
		return fmt.Errorf("meta access token is not configured")
	}

	var encoded []byte
	if body != nil && method == http.MethodPost {
		var err error
		encoded, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request body: %w", err)
		}
	}

	for attempt := 0; attempt <= retryMax; attempt++ {
		var reqBody io.Reader
		if encoded != nil {
			reqBody = bytes.NewReader(encoded)
		}

		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+c.creds.AccessToken)
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			// A Do error that clearly happened BEFORE the request could be sent (DNS
			// failure, connection refused, no route) means NOT sent — return it plain
			// so callers treat a create as "not applied". A failure after a connection
			// was established (mid-flight timeout, EOF) is genuinely ambiguous: wrap it
			// as transportError so callers treat a create as "may exist". Mirrors the
			// reddit client.
			if isPreSendDialError(err) {
				return fmt.Errorf("meta API %s %s: %w", method, path, err)
			}
			return &transportError{Method: method, Path: path, Err: err}
		}

		// Read one byte past the cap so a truncation is detectable: io.LimitReader
		// returns EOF (not an error) at the limit, so an oversized body would
		// otherwise be silently truncated and mis-parsed as a valid short response.
		retryAfter := c.parseRetryAfter(resp)
		status := resp.StatusCode
		// Reads capped, then drains bounded before closing so the connection can be reused
		// on the retry below rather than forcing a new handshake while throttled.
		raw, readErr := readCappedBody(resp.Body)

		if readErr == nil && int64(len(raw)) > maxResponseBody {
			// Oversized body: we can't trust the payload, but the STATUS must still be
			// preserved for the same reason as a read failure below — a mutating 3xx/5xx
			// (or a 2xx) may reflect a committed create, and stripping the status would
			// mis-classify it as a definite failure and invite a duplicate on retry. A
			// 2xx is ambiguous (transportError); a non-2xx carries its status via
			// *APIError. (An oversized error/redirect body is anomalous, but we classify
			// on status, not payload.)
			if status >= 200 && status < 300 {
				// A 2xx with an oversized body is a SUCCESS when the caller decodes no
				// response (out == nil, e.g. a status update): there is nothing to parse, so
				// the unreadable body doesn't matter and the mutation is confirmed. Only when
				// we NEEDED the body (out != nil) is it ambiguous.
				if out == nil {
					return nil
				}
				return &transportError{Method: method, Path: path, Err: fmt.Errorf("response exceeds %d bytes", maxResponseBody)}
			}
			// EnvelopeUnreadable, because this branch returns BEFORE env is unmarshalled
			// and could not have populated it anyway: raw holds only the first
			// maxResponseBody+1 bytes of a larger body, so it is truncated JSON. Without
			// the flag this is a bare 400, which createOutcomeAmbiguous reads as a clean
			// semantic rejection — and Meta's most common throttle shape is a 400 whose
			// rate-limit code sits in the body we just failed to read.
			return &APIError{
				StatusCode: status, Method: method, Path: path,
				Message:            fmt.Sprintf("response exceeds %d bytes", maxResponseBody),
				EnvelopeUnreadable: true,
			}
		}

		// Meta reports throttling either as HTTP 429 or, commonly, as HTTP 400 with
		// a Graph error envelope whose code is a known rate-limit code. Treat both
		// as retryable with the same bounded backoff. The envelope is only consumed
		// on the non-2xx paths (throttle detection here and the error/abort branches
		// below), so only unmarshal it then — a 2xx success body never populates it.
		var env graphErrorEnvelope
		if status < 200 || status >= 300 {
			decodeErr := json.Unmarshal(raw, &env)
			if env.Error != nil {
				// Whether the decoded envelope can be TRUSTED as what Meta said. Two conditions,
				// both required:
				//   - the schema decode SUCCEEDED. encoding/json keeps decoding past a type
				//     mismatch and leaves the mismatched field at its zero value, so
				//     {"code":100,"is_transient":"true"} yields Code=100, IsTransient=false and an
				//     error — a half-read envelope that would otherwise read as a definite refusal;
				//   - the identity check accepts the raw body: the decoder keeps the last of a
				//     duplicated (or case-folded) key and substitutes U+FFFD silently, so a body
				//     carrying two codes decodes to one of them.
				// Only a trusted envelope may mark the APIError EnvelopeParsed — the gate a definite
				// "nothing was changed" (ClassifyAdSetWrite) requires. The partially decoded fields
				// are still copied exactly as before, so throttle detection and logging are unchanged.
				env.Error.trusted = decodeErr == nil && identityjson.Check(raw) == nil
			}
		}
		// isThrottle is the CLASSIFICATION — "Meta shed this request" — and is deliberately
		// kept separate from throttled, which is the narrower "and we are going to retry it".
		// Collapsing the two (clearing one flag for creates) also discarded the classification,
		// and the terminal read-error path below needs it: it is what tells
		// createOutcomeAmbiguous that a create may have committed before the shed.
		isThrottle := status == http.StatusTooManyRequests ||
			(status < 200 || status >= 300) && env.Error != nil && graphRateLimitCodes[env.Error.Code]
		// A create never repeats itself (see doCreate), so it never enters the retry branch —
		// but it is still a throttle, and must be consumed as final while carrying everything
		// that says so.
		throttled := isThrottle && retryThrottle

		// A read error (e.g. connection closed early on a mismatched Content-Length)
		// must not be treated as a complete response: even if the partial body
		// happens to parse, propagate the error rather than reporting a false
		// success. But do NOT short-circuit a throttled response we're about to
		// retry (its body is discarded anyway) — only fail when we would otherwise
		// consume this response as final.
		if readErr != nil && (!throttled || attempt >= retryMax) {
			// A read failure on a 2xx is AMBIGUOUS: Meta committed the mutation but we
			// couldn't read the result — wrap it as transportError so a create is
			// treated as "may exist". Mirrors the reddit client wrapping 2xx read/decode
			// failures as transportError.
			if status >= 200 && status < 300 {
				// As with the oversized case: a 2xx is a SUCCESS when out == nil (no response
				// to read), so an unreadable body doesn't downgrade a confirmed mutation to
				// ambiguous. Only a caller that needed the body sees a transportError.
				if out == nil {
					return nil
				}
				return &transportError{Method: method, Path: path, Err: fmt.Errorf("read response body: %w", readErr)}
			}
			// A read failure on a NON-2xx still must preserve the HTTP status: a
			// mutating 3xx (redirect, not followed) or 5xx may have committed the create
			// before the unreadable body, and createOutcomeAmbiguous classifies on the
			// *APIError status. Returning a plain error here would strip the status and
			// silently turn an ambiguous create into a definite "failed" — the exact
			// duplicate-on-retry risk the no-follow + ambiguity handling exists to close.
			//
			// A truncated read does NOT imply an unusable envelope: the common shape is a
			// complete JSON body followed by a connection closed early on a mismatched
			// Content-Length, so `raw` often parses. Whatever did parse is carried onto the
			// APIError — and for a shed create that is load-bearing, not decoration. Meta
			// reports rate limiting as an HTTP 400 with a Graph rate-limit code far more often
			// than as a 429, and createOutcomeAmbiguous classifies on Code for exactly that
			// reason. Dropping the code here would hand it a bare 400, which reads as a clean
			// semantic rejection — and a blind retry on a create that Meta may already have
			// committed duplicates a PAID campaign.
			readErrAPI := &APIError{
				StatusCode: status, Method: method, Path: path,
				Message: fmt.Sprintf("read response body: %v", readErr),
			}
			if env.Error != nil {
				readErrAPI.copyEnvelope(env.Error)
			} else {
				// The truncated body did NOT parse, so there is no code to carry and the
				// paragraph above does not apply. A missing code here means "we never read
				// it", not "Meta sent none" — the same unknowable state as the oversized
				// branch, and it must classify the same way rather than defaulting to a
				// bare status that reads as a clean rejection.
				readErrAPI.EnvelopeUnreadable = true
			}
			return readErrAPI
		}

		if throttled && attempt < retryMax {
			if retryAfter > 0 {
				// The server DECLARED when the limit clears. If that exceeds our cap,
				// sleeping only maxRetryWait would retry while Meta is still throttling
				// — burning attempts and stalling this synchronous flow — so ABORT with
				// the rate-limit error instead of clamping (mirrors the twitter/reddit
				// clients). Only when the server gives no usable reset do we fall back to
				// a capped exponential backoff.
				if retryAfter > maxRetryWait {
					// Preserve the Graph envelope's diagnostics (Type/Code/FBTraceID and
					// original message) on the abort — support may need them exactly when a
					// rate limit is hit — rather than discarding them for a bare message.
					// Report the RAW Retry-After header as authoritative: parseRetryAfter
					// CLAMPS an oversized reset to maxRetryWait+1s (a sentinel used only to
					// trip this cap comparison), so `retryAfter` here can read "1m1s" even
					// when the server sent "600" or a far-future HTTP-date. The raw header
					// is what actually needs to be debugged against upstream.
					rawRetryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
					abortErr := &APIError{
						StatusCode: status, Method: method, Path: path,
						Message: fmt.Sprintf("rate-limit reset (Retry-After: %q) exceeds max wait %s; aborting", rawRetryAfter, maxRetryWait),
					}
					if env.Error != nil {
						abortErr.copyEnvelope(env.Error)
						if env.Error.Message != "" {
							abortErr.Message = fmt.Sprintf("%s (Graph: %s)", abortErr.Message, env.Error.Message)
						}
					}
					return abortErr
				}
				if c.onRetrySleep != nil {
					c.onRetrySleep()
				}
				if err := sleepCtx(ctx, retryAfter); err != nil {
					// A request HAS already been sent (the 429 proves the platform received it), so a
					// cancellation or deadline while waiting to retry leaves the outcome AMBIGUOUS,
					// not "not applied". A bare ctx error matches neither transportError nor
					// APIError, so createOutcomeAmbiguous would report false and the caller would be
					// told a mutation that may have committed definitely did not — and retry it,
					// double-creating a campaign that spends real budget. Wrapped so the ambiguity
					// survives, exactly as the Google Ads client does.
					return &transportError{Method: method, Path: path, Err: err}
				}
				continue
			}
			// No server-declared reset: capped exponential backoff, from the shared
			// helper the /adimages upload loop also uses.
			if c.onRetrySleep != nil {
				c.onRetrySleep()
			}
			if err := sleepCtx(ctx, c.backoffDelay(attempt)); err != nil {
				// A request HAS already been sent (the 429 proves the platform received it), so a
				// cancellation or deadline while waiting to retry leaves the outcome AMBIGUOUS,
				// not "not applied". A bare ctx error matches neither transportError nor
				// APIError, so createOutcomeAmbiguous would report false and the caller would be
				// told a mutation that may have committed definitely did not — and retry it,
				// double-creating a campaign that spends real budget. Wrapped so the ambiguity
				// survives, exactly as the Google Ads client does.
				return &transportError{Method: method, Path: path, Err: err}
			}
			continue
		}

		if status < 200 || status >= 300 {
			apiErr := &APIError{StatusCode: status, Method: method, Path: path}
			if env.Error != nil {
				// Preserve the Graph envelope's diagnostic fields so callers can
				// distinguish invalid-params vs auth failures and quote the trace id.
				apiErr.copyEnvelope(env.Error)
			}
			if env.Error != nil && env.Error.Message != "" {
				apiErr.Message = env.Error.Message
			} else if snippet := strings.TrimSpace(string(raw)); snippet != "" {
				// Non-Graph or malformed error body: surface a truncated snippet of the
				// raw body so the real reason isn't lost. REDACT FIRST. This branch is
				// reached exactly when the body is NOT a Graph diagnostic — a proxy/CDN/WAF
				// page, an HTML error, or a reflection of the request we just sent. This
				// client authenticates with an `Authorization: Bearer` HEADER (doRequest
				// sets it and never appends access_token to the query), so a reflection
				// that echoes request headers echoes a live token — which is why
				// redactCredentials handles the Bearer form as well as key=value. The
				// query-string form is not this client's own auth, but it still appears in
				// bodies that echo a Meta-constructed paging.next URL, so both are covered.
				// safeErrSummary at the log call bounds and sanitizes this text but does NOT
				// redact it, so the only place the credential can be removed is here, before
				// it enters the error chain at all.
				apiErr.Message = truncate(c.redactSecrets(snippet), 300)
			}
			return apiErr
		}

		if sink, ok := out.(*rawBody); ok {
			// The caller classifies the bytes itself — see rawBody.
			sink.b = raw
			return nil
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				// A 2xx we can't decode is AMBIGUOUS: Meta committed the mutation but we
				// can't read the id. Wrap as transportError so a create is treated as
				// "may exist". Mirrors the reddit client.
				return &transportError{Method: method, Path: path, Err: fmt.Errorf("decode response: %w", err)}
			}
		}
		return nil
	}

	return &APIError{StatusCode: http.StatusTooManyRequests, Method: method, Path: path,
		Message: fmt.Sprintf("exhausted %d retries after rate limiting", retryMax)}
}

// parseRetryAfter returns how long to wait before retrying a 429, or 0 if no
// usable header is present. Meta returns Retry-After either as a delay in seconds
// or as an HTTP-date; both forms are honored. Never returns a negative duration.
func (c *Client) parseRetryAfter(resp *http.Response) time.Duration {
	v := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if v == "" {
		return 0
	}
	// Delay-seconds form. ParseInt into an int64 (not Atoi, whose platform int can
	// overflow on 32-bit and silently drop a real, if outsized, value) and CLAMP
	// before multiplying: time.Duration(n)*time.Second wraps NEGATIVE for n beyond
	// ~9.2e9, which would make the caller retry far too early. Any n strictly above
	// the max-wait ceiling (in seconds) already exceeds the cap, so report a
	// duration just over maxRetryWait and let the caller's own cap apply — never
	// perform the wrapping multiply. Mirrors internal/platform/twitter/client.go.
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n <= 0 {
			return 0
		}
		if n > int64(maxRetryWait/time.Second) {
			return maxRetryWait + time.Second
		}
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(c.timeNow()); d > 0 {
			// Clamp an outsized HTTP-date reset the same way, so a far-future date
			// can't wait past the point of usefulness (the caller also caps to
			// maxRetryWait, but keep the two branches consistent).
			if d > maxRetryWait {
				return maxRetryWait + time.Second
			}
			return d
		}
	}
	return 0
}

// sleepCtx waits for d, returning early if ctx is cancelled.
// backoffDelay computes the capped exponential wait for retry attempt `attempt`
// (0-based) when the server declared NO reset. It is the SINGLE definition of that
// schedule: do()'s retry loop and the /adimages upload loop both call it, so the two
// paths cannot drift apart. They did drift — the upload path once ignored the attempt
// number entirely and waited retryBaseDelay every time, turning the documented
// 1s/2s/4s schedule into 1s/1s/1s — and a shared helper is what makes repeating that
// a compile-time impossibility rather than a review catch.
//
// The shift is on the ATTEMPT NUMBER, so the caller must thread it in; the cap keeps a
// long tail from exceeding maxRetryWait.
func (c *Client) backoffDelay(attempt int) time.Duration {
	wait := c.retryBaseDelay * time.Duration(1<<uint(attempt))
	if wait > maxRetryWait {
		wait = maxRetryWait
	}
	return wait
}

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

// ---------------------------------------------------------------------------
// Validation helpers (mirror the TS helpers)
// ---------------------------------------------------------------------------

var geoCodeRE = regexp.MustCompile(`^[A-Z]{2}$`)

var dateRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// accountIDRE matches a Meta ad-account id in its documented "act_<digits>" form.
// AccountID is interpolated into every Graph path ("/"+accountID+"/campaigns"),
// so a non-empty check is not enough: a value carrying '/', '?', '#', '..', or
// whitespace could redirect a request to a different endpoint. Anchored so the
// whole value must match. Mirrors the anchored-regex approach in
// internal/platform/twitter/client.go (accountIDRe).
var accountIDRE = regexp.MustCompile(`^act_[0-9]+$`)

// ErrInvalidAccountID reports that a caller-supplied account id is not an
// act_<digits> Meta ad account id, mirroring googleads.ErrNotACustomerID and
// reddit.ErrInvalidAccountID — lets a caller errors.Is-classify this failure instead
// of matching on the message text.
var ErrInvalidAccountID = errors.New("meta-ads: not an ad account id")

// ValidateAccountID checks accountID against the same act_<digits> shape accountIDRE
// enforces elsewhere in this package, so a dispatcher can reject a malformed id before
// resolving (and decrypting) any stored credential — mirrors googleads.ValidateCustomerID's
// ordering.
func ValidateAccountID(accountID string) error {
	if !accountIDRE.MatchString(accountID) {
		return fmt.Errorf("%w: %q: must be act_<digits>", ErrInvalidAccountID, accountID)
	}
	return nil
}

// numericIDRE matches a purely numeric Meta object id (Page id, Pixel id). Meta
// object ids are decimal strings; validating the format up front stops a malformed
// id (e.g. "PIX9") from creating a campaign/ad set that then fails at creative or
// promoted-object time, leaving an orphaned paid resource.
var numericIDRE = regexp.MustCompile(`^[0-9]+$`)

func validateRegistrationURL(raw string) error {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	// Require an absolute URL with a real hostname. parsed.Host can be a
	// port-only authority (e.g. "https://:443" parses to Host==":443" with an
	// empty Hostname()), which is not a valid destination — check Hostname().
	if err != nil || !parsed.IsAbs() || parsed.Hostname() == "" {
		return fmt.Errorf("registration URL is not a valid URL")
	}
	// Reject embedded userinfo (user[:password]@host): an ad destination never
	// needs URL credentials, and buildUTMURL would otherwise forward the password
	// to Meta as the creative click URL and echo it in the success step, leaking a
	// basic-auth secret. Mirrors the reddit client's validateRegistrationURL.
	if parsed.User != nil {
		return fmt.Errorf("registration URL must not contain embedded credentials (userinfo)")
	}
	if parsed.Scheme != "https" {
		return fmt.Errorf("registration URL must use HTTPS")
	}
	// url.Parse does not validate the query. buildUTMURL rebuilds the URL via
	// u.Query() (which SILENTLY drops a pair it can't parse — e.g. one containing an
	// unescaped ';' or bad percent-encoding), so the ad's click URL could differ
	// from what the caller supplied. Reject a query that ParseQuery can't cleanly
	// parse, before any mutating call.
	if _, qerr := url.ParseQuery(parsed.RawQuery); qerr != nil {
		return fmt.Errorf("registration URL has a malformed query string")
	}
	return nil
}

// validateVariantImageURL validates an OPTIONAL per-variant creative image URL.
// An empty value is valid and means "no image" — the creative is then built as a
// bare link ad, exactly as before this field existed.
//
// This runs BEFORE any mutating call (alongside the copy-limit checks) on purpose.
// The image is attached per-variant as link_data.picture inside the creative loop,
// where a rejection is non-fatal — by then the paid campaign and ad set already
// exist. A malformed URL is a deterministic caller error that we can detect with no
// network at all, so detecting it up front turns "orphaned paid campaign with no
// ads" into a clean pre-spend rejection. Mirrors validateRegistrationURL's checks
// and its rationale.
func validateVariantImageURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	// Require an absolute URL with a real hostname, for the same reason as
	// validateRegistrationURL: parsed.Host can be a port-only authority (e.g.
	// "https://:443" parses to Host==":443" with an empty Hostname()).
	if err != nil || !parsed.IsAbs() || parsed.Hostname() == "" {
		return fmt.Errorf("image URL is not a valid URL")
	}
	// Reject embedded userinfo (user[:password]@host). Meta FETCHES this URL
	// server-side, so credentials embedded in it would be handed to Meta in the
	// creative body as link_data.picture — a basic-auth secret must not travel that
	// path. (The URL is deliberately kept out of error strings and Steps; this check
	// closes the remaining route by which it reaches a third party at all.) Mirrors
	// validateRegistrationURL.
	if parsed.User != nil {
		return fmt.Errorf("image URL must not contain embedded credentials (userinfo)")
	}
	if parsed.Scheme != "https" {
		return fmt.Errorf("image URL must use HTTPS")
	}
	return nil
}

// validateVariantImage validates a variant's OPTIONAL creative image across BOTH
// ways of supplying one, and is the single pre-spend gate for the image fields.
//
// Meta offers two mutually-exclusive ways to put an image on a link creative, and
// this client supports both:
//
//   - BY URL — ImageURL lands in object_story_spec.link_data.picture. Meta fetches
//     the URL server-side, so this service never dereferences it and brings none of
//     the SSRF surface that would come with fetching. One JSON create, no upload.
//   - BY STORED BYTES — ImageAssetID names an asset uploaded against the brief; the
//     dispatcher resolves it to ImageBytes, which are POSTed to /act_<id>/adimages
//     and the returned account-scoped hash lands in link_data.image_hash.
//
// They are exclusive because the FIELDS are: Meta documents picture as "Specify
// this field or image_hash but not both." A variant supplying both is therefore a
// caller error with no correct interpretation — picking one silently would attach
// an image the caller did not choose — so it is REFUSED HERE, locally, before any
// upstream call is made. Deferring to Meta would mean discovering it at the
// per-variant creative step, where the paid campaign and ad set already exist and
// the rejection is non-fatal: money spent, no ad.
//
// Note what this refusal does NOT precede. An earlier revision claimed it ran
// "before any credential is used"; that is false on the production path.
// MetaDispatcher.Dispatch calls resolveMetaCredentials first, which loads, decrypts
// and decodes the stored token before it ever constructs a client or reaches
// CreateCampaign — so by the time this validator runs, the credential has already
// been used. The value here is spend-safety (no campaign or ad set exists yet), not
// credential avoidance.
//
// Nor is any other check a pre-credential one: MetaDispatcher.resolveVariantAssets runs
// later in the same Dispatch body, still AFTER that first resolveMetaCredentials call, so
// it too is pre-upstream/pre-spend rather than pre-credential (its own godoc says so). No
// validation on this path should be relied on as a credential-avoidance boundary.
//
// Both empty is valid and means "no image": the creative is built as a bare link
// ad, exactly as before either field existed.
func validateVariantImage(v AdVariant) error {
	hasURL := strings.TrimSpace(v.ImageURL) != ""
	// The ASSET REFERENCE is what the caller supplied, so it is what the exclusivity
	// check must read. Keying off ImageBytes instead would make the refusal depend on
	// whether resolution had already run, so a config naming both would slip through
	// on any path that validates before resolving.
	hasAsset := strings.TrimSpace(v.ImageAssetID) != "" || len(v.ImageBytes) > 0
	if hasURL && hasAsset {
		return fmt.Errorf("image URL and image asset id are mutually exclusive; Meta accepts link_data.picture or link_data.image_hash but not both — supply one")
	}
	return validateVariantImageURL(v.ImageURL)
}

// callerValueList renders caller-supplied values, each through domain.CallerValue, joined
// with ", ". It serves the geo PreflightRefusals and the success-path "Geo targets
// dropped/skipped" Steps lines alike: Steps are saved on the create job, so a dropped entry
// that is a URL (or any other non-code text) must read "(value withheld)" there too.
func callerValueList(vs []string) string {
	shown := make([]string, len(vs))
	for i, v := range vs {
		shown[i] = domain.CallerValue(v)
	}
	return strings.Join(shown, ", ")
}

// validateGeoTargets uppercases, trims, and filters to ISO-2 codes; defaults to
// ["US"] when nothing valid remains (mirrors validateGeoTargets).
func validateGeoTargets(geoTargets []string) []string {
	valid := make([]string, 0, len(geoTargets))
	seen := make(map[string]struct{}, len(geoTargets))
	for _, g := range geoTargets {
		up := strings.ToUpper(strings.TrimSpace(g))
		// Check shape and ISO 3166-1 alpha-2 membership (so a well-shaped but bogus
		// code like "XX"/"ZZ" is dropped), and exclude countries Meta does not allow
		// as ad targets (see metaIneligibleCountries) — ISO membership is not the
		// same as Meta targeting eligibility.
		if _, ok := iso3166Alpha2[up]; !ok || !geoCodeRE.MatchString(up) || metaIneligibleCountries[up] {
			continue
		}
		// Dedupe in first-seen order so ["us","US"] yields ["US"], not ["US","US"].
		if _, dup := seen[up]; dup {
			continue
		}
		seen[up] = struct{}{}
		valid = append(valid, up)
	}
	if len(valid) == 0 {
		return []string{"US"}
	}
	return valid
}

// metaIneligibleCountries are ISO 3166-1 codes that are NOT valid Meta ad-targeting
// countries; ISO membership alone would otherwise let them through and be rejected
// only after the campaign is created. This is deliberately a curated exclusion list
// rather than a positive allowlist: ISO 3166-1 assigns codes for uninhabited and
// special territories that carry no Meta ad market, and for a handful of countries
// Meta/OFAC exclude on policy grounds. It covers the two known leak classes:
//
//  1. Policy/sanctions exclusions. CU/IR/KP remain under active comprehensive OFAC
//     sanctions programs. RU is excluded because Meta's ads policy bans targeting
//     Russia; SY is kept excluded pending confirmation of Meta's current targeting
//     eligibility (OFAC terminated its comprehensive Syria program effective
//     2025-07-01, so that is no longer the basis).
//  2. Uninhabited / non-targetable territories that are assigned ISO codes but are
//     not Meta ad-geolocation countries (no resident audience to target), so a
//     campaign targeting them would be created and then fail at the ad-set step.
//
// NOTE: this is best-effort, not Meta's authoritative ad-geolocation set. If a
// still-ISO-valid but non-targetable code slips through, Meta rejects the ad-set
// POST (after the PAUSED campaign is created) and the returned error surfaces the
// created campaign id for cleanup. A maintained targetable-country allowlist would
// be stricter; that is intentionally deferred to keep this list auditable.
var metaIneligibleCountries = map[string]bool{
	"CU": true, // Cuba (comprehensively sanctioned)
	"IR": true, // Iran (comprehensively sanctioned)
	"KP": true, // North Korea (comprehensively sanctioned)
	"RU": true, // Russia (Meta ads policy prohibits targeting; not OFAC-comprehensive)
	"SY": true, // Syria (Meta ads-eligibility caution; not OFAC-comprehensive as of 2025-07-01)
	// Uninhabited / non-targetable ISO territories (no Meta ad market).
	"AQ": true, // Antarctica (no resident population)
	"BV": true, // Bouvet Island (uninhabited)
	"HM": true, // Heard Island and McDonald Islands (uninhabited)
	"TF": true, // French Southern Territories (no permanent population)
	"GS": true, // South Georgia and the South Sandwich Islands (no permanent population)
	"UM": true, // United States Minor Outlying Islands (no permanent population)
}

// iso3166Alpha2 (the large ISO 3166-1 alpha-2 lookup table) lives in
// countries.go to keep the static data out of the core client logic.

// regulatedCountries require a Universal Ads Declaration / regional compliance
// and are excluded from API targeting (mirrors REGULATED_COUNTRIES).
var regulatedCountries = map[string]bool{"SG": true, "TW": true, "KR": true}

// ---------------------------------------------------------------------------
// Objective / placement / name / UTM builders
// ---------------------------------------------------------------------------

// buildPromotedObject is the promoted_object of the objective's own mapping. customConversionID is
// normalized (NormalizeCustomConversion); set, it takes the pixel's place, which is then not required.
func buildPromotedObject(objective, pageID, pixelID, customConversionID string) (map[string]any, error) {
	params, ok := objectiveParams[objective]
	if !ok {
		// Defensive: an unknown objective should never reach here (CreateCampaign
		// validates it up front), but silently treating it as "no promoted object"
		// would be a subtle mis-config if a future caller/refactor bypasses that.
		return nil, fmt.Errorf("unknown objective %s", domain.CallerValue(objective))
	}
	switch params.PromotedObjectType {
	case PromotedObjectPageID:
		return map[string]any{"page_id": pageID}, nil
	case PromotedObjectPixelID:
		if customConversionID != "" {
			return customConversionPromotedObject(customConversionID), nil
		}
		trimmed := strings.TrimSpace(pixelID)
		if trimmed == "" {
			return nil, fmt.Errorf("pixelID must be a non-empty string for %s objective", domain.CallerValue(objective))
		}
		// An empty-only check lets a malformed pixel id (e.g. "PIX9") through; the
		// campaign would then be created and Meta would reject the promoted object at
		// ad-set creation, leaving an orphan. Meta Pixel ids are numeric, so validate
		// the format here — buildPromotedObject runs before any mutating call.
		if !numericIDRE.MatchString(trimmed) {
			return nil, fmt.Errorf("pixelID %s is malformed for %s objective: Meta Pixel IDs are numeric strings", domain.CallerValue(trimmed), domain.CallerValue(objective))
		}
		return map[string]any{"pixel_id": trimmed, "custom_event_type": DefaultConversionEvent}, nil
	default:
		return nil, nil
	}
}

// buildPlacementTargeting is the placement part of the ad set's targeting. It is empty for automatic
// placements: Meta reads an absent publisher_platforms as all of them.
func buildPlacementTargeting(over Placement) (map[string]any, error) {
	if err := CheckAutomaticPlacements(over); err != nil {
		return nil, err
	}
	if over.Automatic {
		return map[string]any{}, nil
	}
	if err := CheckPlacements(over); err != nil {
		return nil, err
	}
	pl := mergePlacements(over)

	var publisherPlatforms, facebookPositions, instagramPositions, threadsPositions []string
	// Track membership in a set so addPlatform is O(1) rather than a linear scan
	// of publisherPlatforms on every call (the slice preserves insertion order).
	seenPlatforms := make(map[string]struct{})
	addPlatform := func(p string) {
		if _, ok := seenPlatforms[p]; !ok {
			seenPlatforms[p] = struct{}{}
			publisherPlatforms = append(publisherPlatforms, p)
		}
	}

	if deref(pl.FacebookFeed) {
		addPlatform("facebook")
		facebookPositions = append(facebookPositions, "feed")
	}
	if deref(pl.InstagramFeed) {
		addPlatform("instagram")
		instagramPositions = append(instagramPositions, "stream")
	}
	if deref(pl.Stories) {
		addPlatform("facebook")
		addPlatform("instagram")
		facebookPositions = append(facebookPositions, "story")
		instagramPositions = append(instagramPositions, "story")
	}
	if deref(pl.Reels) {
		addPlatform("facebook")
		addPlatform("instagram")
		facebookPositions = append(facebookPositions, "facebook_reels")
		instagramPositions = append(instagramPositions, "reels")
	}
	if deref(pl.AudienceNetwork) {
		addPlatform("audience_network")
	}
	for _, m := range pl.list() {
		if !deref(m.value) {
			continue
		}
		addPlatform(m.platform)
		switch m.platform {
		case platformFacebook:
			facebookPositions = append(facebookPositions, m.position)
		case platformInstagram:
			instagramPositions = append(instagramPositions, m.position)
		case platformThreads:
			threadsPositions = append(threadsPositions, m.position)
		}
	}
	if deref(pl.MessengerInbox) {
		// Messenger Inbox was removed as a Meta Ads placement in November 2025, so
		// "messenger" / "messenger_home" is not valid on Graph API v25.0: it would
		// pass here and then fail at the ad-set call, after the campaign (a paid
		// resource) already exists. Reject up front instead.
		return nil, fmt.Errorf("messengerInbox placement is no longer supported by Meta Ads (removed November 2025); do not enable it")
	}

	if len(publisherPlatforms) == 0 {
		return nil, fmt.Errorf("at least one placement must be enabled (such as FacebookFeed, InstagramFeed, Stories or Reels)")
	}

	targeting := map[string]any{"publisher_platforms": publisherPlatforms}
	if len(facebookPositions) > 0 {
		targeting["facebook_positions"] = facebookPositions
	}
	if len(instagramPositions) > 0 {
		targeting["instagram_positions"] = instagramPositions
	}
	if len(threadsPositions) > 0 {
		targeting["threads_positions"] = threadsPositions
	}
	return targeting, nil
}

func objectiveLabel(objective string) string {
	if l, ok := objectiveLabels[objective]; ok {
		return l
	}
	return objective
}

// buildCampaignName mirrors buildMetaCampaignName using the (already
// geo-filtered) targets to resolve the region segment. The caller (CreateCampaign)
// validates in.Project is non-empty before this is reached, so there is no
// silent-substitution fallback here: the naming contract's Project segment is the
// caller-supplied canonical LFX slug (docs/api-catalog.md). Substituting a
// placeholder (e.g. "tlf") for an omitted project could mis-attribute a
// non-Linux-Foundation campaign to the wrong project.
//
// The name has the 8 segments the data pipeline parses positionally: Program | Event | Region |
// Objective | Targeting | Ad Format | Project | Funnel. An unlabelled slot-1 input (no StageToken,
// Tactic or SlotToken) composes the legacy name byte for byte — Targeting "Intent", Funnel "MoFU".
// A labelled or later-slot input changes only the Targeting segment (tactic and slot token
// appended) and the Funnel segment (the stage token); neither becomes a segment of its own, and
// neither touches the Event (2) or Project (7) segments the pipeline joins on. The Region (3)
// segment is the region of the first country in geoTargets that nameregion lists (#726), Global
// when none is.
func buildCampaignName(in CampaignInput, geoTargets []string) string {
	// Segments are trimmed as well as pipe-stripped: validation TrimSpaces its
	// checks, so " cncf " passes validation — but the attribution pipeline joins
	// the Project segment exactly, and a padded slug would not match.
	event := strings.ReplaceAll(strings.TrimSpace(in.EventName), "|", "-")
	region := nameregion.OfCodes(geoTargets)
	objective := objectiveLabel(defaultObjective(strings.ToLower(strings.TrimSpace(in.Objective))))
	project := strings.ReplaceAll(strings.TrimSpace(in.Project), "|", "-")
	funnel := "MoFU"
	if st := nameToken(in.StageToken); st != "" {
		funnel = st
	}
	targeting := "Intent"
	for _, p := range []string{in.Tactic, in.SlotToken} {
		if p = nameToken(p); p != "" {
			targeting += " " + p
		}
	}
	adFormat := "Social"
	if IsBoostFormat(in.Format) {
		adFormat = boostAdFormatSegment
	}
	return fmt.Sprintf("Events | %s | %s | %s | %s | %s | %s | %s", event, region, objective, targeting, adFormat, project, funnel)
}

// nameToken trims and pipe-strips one label token, so it can never add a name segment.
func nameToken(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "|", "-")
}

// labelledName reports whether in names a labelled or later-slot campaign, whose composed name
// is bounded by maxLabelledCampaignNameRunes.
func (in CampaignInput) labelledName() bool {
	return nameToken(in.StageToken) != "" || nameToken(in.Tactic) != "" || nameToken(in.SlotToken) != ""
}

// metaUTMParams returns the exact set of utm_* parameters this client generates
// for a click URL. It is the single source of truth for both the real click URL
// (buildUTMURL) and the sanitized display URL (displayMetaUTMURL), so the display
// allowlist can never drift from what is actually sent to Meta. Mirrors the
// reddit client's redditUTMParams.
func metaUTMParams(in CampaignInput, variantIndex int) map[string]string {
	eventName := strings.TrimSpace(in.EventName)

	slug := in.EventSlug
	if slug == "" {
		slug = collapseSpacesToDash(strings.ToLower(eventName))
	}

	campaign := in.HSToken
	if campaign == "" {
		campaign = slug
	}

	return map[string]string{
		"utm_source":   "meta",
		"utm_medium":   "paid-social",
		"utm_campaign": campaign,
		"utm_term":     strings.ToLower(collapseSpacesToDash(eventName)),
		"utm_content":  fmt.Sprintf("variant-%d", variantIndex+1),
	}
}

// buildUTMURL mirrors buildMetaUtmUrl. It returns the REAL click URL sent to Meta
// (link_data.link): the caller's original query and fragment are preserved and
// the generated utm_* params are merged in. This is intentionally NOT sanitized —
// the ad must land on the caller's full destination. For a value safe to persist
// in Steps, use displayMetaUTMURL.
func buildUTMURL(in CampaignInput, variantIndex int) string {
	// Trim defensively rather than trusting callers to pre-normalize: CreateCampaign
	// trims RegistrationURL/EventName in place today, but this helper is also called
	// directly from tests, and untrimmed inputs would otherwise reintroduce a
	// leading/trailing dash in utm_term or a parse failure from a padded URL.
	base := strings.TrimSpace(in.RegistrationURL)

	utmParams := metaUTMParams(in, variantIndex)

	// Parse the URL so UTM params merge into the existing query and any fragment
	// stays at the very end (a fragment must not be pushed after the query).
	parsed, err := url.Parse(base)
	if err != nil {
		// Fall back to naive concatenation if the URL can't be parsed; this
		// preserves behavior for inputs that already passed validation.
		params := url.Values{}
		for k, v := range utmParams {
			params.Set(k, v)
		}
		sep := "?"
		if strings.Contains(base, "?") {
			sep = "&"
		}
		return base + sep + utm.EncodeQuery(params, in.HSToken)
	}

	// Normalize a trailing slash on the PATH only. Trimming the raw URL string
	// (the old approach) corrupted URLs whose query or fragment ends in '/'
	// (e.g. "?redirect=/" or "#/"). Trimming the path leaves query/fragment intact.
	if parsed.Path != "/" {
		parsed.Path = strings.TrimRight(parsed.Path, "/")
	}

	q := parsed.Query()
	for k, v := range utmParams {
		q.Set(k, v)
	}
	// utm.EncodeQuery writes the HubSpot token as sent rather than through
	// Encode, which would escape its own escapes a second time (#734). Without a token it is
	// exactly q.Encode().
	parsed.RawQuery = utm.EncodeQuery(q, in.HSToken)
	return parsed.String()
}

// displayMetaUTMURL builds a click URL safe to persist in Steps / return to
// callers: it strips any userinfo and any PRE-EXISTING query parameters from the
// registration URL (which may carry secrets like ?token=...) and any fragment,
// keeping ONLY the generated utm_* parameters. The full URL — including the
// caller's original query — is still sent to Meta as the real link (buildUTMURL);
// only this display copy is sanitized. variantIndex mirrors buildUTMURL. Mirrors
// the reddit client's displayRedditUTMURL.
func displayMetaUTMURL(in CampaignInput, variantIndex int) string {
	u, err := url.Parse(strings.TrimSpace(in.RegistrationURL))
	if err != nil {
		// Fall back to a plain redaction (scheme+host+path) if the URL won't parse —
		// never return the raw value with its secrets.
		return redactURL(in.RegistrationURL)
	}
	u.User = nil    // drop any basic-auth userinfo
	u.Fragment = "" // a fragment can carry sensitive data; drop it for display
	// Rebuild the query from ONLY the utm_* params THIS client generates (with our
	// values), discarding the caller's entire original query. Filtering the merged
	// query by a "utm_" prefix would be unsafe: a caller-supplied ?utm_secret=... or
	// ?utm_source=<override> would survive. An explicit allowlist from the shared
	// generator (metaUTMParams) is the source of truth.
	safe := url.Values{}
	for k, v := range metaUTMParams(in, variantIndex) {
		safe.Set(k, v)
	}
	u.RawQuery = utm.EncodeQuery(safe, in.HSToken)
	return u.String()
}

// redactURL returns a URL safe to persist in a result step: scheme://host/path
// only, dropping the query and fragment (which can carry sensitive tokens) and
// any userinfo. If the input does not parse as an absolute URL, only the portion
// before any '?' or '#' is kept, and a value that still contains userinfo ("@")
// is dropped entirely rather than risk echoing a credential. Mirrors the reddit
// client's redactURL.
func redactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if u, err := url.Parse(trimmed); err == nil && u.IsAbs() && u.Host != "" {
		redacted := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
		return redacted.String()
	}
	if i := strings.IndexAny(trimmed, "?#"); i >= 0 {
		trimmed = trimmed[:i]
	}
	if strings.Contains(trimmed, "@") {
		return "[unparseable-url-redacted]"
	}
	return trimmed
}

var wsRE = regexp.MustCompile(`\s+`)

// collapseSpacesToDash replaces runs of whitespace with a single dash, matching
// the TS `.replace(/\s+/g, '-')`.
func collapseSpacesToDash(s string) string {
	return wsRE.ReplaceAllString(s, "-")
}

// credentialRE matches credential-shaped material that a reflected or proxied
// error body can carry back: this client authenticates with access_token and
// appsecret_proof as QUERY PARAMETERS, so any upstream that echoes the request
// line echoes a live token. The three forms below are the ones actually
// observed in Meta-adjacent error bodies — query/form pairs, JSON members, and
// an Authorization header rendered in a proxy debug page.
// bearerScheme is the Authorization scheme prefix, matched case-insensitively to
// decide WHICH credentialRE alternative fired before any delimiter search.
const bearerScheme = "bearer"

var credentialRE = regexp.MustCompile(
	`(?i)("?(?:access_token|appsecret_proof|client_secret|refresh_token)"?\s*[=:]\s*"?[^&\s"'<>,}]+"?)|(bearer\s+[A-Za-z0-9._~+/=-]+)`)

// minRedactableSecretLen is the shortest configured secret that redactSecrets will
// substring-replace. A one- or two-character token would match all over an ordinary
// error body and turn the snippet into confetti, destroying the diagnostic without
// protecting anything worth protecting.
const minRedactableSecretLen = 8

// redactSecrets scrubs an untrusted upstream body for this client's own credential
// FIRST, by exact value, and only then applies the shape-based pass.
//
// The order matters, and the shape-based pass alone is not sufficient. credentialRE's
// Bearer alternative matches a restricted token alphabet ([A-Za-z0-9._~+/=-]), but
// Credentials.AccessToken is accepted after trimming and nothing else — it is sent
// verbatim. Meta's own app access tokens are of the form "{app-id}|{app-secret}", and
// '|' is outside that alphabet: shape-based redaction of "Bearer 12345|SECRET" stops
// at the pipe and yields "Bearer [REDACTED]|SECRET", which carries the app secret into
// APIError.Message while LOOKING handled. Replacing the configured token by exact
// value cannot be defeated by an unanticipated character, because it does not guess at
// the token's shape at all.
//
// The shape-based pass still runs afterwards, because a reflected body can also carry
// credentials this client never held — a Meta-constructed paging.next URL with its own
// access_token, or another tenant's token echoed by a shared proxy.
func (c *Client) redactSecrets(s string) string {
	if tok := c.creds.AccessToken; len(tok) >= minRedactableSecretLen {
		s = strings.ReplaceAll(s, tok, "[REDACTED]")
	}
	return redactCredentials(s)
}

// redactCredentials removes credential values from an untrusted upstream body
// before it is stored in an error. The KEY is kept — knowing that the body
// echoed an access_token is itself diagnostic — and only the VALUE is replaced,
// so the snippet stays useful for debugging without carrying a live secret into
// the error chain, the logs, or a client-facing 5xx.
func redactCredentials(s string) string {
	return credentialRE.ReplaceAllStringFunc(s, func(m string) string {
		// Which alternative matched has to be decided BEFORE looking for a
		// delimiter, not inferred from one. Base64 padding puts '=' INSIDE a bearer
		// token, so a delimiter-first search on "Bearer abc==" splits at the padding
		// and returns "Bearer abc=[REDACTED]" — nearly the whole credential, with the
		// redaction marker present to make it look handled.
		if len(m) >= len(bearerScheme) && strings.EqualFold(m[:len(bearerScheme)], bearerScheme) {
			// "Bearer <token>": keep the scheme, drop everything after it.
			if i := strings.IndexAny(m, " \t"); i >= 0 {
				return m[:i+1] + "[REDACTED]"
			}
			return "[REDACTED]"
		}
		// key=value / "key": "value" — keep the key, drop the value. The key is the
		// diagnostic; a value never is.
		if i := strings.IndexAny(m, "=:"); i >= 0 {
			return m[:i+1] + "[REDACTED]"
		}
		return "[REDACTED]"
	})
}

// scrubURLFromErr renders a variant-failure error for a PERSISTED step, removing
// the caller's image URL before the message reaches the sink.
//
// Steps are persisted and logged, and the image URL is caller-supplied data that
// may be a pre-signed URL — a bearer credential whose signature grants time-boxed
// read access. It is now sent to Meta as link_data.picture, and Meta echoes a
// rejected parameter's value in error.message, which `do` copies verbatim into
// APIError.Message. Every hand-built error string in this file already omits the
// URL; this closes the one path that does not, by scrubbing at the sink rather
// than at each error site, so a message reflected from upstream cannot smuggle it
// through. Mirrors displayMetaUTMURL's reason for existing: the full URL still
// goes to Meta, only the persisted copy is sanitized.
//
// The rule is STRUCTURAL, not a search for the secret in the text: when the image
// URL carries a query or fragment — the part that holds a pre-signed signature —
// upstream-derived text is NEVER emitted. The step becomes the URL's redactURL
// form (scheme+host+path, so it still says WHICH image failed) plus a fixed note.
//
// An earlier revision replaced the URL by exact substring match and then verified
// the result carried no recognizable fragment of the secret. That is not sound.
// The text arriving here has been through transformations that the replacement
// cannot invert and the verifier cannot enumerate: `do` truncates a non-Graph body
// at 300 runes (clipping the signature mid-value), and a proxy/WAF may re-encode,
// line-wrap, or otherwise re-render it. A substring verifier only rejects the
// residues it thought to look for — an echo of "?sig=SECRET_SIG" wrapped to
// "?sig=SEC\nRET_SIG" defeats both the replacement AND a prefix scan, because no
// contiguous run of the value at or above any sensible minimum length survives.
// Proving arbitrary transformed text clean is not something substring checks can
// do, so this no longer tries: it withholds by construction on the only input
// class where a secret can exist.
//
// When the URL has NO query or fragment there is no secret to protect, so the
// message is emitted with the URL replaced by its redactURL form — the diagnostic
// is kept wherever keeping it is safe. An empty imageURL leaves it untouched.
//
// Every return path is clamped to max, including the withheld one: redactURL keeps
// the caller-controlled path, so an over-long path must not produce an unbounded
// persisted Step.
func scrubURLFromErr(err error, imageURL string, max int) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	raw := strings.TrimSpace(imageURL)
	if raw == "" {
		return truncate(msg, max)
	}
	if urlHasSecretMaterial(raw) {
		// Fail closed: withhold upstream text entirely rather than emit text that
		// no substring check can prove free of the signature.
		return truncate(fmt.Sprintf("%s (message withheld: the image URL carries credentials that upstream text may echo)", redactURL(raw)), max)
	}
	// No query/fragment: nothing secret to leak. Replace the URL (and the form an
	// upstream may have percent-encoded) with its redactURL form and keep the message.
	msg = strings.ReplaceAll(msg, raw, redactURL(raw))
	if esc := url.QueryEscape(raw); esc != raw {
		msg = strings.ReplaceAll(msg, esc, redactURL(raw))
	}
	return truncate(msg, max)
}

// urlHasSecretMaterial reports whether raw carries a query or fragment — the
// components in which a pre-signed URL carries its signature. Scheme, host and
// path are not secret material: redactURL deliberately preserves them so a step
// still identifies which image failed.
//
// A value that does not parse is treated as SECRET-BEARING. An unparseable string
// is exactly the case where the delimiter scan is least trustworthy, and the safe
// answer under a fail-closed policy is to withhold.
func urlHasSecretMaterial(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if u, err := url.Parse(trimmed); err == nil {
		return u.RawQuery != "" || u.Fragment != "" || u.ForceQuery
	}
	return true
}

// truncateErr renders an error's message for inclusion in a user-visible step,
// clamping it to a reasonable length without splitting a multi-byte rune.
func truncateErr(err error, max int) string {
	if err == nil {
		return ""
	}
	return truncate(err.Error(), max)
}

// truncate clamps s to at most max runes, appending an ellipsis when it clips,
// without splitting a multi-byte rune. It walks runes only up to the cutoff
// rather than converting the whole string to []rune, so surfacing a large
// upstream error body (up to maxResponseBody) doesn't allocate/scan all of it.
func truncate(s string, max int) string {
	count := 0
	for i := range s {
		if count == max {
			return s[:i] + "…"
		}
		count++
	}
	// Fewer than (or exactly) max runes: no clipping, return as-is.
	return s
}

// adSetStartTime returns the ad set start_time (RFC3339-ish, Meta format) for a
// start date. When the start date is today, 00:00 UTC is already in the past by
// the time the request reaches Meta (which rejects a past start_time), so use
// now + a small buffer instead; otherwise use start-of-day for the future date.
func adSetStartTime(startDate, now time.Time) string {
	startOfDay := startDate.UTC().Truncate(24 * time.Hour)
	buffered := now.UTC().Add(adSetStartBuffer)
	t := startOfDay
	if buffered.After(startOfDay) {
		t = buffered
	}
	return t.Format("2006-01-02T15:04:05-0700")
}

func defaultObjective(objective string) string {
	if objective == "" {
		return "traffic"
	}
	return objective
}

// ---------------------------------------------------------------------------
// Public input / result types (mirror MetaCampaignCreateRequest / *Result)
// ---------------------------------------------------------------------------

// AdVariant is a single ad creative variant.
type AdVariant struct {
	PrimaryText string
	Headline    string
	Description string
	// ImageURL is an OPTIONAL https URL to a single image for this variant. When
	// set, CreateCampaign attaches it to the creative as
	// object_story_spec.link_data.picture — the documented by-URL field, which Meta
	// fetches server-side and saves into the ad account's image library — so the ad
	// renders as a single-image ad. When empty the creative is built exactly as
	// before — a bare link ad — so this field is additive and no existing caller
	// changes behavior.
	//
	// The URL is fetched by META, not by this service: the client never dereferences
	// it, which is why no SSRF egress control is needed here. It is still validated
	// up front (absolute https, no userinfo) because an unusable URL must fail
	// BEFORE the campaign is created, not at the per-variant creative step where
	// the paid campaign already exists.
	//
	// ImageURL and ImageAssetID/ImageBytes are the two ways to put an image on a
	// creative and are MUTUALLY EXCLUSIVE on a single variant, because the fields
	// they map to are: Meta documents link_data.picture as "Specify this field or
	// image_hash but not both." Supplying both is refused up front by
	// validateVariantImage — locally, before any upstream call — rather than left
	// for Meta to reject after the campaign and ad set already exist.
	ImageURL string

	// ImageAssetID references an image previously uploaded against this brief
	// (UploadCreativeAsset). It is a CONFIG field: the caller sets it (JSON key
	// imageAssetId, matched case-insensitively like every other AdVariant field,
	// since AdVariant carries no json tags), and the dispatcher resolves it to
	// ImageBytes before the client is constructed. The client itself never reads it
	// — it works only from the resolved bytes — so it exists here to carry the
	// caller's reference through decode and to let validation see that a variant
	// asked for an image by id.
	//
	// Empty and ImageURL empty → a link-only creative (the pre-image behaviour).
	ImageAssetID string

	// ImageBytes is the resolved image, populated ONLY by the dispatcher from
	// ImageAssetID and never from caller JSON (json:"-", so a config body cannot
	// inject raw bytes and a marshalled variant never carries a multi-megabyte
	// blob). When set, CreateCampaign uploads it to the ad account and attaches the
	// resulting account-scoped hash as object_story_spec.link_data.image_hash — the
	// by-STORED-BYTES path, as against ImageURL's by-URL path.
	//
	// Depending on bytes+MIME rather than on the asset store is what will let a
	// future video/carousel variant carry its own resolved bytes through the same
	// field without the client learning a new dependency.
	ImageBytes []byte `json:"-"`

	// ImageMIME is the VERIFIED content type of ImageBytes (image/png or
	// image/jpeg), sniffed at upload rather than trusted from the client. It labels
	// the multipart part on the /adimages call. Like ImageBytes it is set by the
	// dispatcher, not by caller JSON.
	ImageMIME string `json:"-"`

	// VideoAssetID references an MP4 uploaded against this brief (#550 gap 9): the variant
	// becomes a VIDEO ad (object_story_spec.video_data), or a video card of a carousel (#1144). A config field like ImageAssetID — the
	// dispatcher resolves it to VideoBytes/VideoMIME, and only it is snapshotted. A video
	// variant's ImageAssetID is its thumbnail (#1031), and it takes no ImageURL
	// (ValidateVideoVariant); without one Meta's auto-generated thumbnail is used.
	VideoAssetID string
	// VideoBytes and VideoMIME are the resolved video, set ONLY by the dispatcher (json:"-").
	// VideoMIME must be video/mp4.
	VideoBytes []byte `json:"-"`
	VideoMIME  string `json:"-"`

	// LinkURL is the page this CAROUSEL card opens instead of the registration page (#1032), an
	// absolute https URL. It gets the registration link's UTM parameters. Refused on a variant of
	// any other format (CheckCardLinks). omitempty keeps the snapshot of a config without it as it was.
	LinkURL string `json:",omitempty"`

	// StoryImageURL or StoryImageAssetID is a second image, shown in Stories in place of the variant's
	// own (#1167, CheckStoryImages). They are set and resolved like ImageURL and ImageAssetID. omitempty
	// keeps the snapshot of a config without them as it was.
	StoryImageURL     string `json:",omitempty"`
	StoryImageAssetID string `json:",omitempty"`
	StoryImageBytes   []byte `json:"-"`
	StoryImageMIME    string `json:"-"`
}

// CampaignInput mirrors MetaCampaignCreateRequest.
type CampaignInput struct {
	EventName       string
	EventSlug       string
	Project         string
	RegistrationURL string
	// Objective is one of awareness|traffic|engagement|leads|conversions. Empty
	// defaults to "traffic". "leads" runs an interim website-traffic campaign
	// (OUTCOME_TRAFFIC optimizing for LINK_CLICKS to the registration URL); it does
	// not build an on-Facebook instant lead form; with LeadFormID it attaches an
	// existing one instead (OUTCOME_LEADS, #550 gap 8), and with ConversionEvent and
	// PixelID, or with CustomConversionID, it optimizes for that conversion on the website
	// (OUTCOME_LEADS, #1134, #1139). With CallPhoneNumber its ads call that number (OUTCOME_LEADS, #1226).
	// "engagement" with MessageApp makes ads that open a chat (#1228).
	Objective  string
	GeoTargets []string
	// Budget is the budget amount in whole units of the ad ACCOUNT's currency.
	// IMPORTANT: this is NOT a USD amount and the client performs NO foreign-
	// exchange conversion. Meta bills the ad set in the account's own currency, so
	// the caller must supply an amount already denominated in that currency. The
	// value is converted to minor units by multiplying by the account's minor-unit
	// offset (resolved from AccountConfig.CurrencyOffset when set, otherwise derived
	// from the ISO currency code fetched during the account preflight; 100 for most
	// currencies, 1 for zero-decimal currencies like JPY) and sent as-is.
	// (Renamed from BudgetUSD:
	// the field never carried FX-converted USD — the old name implied a conversion
	// this client does not do.)
	Budget         float64
	LifetimeBudget bool
	StartDate      string // YYYY-MM-DD
	EndDate        string // YYYY-MM-DD
	Placements     Placement
	PixelID        string
	// InstagramUserID is the Instagram account (IGSID) bound to the ad creative. Meta
	// needs it to publish an ad set that requests any Instagram placement (the default
	// placements include Instagram Feed): without it Meta flags the ad "Please add
	// Instagram account" and refuses to publish, even though the Page's connected
	// Instagram account shows pre-selected in the editor. Sent only when supplied AND an
	// Instagram placement is enabled (CreateCampaign clears it otherwise), so Facebook-only
	// creatives are unchanged. An absent value is not refused (CheckPublishIdentity).
	// (Legacy Graph field name: instagram_actor_id.)
	InstagramUserID string
	// PartnerPageID and PartnerInstagramUserID are the partner every creative names beside the Page
	// (metaConfig.partnerPageId and partnerInstagramUserId, #1224; partnership.go). Either is enough.
	PartnerPageID          string
	PartnerInstagramUserID string
	// DSABeneficiary and DSAPayor are the EU Digital Services Act "advertiser" and
	// "payer" disclosures set on the ad set. Meta holds the ad set unpublishable
	// ("Please add Advertiser" / "Please add Payer") for EU targets until both are
	// present, so CheckPublishIdentity refuses an EU target without them. Both are sent
	// only when supplied.
	DSABeneficiary string
	DSAPayor       string
	HSToken        string
	Variants       []AdVariant
	// BidCap is the manual starting bid (LFXV2-2665), in whole units of the ad ACCOUNT's currency
	// like Budget. ZERO means Meta sets every bid: billing_event IMPRESSIONS, with bid_strategy
	// LOWEST_COST_WITHOUT_CAP, COST_CAP when CostCap is set, or LOWEST_COST_WITH_MIN_ROAS when
	// MinROAS is. A positive value creates
	// the ad set as a LINK-CLICK BID CAP — bid_strategy LOWEST_COST_WITH_BID_CAP, billing_event
	// LINK_CLICKS, bid_amount in minor units — the one shape the bid lever reads as a max cost per
	// click (AdSetBid.CPCBidCap; see bid_update.go for the cited reasoning). Only an objective that
	// optimizes for LINK_CLICKS can take it (ManualBidSupported); the amount must be a whole number
	// of the currency's minor units, refused rather than rounded. Both are checked before the first
	// mutating call.
	BidCap float64
	// CostCap (metaConfig.costCap, #1038) creates the ad set with bid_strategy COST_CAP and this
	// average cost per result, in whole units of the ad ACCOUNT's currency. Nil sends nothing.
	// Refused before any request by CheckCostCap, and before the first write when it is finer than
	// the currency's minor unit. A reused ad set keeps its own bidding, as for BidCap.
	CostCap *float64
	// MinROAS (metaConfig.minRoas, #1187) creates the ad set with bid_strategy
	// LOWEST_COST_WITH_MIN_ROAS and this return on ad spend as its floor, a ratio. Nil sends nothing.
	// Refused before any request by CheckMinROAS, which needs the VALUE goal. A reused ad set keeps its
	// own bidding.
	MinROAS *float64
	// CallToAction is the button on every variant's ad (metaConfig.callToAction, #550): one of
	// NormalizeCallToAction's allow-list, empty meaning DefaultCallToAction (LEARN_MORE, the only
	// button before #550). Refused before any request when not in the list.
	CallToAction string
	// ConversionEvent is the promoted object's custom_event_type for the conversions objective
	// (metaConfig.conversionEvent, #550): one of NormalizeConversionEvent's allow-list, empty meaning
	// DefaultConversionEvent (PURCHASE, the only event before #550). On the leads objective it makes
	// the create a website leads campaign (website_leads.go, #1134), which needs PixelID and refuses
	// LeadFormID. Refused before any request on any other objective or when not in the list.
	ConversionEvent string
	// CustomConversionID is the custom conversion the ad set optimizes for instead of a pixel's event
	// (metaConfig.customConversionId, #1139), on the conversions and leads objectives. It is sent alone,
	// so PixelID is then neither required nor allowed. Refused before any request by
	// NormalizeCustomConversion's rules; empty changes nothing.
	CustomConversionID string
	// CreativeEnrollment is the enroll status every creative sends for its Advantage+ creative
	// features (#831, advantage_creative.go): "" sends nothing, so the ad account's defaults apply
	// (the payload before #831); OPT_OUT or OPT_IN sets each feature in
	// degrees_of_freedom_spec.creative_features_spec, and either one also sends
	// contextual_multi_ads OPT_OUT. The dispatcher sets it from metaConfig.advantageCreative while
	// META_ADVANTAGE_CREATIVE_ENABLED is "true". Refused before any request when not one of the three.
	CreativeEnrollment string
	// Format is the creative format (metaConfig.format, #550 gap 10): "" or "single" keeps one ad
	// per variant; "carousel" builds ONE ad whose cards are the variants (carousel.go,
	// ValidateCarousel); "boost" builds ONE ad from BoostPost or BoostInstagramMedia (boost.go). Refused before any request
	// when not one of the three.
	Format string
	// BoostPost is the existing Page post a "boost" promotes (metaConfig.boostPost, #1136), as
	// <page id>_<post id>. Refused with any other format (CheckBoost), and read before the first write
	// (checkBoostPost).
	BoostPost string
	// BoostInstagramMedia is the existing Instagram post a "boost" promotes instead
	// (metaConfig.boostInstagramMedia, #1202), a numeric IG Media id published by InstagramUserID.
	// Refused beside BoostPost or with any other format (CheckBoost), and read before the first write
	// (checkBoostInstagramMedia).
	BoostInstagramMedia string
	// DynamicCreative makes ONE ad of several images and texts (metaConfig.dynamicCreative, #1154) in
	// place of Variants, in an ad set marked is_dynamic_creative. Refused before any request by
	// NormalizeDynamicCreative's rules; nil changes nothing.
	DynamicCreative *DynamicCreative
	// AdSets makes several ad sets that all run the same ads (metaConfig.adSets, #1161), each with its
	// own name, budget and audience in place of Budget, GeoTargets and Targeting. Refused before any
	// request by NormalizeAdSets's rules; empty makes the one ad set.
	AdSets []AdSetInput
	// CampaignBudget puts Budget, daily or lifetime, and the bid strategy on the campaign, and none on its
	// ad sets (metaConfig.campaignBudget, #1205); AdSets entries then carry no Budget. Refused before any
	// request by CheckCampaignBudget. False budgets each ad set.
	CampaignBudget bool
	// AdvantagePlus asks for an Advantage+ sales or leads campaign (metaConfig.advantagePlus, #1233). It
	// changes no request body: CheckAdvantagePlus refuses settings Meta does not count as one, and the state
	// Meta gives the campaign is read back.
	AdvantagePlus bool
	// Targeting is the optional audience targeting (metaConfig.targeting, #550): age, gender,
	// custom audiences to include and exclude, and the Advantage+ audience flag. Nil or zero adds
	// nothing to the ad set's targeting. It is validated (NormalizeAudienceTargeting) before any
	// request, and every custom audience it names is read and must belong to the connected ad
	// account before the first mutating call (checkCustomAudiences).
	Targeting *AudienceTargeting
	// OptimizationGoal is the ad set's optimization_goal (metaConfig.optimizationGoal, #550, #1159), one
	// the objective accepts (NormalizeOptimizationGoal), empty meaning the objective's own goal. Refused
	// before any request outside that list, beside a cap or an ad it cannot run with
	// (CheckGoalDelivery, CheckGoalCreatives), or with a manual bid cap (a link-click cap needs the
	// LINK_CLICKS goal).
	OptimizationGoal string
	// AdSchedule runs the ad set only on some days and hours, in the ad account's time zone
	// (metaConfig.adSchedule, #550 gap 16), sent as adset_schedule with pacing_type day_parting. Nil
	// sends nothing. Refused before any request on a daily budget or with invalid days or minutes
	// (NormalizeAdSchedule).
	AdSchedule *AdSchedule
	// LeadFormID is an existing Instant Form of the connection's Page (metaConfig.leadFormId, #550
	// gap 8), made in Ads Manager or by CreateLeadForm (#1149), with the Page's lead terms already
	// accepted; CreateCampaign never creates a form, and this service never accepts terms. Only with the leads objective: the campaign is then
	// OUTCOME_LEADS, the ad set a LEAD_GENERATION ad set with destination ON_AD, and every creative's
	// button opens the form. Empty keeps leads' interim website-traffic mapping, unless
	// ConversionEvent or CustomConversionID is set. The id shape is
	// checked before any request (NormalizeLeadForm) and the form is read before the first write
	// (checkLeadForm).
	LeadFormID string
	// CallPhoneNumber is the number the ads' button calls (metaConfig.callPhoneNumber, #1226), in E.164
	// form. Only with the leads objective: the campaign is then OUTCOME_LEADS, the ad set a QUALITY_CALL
	// ad set with destination PHONE_CALL on mobile devices. Empty changes nothing. Checked before any
	// request (NormalizeCallAd, checkCallCountry).
	CallPhoneNumber string
	// MessageApp is the app the ads' button opens a chat in (metaConfig.messageApp, #1228), messenger or
	// instagram. Only with the engagement objective: the ad set then has the app's destination and the
	// CONVERSATIONS goal, or LINK_CLICKS when OptimizationGoal says so. Empty changes nothing. Checked
	// before any request (NormalizeMessageAd, CheckMessageCreatives).
	MessageApp string
	// FrequencyCap is the awareness ad set's impressions-per-person cap (metaConfig.frequencyCap,
	// #550), sent as frequency_control_specs. Nil sends nothing. Refused before any request on any
	// other objective or with a value outside 1..90 (NormalizeFrequencyCap).
	FrequencyCap *FrequencyCap
	// AttributionSetting is the conversions ad set's attribution window
	// (metaConfig.attributionSetting, #964), sent as attribution_spec. Nil sends nothing (Meta's
	// default). Refused before any request on any other objective or with a window combination
	// NormalizeAttributionSetting does not allow.
	AttributionSetting *AttributionSetting
	// SpendCap is the campaign's spend_cap (metaConfig.spendCap, #835) in whole units of the ad
	// ACCOUNT's currency, like Budget; nil sends nothing. Refused before any request when not
	// positive (CheckSpendCap), and before the first write when it is finer than the currency's
	// minor unit or, on a USD account, under Meta's 100 USD minimum (spendCapMinorUnits).
	SpendCap *float64
	// SpecialAdCategories and SpecialAdCategoryCountries declare the campaign's special ad category
	// (metaConfig.specialAdCategories and specialAdCategoryCountries, #1029), sent as
	// special_ad_categories and special_ad_category_country. No category sends the empty list, as
	// before. No countries declares the targeted ones. With a category, targeting Meta does not
	// allow for it is refused before the first write (CheckSpecialAdCategoryTargeting).
	SpecialAdCategories []string
	// SpecialAdCategoryCountries are the countries the category is declared for; empty means the
	// targeted ones.
	SpecialAdCategoryCountries []string
	// BrandSafety is the ad set's brand_safety_content_filter_levels and
	// excluded_publisher_list_ids (metaConfig.brandSafety, #835), sent in its targeting spec. Nil
	// or empty sends nothing. Checked before any request (NormalizeBrandSafety).
	BrandSafety *BrandSafety
	// ReconcileByName opts THIS call in to looking the campaign (and its ad set) up by
	// name before creating, and reusing a PAUSED match instead of creating a second one.
	//
	// It is opt-in, and deliberately false everywhere today, because the name is NOT a
	// brief-unique key: buildCampaignName is event/region/objective/project only, so an
	// unconditional lookup reuses any campaign that happens to share those four segments
	// — including one belonging to a DIFFERENT brief, which would attach two briefs to
	// one upstream campaign and make their spend indistinguishable.
	//
	// The reuse is also wrong on the one path that reaches a fresh create with a
	// same-named campaign already upstream: DELETE frees the (brief, platform) slot
	// LOCALLY and never touches the ad platform (docs/api-catalog.md), so the documented
	// delete → re-dispatch flow — the supported way to fix a campaign created with the
	// wrong budget — would find the old campaign by name (the budget is not a name
	// segment), reuse it and its ad set, and silently re-run the wrong budget while
	// reporting success.
	//
	// The retry case this lookup exists to protect (an ambiguous create that may have
	// left a campaign upstream) does NOT reach it today: the orchestrator retains the
	// partial row and answers "reconciliation required" rather than re-dispatching
	// (internal/service/orchestrator.go, the retained-partial-orphan branch). When that
	// reconcile path lands (LFXV2-2665) it is the caller that knows it is resuming a
	// specific dispatch generation, so it sets this flag; the client cannot infer it.
	ReconcileByName bool
	// StageToken, Tactic and SlotToken name a LABELLED or later-slot campaign (multi-campaign
	// cs-3). The dispatcher reads all three from the CLAIMED campaign row (its stored labels and
	// slot version), never from a request, so a retry composes the same name. All empty — every
	// campaign before cs-3, and any unlabelled slot-1 campaign — composes the legacy name byte for
	// byte (buildCampaignName):
	//   - StageToken (ToFU, MoFU or BoFU) replaces the fixed "MoFU" in the Funnel Stage segment;
	//   - Tactic (a model.Tactic name token) is appended to the Targeting segment ("Intent
	//     retargeting");
	//   - SlotToken ("#2" from slot 2 on, model.SlotNameToken) is appended to the Targeting
	//     segment too, so a second campaign's name differs from the first's while the name keeps
	//     exactly the 8 segments the data pipeline parses.
	StageToken string
	Tactic     string
	SlotToken  string
}

// CampaignResult mirrors MetaCampaignCreateResult.
type CampaignResult struct {
	Platform     string
	CampaignName string
	CampaignID   string
	// AccountID is the ad account the campaign was CREATED under, stored verbatim as the
	// connection carries it — this field applies no normalisation of its own. It is Meta's
	// documented "act_<digits>" form because design/connection.go constrains the stored
	// connection id to ^act_[0-9]+$, not because anything here enforces it; the dispatcher's
	// normalizeMetaAccountID re-derives that shape on both sides of the comparison rather than
	// trusting this field to have it. metaCreationAccountID reads the value back so a later
	// read/toggle resolving to a DIFFERENT account is refused rather than addressing the
	// stored campaign id under the wrong account. This struct is marshalled UNTAGGED, so
	// the persisted key is the Go field name "AccountID" — the reader matches that.
	AccountID string
	AdSetName string
	AdSetID   string
	AdCount   int
	MetaURL   string
	Steps     []string
	// BidApplied reports that THIS run created the ad set, which carries the bid strategy,
	// billing event and bid cap (LFXV2-2665). A reused ad set keeps its existing bidding, so the
	// dispatcher records the strategy and starting bid only when this is true. Set only on the
	// successful result.
	BidApplied bool
	// ConversionEvent is the promoted object's custom_event_type on the ad set THIS run created
	// (#550): the conversions objective's event (PURCHASE unless metaConfig.conversionEvent chose
	// another) or a website leads campaign's (#1134), "" on any other create. Like BidApplied it is set only when this run created the
	// ad set — a reused ad set keeps whatever event it was created with — so a reader of the
	// persisted result (the conversions metrics read, gap 6) never filters on an event the live ad
	// set does not optimize for. Set only on the successful result.
	ConversionEvent string `json:",omitempty"`
	// CustomConversionID is the custom conversion the ad set THIS run created optimizes for (#1139), set
	// by ConversionEvent's rules. ConversionEvent is then empty.
	CustomConversionID string `json:",omitempty"`
	// LeadFormID is the Instant Form this run's ads carry (#987), "" without one. Set only when this
	// run created the ad set, like ConversionEvent, so the extended metrics read reports leads from a
	// record a later config edit cannot change. Rows created before #987 have none.
	LeadFormID string `json:",omitempty"`
	// CallPhoneNumber is the number this run's ads call (#1226), "" without one, set by LeadFormID's rule.
	CallPhoneNumber string `json:",omitempty"`
	// MessageApp is the app this run's ads open a chat in (#1228), "" without one, set by LeadFormID's rule.
	MessageApp string `json:",omitempty"`
	// OptimizationGoal is the goal metaConfig.optimizationGoal chose for the ad set THIS run created
	// (#1159), "" for the objective's own goal and for a reused ad set. Set on a partial result too, so
	// AddMetaAd knows which ads the ad set can run from a record a later config edit cannot change.
	OptimizationGoal string `json:",omitempty"`
	// VideoIDs names every video this run uploaded to the ad account (#550 gap 9), keyed by the
	// variant's video asset id (or "variant-N" without one), whether or not its ad was created —
	// so a video left unused by a failed or not-yet-ready variant is findable. Empty without
	// video variants.
	VideoIDs map[string]string `json:",omitempty"`
	// Format is "carousel" when this run built one carousel ad from the variants (#550 gap 10), and
	// "boost" when it promotes an existing post (#1136); empty for one ad per variant. The full count
	// of either is one ad.
	Format string `json:",omitempty"`
	// PartnerPageID and PartnerInstagramUserID are the partner the campaign's creatives were made to name
	// (#1224). Set on a partial result too.
	PartnerPageID          string `json:",omitempty"`
	PartnerInstagramUserID string `json:",omitempty"`
	// BoostedPostID is the existing Page post the campaign was made to promote (#1136).
	BoostedPostID string `json:",omitempty"`
	// BoostedInstagramMediaID is the existing Instagram post it was made to promote instead (#1202).
	BoostedInstagramMediaID string `json:",omitempty"`
	// DynamicCreative reports that the ad set was made for a dynamic creative (#1154). Meta takes one ad
	// in it, which cannot be deleted or archived by itself. Set on a partial result too.
	DynamicCreative bool `json:",omitempty"`
	// AdSets is every ad set of a create that asked for several (#1161), in order. AdSetName and AdSetID
	// are then empty, so a reader of the one ad set refuses the campaign instead of using one of them.
	// The model package reads this key too (model.MetaRecordedAdSetIDs).
	AdSets []AdSetResult `json:",omitempty"`
	// CampaignBudget reports that the campaign holds the budget and bid strategy, not its ad sets (#1205).
	// Set on a partial result too: the budget edit and the settings readback pick the level by it.
	CampaignBudget bool `json:",omitempty"`
	// AdvantageState is what Meta says of a campaign asked for as Advantage+ (#1233), read once its ad sets
	// exist: AdvantageStateSales, AdvantageStateLeads, or another value for one it does not count. "" when
	// it was not asked for or could not be read.
	AdvantageState string `json:",omitempty"`
	// Ads carries one entry per SUCCESSFULLY-created ad (so len(Ads) == AdCount), in
	// variant order, each with its ad/creative ids and the image_hash attached to its
	// creative. A per-variant failure contributes a Steps line, not an Ads entry.
	Ads []AdResult
}

// AdResult is one successfully-created ad's identifiers, recorded per variant.
//
// ImageHash is the account-scoped hash of the image attached to this ad's creative,
// and is set ONLY for the by-stored-bytes path — it is empty both for a link-only
// creative and for a by-URL (link_data.picture) creative, which carries no hash by
// construction. It is what lets a reconcile pass tell which uploaded asset backs a
// live ad without re-deriving it, and it round-trips through the persisted Result
// blob (metaAdSetID reads that blob back as a CampaignResult).
//
// No json tags, matching CampaignResult's fields, so the marshalled keys stay the Go
// field names on both the write (campaignFromMeta) and read sides.
type AdResult struct {
	Variant int // 1-based, matching the "Variant N" creative name and utm_content=variant-N
	// AdSetID is the ad set the ad is in when the campaign has several (#1161), else empty.
	AdSetID    string `json:",omitempty"`
	AdID       string
	CreativeID string
	ImageHash  string
	// VideoID is the uploaded video the ad's creative plays (#550 gap 9); empty for an image or
	// link ad.
	VideoID string `json:",omitempty"`
	// CardImageHashes is a carousel ad's per-card image_hash, in card order ("" for an imageUrl
	// card), #550 gap 10. Empty for a single-format ad, whose hash is ImageHash.
	CardImageHashes []string `json:",omitempty"`
	// CardVideoIDs is a carousel ad's per-card video id, in card order ("" for an image card), #1144.
	// Empty for a carousel without a video card.
	CardVideoIDs []string `json:",omitempty"`
	// DynamicImageHashes is a dynamic creative ad's image_hash per image, in order ("" for an imageUrl),
	// #1154.
	DynamicImageHashes []string `json:",omitempty"`
	// StoryImageHash is the image_hash of the ad's separate Stories image (#1167), "" without one or for
	// a storyImageUrl.
	StoryImageHash string `json:",omitempty"`
}

// ---------------------------------------------------------------------------
// CreateCampaign (mirrors executeMetaCampaignCreation)
// ---------------------------------------------------------------------------

// CreateCampaign creates a PAUSED Meta campaign, ad set, and one ad per valid
// variant. It faithfully ports executeMetaCampaignCreation: per-variant ad
// failures are recorded in Steps rather than aborting the whole operation.
//
// PARTIAL-RESULT CONTRACT: on a downstream failure AFTER the campaign and/or ad
// set already exist, CreateCampaign returns a NON-NIL *CampaignResult (carrying
// the created CampaignID / AdSetID / CampaignName, plus the steps so far) TOGETHER
// WITH a non-nil error. This is deliberate so the orphaned paid resource is
// identifiable for cleanup/reconciliation. It also applies to an AMBIGUOUS
// campaign-create failure (a timeout or 5xx that may have committed the create
// before erroring): the result then carries the deterministic CampaignName even
// though no id was read. Callers MUST NOT follow the usual
// `if err != nil { return err }` pattern that discards the result: inspect the
// returned *CampaignResult (CampaignID / CampaignName) even when err != nil to
// reconcile or avoid duplicate creation, since Meta exposes no create idempotency
// key. Before the campaign POST plausibly reached Meta (a clear pre-create or
// validation failure), a failure returns (nil, err) as usual.
func (c *Client) CreateCampaign(ctx context.Context, in CampaignInput) (*CampaignResult, error) {
	steps := []string{}

	// A boost (#1136) promotes an existing post and takes no variants (CheckBoost).
	boost := IsBoostFormat(in.Format)
	if len(in.Variants) == 0 && !boost && in.DynamicCreative == nil {
		return nil, domain.PreflightRefusalf("at least one ad variant is required for Meta campaign creation")
	}
	// The creative format (#550 gap 10): a carousel's cards are checked as a whole here, before
	// the per-variant checks below, and its later cards need no primaryText of their own.
	format, err := NormalizeFormat(in.Format)
	if err != nil {
		return nil, err
	}
	if err := CheckBoost(in); err != nil {
		return nil, err
	}
	if in.PartnerPageID, in.PartnerInstagramUserID, err = NormalizePartner(in, c.account.PageID); err != nil {
		return nil, err
	}
	// A dynamic creative (#1154) takes the place of the variants.
	if in.DynamicCreative, err = NormalizeDynamicCreative(in); err != nil {
		return nil, err
	}
	if err := checkDynamicCreativeResolved(in.DynamicCreative, in.EventName); err != nil {
		return nil, err
	}
	// The campaign budget (#1205) decides whether an adSets entry carries a budget.
	if err := CheckCampaignBudget(in); err != nil {
		return nil, err
	}
	// The Advantage+ settings (#1233), before any request.
	if err := CheckAdvantagePlus(in); err != nil {
		return nil, err
	}
	// Several ad sets (#1161) take the place of the campaign-level budget and audience.
	if in.AdSets, err = NormalizeAdSets(in); err != nil {
		return nil, err
	}
	// A variant's separate Stories image (#1167) and the placements it needs.
	if err := CheckStoryImages(in); err != nil {
		return nil, err
	}
	if err := checkStoryImagesResolved(in.Variants); err != nil {
		return nil, err
	}
	plans := newAdSetPlans(in)
	budgets := budgetPlans(in, plans)
	carousel := format == FormatCarousel
	if carousel {
		if err := CheckCarouselLeadForm(in.LeadFormID, in.Variants); err != nil {
			return nil, err
		}
		if err := ValidateCarousel(in.Variants); err != nil {
			return nil, err
		}
		if err := checkCarouselCardsResolved(in.Variants); err != nil {
			return nil, err
		}
		if n := utf8.RuneCountInString(carouselCreativeName(in.EventName)); n > maxCreativeNameChars {
			return nil, domain.PreflightRefusalf("carousel ad-creative name is %d characters; Meta allows at most %d (shorten the event name)", n, maxCreativeNameChars)
		}
	}

	// Reject any variant missing primary text or headline by NAMING its index,
	// rather than silently dropping it. Silent filtering would renumber the
	// surviving variants, so the ad numbering, creative name ("Variant N"), and
	// utm_content=variant-N would no longer line up with the caller's original
	// input ordering — a surprising mismatch. A partially-specified variant is a
	// caller error, so fail fast (consistent with every other up-front check here).
	for i, v := range in.Variants {
		if err := checkVariantText(i, v, !carousel || i == 0); err != nil {
			return nil, err
		}
	}
	validVariants := in.Variants

	// Enforce Meta's per-field copy limits (by rune count) up front, before any
	// mutating call. Over-limit copy passes the blank checks above but would be
	// rejected at (non-fatal) creative creation — after the paid campaign/ad-set
	// already exist — leaving an orphaned campaign with no ads. Fail fast instead.
	for i, v := range validVariants {
		if err := checkVariantLimits(i, v, in.EventName); err != nil {
			return nil, err
		}
	}

	if err := validateRegistrationURL(in.RegistrationURL); err != nil {
		return nil, err
	}
	// A carousel card's own link (#1032), before any request.
	if err := CheckCardLinks(in.Format, in.Variants); err != nil {
		return nil, err
	}

	for i := range budgets {
		if b := budgets[i].budget; math.IsNaN(b) || math.IsInf(b, 0) || b <= 0 {
			return nil, budgets[i].refuse(domain.PreflightRefusalf("invalid budget: must be a positive number"))
		}
	}
	// NOTE: no fixed major-unit budget cap is applied here. A hardcoded ceiling (in
	// whole currency units) wrongly rejected realistic budgets in low-value
	// currencies — e.g. a few-thousand-USD-equivalent budget in VND (offset 1)
	// exceeds a 100M major-unit cap while being a perfectly ordinary spend. The
	// offset-aware overflow guard below (after the account currency offset is
	// resolved) is the authoritative overflow check: it rejects only budgets whose
	// SCALED minor-unit value would exceed int64, which is the value actually sent.
	// A negative explicit offset is malformed and can be rejected here, before any
	// network call. The unset (zero) case is resolved from the account preflight
	// below (Step 1); the minor-unit conversion happens there, once the offset is
	// known but still BEFORE any mutating call.
	if c.account.CurrencyOffset < 0 {
		return nil, domain.PreflightRefusalf("meta: AccountConfig.CurrencyOffset must not be negative (100 for most currencies, 1 for zero-decimal like JPY)")
	}

	if !dateRE.MatchString(in.StartDate) {
		return nil, domain.PreflightRefusalf("invalid start date format: %s — expected YYYY-MM-DD", domain.CallerValue(in.StartDate))
	}
	if !dateRE.MatchString(in.EndDate) {
		return nil, domain.PreflightRefusalf("invalid end date format: %s — expected YYYY-MM-DD", domain.CallerValue(in.EndDate))
	}
	// time.Parse with this layout rejects BOTH a malformed string and a
	// well-formed-but-impossible date (e.g. 2026-13-40), so the error is about an
	// invalid calendar VALUE, not merely a bad format.
	startDate, err := time.Parse("2006-01-02", in.StartDate)
	if err != nil {
		return nil, domain.PreflightRefusalf("invalid start date %s — expected a real calendar date in YYYY-MM-DD format", domain.CallerValue(in.StartDate))
	}
	endDate, err := time.Parse("2006-01-02", in.EndDate)
	if err != nil {
		return nil, domain.PreflightRefusalf("invalid end date %s — expected a real calendar date in YYYY-MM-DD format", domain.CallerValue(in.EndDate))
	}
	// Compare the parsed time.Time values rather than the raw strings: both are
	// already parsed here, so !endDate.After(startDate) states the intent directly
	// instead of relying on lexicographic ordering of the date strings.
	if !endDate.After(startDate) {
		return nil, domain.PreflightRefusalf("end date %s must be after start date %s", domain.CallerValue(in.EndDate), domain.CallerValue(in.StartDate))
	}
	// Reject a start date already in the past (compared by calendar day in UTC):
	// Meta rejects a past schedule, but only after the campaign is created, so
	// fail fast here before any mutating call.
	today := c.timeNow().UTC().Truncate(24 * time.Hour)
	if startDate.Before(today) {
		return nil, domain.PreflightRefusalf("start date %s is in the past", domain.CallerValue(in.StartDate))
	}

	// AccountID is required to build every Graph endpoint (/{accountID}/campaigns
	// etc.). An empty AccountID would produce malformed "//campaigns" requests, so
	// fail fast before any mutating call rather than issuing a bad request.
	if strings.TrimSpace(c.account.AccountID) == "" {
		return nil, domain.PreflightRefusalf("AccountID is required to create a Meta campaign; configure an ad account for this client")
	}
	// A non-empty check is not enough: AccountID is interpolated into every Graph
	// path, so a value with delimiters ('/', '?', '#'), '..', or control chars
	// could redirect a request to a different endpoint. Validate the documented
	// act_<digits> format before any mutating call. Mirrors twitter/client.go's
	// anchored accountIDRe check.
	if !accountIDRE.MatchString(c.account.AccountID) {
		return nil, domain.PreflightRefusalf("AccountID %s is malformed: expected the format act_<digits> (e.g. act_193556282970417)", domain.CallerValue(c.account.AccountID))
	}

	// PageID is required for the creative flow (object_story_spec.page_id) and,
	// for some objectives, the promoted_object. Fail fast before any mutating
	// call so a missing PageID doesn't create a paid campaign that can't get ads.
	if strings.TrimSpace(c.account.PageID) == "" {
		return nil, domain.PreflightRefusalf("PageID is required to create Meta creatives; configure a Facebook Page for this account")
	}
	// A non-empty check is not enough: a malformed Page id would pass, then the
	// campaign and ad set get created before the creative fails (non-fatally),
	// leaving orphaned paid resources. Meta Page ids are numeric strings, so
	// validate the format before the first POST.
	if !numericIDRE.MatchString(c.account.PageID) {
		return nil, domain.PreflightRefusalf("PageID %s is malformed: Meta Page IDs are numeric strings", domain.CallerValue(c.account.PageID))
	}
	if err := checkBoostPage(in.BoostPost, c.account.PageID); err != nil {
		return nil, err
	}

	// Project is required: the campaign name's Project segment must be the caller-
	// supplied canonical LFX project slug (docs/api-catalog.md). Reject an empty or
	// whitespace-only Project before any mutating call rather than silently
	// substituting a placeholder (e.g. "tlf"), which could mis-attribute a
	// non-Linux-Foundation campaign to the wrong project.
	if strings.TrimSpace(in.Project) == "" {
		return nil, domain.PreflightRefusalf("project is required: supply the canonical LFX project slug for the campaign name's Project segment")
	}

	// EventName is required: it is the base-name segment of every generated name
	// (campaign, ad set, creative, ad) and feeds downstream UTM/attribution. Reject
	// an empty or whitespace-only EventName before any mutating call rather than
	// creating paid resources with an empty base-name segment (e.g. " - Traffic"),
	// which would also break attribution.
	if strings.TrimSpace(in.EventName) == "" {
		return nil, domain.PreflightRefusalf("event name is required: supply a non-empty base name for the campaign name and attribution segments")
	}
	// Normalize EventName to its trimmed form for the rest of the flow. Only
	// buildCampaignName trims internally; the ad-set/creative/ad names and the UTM
	// builder (utm_term) consume in.EventName raw, so a padded value like
	// " KubeCon EU " would otherwise yield inconsistent names and a malformed
	// utm_term=-kubecon-eu-. Trim once here so every consumer sees the same value.
	in.EventName = strings.TrimSpace(in.EventName)

	// Normalize Objective in place (trim + lowercase) so every consumer sees the
	// same value: objectiveParams keys are lowercase, so a padded/upper value like
	// " Traffic" would otherwise fail the lookup as "unknown" even though it is
	// valid, and a whitespace-only value would not be treated as empty (and so not
	// default to "traffic"). buildCampaignName also reads in.Objective, so normalize
	// before it is called.
	in.Objective = strings.ToLower(strings.TrimSpace(in.Objective))

	// Normalize RegistrationURL in place so validation and UTM construction see the
	// same value: validateRegistrationURL trims before parsing, but buildUTMURL reads
	// in.RegistrationURL directly — a padded URL like " https://x/ " would otherwise
	// pass validation yet be concatenated un-trimmed into the creative click URL,
	// producing a malformed parse. Trim once here, ahead of both consumers.
	in.RegistrationURL = strings.TrimSpace(in.RegistrationURL)

	// The Instagram identity and EU DSA disclosures are trimmed in place and checked BEFORE any
	// mutating call (CheckPublishIdentity): a malformed IGSID, a one-sided disclosure pair, or an
	// EU-targeted ad set with no disclosures is deterministically unpublishable and knowable here.
	// The dispatcher runs the same check synchronously at create time (a 400); this is the backstop
	// for any path that skipped it.
	pid := PublishIdentity{GeoTargets: in.GeoTargets, InstagramUserID: in.InstagramUserID, DSABeneficiary: in.DSABeneficiary, DSAPayor: in.DSAPayor}
	if err := CheckPublishIdentity(&pid); err != nil {
		return nil, err
	}
	for i := range in.AdSets {
		pid.GeoTargets = in.AdSets[i].GeoTargets
		if err := CheckPublishIdentity(&pid); err != nil {
			return nil, plans[i].refuse(err)
		}
	}
	in.InstagramUserID, in.DSABeneficiary, in.DSAPayor = pid.InstagramUserID, pid.DSABeneficiary, pid.DSAPayor
	// The Instagram identity is bound only when the ad set actually runs on Instagram; a
	// Facebook-only ad set's creatives are left exactly as before.
	if !UsesInstagram(in.Placements) {
		in.InstagramUserID = ""
	}

	// Resolve the objective and validate deterministic inputs (placements and the
	// promoted object) BEFORE the first mutating call, so an input error never
	// creates a paid campaign.
	objective := defaultObjective(in.Objective)
	objParams, ok := objectiveParams[objective]
	if !ok {
		return nil, domain.PreflightRefusalf("unknown Meta objective: %s. Valid objectives: %s", domain.CallerValue(objective), strings.Join(objectiveKeys(), ", "))
	}
	// Both are pure, service-authored validations of caller config and the account's Page /
	// pixel ids, so their refusals are operator-safe (issue #208).
	placementTargeting, err := buildPlacementTargeting(in.Placements)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	// A custom conversion (#1139) is checked first: it takes the place of the pixel.
	if in.CustomConversionID, err = NormalizeCustomConversion(in); err != nil {
		return nil, err
	}
	if err := CheckPlacementObjective(in.Placements, objective, in.LeadFormID); err != nil {
		return nil, err
	}
	if err := CheckPlacementVideo(in.Placements, in.Format, in.Variants); err != nil {
		return nil, err
	}
	promotedObject, err := buildPromotedObject(objective, c.account.PageID, in.PixelID, in.CustomConversionID)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	// An existing Instant Form (#550, gap 8) turns the leads objective into a real lead ad:
	// OUTCOME_LEADS, a LEAD_GENERATION ad set on the Page, and the form on every creative. Without
	// one, leads keeps its interim website-traffic mapping. Checked before any request; the form
	// itself is read after the account preflight (checkLeadForm).
	if in.LeadFormID, err = NormalizeLeadForm(objective, in.LeadFormID); err != nil {
		return nil, err
	}
	if in.LeadFormID != "" {
		objParams = leadFormObjectiveParams
		promotedObject = map[string]any{"page_id": c.account.PageID}
		if err := CheckLeadFormCallToAction(in.CallToAction); err != nil {
			return nil, err
		}
	}
	// A phone number (#1226) turns the leads objective into a phone call campaign.
	if in.CallPhoneNumber, err = NormalizeCallAd(in); err != nil {
		return nil, err
	}
	if in.CallPhoneNumber != "" {
		objParams, promotedObject = callObjectiveParams, map[string]any{"page_id": c.account.PageID}
		callPlacementTargeting(placementTargeting)
	}
	// A message app (#1228) makes an engagement campaign's ads open a chat.
	if in.MessageApp, err = NormalizeMessageAd(in); err != nil {
		return nil, err
	}
	if err := CheckMessageCreatives(in.MessageApp, in.InstagramUserID, in.Variants); err != nil {
		return nil, err
	}
	if in.MessageApp != "" {
		objParams = messageObjectiveParams
	}
	// The call-to-action button and the conversion event (#550), both checked here with the rest
	// of the deterministic inputs, before any request.
	if in.CallToAction, err = NormalizeCallToAction(in.CallToAction); err != nil {
		return nil, err
	}
	if in.CreativeEnrollment, err = NormalizeCreativeEnrollment(in.CreativeEnrollment); err != nil {
		return nil, err
	}
	conversionEvent, err := NormalizeConversionEvent(objective, in.ConversionEvent)
	if err != nil {
		return nil, err
	}
	if err := CheckWebsiteLeads(objective, conversionEvent, in.PixelID, in.LeadFormID); err != nil {
		return nil, err
	}
	// A conversion event (#1134) or a custom conversion (#1139) turns the leads objective into a website
	// leads campaign.
	websiteLeads := IsWebsiteLeads(objective, conversionEvent, in.CustomConversionID)
	if websiteLeads {
		objParams, promotedObject = websiteLeadObjectiveParams, websiteLeadPromotedObject(in.PixelID, conversionEvent, in.CustomConversionID)
	} else if conversionEvent != "" && promotedObject != nil {
		promotedObject["custom_event_type"] = conversionEvent
	}
	for i := range plans {
		p := &plans[i]
		if p.audience, err = NormalizeAudienceTargeting(p.targeting); err != nil {
			return nil, p.refuse(err)
		}
		if err := CheckDevicePlacements(p.audience, in.Placements); err != nil {
			return nil, p.refuse(err)
		}
		if err := CheckUserOS(p.audience, objective); err != nil {
			return nil, p.refuse(err)
		}
	}
	if err := NormalizeFrequencyCap(objective, in.FrequencyCap); err != nil {
		return nil, err
	}
	// The conversions ad set's attribution window (#964), before any request.
	if err := NormalizeAttributionSetting(objective, in.AttributionSetting); err != nil {
		return nil, err
	}
	// The campaign spend cap and the ad set's brand-safety controls (#835), before any request.
	if err := CheckSpendCap(in.SpendCap); err != nil {
		return nil, err
	}
	// The special ad category and the targeting it allows (#1029), before any request.
	adCategories, adCategoryCountries, err := NormalizeSpecialAdCategories(in.SpecialAdCategories, in.SpecialAdCategoryCountries)
	if err != nil {
		return nil, err
	}
	if len(adCategories) > 0 {
		for i := range plans {
			if err := CheckSpecialAdCategoryTargeting(plans[i].audience); err != nil {
				return nil, plans[i].refuse(err)
			}
		}
	}
	// The cost cap (#1038), before any request: the cap itself, then against each budget.
	if err := CheckCostCap(in.CostCap, objective, in.BidCap != 0, in.AdSchedule != nil, 0); err != nil {
		return nil, err
	}
	for i := range budgets {
		if err := CheckCostCap(in.CostCap, objective, in.BidCap != 0, in.AdSchedule != nil, budgets[i].budget); err != nil {
			return nil, budgets[i].refuse(err)
		}
	}
	brandSafety, err := NormalizeBrandSafety(in.BrandSafety)
	if err != nil {
		return nil, err
	}
	// The ad schedule (#550, gap 16), lifetime budgets only, checked before any request.
	schedule, err := NormalizeAdSchedule(in.LifetimeBudget, in.AdSchedule)
	if err != nil {
		return nil, err
	}
	// The ad set's optimization goal: the objective's own unless metaConfig.optimizationGoal picks
	// another one the objective accepts (#550, gap 11), checked here before any request.
	optimizationGoal := objParams.OptimizationGoal
	goal, err := NormalizeOptimizationGoal(objective, in.LeadFormID, in.MessageApp, in.OptimizationGoal)
	if err != nil {
		return nil, err
	}
	if err := CheckGoalDelivery(goal, in.FrequencyCap != nil, in.CostCap != nil); err != nil {
		return nil, err
	}
	if err := CheckGoalCreatives(goal, in.Format, in.Variants); err != nil {
		return nil, err
	}
	// Value bidding and its minimum ROAS (#1187), before any request.
	if err := CheckValueGoal(goal, conversionEvent, in.CustomConversionID); err != nil {
		return nil, err
	}
	minROASFloor, err := CheckMinROAS(in.MinROAS, goal)
	if err != nil {
		return nil, err
	}
	if goal != "" {
		optimizationGoal = goal
		promotedObject = goalPromotedObject(objective, goal, c.account.PageID, promotedObject)
	}

	accountID := c.account.AccountID
	label := c.account.Label
	if label == "" {
		label = accountID
	}

	// Geo filtering and its two refusals run HERE, before Step 1's account preflight GET
	// (issue #208). They read only the caller's GeoTargets and this package's static
	// eligibility tables — nothing the preflight returns — so a geo list Meta cannot use costs
	// no upstream round trip, and both refusals are pre-send refusals in the PreflightRefusal
	// sense. They used to run after the preflight and the currency resolution, as bare
	// fmt.Errorf. The "dropped"/"skipped" Steps lines are still appended at Step 2, after the
	// preflight's "Account verified" line, in the same order as before; each listed entry is
	// now quoted (or withheld) through callerValueList.
	for i := range plans {
		p := &plans[i]
		if p.geoCountries, p.droppedGeos, p.skippedGeos, err = resolveGeoCountries(p.geoTargets, p.audience); err != nil {
			return nil, p.refuse(err)
		}
		if in.CallPhoneNumber == "" {
			continue
		}
		if len(p.geoCountries) > 0 {
			if err := checkCallCountry(in.CallPhoneNumber, p.geoCountries); err != nil {
				return nil, p.refuse(err)
			}
		}
		p.audience = callTargeting(p.audience)
	}
	// A labelled or later-slot campaign's composed name is bounded (cs-3), BEFORE Step 1's GET:
	// its inputs are all settled above, so an over-long name costs no upstream round trip and is
	// a pre-send refusal. The message quotes only rune counts this service computed.
	if in.labelledName() {
		if n := utf8.RuneCountInString(buildCampaignName(in, plansGeo(plans, false))); n > maxLabelledCampaignNameRunes {
			return nil, domain.PreflightRefusalf("composed campaign name is too long: %d characters (max %d for a labelled or additional campaign); shorten the event name", n, maxLabelledCampaignNameRunes)
		}
	}

	// Step 1: Account preflight (GET the ad-account object). This both verifies
	// access and fetches the account's ISO 4217 currency CODE — from which the
	// minor-unit offset used to encode the budget is DERIVED (see below; the
	// AdAccount node does not expose a currency_offset field). It runs BEFORE any
	// mutating call, so an unknown/undeterminable currency fails before a paid
	// resource exists.
	//
	// A genuine CALLER-context cancellation/deadline must short-circuit here —
	// otherwise, for inputs that go on to fail the currency or budget checks,
	// CreateCampaign would return that validation error and mask the fact that the
	// caller cancelled.
	// Distinguish the caller ctx (ctx.Err() != nil) from the client's own
	// http.Client.Timeout, which surfaces as a DeadlineExceeded-wrapped error while
	// the caller ctx is still live.
	var acct accountPreflight
	preflightErr := c.doRequest(ctx, http.MethodGet, "/"+accountID+"?fields=name,account_status,currency", nil, &acct)
	if preflightErr != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("meta campaign aborted during account preflight: %w", ctx.Err())
		}
		steps = append(steps, fmt.Sprintf("Account preflight warning: %s", truncateErr(preflightErr, 300)))
	} else {
		// The preflight fetched account_status; a successful GET is not the same as an
		// ACTIVE account. If the account is in a known-inactive state, fail BEFORE any
		// mutating call rather than creating a paid campaign that Meta would reject at a
		// later step. A status of 0 (unreported) or any value not known to be bad is
		// allowed through — this blocks only definitively-disabled accounts.
		if reason, bad := inactiveAccountStatusLabels[acct.AccountStatus]; bad {
			return nil, fmt.Errorf("meta ad account %s is not active (account_status %d: %s); resolve the account status in Meta Ads Manager before creating campaigns", accountID, acct.AccountStatus, reason)
		}
		if acct.AccountStatus == metaAccountStatusActive {
			steps = append(steps, fmt.Sprintf("Account verified: %s (%s, active)", label, accountID))
		} else {
			steps = append(steps, fmt.Sprintf("Account verified: %s (%s)", label, accountID))
		}
	}

	// Everything the targeting and the lead form name is read here, after the account preflight and
	// before anything is created: what Meta would refuse at the ad set is refused now instead.
	adCategoryCountries, err = c.checkPlanReads(ctx, accountID, plans, targetingReads{
		leadFormID: in.LeadFormID, brandSafety: brandSafety,
		dsaDisclosed: in.DSABeneficiary != "" && in.DSAPayor != "", adCategories: adCategories, adCategoryCountries: adCategoryCountries,
	})
	if err != nil {
		return nil, err
	}
	// A place smaller than a country has named its country now (#1226).
	if err := checkCallCountry(in.CallPhoneNumber, slices.Concat(plans[0].geoCountries, plans[0].geoParents)); err != nil {
		return nil, err
	}
	// The post a boost promotes is read here too (#1136), before the first write.
	if err := c.checkBoostPost(ctx, in.BoostPost); err != nil {
		return nil, err
	}
	if err := c.checkBoostInstagramMedia(ctx, in.BoostInstagramMedia, in.InstagramUserID); err != nil {
		return nil, err
	}
	// A create that targets no whole country names its campaign after the parent countries.
	nameGeo := plansGeo(plans, true)

	// Resolve the currency offset used to convert the whole-currency-unit budget to
	// Meta minor units (NOT an FX conversion — the caller's amount is already in the
	// account's currency). Most currencies use 100; zero-decimal currencies
	// (JPY/KRW/CLP) use 1. Precedence: the ACCOUNT CURRENCY is authoritative — if
	// the preflight returns a recognized currency, its derived offset is used, and a
	// conflicting explicit AccountConfig.CurrencyOffset is REJECTED (a stale
	// override would mis-scale the budget). An explicit offset is only relied on as
	// a FALLBACK when the preflight fails or its currency isn't in the
	// supported-currency map. If neither yields a usable (positive) offset — the
	// currency is unknown/absent AND no explicit offset — fail HERE, before any
	// mutating call, rather than guessing 100, which would silently encode a
	// zero-decimal budget 100× too high (a warning after resource creation cannot
	// prevent that budget from being activated).
	// The precedence itself lives in resolveCurrencyOffset, shared with the budget-WRITE
	// path, so an amount this path would refuse to create with cannot be reached by editing
	// a live campaign. Its rules and error texts are the ones that were inline here.
	offset, err := c.resolveCurrencyOffset(acct.Currency, preflightErr)
	if err != nil {
		return nil, err
	}

	// Convert whole account-currency units to Meta minor units and reject budgets
	// that round to zero minor units — all before any mutating call, so a
	// zero/invalid budget never creates a bad ad set.
	//
	// Guard against int64 overflow of the SCALED value before converting. This is
	// the ONLY budget-magnitude ceiling (there is no fixed major-unit cap): both
	// Budget and the offset are otherwise unbounded, so a genuinely huge budget — or
	// a bogus large explicit/preflight offset — could push the product past int64.
	// Converting an out-of-range float to int64 is implementation-defined, so
	// range-check the float product first rather than relying on the budgetMinor<1
	// check to catch a wrapped value. math.MaxInt64 is not exactly representable as a
	// float64, so compare against float64(math.MaxInt64) (which rounds up); a scaled
	// value at or above it (including +Inf from an absurd budget) is rejected as out
	// of range for a currency amount.
	for i := range budgets {
		if budgets[i].budgetMinor, err = budgetToMinorUnits(budgets[i].budget, offset); err != nil {
			return nil, budgets[i].refuse(err)
		}
	}
	// The campaign spend cap (#835), encoded against the same offset, still before any write.
	var spendCapMinor int64
	if in.SpendCap != nil {
		if spendCapMinor, err = spendCapMinorUnits(*in.SpendCap, offset, acct.Currency); err != nil {
			return nil, err
		}
	}
	var costCapMinor int64
	if in.CostCap != nil {
		if costCapMinor, err = costCapMinorUnits(*in.CostCap, offset); err != nil {
			return nil, err
		}
	}
	// The manual bid cap, encoded against the same offset and refused — never rounded — when it is
	// not a whole number of minor units. Still before any mutating call.
	var bidCapMinor int64
	if in.BidCap != 0 {
		if optimizationGoal != OptimizationLinkClicks {
			return nil, &bidAmountError{msg: fmt.Sprintf("manual bidding needs an ad set that optimizes for link clicks (traffic or leads, without another optimizationGoal); %q optimizes for %s", objective, optimizationGoal)}
		}
		if bidCapMinor, err = CreateBidMinorUnits(in.BidCap, offset); err != nil {
			return nil, err
		}
		// A daily budget under BidCapDailyBudgetMultiple x the bid is refused by Meta at the
		// ad-set POST, after the campaign exists — so refuse it here, in exact minor units. The
		// product is checked BEFORE it is formed (PR #332 review): with a large fallback offset a
		// legal bid could encode near int64's limit, and an overflowing 5x would wrap negative and
		// pass every budget. CreateBidMinorUnits' exact bound (MaxExactMinorUnits) now keeps every
		// encoded bid far below that; this stays as the backstop if that bound ever changes.
		if !in.LifetimeBudget && bidCapMinor > math.MaxInt64/BidCapDailyBudgetMultiple {
			return nil, &bidAmountError{msg: fmt.Sprintf("the bid is too large: the daily budget Meta requires for it (%d times the bid) cannot be represented at the ad account currency's minor-unit scale", BidCapDailyBudgetMultiple)}
		}
		for i := range budgets {
			if !in.LifetimeBudget && budgets[i].budgetMinor < BidCapDailyBudgetMultiple*bidCapMinor {
				return nil, budgets[i].refuse(&bidAmountError{msg: fmt.Sprintf("a link-click bid cap needs a daily budget of at least %d times the bid (Meta's minimum)", BidCapDailyBudgetMultiple)})
			}
		}
	}

	// Step 2: geo filtering (done above, before Step 1) + campaign creation.
	// Both lists render through callerValueList, as the geo refusals do: droppedGeos is
	// raw caller text that failed validation (it can be a URL carrying a token) and the
	// Steps are persisted on the job, so each entry is quoted or withheld. skippedGeos is
	// table-vetted, but goes the same way so the two lines quote codes alike.
	for _, p := range plans {
		from := ""
		if p.entry > 0 {
			from = fmt.Sprintf(" from ad set %d", p.entry)
		}
		if len(p.droppedGeos) > 0 {
			steps = append(steps, fmt.Sprintf("Geo targets dropped%s (invalid code or not eligible for Meta ad targeting, e.g. sanctioned/excluded countries): %s", from, callerValueList(p.droppedGeos)))
		}
		if len(p.skippedGeos) > 0 {
			steps = append(steps, fmt.Sprintf("Geo targets skipped%s (require regional compliance declaration in Meta Ads Manager): %s", from, callerValueList(p.skippedGeos)))
		}
	}

	campaignName := buildCampaignName(in, nameGeo)

	// Step 2a: reconcile by name BEFORE creating. buildCampaignName is fully
	// deterministic (same brief → same name), so a retry after a prior
	// UNCONFIRMED/malformed-success outcome reaches the exact same name — but
	// Meta enforces no name uniqueness and would silently create a SECOND paid
	// campaign rather than reject the duplicate (unlike Google/Microsoft, which
	// error on a duplicate name and let the client self-heal by re-resolving the
	// id). Looking the name up first, instead of reacting to a duplicate-name
	// error that Meta never sends, is the only way to close that window.
	//
	// GATED on in.ReconcileByName, and that flag is false everywhere today. The name is
	// not a brief-unique key and the orchestrator does not yet re-dispatch a retained
	// partial, so an UNCONDITIONAL lookup cannot help the retry case it was written for
	// and does harm the two cases it can actually reach — a different brief sharing the
	// four name segments, and the documented delete → re-dispatch flow, which exists to
	// correct a campaign's config and would instead silently reuse the old one. See the
	// field's doc on CampaignInput for the full reasoning and for who sets it
	// (LFXV2-2665's reconcile path, which knows it is resuming one dispatch generation).
	var existingCampaignID string
	var lookupErr error
	if in.ReconcileByName {
		existingCampaignID, lookupErr = c.findCampaignByName(ctx, accountID, campaignName, objParams.CampaignObjective)
	}
	if lookupErr != nil {
		// A DEFINITE conflict is checked before anything else, including the caller's
		// context: the lookup already completed and read the match's status/objective, so
		// the name is known to be occupied by a campaign this create cannot adopt. That
		// fact does not become uncertain because the caller later went away. Nothing was
		// created and a retry re-reads the same conflict, so this is a clean failure.
		if errors.Is(lookupErr, errLookupConflict) {
			return nil, fmt.Errorf("meta campaign creation blocked: %w", lookupErr)
		}
		if ctx.Err() != nil {
			// A cancelled/deadlined caller context aborts the create, but "nothing
			// created BY THIS CALL" is not the question this lookup answers — it exists
			// to find a campaign a PRIOR ambiguous attempt may already have created
			// under the same deterministic name. A cancel leaves that unanswered, which
			// is exactly the ambiguous case below, so the name-carrying partial must be
			// retained rather than dropped: returning a bare (nil, err) makes
			// IsOutcomeUnconfirmed false, the dispatcher records a clean failure and
			// releases the claim, and the next retry re-POSTs the same name into an
			// account where Meta enforces no uniqueness — a duplicate PAID campaign.
			// The ad set lookup below already returns partialResult() on cancel for the
			// same reason; this path was the odd one out.
			steps = append(steps, "Campaign lookup was CUT SHORT by a cancelled/expired caller context; cannot confirm the campaign name is absent — verify in Meta Ads Manager before retrying")
			return &CampaignResult{
				Platform:     "meta-ads",
				CampaignName: campaignName,
				AccountID:    accountID,
				MetaURL:      fmt.Sprintf("%s/adsmanager/manage/campaigns?act=%s", c.adsManagerURL, strings.TrimPrefix(accountID, "act_")),
				Steps:        steps,
			}, fmt.Errorf("meta campaign creation aborted during name lookup UNCONFIRMED (caller context done; cannot confirm %q is absent, verify in Meta Ads Manager before retrying): %w",
				campaignName, errors.Join(errLookupAmbiguous, lookupErr))
		}
		// EVERY failed lookup is UNCONFIRMED, including a pre-send dial error and a
		// definite 4xx. An earlier version gated this on createOutcomeAmbiguous and it
		// was answering the wrong question: createOutcomeAmbiguous asks "could THIS
		// request have created something", and a GET never creates anything, so on this
		// path it reduces to "was the transport ambiguous" — which is not what the caller
		// needs to know. The lookup exists to establish that the campaign NAME IS ABSENT,
		// so that a prior ambiguous attempt can be adopted instead of duplicated. A dial
		// error establishes nothing about absence. A 4xx establishes nothing about
		// absence. Both leave the question exactly as open as a timeout does.
		//
		// The consequence of getting it wrong is not symmetric. Returning (nil, err) makes
		// IsOutcomeUnconfirmed false, so the dispatcher records a clean failure, releases
		// the retained partial, and the next dispatch POSTs the same deterministic name
		// into an account where Meta enforces no name uniqueness — a duplicate PAID
		// campaign. Over-reporting UNCONFIRMED costs an operator one look in Ads Manager.
		// This is the same reasoning the cancelled-context branch above already applied;
		// that branch was not a special case, it was the general rule arrived at early.
		steps = append(steps, "Campaign lookup FAILED, so its outcome is UNCONFIRMED; cannot confirm the campaign name is absent — verify in Meta Ads Manager before retrying")
		return &CampaignResult{
			Platform:     "meta-ads",
			CampaignName: campaignName,
			AccountID:    accountID,
			MetaURL:      fmt.Sprintf("%s/adsmanager/manage/campaigns?act=%s", c.adsManagerURL, strings.TrimPrefix(accountID, "act_")),
			Steps:        steps,
		}, fmt.Errorf("meta campaign lookup UNCONFIRMED (cannot confirm %q is absent; verify in Meta Ads Manager before retrying): %w",
			campaignName, errors.Join(errLookupAmbiguous, lookupErr))
	}

	var campaignID string
	if existingCampaignID != "" {
		campaignID = existingCampaignID
		steps = append(steps, fmt.Sprintf("Campaign already exists by name: %s (not re-created)", campaignID))
		// A reused campaign keeps the spend_cap it was created with, so a requested cap must
		// already be that cap (a reconcile resumes the same dispatch, whose first POST sent it).
		// Anything else is refused here, before the first write of this call (#835, PR #848).
		if spendCapMinor > 0 {
			if err := c.checkReusedSpendCap(ctx, existingCampaignID, spendCapMinor); err != nil {
				return nil, err
			}
			steps = append(steps, "Spend cap matches the existing campaign's spend_cap")
		}
		// It keeps its special ad category the same way (#1029).
		if len(adCategories) > 0 {
			if err := c.checkReusedSpecialAdCategories(ctx, existingCampaignID, adCategories, adCategoryCountries); err != nil {
				return nil, err
			}
			steps = append(steps, "Special ad categories match the existing campaign's")
		}
	} else {
		var campaignResp createResponse
		campaignBody := map[string]any{
			"name":                  campaignName,
			"objective":             objParams.CampaignObjective,
			"status":                "PAUSED",
			"special_ad_categories": []string{},
		}
		if in.CampaignBudget {
			campaignBody[budgetField(in.LifetimeBudget)] = budgets[0].budgetMinor
			campaignBody["bid_strategy"] = createBidStrategy(in)
		} else {
			campaignBody["is_adset_budget_sharing_enabled"] = false
		}
		if spendCapMinor > 0 {
			campaignBody["spend_cap"] = spendCapMinor
		}
		if len(adCategories) > 0 {
			campaignBody["special_ad_categories"] = adCategories
			campaignBody["special_ad_category_country"] = adCategoryCountries
		}
		err = c.doCreate(ctx, "/"+accountID+"/campaigns", campaignBody, &campaignResp)
		if err != nil {
			// An AMBIGUOUS failure (transport/timeout or a 5xx) can occur AFTER Meta
			// committed the create: the possibly-created PAUSED campaign has the
			// deterministic campaignName, so return a partial result carrying it (like
			// the no-id 2xx case below) plus an UNCONFIRMED step, rather than discarding
			// the name and letting a retry duplicate it. A clear 4xx/validation error
			// means nothing was created, so keep the plain (nil, err). The name is what
			// makes the orphan findable — by an operator in Ads Manager today, and by
			// findCampaignByName above once ReconcileByName is actually set by a caller
			// (nothing in internal/dispatch does yet; the reconciliation is dormant).
			if createOutcomeAmbiguous(err) {
				steps = append(steps, "Campaign creation outcome is UNCONFIRMED (ambiguous response — timeout, server error, or an unfollowed redirect); a PAUSED campaign may exist — verify by name in Meta Ads Manager")
				return &CampaignResult{
					Platform:     "meta-ads",
					CampaignName: campaignName,
					AccountID:    accountID,
					MetaURL:      fmt.Sprintf("%s/adsmanager/manage/campaigns?act=%s", c.adsManagerURL, strings.TrimPrefix(accountID, "act_")),
					Steps:        steps,
				}, fmt.Errorf("meta campaign creation UNCONFIRMED (a PAUSED campaign %q may exist): %w", campaignName, err)
			}
			return nil, err
		}
		campaignID = campaignResp.ID
		if campaignID == "" {
			// A 2xx with no id is a malformed success: Meta may have created a PAUSED
			// campaign whose id we couldn't read. Return a partial result carrying the
			// campaign NAME so an orphan is reconcilable by name (not discarded), with an
			// UNCONFIRMED note — reconcilable by an operator in Ads Manager now, and by
			// findCampaignByName above once a caller sets ReconcileByName.
			steps = append(steps, "Campaign creation returned no campaign ID (malformed response); a PAUSED campaign may exist — verify by name in Meta Ads Manager")
			return &CampaignResult{
				Platform:     "meta-ads",
				CampaignName: campaignName,
				AccountID:    accountID,
				MetaURL:      fmt.Sprintf("%s/adsmanager/manage/campaigns?act=%s", c.adsManagerURL, strings.TrimPrefix(accountID, "act_")),
				Steps:        steps,
			}, fmt.Errorf("meta campaign creation succeeded but returned no campaign ID (a PAUSED campaign %q may exist)", campaignName)
		}
		// Non-empty is not the same as usable, and this is the ONE campaign id in this
		// client that never passes through numericIDRE: findCampaignByName gates the id
		// it returns, and every consumer of a STORED id gates it again
		// (UpdateCampaignStatus, findAdSetByName), but a freshly created id goes straight
		// into the ad set body and into CampaignResult.CampaignID, which is persisted and
		// spliced into "/{campaignID}/..." paths on later calls. A malformed 2xx carrying
		// "123?fields=x" or a padded "123 " would therefore be stored now and rejected
		// much later, at a call site with no idea a campaign was created. Gate it here,
		// where the campaign name is still in hand.
		//
		// Classified as a malformed SUCCESS, exactly like the empty-id case above: the
		// campaign almost certainly exists (Meta answered 2xx), it just isn't addressable
		// by id — so the name-carrying UNCONFIRMED partial is what makes a retry reconcile
		// by name instead of creating a duplicate paid campaign.
		campaignID = strings.TrimSpace(campaignID)
		if !numericIDRE.MatchString(campaignID) {
			steps = append(steps, fmt.Sprintf("Campaign creation returned an unusable campaign ID %q (malformed response); a PAUSED campaign may exist — verify by name in Meta Ads Manager", campaignID))
			return &CampaignResult{
				Platform:     "meta-ads",
				CampaignName: campaignName,
				AccountID:    accountID,
				MetaURL:      fmt.Sprintf("%s/adsmanager/manage/campaigns?act=%s", c.adsManagerURL, strings.TrimPrefix(accountID, "act_")),
				Steps:        steps,
			}, fmt.Errorf("meta campaign creation succeeded but returned a non-numeric campaign ID %q (a PAUSED campaign %q may exist; verify in Meta Ads Manager before retrying)", campaignID, campaignName)
		}
		steps = append(steps, fmt.Sprintf("Campaign created: %s (%s, PAUSED)", campaignID, objectiveLabel(objective)))
	}
	if in.PartnerPageID != "" || in.PartnerInstagramUserID != "" {
		steps = append(steps, partnerStep)
	}

	// Step 3: Ad set (budget, placements, and promoted object were validated up
	// front, before the campaign was created).
	// The campaign's only ad set. Several (#1161) carry their own names and are recorded in AdSets.
	only := &plans[0]
	adSetName := fmt.Sprintf("%s - %s", in.EventName, objectiveLabel(objective))
	if len(in.AdSets) > 0 {
		adSetName = ""
	}

	// partialResult builds a *CampaignResult carrying the resources already created
	// (the PAUSED campaign, and the ad set once it exists) plus the steps so far.
	// It is returned ALONGSIDE the error at every downstream failure point after the
	// campaign POST succeeds, so an orphaned paid resource is identifiable by ID for
	// cleanup/reconcile without parsing the human-readable error string, and a caller
	// retry can reconcile instead of blindly re-creating. adSetID/adCount are captured
	// by reference so the result reflects whatever exists at the failure point.
	// Mirrors the twitter/reddit clients' partial-result helper.
	var adSetID string
	adCount := 0
	// Captured by reference like adCount, so a PARTIAL result returned from a failure
	// after some ads were created still names them (and their image hashes).
	var ads []AdResult
	// Every video this run uploads (#550 gap 9), captured by reference like ads.
	videoIDs := map[string]string{}
	resultFormat := ""
	if carousel {
		resultFormat = FormatCarousel
	}
	if boost {
		resultFormat = FormatBoost
	}
	createdGoal := ""         // the chosen goal, from this run's attempt to create the ad set on
	var advantageState string // set once the ad set exists (#1233)
	partialResult := func() *CampaignResult {
		var vids map[string]string
		if len(videoIDs) > 0 {
			vids = videoIDs
		}
		return &CampaignResult{
			Platform:     "meta-ads",
			CampaignName: campaignName,
			CampaignID:   campaignID,
			AdSetName:    adSetName,
			AdSetID:      adSetID,
			AdCount:      adCount,
			AccountID:    accountID,
			MetaURL:      fmt.Sprintf("%s/adsmanager/manage/campaigns?act=%s", c.adsManagerURL, strings.TrimPrefix(accountID, "act_")),
			Steps:        steps,
			Ads:          ads,
			VideoIDs:     vids,
			Format:       resultFormat,
			// On a partial result too: Meta may hold the ad set.
			DynamicCreative:  in.DynamicCreative != nil,
			OptimizationGoal: createdGoal,
			CampaignBudget:   in.CampaignBudget,
			AdvantageState:   advantageState,

			PartnerPageID:          in.PartnerPageID,
			PartnerInstagramUserID: in.PartnerInstagramUserID,
		}
	}

	adSetBody := map[string]any{
		"name":              adSetName,
		"campaign_id":       campaignID,
		"status":            "PAUSED",
		"billing_event":     "IMPRESSIONS",
		"optimization_goal": optimizationGoal,
		"targeting":         adSetTargeting(only.geoCountries, only.audience, placementTargeting, brandSafety, holdsUserOS(in.Objective, adCategories)),
		"start_time":        adSetStartTime(startDate, c.timeNow()),
		"end_time":          in.EndDate + adSetEndSuffix,
	}

	if promotedObject != nil {
		adSetBody["promoted_object"] = promotedObject
	}
	// An instant-form lead ad opens the form on the ad itself (#550, gap 8).
	if in.LeadFormID != "" {
		adSetBody["destination_type"] = DestinationOnAd
	}
	if in.CallPhoneNumber != "" {
		adSetBody["destination_type"] = DestinationPhoneCall
	}
	if in.MessageApp != "" {
		adSetBody["destination_type"] = messageApps[in.MessageApp].destination
	}
	if websiteLeads {
		adSetBody["destination_type"] = DestinationWebsite
	}
	if in.DynamicCreative != nil {
		adSetBody["is_dynamic_creative"] = true
	}
	// The awareness frequency cap (#550, gap 18), checked with the deterministic inputs above.
	if in.FrequencyCap != nil {
		adSetBody["frequency_control_specs"] = frequencyControlSpecs(in.FrequencyCap)
	}
	// The conversions attribution window (#964), checked with the deterministic inputs above.
	if in.AttributionSetting != nil {
		adSetBody["attribution_spec"] = attributionSpec(in.AttributionSetting)
	}
	// The ad schedule in the ad account's time zone, with the day-parting pacing it needs (#550,
	// gap 16), checked with the deterministic inputs above.
	if schedule != nil {
		adSetBody["adset_schedule"] = adSetSchedule(schedule)
		adSetBody["pacing_type"] = []string{PacingDayParting}
	}

	// EU DSA advertiser/payer disclosure. Attached only when supplied: Meta rejects an
	// empty string, and a flow that targets no regulated location does not need them.
	// When targeting DOES include a regulated location, Meta blocks publish until both
	// are present ("Please add Advertiser" / "Please add Payer"), so a launch-ready
	// config must set them.
	if in.DSABeneficiary != "" {
		adSetBody["dsa_beneficiary"] = in.DSABeneficiary
	}
	if in.DSAPayor != "" {
		adSetBody["dsa_payor"] = in.DSAPayor
	}

	// A campaign that holds the budget holds the bid strategy too, and its ad sets carry neither (#1205).
	if !in.CampaignBudget {
		adSetBody[budgetField(in.LifetimeBudget)] = only.budgetMinor
		adSetBody["bid_strategy"] = createBidStrategy(in)
	}
	// MANUAL bidding: a bid cap charged per link click, the shape the bid lever accepts. The
	// optimization goal is already LINK_CLICKS (checked above), so all three fields name the same
	// click and bid_amount is a max cost per link click in minor units. Meta: "If you select this
	// [LOWEST_COST_WITH_BID_CAP], you must provide a bid cap with the bid_amount field", and a
	// non-impression billing event's bid is "for each occurrence, and has a minimum value 1 US
	// cents" (Ad Set reference, https://developers.facebook.com/docs/marketing-api/reference/ad-campaign).
	if bidCapMinor > 0 {
		adSetBody["billing_event"] = BillingEventLinkClicks
		adSetBody["bid_amount"] = bidCapMinor
	}
	// A cost cap (#1038): the average cost per result to aim for, billed on impressions like
	// automatic bidding (see BidStrategyCostCap). Never beside a bid cap (CheckCostCap).
	if costCapMinor > 0 {
		adSetBody["bid_amount"] = costCapMinor
	}
	// A minimum ROAS (#1187), never beside a bid_amount (see BidStrategyMinROAS).
	if in.MinROAS != nil {
		adSetBody["bid_constraints"] = map[string]any{"roas_average_floor": minROASFloor}
	}

	if len(in.AdSets) > 0 {
		createdGoal = goal
		r := partialResult()
		if err := c.createSeveralAdSets(ctx, in, accountID, adSetBody, plans, brandSafety, placementTargeting, r); err != nil {
			return r, err
		}
		r.BidApplied, r.CustomConversionID, r.LeadFormID, r.MessageApp = true, in.CustomConversionID, in.LeadFormID, in.MessageApp
		r.ConversionEvent, _ = promotedObject["custom_event_type"].(string)
		return r, nil
	}

	// Reconcile the ad set by name too, same rationale as the campaign lookup above:
	// adSetName is deterministic ("<EventName> - <objective label>", disambiguated by
	// the campaign scope rather than by the name itself), so a prior attempt that got
	// as far as the ad set left one under this campaign that must not be re-POSTed.
	//
	// Gated on existingCampaignID: this lookup is only meaningful when THIS call reused
	// a campaign a PRIOR attempt created. If the campaign was created a few lines above,
	// its id was allocated by Meta just now — no earlier attempt could have parented an
	// ad set to an id that did not exist yet, so the GET can only ever return empty. It
	// would still be a live network call that can fail, and a transient failure there
	// would abandon a freshly created campaign as an orphan for no reconciliation
	// benefit at all. Skip it.
	var existingAdSetID string
	if existingCampaignID != "" {
		var adSetLookupErr error
		existingAdSetID, adSetLookupErr = c.findAdSetByName(ctx, campaignID, adSetName)
		if adSetLookupErr != nil {
			// Same split as the campaign lookup above, and for the same reason. A definite
			// conflict — findAdSetByName enumerated the name and read a match that is not
			// PAUSED — is a confirmed PRESENCE with a stated reason, so it stays a clean
			// failure whatever the caller's context did afterwards.
			//
			// Clean means nil, not a partial. The dispatcher's rule is result==nil releases
			// the claim and ANY non-nil result is retained as UNCONFIRMED (internal/dispatch/
			// meta.go, at the CreateCampaign call) — there is no third shape for "definite
			// failure, but here is some context". Returning partialResult() here therefore
			// reported a stable, re-readable conflict as "verify in Ads Manager", forever:
			// every retry re-reads the same non-PAUSED ad set and re-retains, which is the
			// loop errLookupConflict exists to prevent.
			//
			// Nothing is lost by dropping the partial, because this branch is reachable only
			// under existingCampaignID != "" — the campaign was FOUND BY NAME, not created by
			// this call — and adSetID/adCount are still zero. The partial described a campaign
			// that predates this dispatch entirely.
			if errors.Is(adSetLookupErr, errLookupConflict) {
				return nil, fmt.Errorf("meta ad set lookup found the name already in use under reused campaign %s (found by name, not created by this call; nothing was created): %w", campaignID, adSetLookupErr)
			}
			// Everything else is UNCONFIRMED, including a cancelled context, a pre-send
			// dial error and a definite 4xx. An earlier version reported those as clean
			// failures on the grounds that "the ad set was definitely not looked up" —
			// which is true and beside the point. This lookup exists to establish that the
			// ad set NAME IS ABSENT under a campaign a PRIOR attempt created, and a lookup
			// that never left the process establishes that no better than a timeout does.
			// Report it as failed and the next dispatch POSTs the same deterministic name
			// under the same campaign: a duplicate ad set, spending real budget.
			//
			// These two DO retain the partial: the ad set's absence is genuinely open, so a
			// released claim lets the next dispatch POST the same deterministic ad-set name
			// under the same campaign. They say "reused" rather than "created" for the same
			// reason as the conflict arm — this branch only runs when the campaign was found
			// by name.
			if ctx.Err() != nil {
				return partialResult(), fmt.Errorf("meta ad set lookup UNCONFIRMED (reused campaign %s, PAUSED; caller context done, so ad set %q cannot be confirmed absent; verify in Meta Ads Manager before retrying): %w", campaignID, adSetName, errors.Join(errLookupAmbiguous, adSetLookupErr))
			}
			return partialResult(), fmt.Errorf("meta ad set lookup UNCONFIRMED (reused campaign %s, PAUSED; cannot confirm ad set %q is absent; verify in Meta Ads Manager before retrying): %w", campaignID, adSetName, errors.Join(errLookupAmbiguous, adSetLookupErr))
		}
	}
	// Meta allows one ad per dynamic creative ad set, and only in an ad set made as one. A reused ad set
	// is not known to be either, so it is a conflict (nothing was created by this call).
	if in.DynamicCreative != nil && existingAdSetID != "" {
		return nil, fmt.Errorf("meta dynamic creative: ad set %s of reused campaign %s already exists, and its ad cannot be added to it; finish it in Meta Ads Manager: %w", existingAdSetID, campaignID, errLookupConflict)
	}
	adSetCreated := false
	if existingAdSetID != "" {
		adSetID = existingAdSetID
		steps = append(steps, fmt.Sprintf("Ad set already exists by name: %s (not re-created)", adSetID))
		steps = append(steps, fmt.Sprintf("Warning: bid NOT applied to reused ad set %s; its existing bidding is unchanged — verify its bid strategy in Meta Ads Manager", adSetID))
		if in.AttributionSetting != nil {
			steps = append(steps, fmt.Sprintf("Warning: attribution setting NOT applied to reused ad set %s; its existing attribution window is unchanged — verify it in Meta Ads Manager", adSetID))
		}
	} else {
		adSetCreated, createdGoal = true, goal
		// The campaign already exists (PAUSED), so a failure returns the partial result carrying its id;
		// auto-deleting it would race a retry that reuses it.
		id, err := c.createAdSet(ctx, accountID, adSetBody, "meta ad set", fmt.Sprintf("campaign %s created, PAUSED", campaignID), adSetName)
		if err != nil {
			return partialResult(), err
		}
		adSetID = id
		budgetLabel := "daily"
		if in.LifetimeBudget {
			budgetLabel = "lifetime"
		}
		budgetLabel += " budget"
		if in.CampaignBudget {
			budgetLabel += " on the campaign"
		}
		// Currency-neutral: Meta interprets the budget in the ad account's currency,
		// which may not be USD, so don't prefix with '$'.
		steps = append(steps, fmt.Sprintf("Ad set created: %s (%.2f %s, geo: %s)", adSetID, in.Budget, budgetLabel, geoSummary(only.geoCountries, only.audience)))
		var stateSteps []string
		advantageState, stateSteps = c.advantageStateStep(ctx, in, campaignID)
		steps = append(steps, stateSteps...)
	}

	// Step 4: creative + ad per variant (per-variant failures are non-fatal).
	//
	// The upload cache is per-CAMPAIGN and created here, not on the Client: it must not
	// outlive the campaign it was built for (see uploadCache's godoc).
	uploads := newUploadCache()
	// A boost (#1136) is ONE ad promoting an existing post, in place of everything below.
	if boost {
		ad, berr := c.ensureBoostAd(ctx, in, campaignID, adSetID, existingAdSetID != "", &steps)
		if errors.Is(berr, errLookupConflict) {
			return nil, berr // nothing was created by this call, as for the ad set conflict above
		}
		if berr != nil {
			return partialResult(), berr
		}
		if ad != nil {
			adCount, ads = 1, append(ads, *ad)
		}
		r := partialResult()
		r.BidApplied, r.BoostedPostID, r.BoostedInstagramMediaID = adSetCreated, in.BoostPost, in.BoostInstagramMedia
		return r, nil
	}
	// A dynamic creative (#1154) is ONE ad too.
	if in.DynamicCreative != nil {
		ad, derr := c.createDynamicAd(ctx, in, adSetID, uploads)
		switch {
		case derr != nil && ctx.Err() != nil:
			orphan := ""
			if ad.CreativeID != "" {
				orphan = "; orphaned creative: " + ad.CreativeID
			}
			return partialResult(), fmt.Errorf("meta campaign aborted while creating the dynamic creative ad (campaign %s created, PAUSED%s): %w", campaignID, orphan, ctx.Err())
		case derr != nil:
			steps = append(steps, dynamicFailureSteps(derr, ad, in.DynamicCreative.Images)...)
		default:
			adCount, ads = 1, append(ads, ad)
			steps = append(steps, fmt.Sprintf("Dynamic creative ad created: %s (creative: %s, %d images) → %s", ad.AdID, ad.CreativeID, len(in.DynamicCreative.Images), displayMetaUTMURL(in, 0)))
		}
		r := partialResult()
		r.BidApplied, r.CustomConversionID = adSetCreated, in.CustomConversionID
		r.ConversionEvent, _ = promotedObject["custom_event_type"].(string)
		return r, nil
	}
	// A carousel (#550 gap 10) is ONE ad whose cards are the variants, in place of the loop below.
	if carousel {
		ad, cerr := c.createCarouselAd(ctx, in, adSetID, uploads, &steps, videoIDs)
		var cut *videosCutShortError
		switch {
		case errors.As(cerr, &cut):
			// As for the videos of single ads below: the caller is gone, so the claim is retained.
			return partialResult(), fmt.Errorf("meta campaign aborted while preparing videos (campaign %s created, PAUSED): %w", campaignID, cut.err)
		case cerr != nil && ctx.Err() != nil:
			if ad.creativeID != "" {
				return partialResult(), fmt.Errorf("meta campaign aborted while creating the carousel ad (campaign %s created, PAUSED; orphaned creative: %s): %w", campaignID, ad.creativeID, ctx.Err())
			}
			return partialResult(), fmt.Errorf("meta campaign aborted while creating the carousel ad (campaign %s created, PAUSED): %w", campaignID, ctx.Err())
		case cerr != nil:
			steps = append(steps, carouselFailureStep(cerr, ad, in.Variants))
			// The manual-create instruction only when no ad can exist: after an ambiguous creative
			// or ad error Meta may have accepted it, and carouselFailureStep says to verify first
			// (PR #653 review). A card upload or video failure sent no creative or ad request at all.
			var upErr *uploadStageError
			if errors.As(cerr, &upErr) || !adOutcomeUnclear(cerr) {
				steps = append(steps, "No ads could be created — create them manually in Meta Ads Manager")
			}
		default:
			adCount = 1
			ads = append(ads, AdResult{Variant: 1, AdID: ad.adID, CreativeID: ad.creativeID, CardImageHashes: ad.hashes, CardVideoIDs: ad.videoIDs})
			steps = append(steps, fmt.Sprintf("Carousel ad created: %s (creative: %s, %d cards) → %s", ad.adID, ad.creativeID, len(in.Variants), displayMetaUTMURL(in, 0)))
		}
		r := partialResult()
		r.BidApplied = adSetCreated
		if ev, _ := promotedObject["custom_event_type"].(string); adSetCreated {
			r.ConversionEvent = ev
			r.CustomConversionID = in.CustomConversionID
			r.LeadFormID = in.LeadFormID
		}
		return r, nil
	}
	// Videos (#550 gap 9) are uploaded and awaited once, before the first creative: each distinct
	// video uploads once and every video shares one bounded readiness wait. The ad set already
	// exists, so a cancelled caller returns the partial (the claim is retained, nothing re-uploads).
	videos, perr := c.prepareVideos(ctx, validVariants, uploads, &steps, videoIDs)
	if perr != nil {
		return partialResult(), fmt.Errorf("meta campaign aborted while preparing videos (campaign %s created, PAUSED): %w", campaignID, perr)
	}
	adMayExist := false // an ad or creative request had an unclear outcome
	for i, variant := range validVariants {
		utmURL := buildUTMURL(in, i)

		video := videos[i]
		if video.err != nil {
			steps = append(steps, videoFailureStep(i, video.err))
			continue
		}

		adID, creativeID, imageHash, verr := c.createVariantAd(ctx, in, variant, adSetID, utmURL, i, uploads, video)
		if verr != nil {
			// A cancelled or deadlined CALLER context is fatal: continuing would let
			// us report a "successful" campaign after the caller's context died. Key
			// the decision off the caller ctx directly (ctx.Err()), NOT errors.Is on
			// the returned error: the client's own http.Client.Timeout also surfaces
			// as a DeadlineExceeded-wrapped url error, but with a still-live caller
			// ctx that per-creative timeout is an ordinary API failure and must stay
			// non-fatal (skip + continue), like any other per-creative error.
			if ctx.Err() != nil {
				// If the creative was created before the ad call was cut short, surface
				// its id in the fatal error too — otherwise this known orphaned creative
				// is lost (the non-fatal path below already reports it).
				if creativeID != "" {
					return partialResult(), fmt.Errorf("meta campaign aborted while creating ad %d (campaign %s created, PAUSED; orphaned creative: %s): %w", i+1, campaignID, creativeID, ctx.Err())
				}
				return partialResult(), fmt.Errorf("meta campaign aborted while creating ad %d (campaign %s created, PAUSED): %w", i+1, campaignID, ctx.Err())
			}
			steps = append(steps, variantFailureStep(i, variant, video, creativeID, verr))
			// A failed image upload sent no creative or ad request, whatever its own outcome.
			var upErr *uploadStageError
			if !errors.As(verr, &upErr) && adOutcomeUnclear(verr) {
				adMayExist = true
			}
			continue
		}
		adCount++
		ads = append(ads, AdResult{Variant: i + 1, AdID: adID, CreativeID: creativeID, ImageHash: imageHash, VideoID: video.videoID, StoryImageHash: uploads.storyHash(variant)})
		// Show the SANITIZED display URL in the human-readable step (Steps may be
		// persisted/logged), not the full utmURL — which preserves the caller's
		// original query/fragment and could leak a secret like ?token=... The real
		// ad still uses the full utmURL as its click destination (createVariantAd).
		steps = append(steps, fmt.Sprintf("Ad %d created: %s (creative: %s) → %s", i+1, adID, creativeID, displayDestination(in, i, video)))
	}

	if adCount == 0 && len(in.Variants) > 0 {
		// Creating them by hand could duplicate an ad that does exist.
		if adMayExist {
			steps = append(steps, noAdConfirmedStep)
		} else {
			steps = append(steps, "No ads could be created — create them manually in Meta Ads Manager")
		}
	}

	// Success: partialResult() now carries the fully-created campaign, ad set, and
	// ad count (same fields as a bespoke literal); reuse it so success and partial
	// failure return an identically-shaped result.
	r := partialResult()
	r.BidApplied = adSetCreated
	if ev, _ := promotedObject["custom_event_type"].(string); adSetCreated {
		r.ConversionEvent = ev
		r.CustomConversionID = in.CustomConversionID
		r.LeadFormID = in.LeadFormID
		r.CallPhoneNumber = in.CallPhoneNumber
		r.MessageApp = in.MessageApp
	}
	return r, nil
}

// objectStorySpec builds a creative's object_story_spec for a single-image (or,
// with neither image field set, link-only) website-click ad.
//
// It is the ONE place the two image paths converge, and they are exclusive here for
// the same reason validateVariantImage refuses both up front: Meta documents
// link_data.picture as "Specify this field or image_hash but not both."
//
//   - variant.ImageURL set  → link_data.picture, the DOCUMENTED by-URL field. Meta
//     fetches the URL server-side and saves it into the account's image library, so
//     this service never dereferences it and the creative stays a single JSON create.
//   - imageHash non-empty   → link_data.image_hash, the account-scoped hash returned
//     by the /adimages upload the caller already performed.
//   - neither               → the pre-image link-only creative.
//
// Other creative formats (#550) are siblings, not branches of this builder: a video
// variant's video_data comes from videoStorySpec, which createVariantAd selects once
// prepareVideos has produced a ready video id; a carousel is its own creative and ad
// flow (createCarouselAd in carousel.go).
func objectStorySpec(pageID, utmURL string, variant AdVariant, imageHash, callToAction string) map[string]any {
	if callToAction == "" {
		callToAction = DefaultCallToAction
	}
	linkData := map[string]any{
		"link":    utmURL,
		"message": variant.PrimaryText,
		"name":    variant.Headline,
		"call_to_action": map[string]any{
			"type":  callToAction,
			"value": map[string]any{"link": utmURL},
		},
	}
	if variant.Description != "" {
		linkData["description"] = variant.Description
	}
	// Exclusive by construction: `picture` wins the branch only when no hash was
	// uploaded, and validateVariantImage has already refused any variant that could
	// reach here with both. Two guards, deliberately: the validator gives the caller a
	// clear pre-spend error, this branch makes the wire body incapable of carrying both
	// even if a future path skipped the validator.
	if img := strings.TrimSpace(variant.ImageURL); img != "" && imageHash == "" {
		// The URL was already validated up front (validateVariantImage), so a rejection
		// here is an upstream/API failure, not a caller error. No upload call is made:
		// `picture` carries the URL on the creative create itself.
		linkData["picture"] = img
	} else if imageHash != "" {
		linkData["image_hash"] = imageHash
	}
	return map[string]any{
		"page_id":   pageID,
		"link_data": linkData,
	}
}

// adImageUploadResponse mirrors the /act_{id}/adimages response: the uploaded
// image(s), each carrying the account-scoped hash a creative references.
//
// ON THE KEY: the reference documents the shape as
// `Map { string: Map { string: Struct { hash, url, ... } } }` but does not say what
// the outer string IS. The official PHP SDK does: it reads
// `images[basename($filename)]`, so Meta keys the map by the BASENAME of the
// filename the upload sent. That contract lives in SDK source rather than in the
// reference, so uploadImage deliberately does NOT derive it — it reads the single
// entry BY VALUE and stays correct whatever Meta names the key.
//
// Reading by value is sound only while there is exactly ONE entry, which one upload
// per call guarantees. uploadImage ENFORCES that count rather than assuming it: see
// the len(out.Images) != 1 guard, which exists because iterating and taking the first
// non-empty hash returned an arbitrary image under Go's randomized map iteration.
type adImageUploadResponse struct {
	Images map[string]struct {
		Hash string `json:"hash"`
		URL  string `json:"url"`
	} `json:"images"`
}

// throttleWait decides how long a throttled /adimages attempt should wait before the
// next one, applying the SAME Retry-After policy do() applies — including its abort —
// and the SAME capped exponential fallback, via the shared backoffDelay helper.
//
// `attempt` is the 0-based number of the attempt that was just throttled. It is what the
// exponential shift is computed on, so it must be threaded from the caller's loop.
//
// It returns (wait, nil) to retry after `wait`, or (0, abortErr) when the server's
// declared reset exceeds maxRetryWait. Clamping an oversized reset would retry while Meta
// is still throttling, burning attempts and stalling this synchronous flow, so an
// over-cap reset ABORTS carrying the Graph diagnostics — exactly do()'s behaviour, and
// the twitter/reddit clients'.
func (c *Client) throttleWait(ctx context.Context, resp *http.Response, apiErr *APIError, status int, path string, attempt int) (time.Duration, error) {
	_ = ctx
	retryAfter := c.parseRetryAfter(resp)
	if retryAfter > 0 {
		if retryAfter > maxRetryWait {
			// Report the RAW header: parseRetryAfter clamps an oversized reset to a
			// sentinel used only to trip this comparison, so the raw value is what needs
			// debugging against upstream.
			rawRetryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
			// Every structured field apiErr carries — the same set copyEnvelope copies — so
			// the abort classifies exactly as the throttled response it reports would have.
			abortErr := &APIError{
				StatusCode: status, Method: http.MethodPost, Path: path,
				Type: apiErr.Type, Code: apiErr.Code, FBTraceID: apiErr.FBTraceID,
				ErrorSubcode: apiErr.ErrorSubcode, blameFields: apiErr.blameFields,
				Message: fmt.Sprintf("rate-limit reset (Retry-After: %q) exceeds max wait %s; aborting", rawRetryAfter, maxRetryWait),
			}
			if apiErr.Message != "" {
				abortErr.Message = fmt.Sprintf("%s (Graph: %s)", abortErr.Message, apiErr.Message)
			}
			return 0, abortErr
		}
		return retryAfter, nil
	}
	// No server-declared reset: the same capped exponential backoff do() uses —
	// literally, via the shared backoffDelay helper, so the two paths cannot diverge.
	// The attempt number IS threaded in (it is what the shift is on): without it every
	// retry waited retryBaseDelay, so /adimages retried at 1s/1s/1s instead of 1s/2s/4s
	// and exhausted its budget in ~3s rather than ~7s, degrading the campaign on a
	// throttle do() would have ridden out.
	return c.backoffDelay(attempt), nil
}

// uploadCache memoizes /adimages uploads for the duration of ONE CreateCampaign call, so
// that N variants naming the SAME asset cost one upload instead of N.
//
// WHY THIS EXISTS. resolveVariantAssets already dedupes the DB read and the buffer: five
// variants naming one 30 MiB asset hold one buffer, and their ImageBytes slices alias it.
// The UPLOAD was not deduped, so those five variants still pushed 150 MiB across five
// round trips inside CreateCampaign's single deadline — the cost the dedupe was meant to
// remove, just moved downstream. Uploading identical bytes repeatedly also has no upstream
// effect worth paying for: Meta content-addresses ad images, so uploads 2..N re-derive a
// hash the first already returned.
//
// OPTIONS CONSIDERED (recorded because this is a design choice, not a bug fix):
//
//  1. Do nothing. Correct today, and the sequential loop means the peak RESIDENT memory is
//     one buffer, not N — the "N copies" framing was about wire cost, not heap. Rejected
//     because the wire cost is real and lands inside one deadline: the fifth 30 MiB upload
//     is what times the campaign out, and it buys nothing.
//  2. Cache on the CLIENT (c.uploadedHashes), living as long as the Client. Rejected: a
//     Client can outlive one dispatch, so a hash could be reused after the image was
//     deleted from the ad account, attaching a dangling image_hash to a paid creative.
//     The cache must not outlive the campaign it was built for.
//  3. Pre-upload every distinct asset before the variant loop. Rejected: it moves failures
//     earlier but uploads images for variants that may never be reached (an earlier
//     variant can abort the loop), doing MORE work in the failure case.
//  4. CHOSEN — a per-CreateCampaign cache, keyed by content, storing ONLY unambiguous
//     successes. Deduplicates exactly the repeat-asset case, cannot outlive the campaign,
//     and uploads nothing speculatively.
//
// KEYED BY CONTENT, not by asset id or slice identity. The client never sees the asset id
// (AdVariant.ImageAssetID is a config field the dispatcher resolves and the client does not
// read), and aliasing is an implementation detail of the dispatcher that a direct client
// caller need not reproduce. A SHA-256 of the bytes matches exactly when the upload would
// be a no-op upstream, which is the precise condition for reuse. The digest is of the
// caller's own image and is never logged, never sent, and never placed in an error.
//
// WHAT IS CACHED, AND WHAT IS DELIBERATELY NOT. Only an unambiguously successful upload —
// one that returned a non-empty hash — is stored. Every failure mode is left uncached, so
// the next variant naming the same asset retries from scratch:
//
//   - SUCCESS (hash returned) → cached; later variants reuse the hash with no request.
//   - DEFINITE FAILURE (4xx *APIError, pre-send dial error) → NOT cached. Caching it would
//     turn one rejected transfer into a campaign-wide failure, failing variants that might
//     have succeeded on a retry.
//   - AMBIGUOUS FAILURE (*transportError: timeout, 5xx, unreadable/hashless 2xx) → NOT
//     cached, and this is the load-bearing case. The upload MAY have landed upstream, but
//     we cannot name the hash, so there is nothing sound to reuse: caching the error would
//     propagate a failure that may not exist, and there is no hash to cache instead.
//     Retrying is safe precisely because the endpoint is content-addressed — a duplicate
//     upload creates nothing — so the retry either learns the hash or fails again.
//
// Failures are therefore never memoized in any form. The cache only ever makes a variant
// do LESS work when an earlier variant provably succeeded; it can never make a variant
// fail because a different variant failed.
//
// No mutex: a cache instance is created per CreateCampaign, whose variant loop is strictly
// sequential. prepareVideos hands it to one goroutine for the video thumbnails and waits for that
// goroutine before it returns, so no two goroutines use it at once.
type uploadCache struct {
	byContent map[[sha256.Size]byte]string
}

func newUploadCache() *uploadCache {
	return &uploadCache{byContent: make(map[[sha256.Size]byte]string)}
}

// upload returns the image_hash for these bytes, uploading them only if this call has not
// already uploaded identical bytes successfully. A nil receiver performs a plain upload
// with no caching, so a caller that has no cache is never a nil-panic.
func (u *uploadCache) upload(ctx context.Context, c *Client, image []byte, contentType string) (string, error) {
	if u == nil {
		return c.uploadImage(ctx, image, contentType)
	}
	key := sha256.Sum256(image)
	if h, ok := u.byContent[key]; ok {
		return h, nil
	}
	h, err := c.uploadImage(ctx, image, contentType)
	if err != nil {
		// Nothing is recorded on ANY error arm — see the type's godoc. An ambiguous
		// failure in particular may have landed upstream, but without a hash there is
		// nothing sound to reuse, and memoizing the error would spread one bad transfer
		// across every variant naming this asset.
		return "", err
	}
	// uploadImage never returns a nil error with an empty hash (a hashless 2xx is a
	// transportError), so reaching here means the upload unambiguously succeeded.
	u.byContent[key] = h
	return h, nil
}

// uploadImage uploads one image's BYTES to the ad account and returns its
// account-scoped image_hash for createVariantAd to attach to a creative.
//
// ON THE TRANSPORT, since this edge has a history in this file and the earlier note
// here was itself imprecise enough to draw two review findings:
//
// The reference for POST /act_<id>/adimages documents exactly TWO create parameters —
// `bytes` ("Image file", typed "Base64 UTF-8 string") and `copy_from`. It documents NO
// multipart file field, and describes no multipart upload at all. So the naive reading
// of that parameter list — "the part must therefore be named `bytes`" — is NOT
// supported by anything Meta publishes; the docs are SILENT on this mechanism rather
// than prescriptive about it.
//
// What settles the shape is the two OFFICIAL SDKs, which disagree with each other and
// are both in production: the Python SDK's FacebookRequest.add_file builds
// `file_key = 'source' + str(self._file_counter)` and uploads under `source0`, while
// the PHP SDK's AdImage.php sets AdImageFields::FILENAME and uploads under `filename`.
// Two vendor SDKs, two different part names, same endpoint — the upload handler is
// LENIENT about the part's field name and treats any file part as the image. No
// particular name is the contract, so the name below is not load-bearing and is not
// evidence of a defect either way. What IS load-bearing is that the part carries a
// FILENAME, since that is what makes Graph treat it as a file upload rather than a
// scalar field — and, per adImageUploadResponse, it is the basename Meta echoes back
// as the response key.
//
// Whether the filename needs a real EXTENSION is undocumented in both directions; no
// authoritative source was found either way, and Meta sniffs content for format. It is
// therefore not asserted here or in the tests.
//
// An earlier revision of the image feature called this edge with a `url` field, which
// is NOT an accepted input (url appears only on the RETURNED image object), so that
// call would have been rejected live after the campaign and ad set already existed;
// PR #144 correctly removed it and switched the by-URL case to link_data.picture. That
// verdict is about the `url` PARAMETER, not about this edge: uploading the bytes is
// the only way to attach an image we hold as stored bytes rather than as a URL. Both
// paths now coexist — see objectStorySpec.
//
// Meta CONTENT-ADDRESSES ad images — identical bytes always yield the same hash and
// a repeat upload is a no-op returning that hash — so this is idempotent and needs
// none of do()'s create-AMBIGUITY machinery: a duplicate upload creates nothing.
//
// That same idempotency is why it DOES retry a throttle, unlike doCreate. The rule
// governing retry eligibility here is idempotency, not the HTTP method: doCreate sets
// retryThrottle=false because Meta exposes no create idempotency key, so repeating a
// shed create can duplicate a paid object. Repeating this upload cannot — it re-derives
// the same hash. And declining to retry is not the safe default at this point in the
// flow: the campaign and ad set already exist, so a transient 429 drops the variant and
// leaves a created_degraded campaign that no re-dispatch repairs. Only the throttle arm
// retries (bounded by retryMax, honouring Retry-After with do()'s over-cap abort); every
// other outcome is final on the first attempt.
//
// Outcomes are classified with the SAME error types do() uses, so callers and tests see
// one vocabulary:
//   - pre-send dial failure → plain error (nothing was uploaded);
//   - non-2xx WITH a parseable Graph envelope → *APIError carrying it;
//   - non-2xx WITHOUT one → *APIError carrying the status and EnvelopeUnreadable, and
//     NEVER a body snippet. This is where the vocabulary deliberately DIVERGES from
//     do(): do() surfaces a redacted snippet, but this request's first multipart part
//     is the caller's image, so a reflecting proxy would put creative bytes inside the
//     snippet and redactSecrets cannot recognise them. The body is withheld instead —
//     see the branch below and TestUploadImageErrorNeverCarriesTheRequestBody;
//   - a 2xx we cannot read/parse, or that names no hash → *transportError (ambiguous).
//
// The bytes go as a multipart FILE part rather than base64 in JSON, to avoid a ~33%
// size inflation on an image that may be several megabytes; contentType, when known,
// labels the part. The bytes themselves are NEVER logged or echoed into an error —
// no length, no checksum, no snippet — so an error from here is safe for a persisted
// Step in the same way scrubURLFromErr makes the by-URL path safe.
func (c *Client) uploadImage(ctx context.Context, image []byte, contentType string) (string, error) {
	if c.creds.AccessToken == "" {
		return "", fmt.Errorf("meta access token is not configured")
	}
	if len(image) == 0 {
		return "", fmt.Errorf("meta image upload called with no bytes")
	}

	// The multipart body is FRAMED AROUND the image, never copied around it.
	//
	// The obvious construction writes the image into a bytes.Buffer with multipart.Writer
	// and posts the result. That doubles every image in memory — the caller's slice plus
	// the encoded copy — and holds the copy for the whole retry sequence. On this path
	// that is not a rounding error: the dispatcher already reserves the source slices
	// against a process-wide budget (dispatch.AssetReserver), and the encoded copy sits
	// OUTSIDE it, so five concurrent dispatches added ~150 MiB the aggregate bound did
	// not know about.
	//
	// Multipart framing for a single part is a fixed PREFIX (boundary + headers) and a
	// fixed SUFFIX (closing boundary), both a few hundred bytes and both independent of
	// the payload. So they are generated once, with the image absent, and the request
	// body becomes prefix + image + suffix — the image referenced in place.
	prefix, suffix, contentTypeHeader, ferr := multipartFraming(contentType)
	if ferr != nil {
		return "", ferr
	}

	path := "/" + c.account.AccountID + "/adimages"

	for attempt := 0; ; attempt++ {
		hash, retryIn, rerr := c.uploadImageAttempt(ctx, path, prefix, image, suffix, contentTypeHeader, attempt)
		if retryIn < 0 || attempt >= c.imageUploadRetries {
			return hash, rerr
		}
		if serr := c.sleepFn(ctx, retryIn); serr != nil {
			// The caller's context died while waiting out a throttle we had ALREADY been
			// shed by. Returning the bare ctx.Err() would lose the outcome's shape: it is
			// neither *transportError nor *APIError, so createOutcomeAmbiguous (and
			// IsOutcomeUnconfirmed) would read it as a clean, definite failure.
			//
			// It is not one. A throttle on a MUTATING call is ambiguous by design — Meta
			// may have accepted the upload and shed the response — and that is exactly why
			// createOutcomeAmbiguous treats a 429 as ambiguous rather than as a semantic
			// rejection. Cancelling the wait does not resolve the ambiguity; it only stops
			// us from learning the answer. Wrapping as *transportError preserves the
			// ambiguity while keeping the cancellation as the cause, so the variant is
			// reported as UNCONFIRMED rather than as definitely-failed.
			//
			// Reachable whenever the retry wait outlives the caller's remaining deadline.
			return "", &transportError{Method: http.MethodPost, Path: path,
				Err: fmt.Errorf("throttled upload retry interrupted: %w", serr)}
		}
	}
}

// multipartFraming builds the fixed bytes that surround the image in a single-part
// multipart/form-data body, WITHOUT the image itself.
//
// It returns the prefix (boundary line + part headers), the suffix (closing boundary) and the
// Content-Type header carrying the boundary. Both byte slices are a few hundred bytes and neither
// depends on the payload, which is the property that lets the image be referenced in place rather
// than copied: the request body is prefix + image + suffix.
//
// The framing is generated by mime/multipart itself, with an EMPTY part body, rather than
// hand-assembled. That matters — CRLF placement, the exact header ordering and the closing
// boundary are the encoder's business, and a hand-rolled version would be a second implementation
// of a format this package already depends on being exact. Writing zero bytes to the part yields
// precisely the bytes that would have surrounded a real payload, which is asserted directly by
// TestMultipartFramingMatchesBufferedEncoding.
//
// The part's field name is NOT the contract — Meta's own SDKs send different ones (`source0` in
// Python, `filename` in PHP) against this same endpoint, so the handler accepts any file part.
// Any stable name works; this one is left as-is. The FILENAME is what matters: it makes Graph
// treat the part as a file upload rather than a scalar field, and Meta echoes its basename back
// as the response key. uploadImage reads the single entry by value rather than by that key.
func multipartFraming(contentType string) (prefix, suffix []byte, headerValue string, err error) {
	return multipartFramingNamed(contentType, "creative")
}

// multipartFramingNamed is multipartFraming with the part's filename chosen by the caller: the
// video upload (#550) names its part "creative.mp4", so the file's type is evident from its name
// as well as from its Content-Type.
func multipartFramingNamed(contentType, filename string) (prefix, suffix []byte, headerValue string, err error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	partHeader := textproto.MIMEHeader{}
	partHeader.Set("Content-Disposition", `form-data; name="source"; filename="`+filename+`"`)
	if strings.TrimSpace(contentType) != "" {
		partHeader.Set("Content-Type", contentType)
	}
	if _, perr := mw.CreatePart(partHeader); perr != nil {
		return nil, nil, "", fmt.Errorf("build image upload body: %w", perr)
	}
	// Everything written so far precedes the payload. Copied out because Close appends to the
	// same buffer and would otherwise alias this slice.
	prefix = append([]byte(nil), buf.Bytes()...)

	if cerr := mw.Close(); cerr != nil {
		return nil, nil, "", fmt.Errorf("build image upload body: %w", cerr)
	}
	suffix = append([]byte(nil), buf.Bytes()[len(prefix):]...)

	return prefix, suffix, mw.FormDataContentType(), nil
}

// uploadImageAttempt performs ONE /adimages send and classifies the outcome exactly as
// uploadImage's contract describes. It returns a non-negative retryIn ONLY when the
// caller should sleep that long and try again; a negative retryIn means "this outcome is
// final, return it".
//
// WHY THIS UPLOAD IS RETRIED WHEN A CREATE IS NOT. doCreate passes retryThrottle=false
// because Meta exposes no create idempotency key, so repeating a shed create can
// duplicate a PAID object. That reasoning is about IDEMPOTENCY, not about the HTTP
// method: the rule is that a request may be retried when repeating it cannot create a
// second thing. This upload satisfies that independently — Meta content-addresses ad
// images, so posting identical bytes twice yields the same hash and creates nothing the
// first post did not. A 429 here is therefore safe to retry, and NOT retrying it is the
// costly choice: the campaign and ad set already exist by this point, so a transient
// throttle silently drops the variant and leaves a created_degraded campaign that no
// re-dispatch will repair.
//
// Only the THROTTLE arm retries. Every other classification is final and identical to
// the single-attempt behaviour, so this adds a retry and changes no verdict.
func (c *Client) uploadImageAttempt(ctx context.Context, path string, prefix, image, suffix []byte, contentTypeHeader string, attempt int) (string, time.Duration, error) {
	const final = time.Duration(-1)

	// A FRESH reader per attempt, over the SAME three slices. This is what preserves
	// replay: an io.Reader is consumed by the send, so reusing one would post an empty
	// body on a retry — a request Meta rejects for a reason unrelated to the throttle that
	// caused the retry. Rebuilding it costs three small headers and copies no payload,
	// because bytes.NewReader is a VIEW over the slice rather than a copy of it.
	//
	// The body is byte-for-byte what a buffered multipart.Writer would have produced; that
	// equivalence is asserted by TestMultipartFramingMatchesBufferedEncoding rather than
	// assumed.
	body := io.MultiReader(bytes.NewReader(prefix), bytes.NewReader(image), bytes.NewReader(suffix))

	req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, body)
	if rerr != nil {
		return "", final, fmt.Errorf("build request: %w", rerr)
	}
	// ContentLength must be set explicitly: net/http can infer it from a *bytes.Reader but
	// not from an io.MultiReader, and without it the request goes out CHUNKED. Meta's
	// /adimages endpoint is not documented to accept a chunked upload, and a wrong or
	// absent length is exactly the class of silent-truncation bug this change must not
	// introduce.
	req.ContentLength = int64(len(prefix)) + int64(len(image)) + int64(len(suffix))
	req.Header.Set("Authorization", "Bearer "+c.creds.AccessToken)
	req.Header.Set("Content-Type", contentTypeHeader)

	resp, derr := c.httpClient.Do(req)
	if derr != nil {
		// Same split as do(): a failure BEFORE the request left the client means nothing
		// was uploaded (plain error); a mid-flight failure is ambiguous (transportError).
		// The upload being idempotent makes ambiguity harmless, but the caller fails the
		// variant either way.
		if isPreSendDialError(derr) {
			return "", final, fmt.Errorf("meta API %s %s: %w", http.MethodPost, path, derr)
		}
		return "", final, &transportError{Method: http.MethodPost, Path: path, Err: derr}
	}
	// One byte past the cap so truncation is detectable, exactly as do() reads — and drained
	// bounded before closing, so an over-cap or throttled upload response does not cost a new
	// TCP/TLS connection on the retry.
	status := resp.StatusCode
	raw, readErr := readCappedBody(resp.Body)

	if status < 200 || status >= 300 {
		apiErr := &APIError{StatusCode: status, Method: http.MethodPost, Path: path}
		var env graphErrorEnvelope
		switch {
		// The envelope is parsed WITHOUT gating on readErr, exactly as do() does. A
		// truncated read does not imply an unusable envelope: the common shape is a
		// COMPLETE JSON body followed by a connection closed early on a mismatched
		// Content-Length, so `raw` often parses. Gating this arm on readErr == nil sent
		// such a response to the default arm as FINAL — and because Meta reports rate
		// limiting as an HTTP 400 carrying a Graph rate-limit code far more often than as
		// a 429, that discarded the throttle shape this path most needs to see, leaving a
		// created_degraded campaign no re-dispatch repairs. The status-only 429 arm below
		// cannot cover it: a code-4 throttle arrives as a 400.
		case json.Unmarshal(raw, &env) == nil && env.Error != nil:
			// Through copyEnvelope like every do() path, so ErrorSubcode and the blamed
			// fields survive the upload path too. Only a body identityjson accepts may read as a
			// definite refusal (ClassifyAdSetWrite); the rest describes the failure as before.
			env.Error.trusted = identityjson.Check(raw) == nil
			apiErr.copyEnvelope(env.Error)
			apiErr.Message = env.Error.Message
			// What parsed is trusted to DESCRIBE the failure, but the body was still short:
			// flag it so a caller does not read this as a complete rejection, and keep the
			// read diagnostic where it cannot overwrite Meta's own message.
			if readErr != nil {
				apiErr.EnvelopeUnreadable = true
			}
			// Throttle detection uses the SAME two signals do() uses, and for the same
			// reason: Meta reports rate limiting as an HTTP 400 carrying a Graph
			// rate-limit code far more often than as a 429, so a status-only test would
			// miss the common shape and drop the variant on a limit that was about to
			// clear.
			if status == http.StatusTooManyRequests || graphRateLimitCodes[env.Error.Code] {
				wait, abort := c.throttleWait(ctx, resp, apiErr, status, path, attempt)
				if abort != nil {
					return "", final, abort
				}
				return "", wait, apiErr
			}
		case status == http.StatusTooManyRequests:
			// A 429 is a throttle on the STATUS ALONE, so this arm is deliberately NOT
			// gated on readErr == nil. A 429 whose body is truncated or unreadable (a
			// mismatched Content-Length makes io.ReadAll return "unexpected EOF") would
			// otherwise fall through to the default arm and be returned as FINAL — turning
			// a retryable throttle into a terminal created_degraded campaign on nothing
			// more than a body we never needed. do() classifies the same way for the same
			// reason: it computes isThrottle from the status before consuming readErr, and
			// deliberately does not short-circuit a throttle it is about to retry.
			//
			// Ordering matters: the Graph-envelope arm above still runs FIRST, so a
			// readable 429 keeps its Type/Code/FBTraceID. Only a 429 we could not parse
			// reaches here, and it is marked unreadable rather than trusted.
			apiErr.EnvelopeUnreadable = true
			if readErr != nil {
				apiErr.Message = fmt.Sprintf("read response body: %v", readErr)
			}
			wait, abort := c.throttleWait(ctx, resp, apiErr, status, path, attempt)
			if abort != nil {
				return "", final, abort
			}
			return "", wait, apiErr
		case readErr == nil:
			// The raw body is deliberately WITHHELD on this path, unlike do()'s matching
			// branch which surfaces a redacted snippet.
			//
			// This request is MULTIPART and its first part is the caller's image. A proxy or
			// gateway that reflects the request — the very case do()'s comment contemplates —
			// puts those bytes inside the first 300 characters, well before any Graph JSON
			// would appear. redactSecrets removes the Bearer token and known credentials; it
			// has no way to recognise image bytes, so it would pass them straight through.
			// This APIError is copied into CampaignResult.Steps and persisted, so the snippet
			// would carry binary creative content into stored operator-facing output.
			//
			// Only the Graph envelope above is trusted to describe an upload failure. When
			// Meta did not send one, the status line plus the flag below is what the operator
			// gets: strictly less detail, and none of it derived from a body that may be the
			// request echoed back.
			apiErr.EnvelopeUnreadable = true
		default:
			// Body unread: a missing Code means "we never read it", not "Meta sent none" —
			// mark it so callers do not read a bare status as a clean rejection.
			apiErr.EnvelopeUnreadable = true
			apiErr.Message = fmt.Sprintf("read response body: %v", readErr)
		}
		return "", final, apiErr
	}
	if readErr != nil {
		return "", final, &transportError{Method: http.MethodPost, Path: path, Err: fmt.Errorf("read response body: %w", readErr)}
	}
	if int64(len(raw)) > maxResponseBody {
		return "", final, &transportError{Method: http.MethodPost, Path: path, Err: fmt.Errorf("response exceeds %d bytes", maxResponseBody)}
	}

	// Duplicate or case-folded keys decode last-wins, so an untrusted body could name another
	// image's hash. It confirms nothing, as in uploadVideo.
	if cerr := identityjson.Check(raw); cerr != nil {
		return "", final, &transportError{Method: http.MethodPost, Path: path, Err: cerr}
	}
	var out adImageUploadResponse
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		return "", final, &transportError{Method: http.MethodPost, Path: path, Err: fmt.Errorf("decode response: %w", uerr)}
	}
	// ONE upload yields ONE entry, and that invariant is enforced rather than assumed.
	//
	// The earlier revision iterated the map and returned the first non-empty hash. That
	// was two defects in one line. Go RANDOMIZES map iteration order, so a response
	// carrying more than one entry returned an ARBITRARY hash — and this hash becomes
	// link_data.image_hash on a creative that spends money, so the failure mode is the
	// wrong creative on a live paid ad, silently. It was also a workaround for a key
	// this client never derives: Meta keys `images` by the BASENAME of the uploaded
	// filename (the official PHP SDK reads images[basename(filename)]), which is a
	// contract documented only in SDK source, not in the reference.
	//
	// Reading the single entry BY VALUE keeps the client independent of that key — the
	// right call, since the key's contract is not documented — but it is only sound
	// while there is exactly one entry. So the count is checked first and anything else
	// is REFUSED. Failing closed is mandatory here: guessing among entries is what puts
	// an unapproved image on a paid ad.
	if len(out.Images) != 1 {
		return "", final, &transportError{Method: http.MethodPost, Path: path,
			Err: fmt.Errorf("image upload returned %d image entries, want exactly 1", len(out.Images))}
	}
	for _, img := range out.Images {
		if h := strings.TrimSpace(img.Hash); h != "" {
			return h, final, nil
		}
	}
	// A 2xx naming no hash is ambiguous the same way a create returning no id is: the
	// upload may have landed but we cannot name it. transportError, so the variant fails
	// rather than attaching an empty image_hash to a creative.
	return "", final, &transportError{Method: http.MethodPost, Path: path, Err: fmt.Errorf("image upload returned no hash")}
}

// createVariantAd creates the adcreative and ad for one variant, returning the ad
// id, the creative id, and the image_hash attached to the creative ("" for a
// link-only creative OR for a by-URL creative, which carries no hash by
// construction). imageHash is surfaced rather than kept internal so the caller can
// record it in the per-ad result for reconciliation.
//
// The variant's image reaches the creative by ONE of two documented routes, already
// proven exclusive by validateVariantImage:
//   - ImageBytes set → uploaded to /act_<id>/adimages FIRST, and the returned hash
//     becomes link_data.image_hash;
//   - ImageURL set   → no upload at all; the URL is carried on the creative create
//     itself as link_data.picture.
//
// The upload runs BEFORE the creative so a rejected image fails the variant before a
// creative or ad exists. It is idempotent (content-addressed), so ANY repeat of the upload
// re-derives the same hash rather than duplicating the image — which is what makes the
// per-campaign uploadCache and the throttle retry safe. It is NOT a claim that a re-dispatch
// re-runs it: an upload shortfall persists as a terminal created_degraded campaign that the
// orchestrator reuses as-is, so this call is not reached again.
//
// A VIDEO variant (#550 gap 9) arrives with its video already uploaded and ready (video.videoID,
// prepareVideos), and the creative carries video_data instead of link_data. Its image, if any, is
// the video's thumbnail (#1031), which prepareVideos already uploaded or failed to (video.imageHash,
// video.imageErr); a failure is reported here as an upload-stage failure of this variant.
func (c *Client) createVariantAd(ctx context.Context, in CampaignInput, variant AdVariant, adSetID, utmURL string, i int, uploads *uploadCache, video preparedVideo) (adID, creativeID, imageHash string, err error) {
	creativeID, imageHash, err = c.createVariantCreative(ctx, in, variant, utmURL, i, uploads, video)
	if err != nil {
		return "", "", imageHash, err
	}
	// The creative was already created; return its id alongside an error so the (non-fatal) caller
	// can record the orphaned creative rather than silently discarding it.
	adID, err = c.createCreativeAd(ctx, in, adSetID, creativeID, i)
	return adID, creativeID, imageHash, err
}

// createVariantCreative is createVariantAd's first half: the image and the adcreative.
func (c *Client) createVariantCreative(ctx context.Context, in CampaignInput, variant AdVariant, utmURL string, i int, uploads *uploadCache, video preparedVideo) (creativeID, imageHash string, err error) {
	if len(variant.ImageBytes) > 0 {
		if video.videoID != "" {
			imageHash, err = video.imageHash, video.imageErr
		} else {
			imageHash, err = uploads.upload(ctx, c, variant.ImageBytes, variant.ImageMIME)
		}
		if err != nil {
			// No bytes, size, or checksum in the message — only which variant failed.
			//
			// Wrapped as an uploadStageError so the caller can tell WHICH stage failed. A 5xx
			// or transport failure here is ambiguous about the IMAGE, but it is definite about
			// the ad and the creative: neither request has been sent yet. Reporting it with the
			// generic "it may have been created — verify before recreating" wording would send
			// an operator to look for an ad that certainly does not exist, and simultaneously
			// tell them not to recreate the one thing that would make the variant run.
			return "", "", &uploadStageError{variant: i + 1, err: err}
		}
	}

	creativeBody := map[string]any{
		"name":              fmt.Sprintf("%s - Variant %d", in.EventName, i+1),
		"object_story_spec": objectStorySpec(c.account.PageID, utmURL, variant, imageHash, in.CallToAction),
	}
	if video.videoID != "" {
		creativeBody["object_story_spec"] = videoStorySpec(c.account.PageID, utmURL, variant, video.videoID, video.thumbnail, imageHash, in.CallToAction)
	}
	// An instant-form lead ad's button opens the form (#550, gap 8): Meta's Lead Ads guide puts
	// lead_gen_form_id in the call to action's value in place of the click link, for an image and
	// for a video (#1166).
	if in.LeadFormID != "" {
		withLeadForm(creativeBody["object_story_spec"].(map[string]any), in.LeadFormID)
	}
	if in.CallPhoneNumber != "" {
		withCallButton(creativeBody["object_story_spec"].(map[string]any), in.CallPhoneNumber)
	}
	if in.MessageApp != "" {
		withMessageButton(creativeBody["object_story_spec"].(map[string]any), in.MessageApp)
	}
	// Bind the Instagram identity so an ad set requesting an Instagram placement (the
	// default includes Instagram Feed) is publishable. Without it Meta flags "Please add
	// Instagram account" and blocks publish. instagram_user_id is a top-level adcreative
	// field, sibling to object_story_spec — not nested inside it. Sent only when
	// configured AND an Instagram placement is enabled (CreateCampaign clears it otherwise),
	// so Facebook-only creatives are unchanged.
	if in.InstagramUserID != "" {
		creativeBody["instagram_user_id"] = in.InstagramUserID
	}
	// A separate Stories image (#1167): both images go in an asset feed.
	if StoryImageField(variant) != "" {
		if err := c.applyStoryImage(ctx, creativeBody, in, variant, utmURL, imageHash, uploads); err != nil {
			return "", "", &uploadStageError{variant: i + 1, err: err}
		}
	}
	// The Advantage+ creative features and multi-advertiser ads (#831), create-only.
	applyCreativeEnrollment(creativeBody, in.CreativeEnrollment, video.videoID == "", video.videoID != "")
	c.optOutCatalogProducts(creativeBody)
	applyPartner(creativeBody, in)

	createdCreativeID, err := c.createForID(ctx, "/"+c.account.AccountID+"/adcreatives", creativeBody)
	if err != nil {
		return "", imageHash, err
	}
	if createdCreativeID == "" {
		// A 2xx with no id is AMBIGUOUS: Meta may have created the creative but we
		// couldn't read its id. Wrap as transportError so the caller classifies it
		// as "may exist" (createOutcomeAmbiguous) rather than a definite failure.
		return "", imageHash, &transportError{Method: http.MethodPost, Path: "/" + c.account.AccountID + "/adcreatives", Err: fmt.Errorf("creative creation returned no ID")}
	}
	return createdCreativeID, imageHash, nil
}

// createCreativeAd is createVariantAd's second half: the PAUSED ad carrying creativeID.
func (c *Client) createCreativeAd(ctx context.Context, in CampaignInput, adSetID, creativeID string, i int) (string, error) {
	createdAdID, err := c.createForID(ctx, "/"+c.account.AccountID+"/ads", map[string]any{
		"name":     fmt.Sprintf("%s - Ad %d", in.EventName, i+1),
		"adset_id": adSetID,
		"creative": map[string]any{"creative_id": creativeID},
		"status":   "PAUSED",
	})
	if err != nil {
		return "", err
	}
	if createdAdID == "" {
		// A 2xx with no id is AMBIGUOUS: Meta may have created the ad but we couldn't
		// read its id. Wrap as transportError so the caller classifies it as "may
		// exist" (createOutcomeAmbiguous) rather than a definite failure.
		return "", &transportError{Method: http.MethodPost, Path: "/" + c.account.AccountID + "/ads", Err: fmt.Errorf("ad creation returned no ID")}
	}
	return createdAdID, nil
}

// createForID sends one create and returns the id Meta answered with ("" when it named none). The
// 2xx body is checked as RAW BYTES first: a duplicated or case-folded "id" decodes last-wins, so it
// could name another object, which the caller would then attach or activate. Such a body confirms
// nothing, so it is a transportError (UNCONFIRMED).
func (c *Client) createForID(ctx context.Context, path string, body map[string]any) (string, error) {
	var raw json.RawMessage
	if err := c.doCreate(ctx, path, body, &raw); err != nil {
		return "", err
	}
	if err := identityjson.Check(raw); err != nil {
		return "", &transportError{Method: http.MethodPost, Path: path, Err: err}
	}
	var resp createResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", &transportError{Method: http.MethodPost, Path: path, Err: fmt.Errorf("decode response: %w", err)}
	}
	return resp.ID, nil
}

// checkVariantText refuses variant i (0-based) without a headline, or without primary text where
// needsText (every variant but a carousel's later cards).
func checkVariantText(i int, v AdVariant, needsText bool) error {
	if (needsText && strings.TrimSpace(v.PrimaryText) == "") || strings.TrimSpace(v.Headline) == "" {
		return domain.PreflightRefusalf("variant %d must have non-empty primary text and headline", i+1)
	}
	return nil
}

// checkVariantLimits is the rest of the pre-spend check of variant i (0-based), shared by the create
// and by AddAd: Meta's copy and creative-name limits, and what its image or video may be.
func checkVariantLimits(i int, v AdVariant, eventName string) error {
	if n := utf8.RuneCountInString(v.PrimaryText); n > maxPrimaryTextChars {
		return domain.PreflightRefusalf("variant %d primary text is %d characters; Meta allows at most %d", i+1, n, maxPrimaryTextChars)
	}
	if n := utf8.RuneCountInString(v.Headline); n > maxHeadlineChars {
		return domain.PreflightRefusalf("variant %d headline is %d characters; Meta allows at most %d", i+1, n, maxHeadlineChars)
	}
	if n := utf8.RuneCountInString(v.Description); n > maxDescriptionChars {
		return domain.PreflightRefusalf("variant %d description is %d characters; Meta allows at most %d", i+1, n, maxDescriptionChars)
	}
	// The ad-creative NAME is composed as "<EventName> - Variant N" and Meta caps
	// ad-creative names at maxCreativeNameChars. Validate the COMPOSED name up
	// front too — a long EventName would otherwise pass the copy checks, create
	// the campaign + ad set, then fail at every creative (orphaning both).
	creativeName := fmt.Sprintf("%s - Variant %d", strings.TrimSpace(eventName), i+1)
	if n := utf8.RuneCountInString(creativeName); n > maxCreativeNameChars {
		return domain.PreflightRefusalf("variant %d ad-creative name is %d characters; Meta allows at most %d (shorten the event name)", i+1, n, maxCreativeNameChars)
	}
	// The OPTIONAL creative image is validated here, with the rest of the
	// deterministic per-variant checks, so a malformed URL — or a variant naming
	// BOTH an image URL and an image asset — fails before any paid resource
	// exists rather than at the non-fatal per-variant creative create.
	if err := validateVariantImage(v); err != nil {
		return domain.WrapPreflightRefusal(fmt.Errorf("variant %d: %w", i+1, err))
	}
	// A video variant (#550 gap 9): no imageUrl alongside, a resolved thumbnail and MP4 bytes.
	return ValidateVideoVariant(i, v)
}

func objectiveKeys() []string {
	// Derive the accepted objectives from objectiveParams (the source of truth for
	// what CreateCampaign maps) and sort for a stable error message, so this list
	// can't drift if an objective is added/removed. 'leads' runs as a website-leads
	// campaign (LINK_CLICKS to the registration URL).
	keys := make([]string, 0, len(objectiveParams))
	for k := range objectiveParams {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
