// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package reddit provides a Go client for the Reddit Ads API v3.
//
// It ports the upstream TypeScript reddit-ads.service.ts client, focusing on
// OAuth 2.0 token refresh (with an expiry buffer) and campaign creation via the
// Campaign -> Ad Group -> Promoted Post (Ad) hierarchy.
//
// Credentials and account configuration are injected via NewClient; the client
// never reads the process environment.
package reddit

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/nameregion"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
)

// ---------------------------------------------------------------------------
// Reddit Ads API constants (mirrors reddit-ads.service.ts / reddit.constants.ts)
// ---------------------------------------------------------------------------

const (
	// redditAdsBaseURL is the Reddit Ads API v3 base URL.
	redditAdsBaseURL = "https://ads-api.reddit.com/api/v3"
	// redditTokenURL is the OAuth 2.0 access-token endpoint.
	redditTokenURL = "https://www.reddit.com/api/v1/access_token"
	// redditUserAgent is sent on every request per Reddit API requirements.
	redditUserAgent = "LFXAdsManager/1.0"
	// redditAdsManagerURL is the Reddit Ads Manager web URL surfaced in results.
	redditAdsManagerURL = "https://ads.reddit.com"

	// redditRequestTimeout mirrors REDDIT_REQUEST_TIMEOUT_MS (30s).
	redditRequestTimeout = 30 * time.Second
	// redditTokenExpiryBuffer mirrors REDDIT_TOKEN_EXPIRY_BUFFER_SECONDS (60s):
	// refresh the token this long before its stated expiry.
	redditTokenExpiryBuffer = 60 * time.Second
	// redditPastStartBuffer is how far ahead of "now" a start time is nudged when
	// the requested start date is already in the past (e.g. a same-day start,
	// whose midnight-UTC timestamp has passed).
	//
	// The buffer must keep the timestamp in the future across the WHOLE
	// campaign->ad-group workflow, not just at the instant it is computed: one
	// timestamp is reused for the campaign POST and the (possibly re-run) ad-group
	// POST, and each can spend a full request timeout. The ad-group step may run
	// twice, via the community fallback. Size the buffer to cover that worst case
	// with margin so a nudged start can't have slipped into the past by the time
	// either request is finally accepted.
	//
	// The window actually covered starts EARLIER than the campaign POST: the horizon
	// is taken before Step 1's account-verify GET (issue #208 moved the window check
	// above it), so the buffer must also absorb that GET, Step 1.5's post authoring
	// (and its ImageURLSource fetch), the campaign POST and up to two ad-group POSTs.
	// The verify GET goes through the RETRYING request path, so one
	// redditWorstCaseCreateWait (429 term included) is genuinely spendable there; the
	// mutating creates each spend at most a request timeout plus a token refresh. That
	// sum (~420s + 4*60s) stays well inside the 3*redditWorstCaseCreateWait + 60s budget.
	//
	// NOTE ON THE 429 TERM BELOW. Creates no longer retry throttles — see
	// requestNoThrottleRetry — so retryMax*maxRetryWait is not reachable on the
	// mutating creates any more (only on the retryable verify GET above), and the
	// buffer is larger than the worst case it derives from. That is left
	// DELIBERATELY: the term is retained rather than removed because over-sizing
	// this buffer costs a slightly later start time, while
	// under-sizing it makes Reddit reject the create outright for a start in the
	// past. The asymmetry is the whole reason the derivation is conservative, and
	// a retryable path could return here (a future idempotency key would make
	// create retries safe again). What matters is that the comment no longer
	// claims a 429 backoff happens on a create when it does not.
	// redditWorstCaseCreateWait bounds the wall-clock a single mutating create can
	// consume before it is accepted: its HTTP round-trip and a token refresh, which
	// refreshToken performs when the cached token is inside the expiry buffer.
	//
	// The retryMax terms are a deliberate over-estimate on the create path, which no
	// longer retries throttles (see redditPastStartBuffer). They are kept because
	// this constant also bounds the RETRYABLE calls that share the workflow, and
	// because over-sizing costs a later start while under-sizing costs a rejected
	// create.
	redditWorstCaseCreateWait = retryMax*maxRetryWait + (retryMax+1)*redditRequestTimeout + (retryMax+1)*redditRequestTimeout
	// redditStartWorkflowBuffer covers the full campaign + up-to-two ad-group
	// creates (the community fallback re-POSTs the ad group) plus a 60s margin, so
	// a nudged start time stays in the future for every request that reuses it.
	redditStartWorkflowBuffer = 3*redditWorstCaseCreateWait + 60*time.Second
	// redditPastStartBuffer is how far ahead of "now" a start time is nudged when
	// the requested start date is already in the past (e.g. a same-day start,
	// whose midnight-UTC timestamp has passed). It reserves enough headroom to
	// cover the full retryable campaign->ad-group workflow (see above) so the
	// nudged start can't be past by the time a retried request is accepted.
	redditPastStartBuffer = redditStartWorkflowBuffer
	// redditMaxBudgetUSD caps the budget below the int64 micro-dollar overflow
	// threshold so the ×1e6 conversion in toMicrodollars can't wrap.
	redditMaxBudgetUSD = 1_000_000_000.0
	// maxEventNameRunes / maxProjectRunes bound the caller-supplied name segments
	// so the composed campaign/ad-group names stay within Reddit's ~200-char name
	// limit (the fixed template segments consume the rest). Validated up front so
	// an over-long name fails before the campaign is created, not after (orphan).
	maxEventNameRunes = 120
	maxProjectRunes   = 40
	// maxRedditHeadlineRunes bounds an AUTHORED promoted post's headline. Reddit
	// caps a post headline at 300 characters; validate before the (pre-campaign)
	// post create so an over-long headline fails fast with a clear message rather
	// than after a round trip. Only relevant on the author-a-post path (ImageURL).
	maxRedditHeadlineRunes = 300
	// redditMaxNameRunes is Reddit's limit for a campaign/ad-group name. The
	// per-field caps above keep caller inputs bounded, but the COMPOSED name (with
	// region/objective segments) is validated against this before any POST.
	redditMaxNameRunes = 200
	// maxResponseBody bounds how much of any response body is read into memory,
	// guarding against a hostile/oversized reply while comfortably exceeding any
	// normal success or error envelope.
	maxResponseBody = 10 << 20 // 10 MiB
	// redditErrBodyMaxRunes caps how much of an upstream error body is echoed
	// into a returned error string.
	redditErrBodyMaxRunes = 400
	// redditFallbackTokenTTL is the token lifetime assumed when the token
	// endpoint returns a non-positive expires_in: the refresh buffer plus a
	// small margin so a valid-but-lifetimeless token still works without caching
	// an already-expired entry.
	redditFallbackTokenTTL = redditTokenExpiryBuffer + 60*time.Second
	// maxTokenTTLSeconds caps a server-declared expires_in before it is converted
	// from seconds to a time.Duration (int64 nanoseconds). A huge positive
	// expires_in would overflow `time.Duration(expiresIn)*time.Second` and wrap
	// negative, yielding a past expiry that forces a refresh on every call. 24h
	// comfortably exceeds any real Reddit token lifetime while staying far below
	// the ~9.2e9-second overflow point.
	maxTokenTTLSeconds = int64(24 * 60 * 60)
	// defaultRedditObjective is used when a campaign input omits an objective.
	defaultRedditObjective = "conversions"
	// defaultRedditCTA is the promoted-post call-to-action button label used when
	// the author-a-post path (ImageURL) is taken and the caller supplies none.
	// Must be a member of redditCTAs.
	defaultRedditCTA = "Learn More"

	// retryMax is the number of times an HTTP 429 (rate-limited) request is
	// retried before giving up. Mirrors the Meta/Twitter clients.
	retryMax = 3
	// retryBaseDelay is the base for exponential backoff when the API returns a
	// 429 without a usable Retry-After header (1s, 2s, 4s, ...). Mirrors Meta.
	retryBaseDelay = 1 * time.Second
	// maxRetryWait caps how long a single 429 backoff waits, so an outsized
	// Retry-After / reset value can't stall a request past the point of
	// usefulness. Mirrors Meta's cap.
	maxRetryWait = 60 * time.Second
)

// readResponseBody reads up to maxResponseBody bytes (plus one, so truncation is
// detectable) from an HTTP response, surfacing both read and truncation errors
// rather than silently discarding partial bytes. io.ReadAll can return bytes
// together with an error, so a discarded error can hide a partial/corrupt body.
func readResponseBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxResponseBody+1))
	if err != nil {
		return body, fmt.Errorf("read response body: %w", err)
	}
	if int64(len(body)) > maxResponseBody {
		return body[:maxResponseBody], fmt.Errorf("response body exceeds %d bytes", maxResponseBody)
	}
	return body, nil
}

// ---------------------------------------------------------------------------
// Injected configuration
// ---------------------------------------------------------------------------

// Credentials holds the injected OAuth 2.0 client credentials and refresh
// token used to obtain access tokens. There is no environment lookup anywhere.
type Credentials struct {
	ClientID     string
	ClientSecret string
	RefreshToken string
}

// AccountConfig identifies the Reddit ad account (e.g. "t2_gv9wtbfa") that
// campaigns are created under, plus an optional human-readable label.
type AccountConfig struct {
	AccountID string
	Label     string
	// ConversionPixelID identifies the advertiser's conversion pixel. It sits on the ACCOUNT
	// config rather than on CampaignInput because it is a property of the ad account: one
	// pixel, the same for every campaign created through the connection.
	//
	// Reddit requires it on EVERY campaign create observed on the LF account (2026-08-13),
	// including CLICKS/Traffic — not only CONVERSIONS as the API docs describe. A create
	// without it is rejected with
	// {"field":"conversion_pixel_id","message":"conversion_pixel_id is required"}.
	//
	// May be empty for a connection saved before the field existed; CreateCampaign refuses
	// rather than sending a create Reddit will reject.
	ConversionPixelID string
}

// Option customizes a Client at construction time.
type Option func(*Client)

// WithHTTPClient overrides the underlying *http.Client (e.g. for tests).
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithBaseURL overrides the Reddit Ads API base URL (e.g. for httptest servers).
func WithBaseURL(baseURL string) Option {
	return func(c *Client) {
		if baseURL != "" {
			c.baseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

// WithTokenURL overrides the OAuth token endpoint (e.g. for httptest servers).
func WithTokenURL(tokenURL string) Option {
	return func(c *Client) {
		if tokenURL != "" {
			c.tokenURL = tokenURL
		}
	}
}

// WithNowFunc injects a clock source, making token-expiry logic deterministic
// in tests. Defaults to time.Now.
func WithNowFunc(now func() time.Time) Option {
	return func(c *Client) {
		if now != nil {
			c.now = now
		}
	}
}

// WithCallerScopedTokenRefresh ties the token refresh's lifetime to the caller
// that triggers it, instead of detaching it with context.WithoutCancel.
//
// Detaching is the right default for a client that OUTLIVES a request and is
// shared by many — the cached clients resolveRedditClientWithCredsCache hands
// out: one caller's cancellation must not tear down a refresh the other waiters
// are parked on, and the token it produces is reused long after that caller is
// gone. Neither reason holds for a client built for ONE call and dropped — a
// connection probe's. Nothing else will ever read its cache, so a detached
// refresh buys nobody anything, and it outruns its caller: the refresh runs on
// its own redditRequestTimeout deadline, which is longer than the bound the
// probe orchestrator puts on the whole probe. Cancel the probe and the
// goroutine, its socket and its file descriptor stay alive to finish work whose
// result is already unreachable — per probe, on every connection, on a platform
// whose token endpoint is the thing that is slow.
//
// Set this ONLY on a client no other caller shares. On a shared one it
// reintroduces exactly the tear-down the single-flight exists to prevent.
func WithCallerScopedTokenRefresh() Option {
	return func(c *Client) {
		c.callerScopedRefresh = true
	}
}

// withRetryBaseDelay overrides the exponential-backoff base for 429 retries.
// Unexported: only tests use it, to keep retry runs fast (no real multi-second
// sleeps). Mirrors the Meta client's withRetryBaseDelay.
func withRetryBaseDelay(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.retryBaseDelay = d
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

// Client is a Reddit Ads API v3 client with cached OAuth token refresh.
// It is safe for concurrent use.
type Client struct {
	creds   Credentials
	account AccountConfig

	baseURL    string
	tokenURL   string
	httpClient *http.Client
	now        func() time.Time

	// retryBaseDelay is the base for exponential 429 backoff. Defaults to the
	// retryBaseDelay const; tests may shrink it (via withRetryBaseDelay) to keep
	// retry runs fast.
	retryBaseDelay time.Duration
	// onRetrySleep, when set, fires just before the client blocks to retry a throttled request.
	// Test-only; nil in production, so the check costs a nil compare on an already-slow path.
	onRetrySleep func()

	mu            sync.Mutex
	cachedToken   string
	tokenExpireAt time.Time

	// inflight coalesces concurrent token refreshes with the standard library
	// only (no third-party single-flight). The first caller to find the cache
	// empty/expired becomes the leader: it publishes a *tokenRefresh on inflight
	// and kicks off the fetch in a detached goroutine. Every caller of the same
	// in-flight window — leader and followers alike — selects on its own ctx
	// against the shared tokenRefresh.done channel, then reads the SHARED result
	// (token AND err). This keeps a cold start or expiry burst to a single
	// upstream refresh whose exact outcome (success or failure) is shared by all
	// current waiters, so a failed refresh fails all of them rather than each
	// follower re-leading a fresh refresh in series. Guarded by mu.
	inflight *tokenRefresh

	// callerScopedRefresh keeps the leader's refresh derived from the CALLING
	// context instead of detaching it. Off by default, because detaching is what
	// makes the single-flight above safe for a client many callers share. See
	// WithCallerScopedTokenRefresh.
	callerScopedRefresh bool

	// reportBudgets is the reporting-attempt ledger this client spends from; nil means
	// defaultReportBudgets (report_budget.go), an unbound shared ledger that refuses every report.
	// Set by WithReportBudgets: dispatch.RedditDispatcher's shared ledger, or a test's.
	reportBudgets *ReportBudgets
}

// tokenRefresh holds the shared result of one in-flight token refresh. done is
// closed exactly once when the fetch completes, after token/err are set under
// mu; waiters read token/err only after done is closed.
type tokenRefresh struct {
	done  chan struct{}
	token string
	err   error
	// rejected records every token a 401 named while this flight was published and its
	// fetch was still on the network (#180). The leader checks it in the same critical
	// section that caches and publishes the result, so a refresh that comes back holding a
	// value the platform has already refused is dropped instead of being cached as current.
	// Keyed on identity, like the cache's compare-and-clear, so a late 401 naming some
	// OTHER token cannot cost this flight its result. Guarded by mu.
	rejected map[string]struct{}
}

// noFollow is the CheckRedirect policy for every client this package uses: it
// returns http.ErrUseLastResponse so the client does NOT follow redirects and
// hands the 3xx response back to request(), where a non-2xx status is surfaced as
// an error (a 3xx on a mutating request is then classified UNCONFIRMED). The
// Reddit Ads API returns JSON directly and never legitimately 3xx-redirects these
// calls; not following keeps outcome classification simple — a create gets a 2xx,
// a definite 4xx, or an UNCONFIRMED (transport/5xx/3xx-mutating) result, and a
// redirect can't carry an already-sent POST to a different target. It is shared by
// the built-in client and the caller-supplied-client enforcement in NewClient so
// there is a single definition.
func noFollow(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewClient builds a Reddit Ads client. Redirect following is force-disabled on
// whatever *http.Client is used (see the enforcement below) so 3xx responses are
// classified by request() rather than transparently followed. A caller-supplied
// client (WithHTTPClient) is rebuilt as a fresh *http.Client to apply the policy
// without copying it after first use.
func NewClient(creds Credentials, account AccountConfig, opts ...Option) *Client {
	c := &Client{
		creds:    creds,
		account:  account,
		baseURL:  redditAdsBaseURL,
		tokenURL: redditTokenURL,
		httpClient: &http.Client{
			Timeout:       redditRequestTimeout,
			CheckRedirect: noFollow,
		},
		now:            time.Now,
		retryBaseDelay: retryBaseDelay,
	}
	for _, opt := range opts {
		opt(c)
	}
	// Enforce the no-follow redirect policy UNCONDITIONALLY on whatever client ended
	// up on c.httpClient — INCLUDING one supplied via WithHTTPClient, which replaces
	// the default above. Following a redirect would carry an already-sent mutating
	// POST to a different target and muddy outcome classification, so no-follow is a
	// correctness requirement, not a default: even a caller-supplied CheckRedirect is
	// overridden (a callback that returns nil, or follows N hops then stops, would
	// still follow).
	//
	// Apply no-follow by building a FRESH *http.Client that carries over only the
	// caller's exported, reusable fields (Transport, Jar, Timeout) and sets our own
	// CheckRedirect, rather than mutating the caller's client or value-copying it.
	// This is layout-independent: it depends only on http.Client's documented
	// exported fields, not on the struct's internal shape. (A plain value copy would
	// also be correct on the current http.Client, whose struct is just these four
	// exported fields with no internal synchronization state — but the explicit
	// rebuild keeps the intent obvious and won't silently carry over any future
	// unexported field.) Either way the caller's client is never mutated and is safe
	// to keep using elsewhere.
	//
	// The nil check only guards against a nil dereference; it does NOT enforce the
	// policy when the client is nil (that path would skip no-follow entirely). It
	// relies on the invariant that c.httpClient is never nil here: NewClient always
	// seeds a non-nil default above and WithHTTPClient ignores a nil argument. If a
	// future option could legitimately nil the client, no-follow enforcement would
	// need to be reconsidered rather than silently skipped.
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
// Public campaign-creation types (mirror RedditCampaignCreateRequest/Result)
// ---------------------------------------------------------------------------

// AdVariant mirrors RedditAdVariant.
type AdVariant struct {
	Headline string
	Body     string
}

// CampaignInput mirrors RedditCampaignCreateRequest.
type CampaignInput struct {
	EventName       string
	EventSlug       string
	RegistrationURL string
	HSToken         string
	BudgetUSD       float64
	// BudgetType is the pacing of BudgetUSD (#549 gap 9): "" or "lifetime" sends goal_type
	// LIFETIME_SPEND, the create's long-standing behaviour; "daily" sends DAILY_SPEND, making
	// BudgetUSD a per-day cap. Refused before any upstream call when it is neither
	// (ResolveBudgetGoalType). The dispatcher admits it only behind REDDIT_DAILY_BUDGET_ENABLED.
	BudgetType string
	StartDate  string // YYYY-MM-DD
	EndDate    string // YYYY-MM-DD
	GeoTargets []string
	// SubCountryGeoTargets are Reddit region, city and DMA geolocation ids ("US-CA",
	// "CA:6167865", "662"; #549 gap 11), sent in targeting.geolocations after the countries.
	// Normalized and refused by NormalizeSubCountryGeoTargets before any upstream call; when set
	// with no GeoTargets the "US" default is dropped, so only these locations are targeted. The
	// dispatcher admits them only behind REDDIT_SUBCOUNTRY_GEO_ENABLED, after confirming each id
	// with ValidateSubCountryGeoTargets.
	SubCountryGeoTargets []string

	Subreddits []string
	Interests  []string
	Keywords   []string
	// NegativeKeywords are sent as targeting.excluded_keywords (#901) on the single ad group, on
	// every attempt of it (the interests retry keeps them, as it keeps the keywords). Reddit's
	// member is a plain string list with no match type. Refused before any upstream call without
	// Keywords, with Subreddits (a split create, #804, would leave the subreddit ad group serving
	// on the excluded terms), or over MaxExcludedKeywords. The dispatcher admits them only behind
	// REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED, after the add-negative-keywords batch rules.
	NegativeKeywords []string
	// ExcludedSubreddits and ExcludedGeoTargets are the ad group's excluded_communities and
	// excluded_geolocations (#549), normalized and refused by NormalizeTargetingExclusions before
	// any upstream call. Both are sent on EVERY ad-group attempt: the communities/interests retry
	// never drops a brand-safety exclusion.
	ExcludedSubreddits []string
	ExcludedGeoTargets []string
	// ExcludedSubCountryGeoTargets are Reddit region, city and DMA geolocation ids to exclude
	// inside a country targeted as a whole (#865), sent in excluded_geolocations after the
	// country exclusions. Normalized and refused by NormalizeExcludedSubCountryGeoTargets before
	// any upstream call; the dispatcher admits them only behind
	// REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED, after confirming each id with ValidateGeolocations.
	ExcludedSubCountryGeoTargets []string
	Variants                     []AdVariant
	Project                      string
	Objective                    string // one of: awareness, traffic, conversions, video_views
	PostURL                      string
	// ImageURL, when set and PostURL is empty, makes CreateCampaign AUTHOR a
	// promoted ("dark") image post from this URL before creating the campaign and
	// attach it as the ad's creative — so a caller can go brief->servable ad
	// without first hand-creating a post in Reddit Ads Manager (parity with the
	// Google/Meta clients, which author their own creatives). Reddit ingests the
	// image from this URL at post-create time and re-hosts it to i.redd.it, so it
	// must be a publicly reachable absolute http(s) image URL. Reddit has NO LINK
	// post type and will not auto-fetch an image from the destination, so an image
	// URL is the only way to author a post. Ignored when PostURL is set (an
	// explicit, already-existing post always wins).
	ImageURL string
	// ImageURLSource, when set (and PostURL and ImageURL are empty), also selects the
	// author-a-post path, but the image URL is obtained LATE: CreateCampaign calls it
	// immediately before the post-authoring request that hands the URL to Reddit, after
	// account verification and any throttle wait (the cached token is normally already valid
	// by then). That request can still refresh the token after this returns — e.g. when a 401
	// during account verification invalidated the cached one — which adds at most one more
	// request timeout; assetsign.MinTTL covers it. It exists for URLs that EXPIRE — a
	// short-lived signed URL for a stored creative asset (LFXV2-2665) — which minted any
	// earlier could lapse during a Retry-After wait before Reddit fetches it. The
	// returned URL gets the same validateImageURL check as ImageURL. An error from it is
	// returned as (nil, err): nothing has been created at that point. It must not be logged
	// or persisted by the client: the URL may be a bearer credential.
	ImageURLSource func(ctx context.Context) (string, error)
	// VideoURLSource and ThumbnailURLSource, set TOGETHER (and with PostURL, ImageURL and
	// ImageURLSource all empty), make CreateCampaign author a VIDEO post instead of an IMAGE one
	// (#549): {"type":"VIDEO","thumbnail_url":<thumbnail>,"content":[{"media_url":<video>,..}]}
	// on the same legacy /profiles/{id}/posts endpoint (components_schema_post: media_url is
	// "required for image, video and carousel posts", thumbnail_url "required for video posts").
	// Both are called LATE, exactly like ImageURLSource — video first, then thumbnail — and each
	// URL gets validateImageURL's shape check. An error from either is (nil, err): nothing has
	// been created. Neither URL may be logged or persisted: each may be a bearer credential.
	VideoURLSource     func(ctx context.Context) (string, error)
	ThumbnailURLSource func(ctx context.Context) (string, error)
	// CarouselCards, when non-empty (and with PostURL, ImageURL, ImageURLSource and the video
	// sources all empty), make CreateCampaign author a CAROUSEL post instead (#661): one content
	// entry per card on the same legacy /profiles/{id}/posts endpoint (carousel.go). 2 to 6
	// cards; each card's ImageURLSource is called LATE, in card order, immediately before the
	// post request. Like a video post it is always one post and one ad.
	CarouselCards []CarouselCard
	// TextBody, when non-empty (and with every other creative empty), makes CreateCampaign author a TEXT post (#1215,
	// text_post.go): plain text, one post and one ad.
	TextBody string
	// CallToAction is the button label on an AUTHORED post (see ImageURL). It must
	// be one of Reddit's accepted CTA labels (case-insensitive, e.g. "Learn More",
	// "Sign Up", "Buy Tickets"); empty defaults to defaultRedditCTA. Ignored when a
	// PostURL is supplied (the existing post carries its own CTA).
	CallToAction string
	// ConversionPixelID is an optional PER-CAMPAIGN override of the connection's pixel.
	// Empty is the normal case: the pixel is an account-level constant carried on
	// AccountConfig, and this field exists only so a caller can override it.
	//
	// Reddit requires a pixel for EVERY objective, not merely "conversions" as its docs
	// describe, so one of the two must be non-empty or CreateCampaign refuses before any
	// upstream call. It is never ignored.
	ConversionPixelID string
	// ConversionEvent is the pixel event a CONVERSIONS campaign optimizes toward (#549): sent as
	// the campaign's and the ad group's optimization_goal, which campaign budget optimization
	// requires to match. Empty keeps the default, PURCHASE. Accepted values are the web-pixel
	// members of Reddit's optimization-goal enum (ConversionEvents), case-insensitive; any other
	// value, or any value on an objective other than conversions, is refused before the first
	// upstream call (ResolveConversionEvent).
	ConversionEvent string
	// TrafficGoal is a TRAFFIC campaign's optimization goal (#942): one of TrafficGoals,
	// case-insensitive. Empty keeps the default, CLICKS. Sent as the campaign's and the ad group's
	// optimization_goal, which campaign budget optimization requires to match. Any other value,
	// LANDING_PAGE_VISIT included (#1175), or any value on an objective other than traffic, is
	// refused before the first upstream call (ResolveTrafficGoal).
	TrafficGoal string
	// AttributionWindow is a CONVERSIONS campaign's view_through_conversion_type (#854): one of
	// AttributionWindows, case-insensitive. Empty keeps the default, SEVEN_DAY_CLICKS_ONE_DAY_VIEW.
	// Sent on the campaign only: under campaign budget optimization, which every campaign here
	// uses, an ad group's value must match the campaign's, and the ad groups send none. Any other
	// value, or any value on an objective other than conversions, is refused before the first
	// upstream call (ResolveAttributionWindow). Reddit does not let it change after publish.
	AttributionWindow string
	// VideoGoal is the concrete video optimization goal, REQUIRED when the resolved
	// objective is "video_views". Accepted values: VIDEO_VIEW_6S, VIDEO_VIEW_15S.
	// Reddit has no bare "VIDEO_VIEWS" optimization goal, so a concrete goal must
	// be supplied. Ignored for non-video objectives.
	VideoGoal string
	// ManualCPCBid is the manual starting bid (LFXV2-2665), in whole units of the ad account's
	// currency like BudgetUSD. ZERO means AUTOMATIC bidding: campaign and ad group are created
	// BIDLESS exactly as before. A positive value needs AdGroupBudgets (campaign budget optimization
	// off, #881): the campaign carries no bidding and each ad group carries bid_strategy
	// MANUAL_BIDDING and bid_value in micro-units — on traffic, the shape the bid lever accepts
	// (MANUAL_BIDDING with bid_type CPC). Despite the name it is the manual bid in whatever type
	// ManualBidSupported resolves (#943): CPC on traffic, CPM on awareness (3.50 to 100,
	// CheckManualBidRange) or CPV15 on video_views with VIDEO_VIEW_15S; the bid lever re-bids CPC only. The amount must be a whole number of micro-units, refused rather than
	// rounded. All of it is checked before the first mutating call.
	ManualCPCBid float64
	// VideoCPV15 sends bid_type CPV15 for a VIDEO_VIEW_15S goal, which Reddit's spec requires
	// (#882); false keeps CPM, the payload every video create sent before. The dispatcher sets it
	// from REDDIT_VIDEO_CPV15_ENABLED until a live create confirms it.
	VideoCPV15 bool
	// BidStrategy is the campaign bid strategy (#880): empty keeps BIDLESS (or, with ManualCPCBid,
	// MANUAL_BIDDING on the ad groups), else one of CampaignBidStrategies — TARGET_CPX (a target
	// cost) or MAXIMIZE_VOLUME (a cost cap). It is sent as the campaign's and every ad group's bid_strategy,
	// with the objective's bid_type; BidValue is sent as the CAMPAIGN's bid_value only (under
	// campaign budget optimization Reddit takes it there and refuses it on the ad group). Validated
	// with ResolveCampaignBidStrategy before the first mutating call; never with ManualCPCBid.
	BidStrategy string
	// BidValue is BidStrategy's target cost or cost cap, in the ad account's currency (major
	// units, like BudgetUSD). Zero when BidStrategy is empty.
	BidValue float64
	// StageToken, Tactic and SlotToken name a LABELLED or later-slot campaign (multi-campaign
	// cs-3). The dispatcher reads all three from the CLAIMED campaign row (its stored labels and
	// slot version), never from a request, so a retry composes the same name. All empty — every
	// campaign before cs-3, and any unlabelled slot-1 campaign — composes the legacy name byte for
	// byte (buildRedditCampaignName):
	//   - StageToken (ToFU, MoFU or BoFU) replaces the fixed "ToFU" in the Funnel Stage segment;
	//   - Tactic (a model.Tactic name token) is appended to the Targeting segment ("Intent
	//     retargeting");
	//   - SlotToken ("#2" from slot 2 on, model.SlotNameToken) is appended to the Targeting
	//     segment too, so a second campaign's name differs from the first's while the name keeps
	//     exactly the 8 segments the data pipeline parses.
	StageToken string
	Tactic     string
	SlotToken  string
	// CustomAudienceIDs and ExcludedCustomAudienceIDs are custom audiences on the ad account to
	// target and to exclude (#549): retargeting (a pixel or engagement audience) and suppression
	// (a customer list of registrants). Sent as targeting.custom_audience_ids and
	// targeting.excluded_custom_audience_ids on EVERY ad-group attempt: the communities/interests
	// retry never drops them, because a retargeting campaign that silently loses its audience
	// would serve to everyone. Checked with ValidateCustomAudienceIDs before any upstream call.
	// The dispatcher admits them only behind REDDIT_CUSTOM_AUDIENCES_ENABLED.
	CustomAudienceIDs         []string
	ExcludedCustomAudienceIDs []string
	// Placements, Platforms and ExpandTargeting are the ad group's targeting.locations,
	// targeting.platforms and targeting.expand_targeting (#549 gap 7). Empty / nil keep the
	// long-standing defaults (FEED + COMMENTS_PAGE, ALL, true). Checked with
	// NormalizePlacementTargeting before any upstream call and sent on EVERY ad-group attempt.
	// The dispatcher admits them only behind REDDIT_PLACEMENT_TARGETING_ENABLED.
	Placements      []string
	Platforms       []string
	ExpandTargeting *bool
	// AllowComments is the allow_comments of the post this client authors (ImageURL,
	// ImageURLSource, a video, a carousel or TextBody; never an existing PostURL), #852. false, the default,
	// keeps comments off as before. Reddit documents the field only as whether comments are allowed
	// on the post (see createPromotedPost). The dispatcher sets it only behind
	// REDDIT_ALLOW_COMMENTS_ENABLED.
	AllowComments bool
	// DisplayURL is the display_url of every content item of the post this client authors
	// (#856): Reddit shows it in place of the destination URL. Empty sends none, as before. It
	// must be on the destination's domain (ValidateDisplayURL), and is refused with PostURL,
	// whose existing post is not changed; both checks run before the first upstream call.
	DisplayURL string
	// EventTrackers are the third-party trackers sent as event_trackers on every ad the create
	// makes (#861): at most MaxEventTrackers, each a CLICK or VIEW with an absolute https URL.
	// CreateCampaign validates their shape and then, before any mutating call, reads GET
	// /third_party_trackers and refuses one whose host is not a domain Reddit accepts for its
	// type. The dispatcher sets them only behind REDDIT_EVENT_TRACKERS_ENABLED.
	EventTrackers []EventTracker
	// AdPerVariant switches a create that AUTHORS its post (ImageURL or ImageURLSource, no
	// PostURL) and carries two or more Variants to one post and one ad per variant (#549 gap 6,
	// ad_variants.go): at most MaxAdVariants, each with a non-blank headline, checked with
	// ValidateAdVariants before any upstream call. Off, or with fewer than two variants or an
	// existing PostURL, the create makes one ad exactly as before. The dispatcher sets it only
	// behind REDDIT_AD_PER_VARIANT_ENABLED.
	AdPerVariant bool
	// Gender, Languages and Schedule are gender, language and dayparting targeting (#549 gap 13,
	// demographic_targeting.go): Gender and Languages go on the ad group's targeting (on EVERY
	// ad-group attempt), Schedule on the campaign, whose schedule replaces every ad group's under
	// campaign budget optimization. nil / empty send nothing, the long-standing create. Checked
	// with NormalizeDemographicTargeting before any upstream call. The dispatcher admits them only
	// behind REDDIT_GENDER_LANGUAGE_DAYPARTING_ENABLED.
	Gender    *string
	Languages []string
	Schedule  []ScheduleWindow
	// AdGroupBudgets, when non-nil, turns campaign budget optimization OFF (#902,
	// adgroup_budgets.go): the campaign carries no budget and each ad group its own goal_type
	// (BudgetType's pacing) and goal_value. Communities and Keywords on a split create, AdGroup
	// otherwise; BudgetUSD must be their total. Refused with an attribution window, a schedule or a
	// campaign bid strategy, all before any upstream call. nil keeps CBO on, byte for byte. The
	// dispatcher admits it only behind REDDIT_ADGROUP_BUDGETS_ENABLED.
	AdGroupBudgets *AdGroupBudgets
	// SpendCap is the campaign's spend_cap (#902) in the ad account's currency (major units), sent
	// in micro-units; zero sends none. With CBO on it needs a daily BudgetType (CheckSpendCapBudget,
	// #1176). The dispatcher admits it only behind REDDIT_SPEND_CAP_ENABLED.
	SpendCap float64
}

// ManualCPCBidSupported reports whether a campaign with this objective can be created with a
// manual cost-per-click bid: only an objective whose bid_type is CPC (traffic) — the CPM
// objectives would make the bid a cost per thousand impressions, which the bid lever refuses.
// The bid also needs per-ad-group budgets (CheckManualBidBudgets, #881).
// objective is resolved the way CreateCampaign resolves it (empty = the default, conversions).
func ManualCPCBidSupported(objective string) bool {
	if objective == "" {
		objective = defaultRedditObjective
	}
	p, ok := redditObjectiveParams[objective]
	return ok && p.bidType == BidTypeCPC
}

// manualBidMicros encodes a create-time manual bid in micro-units, refusing (never rounding) an
// amount that is not a whole number of them.
func manualBidMicros(amount float64) (int64, error) {
	return bidAmountMicros("the manual bid", amount)
}

// bidAmountMicros applies the one amount rule every Reddit bid shares — the manual CPC bid and
// the #880 target cost or cost cap alike — and returns the amount in micro-units: finite, above
// zero, at most redditMaxBid, and a whole number of micro-units (refused, never rounded). label
// names the amount in the service-authored error, e.g. "the manual bid".
func bidAmountMicros(label string, amount float64) (int64, error) {
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 || amount > redditMaxBid {
		return 0, &bidAmountError{msg: label + " must be a finite number greater than zero and at most " + formatBudgetAmount(redditMaxBid)}
	}
	micros := toMicrodollars(amount)
	if float64(micros)/1_000_000 != amount || micros < 1 {
		return 0, &bidAmountError{msg: label + " " + formatBudgetAmount(amount) + " is not a whole number of micro-units; it is refused rather than rounded"}
	}
	return micros, nil
}

// splitAdGroupName names one ad group of a create that split subreddits and keywords (#804):
// the single ad group's name with its last segment, "Communities + Keywords", swapped for the
// targeting type, like the Google Demand Gen ad groups. Never longer than the single name, so its
// length check covers both.
func splitAdGroupName(single, targeting string) string {
	label := "Keywords"
	if targeting == AdGroupTargetingCommunities {
		label = "Communities"
	}
	return strings.TrimSuffix(single, "Communities + Keywords") + label
}

// allAdIDs is every ad of the ad groups, in ad group order.
func allAdIDs(groups []AdGroupResult) []string {
	var ids []string
	for _, g := range groups {
		ids = append(ids, g.AdIDs...)
	}
	return ids
}

// multiAdIDs is CampaignResult.AdIDs for a one-ad-per-ad-group create: every ad when there are
// several ad groups, and none for a single ad group, whose only ad is AdID (as before #804).
func multiAdIDs(groups []AdGroupResult, ids []string) []string {
	if len(groups) < 2 {
		return nil
	}
	return ids
}

// firstID is the first id, or "".
func firstID(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// joinAdWarnings joins two ad groups' ad shortfalls; either may be empty.
func joinAdWarnings(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "" || a == b:
		return a
	}
	return a + "; " + b
}

// cloneAdGroups copies the ad groups so a partial result does not share the create's slice.
func cloneAdGroups(groups []AdGroupResult) []AdGroupResult {
	if len(groups) == 0 {
		return nil
	}
	out := make([]AdGroupResult, len(groups))
	for i, g := range groups {
		out[i] = g
		out[i].AdIDs = append([]string(nil), g.AdIDs...)
	}
	return out
}

// Ad group targeting types, recorded on AdGroupResult.Targeting (#804).
const (
	// AdGroupTargetingCommunities is the ad group that reaches people by subreddit (and interest).
	AdGroupTargetingCommunities = "communities"
	// AdGroupTargetingKeywords is the ad group that reaches people by keyword. Keyword and
	// negative-keyword edits address this one.
	AdGroupTargetingKeywords = "keywords"
)

// AdGroupResult is one ad group of a create (#804). Targeting names its targeting type, or is
// empty for an ad group that carries every dimension the create had (the only one of a create
// with subreddits or keywords but not both). AdIDs are the ads in it.
type AdGroupResult struct {
	Name      string   `json:"name"`
	ID        string   `json:"id"`
	Targeting string   `json:"targeting,omitempty"`
	AdIDs     []string `json:"adIds,omitempty"`
}

// CampaignResult mirrors RedditCampaignCreateResult.
type CampaignResult struct {
	Platform     string `json:"platform"`
	CampaignName string `json:"campaignName"`
	CampaignID   string `json:"campaignId"`
	// AccountID is the ad account the campaign was CREATED under. The dispatcher's
	// redditCreationAccountID reads it back so a later read/toggle resolving to a
	// DIFFERENT account is refused rather than addressing the stored campaign id under
	// the wrong account.
	//
	// Unlike google-ads/microsoft/linkedin/meta there is NO recoverable fallback: RedditURL
	// is the bare ads-manager constant and carries no account id, so a row written before
	// this field existed records no provenance and is waved through as "unknown". Only
	// re-dispatch can give such a row a provenance.
	AccountID   string `json:"accountId,omitempty"`
	AdGroupName string `json:"adGroupName"`
	AdGroupID   string `json:"adGroupId"`
	// AdGroups lists every ad group the create made, in creation order (#804): a create with
	// both subreddits and keywords makes one ad group per targeting type, so each can be measured
	// and optimised on its own. AdGroupName/AdGroupID keep the FIRST one for readers that know
	// only those. Omitted on a row written before it existed, whose one ad group is AdGroupID.
	AdGroups []AdGroupResult `json:"adGroups,omitempty"`
	AdCount  int             `json:"adCount"`
	// BidApplied reports that THIS run created the campaign and ad group that carry the
	// requested bidding (LFXV2-2665); the dispatcher records the strategy and starting bid only
	// when it is true. Set only on the successful result.
	BidApplied bool `json:"bidApplied,omitempty"`
	// AdID is the create's first ad: the only one on a one-ad create with one ad group, and
	// otherwise the first ad of the first ad group (lowest variant on a one-ad-per-variant
	// create), so a reader that knows only adId still finds a real ad.
	AdID string `json:"adId,omitempty"`
	// AdIDs lists every confirmed ad whenever the create made several: one per variant
	// (#549 gap 6), one per ad group on a split create (#804), or both. They are in ad-group
	// order, then variant order within each group. Omitted when there is one ad group with one
	// ad, which is then AdID. The status toggle cascades over all of them (the dispatcher's
	// redditChildIDs reads adIds, falling back to adId).
	AdIDs []string `json:"adIds,omitempty"`
	// ConversionEvent is the pixel event the campaign was created toward (#857), the one the
	// metrics read counts: CountedConversionEvent of the create's objective and event, so PURCHASE
	// for a conversions campaign that named none, LEAD for a lead_generation campaign (#946), and
	// empty for every other objective. Omitted on a
	// row written before it existed, whose conversions the read leaves unavailable.
	ConversionEvent string `json:"conversionEvent,omitempty"`
	// VariantAds records each variant's post, ad and outcome class on a one-ad-per-variant
	// create; omitted otherwise.
	VariantAds []VariantAd `json:"variantAds,omitempty"`
	// AdWarning is set (non-empty) whenever an ad was REQUESTED and the result does
	// not carry a confirmed one. That covers three shortfalls:
	//   - the ad POST failed, or returned a 2xx with no ad id;
	//   - the promoted post this client AUTHORS from ImageURL (Step 1.5) failed or
	//     was unconfirmed, so no post id existed to promote and the ad step was
	//     never reached.
	// Ad creation is intentionally non-fatal (the campaign + ad group already
	// succeeded), so the overall error stays nil; this field lets a caller detect
	// the degraded outcome structurally instead of parsing Steps or inferring it
	// from AdCount == 0 (which also covers the valid no-PostURL/no-ImageURL path,
	// where nothing was requested and this stays empty). The dispatch adapter maps
	// a non-empty value to the `created_degraded` status, so a campaign that owns
	// no ad is never persisted as a clean success. Mirrors the twitter client's
	// promoted-tweet warning.
	AdWarning string   `json:"adWarning,omitempty"`
	RedditURL string   `json:"redditUrl"`
	Steps     []string `json:"steps"`
}

// ---------------------------------------------------------------------------
// Objective parameters (mirrors REDDIT_OBJECTIVE_PARAMS / _LABELS)
// ---------------------------------------------------------------------------

type objectiveParams struct {
	redditObjective           string
	bidType                   string
	optimizationGoal          string
	viewThroughConversionType string
}

// Note: campaigns and ad groups use the BIDLESS bid strategy unless the caller asks
// for manual bidding (CampaignInput.ManualCPCBid, LFXV2-2665) or a campaign bid strategy
// (CampaignInput.BidStrategy, #880), so by default no
// explicit bid value is sent to Reddit. The upstream TS constants carry a bidValue
// field but the reddit-ads.service.ts client never writes it into any request
// body, so it is intentionally omitted here; a manual bid is the caller's amount.
var redditObjectiveParams = map[string]objectiveParams{
	// awareness carries no optimizationGoal, and the requests then leave the field out: Reddit's v3
	// spec requires a goal of conversions and video view campaigns only, and its goal enum has no
	// IMPRESSIONS. A campaign, and an ad group, that sent IMPRESSIONS was refused with a 400 naming
	// no field (paused prod creates, 2026-12-29, #1191).
	"awareness": {redditObjective: "IMPRESSIONS", bidType: "CPM"},
	"traffic":   {redditObjective: "CLICKS", bidType: "CPC", optimizationGoal: "CLICKS"},
	"conversions": {
		redditObjective:           "CONVERSIONS",
		bidType:                   "CPM",
		optimizationGoal:          "PURCHASE",
		viewThroughConversionType: "SEVEN_DAY_CLICKS_ONE_DAY_VIEW",
	},
	// video_views carries no optimizationGoal here: "VIDEO_VIEWS" is not a valid
	// Reddit video optimization goal, so the concrete goal is resolved from the
	// input's VideoGoal (one of validVideoGoals) and written into the request
	// below rather than baked into this table.
	"video_views": {redditObjective: "VIDEO_VIEWABLE_IMPRESSIONS", bidType: "CPM"},
	// lead_generation (#946) is Reddit's LEAD_GENERATION objective as an OFFSITE lead campaign: the
	// lead-gen form API is deprecated (form create answers 410 Gone since 2026-09-30, per the v3
	// OpenAPI document), so the ad sends people to the event's registration page and the campaign
	// optimizes toward the pixel's LEAD event, bidding CPM like conversions. The goal and bid type
	// are this service's reading, not documented for this objective. Reddit refused a create that
	// left view_through_conversion_type out (paused prod create, 2026-12-29, #1174), so it carries
	// the conversions default.
	"lead_generation": {
		redditObjective:           "LEAD_GENERATION",
		bidType:                   "CPM",
		optimizationGoal:          "LEAD",
		viewThroughConversionType: "SEVEN_DAY_CLICKS_ONE_DAY_VIEW",
	},
}

// conversionEvents is the set of pixel events a conversions campaign may optimize toward
// (CampaignInput.ConversionEvent, #549): the web-pixel members of Reddit's optimization-goal
// enum (components_enums_optimization_goal in the Ads API v3 OpenAPI document). CLICKS, the
// VIDEO_VIEW_* goals, the MOBILE_CONVERSION_* app events, LANDING_PAGE_VISIT and UNKNOWN are
// deliberately absent: the first two belong to other objectives, this service creates no app
// campaigns, and the last two are not events a pixel fires.
var conversionEvents = []string{"PURCHASE", "SIGN_UP", "LEAD", "PAGE_VISIT", "VIEW_CONTENT", "ADD_TO_CART", "ADD_TO_WISHLIST", "SEARCH"}

// ConversionEvents returns the accepted CampaignInput.ConversionEvent values, in a fixed order.
func ConversionEvents() []string { return slices.Clone(conversionEvents) }

// ResolveConversionEvent validates a conversion event against the objective it would be created
// with (resolved like CreateCampaign: empty is the default, conversions) and returns the value to
// send. An empty event returns "" and no error: the objective's own goal stands. Its errors are
// service-authored sentences; a caller value appears only through domain.CallerValue.
func ResolveConversionEvent(objective, event string) (string, error) {
	event = strings.TrimSpace(event)
	if event == "" {
		return "", nil
	}
	if objective == "" {
		objective = defaultRedditObjective
	}
	canonical := strings.ToUpper(event)
	if !slices.Contains(conversionEvents, canonical) {
		return "", fmt.Errorf("conversionEvent %s is not one of %s", domain.CallerValue(event), strings.Join(conversionEvents, ", "))
	}
	// Objectives are matched exactly (redditObjectiveParams is keyed in lower case and nothing
	// normalizes them), so "Conversions" is not one. It is refused HERE, in the objective
	// check's own words, so the dispatcher's synchronous preflight refuses it too rather than
	// admitting a job that fails later; saying "Conversions takes its own goal" would misname it.
	if _, known := redditObjectiveParams[objective]; !known {
		return "", fmt.Errorf("unsupported Reddit objective: %s", domain.CallerValue(objective))
	}
	if objective != "conversions" {
		return "", fmt.Errorf("conversionEvent is the event a conversions campaign optimizes toward; objective %s takes its own goal, so omit conversionEvent or use objective \"conversions\"", domain.CallerValue(objective))
	}
	return canonical, nil
}

// attributionWindows are the view_through_conversion_type values Reddit documents for a campaign
// (create-campaign, Ads API v3). The first is the conversions objective's default.
var attributionWindows = []string{"SEVEN_DAY_CLICKS_ONE_DAY_VIEW", "SEVEN_DAY_CLICKS"}

// AttributionWindows returns the accepted CampaignInput.AttributionWindow values, in a fixed order.
func AttributionWindows() []string { return slices.Clone(attributionWindows) }

// ResolveAttributionWindow validates an attribution window against the objective it would be
// created with (resolved like CreateCampaign: empty is the default, conversions) and returns the
// value to send. An empty window returns "" and no error: the objective's default stands. Its
// errors are service-authored sentences; a caller value appears only through domain.CallerValue.
func ResolveAttributionWindow(objective, window string) (string, error) {
	window = strings.TrimSpace(window)
	if window == "" {
		return "", nil
	}
	if objective == "" {
		objective = defaultRedditObjective
	}
	canonical := strings.ToUpper(window)
	if !slices.Contains(attributionWindows, canonical) {
		return "", fmt.Errorf("attributionWindow %s is not one of %s", domain.CallerValue(window), strings.Join(attributionWindows, ", "))
	}
	// Matched exactly, as ResolveConversionEvent does, so an unknown objective is refused in the
	// objective check's own words.
	if _, known := redditObjectiveParams[objective]; !known {
		return "", fmt.Errorf("unsupported Reddit objective: %s", domain.CallerValue(objective))
	}
	if objective != "conversions" {
		return "", fmt.Errorf("attributionWindow applies only to objective \"conversions\"; objective %s does not take one, so omit attributionWindow or use objective \"conversions\"", domain.CallerValue(objective))
	}
	return canonical, nil
}

// trafficGoals are the optimization_goal values a traffic campaign may be created with (#942), from
// Reddit's optimization-goal enum (components_enums_optimization_goal, Ads API v3). The first is
// the traffic objective's default.
var trafficGoals = []string{"CLICKS"}

// trafficGoalLandingPage is in Reddit's enum, but no objective is documented to take it, and Reddit
// refused it on traffic with campaign budget optimization on and off (paused prod creates,
// 2026-12-29: "Optimization Goal is not valid for this campaign objective type", #1175). It has its
// own refusal, because the enum and older callers name it.
const trafficGoalLandingPage = "LANDING_PAGE_VISIT"

// TrafficGoals returns the accepted CampaignInput.TrafficGoal values, in a fixed order.
func TrafficGoals() []string { return slices.Clone(trafficGoals) }

// CheckTrafficGoalRefused refuses LANDING_PAGE_VISIT, whatever the objective (#1175). The dispatcher
// calls it before its deployment gate too, so nobody is told to turn on a flag that cannot help. Its
// error is a service-authored sentence.
func CheckTrafficGoalRefused(goal string) error {
	if strings.ToUpper(strings.TrimSpace(goal)) == trafficGoalLandingPage {
		return errors.New("trafficGoal LANDING_PAGE_VISIT is refused by Reddit on every traffic campaign; use CLICKS or omit the field")
	}
	return nil
}

// ResolveTrafficGoal validates a traffic goal against the objective it would be created with
// (resolved like CreateCampaign: empty is the default, conversions) and returns the value to send.
// An empty goal returns "" and no error: the objective's own goal stands. Its errors are
// service-authored sentences; a caller value appears only through domain.CallerValue.
func ResolveTrafficGoal(objective, goal string) (string, error) {
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return "", nil
	}
	if objective == "" {
		objective = defaultRedditObjective
	}
	canonical := strings.ToUpper(goal)
	// Before the objective check, whose "use objective traffic" would not help here.
	if err := CheckTrafficGoalRefused(goal); err != nil {
		return "", err
	}
	if !slices.Contains(trafficGoals, canonical) {
		return "", fmt.Errorf("trafficGoal %s is not one of %s", domain.CallerValue(goal), strings.Join(trafficGoals, ", "))
	}
	// Matched exactly, as ResolveConversionEvent does, so an unknown objective is refused in the
	// objective check's own words.
	if _, known := redditObjectiveParams[objective]; !known {
		return "", fmt.Errorf("unsupported Reddit objective: %s", domain.CallerValue(objective))
	}
	if objective != "traffic" {
		return "", fmt.Errorf("trafficGoal is the optimization goal of a traffic campaign; objective %s takes its own goal, so omit trafficGoal or use objective \"traffic\"", domain.CallerValue(objective))
	}
	return canonical, nil
}

// CountedConversionEvent is the pixel event a campaign created with objective and event optimises
// toward, the one whose conversions the metrics read counts (#857), resolved exactly as
// CreateCampaign resolves it: an empty objective is the default (conversions), and an omitted
// event is that objective's own goal (PURCHASE). A lead_generation campaign (#946) counts LEAD.
// "" when the campaign has no conversion event: any other objective, or a value CreateCampaign
// would have refused.
func CountedConversionEvent(objective, event string) string {
	if objective == "" {
		objective = defaultRedditObjective
	}
	// A lead generation campaign (#946) optimizes toward, and counts, the pixel's LEAD event.
	if objective == "lead_generation" {
		return redditObjectiveParams[objective].optimizationGoal
	}
	if objective != "conversions" {
		return ""
	}
	resolved, err := ResolveConversionEvent(objective, event)
	if err != nil {
		return ""
	}
	if resolved == "" {
		return redditObjectiveParams[objective].optimizationGoal
	}
	return resolved
}

// validVideoGoals is the set of concrete Reddit video optimization goals accepted
// for the "video_views" objective. Reddit has no bare "VIDEO_VIEWS" goal, so a
// video-view campaign must name a concrete goal.
var validVideoGoals = map[string]bool{
	"VIDEO_VIEW_6S":  true,
	"VIDEO_VIEW_15S": true,
}

// redditCTAs is the set of call_to_action button labels Reddit accepts on a
// promoted post, used only on the author-a-post path (CampaignInput.ImageURL).
// Keys are the UPPER-CASED form for case-insensitive caller lookup; values are
// Reddit's exact title-case label, which is what must be sent. Captured live
// from the Reddit Ads API v3 (POST /profiles/{id}/posts validation) on
// 2026-08-20 — Reddit rejects any value not in this set. Kept as a fixed set so
// a caller typo fails locally (before the pre-campaign post create) with a clear
// message rather than as an opaque 400. defaultRedditCTA must be a value here.
var redditCTAs = map[string]string{
	"APPLY NOW":      "Apply Now",
	"CONTACT US":     "Contact Us",
	"DOWNLOAD":       "Download",
	"GET A QUOTE":    "Get a Quote",
	"GET SHOWTIMES":  "Get Showtimes",
	"INSTALL":        "Install",
	"LEARN MORE":     "Learn More",
	"ORDER NOW":      "Order Now",
	"PLAY NOW":       "Play Now",
	"PRE-ORDER NOW":  "Pre-order Now",
	"SEE MENU":       "See Menu",
	"SHOP NOW":       "Shop Now",
	"SIGN UP":        "Sign Up",
	"VIEW MORE":      "View More",
	"WATCH NOW":      "Watch Now",
	"BOOK NOW":       "Book Now",
	"BUY TICKETS":    "Buy Tickets",
	"GET DIRECTIONS": "Get Directions",
	"LISTEN NOW":     "Listen Now",
	"READ MORE":      "Read More",
	"SUBSCRIBE":      "Subscribe",
	"VISIT STORE":    "Visit Store",
	"DONATE NOW":     "Donate Now",
	"REMIND ME":      "Remind Me",
}

var redditObjectiveLabels = map[string]string{
	"awareness":       "Awareness",
	"traffic":         "Traffic",
	"conversions":     "Conversions",
	"video_views":     "Video Views",
	"lead_generation": "Lead Generation",
}

// ---------------------------------------------------------------------------
// Auth: token refresh with expiry buffer
// ---------------------------------------------------------------------------

// tokenResponse is the OAuth access-token endpoint payload.
type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

// invalidateAccessToken drops the cached token so the NEXT refreshToken mints a fresh one.
//
// It exists because a token's ADVERTISED expiry is not the only way it stops working. A
// revoked, rotated, or server-side-invalidated token keeps its expires_in, so the fast path
// in refreshToken goes on serving it long after the platform started rejecting it. Nothing
// else ever clears the cache, so without this the client is stuck for the remainder of that
// advertised lifetime.
//
// This became reachable when the dispatcher started CACHING clients across operations
// (internal/dispatch/reddit.go). A client rebuilt per operation began with an empty cache, so
// one rejection cost one failure; a cached client re-presents the same rejected token to every
// later call. On a dispatch path that spends money, that is a stuck campaign rather than a
// transient error.
//
// It clears the EXPIRY as well as the token. Zeroing only cachedToken would leave the fast
// path's `c.cachedToken != ""` test doing the work alone; clearing both makes the cache empty
// by either condition, so a future edit to that test cannot silently resurrect the token.
//
// It also covers a refresh that is still ON THE NETWORK when the 401 lands (#180). That flight
// carries no token yet, so there is nothing on it to compare; instead the presented token is
// recorded on the flight, and the leader drops its result if the exchange comes back holding
// that same value (an authorization server may re-issue a still-unexpired access token). The
// leader writes the cache, sets inflight.token and tears the flight down in ONE critical
// section with that check, and fetchToken no longer writes the cache on its own, so there is
// no moment at which a token is visible on the fast path but not yet subject to the check.
// Without this, the rejected value was re-cached with a fresh lifetime and handed to every
// waiter, and a cached client re-presented it until it expired.
//
// A published flight already carrying a MATCHING token is blanked and unpublished too. That
// arm is not reachable on the current leader path -- the token is set in the same lock hold
// that unpublishes the flight -- and is kept as defence-in-depth should that critical section
// ever be split; its test binds it.
func (c *Client) invalidateAccessToken(presented string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Compare-and-clear. The cache may already hold a NEWER token than the one this 401
	// answered: with a shared client, request A can leave carrying tok_1, request B can
	// refresh and cache tok_2, and A's late 401 then arrives describing tok_1. An
	// unconditional clear would evict tok_2 — a token nothing rejected — and a burst of
	// late responses would drive serial re-exchanges, defeating the single-flight
	// coalescing this client already has.
	//
	// Clearing only on a match makes the operation idempotent and self-limiting: the
	// rejected token is dropped exactly once, and every later 401 naming it is a no-op
	// because the cache has already moved on.
	if presented == "" {
		return
	}

	// A refresh still on the network may come back holding this very value. Record the
	// rejection on the flight; the leader checks it atomically with caching and publishing.
	// This is deliberately INDEPENDENT of the cache comparison below: the cache may already
	// have been cleared by an earlier 401 for the same token, and that is exactly when a
	// refresh is in flight.
	if c.inflight != nil {
		if c.inflight.rejected == nil {
			c.inflight.rejected = make(map[string]struct{})
		}
		c.inflight.rejected[presented] = struct{}{}
	}

	// A published flight that already carries this exact token is poisoned too. Not reachable
	// on the current leader path (the token is set in the same lock hold that unpublishes the
	// flight); retained as defence-in-depth. It stays as SELECTIVE as the cache clear --
	// matching on the token's identity -- so the ABA over-invalidation described above is not
	// reintroduced. The token is blanked rather than an error being set: waiters treat an
	// empty token as a miss and re-lead a fresh exchange.
	if c.inflight != nil && c.inflight.token == presented {
		c.inflight.token = ""
		// UNPUBLISH the poisoned flight as well as blanking it. Blanking alone is not
		// enough: a waiter that re-leads would find this same flight still on c.inflight,
		// rejoin it, read the blank again and recurse without bound (a stack overflow, not
		// a retry). Detaching it means the next caller finds no flight and starts a
		// genuinely NEW exchange.
		//
		// Dropping the pointer is safe: done is closed exactly once by the leader that owns
		// this value, and it still holds its own local reference, so unpublishing here
		// cannot double-close or strand an existing waiter — waiters already blocked on
		// done are released as normal and then take the poisoned arm themselves.
		c.inflight = nil
	}

	if c.cachedToken != presented {
		return
	}
	c.cachedToken = ""
	c.tokenExpireAt = time.Time{}
}

// errTokenContextAlreadyDone marks a context that was ALREADY done when a token acquisition began — the
// caller's deadline had passed or its context was cancelled before this client reached for a
// token, so nothing was built, dialled or sent. It exists for the probe's metrics arm alone:
// ProbeNotSent has to be able to say "no request left this process", and a bare ctx.Err() is
// indistinguishable from a cancellation that landed mid-flight, after bytes were already on
// the wire. Left unmarked, a caller cancelled before the first byte was charged to the
// provider as an upstream error sample — this deployment's own cancellation rendered as a
// platform fault on the one series that is supposed to mean the platform.
//
// It is attached at THAT check and nowhere else. The waiter select further down returns
// ctx.Err() too, but by then a detached refresh may be in flight and may already have reached
// the platform, so the same claim would be false. An unmarked context error therefore keeps
// ProbeNotSent's default of false and still records a sample, which is the cheap direction.
// It wraps the context error rather than replacing it, so errors.Is(err, context.Canceled)
// and context.DeadlineExceeded keep answering for every existing caller.
var errTokenContextAlreadyDone = errors.New("reddit: the caller context was already done before any token request")

// refreshToken returns a cached access token when it is still valid past the
// expiry buffer, otherwise it requests a new one. Mirrors refreshRedditToken.
//
// Concurrent refreshes are coalesced with a shared-result single-flight so a
// cold start or an expiry burst fires exactly one upstream token request whose
// exact outcome (token AND error) is shared by all current waiters, rather than
// one refresh per in-flight campaign call (which would amplify rate-limit
// pressure). A failed refresh therefore fails all of its current waiters at
// once instead of each of them re-leading a fresh refresh in series. Crucially,
// the lock is NOT held across the network call: the fast path reads the cache
// under a brief lock, and every waiter (leader included) selects on ctx.Done()
// so it can still return promptly with its own context error instead of blocking
// on the shared request indefinitely.
func (c *Client) refreshToken(ctx context.Context) (string, error) {
	// Bail out early if the caller's context is already done, so a cancelled
	// caller never triggers or joins a refresh.
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%w: %w", errTokenContextAlreadyDone, err)
	}

	c.mu.Lock()
	// Fast path: reuse the cached token while it remains valid past the buffer.
	if c.cachedToken != "" && c.now().Before(c.tokenExpireAt.Add(-redditTokenExpiryBuffer)) {
		token := c.cachedToken
		c.mu.Unlock()
		return token, nil
	}

	inflight := c.inflight
	if inflight == nil {
		// Become the leader: publish the shared result and kick off the fetch on a
		// bounded context detached from this caller's ctx, so one caller's
		// cancellation can't tear down a refresh other waiters depend on. No lock
		// is held across the network call.
		inflight = &tokenRefresh{done: make(chan struct{})}
		c.inflight = inflight
		// Detach from the caller's CANCELLATION (one caller's cancel must not tear
		// down a refresh other waiters depend on) but PRESERVE its request-scoped
		// VALUES via context.WithoutCancel, so an injected tracing/observability
		// transport can still correlate the token request with the campaign
		// operation. A fresh bounded timeout replaces the caller's deadline.
		refreshValuesCtx := context.WithoutCancel(ctx)
		if c.callerScopedRefresh {
			// A one-shot client: nothing outlives this caller to benefit from the
			// detach, so the refresh stays bounded by the caller's own deadline
			// rather than leaking past it. See WithCallerScopedTokenRefresh.
			refreshValuesCtx = ctx
		}
		go func() {
			fetchCtx, cancel := context.WithTimeout(refreshValuesCtx, redditRequestTimeout)
			token, expiry, err := c.fetchToken(fetchCtx)
			cancel()
			// Tagged so the async create job can report "the token refresh failed" without
			// rendering this error's text (issue #208). Error() and errors.Is are unchanged.
			err = domain.MarkTokenRefreshFailure(err)

			// Cache write, rejection check, publication and teardown are ONE critical
			// section (#180). A 401 that landed while the fetch was on the network recorded
			// its token on this flight; if the exchange came back holding that value it is
			// dropped here -- not cached, and published blank so every waiter re-leads --
			// before anyone can observe it. A flight that is no longer the published one
			// (unpublished by invalidateAccessToken's poison arm) still answers its own
			// waiters but does not write the cache: rejections since it was unpublished were
			// recorded on its successor, not on it.
			c.mu.Lock()
			if err == nil {
				if _, rejected := inflight.rejected[token]; rejected {
					token = ""
				} else if c.inflight == inflight {
					c.cachedToken = token
					c.tokenExpireAt = expiry
				}
			}
			inflight.token = token
			inflight.err = err
			// Compare-and-clear, for the same reason invalidateAccessToken uses one:
			// this flight may no longer be the published one. invalidateAccessToken
			// unpublishes a flight whose token a 401 rejected, after which a later
			// caller can publish a NEW flight. An unconditional nil here would erase
			// that newer flight, stranding its waiters on a pointer nobody will ever
			// complete. Only retract this flight if it is still the current one.
			if c.inflight == inflight {
				c.inflight = nil
			}
			close(inflight.done)
			c.mu.Unlock()
		}()
	}
	c.mu.Unlock()

	// Leader and followers alike wait on the shared result, selecting on their own
	// ctx so a cancelled caller returns promptly with its context error while the
	// detached fetch still completes and populates the shared result and cache for
	// the others. On failure, every current waiter gets the same error and none
	// re-leads a serial refresh.
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-inflight.done:
		if inflight.err == nil && inflight.token == "" {
			// The flight succeeded but its result was POISONED: a 401 rejected exactly
			// this value while the flight was in flight (see invalidateAccessToken).
			// Handing it back would return the token the platform just refused, which
			// is the leak the guard exists to close.
			//
			// An empty token is never an ordinary success — fetchToken rejects an
			// empty access_token — so this arm cannot fire on a healthy refresh.
			// Re-lead a fresh exchange instead. The leader has already cleared
			// c.inflight by the time done is closed, so the retry starts a NEW flight
			// rather than rejoining this one, and cannot loop on the poisoned result.
			return c.refreshToken(ctx)
		}
		return inflight.token, inflight.err
	}
}

// fetchToken performs the actual token exchange and returns the token with its
// expiry. It does NOT write the cache: the leader does that in the same critical
// section that checks the flight's rejections and publishes the result (#180). It
// is only ever invoked from the leader's detached refresh goroutine, so at most one
// call is in flight at a time.
func (c *Client) fetchToken(ctx context.Context) (string, time.Time, error) {
	credentials := base64.StdEncoding.EncodeToString([]byte(c.creds.ClientID + ":" + c.creds.ClientSecret))
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", c.creds.RefreshToken)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("reddit token refresh: build request: %w", err)
	}
	req.Header.Set("Authorization", "Basic "+credentials)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", redditUserAgent)

	// c.httpClient carries the package-wide no-follow CheckRedirect policy (see
	// noFollow's doc comment), so a redirect from the token endpoint surfaces here
	// as a 3xx status rather than being followed transparently. Reddit's token
	// endpoint does not redirect in practice; if a future split of the token client
	// onto its own *http.Client is ever introduced, carry the same policy forward.
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("reddit token refresh: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := readResponseBody(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Do NOT echo the OAuth response body: this request carried the client
		// id/secret and refresh token, and a token/proxy diagnostic body is
		// untrusted and may reflect credential material. Since CreateCampaign can
		// persist this error into Steps, expose only the status (and a body-read
		// failure), never the body itself.
		//
		// The status is CLASSIFIED as well as reported, because the two halves mean
		// opposite things to a connection test: a 4xx is Reddit evaluating this refresh
		// token and refusing it (revoked, expired, or issued against different
		// application credentials), a 5xx is Reddit's token endpoint being unable to
		// answer at all. See probe.go.
		//
		// 429 is a 4xx that does NOT belong on the refusal side, for the reason a rate
		// limit never does in this repo: it is Reddit declining to answer, not Reddit
		// answering — and /api/v1/access_token throttles routinely. Left in the rejected
		// arm it makes a throttled refresh say "the platform rejected your stored
		// credential" about a credential Reddit never evaluated, and
		// ErrCredentialRejected's godoc promise — that the refusal is permanent and
		// retrying re-sends it — would be false.
		// Everything below 500 that is not a 429 splits AGAIN, by whose fault it is.
		// Not every such status is Reddit evaluating the credential: a 3xx (the
		// no-follow policy above surfaces redirects here rather than following them),
		// a 404 or 405 (the endpoint moved), and RFC 6749's three REQUEST-shaped error
		// codes are all failures of what this service sent. Reported as credential
		// rejections they tell the operator to replace a credential Reddit never
		// looked at. classifyTokenRefusal reads only the allowlisted error CODE out of
		// the body and still renders nothing from it. A body that could not be read is
		// passed as nil, so classification falls back to the status alone.
		var tokenErr error
		switch {
		// 408 sits with 429 and the 5xx range for the same reason: the endpoint (or an
		// intermediary) gave up waiting for the request, so nothing evaluated the credential
		// and retrying the same refresh can succeed.
		case resp.StatusCode >= 500 ||
			resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusRequestTimeout:
			tokenErr = errTokenEndpointUnavailable
		case readErr != nil:
			tokenErr = classifyTokenRefusal(resp.StatusCode, nil)
		default:
			tokenErr = classifyTokenRefusal(resp.StatusCode, body)
		}
		if readErr != nil {
			return "", time.Time{}, fmt.Errorf("%w: reddit token refresh failed: HTTP %d (body read error: %v)", tokenErr, resp.StatusCode, readErr)
		}
		return "", time.Time{}, fmt.Errorf("%w: reddit token refresh failed: HTTP %d", tokenErr, resp.StatusCode)
	}
	if readErr != nil {
		return "", time.Time{}, fmt.Errorf("reddit token refresh: %w", readErr)
	}

	var data tokenResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return "", time.Time{}, fmt.Errorf("reddit token refresh: decode response: %w", err)
	}

	// Reject an empty/malformed token rather than caching garbage.
	if data.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("reddit token refresh: response contained an empty access token")
	}

	// Guard expires_in: a non-positive lifetime is malformed. Fall back to a
	// short default so a valid-but-lifetimeless token still works without
	// caching an already-expired entry.
	expiresIn := data.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = int64(redditFallbackTokenTTL.Seconds())
	}
	// Clamp an outsized expires_in before the seconds->Duration conversion:
	// time.Duration is int64 NANOSECONDS, so expires_in beyond ~9.2e9 seconds
	// would overflow time.Duration(expiresIn)*time.Second and wrap NEGATIVE,
	// producing a past expiry that forces a token refresh on every call. Cap it
	// to maxTokenTTLSeconds so `now + expiresIn*time.Second` can never overflow.
	if expiresIn > maxTokenTTLSeconds {
		expiresIn = maxTokenTTLSeconds
	}

	return data.AccessToken, c.now().Add(time.Duration(expiresIn) * time.Second), nil
}

// ---------------------------------------------------------------------------
// HTTP helper
// ---------------------------------------------------------------------------

// apiResponse is the common Reddit Ads API envelope: {"data": ..., "pagination": {...}}.
//
// Pagination is kept raw and read only by the callers that walk pages (the account
// monitor's campaign list and report reads — see monitor.go's nextPagePath). It used to be
// dropped here entirely, so a list read could not tell its last page from its first. A
// response without the key leaves it nil, which every reader treats as "single page".
type apiResponse struct {
	Data       json.RawMessage `json:"data"`
	Pagination json.RawMessage `json:"pagination"`
	// raw is the undecoded 2xx body the envelope was decoded FROM. Unexported, so encoding/json
	// neither fills nor emits it; set by requestWithThrottleRetryCounted. It exists for the
	// adoption read (GetCampaign), which must refuse an ENVELOPE that decodes with silent
	// substitution — `{"data":{A},"data":{B}}` is resolved last-wins into Data, so a guard over
	// Data alone never sees the duplicate. Every other caller ignores it.
	raw []byte
}

// apiError is returned by request() for a non-2xx Reddit Ads API response. It
// carries the HTTP status so callers can branch on it precisely (e.g. only retry
// an ad-group create WITHOUT communities on a 400 validation error, not on a
// 401/500 where the mutation may have committed and a retry could duplicate it)
// rather than string-matching the response body.
type apiError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
	// RateLimit is set on a 429 only: the response's rate-limit headers, numeric values only
	// (rateLimitHeaders). Unlike Body it is safe to log, and the account monitor does (#659).
	RateLimit map[string]string
	// Reason is the part of Reddit's structured error body that is safe to log and return
	// (#703): the error code and the names of the fields it refused, each held to an
	// identifier shape (safeErrorReason). No other message: Reddit's messages can echo request
	// values, a destination_url's secret query among them. The one exception is a refused enum
	// field's message, whole in a strict word shape or reduced to its plain words (#794,
	// enumFieldMessage). When the body lists no
	// usable field, the create fields its message mentions are named by our own names (#1173,
	// mentionedErrorFields). Empty when the body has none of these.
	Reason string
}

// redditErrorCodeRe and redditErrorFieldRe are the shapes a code and a field name must have to
// leave the process. A value of any other shape is dropped, not escaped, so a body that puts
// request material where a code or field name belongs adds nothing to the error.
var (
	redditErrorCodeRe  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,40}$`)
	redditErrorFieldRe = regexp.MustCompile(`^[A-Za-z0-9_.\[\]]{1,64}$`)
)

// redditErrorMaxFields caps the field names Reason lists, so one body cannot grow every error.
const redditErrorMaxFields = 8

// redditEnumErrorFields are the fields whose value is one of Reddit's own enums, never operator
// text or a URL, so Reddit's message about them cannot echo request material (#794). Only these
// fields' messages are kept, and only as far as enumFieldMessage allows: the optimization_goal
// refusal named the field and nothing else, and the next probe needs to know why.
var redditEnumErrorFields = map[string]bool{
	"objective":         true,
	"optimization_goal": true,
	"bid_strategy":      true,
	"bid_type":          true,
	"goal_type":         true,
}

// redditErrorReasonMaxLen is the longest reason domain.UpstreamReason admits (its backstop shape
// allows 600 characters); enum-field messages are added only within it (#794).
const redditErrorReasonMaxLen = 600

// redditErrorMessageRe is the shape a kept field message must have: words and the separators
// upstreamReasonRE admits, short. No '/', '?', '=', '@', quote or bracket, so a URL, query,
// key=value pair or quoted value never passes. A message of another shape is reduced to its plain
// words (enumFieldMessage).
var redditErrorMessageRe = regexp.MustCompile(`^[A-Za-z0-9_.,;: -]{1,160}$`)

// redditErrorMessageMaxLen is redditErrorMessageRe's length bound, applied to a reduced message too.
const redditErrorMessageMaxLen = 160

// redditErrorWordRe is a word kept from a message redditErrorMessageRe refuses: letters, inner
// underscores and hyphens, and a contraction's ending. No digits, so an id or a token is dropped.
var redditErrorWordRe = regexp.MustCompile(`^[A-Za-z]+(?:[_-][A-Za-z]+)*(?:['’][a-z]{1,2})?$`)

// redditErrorOmitted stands where enumFieldMessage dropped something, so a reader can tell the
// sentence is not whole.
const redditErrorOmitted = "..."

// enumFieldMessage returns what may be kept of Reddit's message about a refused enum field (#794).
// A message in redditErrorMessageRe's shape is kept as it is. Any other is reduced to its plain
// words (plainWords), cut at a whole word within redditErrorMessageMaxLen; one quote used to drop the
// whole message, and with it the only reason Reddit gives. redditErrorOmitted marks what was dropped
// or cut. A message holding '=' or '{' is dropped whole, since a value can stand apart from its key
// ("token = abc"). It answers "" when no word is left.
func enumFieldMessage(message string) string {
	message = strings.TrimSpace(message)
	if redditErrorMessageRe.MatchString(message) {
		return message
	}
	if strings.ContainsAny(message, "={") {
		return ""
	}
	var words []string
	kept := false
	for _, piece := range strings.Fields(message) {
		for _, word := range plainWords(piece) {
			if word == redditErrorOmitted && len(words) > 0 && words[len(words)-1] == redditErrorOmitted {
				continue
			}
			kept = kept || word != redditErrorOmitted
			words = append(words, word)
		}
	}
	if !kept {
		return ""
	}
	if whole := strings.Join(words, " "); len(whole) <= redditErrorMessageMaxLen {
		return whole
	}
	cut := ""
	for _, word := range words {
		next := strings.TrimSpace(cut + " " + word)
		if len(next)+1+len(redditErrorOmitted) > redditErrorMessageMaxLen {
			break
		}
		cut = next
	}
	if cut == "" || cut == redditErrorOmitted {
		return ""
	}
	return strings.TrimSuffix(cut, " "+redditErrorOmitted) + " " + redditErrorOmitted
}

// plainWords returns the plain words (redditErrorWordRe) of one whitespace-free piece of a message,
// without the punctuation around them, and redditErrorOmitted for each part that is not one. A list
// without spaces, "['PURCHASE','LEAD']", gives each of its values. A piece holding a character a URL
// or an address can have is never split, so no part of one is kept.
func plainWords(piece string) []string {
	piece = strings.Trim(piece, "\"'`‘’“”()[]<>.,;:!?")
	parts := []string{piece}
	if !redditErrorWordRe.MatchString(piece) && !strings.ContainsAny(piece, `/\@?&%#:`) {
		parts = strings.FieldsFunc(piece, func(r rune) bool { return strings.ContainsRune("\"'`‘’“”()[],;|", r) })
	}
	words := make([]string, 0, len(parts))
	for _, part := range parts {
		if !redditErrorWordRe.MatchString(part) {
			words = append(words, redditErrorOmitted)
			continue
		}
		words = append(words, strings.NewReplacer("'", "", "’", "").Replace(part))
	}
	return words
}

// redditMentionableFields are the create fields mentionedErrorFields looks for. Fixed names of this
// service's own, so naming one repeats nothing from the response.
var redditMentionableFields = []string{
	"is_campaign_budget_optimization", "view_through_conversion_type", "conversion_pixel_id",
	"optimization_goal", "bid_strategy", "bid_type", "bid_value", "goal_type", "goal_value",
	"start_time", "end_time", "spend_cap", "schedule", "objective", "targeting",
}

// mentionedErrorFields returns the create fields an error message names, in the list's order. It
// serves a refusal that lists no fields (#1173), where the code alone explains nothing. Only our
// own names come back, never the message, which can echo request values. Spaces and case are
// ignored, so "Start time" counts as start_time.
func mentionedErrorFields(message string) []string {
	normalized := strings.ReplaceAll(strings.ToLower(message), " ", "_")
	var named []string
	for _, f := range redditMentionableFields {
		if strings.Contains(normalized, f) {
			named = append(named, f)
			if len(named) == redditErrorMaxFields {
				break
			}
		}
	}
	return named
}

// safeErrorReason reads Reddit's error envelope, {"error":{"code":400,"message":"…",
// "fields":[{"field":"bid_strategy","message":"…"}]}}, and keeps only the code and the field
// names that pass their shape, in body order without duplicates, then the message of each
// refused enum field (redditEnumErrorFields), as far as enumFieldMessage keeps it, as
// "<field>: <message>" (#794). When the body lists no usable field, it adds the create fields the
// top-level message mentions, by our own names (mentionedErrorFields). It answers "" for a body that
// is not that envelope, or that names none of these.
func safeErrorReason(body string) string {
	var parsed struct {
		Error struct {
			Code    json.RawMessage `json:"code"`
			Message json.RawMessage `json:"message"`
			Fields  []struct {
				Field   string `json:"field"`
				Message string `json:"message"`
			} `json:"fields"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		return ""
	}
	var parts []string
	// Only a JSON number or string is a code. null, true and false are identifier-shaped too,
	// and would otherwise render as "reddit error code null".
	code := strings.TrimSpace(string(parsed.Error.Code))
	switch code {
	case "null", "true", "false":
		code = ""
	}
	if unq, err := strconv.Unquote(code); err == nil {
		code = strings.TrimSpace(unq)
	}
	if redditErrorCodeRe.MatchString(code) {
		parts = append(parts, "reddit error code "+code)
	}
	seen := map[string]bool{}
	var fields, messages []string
	for _, f := range parsed.Error.Fields {
		name := strings.TrimSpace(f.Field)
		if seen[name] || !redditErrorFieldRe.MatchString(name) {
			continue
		}
		seen[name] = true
		fields = append(fields, name)
		if msg := enumFieldMessage(f.Message); redditEnumErrorFields[name] && msg != "" {
			messages = append(messages, name+": "+msg)
		}
		if len(fields) == redditErrorMaxFields {
			break
		}
	}
	if len(fields) > 0 {
		parts = append(parts, "refused fields: "+strings.Join(fields, ", "))
	} else {
		// Decoded apart from the envelope, so a message that is not a string costs only itself.
		var message string
		if json.Unmarshal(parsed.Error.Message, &message) == nil {
			if mentioned := mentionedErrorFields(message); len(mentioned) > 0 {
				parts = append(parts, "message mentions: "+strings.Join(mentioned, ", "))
			}
		}
	}
	// A message is added only while the whole reason stays within redditErrorReasonMaxLen:
	// domain.UpstreamReason drops a longer reason whole, field names included.
	reason := strings.Join(parts, "; ")
	for _, m := range messages {
		next := m
		if reason != "" {
			next = reason + "; " + m
		}
		if len(next) > redditErrorReasonMaxLen {
			break
		}
		reason = next
	}
	return reason
}

// UpstreamStatus implements domain.UpstreamStatusCarrier: the HTTP status the platform
// answered with, and nothing else from the response — so the async create job can report it
// (issue #208) without any path that could reach the body.
func (e *apiError) UpstreamStatus() int { return e.StatusCode }

// UpstreamReason implements domain.UpstreamReasonCarrier with Reason, so the async create job can
// say which field Reddit refused (#703) without any path that could reach the body.
func (e *apiError) UpstreamReason() string { return e.Reason }

func (e *apiError) Error() string {
	// Deliberately DO NOT include e.Body: the upstream response body is untrusted
	// and can reflect request material (e.g. the click_url's secret query, or a
	// bearer token in a proxy diagnostic). Body is retained on the struct for
	// internal classification (e.g. the "invalid communities" 400 match) but is
	// never surfaced when the error is stringified into Steps / returned to a
	// caller / logged. Report only the method, path, and status, plus Reason, which holds
	// only identifier-shaped values taken from the body (#703) and, for a refused enum field, a
	// message as far as enumFieldMessage keeps it (#794).
	if e.Reason != "" {
		return fmt.Sprintf("reddit API %s %s -> %d (%s)", e.Method, e.Path, e.StatusCode, e.Reason)
	}
	return fmt.Sprintf("reddit API %s %s -> %d", e.Method, e.Path, e.StatusCode)
}

// transportError wraps a failure of the HTTP round-trip itself (httpClient.Do)
// that is NOT PROVEN pre-send: the request MAY have been sent (e.g. a mid-flight
// read failure, a Do-time context error, OR a TLS error, which can surface either
// during the handshake before bytes are written or later while reading a
// response), so the server may or may not have processed it — the outcome is
// AMBIGUOUS. This is distinct from a proven pre-send failure (token refresh, body
// encode, request build, or a DNS/connect-time dial error via isPreSendDialError),
// where the request definitely never reached the server and a mutation definitely
// did not happen. Callers use it to decide whether a failed create is "may exist"
// (ambiguous) vs "not created".
type transportError struct {
	Method string
	Path   string
	Err    error
}

func (e *transportError) Error() string {
	return fmt.Sprintf("reddit API %s %s: %v", e.Method, e.Path, e.Err)
}
func (e *transportError) Unwrap() error { return e.Err }

// errUndecodable2xxResponse marks a 2xx response whose body was read but is not valid JSON for
// the envelope. It is always wrapped in a transportError (see requestWithThrottleRetryCounted);
// its text is the prefix that error has always carried.
var errUndecodable2xxResponse = errors.New("decode 2xx response")

// createOutcomeAmbiguous reports whether a failed mutating request MAY have been
// applied by Reddit despite the error — i.e. the request plausibly reached the
// server and its outcome is unknowable. It is the single source of truth shared
// by the campaign, ad-group, and ad create paths so they classify identically:
//   - transportError: a Do failure that is NOT PROVEN pre-send (see
//     isPreSendDialError — only a DNS or connect-time dial failure is NOT wrapped
//     as transportError, so it never reaches here; every TLS error and any other
//     unclassified Do error IS wrapped and so is treated as ambiguous), so the
//     request MAY have been sent and received. This is ALSO the path a context
//     cancellation/deadline from the in-flight Do takes: the per-attempt timeout
//     wraps the whole round trip, so a ctx error can fire after the POST reached
//     Reddit, and request() wraps it as transportError so it is treated as
//     ambiguous (UNCONFIRMED), never definitely-failed;
//   - apiError with a 5xx status: Reddit received it and may have committed the
//     mutation before erroring.
//   - apiError with a 3xx status on a MUTATING method: redirects are disabled, so
//     a 3xx surfaces as an apiError (see NewClient's noFollow policy). Receiving a
//     3xx proves the mutating request REACHED a responder, but does NOT prove no
//     resource was committed before the redirect, so it is UNCONFIRMED. A 3xx on a
//     GET carries no create and is NOT ambiguous.
//
// A definite 4xx OTHER THAN 429 (Reddit rejected it on the merits), a 3xx on a
// non-mutating method, or any pre-send failure (token refresh, body encode/build,
// a pre-connect DNS/dial failure, or a caller-cancel that surfaces raw BEFORE the
// POST — e.g. from refreshToken), means NOT applied → returns false so the caller
// returns a clean (nil, err) / "failed" rather than "may exist".
//
// 429 is the exception and is treated as AMBIGUOUS: reaching the classifier means
// the bounded retry was exhausted, and a shed request says nothing about whether
// the mutation committed first. See the branch below.
func createOutcomeAmbiguous(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	if ae.StatusCode >= 500 {
		return true
	}
	// 429 is the one 4xx that is NOT a semantic rejection: Reddit received the request and shed
	// it, which says nothing about whether the mutation committed first. Without this branch a
	// throttle classified as DEFINITELY NOT APPLIED, so a caller retried a create that may
	// already have run and duplicated a campaign that spends real budget.
	//
	// Two paths arrive here and both are unconfirmed. An idempotent call reaches it with the
	// bounded retry EXHAUSTED. A non-idempotent create reaches it on the FIRST 429, because
	// requestNoThrottleRetry does not retry at all — the retry is what would duplicate. The
	// classification is the same either way, so this must not be written as "exhausted only".
	//
	// Deliberately NOT gated on the method, matching the Meta client: a throttled name LOOKUP
	// confirms no absence either, and a caller told "not found" on the strength of one would
	// create a second campaign for an event that already has one.
	//
	// This is the same hazard the over-cap abort and the cancelled backoff sleep carry — all
	// three follow a 429 — so all three now answer the same way.
	if ae.StatusCode == http.StatusTooManyRequests {
		return true
	}
	// A 3xx on a mutating request reached a responder and may have committed a
	// resource before redirecting — UNCONFIRMED. A 3xx on a GET is not a create.
	return ae.StatusCode >= 300 && ae.StatusCode < 400 && isMutatingMethod(ae.Method)
}

// IsOutcomeUnconfirmed reports whether a mutating-request error (e.g. from
// UpdateCampaignStatus) leaves the outcome UNKNOWABLE — the request may have been applied
// upstream even though it errored (a transportError, a 5xx, or a 3xx on a mutating method).
// A definite 4xx or a proven pre-send failure returns false (the change was NOT applied). It
// exposes the same classifier the create paths use so callers can distinguish "the platform
// may already reflect the change, verify before retry" from "definitely not applied".
//
// It also honors any error reporting Unconfirmed() bool via the behavioral interface — a
// partialCascadeError (campaign PATCHed, a child PATCH then failed) is partially applied and
// must be treated as unconfirmed even though its underlying child error might be a definite 4xx.
func IsOutcomeUnconfirmed(err error) bool {
	var u interface{ Unconfirmed() bool }
	if errors.As(err, &u) && u.Unconfirmed() {
		return true
	}
	// A write that failed its ownership read (verifyEntityAccount) sent nothing, so the outcome
	// is definite even when the read itself failed with a transport error or a 5xx.
	var pre *preWriteReadError
	if errors.As(err, &pre) {
		return false
	}
	return createOutcomeAmbiguous(err)
}

// isMutatingMethod reports whether an HTTP method can create/modify a resource
// (POST/PUT/PATCH/DELETE). Used to decide whether a 3xx response is a possible
// (UNCONFIRMED) create vs a harmless GET redirect.
func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// isPreSendDialError reports whether a httpClient.Do error clearly happened
// BEFORE any request bytes could have reached the server, so the request was NOT
// sent and must NOT be treated as an ambiguous "may exist" transportError. It
// covers ONLY failures that PROVE no request body was transmitted:
//   - DNS resolution failure (the host never resolved);
//   - connection refused / no route / network unreachable (never connected).
//
// No TLS error is treated as pre-send, matching the merged Meta client
// (internal/platform/meta). A TLS error is not a reliable pre-send proof for an
// arbitrary caller-supplied transport: a custom transport can enable TLS
// renegotiation, and a wrapping/retrying RoundTripper can surface a
// CertificateVerificationError (or a RecordHeaderError) while READING THE RESPONSE
// after forwarding the POST. Treating either as pre-send could report a
// possibly-created paid resource as definitely absent, duplicating it on retry.
// So all TLS failures fall through to the transportError wrapping in request(),
// which createOutcomeAmbiguous treats as ambiguous (UNCONFIRMED) — the safe
// classification. (Redirect following is still force-disabled on every client in
// NewClient, which keeps 3xx handling well-defined; it is no longer relied on to
// make any TLS error a pre-send proof.)
//
// A context cancellation/deadline is deliberately NOT treated as pre-send here:
// the per-attempt attemptCtx wraps the ENTIRE round trip (send + response read),
// so a context.Canceled/DeadlineExceeded surfacing from Do can fire AFTER the
// POST body already reached Reddit (Reddit may have created the resource; we
// just never read the response). Classifying that as pre-send would let a caller
// treat a possibly-created campaign as definitely-failed and retry, risking a
// double-create. Such ctx errors therefore fall through to the transportError
// wrapping in request(), which createOutcomeAmbiguous treats as ambiguous
// (UNCONFIRMED) — never FAILED. A genuine caller-cancel before any POST is still
// handled precisely by the ctx.Err() checks in the create path.
//
// A failure AFTER a connection is established and bytes were sent (mid-flight
// timeout, unexpected EOF on the response) is genuinely ambiguous and IS wrapped
// as transportError.
func isPreSendDialError(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH)
}

// request performs an authenticated Reddit Ads API call, sanitizing the path
// segments and honoring ctx. Mirrors redditRequest.
//
// An HTTP 429 (rate-limited) response is retried up to retryMax times with a
// bounded backoff, mirroring the Meta/Twitter clients: CreateCampaign issues
// several sequential Reddit API calls that can trip Reddit's per-account rate
// limits mid-flow. The wait honors Reddit's Retry-After header when present
// (delay-seconds or HTTP-date), else falls back to exponential
// retryBaseDelay*2^attempt, in both cases clamped to maxRetryWait. If a
// server-declared reset exceeds maxRetryWait, the request aborts with the
// rate-limit error rather than sleeping past the point of usefulness. A 429 is
// retried for IDEMPOTENT calls: Reddit sheds a throttled request, so a retry is
// worth making where repeating it cannot create a second object. Non-idempotent
// POST creates go through requestNoThrottleRetry instead and are NOT retried on a
// 429 — repeating one is how a throttle turns into a duplicate paid campaign.
//
// A 429 is NOT proof that nothing was created. Reddit does not say whether it shed
// the request before or after processing, so once the bounded retry is exhausted
// (or the backoff is cancelled, or the declared reset is over cap) the outcome is
// UNCONFIRMED — createOutcomeAmbiguous reports true for it, and a caller must
// verify before retrying rather than assume a clean failure.
func (c *Client) request(ctx context.Context, method, path string, body any) (*apiResponse, error) {
	// Retries throttles. Every caller that CREATES must use requestNoThrottleRetry instead.
	return c.requestWithThrottleRetry(ctx, method, path, body, true)
}

// requestNoThrottleRetry issues a request that is NOT retried on a 429.
//
// For a CREATE, the automatic retry is itself the duplicate. Reddit does not say whether it shed
// a throttled request before or after processing, so a 429 on a create may already have made the
// campaign — and retrying it then makes a second one that spends real budget. Marking the
// exhausted outcome UNCONFIRMED (see createOutcomeAmbiguous) is not enough on its own: it
// describes the error the CALLER finally sees, while the retry has already run inside this
// method. Mirrors Meta, whose doCreate passes retryThrottle=false for the same reason.
//
// The trade is deliberate: a throttled create now fails sooner and is reported as unconfirmed
// for a human to verify, rather than being retried into a duplicate nobody asked for.
func (c *Client) requestNoThrottleRetry(ctx context.Context, method, path string, body any) (*apiResponse, error) {
	return c.requestWithThrottleRetry(ctx, method, path, body, false)
}

func (c *Client) requestWithThrottleRetry(ctx context.Context, method, path string, body any, retryThrottle bool) (*apiResponse, error) {
	return c.requestWithThrottleRetryCounted(ctx, method, path, body, retryThrottle, nil)
}

// requestCounted is request() that also reports how many attempts were answered with a 429 and
// retried. A mutation whose final answer follows a retried 429 cannot treat that answer as
// speaking for the earlier attempt — the 429'd attempt may have applied — so a caller that maps
// a definite refusal to "platform unchanged" needs the count (UpdateAdGroupBid). Every other
// caller keeps request() and its behaviour is unchanged.
func (c *Client) requestCounted(ctx context.Context, method, path string, body any) (*apiResponse, int, error) {
	var retries int
	resp, err := c.requestWithThrottleRetryCounted(ctx, method, path, body, true, &retries)
	return resp, retries, err
}

// requestWithThrottleRetryCounted is the request loop. retries, when non-nil, is incremented
// once per 429 that is backed off and retried.
func (c *Client) requestWithThrottleRetryCounted(ctx context.Context, method, path string, body any, retryThrottle bool, retries *int) (*apiResponse, error) {
	// Split any query string off before sanitizing: sanitizePath escapes each
	// PATH segment (turning a literal '?'/'=' into %3F/%3D), which would corrupt a
	// query. The query (built by the caller via url.Values.Encode) is already
	// percent-encoded, so it is re-appended verbatim after the sanitized path.
	rawPath, rawQuery, hasQuery := strings.Cut(path, "?")
	sanitized := sanitizePath(rawPath)
	if hasQuery {
		sanitized += "?" + rawQuery
	}
	fullURL := c.baseURL + sanitized

	// Marshal the body once; a fresh reader is created per attempt below since
	// bytes.NewReader is consumed by the first send.
	var encoded []byte
	if pre, ok := body.(preEncodedBody); ok {
		// Already-encoded JSON, sent byte for byte: json.Marshal would HTML-escape strings
		// inside it (see preEncodedBody).
		encoded = []byte(pre)
	} else if body != nil {
		var err error
		encoded, err = json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("reddit API %s %s: encode body: %w", method, path, err)
		}
	}

	// last429 holds the rate-limit headers of this call's most recent 429, non-nil once one has
	// been answered: a ledger refusal on a later retry is then reported as Reddit's 429 (#659).
	var last429 map[string]string
	for attempt := 0; attempt <= retryMax; attempt++ {
		// Refresh (cached/coalesced) each attempt so a token that expired between
		// retries is renewed. The reader is rebuilt every attempt because the
		// previous send consumed it.
		token, err := c.refreshToken(ctx)
		if err != nil {
			return nil, err
		}

		var reqBody io.Reader
		if encoded != nil {
			reqBody = bytes.NewReader(encoded)
		}

		req, err := http.NewRequestWithContext(ctx, method, fullURL, reqBody)
		if err != nil {
			return nil, fmt.Errorf("reddit API %s %s: build request: %w", method, path, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", redditUserAgent)

		// A reporting-operation attempt — every page, every 429 retry — takes a slot in the ad
		// account's reporting budget, shared by every replica (report_budget.go), and is not sent
		// without one — nor when the shared ledger cannot be asked (fail closed).
		// It is taken HERE, after the token refresh and the request build and immediately before
		// the send, so an attempt that fails before it could be sent spends no slot. Nothing has
		// been sent when this fails. Taken before the per-attempt deadline starts, so a wait for
		// a slot does not eat into the attempt's own timeout.
		releaseSlot, err := c.acquireReportSlot(ctx, rawPath)
		if err != nil {
			if last429 != nil {
				err = &throttledThenRefusedError{err: err, rateLimit: last429}
			}
			return nil, fmt.Errorf("reddit API %s %s: %w", method, path, err)
		}
		// Bound EACH attempt with a per-attempt context deadline, not just the
		// http.Client.Timeout: a WithHTTPClient override could supply a client with
		// no Timeout, and request() takes the caller ctx directly (which may be
		// context.Background()), so without this a create could hang indefinitely —
		// and redditWorstCaseCreateWait (which sizes the past-start buffer) assumes
		// every attempt is capped by redditRequestTimeout.
		attemptCtx, cancel := context.WithTimeout(ctx, redditRequestTimeout)
		req = req.WithContext(attemptCtx)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			cancel()
			// A Do error that clearly happened BEFORE the request could be sent (DNS
			// failure, connection refused, no route) means NOT sent — return it plain
			// so callers treat the create as "not applied". Every other Do error
			// (TLS handshake failure, mid-flight timeout, EOF) is not proven pre-send
			// / may have been sent: wrap it as transportError so callers treat the
			// create as "may exist".
			if isPreSendDialError(err) {
				// Proven NOT sent, so Reddit counted nothing: hand the reporting slot back, or
				// a DNS/connect outage would burn the account's budget on requests that never
				// left. Every other Do error may have been sent and keeps its slot.
				releaseSlot()
				return nil, fmt.Errorf("reddit API %s %s: %w", method, path, err)
			}
			return nil, &transportError{Method: method, Path: path, Err: err}
		}

		if resp.StatusCode == http.StatusUnauthorized {
			// Invalidated on the STATUS LINE, before the body is read. readResponseBody can
			// block until the per-attempt deadline on a slow or truncated 401, and for that
			// whole window every concurrent caller on this shared client keeps taking the
			// rejected token from refreshToken's fast path -- so the "next operation
			// re-mints" guarantee would be false exactly under the load that makes it
			// matter. Nothing below can change the verdict: a 401 is a 401 whether or not
			// its body arrives. Mirrors the google-ads and microsoft clients.
			c.invalidateAccessToken(token)
		}

		// A 429 with retries remaining: compute the wait and back off. The body is
		// drained (to EOF, up to maxResponseBody) and then closed before sleeping
		// so Go's transport can reuse the underlying TCP/TLS connection for the
		// retry -- closing without draining forces a fresh connection per retry,
		// which is exactly the wrong behavior while rate-limited. The LimitReader
		// keeps a hostile/oversized body from being read unbounded. On the final
		// attempt we fall through and surface the 429 as an ordinary non-2xx error
		// below rather than looping forever.
		if resp.StatusCode == http.StatusTooManyRequests && retryThrottle && attempt < retryMax {
			last429 = rateLimitHeaders(resp.Header)
			if last429 == nil {
				last429 = map[string]string{} // a 429 with no usable headers is still a 429
			}
			retryAfter, ok := c.parseRetryAfter(resp)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBody))
			_ = resp.Body.Close()
			cancel() // release the per-attempt deadline before backing off / retrying
			if ok {
				// The server declared a reset time. If it exceeds our cap, sleeping
				// would burn a retry without any chance of the window clearing, so
				// abort with the rate-limit error (mirrors Meta/Twitter). Report the
				// RAW Retry-After header, not the parsed duration: parseRetryAfter
				// clamps an over-cap value to a maxRetryWait+1s sentinel, so printing
				// the duration would misreport (e.g. a 3600s reset as "1m1s").
				if retryAfter > maxRetryWait {
					// Typed, not a plain fmt.Errorf: this abort follows a 429, which proves
					// Reddit received the request. A plain error matches nothing
					// createOutcomeAmbiguous keys on, so an abort here would report a
					// possibly-committed mutation as definitely-failed. Reachable rather than
					// defensive — it fires whenever Reddit declares a reset longer than the cap.
					return nil, &transportError{
						Method: method,
						Path:   path,
						Err:    fmt.Errorf("429: rate-limit reset (Retry-After: %s) exceeds max wait %s; aborting", resp.Header.Get("Retry-After"), maxRetryWait),
					}
				}
				if c.onRetrySleep != nil {
					c.onRetrySleep()
				}
				if err := sleepCtx(ctx, retryAfter); err != nil {
					// A request HAS already been sent (the 429 proves Reddit received it), so a
					// cancellation or deadline while waiting to retry leaves the outcome AMBIGUOUS,
					// not "not applied". A bare ctx error matches neither transportError nor apiError,
					// so createOutcomeAmbiguous reports false and the caller is told a mutation that
					// may have committed definitely did not — and retries it, double-creating a
					// campaign that spends real budget. This is the same hazard the doc comment above
					// describes for the in-flight Do; it applies to the BACKOFF SLEEP too.
					return nil, &transportError{Method: method, Path: path, Err: err}
				}
				if retries != nil {
					*retries++
				}
				continue
			}
			// No usable header: exponential backoff clamped to the cap.
			wait := c.retryBaseDelay * time.Duration(1<<uint(attempt))
			if wait > maxRetryWait {
				wait = maxRetryWait
			}
			if c.onRetrySleep != nil {
				c.onRetrySleep()
			}
			if err := sleepCtx(ctx, wait); err != nil {
				// A request HAS already been sent (the 429 proves Reddit received it), so a
				// cancellation or deadline while waiting to retry leaves the outcome AMBIGUOUS,
				// not "not applied". A bare ctx error matches neither transportError nor apiError,
				// so createOutcomeAmbiguous reports false and the caller is told a mutation that
				// may have committed definitely did not — and retries it, double-creating a
				// campaign that spends real budget. This is the same hazard the doc comment above
				// describes for the in-flight Do; it applies to the BACKOFF SLEEP too.
				return nil, &transportError{Method: method, Path: path, Err: err}
			}
			if retries != nil {
				*retries++
			}
			continue
		}

		raw, readErr := readResponseBody(resp.Body)
		_ = resp.Body.Close()
		cancel() // body fully read; release the per-attempt deadline
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body := truncate(string(raw), redditErrBodyMaxRunes)
			if readErr != nil {
				body = fmt.Sprintf("%s (body read error: %v)", body, readErr)
			}
			ae := &apiError{Method: method, Path: path, StatusCode: resp.StatusCode, Body: body}
			if readErr == nil {
				ae.Reason = safeErrorReason(string(raw))
			}
			if resp.StatusCode == http.StatusTooManyRequests {
				ae.RateLimit = rateLimitHeaders(resp.Header)
			}
			return nil, ae
		}
		// A 2xx whose body can't be read or decoded means the mutation SUCCEEDED but
		// we can't parse the result — wrap as transportError so callers classify it
		// as ambiguous ("may exist"), not a clean not-created failure. (A caller
		// retry off a plain error could duplicate the resource.)
		if readErr != nil {
			return nil, &transportError{Method: method, Path: path, Err: fmt.Errorf("read 2xx response body: %w", readErr)}
		}

		var out apiResponse
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &out); err != nil {
				// errUndecodable2xxResponse inside the transportError: still ambiguous for every
				// mutating caller, while a reader (the account monitor's monitorFailureClass) can
				// tell "Reddit answered with something unparseable" from a failed round trip.
				return nil, &transportError{Method: method, Path: path, Err: fmt.Errorf("%w: %w", errUndecodable2xxResponse, err)}
			}
		}
		out.raw = raw
		return &out, nil
	}

	// Unreachable in practice: the loop returns the 429 as a non-2xx error on the
	// final attempt. Kept as a defensive backstop mirroring Meta/Twitter.
	return nil, fmt.Errorf("reddit API %s %s -> exhausted %d retries after 429s", method, path, retryMax)
}

// parseRetryAfter returns how long to wait before retrying a 429 and whether a
// usable header was found. Reddit sends Retry-After either as a delay in seconds
// or as an HTTP-date; both forms are honored (mirrors Meta's parseRetryAfter).
// A non-positive/overflowing delay, a past HTTP-date, or an absent header all
// return (0, false), signaling the caller to fall back to exponential backoff.
// The returned duration is never negative.
func (c *Client) parseRetryAfter(resp *http.Response) (time.Duration, bool) {
	v := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	// Delay-seconds form. ParseInt (not Atoi) so a non-numeric/overflowing
	// STRING is treated as unusable rather than silently wrapping.
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n > 0 {
			// Even a validly-parsed int64 seconds value can overflow when scaled
			// to nanoseconds: time.Duration(n)*time.Second wraps NEGATIVE for n
			// beyond ~9.2e9, which would slip past the caller's `> maxRetryWait`
			// abort and trigger an immediate retry. Guard the conversion: any n
			// STRICTLY ABOVE the max-wait ceiling (in seconds) already exceeds the
			// cap, so report a duration just over maxRetryWait (usable=true) and
			// let the caller's over-cap abort fire -- never perform the wrapping
			// multiply. A value EXACTLY at the cap (e.g. Retry-After: 60 with a 60s
			// cap) is allowed and returned as-is, so it isn't spuriously aborted.
			if n > int64(maxRetryWait/time.Second) {
				return maxRetryWait + time.Second, true
			}
			return time.Duration(n) * time.Second, true
		}
		return 0, false
	}
	// HTTP-date form: the duration until that instant, relative to the injected
	// clock. A date already in the past is unusable.
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(c.now()); d > 0 {
			return d, true
		}
	}
	return 0, false
}

// sleepCtx waits for d, returning early with ctx.Err() if ctx is cancelled.
// Mirrors the Meta/Twitter clients' ctx-honoring sleep.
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

// sanitizePath re-encodes each path segment, mirroring the TS segment sanitizer.
func sanitizePath(path string) string {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		decoded, err := url.PathUnescape(s)
		if err != nil {
			decoded = s
		}
		segments[i] = url.PathEscape(decoded)
	}
	return strings.Join(segments, "/")
}

// ---------------------------------------------------------------------------
// Subreddit name -> ID resolution
// ---------------------------------------------------------------------------

// stripSubredditPrefix removes a leading "r/" prefix case-insensitively (so
// "R/golang", "r/golang", and "golang" all yield "golang"). The remainder is
// returned unchanged; the caller trims surrounding whitespace.
func stripSubredditPrefix(s string) string {
	if len(s) >= 2 && (s[0] == 'r' || s[0] == 'R') && s[1] == '/' {
		return s[2:]
	}
	return s
}

// ---------------------------------------------------------------------------
// Campaign creation
// ---------------------------------------------------------------------------

// CreateCampaign creates a PAUSED Reddit campaign with a lifetime budget, an ad
// group with targeting, and (optionally) a promoted-post ad. It mirrors
// executeRedditCampaignCreation. Every step is recorded in the result's Steps.
//
// PARTIAL-RESULT CONTRACT: once the campaign POST succeeds, a subsequent
// AD-GROUP failure (or a caller-context cancellation mid-flow) returns BOTH a
// non-nil *CampaignResult (carrying the created, PAUSED campaign id and the
// steps completed so far) AND a non-nil error. This is deliberate so the
// orphaned paid resource is identifiable for cleanup/reconciliation. Callers
// MUST NOT follow the usual `if err != nil { return err }` pattern that discards
// the result: inspect the returned *CampaignResult (e.g. CampaignID) even when
// err != nil, or a retry may create a duplicate campaign. Before the campaign
// POST succeeds, a failure returns (nil, err) as usual.
//
// AD creation (the optional promoted post) is by contrast NON-fatal: the
// campaign and ad group already succeeded, so an ad-POST failure or an
// unconfirmed (no-id) ad returns a nil error with the degraded outcome recorded
// BOTH in Steps and, structurally, in CampaignResult.AdWarning (so a caller can
// detect it without parsing Steps, and can tell it apart from the valid
// no-PostURL case where AdCount is also 0). A caller-context cancellation during
// the ad POST is the exception — it is fatal and follows the partial-result rule
// above.
func (c *Client) CreateCampaign(ctx context.Context, in CampaignInput) (*CampaignResult, error) {
	result, err := c.createCampaign(ctx, in)
	if result != nil {
		// Recorded on every result, partial ones included, from the input the create ran with,
		// so the metrics read counts the event the campaign was created toward (#857) and not
		// whatever a later config edit says.
		result.ConversionEvent = CountedConversionEvent(in.Objective, in.ConversionEvent)
	}
	return result, err
}

// createCampaign is CreateCampaign's body.
func (c *Client) createCampaign(ctx context.Context, in CampaignInput) (*CampaignResult, error) {
	var steps []string

	// Validation.
	// EventName is required by the campaign-create contract and feeds the campaign
	// / ad-group / ad names + attribution. Reject an empty/whitespace value up
	// front (before any mutating call) so it can't create paid resources with an
	// empty name segment. Mirrors the meta/twitter clients.
	if strings.TrimSpace(in.EventName) == "" {
		return nil, domain.PreflightRefusalf("event name is required")
	}
	// Project must be the caller's canonical LFX slug — it is the Project segment
	// of the campaign name that the data pipeline joins on for foundation
	// attribution. Per the api-catalog contract this service must stamp it from
	// the authenticated project rather than trust free text, and it must NOT
	// silently default (a hardcoded default mis-attributes every non-TLF campaign
	// to the Linux Foundation). Reject an empty value before any network call,
	// mirroring the twitter/meta clients. Trim once so downstream name/attribution
	// consumers all see the same value.
	in.Project = strings.TrimSpace(in.Project)
	if in.Project == "" {
		return nil, domain.PreflightRefusalf("project is required: supply the canonical LFX project slug for the campaign name's Project segment")
	}
	// Normalize EventName in place too so the campaign name, ad-group/ad names,
	// and UTM fields all use the same trimmed value (a padded name otherwise
	// leaks into attribution, e.g. utm_term=-kubecon-).
	in.EventName = strings.TrimSpace(in.EventName)
	// Length-validate EventName and Project up front (by rune count): both are
	// folded into the campaign and ad-group names, and an over-long value would be
	// rejected by Reddit only at the ad-group POST — AFTER the campaign already
	// exists, orphaning it. Fail before any mutating call instead. The bounds leave
	// headroom for the fixed name-template segments within Reddit's name limit.
	if n := utf8.RuneCountInString(in.EventName); n > maxEventNameRunes {
		return nil, domain.PreflightRefusalf("event name is too long: %d characters (max %d)", n, maxEventNameRunes)
	}
	if n := utf8.RuneCountInString(in.Project); n > maxProjectRunes {
		return nil, domain.PreflightRefusalf("project is too long: %d characters (max %d)", n, maxProjectRunes)
	}
	switch {
	case math.IsNaN(in.BudgetUSD) || math.IsInf(in.BudgetUSD, 0) || in.BudgetUSD <= 0:
		return nil, domain.PreflightRefusalf("invalid budget: must be a positive number")
	case in.BudgetUSD > redditMaxBudgetUSD:
		return nil, domain.PreflightRefusalf("invalid budget: must be a finite value in (0, %.0f]", redditMaxBudgetUSD)
	}
	// A positive-but-tiny budget can still round to zero micro-dollars (e.g.
	// 0.0000001 USD), which would send goal_value: 0 to Reddit. Budgets are
	// rounded to the nearest micro-dollar (round-half-up), so the effective
	// floor is a value that rounds to at least one micro-dollar (>= 0.0000005
	// USD); reject anything below that.
	budgetMicros := toMicrodollars(in.BudgetUSD)
	if budgetMicros <= 0 {
		return nil, domain.PreflightRefusalf("invalid budget: %g USD rounds to zero micro-dollars; must round to at least one micro-dollar (>= 0.0000005 USD)", in.BudgetUSD)
	}
	// The budget's pacing (#549 gap 9), before any upstream call.
	goalType, err := ResolveBudgetGoalType(in.BudgetType)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	pacing := "lifetime"
	if goalType == GoalTypeDailySpend {
		pacing = "daily"
	}
	// Parse for calendar validity (rejects e.g. 2026-02-31), not just format.
	startDate, err := time.Parse("2006-01-02", in.StartDate)
	if err != nil {
		return nil, domain.PreflightRefusalf("invalid start date: %s -- expected a valid YYYY-MM-DD", domain.CallerValue(in.StartDate))
	}
	endDate, err := time.Parse("2006-01-02", in.EndDate)
	if err != nil {
		return nil, domain.PreflightRefusalf("invalid end date: %s -- expected a valid YYYY-MM-DD", domain.CallerValue(in.EndDate))
	}
	if !endDate.After(startDate) {
		return nil, domain.PreflightRefusalf("end date %s must be after start date %s", domain.CallerValue(in.EndDate), domain.CallerValue(in.StartDate))
	}

	// Validate the registration URL before any mutating call: it becomes the ad
	// destination, so an empty/malformed value would otherwise be sent to Reddit
	// (or embedded in a UTM URL) after paid resources already exist.
	if err := validateRegistrationURL(in.RegistrationURL); err != nil {
		return nil, err
	}
	// The display URL (#856), checked against every destination the authored post links to,
	// before any mutating call. An existing post (PostURL) is not changed, so it is refused there.
	if strings.TrimSpace(in.DisplayURL) != "" {
		if strings.TrimSpace(in.PostURL) != "" {
			return nil, domain.PreflightRefusalf("%s applies only to a post this service authors; omit it with postUrl, whose post is not changed", FieldDisplayURL)
		}
		var cards []string
		for _, card := range in.CarouselCards {
			cards = append(cards, card.DestinationURL)
		}
		if err := ValidateDisplayURL(in.DisplayURL, DisplayURLDestinations(in.RegistrationURL, cards)); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
	}

	// Validate the objective before any network round-trip, so an unsupported
	// objective fails fast rather than after the Step 1 account-verify call.
	objective := in.Objective
	if objective == "" {
		objective = defaultRedditObjective
	}
	objParams, objOK := redditObjectiveParams[objective]
	if !objOK {
		return nil, domain.PreflightRefusalf("unsupported Reddit objective: %s", domain.CallerValue(objective))
	}

	// Resolve the effective optimization goal. Most objectives carry a static goal
	// in objParams; "awareness" has none and sends none (#1191); "video_views" resolves it from VideoGoal because Reddit has no
	// bare "VIDEO_VIEWS" goal. Validate before any mutating call so a bad/empty
	// goal fails fast rather than after the campaign POST orphans a PAUSED campaign.
	optimizationGoal := objParams.optimizationGoal
	if objective == "video_views" {
		videoGoal := strings.ToUpper(strings.TrimSpace(in.VideoGoal))
		if !validVideoGoals[videoGoal] {
			return nil, domain.PreflightRefusalf("invalid video goal %s for objective video_views: must be one of VIDEO_VIEW_6S, VIDEO_VIEW_15S", domain.CallerValue(in.VideoGoal))
		}
		optimizationGoal = videoGoal
	}

	// The conversion event replaces the conversions objective's default goal (PURCHASE) on both the
	// campaign and the ad group — they share optimizationGoal, which CBO requires to match.
	// Validated before any mutating call, so a wrong event orphans nothing.
	if event, err := ResolveConversionEvent(objective, in.ConversionEvent); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	} else if event != "" {
		optimizationGoal = event
	}

	// The traffic goal replaces the traffic objective's default goal (CLICKS) on both the campaign
	// and the ad group, like the conversion event. Validated before any mutating call.
	if goal, err := ResolveTrafficGoal(objective, in.TrafficGoal); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	} else if goal != "" {
		optimizationGoal = goal
	}

	// The attribution window replaces the conversions objective's default on the campaign.
	// Validated before any mutating call, so a wrong window orphans nothing.
	viewThroughConversionType := objParams.viewThroughConversionType
	if window, err := ResolveAttributionWindow(objective, in.AttributionWindow); err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	} else if window != "" {
		viewThroughConversionType = window
	}

	// The bid type: the objective's, except CPV15 for a 15-second video goal when VideoCPV15 is set
	// (#882), or when the manual bid below is a CPV15 one.
	bidType := createBidType(objective, optimizationGoal, in.VideoCPV15)
	bidStrategy := "BIDLESS"
	var bidMicros int64
	if in.ManualCPCBid != 0 {
		// Traffic bids CPC, awareness CPM and a 15-second video goal CPV15, all only with campaign
		// budget optimization off, since MANUAL_BIDDING is an ad-group strategy (#881, #943,
		// manual_bid_types.go). Raised before the account-verify GET, so
		// operator-safe (issue #208).
		if err := CheckManualBidBudgets(in.AdGroupBudgets != nil); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		manualType, ok := ManualBidSupported(objective, in.VideoGoal, in.AdGroupBudgets != nil)
		if !ok {
			return nil, domain.WrapPreflightRefusal(manualBidUnsupported(objective))
		}
		micros, err := manualBidMicros(in.ManualCPCBid)
		if err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		if err := CheckManualBidRange(manualType, in.ManualCPCBid); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		bidType = manualType
		bidStrategy, bidMicros = BidStrategyManual, micros
	}
	// A target cost or cost cap (#880), validated before any mutating call. Under campaign budget
	// optimization its bid_value goes on the campaign only; the ad groups repeat the strategy.
	var campaignBidMicros int64
	if in.BidStrategy != "" || in.BidValue != 0 {
		if in.ManualCPCBid != 0 {
			return nil, domain.WrapPreflightRefusal(errors.New("a manual cost-per-click bid and a campaign bid strategy cannot both be set; choose one"))
		}
		strategy, micros, err := ResolveCampaignBidStrategy(objective, in.BidStrategy, in.BidValue)
		if err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		bidStrategy, campaignBidMicros = strategy, micros
	}

	// Per-ad-group budgets (#902): campaign budget optimization off. Their amounts, their keys
	// against the ad groups this create makes, and what CBO off cannot carry are all checked
	// before any upstream call; the daily floor is applied with the campaign's below.
	cboOff := in.AdGroupBudgets != nil
	var adGroupBudgetMicros adGroupBudgetPlan
	if cboOff {
		if err := CheckAdGroupBudgetsCompatible(strings.TrimSpace(in.AttributionWindow), len(in.Schedule), in.BidStrategy); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		plan, err := resolveAdGroupBudgets(*in.AdGroupBudgets, SplitsAdGroups(in.Subreddits, in.Keywords), in.BudgetUSD)
		if err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		adGroupBudgetMicros = plan
	}
	// The campaign spend cap (#902), before any upstream call.
	var spendCapMicros int64
	if in.SpendCap != 0 {
		micros, err := SpendCapMicros(in.SpendCap)
		if err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		if err := CheckSpendCapBudget(goalType, cboOff); err != nil {
			return nil, domain.WrapPreflightRefusal(err)
		}
		spendCapMicros = micros
	}

	// Validate/resolve the conversion pixel before any mutating call. A missing pixel would
	// otherwise create the campaign in Step 2 and then fail at ad-group creation, orphaning a
	// PAUSED campaign — so it is rejected up front and nothing is created.
	//
	// The pixel is required for EVERY objective, not only conversions.
	//
	// This previously gated on `objective == "conversions"`, matching the API documentation.
	// The live API disagrees: on 2026-08-13 a CLICKS/Traffic create against the LF account was
	// rejected with {"field":"conversion_pixel_id","message":"conversion_pixel_id is required"}
	// and accepted unchanged once the pixel was supplied. Every Reddit create from the UI
	// failed on this, because the docs-shaped gate meant no pixel was ever sent for the
	// objectives that turn out to need one.
	//
	// It is read from the ACCOUNT config, not from CampaignInput: the pixel identifies the
	// advertiser and is one per ad account, so per-campaign entry would make an account-level
	// constant something an operator can get wrong once per campaign. A per-campaign value is
	// still honoured when present so a caller can override, but the connection is the source.
	conversionPixelID := strings.TrimSpace(in.ConversionPixelID)
	if conversionPixelID == "" {
		conversionPixelID = strings.TrimSpace(c.account.ConversionPixelID)
	}
	if conversionPixelID == "" {
		// Refused BEFORE any upstream call: Reddit rejects this create, so sending it would
		// spend a round trip to learn what is already known. The message names the connection
		// because that is where the fix is -- not in the campaign the operator was editing.
		return nil, domain.PreflightRefusalf("reddit requires a conversion pixel id and none is configured: add it to this project's Reddit connection (Reddit Ads → Events Manager lists the account's pixel)")
	}

	// Custom audiences, before any mutating call: a bad list would otherwise fail the ad-group
	// create after the campaign exists, orphaning it.
	if msg := ValidateCustomAudienceIDs(in.CustomAudienceIDs, in.ExcludedCustomAudienceIDs); msg != "" {
		return nil, domain.PreflightRefusalf("%s", msg)
	}

	// Negative keywords (#901), before the tracker-domain read below, so a refused list sends no
	// request and a failed read cannot hide the refusal. They exclude within keyword targeting, so
	// they need keywords: without them there is no keyword ad group to carry them.
	if len(in.NegativeKeywords) > 0 && len(in.Keywords) == 0 {
		return nil, domain.PreflightRefusalf("negative keywords need keywords: reddit excludes keywords on the keyword ad group")
	}
	// With subreddits too, the create splits into a subreddit and a keyword ad group (#804), and
	// exclusions are per ad group: the subreddit one would keep serving on the excluded terms. The
	// after-create add refuses a split campaign for the same reason.
	if len(in.NegativeKeywords) > 0 && len(NormalizeSubreddits(in.Subreddits)) > 0 {
		return nil, domain.PreflightRefusalf("negative keywords cannot be set with subreddits: the subreddit ad group would keep serving on the excluded terms")
	}
	if n := len(in.NegativeKeywords); n > MaxExcludedKeywords {
		return nil, domain.PreflightRefusalf("%d negative keywords exceed Reddit's %d", n, MaxExcludedKeywords)
	}

	// Third-party trackers (#861), before any mutating call: their shape, then the domains
	// Reddit accepts (a read), so a tracker Reddit would refuse orphans nothing.
	eventTrackers, err := ValidateEventTrackers(in.EventTrackers)
	if err != nil {
		return nil, domain.WrapPreflightRefusal(err)
	}
	if len(eventTrackers) > 0 {
		domains, derr := c.readTrackerDomains(ctx)
		if derr != nil {
			return nil, fmt.Errorf("read third-party tracker domains: %w", derr)
		}
		if derr := checkEventTrackerDomains(eventTrackers, domains); derr != nil {
			return nil, domain.WrapPreflightRefusal(derr)
		}
	}
	in.EventTrackers = eventTrackers

	var validatedPostID string
	if in.PostURL != "" {
		id, err := extractRedditPostID(in.PostURL)
		if err != nil {
			return nil, err
		}
		validatedPostID = id
	}

	// Author-a-post path: when NO PostURL was supplied but an ImageURL is, this
	// client will AUTHOR a promoted (dark) image post itself before creating the
	// campaign (Step 1.5 below) and attach it as the ad's creative — the parity
	// path with the Google/Meta clients. Resolve and validate its inputs here,
	// before any mutating call, so a bad image URL / CTA / headline fails fast
	// rather than after paid resources exist. An explicit PostURL always wins:
	// ImageURL/CallToAction are ignored when PostURL is set.
	//
	// authorPost == false downstream means "do not author a post". authorImageURL is the
	// static ImageURL; with an ImageURLSource it stays empty until Step 1.5 obtains it.
	var (
		authorPost     bool
		authorImageURL string
		postHeadline   string
		postCTA        string
		// authorFailure is the outcome-table row of a non-fatal post-AUTHORING shortfall
		// (Step 1.5), nil when authoring succeeded or was not asked for. Its AdWarning seeds
		// adWarning at Step 4 so a "the caller asked for an ad and there is none" outcome is
		// a DEGRADED success, not a clean one.
		authorFailure *PromoOutcomeRow
	)
	hasVideo := in.VideoURLSource != nil || in.ThumbnailURLSource != nil
	// A CAROUSEL post (#661) is exclusive too: every card rule is checked here, before any
	// request, so a bad card creates nothing.
	hasCarousel := len(in.CarouselCards) > 0
	if hasCarousel {
		if err := validateCarouselInput(in); err != nil {
			return nil, err
		}
	}
	// A TEXT post (#1215) is exclusive too, and its body is checked here, before any request.
	hasText := in.TextBody != ""
	var textBody string
	if hasText {
		body, err := validateTextInput(in)
		if err != nil {
			return nil, err
		}
		textBody = body
	}
	if hasVideo {
		// A VIDEO post (#549) is all-or-nothing and exclusive: Reddit requires a thumbnail for
		// it, and an image or an existing post alongside would leave it ambiguous which
		// creative the caller meant. Refused before any request.
		if in.VideoURLSource == nil || in.ThumbnailURLSource == nil {
			return nil, domain.PreflightRefusalf("a Reddit video post needs both a video URL and a thumbnail URL")
		}
		if strings.TrimSpace(in.PostURL) != "" || strings.TrimSpace(in.ImageURL) != "" || in.ImageURLSource != nil {
			return nil, domain.PreflightRefusalf("a Reddit video post cannot be combined with a post URL or an image")
		}
	}
	if validatedPostID == "" && (strings.TrimSpace(in.ImageURL) != "" || in.ImageURLSource != nil || hasVideo || hasCarousel || hasText) {
		if in.ImageURLSource != nil && strings.TrimSpace(in.ImageURL) != "" {
			return nil, domain.PreflightRefusalf("supply ImageURL or ImageURLSource, not both")
		}
		if in.ImageURLSource == nil && !hasVideo && !hasCarousel && !hasText {
			imageURL := strings.TrimSpace(in.ImageURL)
			if err := validateImageURL(imageURL); err != nil {
				return nil, err
			}
			authorImageURL = imageURL
		}
		authorPost = true

		// Resolve the CTA (case-insensitive) to Reddit's exact title-case label.
		// Empty defaults to defaultRedditCTA; an unknown value is rejected up front
		// (before the post create) with the accepted set named.
		cta := strings.TrimSpace(in.CallToAction)
		if cta == "" {
			postCTA = defaultRedditCTA
		} else if canonical, ok := redditCTAs[strings.ToUpper(cta)]; ok {
			postCTA = canonical
		} else {
			return nil, domain.PreflightRefusalf("invalid Reddit call to action %s: must be one of %s", domain.CallerValue(in.CallToAction), redditCTAList())
		}

		// Headline: prefer the first ad variant's headline (already the operator's
		// creative copy), else fall back to the event name (always non-empty here).
		// Reddit requires a non-empty headline and caps it at maxRedditHeadlineRunes.
		postHeadline = in.EventName
		if len(in.Variants) > 0 && strings.TrimSpace(in.Variants[0].Headline) != "" {
			postHeadline = strings.TrimSpace(in.Variants[0].Headline)
		}
		if n := utf8.RuneCountInString(postHeadline); n > maxRedditHeadlineRunes {
			return nil, domain.PreflightRefusalf("promoted-post headline is too long: %d characters (max %d)", n, maxRedditHeadlineRunes)
		}
	}
	// One ad per variant (#549 gap 6): every variant's headline and the cap are checked here,
	// before any upstream call, so a bad variant orphans nothing.
	var variants *variantRun
	if AdPerVariantApplies(in) {
		headlines, err := ValidateAdVariants(in.Variants)
		if err != nil {
			return nil, err
		}
		variants = newVariantRun(headlines)
	}

	// Validate the account ID before any request path is built. It is
	// concatenated into request paths ("/ad_accounts/<id>/...") before
	// sanitizePath splits on "/", so an ID containing a slash would inject extra
	// path segments and ID values like "." or ".." could be reinterpreted by an
	// upstream server or proxy. A non-empty check is not enough; enforce a safe
	// charset up front. Reddit account IDs look like "t2_xxxxx" (alphanumeric +
	// underscore), so restrict to that charset.
	accountID := strings.TrimSpace(c.account.AccountID)
	if accountID == "" {
		return nil, domain.PreflightRefusalf("reddit account ID is required")
	}
	if !accountIDRe.MatchString(accountID) {
		return nil, domain.PreflightRefusalf("invalid reddit account ID %s: must contain only letters, digits, and underscores", domain.CallerValue(accountID))
	}
	label := c.account.Label
	if label == "" {
		label = accountID
	}

	// Normalize and validate geo targets BEFORE any mutating call. Reddit expects
	// ISO 3166-1 alpha-2 codes; a bad value like "USA" or "US/CA" would otherwise
	// pass local checks, create the campaign in Step 2, then fail at ad-group
	// creation — orphaning the campaign. Reject up front, naming the bad value, so
	// nothing is created. Empty/whitespace entries are skipped (not errors).
	geos := make([]string, 0, len(in.GeoTargets))
	for _, g := range in.GeoTargets {
		g = strings.ToUpper(strings.TrimSpace(g))
		if g == "" {
			continue
		}
		if !geoCodeRE.MatchString(g) || !iso3166Alpha2[g] {
			return nil, domain.PreflightRefusalf("invalid geo target %s: must be an ISO 3166-1 alpha-2 country code", domain.CallerValue(g))
		}
		geos = append(geos, g)
	}
	// Sub-country locations (#549 gap 11), refused before any mutating call with the rule set the
	// dispatcher's PreflightCreate applies. Set with no countries, they replace the US default.
	subCountry, err := NormalizeSubCountryGeoTargets(geos, in.ExcludedGeoTargets, in.SubCountryGeoTargets)
	if err != nil {
		return nil, domain.PreflightRefusalf("%s", err.Error())
	}
	if len(geos) == 0 && len(subCountry) == 0 {
		geos = []string{"US"}
	}
	// The campaign's Region segment comes from the first country nameregion lists (#726), or,
	// with no country, from the country of the first sub-country location.
	regionGeos := geos
	if len(regionGeos) == 0 {
		regionGeos = []string{subCountry[0].Country}
	}
	// geolocations is what the ad group targets: the countries, then the sub-country ids.
	geolocations := append(append([]string(nil), geos...), subCountryGeoIDs(subCountry)...)

	// The exclusions (#549), refused before any mutating call with the same rule set the
	// dispatcher's PreflightCreate applies, so a value that slipped past it still creates nothing.
	exclusions, err := NormalizeTargetingExclusions(in.Subreddits, in.GeoTargets, in.SubCountryGeoTargets, in.ExcludedSubreddits, in.ExcludedGeoTargets)
	if err != nil {
		return nil, domain.PreflightRefusalf("%s", err.Error())
	}
	// Sub-country exclusions (#865), the same way; their ids follow the countries in
	// excluded_geolocations.
	excludedSubCountry, err := NormalizeExcludedSubCountryGeoTargets(in.GeoTargets, in.SubCountryGeoTargets, in.ExcludedGeoTargets, in.ExcludedSubCountryGeoTargets)
	if err != nil {
		return nil, domain.PreflightRefusalf("%s", err.Error())
	}
	excludedGeolocations := append(append([]string(nil), exclusions.Geolocations...), subCountryGeoIDs(excludedSubCountry)...)
	// Placements, platforms and expansion (#549 gap 7), refused before any mutating call with the
	// rule set the dispatcher's PreflightCreate applies.
	placement, err := NormalizePlacementTargeting(in.Placements, in.Platforms, in.ExpandTargeting)
	if err != nil {
		return nil, domain.PreflightRefusalf("%s", err.Error())
	}
	// Gender, languages and dayparting (#549 gap 13), refused before any mutating call with the
	// rule set the dispatcher's PreflightCreate applies.
	demographic, err := NormalizeDemographicTargeting(in.Gender, in.Languages, in.Schedule)
	if err != nil {
		return nil, domain.PreflightRefusalf("%s", err.Error())
	}

	// Compose BOTH names (campaign + ad group) and validate their lengths. The per-field
	// EventName/Project bounds keep caller inputs sane, but the composed names also include
	// region/objective (campaign) and a "+"-joined geo list (ad group), and GeoTargets has no
	// count limit, so enough valid codes could push adGroupName past Reddit's limit.
	//
	// These run BEFORE Step 1's account-verify GET, not after it (issue #208): their inputs —
	// EventName, Project, `objective` and `geos` — are all settled above, and nothing the GET
	// returns feeds them, so a name Reddit would reject costs no upstream round trip. That
	// also makes them pre-send refusals in the PreflightRefusal sense, so the async job may
	// report the sentence verbatim. Both messages quote only rune counts this service computed;
	// no caller text is formatted in (a caller value would need domain.CallerValue).
	//
	// campaignName is also the handle an ambiguous partial carries when no id exists yet, so
	// composing it here serves both purposes.
	campaignName := buildRedditCampaignName(in, objective, nameregion.OfCodes(regionGeos))
	geoLabel := redditGeoLabel(geos, subCountry)
	adGroupName := fmt.Sprintf("Events | %s | %s | Intent | Communities + Keywords", replacePipes(in.EventName), geoLabel)
	if n := utf8.RuneCountInString(campaignName); n > redditMaxNameRunes {
		return nil, domain.PreflightRefusalf("composed campaign name is too long: %d characters (max %d)", n, redditMaxNameRunes)
	}
	if n := utf8.RuneCountInString(adGroupName); n > redditMaxNameRunes {
		return nil, domain.PreflightRefusalf("composed ad group name is too long: %d characters (max %d)", n, redditMaxNameRunes)
	}

	// The window check runs HERE, before Step 1's account-verify GET (issue #208).
	//
	// It used to sit just above the campaign POST, which was correct while the first mutating
	// call WAS that POST. Step 1.5 moved the first mutating call earlier, so the check moved
	// above Step 1.5 — with an ImageURL set it could otherwise return (nil, error) with a post
	// already authored upstream, and RedditDispatcher.Dispatch keys claim release on
	// `result == nil` alone, so a retry authored a duplicate. It then still ran after the
	// account-verify GET, so a window Reddit would reject cost a token exchange and a GET to
	// learn nothing, and its bare fmt.Errorf left the async job reporting the generic string.
	//
	// It is purely deterministic: its inputs are the caller's StartDate/EndDate (both already
	// parsed as YYYY-MM-DD above) and the clock, and it consumes nothing any request returns.
	// So it runs before ANY request and is a pre-send refusal in the PreflightRefusal sense.
	// Both instants it quotes are rendered by toRedditTimestamp from a parsed time.Time (the
	// end from the validated EndDate, the start from the clock), so the message carries no
	// caller text and is unchanged. The horizon is now taken before the account-verify GET
	// rather than after it; redditPastStartBuffer is sized with a 429-backoff term no create
	// can spend any more, which more than covers that one extra (retryable) GET.
	campaignEndTime := toISOTimestamp(in.EndDate)
	effectiveStart := toISOTimestamp(in.StartDate)
	// Nudge the start forward whenever it does not already clear the workflow HORIZON
	// (now + redditPastStartBuffer), not merely when it is already past: a start only a few
	// seconds/minutes ahead could slip into the past DURING account verification, the token
	// exchange, or a 429 retry, since this one timestamp is reused for the campaign and the
	// (possibly retried) ad-group POST. redditPastStartBuffer is sized (see its definition) to
	// cover that whole retryable campaign->ad-group workflow, so a start at/after now+buffer is
	// guaranteed to still be future when every request that reuses it is accepted; anything
	// earlier is nudged up to now+buffer.
	horizon := c.now().Add(redditPastStartBuffer)
	if startMs, ok := parseRedditTimestamp(effectiveStart); !ok || startMs.Before(horizon) {
		effectiveStart = toRedditTimestamp(horizon)
	}
	// After nudging a past start forward, the (unchanged) end could be at/before it; reject
	// rather than sending an invalid window.
	if sMs, ok1 := parseRedditTimestamp(effectiveStart); ok1 {
		if eMs, ok2 := parseRedditTimestamp(campaignEndTime); ok2 && !eMs.After(sMs) {
			return nil, domain.PreflightRefusalf("campaign end %s is not after the effective start %s (a past start date was nudged forward)", campaignEndTime, effectiveStart)
		}
		// Reddit's $5 daily minimum (#703), on the flight exactly as sent: Reddit answers a
		// budget under it with a bare 400 on the campaign POST, after the post is authored.
		if eMs, ok2 := parseRedditTimestamp(campaignEndTime); ok2 {
			if err := ValidateBudgetFloor(in.BudgetUSD, goalType, sMs, eMs); err != nil {
				return nil, domain.PreflightRefusalf("invalid budget: %s", err.Error())
			}
			// Under CBO off (#902) each ad group paces its own budget, so each clears the floor.
			if cboOff {
				if err := ValidateAdGroupBudgetFloors(*in.AdGroupBudgets, goalType, sMs, eMs); err != nil {
					return nil, domain.PreflightRefusalf("invalid budget: %s", err.Error())
				}
			}
		}
	}

	// Step 1: Verify account (non-fatal, mirrors TS try/catch). A verification
	// FAILURE is only a warning — but a CALLER context cancellation is fatal:
	// continuing would run the campaign POST under a dead ctx and then
	// mis-report an "unconfirmed, may exist" partial even though nothing was
	// created. Abort here on ctx cancellation, before any mutating call.
	if _, err := c.request(ctx, http.MethodGet, "/ad_accounts/"+accountID, nil); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("reddit campaign creation aborted during account verification: %w", ctxErr)
		}
		steps = append(steps, "Account verification warning: "+err.Error())
	} else {
		steps = append(steps, fmt.Sprintf("Account verified: %s (%s)", label, accountID))
	}

	// Step 1.5: Author the image post when the caller supplied an ImageURL instead
	// of a PostURL. This runs BEFORE the paid campaign create on purpose: the post
	// carries no spend of its own (only an ad backed by a campaign budget is
	// billed), so authoring it first means a post-create FAILURE degrades to a
	// no-ad campaign rather than orphaning a PAID resource.
	//
	// What is NOT claimed here, deliberately. An earlier version of this comment said
	// allow_comments:false marked the post "promoted-only" and kept it out of feeds.
	// That is two claims and they fail differently:
	//
	//   - allow_comments:false makes a post promoted-only: CONTRADICTED. Reddit
	//     documents the field as "whether comments are allowed on the post", and
	//     nothing else, on both the legacy and structured post endpoints. There is
	//     also a PATCH whose entire documented purpose is to modify allow_comments on
	//     an EXISTING post — if that flag governed dark status it would toggle a live
	//     ad between hidden and public.
	//   - the endpoint inherently creates promoted-only posts: NOT DOCUMENTED. Reddit
	//     is simply silent on feed distribution and profile visibility for posts made
	//     through the ads API; no visibility, publication or distribution field exists
	//     on the create body or on the GET that reads a post back. Unsupported is not
	//     disproven — but it is not something to rely on either.
	//
	// (Reddit's "promoted posts are only placed in feeds" wording belongs to the
	// SELF-SERVE promote-an-existing-post flow, a different product surface, and does
	// not transfer to the ads API.)
	//
	// The ordering argument does not need it. It rests on the billing asymmetry
	// above, which is what makes post-then-campaign strictly safer than the reverse.
	// Because visibility is UNKNOWN rather than known-benign, an unattached post is
	// treated as a stray to be REMOVED, not as a harmless orphan: every arm below
	// where a post may exist tells the operator to delete it if it is not attached
	// to an ad. That instruction is correct whether or not the post is distributed,
	// which is precisely why it belongs there while the question is open.
	//
	// That degraded outcome RESEMBLES the missing-PostURL state (both end with
	// AdCount == 0) but is NOT the same and must not be recorded as one: there the
	// caller never requested an ad, whereas here one WAS requested and does not
	// exist. So a failure sets authorFailure, which seeds adWarning in Step 4 and
	// makes the dispatch adapter persist `created_degraded`. Treating the two as
	// equivalent is what previously persisted an ad-less campaign as a clean
	// `created` — a terminal status, so idempotency then refused to re-dispatch it.
	//
	// A CALLER context cancellation is fatal (abort before any paid create),
	// mirroring the account-verify guard above. Any other failure is non-fatal:
	// leave validatedPostID empty so the campaign+ad group are still created and
	// Step 4 emits the manual-creation guidance. The failure Step reports ONLY the
	// HTTP status, never the error body — a reflective Reddit validation error can
	// echo the destination_url (which carries the caller's permitted secret-bearing
	// query params), and persisting it in Steps would leak those.
	if variants != nil {
		// One post per variant; the variant helper classifies each failure with the same
		// outcome table and stops only for a caller cancellation.
		if pr, err := c.authorVariantPosts(ctx, accountID, in, variants, postCTA, authorImageURL, &steps, campaignName); err != nil {
			return pr, err
		}
	} else if authorPost {
		// A late image URL is obtained HERE, immediately before the request that hands it to
		// Reddit, so nothing above (account verification, a Retry-After wait) can spend its
		// lifetime; the cached token is normally already valid by now. createPromotedPost can
		// still refresh the token after this returns (requestNoThrottleRetry refreshes per
		// attempt, e.g. after a 401 above invalidated the cached token), which adds at most one
		// more request timeout — assetsign.MinTTL covers it. Nothing has been created yet, so
		// a failure is (nil, err).
		media := promotedPostMedia{Type: postTypeImage}
		if hasCarousel {
			// Every card's late URL is minted here, in card order, immediately before the one
			// request that hands them to Reddit.
			cards, cerr := resolveCarouselCards(ctx, in)
			if cerr != nil {
				return nil, cerr
			}
			media = promotedPostMedia{Type: postTypeCarousel, Cards: cards}
		} else if hasText {
			media = promotedPostMedia{Type: postTypeText, Text: textBody}
		} else if hasVideo {
			// Both late URLs are minted here, video first, immediately before the one request
			// that hands them to Reddit; validateImageURL is the shape check for either.
			videoURL, verr := lateMediaURL(ctx, in.VideoURLSource, "video")
			if verr != nil {
				return nil, verr
			}
			thumbURL, terr := lateMediaURL(ctx, in.ThumbnailURLSource, "thumbnail")
			if terr != nil {
				return nil, terr
			}
			media = promotedPostMedia{Type: postTypeVideo, MediaURL: videoURL, ThumbnailURL: thumbURL}
		} else {
			if in.ImageURLSource != nil {
				lateURL, lerr := in.ImageURLSource(ctx)
				if lerr != nil {
					return nil, fmt.Errorf("obtain the promoted-post image URL: %w", lerr)
				}
				lateURL = strings.TrimSpace(lateURL)
				if err := validateImageURL(lateURL); err != nil {
					return nil, err
				}
				authorImageURL = lateURL
			}
			media.MediaURL = authorImageURL
		}
		postID, err := c.createPromotedPost(ctx, accountID, in, 0, postHeadline, postCTA, media)
		if err != nil {
			// A CALLER CANCELLATION is the only fatal authoring failure, and it is split by
			// AMBIGUITY before it is acted on. Both halves of that sentence are load-bearing.
			//
			// Fatal only for a cancellation: every other authoring failure — including a
			// plain 5xx, which is ambiguous — stays NON-FATAL and degrades to a campaign +
			// ad group with no ad, which is the behaviour Step 1.5's ordering exists to
			// provide. Aborting the whole create on any ambiguous error would throw away
			// that degradation for the most ordinary transient failure there is.
			//
			// Split by ambiguity because a cancellation that interrupts THIS post's
			// in-flight round trip surfaces as a transportError, and Reddit may already have
			// committed the post — the request layer classifies ctx errors that way
			// deliberately (TestIsPreSendDialError: "a ctx error from Do can fire AFTER the
			// POST body reached Reddit"). Checking ctx.Err() alone returned (nil, err), and
			// CreateCampaign's contract makes (nil, err) mean "nothing was or may have been
			// created": RedditDispatcher.Dispatch keys claim release on `result == nil`
			// ALONE. So an in-flight cancellation released the claim on a post that may
			// exist, and a retry authored a DUPLICATE paid post. Returning a partial result
			// retains the claim and records the orphan by name for reconciliation.
			//
			// The class, and from it the result shape, AdWarning and runbook step, comes from
			// the outcome table (promo_outcome.go); classifyAuthorFailure documents why its
			// order is load-bearing. NO ROW NAMES THE CAMPAIGN OR AD-GROUP STATE, because at
			// this point it is not yet known: the campaign POST is Step 2 and the ad group is
			// Step 3, both BELOW. A row marked CampaignContext has it rendered at Step 4, the
			// only place both ids are known (#158 round 3). The step reports ONLY the HTTP
			// status, never the error body, which can echo the destination_url's secrets.
			outcome := classifyAuthorFailure(ctx, err)
			row := promoRow(outcome)
			status, hasStatus := errStatus(err)
			switch outcome {
			case PromoAuthorCanceledInFlight:
				steps = append(steps, row.step(status, hasStatus))
				return &CampaignResult{
					Platform:     "reddit-ads",
					CampaignName: campaignName,
					AccountID:    c.account.AccountID,
					RedditURL:    redditAdsManagerURL,
					Steps:        steps,
				}, fmt.Errorf("reddit promoted-post authoring UNCONFIRMED (a post for campaign %q may exist): %w",
					campaignName, err)
			case PromoAuthorCanceledBeforeSend:
				// Landed cleanly before any authoring bytes went out, so no post exists:
				// abort with a nil result and release the claim.
				return nil, fmt.Errorf("reddit campaign creation aborted during post authoring: %w", ctx.Err())
			default:
				authorFailure = &row
				steps = append(steps, row.step(status, hasStatus))
			}
			// validatedPostID stays empty -> no ad. Unlike the no-PostURL path (where
			// the caller never asked for an ad), an ad WAS intended here and does not
			// exist, so authorFailure above carries the shortfall into CampaignResult.
			// AdWarning; without it the campaign persists as a clean `created` and
			// idempotency makes that permanent.
		} else {
			validatedPostID = postID
			if hasCarousel {
				steps = append(steps, fmt.Sprintf("Authored promoted carousel post: %s (%d cards, CTA: %s)", postID, len(in.CarouselCards), postCTA))
			} else if hasText {
				steps = append(steps, fmt.Sprintf("Authored promoted text post: %s (CTA: %s)", postID, postCTA))
			} else if hasVideo {
				steps = append(steps, fmt.Sprintf("Authored promoted video post: %s (CTA: %s)", postID, postCTA))
			} else {
				steps = append(steps, fmt.Sprintf("Authored promoted post: %s (CTA: %s)", postID, postCTA))
			}
		}
	}

	// Extract the supplied subreddit names (strip an optional "r/" prefix, drop
	// blanks and case-insensitive duplicates). Reddit ad-group `communities`
	// targeting takes subreddit NAMES, not t5_ IDs — sending IDs is rejected as
	// "invalid communities". This matches the reference TS implementation
	// (reddit-ads.service.ts sends the r/-stripped names directly). If Reddit
	// rejects any name the POST below falls back to keyword/geo-only targeting
	// with a warning step, so a bad name never orphans a PAUSED campaign.
	// NormalizeSubreddits (targeting_resolution.go) holds the rules once, so the dispatcher's
	// pre-create community lookup (#549) resolves exactly the names sent here.
	communityNames := NormalizeSubreddits(in.Subreddits)

	campaignData := map[string]any{
		"name":                            campaignName,
		"objective":                       objParams.redditObjective,
		"configured_status":               "PAUSED",
		"is_campaign_budget_optimization": true,
		"bid_strategy":                    bidStrategy,
		"bid_type":                        bidType,
		"goal_type":                       goalType,
		"goal_value":                      budgetMicros,
		"start_time":                      effectiveStart,
		"end_time":                        campaignEndTime,
	}
	// Awareness has no optimization goal (#1191).
	if optimizationGoal != "" {
		campaignData["optimization_goal"] = optimizationGoal
	}
	// Campaign budget optimization off (#902): the campaign carries no budget, bidding, goal or
	// flight, and no view_through_conversion_type. Reddit's spec ties each to CBO (start_time is
	// "Required and only available when is_campaign_budget_optimization is true"), and a campaign
	// that still carried start_time, end_time and optimization_goal was refused (paused prod create,
	// 2026-12-29, #1173). Every ad group carries its own instead (buildAdGroupBody).
	if cboOff {
		campaignData["is_campaign_budget_optimization"] = false
		for _, k := range cboOnlyCampaignFields {
			delete(campaignData, k)
		}
	}
	if viewThroughConversionType != "" && !cboOff {
		campaignData["view_through_conversion_type"] = viewThroughConversionType
	}
	// The campaign spend cap (#902), in micro-units like goal_value. Reddit accepted 500 on a
	// paused daily-budget campaign on 2026-12-29.
	if spendCapMicros > 0 {
		campaignData["spend_cap"] = spendCapMicros
	}
	// A target cost or cost cap (#880) is the campaign's bid_value: Reddit's spec reads it there
	// under campaign budget optimization and refuses it on an ad group once the campaign has one.
	if campaignBidMicros > 0 {
		campaignData["bid_value"] = campaignBidMicros
	}
	// The campaign carries the conversion pixel under campaign budget optimization only, as the
	// spec documents; the ad groups always carry it.
	if conversionPixelID != "" && !cboOff {
		campaignData["conversion_pixel_id"] = conversionPixelID
	}
	// Dayparting (#549 gap 13) goes on the CAMPAIGN: under campaign budget optimization, which
	// every campaign here uses, the campaign's schedule replaces each ad group's.
	if len(demographic.Schedule) > 0 {
		campaignData["schedule"] = demographic.Schedule
	}

	campaignResp, err := c.requestNoThrottleRetry(ctx, http.MethodPost, "/ad_accounts/"+accountID+"/campaigns", map[string]any{"data": campaignData})
	if err != nil {
		// Classify AMBIGUITY FIRST, before the ctx check: a cancellation that
		// interrupts THIS create's in-flight round-trip surfaces as a transportError,
		// and the campaign MAY already have been committed — so it must be treated as
		// "may exist", NOT a clean pre-POST abort. createOutcomeAmbiguous is true when
		// the request plausibly reached Reddit (transportError, a 5xx, or a mutating
		// 3xx). A caller cancellation that surfaced as a transportError during an
		// EARLIER step (e.g. account verification) and merely propagated here, with no
		// campaign POST attempted, falls through to the non-ambiguous branch below.
		if !createOutcomeAmbiguous(err) {
			// Not ambiguous → the campaign was definitely NOT created: a pre-send
			// failure (token refresh, body encode/build, a pre-connect dial error), a
			// definite 4xx other than 429, or a cancellation before the request went
			// out. Return (nil, err) so a caller can retry safely.
			//
			// The 429 over-cap abort is NO LONGER in this list: it is classified
			// ambiguous, because an over-cap reset means Reddit shed a request it may
			// already have processed. It now takes the unconfirmed branch below. If a caller
			// cancellation is the cause, surface it as an abort.
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = fmt.Errorf("reddit campaign creation aborted before completion: %w", ctxErr)
			}
			// One ad per variant (#549 gap 6) authors the variants' posts BEFORE the campaign,
			// so a definite refusal here can strand them. Return them as a partial result so the
			// caller keeps the claim and reports the unattached posts instead of authoring them
			// again on retry.
			if variants != nil && variants.mayHavePost() {
				steps = append(steps, "Campaign creation was refused; the variants' promoted posts above exist and are not attached to an ad")
				return &CampaignResult{
					Platform:     "reddit-ads",
					CampaignName: campaignName,
					AccountID:    c.account.AccountID,
					RedditURL:    redditAdsManagerURL,
					Steps:        steps,
					VariantAds:   variants.snapshot(),
				}, err
			}
			// A VIDEO post (#549 gap 5), a CAROUSEL post (#661) or a TEXT post (#1215) is likewise authored before
			// the campaign: a definite refusal here leaves it unattached — or, when its authoring
			// was UNCONFIRMED (a 5xx, a 2xx with no id), possibly existing. Either way return a
			// partial result so the caller keeps the claim and records the post, instead of
			// authoring another one on retry.
			postUnconfirmed := authorFailure != nil && authorFailure.Outcome == PromoAuthorUnconfirmed
			if (hasVideo || hasCarousel || hasText) && (validatedPostID != "" || postUnconfirmed) {
				kind := "video"
				if hasCarousel {
					kind = "carousel"
				} else if hasText {
					kind = "text"
				}
				if validatedPostID != "" {
					steps = append(steps, fmt.Sprintf("Campaign creation was refused; the promoted %s post %s above exists and is not attached to an ad", kind, validatedPostID))
				} else {
					steps = append(steps, fmt.Sprintf("Campaign creation was refused; the promoted %s post above may exist (its creation was unconfirmed) and is not attached to an ad -- check the ad account's posts before retrying", kind))
				}
				return &CampaignResult{
					Platform:     "reddit-ads",
					CampaignName: campaignName,
					AccountID:    c.account.AccountID,
					RedditURL:    redditAdsManagerURL,
					Steps:        steps,
				}, err
			}
			return nil, err
		}
		steps = append(steps, "Campaign creation is UNCONFIRMED (the create request reached Reddit but the outcome is unknown); a PAUSED campaign may exist -- verify by name in Reddit Ads Manager before retrying to avoid a duplicate")
		return &CampaignResult{
			Platform:     "reddit-ads",
			CampaignName: campaignName,
			AccountID:    c.account.AccountID,
			RedditURL:    redditAdsManagerURL,
			Steps:        steps,
			VariantAds:   variants.snapshot(),
		}, fmt.Errorf("reddit campaign creation UNCONFIRMED (a PAUSED campaign %q may exist): %w", campaignName, err)
	}
	campaignID := decodeID(campaignResp)
	if campaignID == "" {
		// A 2xx with no data.id is a malformed success: Reddit may have created a
		// PAUSED campaign whose id we couldn't read. Return a partial result carrying
		// the campaign NAME (and steps) alongside the error, so a caller can find and
		// reconcile the orphan by name instead of discarding everything (mirrors the
		// ad-group/ad malformed-success handling). CampaignID stays empty.
		steps = append(steps, "Campaign creation returned no campaign ID (malformed response); a PAUSED campaign may exist -- verify by name in Reddit Ads Manager")
		return &CampaignResult{
			Platform:     "reddit-ads",
			CampaignName: campaignName,
			AccountID:    c.account.AccountID,
			RedditURL:    redditAdsManagerURL,
			Steps:        steps,
			VariantAds:   variants.snapshot(),
		}, fmt.Errorf("reddit campaign creation succeeded but returned no campaign ID (a PAUSED campaign %q may exist)", campaignName)
	}
	// Use %g (not %.2f) so a sub-cent accepted budget isn't misreported as $0.00 —
	// the step reflects the value actually sent, preserving its precision.
	created := fmt.Sprintf("Campaign created: %s (PAUSED, $%g %s", campaignID, in.BudgetUSD, pacing)
	if cboOff {
		b := in.AdGroupBudgets
		if SplitsAdGroups(in.Subreddits, in.Keywords) {
			created += fmt.Sprintf(", campaign budget optimization off: communities ad group $%g, keywords ad group $%g", b.Communities, b.Keywords)
		} else {
			created += ", campaign budget optimization off: budget on the ad group"
		}
	}
	if spendCapMicros > 0 {
		created += fmt.Sprintf(", spend cap $%g", in.SpendCap)
	}
	steps = append(steps, created+")")

	// campaignName / adGroupName were composed and length-validated up front (before
	// the campaign POST). The ad-group name is deterministic so partialResult can
	// include it: on an ad-group failure or a 2xx-without-id malformed success, an
	// ad group may exist and its name is the only reconciliation handle.

	// partialResult builds a *CampaignResult carrying the already-created (PAUSED)
	// campaign id, the deterministic ad-group name, and the steps completed so far.
	// It is returned ALONGSIDE the error whenever an ad-group step fails after the
	// campaign POST already succeeded, so the orphaned PAUSED campaign (and a
	// possibly-created ad group, identifiable by name) is reconcilable for cleanup
	// and a caller retry doesn't blindly create a duplicate. This only makes the
	// orphan IDENTIFIABLE -- it does not resume creation. True retry-safe
	// idempotency needs provider idempotency keys / the orchestrator claim, tracked
	// in LFXV2-2665.
	//
	// A create with both subreddits and keywords makes one ad group per targeting type
	// (#804), so each can be measured and optimised on its own: the subreddit one first, then
	// the keyword one, each recorded in adGroups BEFORE its POST so a partial names it.
	split := len(communityNames) > 0 && len(in.Keywords) > 0
	firstAdGroupName := adGroupName
	firstAdGroupTargeting := ""
	if split {
		firstAdGroupName = splitAdGroupName(adGroupName, AdGroupTargetingCommunities)
		firstAdGroupTargeting = AdGroupTargetingCommunities
	}
	var adGroups []AdGroupResult
	partialResult := func() *CampaignResult {
		pr := &CampaignResult{
			Platform:     "reddit-ads",
			CampaignName: campaignName,
			CampaignID:   campaignID,
			AdGroupName:  firstAdGroupName,
			AdGroups:     cloneAdGroups(adGroups),
			AccountID:    c.account.AccountID,
			RedditURL:    redditAdsManagerURL,
			Steps:        steps,
			VariantAds:   variants.snapshot(),
		}
		if len(adGroups) > 0 {
			pr.AdGroupName, pr.AdGroupID = adGroups[0].Name, adGroups[0].ID
		}
		return pr
	}

	// Step 3: Create ad group with targeting.

	baseTargeting := map[string]any{
		"geolocations":     geolocations,
		"locations":        placement.Locations,
		"platforms":        placement.Platforms,
		"expand_targeting": placement.ExpandTargeting,
	}
	// Gender and languages (#549 gap 13) go in baseTargeting, the retry payload, so the
	// communities/interests retry keeps them: dropping them would widen the audience silently.
	if demographic.Gender != "" {
		baseTargeting["gender"] = demographic.Gender
	}
	if len(demographic.Languages) > 0 {
		baseTargeting["languages"] = demographic.Languages
	}
	if len(in.Keywords) > 0 {
		baseTargeting["keywords"] = in.Keywords
	}
	// Negative keywords (#901) ride with the keywords: in baseTargeting, so the single ad group's
	// interests retry keeps them. A create with them never splits (refused above).
	if len(in.NegativeKeywords) > 0 {
		baseTargeting[excludedKeywordsMember] = in.NegativeKeywords
	}
	// Custom audiences go in baseTargeting, the retry payload, so the communities/interests retry
	// keeps them: dropping a retargeting audience would widen the campaign to everyone, and
	// dropping a suppression list would serve to the people it exists to exclude.
	if len(in.CustomAudienceIDs) > 0 {
		baseTargeting["custom_audience_ids"] = in.CustomAudienceIDs
	}
	if len(in.ExcludedCustomAudienceIDs) > 0 {
		baseTargeting["excluded_custom_audience_ids"] = in.ExcludedCustomAudienceIDs
	}
	// Exclusions live in baseTargeting, the payload of BOTH attempts, so the retry that drops
	// rejected communities and interests can never widen the campaign into a community or country
	// the operator excluded. A Reddit refusal of an exclusion fails the ad group instead (a
	// definite 4xx, campaign left PAUSED), like any other ad-group rejection.
	if len(exclusions.Communities) > 0 {
		baseTargeting["excluded_communities"] = exclusions.Communities
	}
	if len(excludedGeolocations) > 0 {
		baseTargeting["excluded_geolocations"] = excludedGeolocations
	}
	// in.Interests is deliberately NOT set here: baseTargeting is the RETRY payload, and the
	// retry exists to drop the dimensions Reddit rejected. Interests are added to
	// optionalTargeting below, alongside communities.

	// Interests are held OUT of baseTargeting, which is the retry payload, so the fallback
	// below drops them by construction rather than by remembering to.
	//
	// They are the second targeting dimension the upstream can reject wholesale. Reddit's
	// interests are OPAQUE IDS ("technology_v3", "programming_v3"), while the brief's
	// generator produces human labels ("Artificial Intelligence", "Machine Learning") -- so
	// every AI-generated brief sends values Reddit refuses with "You cannot set invalid
	// interests", the ad-group create 400s, and the PAUSED campaign created moments earlier
	// is orphaned. Observed end-to-end on the LF account, 2026-08-13.
	//
	// Dropping them is the right trade: a campaign that reaches a slightly wider audience is
	// recoverable in Reddit Ads Manager, an orphaned paid campaign is not.
	optionalTargeting := baseTargeting
	if len(communityNames) > 0 || len(in.Interests) > 0 {
		optionalTargeting = cloneTargeting(baseTargeting)
		if len(communityNames) > 0 {
			optionalTargeting["communities"] = communityNames
		}
		if len(in.Interests) > 0 {
			optionalTargeting["interests"] = in.Interests
		}
	}

	buildAdGroupBody := func(name, role string, targeting map[string]any) map[string]any {
		data := map[string]any{
			"name":              name,
			"campaign_id":       campaignID,
			"configured_status": "PAUSED",
			"bid_strategy":      bidStrategy,
			"bid_type":          bidType,
			"targeting":         targeting,
			"start_time":        effectiveStart,
			"end_time":          campaignEndTime,
		}
		// Awareness has no optimization goal (#1191).
		if optimizationGoal != "" {
			data["optimization_goal"] = optimizationGoal
		}
		// MANUAL bidding: the ad group's bid_value is the max CPC, in micro-units of the account
		// currency like every Reddit money field. Ad Group fields per the Reddit Ads API v3
		// reference (https://ads-api.reddit.com/docs/v3/): bid_strategy BIDLESS | MANUAL_BIDDING |
		// MAXIMIZE_VOLUME | TARGET_CPX, bid_type CPC | CPM | CPV, bid_value. See bid_update.go for
		// why that page could not be re-fetched and how the guards fail closed.
		if bidMicros > 0 {
			data["bid_value"] = bidMicros
		}
		// Reddit requires the conversion pixel on a conversion ad group; without it
		// the ad-group create fails and orphans the PAUSED campaign.
		if conversionPixelID != "" {
			data["conversion_pixel_id"] = conversionPixelID
		}
		// Campaign budget optimization off (#902): this ad group's own budget, by its split role,
		// with the create's pacing.
		if cboOff {
			data["goal_type"] = goalType
			data["goal_value"] = adGroupBudgetMicros.forTargeting(role)
			// The attribution window the campaign would have carried under CBO. Under CBO the ad
			// group inherits the campaign's and sends none.
			if viewThroughConversionType != "" {
				data["view_through_conversion_type"] = viewThroughConversionType
			}
		}
		return map[string]any{"data": data}
	}

	// suppliedCommunities records whether the caller supplied usable subreddits.
	// Only then is a 400 "invalid communities" fallback (dropping communities)
	// worth warning about; a keyword/geo-only campaign never intended communities.
	suppliedCommunities := len(communityNames) > 0
	usedCommunities := suppliedCommunities
	droppedCommunities := false
	// Tracked separately from communities so the Steps trail can say WHICH dimension was
	// lost. An operator re-adding targeting by hand needs to know that.
	droppedInterests := false
	// WHY each dimension was dropped, not just THAT it was. Reddit names one or both
	// dimensions in its 400; the retry then drops both regardless, because baseTargeting
	// carries neither. The retry step already reports that distinction — these carry it to
	// the PERSISTED summary below, which otherwise re-merges the two and reports a
	// collateral drop as a Reddit refusal. Communities and interests are re-added on
	// different Ads Manager screens, so a wrong attribution sends an operator to the wrong
	// place.
	rejectedCommunitiesByReddit := false
	rejectedInterestsByReddit := false
	// The subreddit ad group of a split create carries everything but the keywords, which go
	// to the keyword ad group created below.
	firstTargeting := optionalTargeting
	if split {
		firstTargeting = cloneTargeting(optionalTargeting)
		delete(firstTargeting, "keywords")
	}
	communitySkipped := false
	adGroups = append(adGroups, AdGroupResult{Name: firstAdGroupName, Targeting: firstAdGroupTargeting})
	adGroupResp, err := c.requestNoThrottleRetry(ctx, http.MethodPost, "/ad_accounts/"+accountID+"/ad_groups", buildAdGroupBody(firstAdGroupName, firstAdGroupTargeting, firstTargeting))
	// adGroupErr words an ad-group failure as UNCONFIRMED when the outcome is
	// ambiguous (transportError / 5xx / mutating 3xx — the ad group MAY exist, and partialResult
	// carries its deterministic name for reconciliation) vs a flat "failed" for a
	// definite not-created error (4xx / pre-send). A caller-cancel that interrupted
	// the in-flight POST surfaces as a transportError, so it too is UNCONFIRMED.
	adGroupErr := func(e error) error {
		if createOutcomeAmbiguous(e) {
			return fmt.Errorf("reddit ad group creation UNCONFIRMED (campaign %s created, PAUSED; the ad group %q may exist — verify before recreating): %w", campaignID, firstAdGroupName, e)
		}
		return fmt.Errorf("reddit ad group creation failed (campaign %s created, PAUSED): %w", campaignID, e)
	}
	if err != nil {
		// Only fall back on a 400 (validation) response whose body names an invalid
		// TARGETING dimension — communities or interests. Restricting to 400 (and matching
		// the phrases case-insensitively) avoids retrying after a 401/500 — an ambiguous
		// failure where the ad group may already have been created, so a blind retry
		// could duplicate it.
		var apiErr *apiError
		is400 := errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest
		body := ""
		if apiErr != nil {
			body = strings.ToLower(apiErr.Body)
		}
		// Two rejectable dimensions, ONE retry. Both can be named in the same 400, and
		// retrying per-dimension would send a second doomed request whose own failure is
		// ambiguous — every extra POST is another chance to create an ad group we then lose
		// track of. The single retry drops both, which is also why baseTargeting carries
		// neither.
		rejectedCommunities := is400 && strings.Contains(body, "invalid communities")
		rejectedInterests := is400 && strings.Contains(body, "invalid interests")
		// A split create does NOT retry the subreddit ad group without its communities: that retry
		// would target by geography alone and widen spend. It is left out instead, and the keyword
		// ad group below is still created (#804).
		skipCommunityAdGroup := func(rejected []string) {
			steps = append(steps, "Reddit rejected "+strings.Join(rejected, " and ")+
				" — the subreddit ad group was not created (without its communities it would target by geography alone); add it in Reddit Ads Manager")
			communitySkipped = true
			usedCommunities = false
			adGroups = adGroups[:0]
			err = nil
		}
		rejectedCommunitiesStep := fmt.Sprintf("communities (%s)", strings.Join(communityNames, ", "))
		if split && !rejectedCommunities && len(in.Interests) > 0 && rejectedInterests {
			// Only the interests were refused: the communities are valid, so the subreddit ad
			// group is retried once with them and without the interests. That target is still
			// community-narrow, so the retry does not widen spend (#804).
			steps = append(steps, fmt.Sprintf("Reddit rejected interests (%s) — retrying the subreddit ad group without them", strings.Join(in.Interests, ", ")))
			droppedInterests = true
			rejectedInterestsByReddit = true
			retry := cloneTargeting(firstTargeting)
			delete(retry, "interests")
			adGroupResp, err = c.requestNoThrottleRetry(ctx, http.MethodPost, "/ad_accounts/"+accountID+"/ad_groups", buildAdGroupBody(firstAdGroupName, firstAdGroupTargeting, retry))
			if err != nil {
				// A definite refusal of the communities on the retry is skipped like one in the
				// first answer; anything else (ambiguous or unrelated) still aborts.
				var retryErr *apiError
				if !errors.As(err, &retryErr) || retryErr.StatusCode != http.StatusBadRequest || !strings.Contains(strings.ToLower(retryErr.Body), "invalid communities") {
					return partialResult(), adGroupErr(err)
				}
				skipCommunityAdGroup([]string{rejectedCommunitiesStep})
			}
		} else if split && rejectedCommunities {
			rejected := []string{rejectedCommunitiesStep}
			if rejectedInterests {
				rejected = append(rejected, fmt.Sprintf("interests (%s)", strings.Join(in.Interests, ", ")))
			}
			skipCommunityAdGroup(rejected)
		} else if (suppliedCommunities && rejectedCommunities) || (len(in.Interests) > 0 && rejectedInterests) {
			// REJECTED and DROPPED are reported separately, because they are different
			// facts and an operator acts on them differently. Reddit names one or both
			// dimensions in the 400; the retry then drops BOTH regardless, since
			// baseTargeting carries neither. Saying "retrying without communities" while
			// also dropping interests would misreport the second as something Reddit
			// refused — it was not, it was collateral to the single-retry design.
			var rejected, collateral []string
			if rejectedCommunities {
				rejected = append(rejected, fmt.Sprintf("communities (%s)", strings.Join(communityNames, ", ")))
			} else if suppliedCommunities {
				collateral = append(collateral, "communities")
			}
			if rejectedInterests {
				rejected = append(rejected, fmt.Sprintf("interests (%s)", strings.Join(in.Interests, ", ")))
			} else if len(in.Interests) > 0 {
				collateral = append(collateral, "interests")
			}
			step := "Reddit rejected " + strings.Join(rejected, " and ")
			if len(collateral) > 0 {
				step += fmt.Sprintf("; also dropping %s so the retry carries no rejectable targeting", strings.Join(collateral, " and "))
			}
			steps = append(steps, step+" — retrying")
			// Both are dropped whichever was named: baseTargeting is the payload without
			// either, and a retry that re-sent the un-named dimension would fail again for
			// the same reason it just failed.
			usedCommunities = false
			droppedCommunities = suppliedCommunities
			droppedInterests = len(in.Interests) > 0
			// Carry the rejected-vs-collateral distinction to the persisted summary.
			rejectedCommunitiesByReddit = rejectedCommunities
			rejectedInterestsByReddit = rejectedInterests
			adGroupResp, err = c.requestNoThrottleRetry(ctx, http.MethodPost, "/ad_accounts/"+accountID+"/ad_groups", buildAdGroupBody(firstAdGroupName, firstAdGroupTargeting, baseTargeting))
			if err != nil {
				return partialResult(), adGroupErr(err)
			}
		} else {
			return partialResult(), adGroupErr(err)
		}
	}

	adGroupID := ""
	if !communitySkipped {
		adGroupID = decodeID(adGroupResp)
		if adGroupID == "" {
			// A 2xx with no ad-group id is a malformed success — the ad group may exist;
			// treat it as UNCONFIRMED (partialResult carries the name for reconcile).
			return partialResult(), fmt.Errorf("reddit ad group creation UNCONFIRMED: 2xx returned no ad group ID (campaign %s created, PAUSED; ad group %q may exist)", campaignID, firstAdGroupName)
		}
		adGroups[0].ID = adGroupID
		label := "Ad group"
		if split {
			label = "Subreddit ad group"
		}
		steps = append(steps, fmt.Sprintf("%s created: %s (PAUSED, geo: %s)", label, adGroupID, strings.Join(geolocations, ", ")))
	}
	// What SURVIVED, then what was dropped and must be re-added by hand. The dropped half is
	// the part an operator acts on, so it names each lost dimension rather than saying
	// "some targeting was skipped" -- interests and communities are re-added in different
	// places in Reddit Ads Manager.
	// ONE "Targeting:" line listing every dimension that survived, built from what is
	// actually being SENT rather than from what was asked for. Appending a separate line for
	// interests made a successful run emit two "Targeting:" steps that had to be read
	// together, and its branch was unreachable in every test — the fallback fixtures reject
	// interests by construction, so nothing ever exercised the surviving case.
	surviving := []string{}
	if usedCommunities {
		surviving = append(surviving, fmt.Sprintf("%d communities", len(communityNames)))
	}
	if len(in.Interests) > 0 && !droppedInterests {
		surviving = append(surviving, fmt.Sprintf("%d interests", len(in.Interests)))
	}
	// A split create's keywords are in the keyword ad group, reported when it is created.
	if !split {
		surviving = append(surviving, fmt.Sprintf("%d keywords", len(in.Keywords)))
		if n := len(in.NegativeKeywords); n > 0 {
			surviving = append(surviving, fmt.Sprintf("%d negative keywords", n))
		}
	}
	surviving = append(surviving, fmt.Sprintf("%d geos", len(geolocations)))
	if n := len(in.CustomAudienceIDs); n > 0 {
		surviving = append(surviving, fmt.Sprintf("%d custom audiences", n))
	}
	if n := len(in.ExcludedCustomAudienceIDs); n > 0 {
		surviving = append(surviving, fmt.Sprintf("%d excluded custom audiences", n))
	}
	if n := len(exclusions.Communities); n > 0 {
		surviving = append(surviving, fmt.Sprintf("%d excluded communities", n))
	}
	if n := len(excludedGeolocations); n > 0 {
		surviving = append(surviving, fmt.Sprintf("%d excluded geos", n))
	}
	if !placement.IsDefault() {
		surviving = append(surviving, fmt.Sprintf("placements %s, platforms %s, expansion %t",
			strings.Join(placement.Locations, "+"), strings.Join(placement.Platforms, "+"), placement.ExpandTargeting))
	}
	if demographic.Gender != "" {
		surviving = append(surviving, "gender "+demographic.Gender)
	}
	if len(demographic.Languages) > 0 {
		surviving = append(surviving, "languages "+strings.Join(demographic.Languages, "+"))
	}
	if n := len(demographic.Schedule); n > 0 {
		surviving = append(surviving, fmt.Sprintf("%d schedule windows (campaign)", n))
	}
	if !communitySkipped {
		steps = append(steps, "Targeting: "+strings.Join(surviving, ", "))
	}

	// Report each dropped dimension by its ACTUAL reason. Merging them into one
	// "rejected by Reddit" line attributes a collateral drop to Reddit, and the two are
	// re-added on different Ads Manager screens — so the wrong attribution sends an
	// operator to the wrong place looking for a refusal that never happened.
	var rejectedDrops, collateralDrops []string
	if droppedCommunities {
		if rejectedCommunitiesByReddit {
			rejectedDrops = append(rejectedDrops, "communities")
		} else {
			collateralDrops = append(collateralDrops, "communities")
		}
	}
	if droppedInterests {
		if rejectedInterestsByReddit {
			rejectedDrops = append(rejectedDrops, "interests")
		} else {
			collateralDrops = append(collateralDrops, "interests")
		}
	}
	if len(rejectedDrops) > 0 {
		steps = append(steps, fmt.Sprintf("%s rejected by Reddit and skipped -- add manually in Reddit Ads Manager", strings.Join(rejectedDrops, " and ")))
	}
	if len(collateralDrops) > 0 {
		steps = append(steps, fmt.Sprintf("%s dropped so the retry carried no rejectable targeting (NOT refused by Reddit) -- add manually in Reddit Ads Manager", strings.Join(collateralDrops, " and ")))
	}

	// Step 3b: the keyword ad group of a split create (#804): baseTargeting, which carries the
	// keywords and neither communities nor interests, so it has nothing to retry without.
	if split {
		keywordName := splitAdGroupName(adGroupName, AdGroupTargetingKeywords)
		adGroups = append(adGroups, AdGroupResult{Name: keywordName, Targeting: AdGroupTargetingKeywords})
		keywordResp, kerr := c.requestNoThrottleRetry(ctx, http.MethodPost, "/ad_accounts/"+accountID+"/ad_groups", buildAdGroupBody(keywordName, AdGroupTargetingKeywords, baseTargeting))
		if kerr != nil {
			if createOutcomeAmbiguous(kerr) {
				return partialResult(), fmt.Errorf("reddit keyword ad group creation UNCONFIRMED (campaign %s created, PAUSED; the ad group %q may exist — verify before recreating): %w", campaignID, keywordName, kerr)
			}
			return partialResult(), fmt.Errorf("reddit keyword ad group creation failed (campaign %s created, PAUSED): %w", campaignID, kerr)
		}
		keywordID := decodeID(keywordResp)
		if keywordID == "" {
			return partialResult(), fmt.Errorf("reddit keyword ad group creation UNCONFIRMED: 2xx returned no ad group ID (campaign %s created, PAUSED; ad group %q may exist)", campaignID, keywordName)
		}
		adGroups[len(adGroups)-1].ID = keywordID
		steps = append(steps, fmt.Sprintf("Keyword ad group created: %s (PAUSED, %d keywords)", keywordID, len(in.Keywords)))
		if adGroupID == "" {
			adGroupID = keywordID
		}
	}
	adGroupName = adGroups[0].Name

	// Step 4: Create ad from post URL if provided, otherwise emit instructions.
	adCount := 0
	var adID string
	// Seed adWarning with any Step 1.5 authoring shortfall. When authoring failed,
	// validatedPostID is empty, so the ad branch below is skipped entirely and this
	// is the ONLY thing that can mark the result degraded — an ad was requested
	// (ImageURL was supplied) and none exists. Leaving it empty here is what made a
	// no-ad campaign persist as a clean `created`, which idempotency then froze.
	// The no-PostURL/no-ImageURL path never sets authorFailure, so it still yields an
	// empty AdWarning and a clean `created`, as its contract requires.
	var adWarning string
	if authorFailure != nil {
		adWarning = authorFailure.AdWarning
	}

	// The DEFERRED half of the Step 1.5 authoring runbook. The campaign-state context an
	// operator needs — that a campaign and ad group DO exist, PAUSED, so remediation means
	// attaching an ad to them rather than building a second campaign — is appended HERE
	// rather than at Step 1.5, because only here is it known to be true.
	//
	// Reaching this line is the proof. Every earlier exit returns: the campaign create
	// returns on an ambiguous partial, on a malformed 2xx and on a definite failure, and the
	// ad-group create does the same. So control arrives only when both POSTs succeeded and
	// both ids were decoded — campaignID and adGroupID are non-empty — and CreateCampaign
	// PAUSES both. Asserting it at Step 1.5 was wrong for exactly the case that matters: an
	// ambiguous campaign create left a persisted runbook claiming two resources existed
	// beside a step saying one of them MAY exist.
	//
	// Appended only for an outcome-table row marked CampaignContext (every non-fatal
	// authoring shortfall). A clean run has no authoring runbook to complete.
	if authorFailure != nil && authorFailure.CampaignContext {
		if len(adGroups) > 1 {
			ids := make([]string, len(adGroups))
			for i, g := range adGroups {
				ids[i] = g.ID
			}
			steps = append(steps, fmt.Sprintf(campaignContextStepSplit, campaignID, strings.Join(ids, ", ")))
			adWarning += campaignContextWarningSplit
		} else {
			steps = append(steps, fmt.Sprintf(campaignContextStep, campaignID, adGroupID))
			adWarning += campaignContextWarning
		}
	}

	var adIDs []string
	// Every ad group gets the same ads (#804): a split create's subreddit and keyword ad groups
	// each promote the same posts, so the two can be compared. adGroups[0] is the first.
	adGroupStep := func(g int) {
		if len(adGroups) > 1 {
			steps = append(steps, fmt.Sprintf("Ads in the %s ad group %s:", adGroups[g].Targeting, adGroups[g].ID))
		}
	}
	if variants != nil {
		// One ad per authored variant post (#549 gap 6). A failed variant is recorded and the
		// others are kept: no rollback, created_degraded via adWarning. VariantAds report the
		// first ad group's ads; each ad group's own are in its AdIDs.
		for g := range adGroups {
			run := variants
			if g > 0 {
				run = variants.forAnotherAdGroup()
			}
			adGroupStep(g)
			warn, pr, err := c.createVariantAds(ctx, accountID, adGroups[g].ID, in, run, &steps, partialResult)
			if err != nil {
				// The ads this group confirmed before the failure stay tied to it in the partial.
				adGroups[g].AdIDs = run.adIDs()
				pr.AdGroups = cloneAdGroups(adGroups)
				pr.AdGroupName, pr.AdGroupID = adGroups[0].Name, adGroups[0].ID
				if g > 0 {
					pr.AdIDs = append(allAdIDs(adGroups[:g]), pr.AdIDs...)
					pr.AdCount, pr.AdID = len(pr.AdIDs), firstID(pr.AdIDs)
					pr.VariantAds = variants.snapshot()
				}
				return pr, err
			}
			adGroups[g].AdIDs = run.adIDs()
			adWarning = joinAdWarnings(adWarning, warn)
		}
		adIDs = allAdIDs(adGroups)
		adCount = len(adIDs)
		adID = firstID(adIDs)
	} else if validatedPostID != "" {
		// A post id here came from EITHER a caller-supplied PostURL OR Step 1.5
		// authoring an image post — both feed the same ad-creation path.
		postID := validatedPostID
		if in.PostURL != "" {
			steps = append(steps, fmt.Sprintf("Extracted post ID: %s from %s", postID, redactURL(in.PostURL)))
		}

		utmURL := buildRedditUTMURL(in, 0)
		for g := range adGroups {
			adGroupStep(g)
			adBody := map[string]any{
				"data": map[string]any{
					"ad_group_id":       adGroups[g].ID,
					"name":              replacePipes(in.EventName) + " - Ad",
					"post_id":           postID,
					"configured_status": "PAUSED",
					"click_url":         utmURL,
				},
			}
			if trackers := eventTrackersBody(in.EventTrackers); trackers != nil {
				adBody["data"].(map[string]any)["event_trackers"] = trackers
			}

			adResp, err := c.requestNoThrottleRetry(ctx, http.MethodPost, "/ad_accounts/"+accountID+"/ads", adBody)
			if err != nil {
				// A caller context cancellation is fatal (return an error, not just a
				// warning). Whether the ad "may exist" depends on whether the request was
				// in flight: an ambiguous error (transportError / 5xx / mutating 3xx — which is also how a
				// cancellation that interrupted the in-flight POST surfaces) means the ad
				// MAY exist; a clean pre-send cancel means it does not. Return a partial
				// result carrying the ids so the (created, PAUSED) campaign + ad groups are
				// reconcilable regardless.
				// The class, and from it the result shape, AdWarning and runbook step, comes from
				// the outcome table (promo_outcome.go), by the same rule and in the same order as
				// the authoring path. Report ONLY the HTTP status, never err.Error()/apiError.Body:
				// a reflective Reddit validation error can echo the click_url (which holds the
				// caller's permitted secret-bearing query params); persisting it in Steps would
				// leak those.
				outcome := classifyAdFailure(ctx, err)
				row := promoRow(outcome)
				status, hasStatus := errStatus(err)
				switch outcome {
				case PromoAdCanceledInFlight, PromoAdCanceledBeforeSend:
					pr := partialResult()
					pr.AdWarning = row.AdWarning
					if ids := allAdIDs(adGroups); len(ids) > 0 {
						pr.AdIDs, pr.AdID, pr.AdCount = multiAdIDs(adGroups, ids), ids[0], len(ids)
					}
					if outcome == PromoAdCanceledInFlight {
						return pr, fmt.Errorf("ad creation interrupted, outcome UNCONFIRMED: %w", ctx.Err())
					}
					return pr, fmt.Errorf("ad creation aborted before send: %w", ctx.Err())
				default:
					adWarning = joinAdWarnings(adWarning, row.AdWarning)
					steps = append(steps, row.step(status, hasStatus))
				}
				continue
			}
			id := decodeID(adResp)
			if id == "" {
				// A 2xx response missing data.id is a malformed success — Reddit may
				// still have created the ad. Don't count it as created, and don't tell
				// the operator to add it (which could duplicate it); mark it UNCONFIRMED
				// and require verification first, matching the transport-error path.
				row := promoRow(PromoAdNoID)
				adWarning = joinAdWarnings(adWarning, row.AdWarning)
				steps = append(steps, row.stepf(postID))
				continue
			}
			adGroups[g].AdIDs = []string{id}
			// Display a sanitized click URL (utm_* only, no userinfo / original
			// query) so a secret in RegistrationURL isn't persisted in Steps.
			steps = append(steps, fmt.Sprintf("Ad created: %s (post: %s, click URL: %s)", id, postID, displayRedditUTMURL(in, 0)))
		}
		ids := allAdIDs(adGroups)
		adCount, adID = len(ids), firstID(ids)
		adIDs = multiAdIDs(adGroups, ids)
	} else if authorFailure != nil {
		// Step 1.5 was asked for an ad (an ImageURL was supplied) and the authoring failed,
		// so it has ALREADY appended guidance describing exactly what happened and what to
		// do. Emit nothing further here.
		//
		// This branch used to have one cause — "the caller never asked for an ad" — and the
		// arms below still address that caller. Neither fits an authoring failure: the
		// variant listing tells the operator to go create the ads, contradicting the
		// UNCONFIRMED warning that says a post may exist and to verify before authoring
		// again; and the no-variants line claims none were provided, which is false whenever
		// Variants were supplied. Both mislead on the very path the ambiguity classification
		// exists to protect, so the accurate Step 1.5 guidance is left to stand alone.
	} else {
		variantCount := len(in.Variants)
		if variantCount > 0 {
			// The click URLs below show ONLY the generated utm_* parameters on the
			// destination — any pre-existing query on the registration URL is omitted
			// here to avoid persisting a secret in the returned steps. When building the
			// ads manually, use YOUR registration URL (with its own query params intact)
			// as the base and SET/REPLACE these utm_* parameters, so the destination
			// matches what an automated ad would use. The automated click_url is built
			// with url.Values.Set (see buildRedditUTMURL), which REPLACES only the exact
			// utm_* keys it sets and PRESERVES every other query parameter (including any
			// utm_* the tool doesn't generate, e.g. utm_id) — so the operator keeps all
			// other params; appending instead would leave duplicate/conflicting values.
			steps = append(steps, promoRow(PromoNotRequestedVariants).stepf(variantCount))
			for i := 0; i < variantCount; i++ {
				steps = append(steps, fmt.Sprintf("  Variant %d: %q -> %s", i+1, in.Variants[i].Headline, displayRedditUTMURL(in, i)))
			}
		} else {
			steps = append(steps, promoRow(PromoNotRequestedNoVariants).Step)
		}
	}

	return &CampaignResult{
		Platform:     "reddit-ads",
		CampaignName: campaignName,
		CampaignID:   campaignID,
		AdGroupName:  adGroupName,
		AdGroupID:    adGroupID,
		AdGroups:     adGroups,
		AdCount:      adCount,
		AdID:         adID,
		AdIDs:        adIDs,
		AdWarning:    adWarning,
		VariantAds:   variants.snapshot(),
		AccountID:    c.account.AccountID,
		RedditURL:    redditAdsManagerURL,
		Steps:        steps,
		// Reddit never reuses a campaign or ad group by name, so a successful run created both
		// entities carrying the bidding (LFXV2-2665).
		BidApplied: true,
	}, nil
}

// AccountID reports the ad account id this client is bound to. Exposed so a caller holding
// only the client can compare it against the account a persisted campaign records — see the
// dispatcher's redditCreationAccountID and the account-provenance guard that uses it.
// Mirrors microsoft.Client.AccountID.
func (c *Client) AccountID() string { return c.account.AccountID }

// ConversionPixelID reports the account-level conversion pixel this client was built with,
// unset when the connection names none. Exposed for the connection probe, which must answer
// whether this connection can dispatch at all: CreateCampaign refuses every objective without
// a pixel, so a probe that did not check it would report a connection healthy that fails on
// first use. Returned as stored — the caller decides what an empty value means, exactly as
// CreateCampaign does.
func (c *Client) ConversionPixelID() string { return c.account.ConversionPixelID }

// createPromotedPost authors an IMAGE post on the ad account's profile and returns
// its t3_ post id, for the author-a-post path (see CampaignInput.ImageURL). It
// POSTs to /profiles/{accountID}/posts — Reddit's profile id IS the ad-account id
// (t2_...). Reddit marks this endpoint legacy ("create a structured post instead"),
// which is worth knowing before extending it. The body:
//
//		{"data":{"type":"IMAGE","headline":..,"allow_comments":<in.AllowComments>,
//		         "content":[{"media_url":..,"call_to_action":..,"destination_url":..}]}}
//
//	  - allow_comments is in.AllowComments (#852), false unless the caller chose otherwise.
//	    false disables comments on the post, which is ALL Reddit
//	    documents it to do — a separate PATCH exists purely to flip it on an existing
//	    post, so it cannot be what marks a post promoted-only. Whether a post created
//	    here is distributed to feeds or shown on the ad account's profile is
//	    UNDOCUMENTED; callers must not assume it is invisible, and an unattached post
//	    is treated as a stray to delete rather than a harmless orphan.
//	  - media_url is ingested and re-hosted by Reddit at create time (there is no
//	    separate media-upload step and no LINK post type), so it must be a public
//	    absolute http(s) image URL — validated by validateImageURL before this call.
//	  - destination_url is the SAME UTM'd click URL the ad's click_url uses
//	    (buildRedditUTMURL for variantIndex: 0 on a one-ad create, the variant's own index on
//	    a one-ad-per-variant create), so the post and ad agree on the destination.
//	  - call_to_action is Reddit's exact title-case label (resolved via redditCTAs).
//
// The caller runs this BEFORE the paid campaign create, so any error is safe to
// treat as non-fatal there; this method itself just surfaces the request error
// (an *apiError for a non-2xx, a transportError for an ambiguous/2xx-unparseable
// outcome) and does not classify it. A 2xx response missing data.id is reported
// as an error so the caller degrades rather than attaching an empty post id.
//
// A VIDEO post (#549, media.Type == postTypeVideo) is the same body with "type":"VIDEO", the
// video's URL as content[0].media_url, and the top-level thumbnail_url the schema requires for
// video posts:
//
//	{"data":{"type":"VIDEO","headline":..,"allow_comments":<in.AllowComments>,"thumbnail_url":..,
//	         "content":[{"media_url":<video>,"call_to_action":..,"destination_url":..}]}}
//
// destination_url and call_to_action are sent on a video post too (the schema requires the
// destination only for image and carousel posts, but a video ad without one would not drive
// registrations). This shape is built from the published schema and has NOT been sent to a live
// account: REDDIT_VIDEO_ENABLED keeps it off until a probe confirms it.
//
// A CAROUSEL post (#661, media.Type == postTypeCarousel) has one content entry per card, each
// with the card's image as media_url, its headline as caption, its UTM'd destination_url and the
// post's call_to_action (carousel.go). REDDIT_CAROUSEL_ENABLED keeps it off until a probe.
//
// A TEXT post (#1215, media.Type == postTypeText) has the text as body, is_richtext false, and one
// content entry without a media_url (text_post.go). REDDIT_TEXT_ADS_ENABLED keeps it off until a probe.
func (c *Client) createPromotedPost(ctx context.Context, accountID string, in CampaignInput, variantIndex int, headline, cta string, media promotedPostMedia) (string, error) {
	return c.authorPromotedPost(ctx, accountID, promotedPostSpec{
		Headline:       headline,
		CallToAction:   cta,
		DestinationURL: buildRedditUTMURL(in, variantIndex),
		AllowComments:  in.AllowComments,
		DisplayURL:     in.DisplayURL,
		Media:          media,
	})
}

// promotedPostSpec is everything one authored post carries. The create derives it from its
// CampaignInput (createPromotedPost); the creative change of one ad (ad_creative.go, cs#945)
// builds it from its own validated inputs, so both send the same body through authorPromotedPost.
type promotedPostSpec struct {
	Headline       string
	CallToAction   string
	DestinationURL string
	AllowComments  bool
	DisplayURL     string
	Media          promotedPostMedia
}

// authorPromotedPost sends the POST /profiles/{accountID}/posts that createPromotedPost documents
// and returns the new post's id. Never retried on 429 (requestNoThrottleRetry): a retry could
// author a second post.
func (c *Client) authorPromotedPost(ctx context.Context, accountID string, spec promotedPostSpec) (string, error) {
	media, cta := spec.Media, spec.CallToAction
	content := []map[string]any{{
		"media_url":       media.MediaURL,
		"call_to_action":  cta,
		"destination_url": spec.DestinationURL,
	}}
	if media.Type == postTypeCarousel {
		content = make([]map[string]any, len(media.Cards))
		for i, card := range media.Cards {
			content[i] = map[string]any{
				"media_url":       card.MediaURL,
				"caption":         card.Caption,
				"call_to_action":  cta,
				"destination_url": card.DestinationURL,
			}
		}
	}
	if media.Type == postTypeText {
		delete(content[0], "media_url")
	}
	// The display URL (#856) goes on every content item, next to its destination_url.
	if displayURL := strings.TrimSpace(spec.DisplayURL); displayURL != "" {
		for i := range content {
			content[i]["display_url"] = displayURL
		}
	}
	data := map[string]any{
		"type":           media.Type,
		"headline":       spec.Headline,
		"allow_comments": spec.AllowComments,
		"content":        content,
	}
	if media.Type == postTypeVideo {
		data["thumbnail_url"] = media.ThumbnailURL
	}
	if media.Type == postTypeText {
		data["body"], data["is_richtext"] = media.Text, false
	}
	body := map[string]any{"data": data}
	resp, err := c.requestNoThrottleRetry(ctx, http.MethodPost, "/profiles/"+accountID+"/posts", body)
	if err != nil {
		return "", err
	}
	postID := decodeID(resp)
	if postID == "" {
		// A 2xx with no id is a malformed success — the post MAY exist. Surface it
		// as a transportError (ambiguous) so the caller degrades to a no-ad campaign
		// without claiming the post was created. Any such post carries no spend of its
		// own, but its visibility is undocumented (see above), so the caller's guidance
		// is to find and DELETE it rather than to leave it in place.
		return "", &transportError{Method: http.MethodPost, Path: "/profiles/" + accountID + "/posts", Err: fmt.Errorf("post creation returned no id")}
	}
	return postID, nil
}

// Promoted-post types this client authors (components_schema_post.type).
const (
	postTypeImage = "IMAGE"
	postTypeVideo = "VIDEO"
)

// promotedPostMedia is what an authored post shows: an IMAGE post's image URL, a VIDEO post's
// video URL plus the thumbnail URL Reddit requires for it (#549), a CAROUSEL post's cards
// (#661), or a TEXT post's body (#1215).
type promotedPostMedia struct {
	Type         string
	MediaURL     string
	ThumbnailURL string
	Cards        []carouselContent
	Text         string
}

// lateMediaURL obtains one late media URL (a VIDEO post's video or thumbnail, #549) and checks
// its shape. Nothing has been created when it fails, so the caller returns (nil, err). The URL
// is never quoted: validateImageURL redacts, and the source's own error is wrapped with a label
// only.
func lateMediaURL(ctx context.Context, src func(context.Context) (string, error), what string) (string, error) {
	raw, err := src(ctx)
	if err != nil {
		return "", fmt.Errorf("obtain the promoted-post %s URL: %w", what, err)
	}
	raw = strings.TrimSpace(raw)
	if err := validateImageURL(raw); err != nil {
		return "", fmt.Errorf("promoted-post %s URL: %w", what, err)
	}
	return raw, nil
}

// Campaign run states for UpdateCampaignStatus. Reddit's Campaign object uses a
// `configured_status` field (the advertiser-set state) distinct from the read-only
// `effective_status` (which also reflects review/billing). Toggling ACTIVE↔PAUSED sets
// configured_status; the same values the create path already sends ("PAUSED").
const (
	StatusActive = "ACTIVE"
	StatusPaused = "PAUSED"
)

// UpdateCampaignStatus sets an existing campaign's configured_status to ACTIVE or PAUSED
// via PATCH /campaigns/{campaignID} (the same envelope shape the
// create path uses: {"data": {"configured_status": ...}}).
//
// NOTE: this toggles the CAMPAIGN alone. Because CreateCampaign sets configured_status to
// PAUSED on the campaign, ad group, AND ad, a full activate must also toggle the children —
// use UpdateCampaignAndChildrenStatus for that. This narrower method is retained for callers
// that only have a campaign id (and for the per-entity building block below).
func (c *Client) UpdateCampaignStatus(ctx context.Context, campaignID, status string) error {
	return c.updateEntityStatus(ctx, "campaigns", campaignID, status)
}

// UpdateCampaignAndChildrenStatus sets configured_status on the campaign and, when their ids
// are supplied, its child ad group and ad — the platform side of the campaign status toggle.
// The DB row is updated by the service only AFTER this confirms. CreateCampaign PAUSES all
// three entities, so toggling only the campaign to ACTIVE would leave the ad group/ad PAUSED
// and the campaign would not serve; cascading keeps the run state consistent across the tree.
//
// Ordering is STATUS-DEPENDENT so a PARTIAL cascade never leaves paid delivery running
// unattended (matching the Meta/LinkedIn fail-closed ordering):
//   - ACTIVATE: lift the CHILDREN first (ad, then ad group) while the campaign is still PAUSED
//     and gates them, then flip the CAMPAIGN ACTIVE LAST. If a child PATCH fails (even with an
//     ambiguous 5xx that actually committed), the campaign gate is still PAUSED, so NOTHING is
//     serving — the tree is safely non-servable. Doing the campaign first would open the gate,
//     so a later child failure could leave the whole tree ACTIVE (serving paid delivery) while
//     the service reports UNCONFIRMED and leaves the DB "paused" — a silent divergence.
//   - PAUSE: flip the CAMPAIGN first (the gate stops delivery immediately), then the children.
//     A child failure after the gate closed still leaves delivery stopped.
//
// An empty adGroupID/adID is skipped (a degraded/partial create that stored no child id —
// already blocked from toggling by the service guard). Any per-entity error stops the cascade
// and is returned, preserving the UNCONFIRMED vs rejected classification so the service does
// not persist a run state the platform did not fully apply. A campaign-first change that
// commits before a later child fails is a partialCascadeError (Unconfirmed); on the ACTIVATE
// path a child failure BEFORE the campaign flip is a plain error (nothing is serving yet).
func (c *Client) UpdateCampaignAndChildrenStatus(ctx context.Context, campaignID, adGroupID, adID, status string) error {
	return c.UpdateCampaignTreeStatus(ctx, campaignID, []string{adGroupID}, []string{adID}, status)
}

// UpdateCampaignTreeStatus is UpdateCampaignAndChildrenStatus over EVERY ad group and ad of the
// campaign: a one-ad-per-variant create (#549 gap 6) records several ad ids, a create with both
// subreddits and keywords several ad groups (#804), and a toggle that skipped any of them would
// leave it PAUSED after an activate (or serving after the campaign is re-activated elsewhere).
// Blank ids are dropped. The ordering rules are the same: ACTIVATE lifts every ad, then every ad
// group, then the campaign LAST; PAUSE flips the campaign first, then every ad group, then every
// ad, and a child failure after the campaign PATCH is a partialCascadeError.
func (c *Client) UpdateCampaignTreeStatus(ctx context.Context, campaignID string, adGroupIDs, adIDs []string, status string) error {
	ads := nonBlankIDs(adIDs)
	adGroups := nonBlankIDs(adGroupIDs)
	// Activating a campaign whose child ad group OR ads are unknown cannot make the tree
	// servable (the missing child stays PAUSED, or — with no ad id — no ad PATCH is sent at
	// all), so refuse rather than PATCH only some nodes and let the caller persist a misleading
	// "active". This mirrors RedditDispatcher.ToggleStatus's own guard so the exported low-level
	// method is self-consistent for any direct caller, not just the dispatcher. Pausing is fine
	// without children — pausing the parent already stops delivery.
	if status == StatusActive && (len(adGroups) == 0 || len(ads) == 0) {
		return fmt.Errorf("reddit: cannot activate campaign %s: its ad group and ad ids must both be known, so the tree cannot be made servable", campaignID)
	}

	if status == StatusActive {
		return c.activateCampaignTree(ctx, campaignID, adGroups, ads, nil, nil)
	}

	// PAUSE: campaign (gate) FIRST so delivery stops immediately, then the children.
	if err := c.updateEntityStatus(ctx, "campaigns", campaignID, status); err != nil {
		return err
	}
	// The campaign PATCH already committed and delivery is gated off. A subsequent CHILD failure
	// means the tree is PARTIALLY applied (parent paused, child not) — that is NOT "not
	// modified", and a retry is safe because every PATCH is idempotent. Surface it as a
	// partial-cascade error whose Unconfirmed() is true so the caller reports "verify/retry" and
	// does not persist a run state the whole tree does not yet reflect. (Delivery is already
	// stopped by the campaign gate, so this is a state-consistency concern, not a serving one.)
	for _, adGroup := range adGroups {
		if err := c.updateEntityStatus(ctx, "ad_groups", adGroup, status); err != nil {
			return &partialCascadeError{stage: "ad group", err: err}
		}
	}
	for _, ad := range ads {
		if err := c.updateEntityStatus(ctx, "ads", ad, status); err != nil {
			return &partialCascadeError{stage: "ad", err: err}
		}
	}
	return nil
}

// activateCampaignTree is the ACTIVATE half of UpdateCampaignTreeStatus over already trimmed ids,
// skipping the ad groups in holdAdGroups and the ads in holdAds (nil holds nothing): the
// deliberate per-entity pauses (cs#900) stay PAUSED.
func (c *Client) activateCampaignTree(ctx context.Context, campaignID string, adGroups, ads []string, holdAdGroups, holdAds map[string]bool) error {
	const status = StatusActive
	// CHILDREN-FIRST, campaign LAST. Nothing is serving until the campaign gate flips at the
	// end, so a child failure here (before the gate opens) is a plain error — the tree is
	// still non-servable, safe to report as "not modified" and retry. The activate guard
	// above guarantees the ad group id and at least one ad id are present.
	//
	// EVERY node's ownership is confirmed BEFORE the first PATCH (cs#800): otherwise a
	// foreign ad group or campaign would be refused after earlier ads were already
	// activated, and the definite account-mismatch refusal would claim nothing changed.
	targets := make([]statusTarget, 0, len(ads)+len(adGroups)+1)
	for _, ad := range ads {
		if !holdAds[ad] {
			targets = append(targets, statusTarget{entityAds, ad})
		}
	}
	for _, adGroup := range adGroups {
		if !holdAdGroups[adGroup] {
			targets = append(targets, statusTarget{entityAdGroups, adGroup})
		}
	}
	// The gate: the campaign is flipped ACTIVE last. A failure there leaves the children
	// ACTIVE but the campaign PAUSED (gating them) — still nothing serving — so it is a plain
	// error, not a partial that could be serving.
	targets = append(targets, statusTarget{entityCampaigns, campaignID})
	paths := make([]string, len(targets))
	for i, tg := range targets {
		path, id, err := c.entityStatusPath(tg.entity, tg.id, status)
		if err != nil {
			return err
		}
		if err := c.verifyEntityAccount(ctx, path, tg.entity, id); err != nil {
			return fmt.Errorf("reddit: update %s %s status to %s: %w", tg.entity, id, status, err)
		}
		paths[i], targets[i].id = path, id
	}
	for i, tg := range targets {
		if err := c.patchEntityStatus(ctx, paths[i], tg.entity, tg.id, status); err != nil {
			return err
		}
	}
	return nil
}

// nonBlankIDs returns ids trimmed, without the blank ones.
func nonBlankIDs(ids []string) []string {
	var out []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// partialCascadeError marks a cascade that changed the campaign upstream but then failed on
// a child entity: the run state is PARTIALLY applied. Its Unconfirmed() reports true so the
// caller (via the shared IsOutcomeUnconfirmed classifier) treats it as "may be applied —
// verify before retrying" rather than "not modified"; a retry re-runs the idempotent cascade.
type partialCascadeError struct {
	stage string
	err   error
}

func (e *partialCascadeError) Error() string {
	return "reddit: campaign status changed but the " + e.stage + " update failed (partially applied): " + e.err.Error()
}
func (e *partialCascadeError) Unwrap() error { return e.err }

// Unconfirmed marks the outcome as ambiguous-applied for IsOutcomeUnconfirmed.
func (e *partialCascadeError) Unconfirmed() bool { return true }

// updateEntityStatus PATCHes one entity's configured_status via PATCH /{entity}/{id} — the
// top-level path, Reddit's only single-entity form (cs#800) — with the create path's envelope
// ({"data": {"configured_status": ...}}), after verifyEntityAccount has confirmed the entity is
// in the connection's ad account. A PATCH is idempotent (setting PAUSED on an
// already-paused entity is a no-op), so a 429 IS retried by request(). Only the entity id is
// interpolated into the path, validated with the letters/digits/underscores guard (rejecting
// '/', '?', '#' and any other path/query-altering character); the account id is validated with
// the same guard because verifyEntityAccount compares the entity's ad_account_id against it.
// status must be one of the two constants above.
func (c *Client) updateEntityStatus(ctx context.Context, entity, id, status string) error {
	path, id, err := c.entityStatusPath(entity, id, status)
	if err != nil {
		return err
	}
	// Top-level path (cs#800): Reddit serves a single entity only at /{entity}/{id}. The
	// account is no longer in the path, so the entity's ownership is read and checked first,
	// and nothing is sent unless it is the connection's account.
	if err := c.verifyEntityAccount(ctx, path, entity, id); err != nil {
		return fmt.Errorf("reddit: update %s %s status to %s: %w", entity, id, status, err)
	}
	return c.patchEntityStatus(ctx, path, entity, id, status)
}

// statusTarget is one node of a status cascade.
type statusTarget struct{ entity, id string }

// entityStatusPath validates status and both ids and returns the entity's top-level path.
// entityPath applies the letters/digits/underscores guard to the account id and the entity id
// (Reddit ids look like "t3_xxxx"), rejecting '/', '?', '#' and any other character request()
// would treat as a path, query or fragment separator.
func (c *Client) entityStatusPath(entity, id, status string) (string, string, error) {
	if status != StatusActive && status != StatusPaused {
		return "", "", fmt.Errorf("reddit: status must be %q or %q, got %q", StatusActive, StatusPaused, status)
	}
	return c.entityPath("update "+singularEntity(entity)+" status", entity, id, errInvalidEntityID)
}

// patchEntityStatus sends the configured_status PATCH to a path whose entity's ownership the
// caller has already confirmed with verifyEntityAccount.
func (c *Client) patchEntityStatus(ctx context.Context, path, entity, id, status string) error {
	body := map[string]any{"data": map[string]any{"configured_status": status}}
	if _, err := c.request(ctx, http.MethodPatch, path, body); err != nil {
		return fmt.Errorf("reddit: update %s %s status to %s: %w", entity, id, status, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Helpers (mirror the TS pure functions)
// ---------------------------------------------------------------------------

// decodeID extracts data.id from a Reddit API envelope, returning "" if absent.
// Reddit IDs are strings; a non-string id (bool, number, object, array) is
// treated as absent rather than coerced into a bogus value like "true" or
// "map[]" that a caller might mistake for a valid resource ID. The id is
// trimmed of surrounding whitespace so a blank/whitespace-only id (e.g.
// {"data":{"id":" "}}) is treated as absent rather than as a created resource.
func decodeID(resp *apiResponse) string {
	if resp == nil || len(resp.Data) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(resp.Data, &obj); err != nil {
		return ""
	}
	id, ok := obj["id"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(id)
}

// toMicrodollars mirrors toMicrodollars: USD -> integer micro-dollars.
func toMicrodollars(usd float64) int64 {
	return int64(math.Round(usd * 1_000_000))
}

// toRedditTimestamp mirrors toRedditTimestamp: RFC3339 with a +00:00 offset and
// no fractional seconds, e.g. 2026-07-09T00:00:00+00:00.
func toRedditTimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05") + "+00:00"
}

// toISOTimestamp mirrors toIsoTimestamp: YYYY-MM-DD -> Reddit timestamp at
// midnight UTC.
func toISOTimestamp(dateStr string) string {
	t, err := time.Parse("2006-01-02", dateStr)
	if err != nil {
		// Validation upstream guarantees a valid date; fall back defensively.
		return dateStr + "T00:00:00+00:00"
	}
	return toRedditTimestamp(t.UTC())
}

// parseRedditTimestamp parses a Reddit +00:00 timestamp back to a time.Time.
func parseRedditTimestamp(ts string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02T15:04:05-07:00", ts)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// buildRedditCampaignName composes the 8-segment campaign name the data pipeline parses
// positionally: Program | Event | Region | Objective | Targeting | Ad Format | Project | Funnel.
//
// An unlabelled slot-1 input (no StageToken, Tactic or SlotToken) composes the legacy name byte
// for byte — Targeting "Intent", Funnel "ToFU". A labelled or later-slot input changes only the
// Targeting segment (tactic and slot token appended) and the Funnel segment (the stage token);
// the label and slot never become a segment of their own, and never touch the Event (2) or
// Project (7) segments the pipeline joins on.
func buildRedditCampaignName(in CampaignInput, objective, region string) string {
	event := replacePipes(in.EventName)
	objectiveLabel := redditObjectiveLabels[objective]
	if objectiveLabel == "" {
		objectiveLabel = "Conversions"
	}
	// in.Project is required and already trimmed/validated in CreateCampaign (no
	// silent default — a hardcoded slug would mis-attribute non-TLF campaigns).
	project := replacePipes(in.Project)
	funnel := "ToFU"
	if st := strings.TrimSpace(replacePipes(in.StageToken)); st != "" {
		funnel = st
	}
	return fmt.Sprintf("Events | %s | %s | %s | %s | Social | %s | %s", event, region, objectiveLabel,
		redditTargetingSegment(in), project, funnel)
}

// redditTargetingSegment is the name's Targeting segment: "Intent", then the tactic and the slot
// token when set ("Intent retargeting #2"). Each is pipe-stripped, so neither can add a segment.
func redditTargetingSegment(in CampaignInput) string {
	parts := []string{"Intent"}
	for _, p := range []string{in.Tactic, in.SlotToken} {
		if p = strings.TrimSpace(replacePipes(p)); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " ")
}

// validateRegistrationURL ensures a user-supplied registration URL is an
// absolute http/https URL with a real host before it is used as an ad
// destination. url.Parse accepts "https://:443/path" (Host=":443") where
// Hostname() is empty, so check Hostname() rather than just Host.
func validateRegistrationURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("registration URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		// Redact before echoing, and do NOT wrap the url.Parse error: a *url.Error
		// embeds the full raw URL in its own message, which would re-expose a secret
		// in userinfo/query even though we redacted the %q argument. Keep only the
		// redacted URL in the returned error.
		return fmt.Errorf("registration URL %q is not a valid URL", redactURL(raw))
	}
	if !u.IsAbs() || u.Hostname() == "" {
		return fmt.Errorf("registration URL %q must be absolute (include scheme and host)", redactURL(raw))
	}
	// url.Parse does NOT validate percent-encoding in the query. A URL like
	// ".../reg?token=%zz" parses fine here, but u.Query() (used by
	// buildRedditUTMURL) silently DROPS the malformed pair, so the paid ad would be
	// created with a different destination than the caller supplied. Reject a
	// malformed query up front, before any mutating call.
	if _, qerr := url.ParseQuery(u.RawQuery); qerr != nil {
		return fmt.Errorf("registration URL %q has a malformed query string", redactURL(raw))
	}
	// Reject embedded userinfo (user[:password]@host): an ad destination never
	// needs URL credentials, and buildRedditUTMURL would otherwise forward the
	// password to Reddit as click_url and echo it in the success step, leaking it.
	if u.User != nil {
		return fmt.Errorf("registration URL must not contain embedded credentials (userinfo)")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("registration URL %q must use an http or https scheme, got %q", redactURL(raw), u.Scheme)
	}
}

// validateImageURL checks a caller-supplied promoted-post image URL before the
// (pre-campaign) post create. Reddit ingests the image from this URL, so it must
// be a well-formed absolute http(s) URL with a host and no embedded credentials.
// It mirrors validateRegistrationURL's redaction discipline: never echo the raw
// URL (it could carry a signed-URL secret in its query) — %q arguments are
// redacted and the url.Parse error (which embeds the raw URL) is not wrapped.
func validateImageURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("image URL is required to author a promoted post")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("image URL %q is not a valid URL", redactURL(raw))
	}
	if !u.IsAbs() || u.Hostname() == "" {
		return fmt.Errorf("image URL %q must be absolute (include scheme and host)", redactURL(raw))
	}
	if u.User != nil {
		return fmt.Errorf("image URL must not contain embedded credentials (userinfo)")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("image URL %q must use an http or https scheme, got %q", redactURL(raw), u.Scheme)
	}
}

// redditCTAList returns the accepted call-to-action labels as a sorted,
// comma-separated string for error messages. Sorted so the message is stable
// (Go map iteration order is randomized).
func redditCTAList() string {
	labels := make([]string, 0, len(redditCTAs))
	for _, v := range redditCTAs {
		labels = append(labels, v)
	}
	sort.Strings(labels)
	return strings.Join(labels, ", ")
}

// redditUTMParams returns the exact set of utm_* parameters this client
// generates for a click URL. It is the single source of truth for both the real
// click URL (buildRedditUTMURL) and the sanitized display URL
// (displayRedditUTMURL), so the display allowlist can never drift from what is
// actually generated.
func redditUTMParams(in CampaignInput, variantIndex int) map[string]string {
	slug := in.EventSlug
	if slug == "" {
		slug = strings.Join(strings.Fields(strings.ToLower(in.EventName)), "-")
	}
	campaign := in.HSToken
	if campaign == "" {
		campaign = slug
	}
	term := strings.ToLower(strings.Join(strings.Fields(in.EventName), "-"))
	return map[string]string{
		"utm_source":   "reddit",
		"utm_medium":   "paid-social",
		"utm_campaign": campaign,
		"utm_term":     term,
		"utm_content":  fmt.Sprintf("variant-%d", variantIndex+1),
	}
}

// buildRedditUTMURL mirrors buildRedditUtmUrl.
func buildRedditUTMURL(in CampaignInput, variantIndex int) string {
	return buildRedditUTMURLFrom(in.RegistrationURL, redditUTMParams(in, variantIndex), in.HSToken)
}

// buildRedditUTMURLFrom is buildRedditUTMURL for any destination and UTM set: a carousel card's
// own destinationUrl (#661) gets the post's UTM parameters with a per-card utm_content
// (carouselCardUTM). hsToken is the HubSpot token utmParams carries as utm_campaign, if any: it is
// appended as it is rather than escaped a second time (utm.EncodeQuery, #734).
func buildRedditUTMURLFrom(rawBase string, utmParams map[string]string, hsToken string) string {
	// TrimSpace mirrors validateRegistrationURL, which accepts padded input.
	base := strings.TrimSpace(rawBase)

	// Parse FIRST, then trim a trailing slash from the PATH only. Trimming the
	// raw URL string would corrupt a value like .../reg?next=/ (dropping the
	// trailing query value). Parsing first also keeps a fragment (e.g.
	// .../reg#tickets) at the very end rather than embedding the query inside it.
	u, err := url.Parse(base)
	if err != nil {
		// Fall back to naive concatenation if the URL can't be parsed.
		params := url.Values{}
		for k, v := range utmParams {
			params.Set(k, v)
		}
		sep := "?"
		if strings.Contains(base, "?") {
			sep = "&"
		}
		return base + sep + utm.EncodeQuery(params, hsToken)
	}
	// Strip a single genuine trailing "/" separator without corrupting an
	// encoded %2F that is part of a path segment. u.Path is the DECODED path, so
	// trimming it can't distinguish "/reg/" from "/reg%2F" and would also
	// invalidate u.RawPath. Decide using EscapedPath(), which keeps %2F literal:
	// only a literal trailing "/" is a real separator.
	escaped := u.EscapedPath()
	if strings.HasSuffix(escaped, "/") {
		trimmed := strings.TrimSuffix(escaped, "/")
		// Round-trip the trimmed escaped path so both u.Path (decoded) and
		// u.RawPath (encoded) stay consistent and %2F is preserved.
		if decoded, err := url.PathUnescape(trimmed); err == nil {
			u.Path = decoded
			u.RawPath = trimmed
		}
	}
	q := u.Query()
	for k, v := range utmParams {
		q.Set(k, v)
	}
	u.RawQuery = utm.EncodeQuery(q, hsToken)
	return u.String()
}

// displayRedditUTMURL builds a click URL safe to persist in Steps / return to
// callers: it strips any userinfo and any PRE-EXISTING query parameters from the
// registration URL (which may carry secrets like ?token=...) and keeps ONLY the
// generated utm_* parameters. The full URL — including the caller's original
// query — is still sent to Reddit as the real click_url; only the display copy
// is sanitized. variantIndex mirrors buildRedditUTMURL.
func displayRedditUTMURL(in CampaignInput, variantIndex int) string {
	u, err := url.Parse(strings.TrimSpace(in.RegistrationURL))
	if err != nil {
		// Fall back to a plain redaction (scheme+host+path) if the URL won't parse
		// — never return the raw value with its secrets.
		return redactURL(in.RegistrationURL)
	}
	u.User = nil    // drop any basic-auth userinfo
	u.Fragment = "" // a fragment can carry sensitive data; drop it for display
	// Rebuild the query from ONLY the utm_* params THIS client generates (with our
	// values), discarding the caller's entire original query. Filtering the merged
	// query by a "utm_" prefix would be unsafe: a caller-supplied ?utm_secret=... or
	// ?utm_source=<override> would survive. An explicit allowlist from the shared
	// generator is the source of truth.
	safe := url.Values{}
	for k, v := range redditUTMParams(in, variantIndex) {
		safe.Set(k, v)
	}
	u.RawQuery = utm.EncodeQuery(safe, in.HSToken)
	return u.String()
}

var (
	// Extract the post ID from the URL PATH only. The host is validated
	// separately (see isRedditHost) so a path segment can never masquerade as
	// the authority (e.g. https://evil.example/.reddit.com/comments/abc123).
	//
	// The pattern is anchored to the START of the parsed path ("^/"), so only a
	// canonical Reddit post route is accepted: "/r/<subreddit>/comments/<id>" or
	// "/comments/<id>". Anchoring matters because "comments/<id>" can otherwise
	// appear anywhere in a path — e.g. "/user/comments/abc123" (a user overview)
	// or "/foo/comments/abc123" — and must NOT be promoted to a post ID; the
	// caller did not supply a real post route.
	//
	// The ID capture is also anchored to a proper path-segment boundary: the ID
	// must be followed by end-of-string, a "/", or the query/fragment delimiters
	// "?"/"#". Without this, a malformed segment like "comments/abc123!!!" would
	// match and be silently truncated to "t3_abc123"; the boundary makes such
	// trailing junk fail to match so it is rejected rather than accepted.
	postPathRe = regexp.MustCompile(`(?i)^/(?:r/\w+/)?comments/([a-z0-9]+)(?:[/?#]|$)`)
	postIDRe   = regexp.MustCompile(`(?i)^[a-z0-9]+$`)
	// accountIDRe restricts a Reddit ad-account ID to a safe charset (letters,
	// digits, underscore) so it cannot inject extra path segments or "."/".."
	// when concatenated into a request path.
	accountIDRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	// geoCodeRE matches the shape of an ISO 3166-1 alpha-2 country code (two
	// ASCII letters). Shape alone is insufficient — a well-shaped but bogus code
	// like "XX" must still be rejected — so callers pair it with iso3166Alpha2.
	geoCodeRE = regexp.MustCompile(`^[A-Z]{2}$`)
)

// iso3166Alpha2 is the set of assigned ISO 3166-1 alpha-2 country codes. Reddit
// expects GeoTargets as alpha-2 codes (docs/api-catalog.md), so we reject
// anything that is not a valid 2-letter code before any mutating call — a bad
// value like "USA" or "US/CA" would otherwise pass local validation, create the
// campaign, then fail at ad-group creation and orphan the campaign.
var iso3166Alpha2 = map[string]bool{
	"AD": true, "AE": true, "AF": true, "AG": true, "AI": true, "AL": true, "AM": true, "AO": true,
	"AQ": true, "AR": true, "AS": true, "AT": true, "AU": true, "AW": true, "AX": true, "AZ": true,
	"BA": true, "BB": true, "BD": true, "BE": true, "BF": true, "BG": true, "BH": true, "BI": true,
	"BJ": true, "BL": true, "BM": true, "BN": true, "BO": true, "BQ": true, "BR": true, "BS": true,
	"BT": true, "BV": true, "BW": true, "BY": true, "BZ": true, "CA": true, "CC": true, "CD": true,
	"CF": true, "CG": true, "CH": true, "CI": true, "CK": true, "CL": true, "CM": true, "CN": true,
	"CO": true, "CR": true, "CU": true, "CV": true, "CW": true, "CX": true, "CY": true, "CZ": true,
	"DE": true, "DJ": true, "DK": true, "DM": true, "DO": true, "DZ": true, "EC": true, "EE": true,
	"EG": true, "EH": true, "ER": true, "ES": true, "ET": true, "FI": true, "FJ": true, "FK": true,
	"FM": true, "FO": true, "FR": true, "GA": true, "GB": true, "GD": true, "GE": true, "GF": true,
	"GG": true, "GH": true, "GI": true, "GL": true, "GM": true, "GN": true, "GP": true, "GQ": true,
	"GR": true, "GS": true, "GT": true, "GU": true, "GW": true, "GY": true, "HK": true, "HM": true,
	"HN": true, "HR": true, "HT": true, "HU": true, "ID": true, "IE": true, "IL": true, "IM": true,
	"IN": true, "IO": true, "IQ": true, "IR": true, "IS": true, "IT": true, "JE": true, "JM": true,
	"JO": true, "JP": true, "KE": true, "KG": true, "KH": true, "KI": true, "KM": true, "KN": true,
	"KP": true, "KR": true, "KW": true, "KY": true, "KZ": true, "LA": true, "LB": true, "LC": true,
	"LI": true, "LK": true, "LR": true, "LS": true, "LT": true, "LU": true, "LV": true, "LY": true,
	"MA": true, "MC": true, "MD": true, "ME": true, "MF": true, "MG": true, "MH": true, "MK": true,
	"ML": true, "MM": true, "MN": true, "MO": true, "MP": true, "MQ": true, "MR": true, "MS": true,
	"MT": true, "MU": true, "MV": true, "MW": true, "MX": true, "MY": true, "MZ": true, "NA": true,
	"NC": true, "NE": true, "NF": true, "NG": true, "NI": true, "NL": true, "NO": true, "NP": true,
	"NR": true, "NU": true, "NZ": true, "OM": true, "PA": true, "PE": true, "PF": true, "PG": true,
	"PH": true, "PK": true, "PL": true, "PM": true, "PN": true, "PR": true, "PS": true, "PT": true,
	"PW": true, "PY": true, "QA": true, "RE": true, "RO": true, "RS": true, "RU": true, "RW": true,
	"SA": true, "SB": true, "SC": true, "SD": true, "SE": true, "SG": true, "SH": true, "SI": true,
	"SJ": true, "SK": true, "SL": true, "SM": true, "SN": true, "SO": true, "SR": true, "SS": true,
	"ST": true, "SV": true, "SX": true, "SY": true, "SZ": true, "TC": true, "TD": true, "TF": true,
	"TG": true, "TH": true, "TJ": true, "TK": true, "TL": true, "TM": true, "TN": true, "TO": true,
	"TR": true, "TT": true, "TV": true, "TW": true, "TZ": true, "UA": true, "UG": true, "UM": true,
	"US": true, "UY": true, "UZ": true, "VA": true, "VC": true, "VE": true, "VG": true, "VI": true,
	"VN": true, "VU": true, "WF": true, "WS": true, "YE": true, "YT": true, "ZA": true, "ZM": true,
	"ZW": true,
}

// isRedditHost reports whether host is exactly reddit.com / redd.it or a
// subdomain of either. Matching on the parsed authority (not a substring of the
// whole URL) prevents SSRF/spoofing via an attacker-controlled host or path.
func isRedditHost(host string) bool {
	host = strings.ToLower(host)
	switch {
	case host == "reddit.com" || strings.HasSuffix(host, ".reddit.com"):
		return true
	case host == "redd.it" || strings.HasSuffix(host, ".redd.it"):
		return true
	default:
		return false
	}
}

// extractRedditPostID mirrors extractRedditPostId.
func extractRedditPostID(urlOrID string) (string, error) {
	trimmed := strings.TrimSpace(urlOrID)

	// A t3_-prefixed raw ID takes precedence over URL parsing.
	if rest, ok := strings.CutPrefix(trimmed, "t3_"); ok {
		// Validate the base36 remainder; reject inputs like "t3_!!!" or "t3_".
		if postIDRe.MatchString(rest) {
			return trimmed, nil
		}
		return "", fmt.Errorf("cannot extract Reddit post ID from: %s", redactURL(trimmed))
	}

	// If it looks like a URL, validate the HOST is genuinely Reddit before
	// trusting anything in the path.
	if strings.Contains(trimmed, "/") || strings.Contains(trimmed, ".") {
		// Normalize a scheme-less URL (e.g. "reddit.com/r/go/comments/abc123" or
		// "redd.it/abc123"): url.Parse puts a scheme-less authority in Path with an
		// empty Host, which the host check below would reject. The TS extractor
		// accepts both forms, so prepend https:// when no scheme is present.
		parseTarget := trimmed
		if !strings.Contains(trimmed, "://") {
			parseTarget = "https://" + trimmed
		}
		if u, err := url.Parse(parseTarget); err == nil && u.Host != "" {
			// Reject embedded userinfo (e.g. token@reddit.com/...): Reddit post links
			// never require URL credentials, and the raw PostURL is later echoed into
			// Steps, which would expose the token. Treat it as unparseable.
			if u.User != nil {
				return "", fmt.Errorf("cannot extract Reddit post ID from: %s", redactURL(trimmed))
			}
			if !isRedditHost(u.Hostname()) {
				return "", fmt.Errorf("cannot extract Reddit post ID from: %s", redactURL(trimmed))
			}
			// redd.it short links: the post ID is the first path segment.
			// Match against EscapedPath(), not the decoded u.Path (same reason as
			// the reddit.com branch below): an encoded delimiter like %2F stays
			// literal in EscapedPath but decodes to a real '/' in u.Path, so
			// matching the decoded path would let "redd.it/abc123%2Fjunk" (whose
			// single segment really ends in "%2Fjunk") be split into "abc123" and
			// wrongly accepted as t3_abc123.
			if strings.EqualFold(u.Hostname(), "redd.it") || strings.HasSuffix(strings.ToLower(u.Hostname()), ".redd.it") {
				id := strings.Trim(u.EscapedPath(), "/")
				if i := strings.IndexByte(id, '/'); i >= 0 {
					id = id[:i]
				}
				if postIDRe.MatchString(id) {
					return "t3_" + id, nil
				}
				return "", fmt.Errorf("cannot extract Reddit post ID from: %s", redactURL(trimmed))
			}
			// reddit.com: extract the comments/<id> segment from the path.
			// Match against EscapedPath(), not the decoded u.Path: an encoded
			// delimiter like %3F ('?') or %2F ('/') stays literal in EscapedPath
			// but decodes to a real delimiter in u.Path. Matching the decoded
			// path would let "/comments/abc123%3Fjunk" (whose id segment really
			// ends in "%3Fjunk") look like "/comments/abc123?junk" and be
			// accepted as t3_abc123, smuggling trailing junk into a valid id.
			if m := postPathRe.FindStringSubmatch(u.EscapedPath()); m != nil {
				return "t3_" + m[1], nil
			}
			return "", fmt.Errorf("cannot extract Reddit post ID from: %s", redactURL(trimmed))
		}
		return "", fmt.Errorf("cannot extract Reddit post ID from: %s", redactURL(trimmed))
	}

	// Otherwise treat the whole input as a bare base36 post ID.
	if postIDRe.MatchString(trimmed) {
		return "t3_" + trimmed, nil
	}
	return "", fmt.Errorf("cannot extract Reddit post ID from: %s", redactURL(trimmed))
}

// replacePipes replaces "|" with "-" so composed names stay unambiguous.
func replacePipes(s string) string {
	return strings.ReplaceAll(s, "|", "-")
}

// cloneTargeting shallow-copies a targeting map so a variant can add a key
// without mutating the base.
func cloneTargeting(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// redactURL returns a URL safe to persist in a result step: scheme://host/path
// only, dropping the query and fragment (which can carry sensitive tokens) and
// any userinfo. If the input does not parse as an absolute URL, the raw string
// is truncated defensively so a malformed value can't bloat the step, and only
// the portion before any '?' or '#' is kept so an unparsed query/fragment still
// isn't echoed.
func redactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if u, err := url.Parse(trimmed); err == nil && u.IsAbs() && u.Host != "" {
		redacted := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
		return redacted.String()
	}
	// Unparseable / non-absolute input CANNOT be redacted reliably — e.g. a value
	// like "https://<user>:<pass>@example.com/%zz" fails url.Parse and its authority
	// (with userinfo) would otherwise be echoed. Rather than risk leaking a secret,
	// strip the query/fragment AND anything up to and including a userinfo "@", and
	// if a credential delimiter is present at all, don't echo the value.
	if i := strings.IndexAny(trimmed, "?#"); i >= 0 {
		trimmed = trimmed[:i]
	}
	// A "user:pass@host" authority still carries the credential; if an "@" remains
	// after dropping the query/fragment, redact the whole value.
	if strings.Contains(trimmed, "@") {
		return "[unparseable-url-redacted]"
	}
	return truncate(trimmed, redditErrBodyMaxRunes)
}

// truncate returns at most n runes of s (never splitting a multi-byte rune).
func truncate(s string, n int) string {
	// Walk runes only up to the cutoff instead of converting the whole string to
	// []rune — the input can be a large upstream error body (up to maxResponseBody),
	// and the full conversion would allocate/scan all of it just to keep the first
	// n runes.
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	// Fewer than (or exactly) n runes: return the whole string unchanged.
	return s
}

// throttledThenRefusedError is a reporting attempt this service's ledger refused AFTER Reddit had
// answered an earlier attempt of the same call with 429 (#659). It unwraps to the ledger's error,
// so its class and every errors.Is match are unchanged; it exists so the account monitor's
// throttle tally counts the call as Reddit's 429, the cause that started it, with that 429's
// rate-limit headers, rather than as a plain ledger refusal.
type throttledThenRefusedError struct {
	err       error
	rateLimit map[string]string
}

func (e *throttledThenRefusedError) Error() string { return e.err.Error() }
func (e *throttledThenRefusedError) Unwrap() error { return e.err }

// rateLimitHeaderValueRE admits a plain non-negative number, the only shape a rate-limit header
// value is logged in: anything else is dropped rather than risk logging reflected text.
var rateLimitHeaderValueRE = regexp.MustCompile(`^[0-9]{1,15}(\.[0-9]{1,6})?$`)

// rateLimitHeaderMax bounds how many headers rateLimitHeaders keeps.
const rateLimitHeaderMax = 8

// rateLimitHeaders picks a 429's rate-limit headers out of h: Retry-After and every
// X-Ratelimit-* header, keyed by canonical name, each kept only when its value is a plain number.
// Nil when there are none, so a log line shows their absence plainly.
func rateLimitHeaders(h http.Header) map[string]string {
	var out map[string]string
	for name, vals := range h {
		if len(out) >= rateLimitHeaderMax {
			break
		}
		if name != "Retry-After" && !strings.HasPrefix(name, "X-Ratelimit-") {
			continue
		}
		if len(vals) == 0 || !rateLimitHeaderValueRE.MatchString(vals[0]) {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[name] = vals[0]
	}
	return out
}
